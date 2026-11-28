package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/video"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/choice"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/nav"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"kankan/internal/dlna"
	"kankan/internal/epg"
	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/player"
	"kankan/internal/source"
	"kankan/internal/subtitle"
)

var (
	aspectLabels = []string{"自适应", "16:9", "铺满", "4:3"}
	rateLabels   = []string{"0.5x", "0.75x", "1.0x", "1.25x", "1.5x", "2.0x"}
	rateValues   = []float64{0.5, 0.75, 1.0, 1.25, 1.5, 2.0}
)

type playbackSeek struct {
	target, duration, from time.Duration
	needsApply             bool
}

const playerControlsIdleTimeout = 3 * time.Second

type playerExtraState struct {
	filterInputHandle   ui.Handle
	filterFocused       bool
	catchupEndedHandled bool
	catchupEndedReqID   uint64
	catchupEndedVP      *ui.VideoPlayer
	lastInteraction     time.Time
	lastPointerValid    bool
	lastPointerX        float32
	lastPointerY        float32
	controlsHovered            bool
	autoHiddenControls         bool
	renderedControlsAutoHidden bool
}

var (
	playerExtraMu    sync.Mutex
	playerExtraByApp = make(map[weak.Pointer[app]]*playerExtraState)

	// openEPGCalendarFile opens an exported .ics file with the OS calendar app.
	// Overridable in tests so unit tests never launch Calendar.app.
	openEPGCalendarFile = epg.OpenICSFile
)

func (a *app) playerExtra() *playerExtraState {
	wp := weak.Make(a)
	playerExtraMu.Lock()
	defer playerExtraMu.Unlock()
	st := playerExtraByApp[wp]
	if st == nil {
		st = &playerExtraState{}
		playerExtraByApp[wp] = st
		runtime.AddCleanup(a, func(key weak.Pointer[app]) {
			playerExtraMu.Lock()
			delete(playerExtraByApp, key)
			playerExtraMu.Unlock()
		}, wp)
	}
	return st
}

func (a *app) clearPlayerExtra() {
	wp := weak.Make(a)
	playerExtraMu.Lock()
	delete(playerExtraByApp, wp)
	playerExtraMu.Unlock()
}

func (a *app) notePlayerInteraction() {
	ex := a.playerExtra()
	ex.lastInteraction = time.Now()
	ex.autoHiddenControls = false
}

// setPlayerLastInteractionForTest sets the per-app interaction timestamp in tests
// so unit tests can simulate idle aging >= 3s deterministically without sleeping.
func (a *app) setPlayerLastInteractionForTest(t time.Time) {
	ex := a.playerExtra()
	ex.lastInteraction = t
	if t.IsZero() || time.Since(t) < playerControlsIdleTimeout {
		ex.autoHiddenControls = false
	}
}

func (a *app) playerControlsAutoHidden() bool {
	if !a.player.playing || a.player.loadErr != "" || a.player.drawerOpen || a.player.miniMode || a.player.dlnaModalOpen {
		return false
	}
	ex := a.playerExtra()
	if ex.controlsHovered {
		return false
	}
	if ex.lastInteraction.IsZero() {
		return false
	}
	return time.Since(ex.lastInteraction) >= playerControlsIdleTimeout
}

func (a *app) playerControlsHidden() bool {
	if !a.player.playing || a.player.loadErr != "" || a.player.drawerOpen || a.player.dlnaModalOpen {
		return false
	}
	return a.player.controlsHidden || a.playerControlsAutoHidden()
}

type localFileLaunchContext uint8

const (
	localFileLaunchBuiltIn localFileLaunchContext = iota
	localFileLaunchDefaultExternal
	localFileLaunchExplicitExternal
)

// isExternalRemoteStreamURL matches internal/player/external.go's remoteStreamPrefixes
// so every target LaunchExternalPlayer treats as a local file goes through the origin guard.
func isExternalRemoteStreamURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	for _, prefix := range []string{
		"http://",
		"https://",
		"rtsp://",
		"rtsps://",
		"rtmp://",
		"rtmps://",
		"udp://",
		"rtp://",
		"mms://",
		"mmsh://",
		"mmst://",
		"srt://",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// isBuiltInNetworkStreamURL reports whether raw carries a network stream scheme
// supported by the built-in relay/FFmpeg pipeline (as opposed to file:// or bare local paths).
func isBuiltInNetworkStreamURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	for _, prefix := range []string{
		"http://",
		"https://",
		"rtsp://",
		"rtsps://",
		"rtmp://",
		"rtmps://",
		"rtp://",
		"udp://",
		"mms://",
		"mmsh://",
		"mmst://",
		"srt://",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// classifyExternalTarget mirrors internal/player/external.go's prepareExternalTarget
// classification: any non-empty target that is not an external remote stream URL
// (including file:// URLs and bare filesystem paths like /etc/passwd, C:\secret.mp4, or -foo)
// is classified as local.
func classifyExternalTarget(rawURL string) (target string, isLocal bool) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", false
	}
	if isExternalRemoteStreamURL(trimmed) {
		return trimmed, false
	}
	if localPath, ok := fileURLToLocalPath(rawURL); ok {
		return localPath, true
	}
	return trimmed, true
}

func hasRemoteOrSnapshotProvenance(ch model.Channel) bool {
	if ch == nil {
		return false
	}
	for _, k := range []string{
		model.KeyEntryID,
		model.KeyStalkerCmd,
		model.KeyStalkerPortal,
		model.KeyStalkerMAC,
		model.KeyXtreamServer,
		model.KeyXtreamUser,
		model.KeyXtreamPass,
		model.KeyStreamID,
		model.KeyMergeSourceID,
		model.KeySourceProxyID,
		model.KeySourceDirectProxy,
	} {
		if strings.TrimSpace(ch[k]) != "" {
			return true
		}
	}
	return false
}

func (a *app) isFavoriteChannel(ch model.Channel) bool {
	if ch == nil {
		return false
	}
	key := ch.Key()
	if key != "" && a.favoriteKeys[key] {
		return true
	}
	rawURL := strings.TrimSpace(ch.URL())
	for _, fav := range a.favorites {
		if key != "" && fav.Key == key {
			return true
		}
		if rawURL != "" && fav.Channel != nil && strings.TrimSpace(fav.Channel.URL()) == rawURL {
			return true
		}
	}
	return false
}

func (a *app) isQuickPlayLocalVideoPath(localPath string) bool {
	norm := normalizeLocalVideoPath(localPath)
	if norm == "" {
		return false
	}
	for _, rec := range a.localVideoHistory {
		if normalizeLocalVideoPath(rec.Path) == norm {
			return true
		}
	}
	return false
}

func (a *app) isChannelInNonLocalConfig(ch model.Channel) bool {
	if ch == nil {
		return false
	}
	rawURL := strings.TrimSpace(ch.URL())
	key := ch.Key()
	for _, cfg := range a.configs {
		if cfg == nil || cfg.Type == model.ConfigTypeLocal || cfg.Type == model.ConfigTypeBlank {
			continue
		}
		for _, item := range cfg.Channels {
			if rawURL != "" && strings.TrimSpace(item.URL()) == rawURL {
				return true
			}
			if key != "" && item.Key() == key {
				return true
			}
		}
	}
	return false
}

func (a *app) hasNonLocalRecentEntry(ch model.Channel) bool {
	if ch == nil {
		return false
	}
	rawURL := strings.TrimSpace(ch.URL())
	key := ch.Key()
	for _, rec := range a.recentPlayed {
		matches := (key != "" && rec.Key == key) ||
			(rawURL != "" && rec.Channel != nil && strings.TrimSpace(rec.Channel.URL()) == rawURL)
		if !matches {
			continue
		}
		if strings.TrimSpace(rec.ConfigID) != "" {
			cfg := a.findConfigByID(rec.ConfigID)
			if cfg == nil || (cfg.Type != model.ConfigTypeLocal && cfg.Type != model.ConfigTypeBlank) {
				return true
			}
		}
	}
	return false
}

func (a *app) allowsLocalFileOrigin(cfgID string, cfg *model.Config, ch model.Channel, rawURL string, isLookback bool, stalkerCmd string, launchCtx localFileLaunchContext, trustedLocal bool) bool {
	if isLookback || stalkerCmd != "" {
		return false
	}
	if cfg != nil {
		return (cfg.Type == model.ConfigTypeLocal || cfg.Type == model.ConfigTypeBlank) &&
			!source.IsDetachedSourceSnapshot(cfg, ch)
	}
	// Missing/deleted config ID (e.g. stale Recently Played entry): fail closed.
	if strings.TrimSpace(cfgID) != "" {
		return false
	}
	// Bare local paths without a known local/blank config are never allowed.
	localPath, isFileURL := fileURLToLocalPath(rawURL)
	if !isFileURL {
		return false
	}
	// Explicit local-file provenance from Quick Play Local tab, picker, or OS OnOpenFile
	// authorizes opening this local file even if the user also favorited it.
	if trustedLocal && !hasRemoteOrSnapshotProvenance(ch) {
		return true
	}
	if hasRemoteOrSnapshotProvenance(ch) || a.isFavoriteChannel(ch) || a.hasNonLocalRecentEntry(ch) {
		return false
	}
	// Explicit local video opened from Quick Play's local file picker/history.
	if a.isQuickPlayLocalVideoPath(localPath) {
		return true
	}
	// OS file association (OnOpenFile) creates a direct local-video channel not tied to any remote config.
	if ch != nil && strings.TrimSpace(ch[model.KeyGroupTitle]) == "本地视频" && !a.isChannelInNonLocalConfig(ch) {
		return true
	}
	switch launchCtx {
	case localFileLaunchDefaultExternal:
		// Preserve minimal headless unit-test fixtures (no store/configs/favorites/recents) that test default-IINA local handoff.
		return a.store == nil && len(a.configs) == 0 && len(a.favorites) == 0 && len(a.recentPlayed) == 0
	case localFileLaunchBuiltIn:
		return len(a.configs) == 0 && len(a.favorites) == 0
	default:
		return false
	}
}

// canLaunchExternalWithProxy enforces explicit channel/config proxy policy before handing off to external
// players (IINA/VLC). Any invalid or explicit channel/config/global proxy fails closed instead of bypassing.
func (a *app) canLaunchExternalWithProxy(cfg *model.Config, ch model.Channel) error {
	if ch == nil {
		return errors.New("缺少频道信息")
	}
	proxyURL, proxyErr := a.resolveProxyURLForChannel(cfg, ch)
	if proxyErr != nil {
		return fmt.Errorf("代理配置无效：%w", proxyErr)
	}
	if proxyURL != "" {
		return errors.New("该频道已配置专用代理，外部播放器无法强制经代理访问，请使用内置播放器")
	}
	return nil
}

func (a *app) externalLaunchHeaderError(cfg *model.Config, ch model.Channel) error {
	ua, ref, hdrs := a.resolveChannelHeaders(cfg, ch)
	if len(hdrs) > 0 || ref != "" || (ua != "" && ua != defaultPlatformUserAgent()) {
		return errors.New("该频道已配置自定义请求头，外部播放器无法携带，请使用内置播放器")
	}
	return nil
}

func (a *app) launchChannelInExternal(cfgID string, ch model.Channel, kind player.ExternalPlayerKind) {
	a.launchChannelInExternalWithTarget(cfgID, ch, ch.URL(), false, kind)
}

func isSplitFusionChannel(ch model.Channel) bool {
	return ch.FusionIdentity() != ""
}

func (a *app) launchExternalPlayer(kind player.ExternalPlayerKind, target string) error {
	if a.testLaunchExternalPlayer != nil {
		return a.testLaunchExternalPlayer(kind, target)
	}
	return player.LaunchExternalPlayer(kind, target)
}

func (a *app) launchChannelInExternalWithTarget(cfgID string, policyCh model.Channel, targetURL string, isLookback bool, kind player.ExternalPlayerKind) {
	if policyCh == nil {
		return
	}
	if !isLookback && isSplitFusionChannel(policyCh) {
		a.setNotice("融合频道包含独立音视频流，外部播放器无法同步播放，请使用内置播放器", true)
		return
	}
	cfg := a.findConfigByID(cfgID)
	stalkerCmd := ""
	if !isLookback {
		stalkerCmd, _, _, _, _ = a.stalkerParamsForChannel(cfg, policyCh)
	}
	rawTarget := targetURL
	target, isLocal := classifyExternalTarget(rawTarget)
	if isLocal {
		trustedLocal := a.player.trustedLocalFile && a.player.channel != nil && !isLookback &&
			strings.TrimSpace(a.activePlayerURL()) == strings.TrimSpace(rawTarget)
		if !a.allowsLocalFileOrigin(cfgID, cfg, policyCh, rawTarget, isLookback, stalkerCmd, localFileLaunchExplicitExternal, trustedLocal) {
			a.setNotice("远程直播源不允许访问本地文件路径", true)
			return
		}
	} else {
		if err := a.canLaunchExternalWithProxy(cfg, policyCh); err != nil {
			a.setNotice(err.Error(), true)
			return
		}
		if err := a.externalLaunchHeaderError(cfg, policyCh); err != nil {
			a.setNotice(err.Error(), true)
			return
		}
	}
	if !isLookback && stalkerCmd != "" {
		a.setNotice("当前 Stalker 频道需要动态解析播放地址，请使用内置播放器播放", true)
		return
	}
	if target == "" {
		a.setNotice("当前频道缺少直连播放地址，请使用内置播放器播放", true)
		return
	}
	if a.isLiveUI() && a.hasDispatcher() && a.testLaunchExternalPlayer == nil &&
		(kind == player.ExternalIINA || kind == player.ExternalVLC) {
		chSnap := policyCh.Clone()
		chName := chSnap.Name()
		go func() {
			err := a.launchExternalPlayer(kind, target)
			a.dispatch(func() {
				if err != nil {
					a.setNotice(fmt.Sprintf("唤起 %s 失败：%v", kind, err), true)
					return
				}
				a.recordRecentlyPlayed(cfgID, chSnap)
				a.setNotice(fmt.Sprintf("已在 %s 中打开「%s」", kind, chName), false)
			})
		}()
		return
	}
	if err := a.launchExternalPlayer(kind, target); err != nil {
		a.setNotice(fmt.Sprintf("唤起 %s 失败：%v", kind, err), true)
		return
	}
	a.recordRecentlyPlayed(cfgID, policyCh)
	a.setNotice(fmt.Sprintf("已在 %s 中打开「%s」", kind, policyCh.Name()), false)
}

func (a *app) openChannelInPlayerFromConfig(cfgID string, ch model.Channel, playlist []model.Channel, idx int) {
	a.openChannelInPlayerWithPlaylistConfigIDs(cfgID, ch, playlist, nil, idx)
}

func clampFusionAudioOffsetMs(ms int) int {
	if ms < -15000 {
		return -15000
	}
	if ms > 15000 {
		return 15000
	}
	return ms
}

func channelDefaultFusionAudioOffsetMs(ch model.Channel) int {
	if ch == nil {
		return 0
	}
	audDelay, _ := strconv.Atoi(strings.TrimSpace(ch[model.KeyAudioDelay]))
	vidDelay, _ := strconv.Atoi(strings.TrimSpace(ch[model.KeyVideoDelay]))
	return clampFusionAudioOffsetMs(audDelay - vidDelay)
}

func (a *app) openChannelInPlayerWithPlaylistConfigIDs(cfgID string, ch model.Channel, playlist []model.Channel, playlistCfgIDs []string, idx int) {
	a.openChannelInPlayerWithAutoplay(cfgID, ch, playlist, playlistCfgIDs, idx, true)
}

func (a *app) openChannelInPlayerWithAutoplay(cfgID string, ch model.Channel, playlist []model.Channel, playlistCfgIDs []string, idx int, autoplay bool) {
	a.openPlayerChannel(cfgID, ch, playlist, playlistCfgIDs, idx, autoplay, nil)
}

func (a *app) openTrustedLocalVideo(ch model.Channel, playlist []model.Channel, idx int) {
	a.openPlayerChannelWithProvenance("", ch, playlist, nil, idx, true, nil, true)
}

func (a *app) openPlayerChannel(cfgID string, ch model.Channel, playlist []model.Channel, playlistCfgIDs []string, idx int, autoplay bool, received *dlna.ReceivedMedia) {
	a.openPlayerChannelWithProvenance(cfgID, ch, playlist, playlistCfgIDs, idx, autoplay, received, false)
}

func (a *app) openPlayerChannelWithProvenance(cfgID string, ch model.Channel, playlist []model.Channel, playlistCfgIDs []string, idx int, autoplay bool, received *dlna.ReceivedMedia, trustedLocal bool) {
	if ch == nil {
		return
	}
	cfgForExternal := a.findConfigByID(cfgID)
	stalkerCmdForExternal, _, _, _, _ := a.stalkerParamsForChannel(cfgForExternal, ch)
	if a.settings.defaultPlayer == "IINA" && isSplitFusionChannel(ch) {
		a.setInfoNotice("融合频道包含独立音视频流，已切换到内置播放器")
	} else if a.settings.defaultPlayer == "IINA" && strings.TrimSpace(ch[model.KeyForceBuiltinPlayer]) != "1" &&
		a.hasDispatcher() && strings.TrimSpace(ch.URL()) != "" && stalkerCmdForExternal == "" {
		cfg := cfgForExternal
		rawTarget := ch.URL()
		target, isLocal := classifyExternalTarget(rawTarget)
		var proxyBlockErr, headerErr error
		if isLocal {
			if !a.allowsLocalFileOrigin(cfgID, cfg, ch, rawTarget, false, stalkerCmdForExternal, localFileLaunchDefaultExternal, trustedLocal) {
				a.setNotice("远程直播源不允许访问本地文件路径", true)
				return
			}
		} else {
			proxyBlockErr = a.canLaunchExternalWithProxy(cfg, ch)
			if proxyBlockErr == nil {
				headerErr = a.externalLaunchHeaderError(cfg, ch)
			}
		}
		if proxyBlockErr != nil {
			a.setNotice(proxyBlockErr.Error(), true)
			// Fail closed on invalid proxy without launching external player; when a valid proxy is configured,
			// fall through to built-in player which enforces the channel's proxy policy.
			if _, pErr := a.resolveProxyURLForChannel(cfg, ch); pErr != nil {
				return
			}
		} else if headerErr != nil {
			a.setNotice(headerErr.Error(), true)
		} else {
			if err := a.launchExternalPlayer(player.ExternalIINA, target); err == nil {
				if a.player.sessionActive && a.isCurrentDLNAReceivedMedia() {
					a.closePlayerSession()
				}
				a.recordRecentlyPlayed(cfgID, ch)
				a.setNotice("已在 IINA 中打开「"+ch.Name()+"」", false)
				return
			} else {
				a.setNotice("唤起 IINA 失败，已回退内置播放器："+err.Error(), true)
			}
		}
	}

	if received == nil {
		a.setReceivedTransportState("STOPPED")
		a.restoreOrdinaryAudioFromDLNA()
	} else {
		a.saveOrdinaryAudioForDLNA()
	}
	a.saveActivePlaybackProgress()
	a.stopPlayerPlaybackHandles(a.settings.clearVideoOnSwitch)
	a.invalidatePendingEPG()
	a.cancelDLNADiscovery()

	a.player.configID = cfgID
	a.player.channel = ch.Clone()
	a.player.playlist = playlist
	a.player.playlistConfigIDs = playlistCfgIDs
	a.player.playlistIdx = idx
	a.player.activeRoute = 0
	a.player.lookback = nil
	a.player.playing = autoplay
	a.player.sessionActive = true
	a.player.trustedLocalFile = trustedLocal
	a.player.isDLNAReceived = received != nil
	a.player.skipPlaybackProgress = received != nil
	a.player.dlnaMediaGen = 0
	if received != nil {
		a.player.dlnaMediaGen = received.MediaGen
	}
	a.player.dlnaModalOpen = false
	a.player.channelFilter = ""
	a.player.dlnaScanErr = ""
	if a.player.dlnaStatus.State == "" || a.player.dlnaStatus.State == dlna.CastIdle {
		a.player.dlnaStatus.Error = ""
		a.player.dlnaStatus.Warning = ""
	}
	a.player.epgResult = nil
	a.player.epgLoading = false
	a.player.epgDiagOpen = false
	a.player.epgSelectedDay = ""
	a.syncActiveRouteFusionOffset()
	a.player.audioTrackIdx = 0
	a.player.audioTrackExplicit = false
	a.player.subTrackIdx = 0
	a.resetPlaybackFallbackState()
	a.player.connectLatencyMs = 0
	a.player.volumePopoverOpen = false
	a.player.autoNextHops = 0
	a.player.applyPreferences(a.settings)
	if received != nil && received.HasRenderingState {
		a.player.volume = min(1, max(0, float64(received.Volume)/100.0))
		a.player.muted = received.Muted
	}
	if a.settings.floatPlayer {
		a.player.pinned = true
	}
	if !a.settings.videoEnhanceKeep {
		a.player.qualityEnhance = false
		a.player.frameInterp = false
	}
	if a.settings.autoRealtimeSubtitle && a.player.subtitleMode < 2 {
		if a.settings.enableSubTranslation {
			a.player.subtitleMode = 3
		} else {
			a.player.subtitleMode = 2
		}
	}
	if strings.TrimSpace(ch.URL()) != "" || strings.TrimSpace(ch[model.KeyStalkerCmd]) != "" {
		a.recordRecentlyPlayed(cfgID, ch)
	}

	a.dispatchMu.RLock()
	openFn := a.openPlayerFn
	a.dispatchMu.RUnlock()
	if openFn != nil {
		openFn()
	}

	a.startPlayerPlayback()
	if a.isLiveUI() {
		a.loadPlayerEPGAsync()
	}
}

func (a *app) invalidatePendingEPG() {
	a.player.epgReqID++
	if a.player.epgCancel != nil {
		a.player.epgCancel()
		a.player.epgCancel = nil
	}
	a.player.epgLoading = false
}

func canonicalURLPrefix(rawURL string) (origin, prefix string) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", ""
	}
	return source.CanonicalOrigin(rawURL), strings.TrimRight(u.EscapedPath(), "/")
}

// findLegacyXtreamOwner recovers the account of a merged route saved before
// Xtream account attributes were materialized.
func (a *app) findLegacyXtreamOwner(mergeCfg *model.Config, ch model.Channel) *model.Config {
	if mergeCfg == nil || ch == nil {
		return nil
	}
	chURL := strings.TrimSpace(ch.URL())
	chStreamID := strings.TrimSpace(ch[model.KeyStreamID])
	chKey := ch.Key()
	det := source.DetectURL(chURL)
	hasURLCredentials := det.Kind == source.URLKindXtreamChannel
	mediaBase := chURL
	if hasURLCredentials {
		mediaBase = det.ServerURL
	}
	mediaOrigin, mediaPrefix := canonicalURLPrefix(mediaBase)
	mediaURL, _ := url.Parse(mediaBase)

	var byCredMatch, byHostMatch, byPrefixMatch, byKeyMatch *model.Config
	var credMatches, hostMatches, prefixMatches int
	seen := make(map[string]bool)
	for _, srcID := range mergeCfg.MergeSourceIDs {
		if seen[srcID] {
			continue
		}
		seen[srcID] = true
		src := a.findConfigByID(srcID)
		if src == nil || src.Type != model.ConfigTypeXtream {
			continue
		}
		server := strings.TrimSpace(src.RemoteURL)
		if server == "" || (hasURLCredentials &&
			(strings.TrimSpace(src.Username) != det.Username || strings.TrimSpace(src.Password) != det.Password)) {
			continue
		}
		for _, candidate := range src.Channels {
			if chURL != "" && strings.TrimSpace(candidate.URL()) == chURL {
				return src
			}
			if !hasURLCredentials && byKeyMatch == nil && chStreamID != "" && chKey != "" &&
				strings.TrimSpace(candidate[model.KeyStreamID]) == chStreamID && candidate.Key() == chKey {
				byKeyMatch = src
			}
		}
		srvOrigin, srvPrefix := canonicalURLPrefix(server)
		if mediaOrigin == "" || srvOrigin == "" {
			continue
		}
		if srvOrigin == mediaOrigin {
			if srvPrefix == mediaPrefix || (!hasURLCredentials && strings.HasPrefix(mediaPrefix, srvPrefix+"/")) {
				prefixMatches++
				byPrefixMatch = src
			}
			continue
		}
		// A host or port override in server_info preserves the configured subpath
		// unless the server explicitly advertises another path.
		if !hasURLCredentials || srvPrefix != mediaPrefix {
			continue
		}
		credMatches++
		byCredMatch = src
		serverURL, _ := url.Parse(server)
		if strings.EqualFold(serverURL.Hostname(), mediaURL.Hostname()) {
			hostMatches++
			byHostMatch = src
		}
	}
	if hasURLCredentials {
		switch {
		case prefixMatches == 1:
			return byPrefixMatch
		case prefixMatches > 1:
			return nil
		case hostMatches == 1:
			return byHostMatch
		case credMatches == 1:
			return byCredMatch
		}
		return nil
	}
	if byKeyMatch != nil {
		return byKeyMatch
	}
	if prefixMatches == 1 {
		return byPrefixMatch
	}
	return nil
}

func (a *app) cancelDLNADiscovery() {
	a.player.dlnaScanReqID++
	if a.player.dlnaScanCancel != nil {
		a.player.dlnaScanCancel()
		a.player.dlnaScanCancel = nil
	}
	a.player.dlnaScanning = false
}

func (a *app) cancelDLNACommands() {
	if a.player.dlnaCmdCancel != nil {
		a.player.dlnaCmdCancel()
		a.player.dlnaCmdCancel = nil
		a.player.dlnaCmdCtx = nil
	}
	a.player.dlnaVolInFlight = false
	a.player.dlnaVolHasPending = false
	a.player.dlnaSeekInFlight = false
	a.player.dlnaSeekHasPending = false
	a.player.dlnaMuteInFlight = false
	a.player.dlnaMuteHasPending = false
}

// closePlayerSession tears down active media player, relay, probe, EPG, subtitle, and DLNA scan handles.
func (a *app) closePlayerSession() {
	a.setReceivedTransportState("STOPPED")
	a.player.sessionActive = false
	a.player.trustedLocalFile = false
	a.cancelDLNACommands()
	a.saveActivePlaybackProgress()
	a.stopPlayerPlaybackHandles(true)
	if a.player.isDLNAReceived {
		a.restoreOrdinaryAudioFromDLNA()
	}
	a.player.isDLNAReceived = false
	a.player.skipPlaybackProgress = false
	a.player.dlnaMediaGen = 0
	a.player.drawerOpen = false
	a.player.drawerTab = 0
	a.player.channelFilter = ""
	a.player.epgDiagOpen = false
	a.player.dlnaScanErr = ""
	if a.player.dlnaStatus.State == "" || a.player.dlnaStatus.State == dlna.CastIdle {
		a.player.dlnaStatus.Error = ""
		a.player.dlnaStatus.Warning = ""
	}
	a.invalidatePendingEPG()
	a.cancelDLNADiscovery()
	a.clearPlayerExtra()
}

func (a *app) hasCurrentAttachedVideo() bool {
	return a.player.video != nil && a.player.videoReqID == a.player.loadReqID
}

func (a *app) isCurrentMediaFinite(dur time.Duration) bool {
	return a.player.isLocalFile || a.player.lookback != nil || dur > 0 || a.effectivePlayerDuration() > 0
}

func (a *app) effectivePlayerDuration() time.Duration {
	if a.hasCurrentAttachedVideo() {
		if dur := a.player.video.Duration(); dur > 0 {
			return dur
		}
	}
	if a.player.knownDuration > 0 {
		return a.player.knownDuration
	}
	if seek := a.player.pendingSeek; seek != nil && seek.duration > 0 {
		return seek.duration
	}
	return 0
}

func (a *app) hasCurrentRelaySession() bool {
	return a.player.videoReqID == a.player.loadReqID
}

func (a *app) stopPlayerPlaybackHandles(closeVideo bool) {
	a.player.loadReqID++
	a.player.pendingSeek = nil
	a.player.knownDuration = 0
	if a.player.loadCancel != nil {
		a.player.loadCancel()
		a.player.loadCancel = nil
	}
	if a.player.probeCancel != nil {
		a.player.probeCancel()
		a.player.probeCancel = nil
	}
	a.stopPlayerSubtitles()
	a.resetDLNAReceivedPosition()
	a.player.activeProbeURL = ""
	if closeVideo {
		a.closeActiveVideosAndRelays()
	} else {
		if a.player.video != nil {
			a.player.video.Pause()
		}
		if a.player.fusionAudioVideo != nil {
			a.player.fusionAudioVideo.Pause()
			a.player.fusionAudioVideo.Close()
			a.player.fusionAudioVideo = nil
		}
		a.player.fusionAudioMounted = false
		a.player.fusionEngine = nil
		if a.player.relaySess != nil {
			a.player.relaySess.Stop()
			a.player.relaySess = nil
		}
		if a.player.fusionAudioRelaySess != nil {
			a.player.fusionAudioRelaySess.Stop()
			a.player.fusionAudioRelaySess = nil
		}
	}
	a.player.loading = false
	a.player.loadErr = ""
	a.player.metrics = nil
	a.player.videoAttachedAt = time.Time{}
	a.player.videoStartPos = 0
	a.player.failoverHandled = false
	a.player.appliedResume = false
}

func (a *app) closeActiveVideosAndRelays() {
	if a.player.video != nil {
		a.player.video.Close()
		a.player.video = nil
	}
	a.player.videoReqID = 0
	a.player.videoAttachedURL = ""
	a.player.activeProbeURL = ""
	if a.player.fusionAudioVideo != nil {
		a.player.fusionAudioVideo.Close()
		a.player.fusionAudioVideo = nil
	}
	a.player.fusionAudioMounted = false
	a.player.fusionEngine = nil
	if a.player.relaySess != nil {
		a.player.relaySess.Stop()
		a.player.relaySess = nil
	}
	if a.player.fusionAudioRelaySess != nil {
		a.player.fusionAudioRelaySess.Stop()
		a.player.fusionAudioRelaySess = nil
	}
}

func (a *app) stopPlayerSubtitles() {
	a.player.subTransGen++
	if a.player.subEmbedCancel != nil {
		a.player.subEmbedCancel()
		a.player.subEmbedCancel = nil
	}
	a.stopLiveASRCapture(true)
	a.player.subCues = nil
	a.player.subFromEmbedded = false
	a.player.lastCueTranslated = ""
	a.player.lastCueTriedAt = time.Time{}
}

func (a *app) stopLiveASRCapture(clearLines bool) {
	if a.player.subASRCancel != nil {
		a.player.subASRCancel()
		a.player.subASRCancel = nil
	}
	a.player.subGen++
	a.player.subSession = nil
	a.player.subSessionFinite = false
	if clearLines {
		a.player.subLiveLines = nil
		a.player.subStatus = ""
	}
}

func (a *app) currentPlaybackProgressID() (id, kind string) {
	if lb := a.player.lookback; lb != nil && lb.CatchupURL != "" {
		if lb.ProgressID != "" {
			return lb.ProgressID, "catchup"
		}
		return "catchup:" + lb.CatchupURL, "catchup"
	}
	activeCh := a.activeRouteChannel()
	cfg := a.findConfigByID(a.player.configID)
	hdrID := ""
	if activeCh != nil {
		hdrID = source.SnapshotChannelWithSource(activeCh, cfg).RequestHeaderIdentity()
	}
	if fusion := activeCh.FusionIdentity(); fusion != "" {
		if a.player.isLocalFile {
			return fusion, "local"
		}
		if hdrID != "" {
			return fusion + "\x00" + hdrID, "network"
		}
		return fusion, "network"
	}
	if a.player.isLocalFile && a.player.localPath != "" {
		return "local:" + a.player.localPath, "local"
	}
	// Match the account requirements used to resolve a Stalker playback URL.
	cmd, portal, mac, _, _ := a.stalkerParamsForChannel(cfg, activeCh)
	if cmd != "" && portal != "" && mac != "" {
		return "stalker:" + portal + "\x00" + strings.ToLower(mac) + "\x00" + cmd, "network"
	}
	if u := a.activePlayerURL(); u != "" {
		if hdrID != "" {
			return "net:" + u + "\x00" + hdrID, "network"
		}
		return "net:" + u, "network"
	}
	return "", ""
}

func (a *app) loadPlaybackProgress(id string) (model.PlaybackProgress, bool) {
	saved, ok, err := a.store.GetPlaybackProgress(id)
	lb := a.player.lookback
	if err != nil || ok || lb == nil {
		return saved, err == nil && ok
	}
	legacyID := "catchup:" + lb.CatchupURL
	if legacyID == id {
		return saved, false
	}
	saved, ok, err = a.store.GetPlaybackProgress(legacyID)
	if err != nil {
		return saved, false
	}
	var matches []model.PlaybackProgress
	if lb.IsShift {
		for _, pattern := range legacyShiftProgressPatterns(legacyID) {
			rows, err := a.store.CatchupProgressByPrefix(pattern.prefix)
			if err != nil {
				continue
			}
			for _, row := range rows {
				timestamp, hasSuffix := strings.CutSuffix(strings.TrimPrefix(row.ID, pattern.prefix), pattern.suffix)
				if hasSuffix && isASCIIDigits(timestamp) {
					matches = append(matches, row)
				}
			}
		}
	}
	if !ok {
		for _, row := range matches {
			if !ok || row.UpdatedAt.After(saved.UpdatedAt) {
				saved, ok = row, true
			}
		}
	}
	if !ok {
		return saved, false
	}
	var duplicates []string
	for _, row := range matches {
		if row.ID != saved.ID {
			duplicates = append(duplicates, row.ID)
		}
	}
	if a.store.MigratePlaybackProgress(saved.ID, id, duplicates...) == nil {
		saved, ok, err = a.store.GetPlaybackProgress(id)
		return saved, err == nil && ok
	}
	return saved, true
}

type shiftProgressPattern struct {
	prefix string
	suffix string
}

func legacyShiftProgressPatterns(id string) []shiftProgressPattern {
	const param = "&lutc="
	base, fragment, hasFragment := strings.Cut(id, "#")
	idx := strings.LastIndex(base, param)
	if idx < 0 || !isASCIIDigits(base[idx+len(param):]) {
		return nil
	}
	prefix := base[:idx+len(param)]
	if !hasFragment {
		return []shiftProgressPattern{{prefix: prefix}}
	}
	patterns := []shiftProgressPattern{{prefix: prefix, suffix: "#" + fragment}}
	// Older URLs appended the shift parameters after the fragment.
	utc := max(strings.LastIndex(base[:idx], "?utc="), strings.LastIndex(base[:idx], "&utc="))
	if utc >= 0 {
		sep := "?"
		if strings.Contains(base[:utc], "?") || strings.Contains(fragment, "?") {
			sep = "&"
		}
		patterns = append(patterns, shiftProgressPattern{prefix: base[:utc] + "#" + fragment + sep + prefix[utc+1:]})
	}
	return patterns
}

func isASCIIDigits(s string) bool {
	return s != "" && strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) < 0
}

func (a *app) saveActivePlaybackProgress() {
	if a.player.isDLNAReceived || a.player.skipPlaybackProgress {
		return
	}
	attached := a.hasCurrentAttachedVideo()
	seek := a.player.pendingSeek
	if !a.settings.recordPlaybackProgress || a.store == nil || (!attached && seek == nil) {
		return
	}
	pos := a.currentPlayerPosition()
	var dur time.Duration
	if attached {
		dur = a.player.video.Duration()
	}
	if dur <= 0 && seek != nil {
		dur = seek.duration
	}
	id, kind := a.currentPlaybackProgressID()
	if id == "" {
		return
	}
	if seek == nil && a.player.resumeSec > 2 && !a.player.appliedResume {
		return
	}
	if pos <= 2*time.Second || (dur > 0 && dur-pos <= 5*time.Second) {
		_ = a.store.DeletePlaybackProgress(id)
		a.player.resumeSec = 0
		return
	}
	if !attached || dur <= 10*time.Second {
		return
	}
	_ = a.store.SavePlaybackProgress(model.PlaybackProgress{
		ID:          id,
		Kind:        kind,
		PositionSec: pos.Seconds(),
		DurationSec: dur.Seconds(),
		UpdatedAt:   time.Now(),
	})
}

func fileURLToLocalPath(rawURL string) (string, bool) {
	return fileURLToLocalPathForOS(rawURL, runtime.GOOS)
}

func parseWindowsExtendedFileURLForOS(rest, goos string) (string, bool) {
	s := rest
	if len(s) > len("localhost") && strings.EqualFold(s[:len("localhost")], "localhost") &&
		(s[len("localhost")] == '/' || s[len("localhost")] == '\\') {
		s = s[len("localhost"):]
	}
	var after string
	switch {
	case strings.HasPrefix(s, `/\\?\`):
		after = s[len(`/\\?\`):]
	case strings.HasPrefix(s, `\\?\`):
		after = s[len(`\\?\`):]
	case strings.HasPrefix(s, `/?/`):
		after = s[len(`/?/`):]
	case strings.HasPrefix(s, `?/`):
		after = s[len(`?/`):]
	case len(s) >= 5 && strings.EqualFold(s[:5], `/%3F/`):
		after = s[5:]
	case len(s) >= 4 && strings.EqualFold(s[:4], `%3F/`):
		after = s[4:]
	case strings.HasPrefix(s, `/\\`):
		tail := s[len(`/\\`):]
		if decoded, err := url.PathUnescape(tail); err == nil {
			tail = decoded
		}
		if tail == "" {
			return "", false
		}
		if goos == "windows" {
			return `\\` + strings.ReplaceAll(tail, "/", `\`), true
		}
		return "//" + strings.ReplaceAll(tail, `\`, "/"), true
	case strings.HasPrefix(s, `\\`):
		tail := s[len(`\\`):]
		if decoded, err := url.PathUnescape(tail); err == nil {
			tail = decoded
		}
		if tail == "" {
			return "", false
		}
		if goos == "windows" {
			return `\\` + strings.ReplaceAll(tail, "/", `\`), true
		}
		return "//" + strings.ReplaceAll(tail, `\`, "/"), true
	default:
		return "", false
	}
	if len(after) > 4 && strings.EqualFold(after[:3], "UNC") && (after[3] == '/' || after[3] == '\\') {
		tail := after[4:]
		if decoded, err := url.PathUnescape(tail); err == nil {
			tail = decoded
		}
		if tail == "" {
			return "", false
		}
		if goos == "windows" {
			return `\\` + strings.ReplaceAll(tail, "/", `\`), true
		}
		return "//" + strings.ReplaceAll(tail, `\`, "/"), true
	}
	if isWindowsDrivePath(after) {
		decoded := after
		if d, err := url.PathUnescape(after); err == nil {
			decoded = d
		}
		if goos == "windows" {
			return strings.ReplaceAll(decoded, "/", `\`), true
		}
		return strings.ReplaceAll(decoded, `\`, "/"), true
	}
	return "", false
}

func fileURLToLocalPathForOS(rawURL, goos string) (string, bool) {
	trimmed := strings.TrimRight(strings.TrimLeft(rawURL, " \t\r\n"), "\r\n")
	if len(trimmed) < len("file://") || !strings.EqualFold(trimmed[:len("file://")], "file://") {
		return "", false
	}
	rest := trimmed[len("file://"):]
	if extPath, ok := parseWindowsExtendedFileURLForOS(rest, goos); ok {
		return extPath, true
	}
	parseTarget := trimmed
	if isWindowsDrivePath(rest) && strings.Contains(rest, `\`) {
		parseTarget = "file://" + strings.ReplaceAll(rest, `\`, "/")
	}
	u, err := url.Parse(parseTarget)
	if err != nil || !strings.EqualFold(u.Scheme, "file") {
		return "", false
	}
	p := u.Path
	if isWindowsDrivePath(u.Host) {
		if p == "" {
			return "", false
		}
		drivePath := u.Host + p
		if goos == "windows" {
			return strings.ReplaceAll(drivePath, "/", `\`), true
		}
		return drivePath, true
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		if p == "" {
			return "", false
		}
		if goos == "windows" {
			return `\\` + u.Host + strings.ReplaceAll(p, "/", `\`), true
		}
		return "//" + u.Host + p, true
	}
	if p == "" {
		return "", false
	}
	if len(p) >= 3 && p[0] == '/' && isWindowsDrivePath(p[1:]) {
		if goos == "windows" {
			return strings.ReplaceAll(p[1:], "/", `\`), true
		}
	}
	if goos == "windows" && strings.EqualFold(u.Host, "localhost") {
		return `\\` + u.Host + strings.ReplaceAll(p, "/", `\`), true
	}
	if goos == "windows" {
		return strings.ReplaceAll(p, "/", `\`), true
	}
	return filepath.FromSlash(p), true
}

func isNativeVideoFileExt(p string) bool {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".mp4", ".m4v", ".mov":
		return true
	default:
		return false
	}
}

func (a *app) preferredDPIEnum() player.PreferredDPI {
	return player.ParsePreferredDPI(a.settings.preferredDPI)
}

func (a *app) activeRouteChannel() model.Channel {
	routes := a.currentPlayerRoutes()
	if len(routes) == 0 {
		return a.player.channel
	}
	idx := a.player.activeRoute
	if idx < 0 || idx >= len(routes) {
		idx = 0
	}
	return routes[idx]
}

func (a *app) restartPlayerPlayback() {
	a.saveActivePlaybackProgress()
	a.loadPlayerPlayback(true)
}

// startPlayerPlayback opens the current channel/route/catchup stream via RelayServer + native GPU ui/video.
func (a *app) startPlayerPlayback() {
	a.loadPlayerPlayback(false)
}

func (a *app) loadPlayerPlayback(restarting bool) {
	ch := a.player.channel
	if ch == nil {
		a.stopPlayerPlaybackHandles(true)
		return
	}
	rawURL := a.activePlayerURL()
	if a.player.lookback != nil && strings.TrimSpace(a.player.lookback.CatchupURL) != "" {
		rawURL = a.player.lookback.CatchupURL
	}
	if strings.TrimSpace(rawURL) == "" {
		rawURL = ""
	} else if !isWindowsDrivePath(rawURL) && !strings.HasPrefix(rawURL, "/") && !strings.HasPrefix(rawURL, `\\`) {
		rawURL = strings.TrimSpace(rawURL)
	}

	cfg := a.findConfigByID(a.player.configID)
	activeCh := a.activeRouteChannel()

	stalkerCmd, stalkerPortal, stalkerMAC, stalkerEndpoint, stalkerToken := "", "", "", "", ""
	if a.player.lookback == nil {
		stalkerCmd, stalkerPortal, stalkerMAC, stalkerEndpoint, stalkerToken = a.stalkerParamsForChannel(cfg, activeCh)
		if stalkerEndpoint != "" && source.CanonicalOrigin(stalkerEndpoint) != source.CanonicalOrigin(stalkerPortal) {
			stalkerEndpoint = ""
			stalkerToken = ""
		}
	}

	if rawURL == "" && stalkerCmd == "" {
		a.stopPlayerPlaybackHandles(true)
		a.player.statusHint = "当前频道缺少播放地址"
		a.player.loadErr = "播放地址为空"
		return
	}

	var restartPos, restartDur time.Duration
	wasAppliedResume := a.player.appliedResume
	if restarting && a.isCurrentMediaFinite(0) {
		restartPos = a.currentPlayerPosition()
		restartDur = a.effectivePlayerDuration()
	}

	// Retain loaded sidecar cues while canceling subtitle work from the old player.
	cues, subStatus := a.player.subCues, a.player.subStatus
	preserveCues := restarting && len(cues) > 0 && a.player.subSession == nil && !a.player.subFromEmbedded
	a.stopPlayerPlaybackHandles(a.settings.clearVideoOnSwitch)
	if restarting && restartDur > 0 {
		a.player.knownDuration = restartDur
	}
	if preserveCues {
		a.player.subCues = cues
		a.player.subStatus = subStatus
	}
	reqID := a.player.loadReqID
	a.player.loadStartedAt = time.Now()
	a.player.loading = true
	a.player.loadErr = ""
	a.player.failoverHandled = false
	a.player.seekPos = 0
	a.player.resumeSec = 0
	receivedMedia := a.isCurrentDLNAReceivedMedia()
	if receivedMedia && a.dlnaPendingSeek != nil {
		a.queuePlayerSeek(*a.dlnaPendingSeek)
		a.applyPlayerSeek(a.player.pendingSeek, a.player.knownDuration)
		a.reportDLNAReceivedPosition(a.player.pendingSeek.target, a.player.knownDuration)
	} else {
		if restartPos > 0 {
			a.queuePlayerSeek(restartPos)
			a.applyPlayerSeek(a.player.pendingSeek, restartDur)
		}
		if receivedMedia && (restartPos > 0 || restartDur > 0) {
			a.reportDLNAReceivedPosition(restartPos, restartDur)
		}
	}

	// Never classify Stalker/catch-up/provider-remote URLs or untrusted snapshots as local files (Round 16 P1-4).
	allowLocalOrigin := a.allowsLocalFileOrigin(a.player.configID, cfg, activeCh, rawURL, a.player.lookback != nil, stalkerCmd, localFileLaunchBuiltIn, a.player.trustedLocalFile)
	localPath, rawIsFile := fileURLToLocalPath(rawURL)
	rawIsBareLocal := !rawIsFile && strings.TrimSpace(rawURL) != "" && !isBuiltInNetworkStreamURL(rawURL)
	isFile := (rawIsFile || rawIsBareLocal) && allowLocalOrigin
	if (rawIsFile || rawIsBareLocal) && !allowLocalOrigin && stalkerCmd == "" {
		a.player.loading = false
		a.player.isLocalFile = false
		a.player.localPath = ""
		a.player.loadErr = "远程直播源不允许访问本地文件路径"
		a.player.statusHint = a.player.loadErr
		return
	}
	if rawIsBareLocal && isFile {
		localPath = rawURL
	}
	if !isFile {
		localPath = ""
	}
	a.player.isLocalFile = isFile
	a.player.localPath = localPath
	if a.player.playing {
		a.notePlayerInteraction()
	}

	recordProgress := !a.player.isDLNAReceived && !a.player.skipPlaybackProgress && a.settings.recordPlaybackProgress && a.store != nil
	if restarting && (restartPos > 0 || wasAppliedResume) {
		a.player.appliedResume = true
		if recordProgress {
			a.player.resumeSec = restartPos.Seconds()
		}
	} else if recordProgress {
		if progID, _ := a.currentPlaybackProgressID(); progID != "" {
			if saved, ok := a.loadPlaybackProgress(progID); ok && saved.PositionSec > 2 {
				a.player.resumeSec = saved.PositionSec
			}
		}
	}

	if a.player.lookback != nil {
		a.player.statusHint = "正在加载回看：" + a.player.lookback.ProgramTitle
	} else {
		a.player.statusHint = "正在连接直播流..."
	}

	if a.disableVideoOpen || !a.isLiveUI() {
		a.player.loading = false
		if a.player.lookback != nil {
			a.player.statusHint = "回看就绪：" + a.player.lookback.ProgramTitle
		} else {
			a.player.statusHint = "播放就绪"
		}
		return
	}

	ua, ref, hdrs := a.resolveChannelHeaders(cfg, activeCh)
	proxyURL, proxyErr := a.resolveProxyURLForChannel(cfg, activeCh)
	if proxyErr != nil {
		a.player.loading = false
		a.player.loadErr = proxyErr.Error()
		a.player.statusHint = "代理配置无效：" + proxyErr.Error()
		return
	}
	auto2SystemFallback := a.settings.defaultPlayer == "自动 2" && a.player.triedSystemFallback &&
		!a.player.triedEnhancedFallback && !a.player.triedCompatTranscode
	forceTransmux := !auto2SystemFallback && (a.settings.defaultPlayer == "增强播放器" ||
		a.settings.defaultPlayer == "自动 2" ||
		a.player.triedEnhancedFallback ||
		a.player.triedCompatTranscode)
	transcodeVideo := !auto2SystemFallback && a.player.triedCompatTranscode
	secondOpen := a.settings.secondOpen && !transcodeVideo
	effVideoFilters := a.settings.autoDeinterlace || a.player.qualityEnhance || a.player.frameInterp
	effectiveAudioDelay := a.player.audioOffsetM
	if a.settings.homePodMode {
		effectiveAudioDelay -= 200
	}
	isFinite := isFile || a.player.lookback != nil
	hwDecode := a.settings.hardwareDecode
	rtspTCP := a.settings.rtspOverTCP
	disableSysProxy := a.disableSystemProxyForChannel(cfg, activeCh)

	splitFusion := a.player.lookback == nil && isSplitFusionChannel(activeCh)
	if isFile && !splitFusion && isNativeVideoFileExt(localPath) && !forceTransmux && !effVideoFilters && effectiveAudioDelay == 0 && !a.player.audioTrackExplicit && a.player.audioTrackIdx == 0 {
		if _, statErr := os.Stat(localPath); statErr != nil {
			a.player.loading = false
			a.player.loadErr = "本地文件不存在：" + statErr.Error()
			a.player.statusHint = a.player.loadErr
			return
		}
		vp, err := video.Open(localPath)
		if err != nil {
			if a.settings.defaultPlayer != "系统播放器" && !a.player.triedEnhancedFallback {
				a.player.triedEnhancedFallback = true
				a.player.statusHint = "原生解码失败，正在切换增强引擎..."
				a.loadPlayerPlayback(restarting)
				return
			}
			a.player.loading = false
			a.player.loadErr = "打开本地视频失败：" + err.Error()
			a.player.statusHint = a.player.loadErr
			a.handlePlaybackFailure(reqID)
			return
		}
		a.attachVideoPlayer(vp, nil, nil, nil, localPath, ua, hdrs, proxyURL, hwDecode, rtspTCP, reqID)
		return
	}

	playTarget := rawURL
	if isFile {
		playTarget = localPath
		forceTransmux = true
	}

	fusionAudioURL := ""
	if splitFusion || (a.player.lookback == nil && strings.TrimSpace(activeCh[model.KeyIsFusion]) == "1") {
		if fv := activeCh[model.KeyFusionVideo]; strings.TrimSpace(fv) != "" {
			if path, ok := fileURLToLocalPath(fv); isFile && ok {
				playTarget = path
			} else {
				playTarget = strings.TrimSpace(fv)
			}
		}
		fusionAudioURL = strings.TrimSpace(activeCh[model.KeyFusionAudio])
	}

	client, clientErr := a.httpClientForChannel(cfg, activeCh)
	if clientErr != nil {
		a.player.loading = false
		a.player.loadErr = clientErr.Error()
		a.player.statusHint = "代理配置无效：" + clientErr.Error()
		return
	}
	timeoutSec := max(2, int(a.settings.playTimeout))
	loadCtx, cancel := context.WithTimeout(a.baseContext(), time.Duration(timeoutSec+12)*time.Second)
	a.player.loadCancel = cancel

	audioTrackIndex, explicitAudioTrack := a.player.audioTrackIdx, a.player.audioTrackExplicit
	opts := player.StreamOptions{
		URL:                   playTarget,
		Headers:               hdrs,
		UserAgent:             ua,
		Referer:               ref,
		ProxyURL:              proxyURL,
		DisableSystemProxy:    disableSysProxy,
		AllowLocalFile:        isFile,
		PreferredDPI:          a.preferredDPIEnum(),
		HLSPreselect:          a.settings.hlsVariantPreselect,
		HardwareDecode:        hwDecode,
		AutoDeinterlace:       a.settings.autoDeinterlace,
		QualityEnhance:        a.player.qualityEnhance,
		FrameInterp:           a.player.frameInterp,
		TranscodeVideo:        transcodeVideo,
		DeinterlaceDoubleRate: a.settings.deinterlaceDoubleRate,
		RTSPRedirect:          a.settings.rtspRedirect,
		RTSPOverTCP:           rtspTCP,
		AudioDelayMs:          effectiveAudioDelay,
		AudioTrackIndex:       audioTrackIndex,
		ExplicitAudioTrack:    explicitAudioTrack,
		IsFinite:              isFinite,
		ForceTransmux:         forceTransmux,
		SecondOpen:            secondOpen,
		MiniBufferTimeSec:     max(1, int(a.settings.miniBufferTime)),
		OptimizeMulticast:     a.settings.optimizeMulticast,
		Timeout:               time.Duration(timeoutSec) * time.Second,
		HTTPClient:            client,
	}
	if fusionAudioURL != "" {
		opts.AudioTrackIndex = 0
		opts.ExplicitAudioTrack = false
	}
	relaySrv := a.relaySrv
	openVideoURL := video.OpenURL
	if a.testOpenVideoURL != nil {
		openVideoURL = a.testOpenVideoURL
	}

	go func() {
		defer cancel()
		resolvedProbeTarget := playTarget
		mediaHdrs := hdrs
		if stalkerCmd != "" && stalkerPortal != "" && stalkerMAC != "" {
			sc := &source.StalkerClient{
				PortalURL: stalkerPortal,
				MAC:       stalkerMAC,
				Headers:   hdrs,
				Client:    client,
			}
			if stalkerEndpoint != "" && stalkerToken != "" {
				sc.SeedSession(stalkerEndpoint, stalkerToken)
			}
			resolvedURL, cErr := sc.CreateLink(loadCtx, stalkerCmd)
			if cErr != nil {
				a.dispatch(func() {
					if a.player.loadReqID != reqID {
						return
					}
					a.player.loadCancel = nil
					a.player.loading = false
					a.player.loadErr = cErr.Error()
					a.player.statusHint = "Stalker 解析播放地址失败：" + cErr.Error()
					a.handlePlaybackFailure(reqID)
				})
				return
			}
			portalOrigin := source.CanonicalOrigin(stalkerPortal)
			resolvedOrigin := source.CanonicalOrigin(resolvedURL)
			if portalOrigin == "" || resolvedOrigin != portalOrigin {
				mediaHdrs = source.StripCredentialHeaders(hdrs)
				opts.Headers = mediaHdrs
				opts.Referer = ""
			}
			opts.URL = resolvedURL
			opts.AllowLocalFile = false
			resolvedProbeTarget = resolvedURL
		}

		sess, err := relaySrv.StartSession(loadCtx, opts)
		var audioSess *player.Session
		var audioErr error
		if err == nil && fusionAudioURL != "" {
			aOpts := opts
			aOpts.URL = fusionAudioURL
			aOpts.AllowLocalFile = false
			if path, ok := fileURLToLocalPath(fusionAudioURL); isFile && ok {
				aOpts.URL = path
				aOpts.AllowLocalFile = true
			}
			aOpts.AudioDelayMs = 0
			aOpts.AutoDeinterlace = false
			aOpts.QualityEnhance = false
			aOpts.FrameInterp = false
			aOpts.DeinterlaceDoubleRate = false
			aOpts.AudioTrackIndex = audioTrackIndex
			aOpts.ExplicitAudioTrack = explicitAudioTrack
			audioSess, audioErr = relaySrv.StartSession(loadCtx, aOpts)
			if audioErr == nil && audioSess.RelayMode == "hls-proxy" {
				audioErr = checkFusionAudioRelay(loadCtx, audioSess.LocalURL)
			}
		}
		stopSessions := func() {
			if sess != nil {
				sess.Stop()
			}
			if audioSess != nil {
				audioSess.Stop()
			}
		}
		a.dispatch(func() {
			if a.player.loadReqID != reqID {
				stopSessions()
				return
			}
			a.player.loadCancel = nil
			if err != nil {
				stopSessions()
				a.player.loading = false
				a.player.loadErr = err.Error()
				a.player.statusHint = "播放启动失败：" + err.Error()
				a.handlePlaybackFailure(reqID)
				return
			}
			if audioErr != nil {
				stopSessions()
				a.failFusionAudioPlayback(reqID, "融合音轨启动失败", audioErr)
				return
			}
			vp, vErr := openVideoURL(sess.LocalURL)
			if vErr != nil {
				stopSessions()
				a.player.loading = false
				a.player.loadErr = vErr.Error()
				a.player.statusHint = "原生播放器打开失败：" + vErr.Error()
				a.handlePlaybackFailure(reqID)
				return
			}
			var audioVP *ui.VideoPlayer
			if audioSess != nil {
				var aErr error
				audioVP, aErr = openVideoURL(audioSess.LocalURL)
				if aErr != nil {
					vp.Close()
					stopSessions()
					a.failFusionAudioPlayback(reqID, "融合音轨打开失败", aErr)
					return
				}
			}
			a.attachVideoPlayer(vp, audioVP, sess, audioSess, resolvedProbeTarget, ua, mediaHdrs, proxyURL, hwDecode, rtspTCP, reqID)
		})
	}()
}

// A passthrough session starts before it connects to its origin.
func checkFusionAudioRelay(ctx context.Context, localURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, localURL, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("音轨中继返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

func (a *app) failFusionAudioPlayback(reqID uint64, message string, err error) {
	a.closeActiveVideosAndRelays()
	a.player.loading = false
	a.player.loadErr = message + "：" + err.Error()
	a.player.statusHint = a.player.loadErr
	a.handlePlaybackFailure(reqID)
}

func (a *app) stalkerParamsForChannel(cfg *model.Config, activeCh model.Channel) (cmd, portal, mac, endpoint, token string) {
	if activeCh == nil {
		return "", "", "", "", ""
	}
	cmd = strings.TrimSpace(activeCh[model.KeyStalkerCmd])
	if cmd == "" {
		return "", "", "", "", ""
	}
	cfgPortal, cfgMAC, cfgEndpoint, cfgToken := "", "", "", ""
	if cfg != nil && cfg.Type == model.ConfigTypeStalker {
		cfgPortal = strings.TrimSpace(cfg.RemoteURL)
		cfgMAC = strings.TrimSpace(cfg.Password)
		if cfg.MetaData != nil {
			cfgEndpoint = strings.TrimSpace(cfg.MetaData["endpoint"])
			cfgToken = strings.TrimSpace(cfg.MetaData["token"])
		}
	}
	portal = cfgPortal
	mac = cfgMAC
	endpoint = cfgEndpoint
	token = cfgToken

	overrodeSession := false
	if p := strings.TrimSpace(activeCh[model.KeyStalkerPortal]); p != "" {
		if p != cfgPortal {
			overrodeSession = true
		}
		portal = p
	}
	if m := strings.TrimSpace(activeCh[model.KeyStalkerMAC]); m != "" {
		if !strings.EqualFold(m, cfgMAC) {
			overrodeSession = true
		}
		mac = m
	}
	if ep := strings.TrimSpace(activeCh[model.KeyStalkerEndpt]); ep != "" {
		if ep != cfgEndpoint {
			overrodeSession = true
		}
		endpoint = ep
	}
	if overrodeSession {
		// Never pair a live config's session token with a saved channel snapshot's overridden
		// portal, MAC, or endpoint; let StalkerClient perform a fresh handshake instead.
		token = ""
	}
	if endpoint != "" && source.CanonicalOrigin(endpoint) != source.CanonicalOrigin(portal) {
		endpoint = ""
		token = ""
	}
	return cmd, portal, mac, endpoint, token
}

type videoPlayerFusionAdapter struct {
	*ui.VideoPlayer
	audioOnly bool
	mounted   *bool
}

func (v videoPlayerFusionAdapter) Ready() bool {
	if v.VideoPlayer.Ready() {
		return true
	}
	if v.audioOnly && v.mounted != nil && *v.mounted &&
		v.VideoPlayer.Err() == nil && !v.VideoPlayer.Buffering() &&
		(v.VideoPlayer.Position() > 0 || v.VideoPlayer.Duration() > 0) {
		return true
	}
	return false
}

func (v videoPlayerFusionAdapter) SetRate(r float64) {
	v.VideoPlayer.SetRate(r)
}

func (a *app) attachVideoPlayer(
	vp, audioVP *ui.VideoPlayer,
	sess, audioSess *player.Session,
	probeTarget, ua string,
	hdrs map[string]string,
	proxyURL string,
	hwDecode, rtspTCP bool,
	reqID uint64,
) {
	a.closeActiveVideosAndRelays()
	a.player.video = vp
	a.player.videoReqID = reqID
	a.player.videoAttachedURL = a.activePlayerURL()
	a.player.activeProbeURL = probeTarget
	a.player.fusionAudioVideo = audioVP
	a.player.fusionAudioMounted = false
	a.player.relaySess = sess
	a.player.fusionAudioRelaySess = audioSess
	a.player.videoAttachedAt = time.Now()
	a.player.videoStartPos = vp.Position()
	if !a.player.loadStartedAt.IsZero() {
		ms := time.Since(a.player.loadStartedAt).Milliseconds()
		if ms < 1 {
			ms = 1
		}
		a.player.connectLatencyMs = ms
	}
	a.player.loading = false
	a.player.loadErr = ""

	var startOffset time.Duration
	liveDur := vp.Duration()
	if liveDur > 0 {
		a.player.knownDuration = liveDur
	}
	effDur := a.effectivePlayerDuration()
	if seek := a.player.pendingSeek; seek != nil {
		if seek.needsApply {
			a.applyPlayerSeek(seek, effDur)
			startOffset = seek.target
		}
	}
	pos := a.currentPlayerPosition()
	if effDur > 0 {
		a.player.seekPos = min(1, max(0, pos.Seconds()/effDur.Seconds()))
	}
	if a.isCurrentDLNAReceivedMedia() {
		a.dlnaPendingSeek = nil
		a.reportDLNAReceivedPosition(pos, effDur)
	}

	rate := rateValues[a.player.rateIdx%len(rateValues)]
	vp.SetVolume(a.player.volume)
	vp.SetMuted(a.player.muted)
	vp.SetRate(rate)
	if audioVP != nil {
		vp.SetVolume(0)
		vp.SetMuted(false)
		audioVP.SetVolume(a.player.volume)
		audioVP.SetMuted(a.player.muted)
		audioVP.SetRate(rate)
		fe := player.NewFusionSyncEngine(
			videoPlayerFusionAdapter{VideoPlayer: vp},
			videoPlayerFusionAdapter{VideoPlayer: audioVP, audioOnly: true, mounted: &a.player.fusionAudioMounted},
		)
		fe.SetBaseRate(rate)
		fe.SetOffsetMs(a.player.audioOffsetM)
		fe.SetHomePodMode(a.settings.homePodMode)
		a.player.fusionEngine = fe
	}
	if a.player.playing {
		a.notePlayerInteraction()
		vp.Play()
		if audioVP != nil {
			audioVP.Play()
		}
	} else {
		vp.Pause()
		if audioVP != nil {
			audioVP.Pause()
		}
	}

	modeDesc := "硬件原生解码"
	if sess != nil {
		switch sess.RelayMode {
		case "ffmpeg-hls":
			modeDesc = "增强引擎 (FFmpeg HLS)"
		case "hls-proxy":
			modeDesc = "系统引擎 (本地代理)"
		}
	}
	if a.player.fusionEngine != nil {
		modeDesc += " · FusionSync"
	}
	if a.player.lookback != nil {
		a.player.statusHint = "回看中：" + a.player.lookback.ProgramTitle
	} else {
		a.player.statusHint = modeDesc
	}

	if a.hasDispatcher() {
		probeURL := probeTarget
		probeUA := ua
		probeHdrs := hdrs
		probeProxy := proxyURL
		relayMode := "direct"
		if sess != nil {
			relayMode = sess.RelayMode
		}
		activeCfg := a.findConfigByID(a.player.configID)
		activeCh := a.activeRouteChannel()
		disableSysProxy := a.disableSystemProxyForChannel(activeCfg, activeCh)
		probeDisableSysProxy := disableSysProxy
		if sess != nil && sess.LocalURL != "" && sess.RelayMode == "hls-proxy" {
			probeURL = sess.LocalURL
			probeUA = ""
			probeHdrs = nil
			probeProxy = ""
			probeDisableSysProxy = true
		} else if a.isLocalRelayTarget(probeURL) {
			probeDisableSysProxy = true
		}
		probeCacheKey := ""
		if strings.TrimSpace(activeCh.URL()) != "" {
			probeCacheKey = a.channelProbeCacheKey(activeCfg, activeCh)
		}
		selectedAudioTrack := a.player.audioTrackIdx

		probeCtx, probeCancel := context.WithTimeout(a.baseContext(), 8*time.Second)
		a.player.probeCancel = probeCancel
		go func() {
			defer probeCancel()
			var audioMetrics *player.StreamMetrics
			var probes sync.WaitGroup
			if audioSess != nil {
				probes.Go(func() {
					target, audioUA, audioHdrs, audioProxy := audioSess.OriginalURL, ua, hdrs, proxyURL
					disableAudioSysProxy := disableSysProxy
					if audioSess.RelayMode == "hls-proxy" && audioSess.LocalURL != "" {
						target, audioUA, audioHdrs, audioProxy = audioSess.LocalURL, "", nil, ""
						disableAudioSysProxy = true
					}
					audioMetrics, _ = player.ProbeStreamInfoWithProxyOpts(probeCtx, "", target, audioUA, audioHdrs, audioProxy, disableAudioSysProxy, rtspTCP)
				})
			}
			m, _ := player.ProbeStreamInfoWithProxyOpts(probeCtx, "", probeURL, probeUA, probeHdrs, probeProxy, probeDisableSysProxy, rtspTCP)
			probes.Wait()
			if m == nil && audioMetrics == nil {
				return
			}
			if m == nil {
				m = &player.StreamMetrics{}
			}
			if audioSess != nil {
				var tracks []player.TrackItem
				if audioMetrics != nil {
					tracks = audioMetrics.AudioTracks
				}
				m.SetAudioTracks(tracks, selectedAudioTrack)
			}
			m.RelayMode = relayMode
			m.HardwareDecode = hwDecode
			if probeCacheKey != "" && m.Width > 0 && m.Height > 0 && a.previewMgr != nil {
				a.previewMgr.SetResolution(probeCacheKey, m.Width, m.Height)
			}
			a.dispatch(func() {
				if a.player.loadReqID != reqID {
					return
				}
				a.player.metrics = m
				if a.player.subtitleMode == 1 && len(m.SubtitleTracks) > 0 && len(a.player.subCues) == 0 {
					a.extractEmbeddedSubtitlesAsync(probeURL, probeUA, probeHdrs, probeProxy, a.player.subTrackIdx, reqID, a.player.subGen)
				}
			})
		}()
	}

	if a.player.subtitleMode >= 2 && len(a.player.subCues) == 0 {
		if !a.player.playing && (a.isCurrentMediaFinite(0) || a.isCurrentDLNAReceivedMedia()) {
			a.stopLiveASRCapture(false)
			return
		}
		asrURL, asrUA, asrHdrs, asrProxy, asrTrackIdx := a.currentSubtitleStreamTarget(probeTarget, true)
		a.startLiveSubtitleSessionWithProxy(asrURL, asrUA, asrHdrs, asrProxy, asrTrackIdx, reqID, startOffset)
	}
}

func (a *app) isConfirmedAudioOnlyStream() bool {
	if a.player.relaySess != nil && a.player.relaySess.AudioOnly {
		return true
	}
	if a.player.metrics != nil && strings.TrimSpace(a.player.metrics.VideoCodec) == "" && strings.TrimSpace(a.player.metrics.AudioCodec) != "" {
		return true
	}
	if a.player.isLocalFile && a.player.localPath != "" {
		switch strings.ToLower(filepath.Ext(a.player.localPath)) {
		case ".mp3", ".aac", ".flac", ".wav", ".m4a", ".ogg", ".opus", ".wma":
			return true
		}
	}
	return false
}

func (a *app) firstFrameWatchdogDeadline() time.Duration {
	sec := max(5, int(a.settings.playTimeout)) + 3
	if sec < 8 {
		sec = 8
	}
	return time.Duration(sec) * time.Second
}

func (a *app) resetPlaybackFallbackState() {
	a.player.triedEnhancedFallback = false
	a.player.triedSystemFallback = false
	a.player.triedCompatTranscode = false
	a.player.compatTranscodeExhausted = false
}

func (a *app) handleNoVideoFrameEscalation(reqID uint64, reason string) {
	if a.player.loadReqID != reqID || a.player.failoverHandled {
		return
	}
	a.player.failoverHandled = true

	// Stage 1: If not yet running FFmpeg HLS transmux, escalate to FFmpeg Enhanced Engine (fMP4-HEVC / codec-aware).
	// In "自动 2" mode after Step 0b already fell back from normal FFmpeg to system, skip repeating normal FFmpeg.
	if a.settings.defaultPlayer != "系统播放器" && !a.player.triedEnhancedFallback &&
		!(a.settings.defaultPlayer == "自动 2" && a.player.triedSystemFallback) &&
		(a.player.relaySess == nil || a.player.relaySess.RelayMode != "ffmpeg-hls") {
		a.player.triedEnhancedFallback = true
		a.player.statusHint = reason + "，正在切换增强引擎重试..."
		a.restartPlayerPlayback()
		return
	}
	// Stage 2: Force H.264 yuv420p software-compatible transcoding with full probe (SecondOpen=false).
	if a.settings.defaultPlayer != "系统播放器" && !a.player.triedCompatTranscode && !a.player.compatTranscodeExhausted {
		a.player.triedEnhancedFallback = true
		a.player.triedCompatTranscode = true
		a.player.statusHint = reason + "，正在切换兼容转码模式 (H.264)..."
		a.restartPlayerPlayback()
		return
	}
	// Stage 3: Exhausted escalation on current route; fall back to normal failure routing (alternate route / error).
	a.player.failoverHandled = false
	a.player.loadErr = reason + "（已尝试兼容转码，仍无法解码画面）"
	a.player.statusHint = a.player.loadErr
	a.handlePlaybackFailure(reqID)
}

func (a *app) handlePlaybackFailure(reqID uint64) {
	if a.player.loadReqID != reqID || a.player.failoverHandled {
		return
	}
	a.player.failoverHandled = true

	// 0. In "自动 1" mode (when enhancedSystemPlayer lab switch is on), fall back to FFmpeg Enhanced Engine.
	if a.settings.defaultPlayer == "自动 1" && a.settings.enhancedSystemPlayer && !a.player.triedEnhancedFallback && (a.player.relaySess == nil || a.player.relaySess.RelayMode != "ffmpeg-hls") {
		a.player.triedEnhancedFallback = true
		a.player.statusHint = "系统引擎异常，自动切换至增强引擎重试..."
		a.restartPlayerPlayback()
		return
	}
	// 0b. In "自动 2" mode, reverse-fallback from FFmpeg Enhanced Engine to system/proxy playback once.
	if a.settings.defaultPlayer == "自动 2" && !a.player.triedSystemFallback && (a.player.relaySess == nil || a.player.relaySess.RelayMode == "ffmpeg-hls") {
		if a.player.triedCompatTranscode {
			a.player.compatTranscodeExhausted = true
		}
		a.player.triedSystemFallback = true
		a.player.triedEnhancedFallback = false
		a.player.triedCompatTranscode = false
		a.player.statusHint = "增强引擎异常，自动切换至系统引擎重试..."
		a.restartPlayerPlayback()
		return
	}
	// 0c. If an active FFmpeg HLS relay failed at runtime before trying full H.264 compatibility transcode, escalate once.
	if a.settings.defaultPlayer != "系统播放器" && !a.player.triedCompatTranscode && !a.player.compatTranscodeExhausted &&
		a.player.relaySess != nil && a.player.relaySess.RelayMode == "ffmpeg-hls" {
		a.player.triedEnhancedFallback = true
		a.player.triedCompatTranscode = true
		a.player.statusHint = "增强引擎异常，正在切换兼容转码模式 (H.264)..."
		a.restartPlayerPlayback()
		return
	}

	// 1. Try next alternate route (subChannels) automatically.
	routes := a.currentPlayerRoutes()
	if a.player.lookback == nil && a.player.activeRoute+1 < len(routes) {
		a.saveActivePlaybackProgress()
		a.player.activeRoute++
		a.syncActiveRouteFusionOffset()
		a.resetPlaybackFallbackState()
		a.player.statusHint = fmt.Sprintf("当前线路异常，自动切换至线路 %d/%d...", a.player.activeRoute+1, len(routes))
		hadEPG := a.player.epgResult != nil
		a.player.epgResult = nil
		a.startPlayerPlayback()
		if a.isLiveUI() || (hadEPG && a.hasDispatcher()) {
			a.loadPlayerEPGAsync()
		}
		return
	}

	// 2. If enabled, advance to next channel (bounded to one full playlist pass).
	if a.settings.autoPlayNext && len(a.player.playlist) > 1 && a.player.autoNextHops+1 < len(a.player.playlist) {
		a.player.autoNextHops++
		a.switchPlayerChannelInternal(1, false, true)
	}
}

func hasHeaderCredentials(hdrs map[string]string) bool {
	return source.HasCredentialHeaders(hdrs)
}

func (a *app) isLocalRelayTarget(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	if a.player.relaySess != nil && a.player.relaySess.LocalURL != "" && trimmed == a.player.relaySess.LocalURL {
		return true
	}
	if a.player.fusionAudioRelaySess != nil && a.player.fusionAudioRelaySess.LocalURL != "" && trimmed == a.player.fusionAudioRelaySess.LocalURL {
		return true
	}
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "http") {
		return false
	}
	host := u.Hostname()
	if host != "127.0.0.1" && host != "::1" && !strings.EqualFold(host, "localhost") {
		return false
	}
	return strings.HasPrefix(u.Path, "/proxy/") || strings.HasPrefix(u.Path, "/hls/")
}

func (a *app) extractEmbeddedSubtitlesAsync(mediaTarget, ua string, hdrs map[string]string, proxyURL string, trackIdx int, reqID, subGen uint64) {
	if !a.hasDispatcher() {
		return
	}
	ctx, cancel := context.WithCancel(a.baseContext())
	if a.player.subEmbedCancel != nil {
		a.player.subEmbedCancel()
	}
	a.player.subEmbedCancel = cancel
	a.player.subFromEmbedded = true
	relaySrv := a.relaySrv
	disableSysProxy := a.disableSystemProxyForChannel(a.findConfigByID(a.player.configID), a.activeRouteChannel())
	targetIsLocalRelay := a.isLocalRelayTarget(mediaTarget)
	go func() {
		defer cancel()
		target := mediaTarget
		effUA := ua
		effHdrs := hdrs
		effProxy := proxyURL
		effDisableSysProxy := disableSysProxy || targetIsLocalRelay
		lower := strings.ToLower(strings.TrimSpace(target))
		if (strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")) && hasHeaderCredentials(hdrs) {
			if relaySrv == nil {
				a.dispatch(func() {
					if a.player.loadReqID != reqID || a.player.subGen != subGen {
						return
					}
					if len(a.player.subCues) == 0 {
						a.player.subStatus = "内嵌字幕提取失败：本地同源代理不可用"
					}
				})
				return
			}
			upSess, sErr := relaySrv.StartHTTPProxySession(ctx, player.StreamOptions{
				URL:                target,
				Headers:            hdrs,
				UserAgent:          ua,
				ProxyURL:           proxyURL,
				DisableSystemProxy: disableSysProxy,
				HLSPreselect:       false,
				Timeout:            10 * time.Second,
			})
			if sErr != nil {
				a.dispatch(func() {
					if a.player.loadReqID != reqID || a.player.subGen != subGen {
						return
					}
					if len(a.player.subCues) == 0 {
						a.player.subStatus = "内嵌字幕提取失败：" + sErr.Error()
					}
				})
				return
			}
			defer upSess.Stop()
			target = upSess.LocalURL
			effUA = ""
			effHdrs = nil
			effProxy = ""
			effDisableSysProxy = true
		}
		err := subtitle.StreamEmbeddedSubtitlesWithOptions(ctx, "", target, effUA, effHdrs, effProxy, effDisableSysProxy, trackIdx, func(cue subtitle.Cue) {
			a.dispatch(func() {
				if a.player.loadReqID != reqID || a.player.subGen != subGen {
					return
				}
				a.player.subCues = append(a.player.subCues, cue)
				a.player.subStatus = fmt.Sprintf("已载入内嵌字幕（%d 条）", len(a.player.subCues))
			})
		})
		if err != nil && !errors.Is(err, context.Canceled) {
			a.dispatch(func() {
				if a.player.loadReqID != reqID || a.player.subGen != subGen {
					return
				}
				if len(a.player.subCues) == 0 {
					a.player.subStatus = "内嵌字幕提取失败：" + err.Error()
				}
			})
		}
	}()
}

func (a *app) importSidecarSubtitleAsync() {
	if !a.hasDispatcher() {
		return
	}
	reqID := a.player.loadReqID
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Title: "选择外挂字幕文件",
			Filters: []mygo.FileFilter{
				{Name: "字幕文件 (SRT / WebVTT / ASS)", Extensions: []string{"srt", "vtt", "ass", "ssa"}},
			},
		})
		if err != nil || len(paths) == 0 {
			return
		}
		a.loadSidecarSubtitleFile(paths[0], reqID)
	}()
}

func (a *app) loadSidecarSubtitleFile(path string, reqID uint64) {
	raw, readErr := os.ReadFile(path)
	var cues []subtitle.Cue
	if readErr == nil {
		cues = subtitle.ParseAutoBytes(raw)
	}
	a.dispatch(func() {
		if a.player.loadReqID != reqID {
			return
		}
		if readErr != nil {
			a.setNotice("读取字幕文件失败："+readErr.Error(), true)
			return
		}
		if len(cues) == 0 {
			a.setNotice("未在字幕文件中解析到有效字幕条", true)
			return
		}
		a.stopPlayerSubtitles()
		a.player.subCues = cues
		if a.player.subtitleMode == 0 {
			a.player.subtitleMode = 1
		}
		a.player.subStatus = fmt.Sprintf("已加载外挂字幕：%s（%d 条）", filepath.Base(path), len(cues))
		a.setNotice(a.player.subStatus, false)
	})
}

func (a *app) selectedASRModelID() string {
	switch strings.TrimSpace(a.settings.asrModelName) {
	case "":
		// Preserve legacy empty-struct default for unit tests that construct &app{} without defaultSettings().
		return "mandarin"
	case "未选择":
		return ""
	case "中文流式":
		return "mandarin"
	case "英语流式":
		return "english"
	case "粤语":
		return "cantonese"
	case "日语":
		return "japanese"
	case "韩语":
		return "korean"
	case "西班牙语":
		return "spanish"
	case "德语":
		return "german"
	case "法语":
		return "french"
	default:
		return ""
	}
}

func (a *app) handleLiveTranslationError(reqID, subGen uint64, err error) {
	if err == nil {
		return
	}
	a.dispatch(func() {
		if a.player.loadReqID != reqID || a.player.subGen != subGen || !a.settings.validateTranslation {
			return
		}
		a.player.subStatus = "字幕翻译异常：" + err.Error()
	})
}

func (a *app) startLiveSubtitleSession(streamURL, ua string, hdrs map[string]string, audioTrackIdx int, reqID uint64) {
	a.startLiveSubtitleSessionWithProxy(streamURL, ua, hdrs, "", audioTrackIdx, reqID, 0)
}

func (a *app) startLiveSubtitleSessionWithProxy(streamURL, ua string, hdrs map[string]string, proxyURL string, audioTrackIdx int, reqID uint64, startOffset time.Duration) {
	a.stopPlayerSubtitles()
	if streamURL == "" || !a.hasDispatcher() {
		return
	}
	subGen := a.player.subGen
	a.syncSubtitleTranslator()
	var tr *subtitle.Translator
	if a.player.subtitleMode == 3 {
		tr = a.subTranslator
	}
	progTitle := ""
	if cur := a.currentLiveEPGProgramme(); cur != nil {
		progTitle = cur.Title
	}
	mediaCtx := subtitle.MediaContext{
		ChannelName:  a.player.channel.Name(),
		Category:     a.player.channel.Group(),
		ProgramTitle: progTitle,
	}
	modelID := a.selectedASRModelID()
	disableSysProxy := a.disableSystemProxyForChannel(a.findConfigByID(a.player.configID), a.activeRouteChannel())
	if a.isLocalRelayTarget(streamURL) {
		disableSysProxy = true
	}

	finite := a.isCurrentMediaFinite(0)

	sess := subtitle.NewLiveASRSession(subtitle.LiveASRConfig{
		ModelID:            modelID,
		StreamURL:          streamURL,
		IsFinite:           finite,
		StartOffset:        startOffset,
		UserAgent:          ua,
		Headers:            hdrs,
		ProxyURL:           proxyURL,
		DisableSystemProxy: disableSysProxy,
		AudioTrackIndex:    audioTrackIdx,
		ChunkSeconds:       4,
		Translator:         tr,
		Media:              mediaCtx,
		OnTranslationError: func(err error) {
			a.handleLiveTranslationError(reqID, subGen, err)
		},
	}, func(line subtitle.LiveSubtitleLine) {
		a.dispatch(func() {
			if a.player.loadReqID != reqID || a.player.subGen != subGen {
				return
			}
			if line.Translated != "" && a.subTranslator != nil && line.TranslationGen != 0 && line.TranslationGen != a.subTranslator.ConfigVersion() {
				line.Translated = ""
				line.TranslationGen = 0
			}
			if n := len(a.player.subLiveLines); n > 0 && a.player.subLiveLines[n-1].ID == line.ID {
				a.player.subLiveLines[n-1] = line
			} else {
				a.player.subLiveLines = append(a.player.subLiveLines, line)
				if len(a.player.subLiveLines) > 3 {
					a.player.subLiveLines = a.player.subLiveLines[len(a.player.subLiveLines)-3:]
				}
			}
			a.player.subStatus = ""
		})
	})
	a.player.subSession = sess
	a.player.subSessionFinite = finite
	if modelID == "" {
		a.player.subStatus = "未选择模型或模型未安装"
		a.setNotice("未选择模型或模型未安装", true)
		return
	}
	ctx, cancel := context.WithCancel(a.baseContext())
	a.player.subASRCancel = cancel
	a.player.subStatus = "AI 实时字幕监听中..."

	go func() {
		err := sess.Run(ctx)
		if err == nil || errors.Is(err, context.Canceled) {
			return
		}
		a.dispatch(func() {
			if a.player.loadReqID != reqID || a.player.subGen != subGen {
				return
			}
			if errors.Is(err, subtitle.ErrASRBackendUnavailable) {
				a.player.subStatus = "本地语音识别未安装（可在设置中下载模型，或加载本地/内嵌字幕进行翻译）"
			} else {
				a.player.subStatus = "实时字幕错误：" + err.Error()
			}
		})
	}()
}

func (a *app) loadPlayerEPGAsync() {
	a.loadPlayerEPGAsyncWithForce(false)
}

func (a *app) mergeEPGMembers(cfg *model.Config, ch model.Channel) ([]*model.Config, map[string]*model.Config) {
	if cfg == nil || cfg.Type != model.ConfigTypeMerge {
		return nil, nil
	}
	byID := make(map[string]*model.Config, len(cfg.MergeSourceIDs))
	members := make([]*model.Config, 0, len(cfg.MergeSourceIDs))
	ownerID := ch[model.KeyMergeSourceID]
	var owner *model.Config
	// Merges saved before route provenance was recorded still have the member playlists.
	routeURL, tvgID, fusion := ch.URL(), ch.TvgID(), ch.FusionIdentity()
	matchesRoute := func(candidate model.Channel) bool {
		return routeURL != "" && candidate.URL() == routeURL && candidate.TvgID() == tvgID && candidate.FusionIdentity() == fusion
	}
	for _, id := range cfg.MergeSourceIDs {
		member := a.findConfigByID(id)
		if member == nil || member.Archive || byID[id] != nil {
			continue
		}
		byID[id] = member
		effective := a.withEffectiveEPGHeaders(member)
		if ownerID == "" {
			for _, candidate := range member.Channels {
				if matchesRoute(candidate) || slices.ContainsFunc(candidate.SubChannels(), matchesRoute) {
					ownerID = id
					ch[model.KeyMergeSourceID] = id
					break
				}
			}
		}
		if id == ownerID {
			owner = effective
		} else {
			members = append(members, effective)
		}
	}
	if owner != nil {
		members = append([]*model.Config{owner}, members...)
	}
	return members, byID
}

// loadPlayerEPGAsyncWithForce fetches programmes in source priority order using resolved headers and proxy settings.
func (a *app) loadPlayerEPGAsyncWithForce(forceRefresh bool) {
	if !a.settings.enableEPG || a.epgMgr == nil || a.player.channel == nil || !a.hasDispatcher() {
		return
	}
	if a.player.channel[model.KeySkipGlobalHeaders] == "1" {
		return
	}
	a.invalidatePendingEPG()
	reqID := a.player.epgReqID
	cfg := a.findConfigByID(a.player.configID)
	effCfg := a.withEffectiveEPGHeaders(cfg)
	activeCh := a.activeRouteChannel()
	if activeCh == nil {
		activeCh = a.player.channel
	}
	ch := activeCh.Clone()
	var legacyOwner *model.Config
	stalkerCmd, _, _, _, _ := a.stalkerParamsForChannel(nil, ch)
	det := source.DetectURL(ch.URL())
	if cfg != nil && cfg.Type == model.ConfigTypeMerge && stalkerCmd == "" &&
		(strings.TrimSpace(ch[model.KeyStreamID]) != "" || det.Kind == source.URLKindXtreamChannel) &&
		strings.TrimSpace(ch[model.KeyXtreamServer]) == "" && strings.TrimSpace(ch[model.KeyXtreamUser]) == "" && strings.TrimSpace(ch[model.KeyXtreamPass]) == "" {
		legacyOwner = a.findLegacyXtreamOwner(cfg, ch)
		if legacyOwner != nil {
			ch[model.KeyXtreamServer] = strings.TrimSpace(legacyOwner.RemoteURL)
			ch[model.KeyXtreamUser] = strings.TrimSpace(legacyOwner.Username)
			ch[model.KeyXtreamPass] = strings.TrimSpace(legacyOwner.Password)
			if strings.TrimSpace(ch[model.KeyStreamID]) == "" {
				ch[model.KeyStreamID] = det.StreamID
			}
		}
	}
	members, memberConfigs := a.mergeEPGMembers(cfg, ch)
	sources := epg.BuildSourcePriorityWithMergeMembers(
		effCfg,
		ch,
		members,
		a.settings.epgDefaultURL,
		a.settings.epgBackupURL1,
		a.settings.epgBackupURL2,
		a.settings.epgBackupURL3,
	)
	var globalHdrs map[string]string
	globalUA := defaultPlatformUserAgent()
	if activeCh == nil || activeCh[model.KeySkipGlobalHeaders] != "1" {
		globalHdrs = source.ParseCustomHeaders(a.settings.customHTTPHeaders)
		globalUA = a.resolveUA(a.settings.customUserAgent)
	}
	if len(sources) == 0 {
		a.player.epgResult = &epg.LookupResult{}
		return
	}
	type requestScope struct {
		cfg        *model.Config
		configOnly bool
	}
	type requestTransport struct {
		client             *http.Client
		err                error
		proxyURL           string
		disableSystemProxy bool
	}
	transports := make(map[requestScope]requestTransport)
	for i := range sources {
		spec := &sources[i]
		scope := requestScope{cfg: cfg}
		route := activeCh
		switch {
		case spec.MergeMemberID != "":
			scope.cfg = memberConfigs[spec.MergeMemberID]
			if spec.MergeMemberID != ch[model.KeyMergeSourceID] {
				scope.configOnly = true
				route = nil
			}
		case spec.FromConfig && cfg != nil && cfg.Type == model.ConfigTypeMerge:
			scope.configOnly = true
			route = nil
		case !spec.FromConfig && spec.Kind == "xtream" && legacyOwner != nil:
			scope.cfg = legacyOwner
			ua, _, headers := a.resolveChannelHeaders(legacyOwner, activeCh)
			headers["User-Agent"] = ua
			spec.Headers = headers
		}
		if len(spec.Headers) == 0 {
			m := make(map[string]string, len(globalHdrs)+1)
			if globalUA != "" {
				m["User-Agent"] = globalUA
			}
			if !spec.FromConfig {
				for k, v := range globalHdrs {
					if strings.EqualFold(k, "User-Agent") {
						v = a.resolveUA(v)
					}
					m[k] = v
				}
			}
			spec.Headers = m
		}
		transport, ok := transports[scope]
		if !ok {
			transport.proxyURL, transport.err = a.resolveProxyURLForChannel(scope.cfg, route)
			if transport.err == nil {
				transport.client, transport.err = a.httpClientForChannel(scope.cfg, route)
			}
			transport.disableSystemProxy = a.disableSystemProxyForChannel(scope.cfg, route)
			transports[scope] = transport
		}
		spec.Client, spec.ClientErr = transport.client, transport.err
		spec.ForceRefresh = forceRefresh
		if transport.proxyURL != "" {
			spec.TransportKey = "proxy:" + transport.proxyURL
		} else if transport.disableSystemProxy {
			spec.TransportKey = "direct"
		}
	}
	ctx, cancel := context.WithTimeout(a.baseContext(), 20*time.Second)
	a.player.epgCancel = cancel
	a.player.epgLoading = true

	go func() {
		defer cancel()
		for i := range sources {
			spec := &sources[i]
			if spec.TransportKey != "" || spec.ClientErr != nil {
				continue
			}
			snap := source.CaptureSystemProxySnapshot()
			rawURL := spec.URL
			spec.TransportKey = snap.TransportKey(rawURL)
			spec.CacheValid = func() bool { return snap.CacheValid(rawURL) }
			spec.NativeHops = snap.ObservedNativeHops
			spec.ValidateHops = snap.ValidateNativeHops
			if spec.Client != nil {
				if tr, ok := spec.Client.Transport.(*http.Transport); ok {
					client := *spec.Client
					cloned := tr.Clone()
					cloned.Proxy = snap.ProxyFunc()
					client.Transport = cloned
					spec.Client = &client
					defer cloned.CloseIdleConnections()
				}
			}
		}
		res := a.epgMgr.Lookup(ctx, nil, ch, sources, time.Now())
		a.dispatch(func() {
			if a.player.epgReqID != reqID {
				return
			}
			a.player.epgLoading = false
			a.player.epgCancel = nil
			a.player.epgResult = &res
		})
	}()
}

func (a *app) currentLiveEPGProgramme() *epg.Programme {
	cur, _ := a.currentAndNextLiveEPG()
	return cur
}

func (a *app) currentAndNextLiveEPG() (*epg.Programme, *epg.Programme) {
	if a.player.epgResult == nil || len(a.player.epgResult.Programs) == 0 {
		return nil, nil
	}
	return epg.FindNowNext(a.player.epgResult.Programs, time.Now())
}

func catchupConfigDefaults(cfg *model.Config, ch model.Channel) (mode, template string) {
	if cfg != nil && !source.IsDetachedSourceSnapshot(cfg, ch) {
		return cfg.Catchup, cfg.CatchupSource
	}
	return "", ""
}

func (a *app) startCatchupPlayback(prog epg.Programme) {
	a.startCatchupPlaybackWithEffectiveStop(prog, prog.Stop)
}

func (a *app) startCatchupPlaybackWithEffectiveStop(prog epg.Programme, effStop time.Time) bool {
	ch := a.activeRouteChannel()
	if ch == nil {
		return false
	}
	cfg := a.findConfigByID(a.player.configID)
	cfgCatchup, cfgSource := catchupConfigDefaults(cfg, ch)
	now := time.Now()
	resolvedStop := prog.Stop
	if resolvedStop.IsZero() {
		resolvedStop = effStop
	}
	urlEnd := resolvedStop
	if urlEnd.IsZero() {
		urlEnd = now
	}
	u, ok := player.BuildCatchupURL(ch, cfgCatchup, cfgSource, prog.Start, urlEnd, a.settings.lookBackReplacePLTV)
	if !ok {
		a.setNotice("当前频道未配置回看规则 (catchup-source)", true)
		return false
	}
	a.saveActivePlaybackProgress()
	a.resetPlaybackFallbackState()
	a.player.autoNextHops = 0
	mode, template := ch.CatchupRule(cfgCatchup, cfgSource)
	var progressID string
	if !prog.Start.IsZero() {
		route := ch.URL()
		if route == "" {
			route = ch.Key()
		}
		var origStopUnix int64
		if !prog.Stop.IsZero() {
			origStopUnix = prog.Stop.Unix()
		}
		// Key off the programme's own explicit stop (0 when open-ended in the guide),
		// title, and description: distinct entries sharing a start time stay isolated,
		// while an open-ended entry keeps a stable ID when a later EPG refresh infers
		// an effective stop from a newly added subsequent programme.
		progressID = fmt.Sprintf(
			"catchup:programme:%q|%d|%d|%q|%q|%q|%q",
			route, prog.Start.Unix(), origStopUnix,
			strings.TrimSpace(prog.Title), strings.TrimSpace(prog.Desc),
			mode, template,
		)
	}
	a.player.lookback = &player.LookBackSession{
		ChannelKey:          ch.Key(),
		ProgramTitle:        prog.Title,
		ProgramStart:        prog.Start,
		ProgramEnd:          resolvedStop,
		CatchupURL:          u,
		ProgressID:          progressID,
		IsShift:             mode == "shift" && template == "",
		FollowsLiveTimeline: resolvedStop.IsZero() || resolvedStop.After(now),
	}
	a.startPlayerPlayback()
	return true
}

func (a *app) exitCatchupToLive() {
	if a.player.lookback == nil {
		return
	}
	a.saveActivePlaybackProgress()
	a.player.lookback = nil
	a.resetPlaybackFallbackState()
	a.player.autoNextHops = 0
	a.startPlayerPlayback()
}

func (a *app) handleCatchupPlaybackEnded() {
	lb := a.player.lookback
	if lb == nil {
		return
	}
	now := time.Now()
	if lb.FollowsLiveTimeline || lb.ProgramEnd.IsZero() || !lb.ProgramEnd.Before(now) {
		a.exitCatchupToLive()
		return
	}
	if a.player.epgResult != nil && len(a.player.epgResult.Programs) > 0 {
		progs := a.player.epgResult.Programs
		bestIdx := -1
		for i, prog := range progs {
			if prog.Start.IsZero() || prog.Start.Before(lb.ProgramEnd) || prog.Start.After(now) {
				continue
			}
			if bestIdx < 0 || prog.Start.Before(progs[bestIdx].Start) {
				bestIdx = i
			}
		}
		if bestIdx >= 0 {
			next := progs[bestIdx]
			effStop := epg.EffectiveStop(progs, bestIdx)
			if a.startCatchupPlaybackWithEffectiveStop(next, effStop) {
				return
			}
		}
	}
	a.exitCatchupToLive()
}

func (a *app) addEPGProgrammeToCalendarAsync(channelName string, prog epg.Programme, effStop time.Time) {
	if !a.hasDispatcher() {
		return
	}
	openFn := openEPGCalendarFile
	if openFn == nil {
		openFn = epg.OpenICSFile
	}
	go func() {
		path, err := epg.WriteProgrammeICSFile("", channelName, prog, effStop)
		if err != nil {
			a.dispatch(func() {
				a.setNotice(i18n.T(a.settings.language, "生成日历提醒失败：")+err.Error(), true)
			})
			return
		}
		if err := openFn(path); err != nil {
			a.dispatch(func() {
				a.setNotice(i18n.T(a.settings.language, "打开系统日历失败：")+err.Error(), true)
			})
			return
		}
		a.dispatch(func() {
			sep := "："
			if i18n.ResolveLanguage(a.settings.language) == i18n.LangEn {
				sep = ": "
			}
			a.setNotice(i18n.T(a.settings.language, "已在日历中打开提醒")+sep+prog.Title, false)
		})
	}()
}

func (a *app) activeRouteFusionCalibrationKey(ch model.Channel) string {
	if ch == nil {
		ch = a.player.channel
	}
	if ch == nil {
		return ""
	}
	key := ch.Key()
	if idx := a.player.activeRoute; idx > 0 {
		routes := a.currentPlayerRoutes()
		if idx >= len(routes) || routes[idx] == nil {
			return key
		}
		for i, route := range routes {
			if i != idx && route != nil && route.Key() == key {
				// Routes can use the same video URL with different audio or delays.
				return key + ":" + source.RouteFingerprint(ch)
			}
		}
	}
	return key
}

func (a *app) syncActiveRouteFusionOffset() {
	ch := a.activeRouteChannel()
	if ch == nil {
		ch = a.player.channel
	}
	a.player.audioOffsetM = channelDefaultFusionAudioOffsetMs(ch)
	if a.store != nil {
		if key := a.activeRouteFusionCalibrationKey(ch); key != "" {
			if cal, ok, err := a.store.GetFusionCalibration(key); err == nil && ok {
				a.player.audioOffsetM = clampFusionAudioOffsetMs(cal.AudioDelayMs)
			}
		}
	}
}

func (a *app) saveFusionCalibrationOffset() {
	if a.player.fusionEngine != nil {
		a.player.fusionEngine.SetOffsetMs(a.player.audioOffsetM)
		a.player.fusionEngine.SetHomePodMode(a.settings.homePodMode)
	}
	if a.store == nil {
		return
	}
	key := a.activeRouteFusionCalibrationKey(a.activeRouteChannel())
	if key == "" {
		return
	}
	_ = a.store.SaveFusionCalibration(model.FusionCalibration{
		ChannelKey:   key,
		AudioDelayMs: a.player.audioOffsetM,
		UpdatedAt:    time.Now(),
	})
}

func (a *app) startDLNADiscoveryAsync() {
	a.cancelDLNADiscovery()
	scanID := a.player.dlnaScanReqID
	a.player.dlnaScanning = true
	a.player.dlnaScanErr = ""
	if !a.hasDispatcher() {
		a.player.dlnaScanning = false
		return
	}
	ctx, cancel := context.WithTimeout(a.baseContext(), 5*time.Second)
	a.player.dlnaScanCancel = cancel
	client := a.dlnaDirectHTTPClient()
	go func() {
		defer cancel()
		devs, err := dlna.Discover(ctx, client, 4*time.Second)
		a.dispatch(func() {
			if a.player.dlnaScanReqID != scanID {
				return
			}
			a.player.dlnaScanning = false
			a.player.dlnaScanCancel = nil
			a.player.dlnaDevices = devs
			if err != nil && !errors.Is(err, context.Canceled) {
				a.player.dlnaScanErr = err.Error()
			}
		})
	}()
}

func (a *app) castToDLNADeviceAsync(dev dlna.Device) {
	if a.dlnaCtrl == nil || !a.hasDispatcher() {
		return
	}
	rawURL := a.activePlayerURL()
	if a.player.lookback != nil && a.player.lookback.CatchupURL != "" {
		rawURL = a.player.lookback.CatchupURL
	}
	activeCh := a.activeRouteChannel()
	isFusion := a.player.lookback == nil && activeCh != nil &&
		(strings.TrimSpace(activeCh[model.KeyIsFusion]) == "1" ||
			(strings.TrimSpace(activeCh[model.KeyFusionVideo]) != "" && strings.TrimSpace(activeCh[model.KeyFusionAudio]) != ""))
	fusionAudioURL := ""
	if isFusion {
		if fusionVideoURL := strings.TrimSpace(activeCh[model.KeyFusionVideo]); fusionVideoURL != "" {
			rawURL = fusionVideoURL
		}
		fusionAudioURL = strings.TrimSpace(activeCh[model.KeyFusionAudio])
	}
	fusionAudioOffsetMs := a.player.audioOffsetM
	fusionAudioTrack := 0
	if fusionAudioURL != "" {
		fusionAudioTrack = a.player.audioTrackIdx
	}
	title := a.player.channel.Name()
	cfg := a.findConfigByID(a.player.configID)
	ua, ref, hdrs := a.resolveChannelHeaders(cfg, activeCh)
	castUA := strings.TrimSpace(a.settings.castUserAgent)
	if castUA != "" && castUA != defaultCastUserAgent {
		ua = a.resolveUA(castUA)
	}
	// The factory cast user agent applies to the relay when the channel has no override.
	relayUA := ua
	if castUA == defaultCastUserAgent && (ua == "" || ua == defaultPlatformUserAgent()) {
		relayUA = defaultCastUserAgent
	}
	proxyURL, proxyErr := a.resolveProxyURLForChannel(cfg, activeCh)
	if proxyErr != nil {
		a.player.dlnaStatus.Error = "代理配置无效：" + proxyErr.Error()
		a.setNotice(a.player.dlnaStatus.Error, true)
		return
	}
	client, clientErr := a.httpClientForChannel(cfg, activeCh)
	if clientErr != nil {
		a.player.dlnaStatus.Error = "代理配置无效：" + clientErr.Error()
		a.setNotice(a.player.dlnaStatus.Error, true)
		return
	}
	enhanced := a.player.dlnaEnhanced
	isLocal := a.player.isLocalFile
	isFinite := isLocal || a.player.lookback != nil || a.isCurrentMediaFinite(0)
	lanSrv := a.lanRelaySrv
	rtspTCP := a.settings.rtspOverTCP
	disableSysProxy := a.disableSystemProxyForChannel(cfg, activeCh)

	stalkerCmd, stalkerPortal, stalkerMAC, stalkerEndpoint, stalkerToken := "", "", "", "", ""
	needStalkerResolve := false
	castHdrs := hdrs
	castRef := ref
	if a.player.lookback == nil && !isLocal {
		stalkerCmd, stalkerPortal, stalkerMAC, stalkerEndpoint, stalkerToken = a.stalkerParamsForChannel(cfg, activeCh)
		if stalkerEndpoint != "" && source.CanonicalOrigin(stalkerEndpoint) != source.CanonicalOrigin(stalkerPortal) {
			stalkerEndpoint = ""
			stalkerToken = ""
		}
		if stalkerCmd != "" {
			if resolved := strings.TrimSpace(a.player.activeProbeURL); a.hasCurrentAttachedVideo() && resolved != "" && resolved != strings.TrimSpace(rawURL) {
				rawURL = resolved
				portalOrigin := source.CanonicalOrigin(stalkerPortal)
				if portalOrigin == "" || source.CanonicalOrigin(rawURL) != portalOrigin {
					castHdrs = source.StripCredentialHeaders(hdrs)
					castRef = ""
				}
			} else if stalkerPortal != "" && stalkerMAC != "" {
				needStalkerResolve = true
			}
		}
	}

	relayRequiredNotice := "当前频道需要经代理访问或发送自定义请求头，请开启「增强投屏」后再投屏"
	if fusionAudioURL != "" {
		relayRequiredNotice = "融合频道包含独立音视频流，请开启「增强投屏」后再投屏"
	}
	requiresRelay := func(effURL string, effHdrs map[string]string, effRef string) bool {
		effSysProxy := ""
		if proxyURL == "" && !disableSysProxy {
			effSysProxy = source.EffectiveSystemProxyForURL(effURL)
		}
		hasCustomHeaders := len(effHdrs) > 0 || strings.TrimSpace(effRef) != "" || (ua != "" && ua != defaultPlatformUserAgent())
		return fusionAudioURL != "" || proxyURL != "" || effSysProxy != "" || hasCustomHeaders || isLocal
	}
	if !enhanced && (fusionAudioURL != "" || !needStalkerResolve) && requiresRelay(rawURL, castHdrs, castRef) {
		a.player.dlnaStatus.Error = relayRequiredNotice
		a.setNotice(a.player.dlnaStatus.Error, true)
		return
	}

	a.cancelDLNACommands()
	if a.player.dlnaCastCancel != nil {
		a.player.dlnaCastCancel()
		a.player.dlnaCastCancel = nil
	}
	castReqID := a.dlnaCastGen.Add(1)
	a.player.dlnaCastReqID = castReqID
	a.player.dlnaActiveCtrlID = 0
	castCtx, castCancel := context.WithTimeout(a.baseContext(), 20*time.Second)
	a.player.dlnaCastCancel = castCancel
	a.player.dlnaStatus = dlna.CastStatus{
		State:      dlna.CastPreparing,
		DeviceID:   dev.ID,
		DeviceName: dev.FriendlyName,
		Enhanced:   enhanced,
	}
	if enhanced {
		a.acquireCastSleepLock(castReqID)
	}

	secondOpen := a.settings.secondOpen
	miniBufSec := max(1, int(a.settings.miniBufferTime))
	optMulticast := a.settings.optimizeMulticast
	beforeCast := a.testBeforeDLNACast
	go func() {
		defer castCancel()
		if beforeCast != nil {
			beforeCast(castReqID)
		}
		if a.dlnaCastGen.Load() != castReqID || castCtx.Err() != nil {
			return
		}
		effURL := rawURL
		effHdrs := castHdrs
		effRef := castRef
		if needStalkerResolve {
			sc := &source.StalkerClient{
				PortalURL: stalkerPortal,
				MAC:       stalkerMAC,
				Headers:   hdrs,
				Client:    client,
			}
			if stalkerEndpoint != "" && stalkerToken != "" {
				sc.SeedSession(stalkerEndpoint, stalkerToken)
			}
			resolvedURL, cErr := sc.CreateLink(castCtx, stalkerCmd)
			if cErr != nil {
				cur := a.dlnaCtrl.Status()
				cur.Error = "Stalker 解析投屏地址失败：" + cErr.Error()
				a.dispatch(func() {
					if a.dlnaCastGen.Load() != castReqID || a.player.dlnaCastReqID != castReqID {
						return
					}
					a.player.dlnaStatus = cur
					if cur.State == dlna.CastCasting {
						a.player.dlnaActiveCtrlID = a.dlnaCtrl.ActiveCastID()
					} else {
						a.player.dlnaActiveCtrlID = 0
					}
					if !cur.Enhanced || cur.State != dlna.CastCasting {
						a.releaseCastSleepLock()
					}
					a.setNotice(cur.Error, true)
				})
				return
			}
			effURL = resolvedURL
			portalOrigin := source.CanonicalOrigin(stalkerPortal)
			if portalOrigin == "" || source.CanonicalOrigin(effURL) != portalOrigin {
				effHdrs = source.StripCredentialHeaders(hdrs)
				effRef = ""
			}
		}
		requireRelay := requiresRelay(effURL, effHdrs, effRef)
		if !enhanced && requireRelay {
			cur := a.dlnaCtrl.Status()
			cur.Error = relayRequiredNotice
			a.dispatch(func() {
				if a.dlnaCastGen.Load() != castReqID || a.player.dlnaCastReqID != castReqID {
					return
				}
				a.player.dlnaStatus = cur
				a.setNotice(cur.Error, true)
			})
			return
		}
		relayFn := dlna.RelayFunc(func(rCtx context.Context, targetURL string, _ map[string]string) (string, func(), error) {
			if lanSrv == nil {
				if requireRelay {
					return "", nil, dlna.ErrRelayRequired
				}
				return "", nil, errors.New("增强投屏中继未启动")
			}
			sess, err := lanSrv.StartSession(rCtx, player.StreamOptions{
				URL:                 targetURL,
				Headers:             effHdrs,
				UserAgent:           relayUA,
				Referer:             effRef,
				ProxyURL:            proxyURL,
				DisableSystemProxy:  disableSysProxy,
				AllowLocalFile:      isLocal,
				RTSPOverTCP:         rtspTCP,
				FusionAudioURL:      fusionAudioURL,
				FusionAudioOffsetMs: fusionAudioOffsetMs,
				AudioTrackIndex:     fusionAudioTrack,
				IsFinite:            isFinite,
				ForceTransmux:       true,
				BindLAN:             true,
				SecondOpen:          secondOpen,
				MiniBufferTimeSec:   miniBufSec,
				OptimizeMulticast:   optMulticast,
				Timeout:             12 * time.Second,
				HTTPClient:          client,
			})
			if err != nil {
				if requireRelay {
					return "", nil, fmt.Errorf("%w: %v", dlna.ErrRelayRequired, err)
				}
				return "", nil, err
			}
			return sess.LocalURL, sess.Stop, nil
		})
		if a.dlnaCastGen.Load() != castReqID || castCtx.Err() != nil {
			return
		}
		err := a.dlnaCtrl.Cast(castCtx, dev, title, effURL, effHdrs, enhanced, relayFn)
		st := a.dlnaCtrl.Status()
		activeCtrlID := a.dlnaCtrl.ActiveCastID()
		a.dispatch(func() {
			if a.dlnaCastGen.Load() != castReqID || a.player.dlnaCastReqID != castReqID {
				return
			}
			liveSt := a.dlnaCtrl.Status()
			if err == nil && liveSt.State == dlna.CastIdle {
				st = liveSt
				activeCtrlID = 0
			}
			a.player.dlnaStatus = st
			if err == nil && st.State == dlna.CastCasting && activeCtrlID != 0 {
				a.player.dlnaActiveCtrlID = activeCtrlID
				a.player.dlnaMuted = false
				a.player.dlnaMuteConfirmed = false
			} else if st.State == dlna.CastCasting && activeCtrlID != 0 {
				// New cast failed while an older cast remained active on the controller.
				a.player.dlnaActiveCtrlID = activeCtrlID
			} else {
				a.player.dlnaActiveCtrlID = 0
			}
			// Release sleep inhibition whenever no enhanced relay remains active (including
			// replacing an older enhanced cast with a direct cast or a failed cast with no active enhanced relay).
			if !st.Enhanced || st.State != dlna.CastCasting {
				a.releaseCastSleepLock()
			}
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					a.setNotice("投屏失败，请查看诊断详情", true)
				}
			} else if st.State == dlna.CastCasting {
				a.setNotice("已投屏至「"+dev.FriendlyName+"」", false)
			} else {
				a.setNotice("投屏设备已结束播放", false)
			}
		})
	}()
}

func (a *app) stopDLNACastAsync() {
	if a.player.dlnaStatus.State == dlna.CastStopping || a.dlnaCtrl == nil || !a.hasDispatcher() {
		return
	}
	a.cancelDLNACommands()
	if a.player.dlnaCastCancel != nil {
		a.player.dlnaCastCancel()
		a.player.dlnaCastCancel = nil
	}
	stopReqID := a.dlnaCastGen.Add(1)
	a.player.dlnaCastReqID = stopReqID
	a.player.dlnaActiveCtrlID = 0
	stopCtx, stopCancel := context.WithTimeout(a.baseContext(), 6*time.Second)
	a.player.dlnaCastCancel = stopCancel
	a.player.dlnaStatus.State = dlna.CastStopping
	a.player.dlnaStatus.Error = ""
	beforeStop := a.testBeforeDLNAStop
	go func() {
		defer stopCancel()
		if beforeStop != nil {
			beforeStop(stopReqID)
		}
		if a.dlnaCastGen.Load() != stopReqID {
			return
		}
		err := a.dlnaCtrl.Stop(stopCtx)
		next := a.dlnaCtrl.Status()
		a.dispatch(func() {
			if a.dlnaCastGen.Load() != stopReqID || a.player.dlnaCastReqID != stopReqID {
				return
			}
			a.player.dlnaStatus = next
			// Round 15 P2-4: only release the sleep lock when enhanced cast is actually stopped/idle.
			if next.State == dlna.CastIdle || !next.Enhanced {
				a.releaseCastSleepLock()
			}
			if err != nil && !errors.Is(err, context.Canceled) {
				a.setNotice(err.Error(), true)
			}
		})
	}()
}

func (a *app) queueDLNAVolumeAsync(v int) {
	if a.player.dlnaStatus.State != dlna.CastCasting || a.dlnaCtrl == nil || !a.hasDispatcher() {
		return
	}
	castGen := a.dlnaCastGen.Load()
	if a.player.dlnaVolGen != castGen {
		a.player.dlnaVolGen = castGen
		a.player.dlnaVolInFlight = false
		a.player.dlnaVolHasPending = false
	}
	if a.player.dlnaVolInFlight {
		a.player.dlnaVolPending = v
		a.player.dlnaVolHasPending = true
		return
	}
	a.player.dlnaVolInFlight = true
	a.player.dlnaVolHasPending = false
	a.dispatchDLNAVolume(castGen, v)
}

func (a *app) dispatchDLNAVolume(castGen uint64, v int) {
	castReqID := a.player.dlnaCastReqID
	ctrlCastID := a.dlnaCtrl.ActiveCastID()
	if a.player.dlnaCmdCtx == nil {
		a.player.dlnaCmdCtx, a.player.dlnaCmdCancel = context.WithCancel(a.baseContext())
	}
	cmdCtx := a.player.dlnaCmdCtx
	go func() {
		ctx, cancel := context.WithTimeout(cmdCtx, 6*time.Second)
		defer cancel()
		ctx = dlna.WithExpectedCastID(ctx, ctrlCastID)
		var err error
		if a.dlnaCastGen.Load() == castGen && ctx.Err() == nil {
			err = a.dlnaCtrl.SetVolume(ctx, v)
		}
		a.dispatch(func() {
			if a.player.dlnaVolGen != castGen {
				return
			}
			if err != nil && a.dlnaCastGen.Load() == castGen && a.player.dlnaCastReqID == castReqID && cmdCtx.Err() == nil {
				a.player.dlnaStatus.Error = "调整投屏音量失败：" + err.Error()
				a.setNotice(a.player.dlnaStatus.Error, true)
			}
			if a.player.dlnaVolHasPending && a.player.dlnaStatus.State == dlna.CastCasting && a.dlnaCastGen.Load() == castGen {
				next := a.player.dlnaVolPending
				a.player.dlnaVolHasPending = false
				a.dispatchDLNAVolume(castGen, next)
				return
			}
			a.player.dlnaVolInFlight = false
		})
	}()
}

func (a *app) queueDLNASeekAsync(target time.Duration) {
	if a.player.dlnaStatus.State != dlna.CastCasting || a.dlnaCtrl == nil || !a.hasDispatcher() {
		return
	}
	target = target.Truncate(time.Second)
	castGen := a.dlnaCastGen.Load()
	if a.player.dlnaSeekGen != castGen {
		a.player.dlnaSeekGen = castGen
		a.player.dlnaSeekInFlight = false
		a.player.dlnaSeekHasPending = false
	}
	if a.player.dlnaSeekInFlight {
		a.player.dlnaSeekPending = target
		a.player.dlnaSeekHasPending = true
		return
	}
	a.player.dlnaSeekInFlight = true
	a.player.dlnaSeekHasPending = false
	a.dispatchDLNASeek(castGen, target)
}

func (a *app) dispatchDLNASeek(castGen uint64, target time.Duration) {
	castReqID := a.player.dlnaCastReqID
	ctrlCastID := a.dlnaCtrl.ActiveCastID()
	if a.player.dlnaCmdCtx == nil {
		a.player.dlnaCmdCtx, a.player.dlnaCmdCancel = context.WithCancel(a.baseContext())
	}
	cmdCtx := a.player.dlnaCmdCtx
	go func() {
		ctx, cancel := context.WithTimeout(cmdCtx, 6*time.Second)
		defer cancel()
		ctx = dlna.WithExpectedCastID(ctx, ctrlCastID)
		var err error
		if a.dlnaCastGen.Load() == castGen && ctx.Err() == nil {
			err = a.dlnaCtrl.Seek(ctx, target)
		}
		a.dispatch(func() {
			if a.player.dlnaSeekGen != castGen {
				return
			}
			if err != nil && a.dlnaCastGen.Load() == castGen && a.player.dlnaCastReqID == castReqID && cmdCtx.Err() == nil {
				a.player.dlnaStatus.Error = "投屏定位失败：" + err.Error()
				a.setNotice(a.player.dlnaStatus.Error, true)
			}
			if a.player.dlnaSeekHasPending && a.player.dlnaStatus.State == dlna.CastCasting && a.dlnaCastGen.Load() == castGen {
				next := a.player.dlnaSeekPending
				a.player.dlnaSeekHasPending = false
				a.dispatchDLNASeek(castGen, next)
				return
			}
			a.player.dlnaSeekInFlight = false
		})
	}()
}

func (a *app) queueDLNAMuteAsync(muted bool) {
	if a.player.dlnaStatus.State != dlna.CastCasting || a.dlnaCtrl == nil || !a.hasDispatcher() {
		return
	}
	castGen := a.dlnaCastGen.Load()
	if a.player.dlnaMuteGen != castGen {
		a.player.dlnaMuteGen = castGen
		a.player.dlnaMuteInFlight = false
		a.player.dlnaMuteHasPending = false
		a.player.dlnaMuteConfirmed = !muted
	}
	if a.player.dlnaMuteInFlight {
		a.player.dlnaMutePending = muted
		a.player.dlnaMuteHasPending = true
		return
	}
	a.player.dlnaMuteInFlight = true
	a.player.dlnaMuteHasPending = false
	a.dispatchDLNAMute(castGen, muted)
}

func (a *app) dispatchDLNAMute(castGen uint64, muted bool) {
	castReqID := a.player.dlnaCastReqID
	ctrlCastID := a.dlnaCtrl.ActiveCastID()
	if a.player.dlnaCmdCtx == nil {
		a.player.dlnaCmdCtx, a.player.dlnaCmdCancel = context.WithCancel(a.baseContext())
	}
	cmdCtx := a.player.dlnaCmdCtx
	go func() {
		ctx, cancel := context.WithTimeout(cmdCtx, 6*time.Second)
		defer cancel()
		ctx = dlna.WithExpectedCastID(ctx, ctrlCastID)
		var err error
		if a.dlnaCastGen.Load() == castGen && ctx.Err() == nil {
			err = a.dlnaCtrl.SetMute(ctx, muted)
		}
		a.dispatch(func() {
			if a.player.dlnaMuteGen != castGen {
				return
			}
			isCurrent := a.dlnaCastGen.Load() == castGen && a.player.dlnaCastReqID == castReqID && cmdCtx.Err() == nil
			if isCurrent {
				if err == nil {
					a.player.dlnaMuteConfirmed = muted
				} else {
					a.player.dlnaStatus.Error = "投屏静音失败：" + err.Error()
					a.setNotice(a.player.dlnaStatus.Error, true)
					if !a.player.dlnaMuteHasPending {
						a.player.dlnaMuted = a.player.dlnaMuteConfirmed
					}
				}
			}
			if a.player.dlnaMuteHasPending && a.player.dlnaStatus.State == dlna.CastCasting && a.dlnaCastGen.Load() == castGen {
				next := a.player.dlnaMutePending
				a.player.dlnaMuteHasPending = false
				a.dispatchDLNAMute(castGen, next)
				return
			}
			a.player.dlnaMuteInFlight = false
		})
	}()
}

func (a *app) runDLNACommandAsync(label string, fn func(context.Context) error) {
	if a.player.dlnaStatus.State != dlna.CastCasting || a.dlnaCtrl == nil || !a.hasDispatcher() {
		return
	}
	castGen := a.dlnaCastGen.Load()
	castReqID := a.player.dlnaCastReqID
	ctrlCastID := a.dlnaCtrl.ActiveCastID()
	if a.player.dlnaCmdCtx == nil {
		a.player.dlnaCmdCtx, a.player.dlnaCmdCancel = context.WithCancel(a.baseContext())
	}
	cmdCtx := a.player.dlnaCmdCtx
	go func() {
		ctx, cancel := context.WithTimeout(cmdCtx, 6*time.Second)
		defer cancel()
		ctx = dlna.WithExpectedCastID(ctx, ctrlCastID)
		if a.dlnaCastGen.Load() != castGen || ctx.Err() != nil {
			return
		}
		err := fn(ctx)
		if err != nil {
			a.dispatch(func() {
				if a.dlnaCastGen.Load() != castGen || a.player.dlnaCastReqID != castReqID || cmdCtx.Err() != nil {
					return
				}
				a.player.dlnaStatus.Error = label + "失败：" + err.Error()
				a.setNotice(a.player.dlnaStatus.Error, true)
			})
		}
	}()
}

func (a *app) isCurrentDLNAReceivedMedia() bool {
	return a.player.isDLNAReceived && a.dlnaLastReceivedURL != "" && a.activePlayerURL() == a.dlnaLastReceivedURL
}

func (a *app) saveOrdinaryAudioForDLNA() {
	if !a.player.hasSavedOrdinaryAudio {
		a.player.savedOrdinaryVolume = a.player.volume
		a.player.savedOrdinaryMuted = a.player.muted
		a.player.hasSavedOrdinaryAudio = true
	}
}

func (a *app) restoreOrdinaryAudioFromDLNA() {
	if a.player.hasSavedOrdinaryAudio {
		a.player.volume = a.player.savedOrdinaryVolume
		a.player.muted = a.player.savedOrdinaryMuted
		a.player.hasSavedOrdinaryAudio = false
	}
}

func (a *app) applyPlayerAudio(volumeChanged, muteChanged bool) {
	if !a.hasCurrentAttachedVideo() {
		return
	}
	audio := a.player.video
	if a.player.fusionAudioVideo != nil {
		audio = a.player.fusionAudioVideo
	}
	if volumeChanged {
		audio.SetVolume(a.player.volume)
	}
	if muteChanged {
		audio.SetMuted(a.player.muted)
	}
}

func (a *app) reportDLNAReceivedAudio(volumeChanged, muteChanged bool) {
	mediaGen := a.player.dlnaMediaGen
	if !a.isCurrentDLNAReceivedMedia() || a.dlnaRecv == nil || mediaGen == 0 {
		return
	}
	var volume *int
	var muted *bool
	if volumeChanged {
		value := int(math.Round(a.player.volume * 100))
		volume = &value
	}
	if muteChanged {
		value := a.player.muted
		muted = &value
	}
	if volume == nil && muted == nil {
		return
	}
	a.dlnaRecv.UpdateRenderingForMedia(mediaGen, volume, muted, func() {
		a.dlnaPositionMu.Lock()
		defer a.dlnaPositionMu.Unlock()
		if mediaGen != a.dlnaActiveMediaGen {
			return
		}
		if volumeChanged {
			a.dlnaVolumeSeq++
		}
		if muteChanged {
			a.dlnaMuteSeq++
		}
	})
}

func (a *app) setReceivedTransportState(state string) {
	if a.player.sessionActive && a.player.dlnaMediaGen != 0 && a.isCurrentDLNAReceivedMedia() && a.dlnaRecv != nil {
		a.dlnaRecv.SetTransportStateForMedia(a.player.dlnaMediaGen, state)
	}
}

func (a *app) resetDLNAReceivedPosition() {
	a.dlnaPositionMu.Lock()
	defer a.dlnaPositionMu.Unlock()
	if a.player.dlnaMediaGen == a.dlnaActiveMediaGen && a.dlnaPendingSeekCount.Load() == 0 {
		a.resetDLNAReceivedPositionLocked()
	}
}

func (a *app) resetDLNAReceivedPositionLocked() {
	a.dlnaPosKnown.Store(false)
	a.dlnaPosNano.Store(0)
	a.dlnaDurNano.Store(0)
}

func (a *app) reportDLNAReceivedPosition(pos, dur time.Duration) {
	a.dlnaPositionMu.Lock()
	defer a.dlnaPositionMu.Unlock()
	if a.player.dlnaMediaGen != a.dlnaActiveMediaGen {
		return
	}
	if dur > 0 {
		a.dlnaDurNano.Store(int64(dur))
	}
	if a.dlnaPendingSeekCount.Load() == 0 {
		a.dlnaPosNano.Store(int64(pos))
		a.dlnaPosKnown.Store(true)
	}
}

func (a *app) startDLNAReceiver() {
	if a.dlnaRecvRunning {
		return
	}
	a.dlnaRecvGen++
	myGen := a.dlnaRecvGen
	if a.dlnaRecv == nil {
		a.dlnaRecv = &dlna.Receiver{
			FriendlyName: "kankan 桌面播放器",
		}
	}
	if a.dlnaRecv.PositionProvider == nil {
		a.dlnaRecv.PositionProvider = func() (time.Duration, time.Duration) {
			pos := time.Duration(a.dlnaPosNano.Load())
			dur := time.Duration(a.dlnaDurNano.Load())
			if pos == 0 && !a.dlnaPosKnown.Load() {
				return -1, dur
			}
			return pos, dur
		}
	}
	if a.dlnaRecv.MediaDurationProvider == nil {
		a.dlnaRecv.MediaDurationProvider = func(mediaGen uint64) time.Duration {
			a.dlnaPositionMu.Lock()
			defer a.dlnaPositionMu.Unlock()
			if a.dlnaRecvActiveGen == 0 || a.dlnaActiveMediaGen != mediaGen {
				return 0
			}
			return time.Duration(a.dlnaDurNano.Load())
		}
	}
	a.dlnaRecv.OnReceive = func(media dlna.ReceivedMedia) {
		seek := media.Action == "Seek"
		a.dlnaPositionMu.Lock()
		if a.dlnaRecvActiveGen != myGen {
			a.dlnaPositionMu.Unlock()
			return
		}
		a.dlnaActiveMediaGen = media.MediaGen
		switch media.Action {
		case "Seek":
			// Publish the target before the SOAP handler acknowledges the command.
			a.dlnaSeekSeq++
			a.dlnaPendingSeekCount.Add(1)
			a.dlnaPosNano.Store(int64(media.Position))
			a.dlnaPosKnown.Store(true)
		case "SetAVTransportURI", "Stop":
			a.dlnaSeekSeq++
			a.dlnaVolumeSeq++
			a.dlnaMuteSeq++
			a.resetDLNAReceivedPositionLocked()
		case "SetVolume":
			a.dlnaVolumeSeq++
		case "SetMute":
			a.dlnaMuteSeq++
		}
		seekSeq := a.dlnaSeekSeq
		volSeq, muteSeq := a.dlnaVolumeSeq, a.dlnaMuteSeq
		a.dlnaPositionMu.Unlock()

		a.dispatch(func() {
			if seek {
				defer a.dlnaPendingSeekCount.Add(-1)
			}
			if !a.dlnaRecvRunning || a.dlnaRecvGen != myGen {
				return
			}
			switch media.Action {
			case "SetAVTransportURI", "Play":
				play := media.Action == "Play"
				if !play {
					a.dlnaPendingSeek = nil
					a.resetDLNAReceivedPosition()
				}
				u := strings.TrimSpace(media.URL)
				if u == "" {
					if !play {
						if a.player.dlnaMediaGen < media.MediaGen {
							a.clearDLNAReceivedMedia(seekSeq)
						}
						return
					}
					u = a.dlnaLastReceivedURL
				}
				if u == "" {
					return
				}
				sameMedia := u == a.dlnaLastReceivedURL
				title := strings.TrimSpace(media.Title)
				if title == "" && play && sameMedia {
					title = a.dlnaLastReceivedTitle
				}
				if title == "" {
					title = "接收投屏内容"
				}
				attached := a.hasCurrentAttachedVideo() && a.player.videoAttachedURL == u
				if play && sameMedia && a.player.sessionActive && a.isCurrentDLNAReceivedMedia() &&
					a.player.dlnaMediaGen == media.MediaGen && (attached || a.player.loading) {
					a.setPlayerPlaying(true)
					return
				}
				a.dlnaLastReceivedURL = u
				a.dlnaLastReceivedTitle = title
				ch := model.Channel{
					model.KeyName:               title,
					model.KeyURL:                u,
					model.KeyGroupTitle:         "DLNA 接收",
					model.KeySkipGlobalHeaders:  "1",
					model.KeyForceBuiltinPlayer: "1",
				}
				ch.EnsureKey()
				a.openPlayerChannel("", ch, []model.Channel{ch}, nil, 0, play, &media)
				if !play {
					a.setNotice("已接收投屏：「"+title+"」", false)
				}
			case "Pause":
				if a.player.sessionActive && a.player.dlnaMediaGen == media.MediaGen && a.isCurrentDLNAReceivedMedia() {
					a.setPlayerPlaying(false)
				}
			case "Stop":
				if a.player.dlnaMediaGen < media.MediaGen {
					a.clearDLNAReceivedMedia(seekSeq)
				}
			case "SetVolume":
				a.dlnaPositionMu.Lock()
				current := a.dlnaVolumeSeq == volSeq
				a.dlnaPositionMu.Unlock()
				if !current || a.player.dlnaMediaGen != media.MediaGen || !a.isCurrentDLNAReceivedMedia() {
					return
				}
				v := float64(media.Volume) / 100.0
				a.player.volume = min(1, max(0, v))
				a.applyPlayerAudio(true, false)
			case "SetMute":
				a.dlnaPositionMu.Lock()
				current := a.dlnaMuteSeq == muteSeq
				a.dlnaPositionMu.Unlock()
				if !current || a.player.dlnaMediaGen != media.MediaGen || !a.isCurrentDLNAReceivedMedia() {
					return
				}
				a.player.muted = media.Muted
				a.applyPlayerAudio(false, true)
			case "Seek":
				a.dlnaPositionMu.Lock()
				stale := a.dlnaSeekSeq != seekSeq
				a.dlnaPositionMu.Unlock()
				if stale {
					return
				}
				u := strings.TrimSpace(media.URL)
				if u == "" {
					u = a.dlnaLastReceivedURL
				}
				if u == "" {
					return
				}
				pos := media.Position
				if a.isCurrentDLNAReceivedMedia() && a.hasCurrentAttachedVideo() {
					a.seekPlayer(pos, a.effectivePlayerDuration(), false)
				} else {
					a.reportDLNAReceivedPosition(pos, a.player.knownDuration)
					a.dlnaPendingSeek = &pos
					if a.isCurrentDLNAReceivedMedia() {
						a.queuePlayerSeek(pos)
						a.applyPlayerSeek(a.player.pendingSeek, a.player.knownDuration)
					}
				}
			}
		})
	}
	a.dlnaPositionMu.Lock()
	a.dlnaRecvActiveGen = myGen
	a.dlnaPositionMu.Unlock()
	addr, err := a.dlnaRecv.Start(a.baseContext())
	if addr != "" {
		a.dlnaRecvRunning = true
		a.dlnaRecvAddr = addr
		if err != nil {
			a.dlnaRecvErr = err.Error()
		} else {
			a.dlnaRecvErr = ""
		}
		a.setNotice("已开启局域网 DLNA 投屏接收 ("+addr+")", false)
		return
	}
	a.dlnaPositionMu.Lock()
	a.dlnaRecvActiveGen = 0
	a.dlnaPositionMu.Unlock()
	if err != nil {
		a.dlnaRecvErr = err.Error()
		a.setNotice("开启投屏接收失败："+err.Error(), true)
	}
}

func (a *app) clearDLNAReceivedMedia(throughSeq ...uint64) {
	received := a.isCurrentDLNAReceivedMedia()
	if a.player.isDLNAReceived {
		a.restoreOrdinaryAudioFromDLNA()
	}
	a.player.isDLNAReceived = false
	a.player.dlnaMediaGen = 0
	a.dlnaLastReceivedURL = ""
	a.dlnaLastReceivedTitle = ""
	a.dlnaPendingSeek = nil
	a.dlnaPositionMu.Lock()
	// SOAP resets already invalidated older seek and audio commands on receipt.
	// The UI cleanup can also run after a subsequent URI and seek arrive.
	if len(throughSeq) == 0 {
		a.dlnaVolumeSeq++
		a.dlnaMuteSeq++
	}
	if len(throughSeq) == 0 || a.dlnaSeekSeq == throughSeq[0] {
		a.dlnaSeekSeq++
		a.resetDLNAReceivedPositionLocked()
	}
	a.dlnaPositionMu.Unlock()
	if received {
		a.stopPlayerPlaybackHandles(true)
		a.player.skipPlaybackProgress = false
		a.player.playing = false
		a.player.channel = nil
		a.syncActiveRouteFusionOffset()
		a.player.sessionActive = false
		a.player.playlist = nil
		a.player.playlistConfigIDs = nil
		a.player.playlistIdx = 0
		a.player.configID = ""
		a.player.lookback = nil
		a.player.seekPos = 0
	}
}

func (a *app) stopDLNAReceiver() {
	a.dlnaRecvGen++
	a.dlnaRecvRunning = false
	if a.player.isDLNAReceived {
		a.restoreOrdinaryAudioFromDLNA()
		a.applyPlayerAudio(true, true)
	}
	a.player.isDLNAReceived = false
	a.player.dlnaMediaGen = 0
	a.dlnaLastReceivedURL = ""
	a.dlnaLastReceivedTitle = ""
	a.dlnaPendingSeek = nil
	a.dlnaPositionMu.Lock()
	a.dlnaRecvActiveGen = 0
	a.dlnaActiveMediaGen = 0
	a.dlnaSeekSeq++
	a.dlnaVolumeSeq++
	a.dlnaMuteSeq++
	a.resetDLNAReceivedPositionLocked()
	a.dlnaPositionMu.Unlock()
	if a.dlnaRecv != nil {
		_ = a.dlnaRecv.Stop()
	}
	a.dlnaRecvAddr = ""
	a.dlnaRecvErr = ""
}

func (a *app) switchPlayerChannel(delta int, fromKeyboard bool) {
	a.switchPlayerChannelInternal(delta, fromKeyboard, false)
}

func (a *app) switchPlayerChannelInternal(delta int, fromKeyboard, isAutoFailover bool) {
	if len(a.player.playlist) <= 1 {
		return
	}
	if fromKeyboard && a.settings.switchReversal {
		delta = -delta
	}
	n := len(a.player.playlist)
	next := (a.player.playlistIdx + delta) % n
	if next < 0 {
		next += n
	}
	if next == a.player.playlistIdx && !isAutoFailover {
		return
	}
	a.setReceivedTransportState("STOPPED")
	if a.player.isDLNAReceived {
		a.restoreOrdinaryAudioFromDLNA()
	}
	a.saveActivePlaybackProgress()
	a.player.isDLNAReceived = false
	a.player.skipPlaybackProgress = false
	a.player.dlnaMediaGen = 0
	a.invalidatePendingEPG()
	a.cancelDLNADiscovery()

	a.player.playlistIdx = next
	if next < len(a.player.playlistConfigIDs) {
		a.player.configID = a.player.playlistConfigIDs[next]
	}
	a.player.channel = a.player.playlist[next].Clone()
	a.player.activeRoute = 0
	a.player.lookback = nil
	a.player.playing = true
	a.player.dlnaModalOpen = false
	a.player.channelFilter = ""
	a.player.dlnaScanErr = ""
	if a.player.dlnaStatus.State == "" || a.player.dlnaStatus.State == dlna.CastIdle {
		a.player.dlnaStatus.Error = ""
		a.player.dlnaStatus.Warning = ""
	}
	a.player.epgResult = nil
	a.player.epgSelectedDay = ""
	a.syncActiveRouteFusionOffset()
	a.player.audioTrackIdx = 0
	a.player.audioTrackExplicit = false
	a.player.subTrackIdx = 0
	a.resetPlaybackFallbackState()
	a.player.connectLatencyMs = 0
	a.player.volumePopoverOpen = false
	if !isAutoFailover {
		a.player.autoNextHops = 0
	}
	a.player.applyPreferences(a.settings)
	if !a.settings.videoEnhanceKeep {
		a.player.qualityEnhance = false
		a.player.frameInterp = false
	}
	if a.settings.autoRealtimeSubtitle && a.player.subtitleMode < 2 {
		if a.settings.enableSubTranslation {
			a.player.subtitleMode = 3
		} else {
			a.player.subtitleMode = 2
		}
	}
	if strings.TrimSpace(a.player.channel.URL()) != "" || strings.TrimSpace(a.player.channel[model.KeyStalkerCmd]) != "" {
		a.recordRecentlyPlayed(a.player.configID, a.player.channel)
	}
	a.startPlayerPlayback()
	if a.isLiveUI() {
		a.loadPlayerEPGAsync()
	}
}

func (a *app) currentPlayerRoutes() []model.Channel {
	ch := a.player.channel
	if ch == nil {
		return nil
	}
	routes := []model.Channel{ch}
	routes = append(routes, ch.SubChannels()...)
	return routes
}

func (a *app) activePlayerURL() string {
	routes := a.currentPlayerRoutes()
	if len(routes) == 0 {
		return ""
	}
	idx := a.player.activeRoute
	if idx < 0 || idx >= len(routes) {
		idx = 0
	}
	return routes[idx].URL()
}

func playerAspectLabel(lang, raw string) string {
	switch raw {
	case "自适应":
		return i18n.T(lang, "自适应")
	case "铺满":
		return i18n.T(lang, "铺满")
	default:
		return raw
	}
}

func (a *app) playerSubtitleLabel() string {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	switch a.player.subtitleMode {
	case 1:
		return tr("字幕: 自动")
	case 2:
		return tr("字幕: 实时")
	case 3:
		return tr("字幕: 双语")
	default:
		return tr("字幕")
	}
}

func formatMediaDuration(d time.Duration) string {
	if d <= 0 {
		return "00:00"
	}
	secs := int(d.Seconds())
	h := secs / 3600
	m := (secs % 3600) / 60
	s := secs % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%02d:%02d", m, s)
}

func (a *app) togglePlayerPlayPause() {
	if a.player.channel == nil || !a.player.sessionActive {
		return
	}
	a.setPlayerPlaying(!a.player.playing)
	if a.player.playing {
		a.setReceivedTransportState("PLAYING")
	} else {
		a.setReceivedTransportState("PAUSED_PLAYBACK")
	}
}

func (a *app) setPlayerPlaying(playing bool) {
	wasPlaying := a.player.playing
	a.player.playing = playing
	if playing {
		a.notePlayerInteraction()
	}
	captureFollowsPlayback := a.isCurrentMediaFinite(0) || a.isCurrentDLNAReceivedMedia()
	if a.hasCurrentAttachedVideo() {
		if playing {
			pos := a.currentPlayerPosition()
			ended := a.player.video.Ended()
			if ended {
				pos = 0
			}
			a.player.video.Play()
			if a.player.fusionAudioVideo != nil {
				a.player.fusionAudioVideo.Play()
			}
			if a.player.subtitleMode >= 2 && len(a.player.subCues) == 0 && captureFollowsPlayback &&
				(!wasPlaying || ended || a.player.subSession == nil) {
				a.startCurrentLiveSubtitleSession(pos)
			}
		} else {
			a.player.video.Pause()
			if a.player.fusionAudioVideo != nil {
				a.player.fusionAudioVideo.Pause()
			}
			a.saveActivePlaybackProgress()
		}
	}
	if !playing && a.player.subtitleMode >= 2 && len(a.player.subCues) == 0 && captureFollowsPlayback {
		a.stopLiveASRCapture(false)
	}
}

func (a *app) currentPlayerPosition() time.Duration {
	seek := a.player.pendingSeek
	if a.hasCurrentAttachedVideo() {
		pos := a.player.video.Position()
		// The native player may still report its old position while a seek is pending.
		if seek == nil || (!seek.needsApply && ((seek.target < seek.from && pos < seek.from) ||
			(seek.target >= seek.from && pos >= seek.target))) {
			if seek != nil && (seek.duration <= 0 || a.player.video.Duration() > 0) {
				a.player.pendingSeek = nil
			}
			return pos
		}
	}
	if seek != nil {
		return seek.target
	}
	return 0
}

func (a *app) queuePlayerSeek(pos time.Duration) {
	a.player.pendingSeek = &playbackSeek{target: max(0, pos), needsApply: true}
	a.player.appliedResume = true
}

func (a *app) applyPlayerSeek(seek *playbackSeek, dur time.Duration) {
	if dur > 0 {
		seek.duration = dur
	} else {
		dur = seek.duration
	}
	if dur > 0 {
		seek.target = min(seek.target, dur)
		a.player.seekPos = seek.target.Seconds() / dur.Seconds()
	} else {
		a.player.seekPos = 0
	}
	if a.hasCurrentAttachedVideo() {
		seek.from = a.player.video.Position()
		a.player.videoStartPos = seek.target
		a.player.video.Seek(seek.target)
		if a.player.fusionAudioVideo != nil {
			var audioTarget time.Duration
			if engine := a.player.fusionEngine; engine != nil {
				audioTarget = engine.TargetAudioPosition(seek.target)
			} else {
				offsetMs := a.player.audioOffsetM
				if a.settings.homePodMode {
					offsetMs -= 200
				}
				audioTarget = max(0, seek.target-time.Duration(offsetMs)*time.Millisecond)
			}
			a.player.fusionAudioVideo.Seek(audioTarget)
		}
		seek.needsApply = false
	}
}

func (a *app) seekPlayerTo(pos, dur time.Duration) {
	a.seekPlayer(pos, dur, true)
}

func (a *app) seekPlayer(pos, dur time.Duration, local bool) {
	a.queuePlayerSeek(pos)
	seek := a.player.pendingSeek
	a.applyPlayerSeek(seek, dur)
	if a.isCurrentDLNAReceivedMedia() {
		if local {
			mediaGen := a.player.dlnaMediaGen
			if mediaGen != 0 && a.dlnaRecv != nil {
				a.dlnaRecv.SetPositionForMediaWithHook(mediaGen, seek.target, func() {
					a.dlnaPositionMu.Lock()
					defer a.dlnaPositionMu.Unlock()
					if mediaGen != a.dlnaActiveMediaGen {
						return
					}
					a.dlnaSeekSeq++
					a.dlnaPosNano.Store(int64(seek.target))
					a.dlnaPosKnown.Store(true)
					if dur > 0 {
						a.dlnaDurNano.Store(int64(dur))
					}
				})
			}
		} else {
			a.reportDLNAReceivedPosition(seek.target, dur)
		}
	}
	if a.isCurrentMediaFinite(dur) {
		a.player.subLiveLines = nil
		if a.player.subtitleMode >= 2 && len(a.player.subCues) == 0 {
			if a.player.playing {
				a.startCurrentLiveSubtitleSession(seek.target)
			} else {
				a.stopLiveASRCapture(true)
			}
		}
	}
}

var (
	aptvCoral     = ui.Hex("#FF2D55")
	aptvGlassTint = ui.RGBA(14, 18, 26, 0.54)
)

func aptvTopBarIcon(c *ui.Context, svg *ui.SVG, label string, active bool) bool {
	b := ui.ButtonBase(c).Size(30, 28).Radius(8).Center().Cursor(ui.CursorPointer).Label(label).Tooltip(label)
	switch {
	case active:
		b.Background(aptvCoral.Alpha(0.24))
	case b.Hovered():
		b.Background(ui.RGBA(0, 0, 0, 0.28))
	}
	b.Children(func() {
		ui.Icon(c, svg).FontSize(16).TextColor(aptvCoral)
	})
	return b.Clicked()
}

func aptvGlassIcon(c *ui.Context, svg *ui.SVG, primaryLabel, secondaryLabel, tooltip string, active bool) ui.Element {
	b := ui.ButtonBase(c).Size(34, 34).Radius(17).Center().Cursor(ui.CursorPointer).Label(primaryLabel)
	if tooltip != "" {
		b.Tooltip(tooltip)
	}
	switch {
	case active:
		b.Background(aptvCoral.Alpha(0.24))
	case b.Hovered():
		b.Background(ui.RGBA(255, 255, 255, 0.14))
	}
	iconColor := ui.Hex("#FFFFFF")
	if active {
		iconColor = aptvCoral
	}
	b.Children(func() {
		ic := ui.Icon(c, svg).FontSize(17).TextColor(iconColor)
		if secondaryLabel != "" && secondaryLabel != primaryLabel {
			ic.Label(secondaryLabel)
		}
	})
	return b
}

func aptvGlassSlider(c *ui.Context, value *float64, lo, hi float64, label, tooltip string) ui.Element {
	const trackPad = float32(4)
	const thumbW = float32(16)
	const thumbH = float32(12)
	s := ui.SliderBase(c, value, lo, hi).Height(24).PaddingX(trackPad).FillWidth().Cursor(ui.CursorPointer).Label(label)
	if tooltip != "" {
		s.Tooltip(tooltip)
	}
	frac := float32(0)
	if hi > lo {
		frac = float32(math.Min(math.Max((*value-lo)/(hi-lo), 0), 1))
	}
	hot := s.Hovered() || s.Pressed()
	s.Draw(func(pt *ui.Painter, r ui.Rect) {
		x0 := r.X + trackPad
		w := max(float32(0), r.W-2*trackPad)
		cy := r.Y + r.H/2
		x := x0 + w*frac
		pt.Fill(ui.Rect{X: x0, Y: cy - 2, W: w, H: 4}, ui.RGBA(255, 255, 255, 0.28), 2)
		if fillW := x - x0; fillW > 0 {
			pt.Fill(ui.Rect{X: x0, Y: cy - 2, W: fillW, H: 4}, aptvCoral, 2)
		}
		tw, th := thumbW, thumbH
		if hot {
			tw += 2
			th += 1
		}
		tx := max(r.X, min(r.X+r.W-tw, x-tw/2))
		pt.Fill(ui.Rect{X: tx, Y: cy - th/2, W: tw, H: th}, ui.Hex("#FFFFFF"), th/2)
	})
	return s
}

func formatAPTVCompactBitrate(bps int64) string {
	switch {
	case bps <= 0:
		return "--"
	case bps >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(bps)/1_000_000)
	default:
		return fmt.Sprintf("%.0fK", float64(bps)/1_000)
	}
}

func formatAPTVAudioLayout(m *player.StreamMetrics, tr func(string) string) string {
	if m == nil {
		return ""
	}
	layout := strings.ToLower(strings.TrimSpace(m.AudioLayout))
	switch {
	case layout == "mono" || (layout == "" && m.AudioChannels == 1):
		return "mono " + tr("声道")
	case layout == "stereo" || (layout == "" && m.AudioChannels == 2):
		return "2.0 " + tr("声道")
	case strings.HasPrefix(layout, "5.1") || (layout == "" && m.AudioChannels == 6):
		return "5.1 " + tr("声道")
	case strings.HasPrefix(layout, "7.1") || (layout == "" && m.AudioChannels == 8):
		return "7.1 " + tr("声道")
	case layout != "":
		return layout + " " + tr("声道")
	case m.AudioChannels > 0:
		return fmt.Sprintf("%d %s", m.AudioChannels, tr("声道"))
	default:
		return ""
	}
}

func formatAPTVEPGWeekday(wd time.Weekday, tr func(string) string) string {
	switch wd {
	case time.Sunday:
		return tr("周日")
	case time.Monday:
		return tr("周一")
	case time.Tuesday:
		return tr("周二")
	case time.Wednesday:
		return tr("周三")
	case time.Thursday:
		return tr("周四")
	case time.Friday:
		return tr("周五")
	default:
		return tr("周六")
	}
}

func formatAPTVDurationHuman(d time.Duration, tr func(string) string) string {
	if d <= 0 {
		return ""
	}
	mins := int(math.Round(d.Minutes()))
	if mins < 1 {
		mins = 1
	}
	h := mins / 60
	m := mins % 60
	switch {
	case h > 0 && m > 0:
		return fmt.Sprintf("%s：%dh %dm", tr("时长"), h, m)
	case h > 0:
		return fmt.Sprintf("%s：%dh", tr("时长"), h)
	default:
		return fmt.Sprintf("%s：%dm", tr("时长"), m)
	}
}

// playerView renders the APTV-faithful video player: adaptive macOS titlebar with 3 coral-red actions
// (Cast / Info / Pin), pitch-black full-bleed GPU video canvas, frosted-glass top-right Channel Info HUD card,
// floating 3-pill Liquid Glass bottom dock with coral-red progress/volume sliders, fitting cleanly down to 640x400.
func (a *app) playerView(c *ui.Context, onPinChange func(bool)) {
	_ = applyAPTVTheme(c, false, a.settings.appearance)
	tk := lobeTokens(c)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	ex := a.playerExtra()
	rootEl := c.Root()
	rootEl.Background(tk.BgContainer)
	if px, py, over := rootEl.PointerPosition(); over {
		if !ex.lastPointerValid || px != ex.lastPointerX || py != ex.lastPointerY {
			ex.lastPointerValid = true
			ex.lastPointerX = px
			ex.lastPointerY = py
			a.notePlayerInteraction()
		}
	} else {
		ex.lastPointerValid = false
	}
	if slices.ContainsFunc(c.KeysDown(), func(k ui.Key) bool { return k != ui.KeyH }) {
		a.notePlayerInteraction()
	}

	if !a.player.drawerOpen || a.player.drawerTab != 3 {
		ex.filterFocused = false
	}
	isFilterFocused := func() bool {
		return a.player.drawerOpen && a.player.drawerTab == 3 &&
			(ex.filterInputHandle.Focused(c) || ex.filterInputHandle.FocusWithin(c))
	}

	c.OnShortcut(0, ui.KeySpace, func() {
		a.notePlayerInteraction()
		a.togglePlayerPlayPause()
	})
	c.OnShortcut(0, ui.KeyUp, func() {
		a.notePlayerInteraction()
		if a.player.dlnaModalOpen || isFilterFocused() {
			return
		}
		a.switchPlayerChannel(-1, true)
	})
	c.OnShortcut(0, ui.KeyDown, func() {
		a.notePlayerInteraction()
		if a.player.dlnaModalOpen || isFilterFocused() {
			return
		}
		a.switchPlayerChannel(1, true)
	})
	c.OnShortcut(0, ui.KeyLeft, func() {
		a.notePlayerInteraction()
		if d := a.effectivePlayerDuration(); d > 0 && a.hasCurrentAttachedVideo() {
			a.seekPlayerTo(max(0, a.currentPlayerPosition()-10*time.Second), d)
		}
	})
	c.OnShortcut(0, ui.KeyRight, func() {
		a.notePlayerInteraction()
		if d := a.effectivePlayerDuration(); d > 0 && a.hasCurrentAttachedVideo() {
			a.seekPlayerTo(min(d, a.currentPlayerPosition()+10*time.Second), d)
		}
	})
	c.OnShortcut(0, ui.KeyM, func() {
		a.notePlayerInteraction()
		a.player.muted = !a.player.muted
		a.reportDLNAReceivedAudio(false, true)
		a.applyPlayerAudio(false, true)
	})
	c.OnShortcut(0, ui.KeyH, func() {
		if a.player.controlsHidden || ex.renderedControlsAutoHidden || a.playerControlsAutoHidden() {
			a.player.controlsHidden = false
			ex.renderedControlsAutoHidden = false
			a.notePlayerInteraction()
		} else {
			a.player.controlsHidden = true
		}
	})
	c.OnShortcut(0, ui.KeyF, func() {
		a.notePlayerInteraction()
		a.togglePlayerFullScreen()
	})
	c.OnShortcut(0, ui.KeyEqual, func() {
		a.notePlayerInteraction()
		a.player.volume = min(1, a.player.volume+0.05)
		unmuted := a.player.muted
		a.player.muted = false
		a.reportDLNAReceivedAudio(true, unmuted)
		a.applyPlayerAudio(true, unmuted)
	})
	c.OnShortcut(0, ui.KeyMinus, func() {
		a.notePlayerInteraction()
		a.player.volume = max(0, a.player.volume-0.05)
		a.reportDLNAReceivedAudio(true, false)
		a.applyPlayerAudio(true, false)
	})
	c.OnShortcut(0, ui.KeyEscape, func() {
		a.notePlayerInteraction()
		if a.player.volumePopoverOpen {
			a.player.volumePopoverOpen = false
		} else if a.player.dlnaModalOpen {
			a.player.dlnaModalOpen = false
		} else if a.player.drawerOpen {
			a.player.drawerOpen = false
		} else if a.player.controlsHidden {
			a.player.controlsHidden = false
		}
	})

	vp := a.player.video
	attached := a.hasCurrentAttachedVideo()
	pos := a.currentPlayerPosition()
	var liveDur time.Duration
	if attached {
		var audioErr error
		if audio := a.player.fusionAudioVideo; audio != nil {
			audioErr = audio.Err()
		}
		if audioErr != nil {
			a.failFusionAudioPlayback(a.player.loadReqID, "融合音轨播放失败", audioErr)
			vp = nil
		} else if vErr := vp.Err(); vErr != nil {
			a.player.loadErr = vErr.Error()
			a.player.statusHint = "播放出错：" + vErr.Error()
			a.handlePlaybackFailure(a.player.loadReqID)
		} else if exitErr := a.player.relaySess.ExitErr(); exitErr != nil {
			a.player.loadErr = "增强引擎异常退出：" + exitErr.Error()
			a.player.statusHint = a.player.loadErr
			a.handlePlaybackFailure(a.player.loadReqID)
		} else if vp.Ended() && a.player.lookback == nil && !a.player.isLocalFile && a.player.relaySess.LiveEOFAfterEndList() {
			a.player.loadErr = "增强引擎异常退出：直播流已结束 (EOF)"
			a.player.statusHint = a.player.loadErr
			a.handlePlaybackFailure(a.player.loadReqID)
		} else {
			if a.player.lookback != nil && vp.Ended() {
				if !ex.catchupEndedHandled || ex.catchupEndedReqID != a.player.loadReqID || ex.catchupEndedVP != vp {
					ex.catchupEndedHandled = true
					ex.catchupEndedReqID = a.player.loadReqID
					ex.catchupEndedVP = vp
					a.handleCatchupPlaybackEnded()
					vp = a.player.video
					attached = a.hasCurrentAttachedVideo()
					pos = a.currentPlayerPosition()
				}
			} else if !vp.Ended() {
				ex.catchupEndedHandled = false
			}
			// First-frame & audio-only ("只有声音没有画面") watchdog for live/local sessions.
			if attached && vp != nil {
				vpReady := vp.Ready()
				if a.testVideoReady != nil {
					vpReady = a.testVideoReady(vp)
				}
				if a.player.loadErr == "" && a.player.playing && !vpReady && !vp.Ended() &&
					(a.player.relaySess != nil || (a.player.isLocalFile && !a.disableVideoOpen)) &&
					!a.isConfirmedAudioOnlyStream() {
					actualPos := vp.Position()
					advancedNoFrame := a.player.pendingSeek == nil && actualPos >= a.player.videoStartPos+1800*time.Millisecond
					switch {
					case runtime.GOOS == "darwin" && a.player.relaySess != nil && a.player.relaySess.RelayMode == "hls-proxy" &&
						a.player.metrics != nil && strings.EqualFold(a.player.metrics.VideoCodec, "hevc"):
						a.handleNoVideoFrameEscalation(a.player.loadReqID, "检测到 HEVC-TS 仅音频流")
						vp = a.player.video
						attached = a.hasCurrentAttachedVideo()
					case advancedNoFrame:
						a.handleNoVideoFrameEscalation(a.player.loadReqID, "检测到仅音频无画面")
						vp = a.player.video
						attached = a.hasCurrentAttachedVideo()
					case !a.player.videoAttachedAt.IsZero() && time.Since(a.player.videoAttachedAt) >= a.firstFrameWatchdogDeadline():
						a.handleNoVideoFrameEscalation(a.player.loadReqID, "首帧画面解码超时")
						vp = a.player.video
						attached = a.hasCurrentAttachedVideo()
					default:
						c.After(350 * time.Millisecond)
					}
				}
			}
			if attached && vp != nil {
				if vp.Ready() {
					a.player.autoNextHops = 0
				}
				liveDur = vp.Duration()
				if liveDur > 0 {
					a.player.knownDuration = liveDur
				}
				if a.isCurrentDLNAReceivedMedia() {
					a.reportDLNAReceivedPosition(pos, a.effectivePlayerDuration())
				}
				if a.player.fusionEngine != nil && a.player.playing {
					a.player.fusionEngine.Step()
				}
				if liveDur > 0 {
					if !a.player.appliedResume && a.player.resumeSec > 2 && vp.Ready() {
						if a.player.resumeSec < liveDur.Seconds()-5 {
							pos = time.Duration(a.player.resumeSec * float64(time.Second))
							a.seekPlayerTo(pos, liveDur)
							a.player.statusHint = "已从上次位置继续播放 (" + formatMediaDuration(pos) + ")"
						} else {
							a.player.appliedResume = true
						}
					}
					if a.player.subtitleMode >= 2 && len(a.player.subCues) == 0 && a.player.subSession != nil && !a.player.subSessionFinite {
						if a.player.playing {
							a.startCurrentLiveSubtitleSession(pos)
						} else {
							a.stopLiveASRCapture(false)
						}
					}
					if time.Since(a.player.lastSavedProgAt) > 10*time.Second && vp.Playing() {
						a.player.lastSavedProgAt = time.Now()
						a.saveActivePlaybackProgress()
					}
				}
				if a.player.drawerOpen || a.player.subtitleMode > 0 || a.isCurrentMediaFinite(liveDur) || a.player.fusionEngine != nil || a.player.relaySess != nil {
					c.After(500 * time.Millisecond)
				}
			}
		}
	}
	effDur := a.effectivePlayerDuration()
	if effDur > 0 {
		a.player.seekPos = min(1, max(0, pos.Seconds()/effDur.Seconds()))
	}

	ch := a.player.channel
	chName := "未选择频道"
	if ch != nil {
		chName = ch.Name()
	}
	routes := a.currentPlayerRoutes()
	playURL := a.activePlayerURL()
	if a.player.lookback != nil {
		playURL = a.player.lookback.CatchupURL
	}
	bar := c.TitleBar()
	barH := resolvedTitleBarHeight(bar)

	var topBarHovered bool
	ui.Box(c.Key("player-root")).Fill().Clip().Background(ui.Hex("#000000")).ObserveInput(func(ev ui.InputEvent) {
		switch ev.Kind {
		case ui.InputKeyDown, ui.InputKeyUp:
			if ev.Key == ui.KeyH {
				return
			}
			a.notePlayerInteraction()
		case ui.InputText, ui.InputCommand,
			ui.InputPointerDown, ui.InputPointerUp, ui.InputScroll:
			a.notePlayerInteraction()
		}
	}).Children(func() {
		// Full-bleed cinema-black GPU Video Canvas filling edge-to-edge under a completely transparent floating titlebar.
		canvasEl := ui.Box(c.Key("pw-canvas")).Fill().Clip().Background(ui.Hex("#000000"))
		if canvasEl.Pressed() || canvasEl.Clicked() {
			a.notePlayerInteraction()
			a.player.volumePopoverOpen = false
		}
		canvasEl.Children(func() {
			if vp != nil && a.player.loadErr == "" {
				fit := ui.Contain
				if a.player.aspectIdx == 2 {
					fit = ui.Cover
				}
				if a.player.aspectIdx == 1 || a.player.aspectIdx == 3 {
					winW, winH := c.Size()
					availW := max(float32(16), winW)
					availH := max(float32(9), winH)
					ratioW, ratioH := float32(16.0), float32(9.0)
					if a.player.aspectIdx == 3 {
						ratioW, ratioH = 4.0, 3.0
					}
					boxW := availW
					boxH := boxW * ratioH / ratioW
					if boxH > availH {
						boxH = availH
						boxW = boxH * ratioW / ratioH
					}
					ui.Box(c).Fill().Center().Children(func() {
						ui.Video(c.Key("pw-native-video"), vp).Size(boxW, boxH).Fit(ui.FillBox)
					})
				} else {
					ui.Video(c.Key("pw-native-video"), vp).Fill().Fit(fit)
				}
				if attached && a.player.fusionAudioVideo != nil {
					a.player.fusionAudioMounted = true
					ui.Video(c.Key("pw-fusion-audio"), a.player.fusionAudioVideo).Absolute().Top(0).Left(0).Size(1, 1).Opacity(0)
				}

				if !vp.Ready() || vp.Buffering() {
					ui.Box(c).Absolute().Top(barH + 8).Left(14).Radius(14).Clip().Material(glass.Blur{Radius: 14}).Children(func() {
						ui.Row(c).Padding(6, 12).Radius(14).
							Background(ui.RGBA(18, 22, 28, 0.76)).Border(1, ui.RGBA(255, 255, 255, 0.14)).
							AlignItems(ui.Center).Gap(8).Children(func() {
							feedback.Spin(c, feedback.SpinProps{Size: theme.Small}, nil)
							msg := "正在缓冲..."
							if !vp.Ready() {
								msg = "正在解码首帧..."
							}
							ui.Text(c, msg).FontSize(12).TextColor(ui.Hex("#FFFFFF"))
						})
					})
				}
			} else {
				ui.Column(c).Fill().Center().Gap(12).Padding(barH+16, 24, 88, 24).Children(func() {
					if a.player.loading {
						feedback.Spin(c, feedback.SpinProps{Size: theme.Large}, nil)
					} else {
						ui.Box(c).Size(64, 64).Radius(32).Center().
							Background(ui.RGBA(255, 255, 255, 0.10)).Border(1, ui.RGBA(255, 255, 255, 0.18)).Children(func() {
							ic := lucide.Play()
							if a.player.playing && a.player.loadErr == "" {
								ic = lucide.Pause()
							}
							ui.Icon(c, ic).FontSize(24).TextColor(ui.Hex("#FFFFFF"))
						})
					}
					ui.Text(c, chName).FontSize(19).FontWeight(600).TextColor(ui.Hex("#FFFFFF"))
					if a.player.loadErr != "" {
						ui.Box(c).MaxWidth(440).Children(func() {
							feedback.Alert(c, a.player.loadErr, feedback.AlertProps{Type: feedback.Error})
						})
						ui.Row(c).Gap(8).Children(func() {
							if action.Button(c.Key("pw-retry"), tr("重新连接"), action.ButtonProps{
								Variant: action.Primary,
							}).Clicked() {
								a.resetPlaybackFallbackState()
								a.player.autoNextHops = 0
								a.restartPlayerPlayback()
							}
							if action.Button(c.Key("pw-retry-enhanced"), tr("用增强引擎重试"), action.ButtonProps{
								Variant: action.Default,
							}).Clicked() {
								if a.player.triedEnhancedFallback || a.player.compatTranscodeExhausted || (a.settings.defaultPlayer == "自动 2" && a.player.triedSystemFallback) {
									a.player.triedCompatTranscode = true
								}
								a.player.triedEnhancedFallback = true
								a.restartPlayerPlayback()
							}
							if action.Button(c.Key("pw-err-iina"), tr("用 IINA 打开"), action.ButtonProps{
								Variant: action.Filled,
							}).Clicked() {
								a.launchCurrentInExternal(player.ExternalIINA)
							}
						})
					} else if a.player.statusHint != "" && a.player.statusHint != "播放就绪" {
						ui.Text(c, a.player.statusHint).FontSize(12).TextColor(ui.RGBA(255, 255, 255, 0.72))
					}
				})
			}

			// Evaluate auto-hide state before painting HUD, floating bottom dock, and transparent top bar.
			autoHidden := a.playerControlsAutoHidden()
			ex.autoHiddenControls = autoHidden
			ex.renderedControlsAutoHidden = autoHidden
			if !autoHidden && !ex.controlsHovered && !ex.lastInteraction.IsZero() && a.player.playing && a.player.loadErr == "" &&
				!a.player.drawerOpen && !a.player.miniMode && !a.player.dlnaModalOpen {
				if rem := playerControlsIdleTimeout - time.Since(ex.lastInteraction); rem > 0 {
					c.After(rem + 50*time.Millisecond)
				}
			}
			hideControls := a.playerControlsHidden()
			hudHovered := false

			// Top-right frosted-glass Channel Info HUD card (matching APTV 26-player-initial.png & 26-player-controls.png).
			if a.settings.showChannelInfo && ch != nil && a.player.loadErr == "" && !a.player.miniMode && !a.player.drawerOpen && !hideControls {
				winW, _ := c.Size()
				hudW := float32(332)
				if winW > 0 && winW-28 < hudW {
					hudW = max(236, winW-28)
				}
				var resFPSParts []string
				var vw, vh int
				if attached && vp != nil {
					vw, vh = vp.Size()
				}
				if (vw <= 0 || vh <= 0) && a.player.metrics != nil {
					vw, vh = a.player.metrics.Width, a.player.metrics.Height
				}
				if vw > 0 && vh > 0 {
					resFPSParts = append(resFPSParts, fmt.Sprintf("%d × %d", vw, vh))
				}
				if a.player.metrics != nil && a.player.metrics.FPS > 0 {
					resFPSParts = append(resFPSParts, fmt.Sprintf("%.0f FPS", a.player.metrics.FPS))
				}
				audioLayoutStr := formatAPTVAudioLayout(a.player.metrics, tr)
				var bitrateVal int64
				if a.player.metrics != nil {
					bitrateVal = a.player.metrics.VideoBitrate
				}
				var speedBps float64
				if attached && a.player.relaySess != nil {
					speedBps = a.player.relaySess.BytesPerSecond()
				}
				curProg, nextProg := a.currentAndNextLiveEPG()
				hasMeta := len(resFPSParts) > 0 || audioLayoutStr != "" || a.player.connectLatencyMs > 0
				hasHUDContent := hasMeta || len(routes) > 1 || curProg != nil || nextProg != nil || attached

				if hasHUDContent {
					hudOuter := ui.Box(c.Key("pw-info-hud")).Absolute().Top(barH + 6).Right(14).Width(hudW).
						Radius(16).Clip().Material(glass.Blur{Radius: 18})
					hudHovered = hudOuter.Hovered()
					hudOuter.Children(func() {
						ui.Column(c).FillWidth().Padding(13, 15).Radius(16).Gap(7).
							Background(ui.RGBA(18, 22, 28, 0.74)).
							Border(1, ui.RGBA(255, 255, 255, 0.14)).Children(func() {
							// Row 1: bold white channel name + circular channel logo badge.
							ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
								ui.Text(c, chName).FontSize(17).FontWeight(700).TextColor(ui.Hex("#FFFFFF")).Grow(1).MinWidth(0).SingleLine()
								cfgForLogo := a.findConfigByID(a.player.configID)
								logoBmp := a.getLogoBitmapForConfig(cfgForLogo, chName, false)
								ui.Box(c).Size(36, 36).Radius(18).Shrink(0).Center().Clip().
									Background(ui.RGBA(255, 255, 255, 0.12)).Border(1.5, ui.RGBA(255, 255, 255, 0.82)).Children(func() {
									if logoBmp != nil {
										ui.Image(c, logoBmp).Size(28, 28).Fit(ui.Contain)
									} else {
										ui.Icon(c, lucide.Tv()).FontSize(16).TextColor(ui.Hex("#FFFFFF"))
									}
								})
							})

							// Row 2: Resolution · FPS · SDR · Audio layout · Green latency pill.
							if hasMeta {
								ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Wrap().Children(func() {
									if len(resFPSParts) > 0 {
										ui.Text(c, strings.Join(resFPSParts, " · ")).FontSize(12).TextColor(ui.RGBA(255, 255, 255, 0.90)).SingleLine()
										ui.Box(c).Padding(1, 5).Radius(4).Background(ui.RGBA(255, 255, 255, 0.16)).Children(func() {
											ui.Text(c, "SDR").FontSize(10).FontWeight(600).TextColor(ui.Hex("#FFFFFF")).SingleLine()
										})
									}
									if audioLayoutStr != "" {
										ui.Text(c, audioLayoutStr).FontSize(11.5).TextColor(ui.RGBA(255, 255, 255, 0.80)).SingleLine()
									}
									if a.player.connectLatencyMs > 0 {
										ui.Box(c).Padding(1, 6).Radius(4).Background(ui.RGBA(34, 197, 94, 0.22)).Children(func() {
											ui.Text(c, fmt.Sprintf("%d ms", a.player.connectLatencyMs)).FontSize(10.5).Font("monospace").TextColor(ui.Hex("#4ADE80")).SingleLine()
										})
									}
								})
							}

							// Row 3: Bitrate & Download speed on left + clickable 1/N 线路 > on right.
							ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
								spdText := "0 B/s"
								if speedBps > 0 {
									spdText = player.FormatNetworkSpeed(speedBps)
								}
								rateLine := fmt.Sprintf("%s %s · %s %s", tr("码率"), formatAPTVCompactBitrate(bitrateVal), tr("下载"), spdText)
								ui.Text(c, rateLine).FontSize(11.5).TextColor(ui.RGBA(255, 255, 255, 0.68)).Grow(1).MinWidth(0).SingleLine()

								routeStr := fmt.Sprintf("%d/%d %s", a.player.activeRoute+1, max(1, len(routes)), tr("线路"))
								routeBtn := ui.ButtonBase(c.Key("pw-hud-routes")).Row().AlignItems(ui.Center).Gap(2).
									Padding(2, 4).Radius(6).Cursor(ui.CursorPointer).Label(routeStr)
								if routeBtn.Hovered() {
									routeBtn.Background(ui.RGBA(255, 255, 255, 0.14))
								}
								routeBtn.Children(func() {
									ui.Text(c, routeStr).FontSize(11.5).TextColor(ui.RGBA(255, 255, 255, 0.84)).SingleLine()
									ui.Icon(c, lucide.ChevronRight()).FontSize(12).TextColor(ui.RGBA(255, 255, 255, 0.72))
								})
								if routeBtn.Clicked() {
									a.notePlayerInteraction()
									a.player.drawerTab = 2
									a.player.drawerOpen = true
								}
							})

							// EPG section: coral-red dot 正在播放 + 即将播放.
							if curProg != nil || nextProg != nil {
								ui.Box(c).FillWidth().Height(1).Background(ui.RGBA(255, 255, 255, 0.14))
								ui.Column(c).FillWidth().Gap(4).Children(func() {
									if curProg != nil && curProg.Title != "" {
										ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
											ui.Box(c).Size(6, 6).Radius(3).Shrink(0).Background(aptvCoral)
											ui.Text(c, tr("正在播放")).FontSize(11).TextColor(ui.RGBA(255, 255, 255, 0.68)).Shrink(0).SingleLine()
											ui.Text(c, curProg.Title).FontSize(12).FontWeight(600).TextColor(ui.Hex("#FFFFFF")).Grow(1).MinWidth(0).SingleLine()
										})
									}
									if nextProg != nil && nextProg.Title != "" {
										ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
											ui.Box(c).Size(6, 6).Shrink(0)
											ui.Text(c, tr("即将播放")).FontSize(11).TextColor(ui.RGBA(255, 255, 255, 0.56)).Shrink(0).SingleLine()
											ui.Text(c, nextProg.Title).FontSize(11.5).TextColor(ui.RGBA(255, 255, 255, 0.76)).Grow(1).MinWidth(0).SingleLine()
										})
									}
								})
							}
						})
					})
				}
			}

			// Subtitle overlay (sits cleanly above the bottom Liquid Glass 3-pill dock).
			a.renderPlayerSubtitleOverlay(c, pos)

			// Floating horizontal Volume Capsule Popover above bottom-right pill (APTV 26-player-controls.png).
			// The transparent bottom 6px hover bridge touches the top edge of pw-overlay-dock (Bottom 58) with zero air gap.
			dockHovered := false
			volPopHovered := false
			volBtnHovered := false
			if a.player.volumePopoverOpen && !hideControls && !a.player.miniMode {
				volBridge := ui.Box(c.Key("pw-vol-popover")).Absolute().Bottom(58).Right(16).Padding(0, 0, 6, 0)
				if volBridge.Hovered() || volBridge.Pressed() {
					volPopHovered = true
					dockHovered = true
				}
				volBridge.Children(func() {
					volPopEl := ui.Row(c).Width(156).Height(38).Radius(19).Padding(0, 12).AlignItems(ui.Center).
						Material(glass.Glass{Style: glass.Clear, Tint: ui.RGBA(14, 18, 26, 0.58)})
					if volPopEl.Hovered() || volPopEl.Pressed() {
						volPopHovered = true
						dockHovered = true
					}
					volPopEl.Children(func() {
						volSl := aptvGlassSlider(c.Key("pw-vol"), &a.player.volume, 0, 1, tr("音量"), tr("音量"))
						if volSl.Hovered() || volSl.Pressed() {
							volPopHovered = true
							dockHovered = true
						}
						if volSl.Changed() {
							unmuted := a.player.volume > 0 && a.player.muted
							if unmuted {
								a.player.muted = false
							}
							a.reportDLNAReceivedAudio(true, unmuted)
							a.applyPlayerAudio(true, unmuted)
						}
					})
				})
			}

			// Real APTV Floating 3-Pill Liquid Glass Bottom Dock:
			// [Play/Pause circle]  [Seek / Live capsule]  [Volume · Subtitle · Enhance · Settings capsule]
			if !hideControls {
				dockEl := ui.Row(c.Key("pw-overlay-dock")).Absolute().Bottom(14).Left(16).Right(16).
					AlignItems(ui.Center).Gap(10)
				if dockEl.Hovered() {
					dockHovered = true
				}
				dockEl.Children(func() {
					// Pill 1: Circular Play/Pause Liquid Glass button (44x44).
					playIcon := lucide.Play()
					playLabel := tr("播放")
					if a.player.playing {
						playIcon = lucide.Pause()
						playLabel = tr("暂停")
					}
					playPill := ui.ButtonBase(c.Key("pw-play")).Size(44, 44).Radius(22).Shrink(0).Center().
						Cursor(ui.CursorPointer).Label(playLabel).Tooltip(playLabel).
						Material(glass.Glass{Style: glass.Clear, Tint: aptvGlassTint, Interactive: true})
					playPill.Children(func() {
						ui.Icon(c, playIcon).FontSize(20).TextColor(ui.Hex("#FFFFFF"))
					})
					if playPill.Clicked() {
						a.notePlayerInteraction()
						a.togglePlayerPlayPause()
					}

					// Pill 2: Center Liquid Glass Seek / Live capsule (Grow 1, 44px height).
					ui.Row(c.Key("pw-center-pill")).Grow(1).MinWidth(0).Height(44).Radius(22).
						Padding(0, 16).AlignItems(ui.Center).Gap(10).
						Material(glass.Glass{Style: glass.Clear, Tint: ui.RGBA(14, 18, 26, 0.50)}).Children(func() {
						if effDur > 0 {
							ui.Column(c).Grow(1).MinWidth(0).Children(func() {
								sl := aptvGlassSlider(c.Key("pw-seek"), &a.player.seekPos, 0, 1, tr("播放进度"), tr("拖动定位播放进度"))
								if sl.Changed() && attached {
									a.seekPlayerTo(time.Duration(a.player.seekPos*float64(effDur)), effDur)
								}
							})
							ui.Text(c, fmt.Sprintf("%s / %s", formatMediaDuration(pos), formatMediaDuration(effDur))).
								FontSize(12.5).FontWeight(500).Font("monospace").TextColor(ui.Hex("#FFFFFF")).Shrink(0).SingleLine()
						} else {
							badgeLbl := tr("直播")
							if a.player.lookback != nil {
								badgeLbl = tr("回看")
							}
							ui.Row(c).AlignItems(ui.Center).Gap(6).Shrink(0).Children(func() {
								ui.Box(c).Size(7, 7).Radius(3.5).Background(aptvCoral)
								ui.Text(c, badgeLbl).FontSize(12.5).FontWeight(600).TextColor(ui.Hex("#FFFFFF")).SingleLine()
							})
							if len(a.player.playlist) > 1 && !a.player.miniMode {
								ui.Row(c).AlignItems(ui.Center).Gap(2).Shrink(0).Children(func() {
									if aptvGlassIcon(c.Key("pw-prev"), lucide.SkipBack(), tr("上一频道"), "", tr("上一频道"), false).Clicked() {
										a.switchPlayerChannel(-1, false)
									}
									if aptvGlassIcon(c.Key("pw-next"), lucide.SkipForward(), tr("下一频道"), "", tr("下一频道"), false).Clicked() {
										a.switchPlayerChannel(1, false)
									}
								})
							}
							ui.Spacer(c)
							spdStr := "LIVE"
							if attached && a.player.relaySess != nil {
								if bps := a.player.relaySess.BytesPerSecond(); bps > 0 {
									spdStr = player.FormatNetworkSpeed(bps)
								}
							}
							ui.Text(c, spdStr).FontSize(12).Font("monospace").TextColor(ui.RGBA(255, 255, 255, 0.82)).Shrink(0).SingleLine()
						}
					})

					// Pill 3: Right Action Liquid Glass capsule (Volume · Subtitle · Enhance · Gear).
					ui.Toolbar(c.Key("pw-options"), func() {
						ui.Row(c.Key("pw-right-pill")).Height(44).Radius(22).Padding(0, 6).
							AlignItems(ui.Center).Gap(2).Shrink(0).
							Material(glass.Glass{Style: glass.Clear, Tint: aptvGlassTint}).Children(func() {
							volIcon := lucide.Volume2()
							switch {
							case a.player.muted || a.player.volume == 0:
								volIcon = lucide.VolumeX()
							case a.player.volume < 0.5:
								volIcon = lucide.Volume1()
							}
							volBtn := aptvGlassIcon(c.Key("pw-mute"), volIcon, tr("静音"), tr("音量"), tr("音量"), a.player.muted)
							if volBtn.Hovered() {
								volBtnHovered = true
								if !a.player.miniMode {
									a.player.volumePopoverOpen = true
								}
							}
							if volBtn.Clicked() {
								a.notePlayerInteraction()
								a.player.muted = !a.player.muted
								if !a.player.miniMode {
									a.player.volumePopoverOpen = true
								}
								a.reportDLNAReceivedAudio(false, true)
								a.applyPlayerAudio(false, true)
							}

							if !a.player.miniMode {
								// Subtitle icon menu button (shows crisp CC glyph, preserves both accessible labels).
								subLbl := a.playerSubtitleLabel()
								subBtn := aptvGlassIcon(c.Key("pw-sub-menu"), lucide.Captions(), tr("字幕设置"), subLbl, subLbl, a.player.subtitleMode >= 2)
								subBtn.Menu(func(m *ui.Menu) {
									if m.Item(tr("关闭字幕")).Checked(a.player.subtitleMode == 0).Chosen() {
										a.player.subtitleMode = 0
										a.stopPlayerSubtitles()
									}
									if a.player.metrics != nil && len(a.player.metrics.SubtitleTracks) > 0 {
										for i, trk := range a.player.metrics.SubtitleTracks {
											if m.Item(trk.DisplayName(tr("内嵌字幕"))).Checked(a.player.subtitleMode == 1 && a.player.subTrackIdx == i).Chosen() {
												a.player.subtitleMode = 1
												a.player.subTrackIdx = i
												a.stopPlayerSubtitles()
												target, ua, hdrs, pURL, _ := a.currentSubtitleStreamTarget(playURL, false)
												a.extractEmbeddedSubtitlesAsync(target, ua, hdrs, pURL, i, a.player.loadReqID, a.player.subGen)
											}
										}
									} else {
										if m.Item(tr("自动内嵌字幕")).Checked(a.player.subtitleMode == 1).Chosen() {
											a.player.subtitleMode = 1
											a.stopPlayerSubtitles()
										}
									}
									m.Separator()
									if m.Item(tr("内嵌显示")).Checked(!a.settings.subFloating).Chosen() {
										a.settings.subFloating = false
										_ = a.persistUIState()
										a.invalidateOtherWindows()
									}
									if m.Item(tr("浮动显示")).Checked(a.settings.subFloating).Chosen() {
										a.settings.subFloating = true
										_ = a.persistUIState()
										a.invalidateOtherWindows()
									}
									m.Separator()
									if m.Item(tr("加载本地字幕 (.srt/.vtt/.ass)...")).Chosen() {
										a.importSidecarSubtitleAsync()
									}
									if m.Item(tr("AI 实时字幕")).Checked(a.player.subtitleMode == 2).Chosen() {
										a.player.subtitleMode = 2
										a.startCurrentLiveSubtitleSession(pos)
									}
									if m.Item(tr("AI 双语翻译字幕")).Checked(a.player.subtitleMode == 3).Chosen() {
										a.player.subtitleMode = 3
										a.startCurrentLiveSubtitleSession(pos)
									}
								})

								// Enhance icon menu button (APTV Sparkles ✨ glyph).
								if a.settings.videoEnhanceEnabled {
									enhOn := a.player.qualityEnhance || a.player.frameInterp
									enhLabel := tr("增强")
									if enhOn {
										enhLabel = tr("增强") + " · " + tr("开")
									}
									enhBtn := aptvGlassIcon(c.Key("pw-enh-menu"), lucide.Sparkles(), tr("画面增强"), enhLabel, enhLabel, enhOn)
									enhBtn.Menu(func(m *ui.Menu) {
										if m.Item(tr("画质增强 (反交错/硬件超分)")).Checked(a.player.qualityEnhance).Chosen() {
											a.player.qualityEnhance = !a.player.qualityEnhance
											a.restartPlayerPlayback()
										}
										if m.Item(tr("帧率增强（2x 倍帧）")).Checked(a.player.frameInterp).Chosen() {
											a.player.frameInterp = !a.player.frameInterp
											a.restartPlayerPlayback()
										}
									})
								}
							}

							// Real APTV Settings Gear (⚙) menu consolidating Aspect, Audio, Speed, EPG, Routes, Channels, Favorite, External, PiP, HUD, Fullscreen!
							gearBtn := aptvGlassIcon(c.Key("pw-gear-menu"), lucide.Settings(), tr("播放设置"), "", tr("播放设置"), false)
							gearBtn.Menu(func(m *ui.Menu) {
								for i, lbl := range aspectLabels {
									if m.Item(tr("画面显示") + "：" + playerAspectLabel(a.settings.language, lbl)).Checked(a.player.aspectIdx == i).Chosen() {
										a.player.aspectIdx = i
									}
								}
								m.Separator()
								if a.player.metrics == nil || len(a.player.metrics.AudioTracks) == 0 {
									m.Item(tr("音频") + "：" + tr("默认音轨")).Checked(true)
								} else {
									for i, trk := range a.player.metrics.AudioTracks {
										if m.Item(tr("音频") + "：" + trk.DisplayName(tr("音轨"))).Checked(a.player.audioTrackIdx == i).Chosen() {
											a.player.audioTrackIdx = i
											a.player.audioTrackExplicit = true
											a.restartPlayerPlayback()
										}
									}
								}
								m.Separator()
								for i, lbl := range rateLabels {
									if m.Item(tr("播放速度") + "：" + lbl).Checked(a.player.rateIdx == i).Chosen() {
										a.player.rateIdx = i
										if attached {
											vp.SetRate(rateValues[i])
											if a.player.fusionAudioVideo != nil {
												a.player.fusionAudioVideo.SetRate(rateValues[i])
											}
											if a.player.fusionEngine != nil {
												a.player.fusionEngine.SetBaseRate(rateValues[i])
											}
										}
									}
								}
								m.Separator()
								if m.Item(tr("查看节目单")).Chosen() {
									if a.hasPlayerCompanionWindows() {
										a.openPlayerEPGWindow()
									} else {
										a.player.drawerTab = 1
										a.player.drawerOpen = true
									}
								}
								if len(routes) > 1 {
									if m.Item(fmt.Sprintf("%s (%d)", tr("备选线路"), len(routes))).Chosen() {
										a.player.drawerTab = 2
										a.player.drawerOpen = true
									}
								}
								if len(a.player.playlist) > 1 {
									if m.Item(tr("频道列表")).Checked(a.player.drawerOpen && a.player.drawerTab == 3).Chosen() {
										if a.player.drawerOpen && a.player.drawerTab == 3 {
											a.player.drawerOpen = false
										} else {
											a.player.drawerTab = 3
											a.player.drawerOpen = true
										}
									}
								}
								if ch != nil {
									cfgForFav := a.findConfigByID(a.player.configID)
									isFav := a.isChannelFavorited(cfgForFav, ch)
									favLbl := tr("收藏")
									if isFav {
										favLbl = tr("取消收藏")
									}
									if m.Item(favLbl).Checked(isFav).Chosen() {
										_ = a.toggleFavoriteFromConfig(cfgForFav, ch)
									}
								}
								m.Separator()
								if !a.player.miniMode {
									if m.Item(tr("使用 IINA 打开")).Chosen() {
										a.launchCurrentInExternal(player.ExternalIINA)
									}
									if m.Item(tr("使用 VLC 打开")).Chosen() {
										a.launchCurrentInExternal(player.ExternalVLC)
									}
									m.Separator()
								}
								if m.Item(tr("迷你小窗 / 画中画")).Checked(a.player.miniMode).Chosen() {
									a.togglePlayerMiniMode()
								}
								hudHidden := a.player.controlsHidden || ex.renderedControlsAutoHidden || a.playerControlsAutoHidden()
								hudLbl := tr("隐藏控制栏 (H)")
								if hudHidden {
									hudLbl = tr("显示控制栏 (H)")
								}
								if m.Item(hudLbl).Chosen() {
									if hudHidden {
										a.player.controlsHidden = false
										ex.renderedControlsAutoHidden = false
										a.notePlayerInteraction()
									} else {
										a.player.controlsHidden = true
									}
								}
								fsLbl := tr("全屏 (F)")
								if a.player.fullScreen {
									fsLbl = tr("退出全屏 (F)")
								}
								if m.Item(fsLbl).Checked(a.player.fullScreen).Chosen() {
									a.togglePlayerFullScreen()
								}
							})
						})
					}).Label(tr("播放选项")).Shrink(0)
				})
			}
			// Completely transparent floating top titlebar over the full-bleed video canvas.
			topBarEl := ui.Row(c.Key("pw-top-bar")).Absolute().Top(0).Left(0).Right(0).Height(barH).
				AlignItems(ui.Center).Padding(0, bar.Right+12, 0, max(bar.Left+10, 16)).Gap(8).DragWindow()
			topBarHovered = topBarEl.Hovered()
			if !hideControls || a.player.loadErr != "" || a.player.drawerOpen || a.player.miniMode {
				topBarEl.Children(func() {
					ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Center).Gap(8).Children(func() {
						ui.Text(c, chName).FontSize(14).FontWeight(600).
							TextColor(ui.Hex("#FFFFFF")).
							TextShadow(0, 1, 4, ui.RGBA(0, 0, 0, 0.72)).SingleLine()
						if a.player.lookback != nil {
							lobeTag(c, tr("回看"), display.TagError, display.TagSolid)
						}
					})

					ui.Toolbar(c.Key("pw-top-toolbar"), func() {
						if a.player.lookback != nil {
							if action.Button(c.Key("pw-back-live"), tr("返回直播"), action.ButtonProps{
								Variant: action.Primary,
								Size:    theme.Small,
							}).Clicked() {
								a.exitCatchupToLive()
							}
						}
						if !a.player.miniMode {
							if aptvTopBarIcon(c.Key("pw-cast"), lucide.Airplay(), tr("投电视"), a.player.dlnaModalOpen) {
								a.notePlayerInteraction()
								a.player.volumePopoverOpen = false
								if a.dlnaCtrl != nil && a.player.dlnaStatus.State != dlna.CastStopping {
									a.player.dlnaStatus = a.dlnaCtrl.Status()
								}
								a.startDLNADiscoveryAsync()
								if a.hasPlayerCompanionWindows() {
									a.openPlayerCastWindow()
								} else {
									a.player.dlnaModalOpen = true
								}
							}
							if aptvTopBarIcon(c.Key("pw-info-btn"), lucide.Info(), tr("简介"), a.player.drawerOpen && a.player.drawerTab == 0) {
								a.notePlayerInteraction()
								a.player.volumePopoverOpen = false
								if a.hasPlayerCompanionWindows() {
									a.openPlayerInfoWindow()
								} else {
									if a.player.drawerOpen && a.player.drawerTab == 0 {
										a.player.drawerOpen = false
									} else {
										a.player.drawerTab = 0
										a.player.drawerOpen = true
									}
								}
							}
						}
						pinSvg := lucide.Pin()
						if a.player.pinned {
							pinSvg = lucide.PinOff()
						}
						if aptvTopBarIcon(c.Key("pw-pin"), pinSvg, tr("窗口置顶"), a.player.pinned) {
							a.player.pinned = !a.player.pinned
							if onPinChange != nil {
								onPinChange(a.player.pinned)
							}
						}
					}).Label(tr("播放器窗口操作")).Shrink(0)
				})
			}

			if a.player.volumePopoverOpen && !volBtnHovered && !volPopHovered && ex.lastPointerValid && !dockHovered {
				a.player.volumePopoverOpen = false
			}
			nowControlsHovered := topBarHovered || dockHovered || hudHovered
			if nowControlsHovered && !ex.controlsHovered {
				a.notePlayerInteraction()
			}
			if ex.controlsHovered && !nowControlsHovered {
				// Pointer left the controls chrome: re-arm the 3s auto-hide countdown.
				a.notePlayerInteraction()
				if a.player.playing && a.player.loadErr == "" &&
					!a.player.drawerOpen && !a.player.miniMode && !a.player.dlnaModalOpen {
					c.After(playerControlsIdleTimeout + 50*time.Millisecond)
				}
			}
			ex.controlsHovered = nowControlsHovered
			// Non-blocking floating companion panel inside pw-canvas (below transparent top bar, above bottom controls).
			if a.player.drawerOpen {
				a.renderPlayerCompanionPanel(c, routes, bar)
			}
		})
	})

	// DLNA Casting sheet (when opened in single-window / headless mode).
	a.renderPlayerDLNAModal(c, effDur > 0, effDur)
	a.flushToasts(c)
	ui.ToastViewportBase(c, func(viewport ui.Element, toasts []ui.Toast) {
		viewport.Justify(ui.Start).AlignItems(ui.Center).Padding(barH+8, 12, 0, 12).Gap(8).PassThrough()
		for _, notice := range toasts {
			accent := tk.Info
			switch notice.Type {
			case "success":
				accent = tk.Success
			case "warning":
				accent = tk.Warning
			case "error":
				accent = tk.Error
			}
			toast := ui.ToastBase(c, notice)
			toast.Root.Row().MaxWidth(520).AlignItems(ui.Center).Gap(10).Padding(8, 12).
				Background(tk.BgElevated).Border(1, tk.Border).Radius(tk.BorderRadiusLG).Children(func() {
				ui.Box(c).Width(4).Height(16).Shrink(0).Radius(2).Background(accent)
				ui.Column(c).MinWidth(0).Shrink(1).Gap(2).Children(func() {
					ui.Text(c, notice.Title).FontWeight(600).TextColor(tk.Text)
					if notice.Description != "" {
						ui.Text(c, notice.Description).TextColor(tk.TextDescription)
					}
				})
				if notice.Action != "" {
					toast.ActionButton().TextColor(accent).Children(func() { ui.Text(c, notice.Action) })
				}
				toast.CloseButton().Label("关闭通知").Size(24, 24).Center().Shrink(0).
					TextColor(tk.TextDescription).Children(func() { ui.Icon(c, lucide.X()).Size(14, 14) })
			})
		}
	})
}

// playerInfoWindowView renders the independent 频道信息 companion window (APTV 26-player-info.png).
func (a *app) playerInfoWindowView(c *ui.Context) {
	_ = applyAPTVTheme(c, false, a.settings.appearance)
	tk := lobeTokens(c)
	c.Root().Background(tk.BgLayout)
	layout.ScrollArea(c.Key("pw-info-win-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Padding(18, 18, 24, 18).Gap(14).Children(func() {
			chName := "未选择频道"
			if a.player.channel != nil {
				chName = a.player.channel.Name()
			}
			ui.Row(c).FillWidth().Center().Children(func() {
				ui.Text(c, chName).FontSize(20).FontWeight(700).TextColor(tk.TextHeading).SingleLine()
			})
			a.renderPlayerInfoBody(c, true)
		})
	}).Fill()
	a.flushToasts(c)
}

// playerEPGWindowView renders the independent 节目单 companion window (APTV 26-player-epg.png).
func (a *app) playerEPGWindowView(c *ui.Context) {
	_ = applyAPTVTheme(c, false, a.settings.appearance)
	tk := lobeTokens(c)
	c.Root().Background(tk.BgLayout)
	layout.ScrollArea(c.Key("pw-epg-win-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Padding(14, 16, 22, 16).Gap(12).Children(func() {
			a.renderPlayerEPGDrawer(c)
		})
	}).Fill()
	a.flushToasts(c)
}

// playerCastWindowView renders the independent 投电视 companion window (APTV 26-player-cast.png).
func (a *app) playerCastWindowView(c *ui.Context) {
	_ = applyAPTVTheme(c, false, a.settings.appearance)
	tk := lobeTokens(c)
	c.Root().Background(tk.BgLayout)
	dur := a.effectivePlayerDuration()
	layout.ScrollArea(c.Key("pw-cast-win-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Padding(16, 18, 22, 18).Gap(12).Children(func() {
			a.renderPlayerDLNABody(c, dur > 0, dur, true)
		})
	}).Fill()
	a.flushToasts(c)
}

func (a *app) renderPlayerCompanionPanel(c *ui.Context, routes []model.Channel, bar ui.TitleBar) {
	tk := lobeTokens(c)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	winW, _ := c.Size()
	rightInset := float32(10)
	if bar.Right > 0 && winW > 0 && winW <= 720 {
		rightInset = bar.Right + 8
	}
	panelW := float32(340)
	if winW > 0 {
		maxW := winW - rightInset - 12
		if maxW < panelW {
			panelW = max(240, maxW)
		}
	}
	barH := resolvedTitleBarHeight(bar)
	ui.Column(c.Key("pw-drawer")).Absolute().Top(barH + 4).Right(rightInset).Bottom(96).Width(panelW).
		Radius(tk.BorderRadiusLG).Background(tk.BgElevated.Alpha(0.95)).Border(1, tk.Border).
		Padding(12).Gap(10).Clip().Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
			ui.Text(c, tr("频道详情")).FontSize(14).FontWeight(600).TextColor(tk.TextHeading).Grow(1).SingleLine()
			if action.Button(c.Key("pw-drawer-close"), tr("收起"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).Clicked() {
				a.player.drawerOpen = false
			}
		})
		nav.Tabs(c.Key("pw-drawer-tabs"), &a.player.drawerTab, nav.TabsProps{
			Items: []nav.TabItem{
				{Label: tr("信息")},
				{Label: tr("节目单")},
				{Label: tr("线路")},
				{Label: tr("频道")},
			},
			Variant: nav.TabsRounded,
			Size:    theme.Small,
		}, nil)
		layout.ScrollArea(c.Key("pw-drawer-scroll"), layout.ScrollAreaProps{}, func() {
			ui.Column(c).FillWidth().Padding(4, 2).Children(func() {
				switch a.player.drawerTab {
				case 1:
					a.renderPlayerEPGDrawer(c)
				case 2:
					a.renderPlayerRoutesDrawer(c, routes)
				case 3:
					a.renderPlayerChannelListDrawer(c)
				default:
					a.renderPlayerInfoDrawer(c)
				}
			})
		}).Grow(1).FillWidth().MinHeight(0)
	})
}

func (a *app) startCurrentLiveSubtitleSession(pos time.Duration) {
	finite := a.isCurrentMediaFinite(0)
	if !a.player.playing && (finite || a.isCurrentDLNAReceivedMedia()) {
		if len(a.player.subCues) > 0 {
			a.stopPlayerSubtitles()
		} else {
			a.stopLiveASRCapture(false)
		}
		return
	}
	if !finite {
		pos = 0
	}
	playURL := a.activePlayerURL()
	if a.player.lookback != nil {
		playURL = a.player.lookback.CatchupURL
	}
	target, ua, hdrs, proxyURL, track := a.currentSubtitleStreamTarget(playURL, true)
	a.startLiveSubtitleSessionWithProxy(target, ua, hdrs, proxyURL, track, a.player.loadReqID, pos)
}

func (a *app) currentSubtitleStreamTarget(playURL string, forASR bool) (target, ua string, hdrs map[string]string, proxyURL string, audioTrackIdx int) {
	audioTrackIdx = a.player.audioTrackIdx
	if a.hasCurrentRelaySession() {
		if forASR && a.player.fusionAudioRelaySess != nil && a.player.fusionAudioRelaySess.LocalURL != "" {
			if a.player.fusionAudioRelaySess.RelayMode == "ffmpeg-hls" {
				return a.player.fusionAudioRelaySess.LocalURL, "", nil, "", 0
			}
			return a.player.fusionAudioRelaySess.LocalURL, "", nil, "", audioTrackIdx
		}
		if a.player.relaySess != nil && a.player.relaySess.LocalURL != "" {
			if a.player.relaySess.RelayMode == "hls-proxy" {
				return a.player.relaySess.LocalURL, "", nil, "", audioTrackIdx
			}
			if forASR && a.player.relaySess.RelayMode == "ffmpeg-hls" {
				return a.player.relaySess.LocalURL, "", nil, "", 0
			}
		}
	}
	if a.player.isLocalFile && a.player.localPath != "" {
		return a.player.localPath, "", nil, "", audioTrackIdx
	}
	cfg := a.findConfigByID(a.player.configID)
	activeCh := a.activeRouteChannel()
	target = playURL
	if !forASR {
		if a.player.activeProbeURL != "" {
			target = a.player.activeProbeURL
		} else if a.player.lookback == nil && activeCh != nil &&
			(strings.TrimSpace(activeCh[model.KeyIsFusion]) == "1" || (strings.TrimSpace(activeCh[model.KeyFusionVideo]) != "" && strings.TrimSpace(activeCh[model.KeyFusionAudio]) != "")) {
			if fv := strings.TrimSpace(activeCh[model.KeyFusionVideo]); fv != "" {
				target = fv
			}
		}
	} else if a.player.lookback == nil && activeCh != nil &&
		(strings.TrimSpace(activeCh[model.KeyIsFusion]) == "1" || (strings.TrimSpace(activeCh[model.KeyFusionVideo]) != "" && strings.TrimSpace(activeCh[model.KeyFusionAudio]) != "")) {
		if fa := strings.TrimSpace(activeCh[model.KeyFusionAudio]); fa != "" {
			target = fa
		}
	} else if a.player.activeProbeURL != "" {
		target = a.player.activeProbeURL
	}
	ua, _, hdrs = a.resolveChannelHeaders(cfg, activeCh)
	if stalkerCmd, stalkerPortal, _, _, _ := a.stalkerParamsForChannel(cfg, activeCh); stalkerCmd != "" && stalkerPortal != "" {
		if source.CanonicalOrigin(target) != source.CanonicalOrigin(stalkerPortal) {
			hdrs = source.StripCredentialHeaders(hdrs)
		}
	}
	var proxyErr error
	proxyURL, proxyErr = a.resolveProxyURLForChannel(cfg, activeCh)
	if proxyErr != nil {
		proxyURL = "://invalid-configured-proxy"
	}
	return target, ua, hdrs, proxyURL, audioTrackIdx
}

func (a *app) launchCurrentInExternal(kind player.ExternalPlayerKind) {
	ch := a.activeRouteChannel()
	if ch == nil {
		return
	}
	cfgID := a.player.configID
	if a.player.lookback != nil && a.player.lookback.CatchupURL != "" {
		a.launchChannelInExternalWithTarget(cfgID, ch, a.player.lookback.CatchupURL, true, kind)
		return
	}
	a.launchChannelInExternal(cfgID, ch, kind)
}

func sanitizeHexColor(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "#") {
		return fallback
	}
	hex := s[1:]
	switch len(hex) {
	case 3, 4, 6, 8:
	default:
		return fallback
	}
	for i := 0; i < len(hex); i++ {
		b := hex[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')) {
			return fallback
		}
	}
	return s
}

// renderSubtitleBubble renders a styled subtitle block shared by both live playback and Settings 字幕样式 preview.
func (a *app) renderSubtitleBubble(c *ui.Context, origText, transText string) {
	mainSize := float32(max(10, min(150, int(a.settings.subMainFontSize))))
	origSize := float32(max(10, min(150, int(a.settings.subOrigFontSize))))
	outlineBlur := float32(max(0.0, min(5.0, a.settings.subOutlineWidth)))
	bgAlpha := float32(max(0.0, min(1.0, a.settings.subBgOpacity)))
	primaryColor := ui.Hex(sanitizeHexColor(a.settings.subTextColor, "#FFFFFF"))

	styleLine := func(txt string, sz float32, color ui.Color, bold bool) {
		el := ui.Text(c, txt).FontSize(sz).TextColor(color)
		if bold {
			el.Bold()
		}
		if outlineBlur > 0 {
			el.TextShadow(0, 1, outlineBlur*2, ui.Hex("#000000"))
		}
	}

	ui.Column(c).Padding(7, 15).Radius(8).Background(ui.Hex("#000000").Alpha(bgAlpha)).AlignItems(ui.Center).Gap(3).Children(func() {
		onlyTranslated := a.settings.subTranslationMode == "仅译文" && transText != ""
		if onlyTranslated {
			styleLine(transText, mainSize, primaryColor, true)
		} else if transText != "" {
			if a.settings.subBilingualSwap {
				styleLine(origText, mainSize, primaryColor, true)
				styleLine(transText, origSize, ui.Hex("#FDE047"), false)
			} else {
				styleLine(transText, mainSize, primaryColor, true)
				styleLine(origText, origSize, ui.Hex("#D4D4D8"), false)
			}
		} else {
			styleLine(origText, mainSize, primaryColor, true)
		}
	})
}

func (a *app) renderPlayerSubtitleOverlay(c *ui.Context, pos time.Duration) {
	if a.player.subtitleMode == 0 {
		return
	}

	var origText, transText string
	finite := a.isCurrentMediaFinite(0)
	const captionHold = 12 * time.Second
	for i := len(a.player.subLiveLines) - 1; i >= 0; i-- {
		line := a.player.subLiveLines[i]
		if finite {
			if line.MediaEnd == 0 || pos < line.MediaStart || pos-line.MediaEnd >= captionHold {
				continue
			}
		} else if !line.Timestamp.IsZero() && time.Since(line.Timestamp) >= captionHold {
			break
		}
		origText, transText = line.Original, line.Translated
		break
	}
	if origText == "" && transText == "" && len(a.player.subCues) > 0 {
		if cue := subtitle.CueAt(a.player.subCues, pos); cue != nil {
			origText = cue.Text
			transText = cue.Translated
			canRetry := cue.Text != a.player.lastCueTranslated || time.Since(a.player.lastCueTriedAt) >= 30*time.Second
			if a.player.subtitleMode == 3 && cue.Translated == "" && canRetry && a.subTranslator != nil && a.hasDispatcher() {
				a.player.lastCueTranslated = cue.Text
				a.player.lastCueTriedAt = time.Now()
				textCopy := cue.Text
				chName := ""
				if a.player.channel != nil {
					chName = a.player.channel.Name()
				}
				reqID := a.player.loadReqID
				subGen := a.player.subGen
				transGen := a.player.subTransGen
				tr := a.subTranslator
				go func() {
					ctx, cancel := context.WithTimeout(a.baseContext(), 8*time.Second)
					defer cancel()
					res, err := tr.Translate(ctx, textCopy, nil, subtitle.MediaContext{ChannelName: chName})
					if err != nil || res == "" {
						return
					}
					a.dispatch(func() {
						if a.player.loadReqID != reqID || a.player.subGen != subGen || a.player.subTransGen != transGen {
							return
						}
						for i := range a.player.subCues {
							if a.player.subCues[i].Text == textCopy {
								a.player.subCues[i].Translated = res
							}
						}
					})
				}()
			}
		}
	}

	if origText == "" && transText == "" && a.player.subStatus == "" {
		return
	}

	bottomOffset := float32(96)
	if a.playerControlsHidden() {
		bottomOffset = 24
	} else if a.settings.subFloating {
		bottomOffset = 112
	}
	ui.Column(c.Key("pw-sub-overlay")).Absolute().Bottom(bottomOffset).Left(24).Right(24).AlignItems(ui.Center).Gap(4).Children(func() {
		if origText == "" && transText == "" && a.player.subStatus != "" {
			ui.Box(c).Padding(4, 12).Radius(6).Background(ui.Hex("#000000").Alpha(0.68)).Children(func() {
				ui.Text(c, a.player.subStatus).FontSize(12).TextColor(ui.Hex("#D4D4D8"))
			})
			return
		}
		a.renderSubtitleBubble(c, origText, transText)
	})
}

func (a *app) renderPlayerInfoDrawer(c *ui.Context) {
	a.renderPlayerInfoBody(c, false)
}

func (a *app) renderPlayerInfoBody(c *ui.Context, standalone bool) {
	tk := lobeTokens(c)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	attached := a.hasCurrentAttachedVideo()
	decodeMode := "加载中..."
	if attached {
		decodeMode = "系统原生解码"
		if a.player.relaySess != nil && a.player.relaySess.RelayMode == "ffmpeg-hls" {
			effEnhance := a.player.qualityEnhance || a.player.frameInterp
			effDeint := a.settings.autoDeinterlace || effEnhance
			if effEnhance {
				switch {
				case a.player.qualityEnhance && a.player.frameInterp:
					decodeMode = "FFmpeg 画质 + 2x 帧率增强"
				case a.player.qualityEnhance:
					decodeMode = "FFmpeg 画质增强"
				default:
					decodeMode = "FFmpeg 2x 帧率增强"
				}
			} else if a.player.triedCompatTranscode {
				decodeMode = "FFmpeg H.264 兼容转码"
			} else if a.settings.hardwareDecode && effDeint {
				decodeMode = "FFmpeg 硬件加速转码"
			} else if effDeint {
				decodeMode = "FFmpeg 软件反交错"
			} else {
				decodeMode = "FFmpeg 零重编码转封装 + GPU"
			}
		} else if a.settings.hardwareDecode {
			decodeMode = "原生 GPU 硬件解码"
		}
	}

	resStr := "--"
	resCompact := ""
	if attached {
		if w, h := a.player.video.Size(); w > 0 && h > 0 {
			resStr = fmt.Sprintf("%d × %d", w, h)
			resCompact = fmt.Sprintf("%dx%d", w, h)
		}
	}
	fpsStr := "--"
	fpsPill := ""
	bitrateStr := "--"
	videoCodecStr := "--"
	audioCodecStr := "--"
	audioLayoutStr := formatAPTVAudioLayout(a.player.metrics, tr)
	audioChannelsStr := "--"
	audioSampleRateStr := "--"
	if m := a.player.metrics; m != nil {
		if resStr == "--" && m.Width > 0 && m.Height > 0 {
			resStr = fmt.Sprintf("%d × %d", m.Width, m.Height)
			resCompact = fmt.Sprintf("%dx%d", m.Width, m.Height)
		}
		if m.FPS > 0 {
			fpsStr = fmt.Sprintf("%.2f FPS", m.FPS)
			fpsPill = fpsStr
		}
		if m.VideoBitrate > 0 {
			bitrateStr = formatAPTVCompactBitrate(m.VideoBitrate)
		}
		if m.VideoCodec != "" {
			videoCodecStr = strings.ToUpper(m.VideoCodec)
		}
		if m.AudioCodec != "" {
			audioCodecStr = strings.ToUpper(m.AudioCodec)
		}
		if m.AudioChannels > 0 {
			audioChannelsStr = strconv.Itoa(m.AudioChannels)
		}
		if m.AudioSampleRate > 0 {
			audioSampleRateStr = fmt.Sprintf("%.2f kHz", float64(m.AudioSampleRate)/1000.0)
		}
	}
	speedStr := "-- KB/s"
	if attached && a.player.relaySess != nil {
		speedStr = player.FormatNetworkSpeed(a.player.relaySess.BytesPerSecond())
	}
	engineStr := "AVPlayer"
	if attached && a.player.relaySess != nil && a.player.relaySess.RelayMode == "ffmpeg-hls" {
		engineStr = "FFmpeg HLS"
	}

	rowPadV := float32(6)
	if standalone {
		rowPadV = 9
	}
	renderGroupedRows := func(title string, rows [][2]string) {
		ui.Column(c).FillWidth().Gap(5).Children(func() {
			ui.Text(c, title).FontSize(12).FontWeight(600).TextColor(tk.TextSecondary)
			ui.Column(c).FillWidth().Radius(12).Background(tk.BgContainer).Border(1, tk.BorderSecondary).Children(func() {
				for i, r := range rows {
					if i > 0 {
						ui.Box(c).FillWidth().Height(1).Padding(0, 12).Background(tk.BorderSecondary)
					}
					ui.Row(c).FillWidth().Padding(rowPadV, 12).AlignItems(ui.Center).Children(func() {
						ui.Text(c, r[0]).FontSize(12).TextColor(tk.Text).Grow(1)
						ui.Text(c, r[1]).FontSize(12).TextColor(tk.TextSecondary).SingleLine()
					})
				}
			})
		})
	}

	renderFusionSyncCard := func() {
		ui.Column(c).FillWidth().Gap(5).Children(func() {
			ui.Text(c, "音画同步校准 (FusionSync)").FontSize(12).FontWeight(600).TextColor(tk.TextSecondary)
			ui.Column(c).FillWidth().Radius(12).Background(tk.BgContainer).Border(1, tk.BorderSecondary).Padding(9, 12).Gap(7).Children(func() {
				effOffset := a.player.audioOffsetM
				if a.settings.homePodMode {
					effOffset -= 200
				}
				offsetLabel := player.FormatCalibrationOffset(a.player.audioOffsetM)
				if a.settings.homePodMode {
					offsetLabel += fmt.Sprintf("（含 HomePod -200ms，合计 %d ms）", effOffset)
				}
				ui.Text(c, offsetLabel).FontSize(11.5).TextColor(tk.TextDescription)
				ui.Row(c).Gap(6).Children(func() {
					if action.Button(c.Key("sync-minus"), "-100ms", action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Clicked() {
						a.player.audioOffsetM -= 100
						a.saveFusionCalibrationOffset()
						if a.player.fusionEngine == nil {
							a.restartPlayerPlayback()
						}
					}
					if action.Button(c.Key("sync-reset"), "归零", action.ButtonProps{
						Variant: action.Filled,
						Size:    theme.Small,
					}).Clicked() {
						a.player.audioOffsetM = 0
						a.saveFusionCalibrationOffset()
						if a.player.fusionEngine == nil {
							a.restartPlayerPlayback()
						}
					}
					if action.Button(c.Key("sync-plus"), "+100ms", action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Clicked() {
						a.player.audioOffsetM += 100
						a.saveFusionCalibrationOffset()
						if a.player.fusionEngine == nil {
							a.restartPlayerPlayback()
						}
					}
				})
			})
		})
	}

	ui.Column(c).FillWidth().Gap(10).Children(func() {
		// Centered APTV capability pill row (matching 26-player-info.png).
		var pills []string
		if resCompact != "" {
			pills = append(pills, resCompact)
		}
		if fpsPill != "" {
			pills = append(pills, fpsPill)
		}
		if attached {
			pills = append(pills, "SDR")
		}
		if audioLayoutStr != "" {
			pills = append(pills, audioLayoutStr)
		}
		if attached {
			pills = append(pills, engineStr)
			if a.settings.hardwareDecode {
				pills = append(pills, tr("硬解"))
			}
		}
		if len(pills) > 0 {
			pillBg := ui.Hex("#52525B")
			if tk.Dark {
				pillBg = ui.Hex("#3F3F46")
			}
			ui.Row(c).FillWidth().Center().Gap(6).Wrap().Children(func() {
				for _, p := range pills {
					ui.Box(c).Padding(3, 8).Radius(6).Background(pillBg).Children(func() {
						ui.Text(c, p).FontSize(11).FontWeight(600).TextColor(ui.Hex("#FFFFFF")).SingleLine()
					})
				}
			})
		}

		renderGroupedRows(tr("视频信息")+" 1", [][2]string{
			{tr("分辨率"), resStr},
			{tr("编码格式"), videoCodecStr},
			{tr("码率"), bitrateStr},
			{tr("帧率"), fpsStr},
			{tr("动态范围"), "SDR"},
		})

		if !standalone {
			renderFusionSyncCard()
		}

		audioRows := [][2]string{
			{tr("编码格式"), audioCodecStr},
			{tr("声道数"), audioChannelsStr},
			{tr("采样率"), audioSampleRateStr},
		}
		if audioLayoutStr != "" {
			audioRows = append(audioRows, [2]string{tr("声道"), audioLayoutStr})
		}
		renderGroupedRows(tr("音频信息")+" 1", audioRows)

		renderGroupedRows(tr("传输与线路"), [][2]string{
			{tr("实时网速"), speedStr},
			{tr("播放内核"), engineStr},
			{tr("解码方式"), decodeMode},
			{tr("当前线路"), fmt.Sprintf("%d / %d", a.player.activeRoute+1, max(1, len(a.currentPlayerRoutes())))},
		})

		if a.player.metrics != nil && len(a.player.metrics.AudioTracks) > 0 {
			ui.Column(c).FillWidth().Gap(5).Children(func() {
				ui.Text(c, "音频轨道").FontSize(12).FontWeight(600).TextColor(tk.TextSecondary)
				ui.Column(c).FillWidth().Radius(12).Background(tk.BgContainer).Border(1, tk.BorderSecondary).Padding(9, 12).Gap(6).Children(func() {
					for i, trk := range a.player.metrics.AudioTracks {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
							ui.Text(c, trk.DisplayName("音轨")).FontSize(12).TextColor(tk.Text).Grow(1)
							if i == a.player.audioTrackIdx {
								lobeTag(c, "当前", display.TagInfo, display.TagFilled)
							}
						})
					}
				})
			})
		}

		if standalone {
			renderFusionSyncCard()
		}
	})
}

func (a *app) renderPlayerEPGDrawer(c *ui.Context) {
	tk := lobeTokens(c)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	cfg := a.findConfigByID(a.player.configID)
	activeCh := a.activeRouteChannel()
	cfgCatchup, cfgSource := catchupConfigDefaults(cfg, activeCh)
	canCatchup := activeCh != nil && player.SupportsCatchup(activeCh, cfgCatchup, cfgSource)

	ui.Column(c).FillWidth().Gap(10).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
			if a.player.epgLoading {
				feedback.Spin(c, feedback.SpinProps{Size: theme.Small}, nil)
				ui.Text(c, "正在拉取 EPG...").FontSize(12).TextColor(tk.TextDescription).Grow(1)
			} else if a.player.epgResult != nil && len(a.player.epgResult.Programs) > 0 {
				ui.Text(c, fmt.Sprintf("共 %d 档节目", len(a.player.epgResult.Programs))).FontSize(12).TextColor(tk.TextDescription).Grow(1)
			} else {
				ui.Text(c, "暂无匹配节目单").FontSize(12).TextColor(tk.TextDescription).Grow(1)
			}
			if action.Button(c.Key("epg-refresh-btn"), tr("刷新"), action.ButtonProps{
				Variant: action.Filled,
				Size:    theme.Small,
			}).Disabled(a.player.epgLoading).Clicked() {
				a.loadPlayerEPGAsyncWithForce(true)
			}
			if action.Button(c.Key("epg-diag-btn"), tr("诊断"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).Clicked() {
				a.player.epgDiagOpen = !a.player.epgDiagOpen
			}
		})

		if a.player.epgDiagOpen {
			a.renderEPGDiagnosticsCard(c)
		}

		if a.player.epgResult == nil || len(a.player.epgResult.Programs) == 0 {
			ui.Column(c).FillWidth().Padding(24, 10).Center().Children(func() {
				ui.Text(c, "暂未获取到该频道的节目单").FontSize(13).TextColor(tk.TextDescription)
			})
			return
		}

		// Real APTV Date Calendar Strip (26-player-epg.png): big day numbers + coral-red #FF2D55 active pill.
		now := time.Now()
		todayKey := now.Format("2006-01-02")
		type epgDayMeta struct {
			key     string
			dayNum  string
			weekday string
		}
		var dayList []epgDayMeta
		seenDays := make(map[string]bool)
		for _, prog := range a.player.epgResult.Programs {
			if prog.Start.IsZero() {
				continue
			}
			loc := prog.Start.Local()
			dk := loc.Format("2006-01-02")
			if !seenDays[dk] {
				seenDays[dk] = true
				wd := formatAPTVEPGWeekday(loc.Weekday(), tr)
				if dk == todayKey {
					wd = tr("今日")
				}
				dayList = append(dayList, epgDayMeta{
					key:     dk,
					dayNum:  loc.Format("02"),
					weekday: wd,
				})
			}
		}
		if len(dayList) > 1 {
			if a.player.epgSelectedDay == "" || !seenDays[a.player.epgSelectedDay] {
				if seenDays[todayKey] {
					a.player.epgSelectedDay = todayKey
				} else {
					a.player.epgSelectedDay = dayList[0].key
				}
			}
			ui.ScrollHorizontal(c.Key("epg-days-scroll")).FillWidth().Children(func() {
				ui.Row(c).Gap(6).Padding(2, 0).Children(func() {
					for _, dm := range dayList {
						selected := a.player.epgSelectedDay == dm.key
						dayBtn := ui.ButtonBase(c.Key("epg-day-"+dm.key)).Column().Width(48).Padding(7, 4).Radius(12).
							Center().Gap(2).Cursor(ui.CursorPointer).Label(dm.dayNum + " " + dm.weekday)
						numColor := tk.TextHeading
						subColor := tk.TextDescription
						if selected {
							dayBtn.Background(aptvCoral)
							numColor = ui.Hex("#FFFFFF")
							subColor = ui.RGBA(255, 255, 255, 0.90)
						} else if dayBtn.Hovered() {
							dayBtn.Background(tk.FillTertiary)
						}
						dayBtn.Children(func() {
							ui.Text(c, dm.dayNum).FontSize(16).FontWeight(700).TextColor(numColor).SingleLine()
							ui.Text(c, dm.weekday).FontSize(11).TextColor(subColor).SingleLine()
						})
						if dayBtn.Clicked() {
							a.player.epgSelectedDay = dm.key
						}
					}
				})
			})
		}

		progs := a.player.epgResult.Programs
		effStops := make([]time.Time, len(progs))
		var curGroupStart, nextGroupStart time.Time
		for i := len(progs) - 1; i >= 0; i-- {
			st := progs[i].Start
			if !st.IsZero() && (curGroupStart.IsZero() || !st.Equal(curGroupStart)) {
				nextGroupStart = curGroupStart
				curGroupStart = st
			}
			if !progs[i].Stop.IsZero() {
				effStops[i] = progs[i].Stop
			} else if !st.IsZero() && !nextGroupStart.IsZero() && nextGroupStart.After(st) {
				effStops[i] = nextGroupStart
			}
		}
		ui.Column(c).FillWidth().Radius(12).Background(tk.BgContainer).Border(1, tk.BorderSecondary).Children(func() {
			rowIdx := 0
			for i, prog := range progs {
				if len(dayList) > 1 && !prog.Start.IsZero() && prog.Start.Local().Format("2006-01-02") != a.player.epgSelectedDay {
					continue
				}
				if rowIdx > 0 {
					ui.Box(c).FillWidth().Height(1).Background(tk.BorderSecondary)
				}
				rowIdx++
				effStop := effStops[i]
				isLive := !prog.Start.IsZero() && !prog.Start.After(now) && (effStop.IsZero() || effStop.After(now))
				isPast := !effStop.IsZero() && !effStop.After(now)
				rowBox := ui.Column(c.Key(fmt.Sprintf("epg-prog-%d", i))).FillWidth().Padding(10, 12).Gap(5)
				if isLive {
					rowBox.Background(aptvCoral.Alpha(0.06))
				}
				rowBox.Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
						ui.Text(c, prog.Start.Local().Format("15:04")).FontSize(13.5).FontWeight(700).Font("monospace").TextColor(aptvCoral).Shrink(0).SingleLine()
						ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
							ui.Text(c, prog.Title).FontSize(13).FontWeight(600).TextColor(tk.TextHeading)
							timeMeta := prog.Start.Local().Format("15:04")
							if !effStop.IsZero() {
								timeMeta += " - " + effStop.Local().Format("15:04")
								if effStop.After(prog.Start) {
									timeMeta += " · " + formatAPTVDurationHuman(effStop.Sub(prog.Start), tr)
								}
							}
							ui.Text(c, timeMeta).FontSize(11).TextColor(tk.TextDescription).SingleLine()
						})
						switch {
						case isLive:
							ui.Box(c).Padding(3, 8).Radius(6).Background(aptvCoral.Alpha(0.14)).Shrink(0).Children(func() {
								ui.Text(c, tr("直播中")).FontSize(11).FontWeight(600).TextColor(aptvCoral).SingleLine()
							})
						case isPast:
							ui.Text(c, tr("已播放")).FontSize(11.5).TextColor(tk.Info).Shrink(0).SingleLine()
						default:
							ui.Text(c, tr("未播放")).FontSize(11.5).TextColor(tk.TextDescription).Shrink(0).SingleLine()
						}
					})
					if prog.Desc != "" {
						ui.Text(c, prog.Desc).FontSize(11).TextColor(tk.TextDescription)
					}
					hasCatchupActions := canCatchup && (isPast || isLive)
					hasCalAction := !prog.Start.IsZero() && strings.TrimSpace(prog.Title) != ""
					if hasCatchupActions || hasCalAction {
						ui.Row(c).FillWidth().Padding(0, 0, 0, 52).AlignItems(ui.Center).Gap(6).Wrap().Children(func() {
							if hasCatchupActions {
								if action.Button(c.Key(fmt.Sprintf("epg-replay-%d", i)), tr("回看"), action.ButtonProps{
									Variant: action.Filled,
									Size:    theme.Small,
								}).Clicked() {
									a.startCatchupPlaybackWithEffectiveStop(prog, effStop)
								}
								if action.Button(c.Key(fmt.Sprintf("epg-copy-%d", i)), tr("拷贝"), action.ButtonProps{
									Variant: action.Text,
									Size:    theme.Small,
								}).Tooltip(tr("拷贝回看链接")).Clicked() {
									copyEnd := prog.Stop
									if copyEnd.IsZero() {
										copyEnd = effStop
									}
									if copyEnd.IsZero() {
										copyEnd = now
									}
									if u, ok := player.BuildCatchupURL(activeCh, cfgCatchup, cfgSource, prog.Start, copyEnd, a.settings.lookBackReplacePLTV); ok {
										mygo.Clipboard.WriteText(u)
										a.setNotice(tr("已拷贝回看链接"), false)
									}
								}
							}
							if hasCalAction {
								calBtn := ui.ButtonBase(c.Key(fmt.Sprintf("epg-cal-%d", i))).Padding(2, 6).Radius(5).
									Cursor(ui.CursorPointer).Label(tr("加日历")).Tooltip(tr("添加到系统日历提醒"))
								if calBtn.Hovered() {
									calBtn.Background(tk.FillTertiary)
								}
								calBtn.Children(func() {
									ui.Text(c, tr("加日历")).FontSize(11).TextColor(tk.TextDescription)
								})
								if calBtn.Clicked() {
									chName := ""
									if activeCh != nil {
										chName = activeCh.Name()
									} else if a.player.channel != nil {
										chName = a.player.channel.Name()
									}
									a.addEPGProgrammeToCalendarAsync(chName, prog, effStop)
								}
							}
						})
					}
				})
			}
		})

		// APTV bottom footer bar: 正在播放 + 查看节目单来源详情 (26-player-epg.png).
		if curProg := a.currentLiveEPGProgramme(); curProg != nil && curProg.Title != "" {
			ui.Column(c).FillWidth().Padding(10, 12).Radius(12).Background(tk.FillTertiary).AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, tr("正在播放")+"："+curProg.Title).FontSize(12.5).FontWeight(700).TextColor(aptvCoral)
				if action.Button(c.Key("epg-source-details-btn"), tr("查看节目单来源详情"), action.ButtonProps{
					Variant: action.Filled,
					Size:    theme.Small,
				}).Clicked() {
					a.player.epgDiagOpen = !a.player.epgDiagOpen
				}
			})
		}
	})
}

func epgAttemptStateLabel(loading bool, att epg.AttemptResult, matchedEarlier bool) string {
	return epgAttemptStateLabelForLang("简体中文", loading, att, matchedEarlier)
}

func epgAttemptStateLabelForLang(lang string, loading bool, att epg.AttemptResult, matchedEarlier bool) string {
	tr := func(s string) string { return i18n.T(lang, s) }
	if loading {
		return tr("重新加载中")
	}
	if att.Attempted {
		if att.Success {
			state := fmt.Sprintf(tr("已加载 · 成功 (%d 档 · %dms)"), att.ProgramCount, att.Duration.Milliseconds())
			if att.FromCache {
				state += " · " + tr("缓存")
			}
			return state
		}
		if errMsg := strings.TrimSpace(att.Error); errMsg != "" {
			return tr("失败：") + errMsg
		}
		return tr("失败")
	}
	if matchedEarlier {
		return tr("跳过")
	}
	if errMsg := strings.TrimSpace(att.Error); errMsg != "" {
		return tr("跳过：") + errMsg
	}
	return tr("未尝试")
}

func (a *app) renderEPGDiagnosticsCard(c *ui.Context) {
	tk := lobeTokens(c)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	layout.Block(c.Key("card-epg-diag"), layout.BlockProps{
		Variant: layout.BlockOutlined,
	}).FillWidth().Padding(10).Gap(6).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
			ui.Text(c, tr("EPG 加载诊断详情")).FontSize(12).FontWeight(600).TextColor(tk.TextHeading).Grow(1)
			if action.Button(c.Key("epg-diag-close"), tr("关闭"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).Clicked() {
				a.player.epgDiagOpen = false
			}
		})
		if a.player.epgLoading {
			ui.Text(c, tr("重新加载中...")).FontSize(11.5).TextColor(tk.Info)
		}
		if a.player.epgResult == nil {
			if !a.player.epgLoading {
				ui.Text(c, tr("暂无 EPG 诊断记录")).FontSize(11.5).TextColor(tk.TextDescription)
			}
			return
		}
		if a.player.epgResult.MatchField != "" {
			ui.Text(c, fmt.Sprintf(tr("命中字段：%s = %s"), a.player.epgResult.MatchField, a.player.epgResult.MatchValue)).
				FontSize(11.5).TextColor(tk.Success)
		}
		matchedEarlier := false
		hasSucceededAttempt := false
		hasFailedAttempt := false
		for i, att := range a.player.epgResult.Attempts {
			state := epgAttemptStateLabelForLang(a.settings.language, a.player.epgLoading, att, matchedEarlier)
			stateColor := tk.TextDescription
			if a.player.epgLoading {
				stateColor = tk.Info
			} else if att.Attempted && att.Success {
				stateColor = tk.Success
				matchedEarlier = true
				hasSucceededAttempt = true
			} else if att.Attempted && !att.Success {
				stateColor = tk.Error
				hasFailedAttempt = true
			}
			layout.Block(c.Key(fmt.Sprintf("epg-att-%d", i)), layout.BlockProps{
				Variant: layout.BlockFilled,
			}).FillWidth().Padding(6, 8).Gap(2).Children(func() {
				ui.Text(c, epg.RedactURL(att.SourceURL)).FontSize(11).TextColor(tk.Text)
				ui.Text(c, state).FontSize(10.5).TextColor(stateColor)
			})
		}
		if !a.player.epgLoading && len(a.player.epgResult.Programs) == 0 && hasFailedAttempt && !hasSucceededAttempt {
			layout.Block(c.Key("epg-diag-hints"), layout.BlockProps{
				Variant: layout.BlockFilled,
			}).FillWidth().Padding(8, 10).Gap(4).Children(func() {
				ui.Text(c, tr("排查建议")).FontSize(11.5).FontWeight(600).TextColor(tk.Warning)
				for _, hint := range []string{
					tr("1. 核对频道 tvg-id / tvg-name 与 EPG 节目单是否一致"),
					tr("2. 检查 EPG 地址可达性与网络代理配置"),
					tr("3. 核对系统时间与时区设置是否正确"),
					tr("4. 点击「刷新」强制重建 EPG 缓存"),
				} {
					ui.Text(c, hint).FontSize(10.5).TextColor(tk.TextDescription)
				}
			})
		}
	})
}

func (a *app) renderPlayerRoutesDrawer(c *ui.Context, routes []model.Channel) {
	tk := lobeTokens(c)
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		if len(routes) == 0 {
			ui.Text(c, "暂无可用线路").FontSize(13).TextColor(tk.TextDescription)
			return
		}
		for i, r := range routes {
			selected := i == a.player.activeRoute
			card := layout.Block(c.Key(fmt.Sprintf("route-row-%d", i)), layout.BlockProps{
				Variant: layout.BlockFilled,
			}).FillWidth().Padding(10, 12)
			if selected {
				card.Background(tk.InfoFillTertiary).Border(1, tk.InfoBorder)
			}
			card.Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
						label := fmt.Sprintf("线路 %d", i+1)
						if i == 0 {
							label += "（主线路）"
						}
						ui.Text(c, label).FontSize(12.5).FontWeight(500).TextColor(tk.Text).SingleLine()
						ui.Text(c, r.URL()).FontSize(10.5).TextColor(tk.TextDescription).SingleLine()
					})
					if selected {
						lobeTag(c, "当前", display.TagInfo, display.TagSolid)
					} else if action.Button(c.Key(fmt.Sprintf("route-pick-%d", i)), "切换", action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Clicked() {
						a.saveActivePlaybackProgress()
						a.player.activeRoute = i
						a.syncActiveRouteFusionOffset()
						a.player.lookback = nil
						a.resetPlaybackFallbackState()
						hadEPG := a.player.epgResult != nil
						a.player.epgResult = nil
						a.startPlayerPlayback()
						if a.isLiveUI() || (hadEPG && a.hasDispatcher()) {
							a.loadPlayerEPGAsync()
						}
					}
				})
			})
		}
	})
}

func (a *app) togglePlayerFullScreen() {
	a.dispatchMu.RLock()
	fn := a.togglePlayerFullScreenFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn()
		return
	}
	a.player.fullScreen = !a.player.fullScreen
}

func (a *app) togglePlayerMiniMode() {
	a.dispatchMu.RLock()
	fn := a.togglePlayerMiniModeFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn()
		return
	}
	a.player.miniMode = !a.player.miniMode
	if a.player.miniMode {
		a.player.drawerOpen = false
	}
}

func (a *app) renderPlayerChannelListDrawer(c *ui.Context) {
	tk := lobeTokens(c)
	ex := a.playerExtra()
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		filterEl := lobeInput(c.Key("pw-ch-filter"), &a.player.channelFilter, "筛选播放列表频道...", false, false).
			Label("筛选播放列表频道").
			Bind(&ex.filterInputHandle)
		ex.filterFocused = ex.filterInputHandle.Focused(c) || ex.filterInputHandle.FocusWithin(c) || filterEl.Focused()
		q := strings.ToLower(strings.TrimSpace(a.player.channelFilter))
		if len(a.player.playlist) == 0 {
			ui.Text(c, "暂无频道列表").FontSize(13).TextColor(tk.TextDescription)
			return
		}
		shown := 0
		for i, item := range a.player.playlist {
			name := item.Name()
			group := item.Group()
			if q != "" && !strings.Contains(strings.ToLower(name), q) && !strings.Contains(strings.ToLower(group), q) {
				continue
			}
			shown++
			selected := i == a.player.playlistIdx
			card := layout.Block(c.Key(fmt.Sprintf("pw-ch-row-%d", i)), layout.BlockProps{
				Variant: layout.BlockFilled,
			}).FillWidth().Padding(8, 10)
			if selected {
				card.Background(tk.InfoFillTertiary).Border(1, tk.InfoBorder)
			}
			card.Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
						ui.Text(c, name).FontSize(12.5).FontWeight(500).TextColor(tk.Text).SingleLine()
						if group != "" {
							ui.Text(c, group).FontSize(10.5).TextColor(tk.TextDescription).SingleLine()
						}
					})
					if selected {
						lobeTag(c, "播放中", display.TagInfo, display.TagSolid)
					} else if action.Button(c.Key(fmt.Sprintf("pw-ch-pick-%d", i)), "播放", action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Clicked() {
						a.switchPlayerChannel(i-a.player.playlistIdx, false)
					}
				})
			})
		}
		if shown == 0 {
			ui.Text(c, "未找到匹配频道").FontSize(12.5).TextColor(tk.TextDescription)
		}
	})
}

func (a *app) renderPlayerDLNAModal(c *ui.Context, isVOD bool, dur time.Duration) {
	m := lobeModal(c.Key("pw-dlna-modal"), &a.player.dlnaModalOpen, func() {
		ui.Column(c).Width(460).Gap(10).Children(func() {
			a.renderPlayerDLNABody(c, isVOD, dur, false)
		})
	})
	if m.Dismissed() {
		a.cancelDLNADiscovery()
	}
}

func (a *app) renderPlayerDLNABody(c *ui.Context, isVOD bool, dur time.Duration, standalone bool) {
	tk := lobeTokens(c)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }

	ui.Row(c).AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
		ui.Text(c, tr("DLNA 投屏设备")).FontSize(15).FontWeight(600).TextColor(tk.TextHeading).Grow(1)
		if action.Button(c.Key("pw-dlna-rescan"), tr("重新搜索"), action.ButtonProps{
			Variant: action.Default,
			Size:    theme.Small,
		}).Disabled(a.player.dlnaScanning).Clicked() {
			a.startDLNADiscoveryAsync()
		}
		if !standalone {
			if action.Button(c.Key("pw-dlna-close"), tr("关闭"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).Clicked() {
				a.cancelDLNADiscovery()
				a.player.dlnaModalOpen = false
			}
		}
	})
	layout.Divider(c, layout.DividerProps{})

	body := func() {
		ui.Column(c).FillWidth().Gap(10).Padding(0, 4, 4, 0).Children(func() {
			layout.Block(c, layout.BlockProps{
				Variant: layout.BlockFilled,
			}).FillWidth().Padding(10, 12).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Text(c, tr("增强投屏（中继转封装）")).FontSize(13).FontWeight(500).TextColor(tk.Text).Grow(1)
					choice.Switch(c.Key("pw-dlna-enhanced"), &a.player.dlnaEnhanced, choice.SwitchProps{})
				})
			})

			st := a.player.dlnaStatus
			if st.State != "" && st.State != dlna.CastIdle {
				controlsDisabled := st.State != dlna.CastCasting || a.dlnaCtrl == nil
				layout.Block(c, layout.BlockProps{
					Variant: layout.BlockOutlined,
				}).FillWidth().Padding(10, 12).Gap(8).Background(tk.InfoFillTertiary).Border(1, tk.InfoBorder).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
						ui.Text(c, tr("正在投屏：")+st.DeviceName).FontSize(13).FontWeight(600).TextColor(tk.TextHeading).Grow(1)
						lobeTag(c, string(st.State), display.TagInfo, display.TagSolid)
					})
					ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
						if action.Button(c.Key("dlna-play"), tr("播放"), action.ButtonProps{
							Variant: action.Default,
							Size:    theme.Small,
						}).Disabled(controlsDisabled).Clicked() && !controlsDisabled {
							a.runDLNACommandAsync("投屏播放", a.dlnaCtrl.Play)
						}
						if action.Button(c.Key("dlna-pause"), tr("暂停"), action.ButtonProps{
							Variant: action.Default,
							Size:    theme.Small,
						}).Disabled(controlsDisabled).Clicked() && !controlsDisabled {
							a.runDLNACommandAsync("投屏暂停", a.dlnaCtrl.Pause)
						}
						muteVariant := action.Default
						if a.player.dlnaMuted {
							muteVariant = action.Primary
						}
						if action.Button(c.Key("dlna-mute"), tr("静音"), action.ButtonProps{
							Variant: muteVariant,
							Size:    theme.Small,
						}).Disabled(controlsDisabled).Clicked() && !controlsDisabled {
							nextMuted := !a.player.dlnaMuted
							a.player.dlnaMuted = nextMuted
							a.queueDLNAMuteAsync(nextMuted)
						}
						if action.Button(c.Key("dlna-stop"), tr("停止投屏"), action.ButtonProps{
							Variant: action.Default,
							Size:    theme.Small,
						}).TextColor(tk.Error).Disabled(st.State == dlna.CastStopping || a.dlnaCtrl == nil).Clicked() {
							a.stopDLNACastAsync()
						}
					})
					ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
						ui.Text(c, tr("音量")).FontSize(11.5).TextColor(tk.TextDescription)
						ui.Column(c).Grow(1).MinWidth(0).Children(func() {
							volSl := choice.Slider(c.Key("dlna-vol"), &a.player.dlnaVolume, choice.SliderProps{Min: 0, Max: 100, Disabled: controlsDisabled})
							if volSl.Changed() && !controlsDisabled {
								a.queueDLNAVolumeAsync(int(a.player.dlnaVolume))
							}
						})
					})
					if isVOD && dur > 0 {
						ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
							ui.Text(c, tr("进度")).FontSize(11.5).TextColor(tk.TextDescription)
							ui.Column(c).Grow(1).MinWidth(0).Children(func() {
								seekSl := choice.Slider(c.Key("dlna-seek"), &a.player.dlnaSeekPos, choice.SliderProps{Min: 0, Max: 1, Disabled: controlsDisabled}).Label(tr("进度"))
								if seekSl.Changed() && !controlsDisabled {
									target := time.Duration(a.player.dlnaSeekPos * float64(dur))
									a.queueDLNASeekAsync(target)
								}
							})
						})
					}
				})
			}
			if st.Warning != "" {
				feedback.Alert(c, tr("提示：")+tr(st.Warning), feedback.AlertProps{Type: feedback.Warning})
			}
			if st.Error != "" {
				feedback.Alert(c, tr(st.Error), feedback.AlertProps{Type: feedback.Error})
			}

			if a.player.dlnaScanning {
				layout.Block(c, layout.BlockProps{
					Variant: layout.BlockFilled,
				}).FillWidth().Padding(16, 12).Children(func() {
					ui.Row(c).FillWidth().Center().Gap(8).Children(func() {
						feedback.Spin(c, feedback.SpinProps{Size: theme.Small}, nil)
						ui.Text(c, tr("正在局域网搜索 UPnP / DLNA 投屏设备...")).FontSize(12.5).TextColor(tk.TextSecondary)
					})
				})
			} else if len(a.player.dlnaDevices) == 0 {
				layout.Block(c, layout.BlockProps{
					Variant: layout.BlockFilled,
				}).FillWidth().Padding(16, 12).Children(func() {
					ui.Column(c).FillWidth().Center().Gap(4).Children(func() {
						ui.Text(c, tr("未发现局域网 DLNA 设备")).FontSize(13).TextColor(tk.TextDescription)
						if a.player.dlnaScanErr != "" {
							ui.Text(c, a.player.dlnaScanErr).FontSize(11.5).TextColor(tk.Error)
						}
					})
				})
			} else {
				layout.Block(c, layout.BlockProps{
					Variant: layout.BlockFilled,
				}).FillWidth().Padding(8, 10).Gap(6).Children(func() {
					for i, dev := range a.player.dlnaDevices {
						if i > 0 {
							layout.Divider(c, layout.DividerProps{})
						}
						ui.Row(c.Key("dlna-dev-"+dev.ID)).FillWidth().AlignItems(ui.Center).Gap(8).Padding(4, 2).Children(func() {
							ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
								ui.Text(c, dev.FriendlyName).FontSize(12.5).FontWeight(500).TextColor(tk.Text).SingleLine()
								sub := strings.TrimSpace(dev.Manufacturer + " " + dev.ModelName)
								if sub == "" {
									sub = dev.AVTransportURL
								}
								ui.Text(c, sub).FontSize(10.5).TextColor(tk.TextDescription).SingleLine()
							})
							if action.Button(c.Key("dlna-cast-"+dev.ID), tr("投屏"), action.ButtonProps{
								Variant: action.Primary,
								Size:    theme.Small,
							}).Disabled(st.State == dlna.CastPreparing || st.State == dlna.CastStopping).Clicked() {
								a.castToDLNADeviceAsync(dev)
							}
						})
					}
				})
			}

			layout.Divider(c, layout.DividerProps{})
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					ui.Text(c, tr("本机作为 DLNA 接收端")).FontSize(13).FontWeight(500).TextColor(tk.Text)
					desc := ""
					if a.dlnaRecvRunning {
						desc = tr("运行中：") + a.dlnaRecvAddr
						if a.dlnaRecvErr != "" {
							desc += " (" + a.dlnaRecvErr + ")"
						}
					} else if a.dlnaRecvErr != "" {
						desc = a.dlnaRecvErr
					}
					if desc != "" {
						ui.Text(c, desc).FontSize(11).TextColor(tk.TextDescription)
					}
				})
				recvOn := a.dlnaRecvRunning
				sw := choice.Switch(c.Key("pw-dlna-recv-sw"), &recvOn, choice.SwitchProps{})
				if sw.Changed() {
					if recvOn {
						a.startDLNAReceiver()
					} else {
						a.stopDLNAReceiver()
					}
				}
			})
		})
	}

	if standalone {
		body()
	} else {
		layout.ScrollArea(c.Key("pw-dlna-body-scroll"), layout.ScrollAreaProps{}, body).FillWidth().MaxHeight(260)
	}
}
