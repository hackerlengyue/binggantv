package main

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"

	"binggantv/internal/i18n"
	"binggantv/internal/player"
	"binggantv/internal/source"
)

func formatAudioTrackLabel(t player.BackendTrack, index int, uiLang i18n.Lang) string {
	rawLang, name := strings.TrimSpace(t.Language), strings.TrimSpace(t.Name)
	if name != "" && rawLang != "" && strings.EqualFold(name, rawLang) {
		name = ""
	}
	lang := audioLanguageDisplayName(rawLang, uiLang)
	primary := name
	if primary == "" {
		primary = lang
	}
	if primary == "" {
		primary = formatAudioTrackFallback(index, uiLang)
	}
	var buf [5]string
	parts := append(buf[:0], primary)
	if lang != "" && !strings.EqualFold(lang, primary) {
		parts = append(parts, lang)
	}
	if codec := strings.ToUpper(strings.TrimSpace(t.Codec)); codec != "" {
		parts = append(parts, codec)
	}
	if layout := formatAudioChannelLayout(t.Channels, t.ChannelLayout); layout != "" {
		parts = append(parts, layout)
	}
	if rate := formatAudioSampleRate(t.SampleRate); rate != "" {
		parts = append(parts, rate)
	}
	return strings.Join(parts, " · ")
}

func formatAudioTrackFallback(index int, uiLang i18n.Lang) string {
	label := i18n.TForLang(uiLang, "音轨")
	if index < 0 {
		return label
	}
	return label + " " + strconv.Itoa(index+1)
}

func formatAudioChannelLayout(channels int, reported string) string {
	if layout := strings.TrimSpace(reported); layout != "" {
		return layout
	}
	switch channels {
	case 0:
		return ""
	case 1:
		return "mono"
	case 2:
		return "stereo"
	case 3:
		return "2.1"
	case 6:
		return "5.1"
	case 8:
		return "7.1"
	default:
		return strconv.Itoa(channels) + "ch"
	}
}

func formatAudioSampleRate(hz int) string {
	if hz <= 0 {
		return ""
	}
	return strconv.FormatFloat(float64(hz)/1000, 'f', -1, 64) + "kHz"
}

// iso639BibliographicCodes maps ISO 639-2/B codes to their ISO 639-1 equivalents.
var iso639BibliographicCodes = map[string]string{
	"alb": "sq", "arm": "hy", "baq": "eu", "bur": "my", "chi": "zh",
	"cze": "cs", "dut": "nl", "fre": "fr", "geo": "ka", "ger": "de",
	"gre": "el", "ice": "is", "mac": "mk", "mao": "mi", "may": "ms",
	"per": "fa", "rum": "ro", "slo": "sk", "tib": "bo", "wel": "cy",
}

// audioLanguageNames maps ISO 639-1/-2 language codes to Simplified Chinese names.
var audioLanguageNames = buildAudioLanguageNames()

func buildAudioLanguageNames() map[string]string {
	pairs := [...]struct{ codes, name string }{
		{"zh zho cmn", "中文"}, {"yue", "粤语"}, {"en eng", "英语"}, {"ja jpn", "日语"},
		{"ko kor", "韩语"}, {"fr fra", "法语"}, {"de deu", "德语"}, {"es spa", "西班牙语"},
		{"ru rus", "俄语"}, {"it ita", "意大利语"}, {"pt por", "葡萄牙语"}, {"ar ara", "阿拉伯语"},
		{"hi hin", "印地语"}, {"th tha", "泰语"}, {"vi vie", "越南语"}, {"id ind", "印尼语"},
		{"ms msa", "马来语"}, {"tr tur", "土耳其语"}, {"nl nld", "荷兰语"}, {"pl pol", "波兰语"},
		{"sv swe", "瑞典语"}, {"da dan", "丹麦语"}, {"no nor nb nob", "挪威语"}, {"fi fin", "芬兰语"},
		{"el ell", "希腊语"}, {"he heb", "希伯来语"}, {"uk ukr", "乌克兰语"}, {"cs ces", "捷克语"},
		{"hu hun", "匈牙利语"}, {"ro ron", "罗马尼亚语"}, {"bg bul", "保加利亚语"}, {"fa fas", "波斯语"},
		{"tl tgl fil", "菲律宾语"}, {"my mya", "缅甸语"}, {"km khm", "高棉语"}, {"lo lao", "老挝语"},
		{"si sin", "僧伽罗语"}, {"ta tam", "泰米尔语"}, {"te tel", "泰卢固语"}, {"bn ben", "孟加拉语"},
		{"ur urd", "乌尔都语"}, {"hy hye", "亚美尼亚语"}, {"ka kat", "格鲁吉亚语"}, {"az aze", "阿塞拜疆语"},
		{"kk kaz", "哈萨克语"}, {"mn mon", "蒙古语"}, {"bo bod", "藏语"}, {"ug uig", "维吾尔语"},
		{"sq sqi", "阿尔巴尼亚语"}, {"eu eus", "巴斯克语"}, {"is isl", "冰岛语"}, {"mk mkd", "马其顿语"},
		{"mi mri", "毛利语"}, {"sk slk", "斯洛伐克语"}, {"cy cym", "威尔士语"},
	}
	out := make(map[string]string, 118)
	for _, p := range pairs {
		for code := range strings.FieldsSeq(p.codes) {
			out[code] = p.name
		}
	}
	return out
}

// Only known ISO codes and resolved UI locales enter this cache.
var localizedAudioNames sync.Map

// audioLanguageDisplayName renders one backend language tag as a menu label.
// Unknown but code-shaped tags stay upper case ("HAW"); empty/"und" tags are omitted.
func audioLanguageDisplayName(code string, uiLang i18n.Lang) string {
	code = strings.TrimSpace(code)
	if code == "" {
		return ""
	}
	base := strings.ToLower(code)
	if i := strings.IndexAny(base, "-_"); i >= 0 {
		base = base[:i]
	}
	switch base {
	case "und", "unknown", "mul", "zxx":
		return ""
	}
	canon := base
	if isoCode, ok := iso639BibliographicCodes[base]; ok {
		canon = isoCode
	}
	if name, ok := audioLanguageNames[canon]; ok {
		if uiLang == i18n.LangZhHans {
			return name
		}
		key := struct {
			locale i18n.Lang
			code   string
		}{uiLang, canon}
		if cached, ok := localizedAudioNames.Load(key); ok {
			return cached.(string)
		}
		if tag, err := language.Parse(canon); err == nil && tag != language.Und {
			if names := display.Languages(language.Make(string(uiLang))); names != nil {
				if localized := names.Name(tag); localized != "" {
					name = localized
				}
			}
		}
		key.code = strings.Clone(canon)
		localizedAudioNames.Store(key, name)
		return name
	}
	if isShortLanguageCode(base) {
		return strings.ToUpper(base)
	}
	return code
}

// isShortLanguageCode reports whether s looks like a bare 2-3 letter ISO 639 code.
func isShortLanguageCode(s string) bool {
	if len(s) < 2 || len(s) > 3 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return true
}

// applyLiveAudioDelay applies offsetMs (minus HomePod AirPlay latency when
// enabled) to a live native surface and always returns the effective offset.
func applyLiveAudioDelay(surf nativePlayerSurface, offsetMs int, homePodMode bool) (appliedLive bool, effectiveMs int) {
	effectiveMs = offsetMs
	if homePodMode {
		effectiveMs -= player.HomePodAudioDelayCompensationMs
	}
	if surf == nil {
		return false, effectiveMs
	}
	activeEngine := strings.TrimSpace(surf.Snapshot().ActiveEngine)
	if surf.BackendKind() == backendKindAppleplayer {
		if effectiveMs != 0 && !strings.EqualFold(activeEngine, player.EngineKSPlayer) {
			return false, effectiveMs
		}
	} else if strings.EqualFold(activeEngine, player.EngineAVPlayer) {
		return false, effectiveMs
	}
	surf.SetAudioDelayMs(effectiveMs)
	return true, effectiveMs
}

// selectPlayerAudioTrack records the menu ordinal and switches audio live or via relay reload.
func (a *app) selectPlayerAudioTrack(idx int) {
	changed := a.player.audioTrackIdx != idx
	a.player.audioTrackIdx, a.player.audioTrackExplicit, a.player.audioTrackRestored = idx, true, false
	a.player.audioTrackDesiredIdx, a.player.audioTrackDesiredSet = -1, false
	if idx >= 0 {
		a.player.audioTrackDesiredIdx, a.player.audioTrackDesiredSet = idx, true
	}
	if idx >= 0 && a.player.channel != nil && !a.player.isDLNAReceived &&
		a.player.lookback == nil && a.player.activeRoute == 0 {
		a.setPersistedChannelAudioTrack(a.player.channel.Key(), idx)
	}
	if surf := a.activeNativeSurface(); surf != nil {
		a.playerExtra().audioTrackFromNative = true
		snap := a.player.nativeSnap
		if nativeSnapshotReady(snap) && idx >= 0 && idx < len(snap.AudioTracks) && snap.AudioTracks[idx].ID >= 0 {
			applyLiveAudioTrack(surf, snap.AudioTracks[idx].ID)
		}
		if changed {
			a.restartASRAfterNativeAudioTrackChange()
		}
		return
	}
	a.playerExtra().audioTrackFromNative = false
	a.restartPlayerPlayback()
}

func (a *app) syncNativeAudioTrack(surf nativePlayerSurface, prev, snap player.BackendSnapshot) {
	explicit := a.player.audioTrackExplicit || a.player.audioTrackRestored
	// Keep desired ordinal separate from active fallback so a later snapshot or
	// handed-over engine with the full track list restores the user's choice.
	desired := a.player.audioTrackIdx
	if a.player.audioTrackDesiredSet && a.player.audioTrackDesiredIdx >= 0 {
		desired = a.player.audioTrackDesiredIdx
	} else if a.player.audioTrackRestored {
		if a.player.audioTrackDesiredIdx < 0 {
			a.player.audioTrackDesiredIdx = a.player.audioTrackIdx
		}
		a.player.audioTrackDesiredSet = true
		desired = a.player.audioTrackDesiredIdx
	}
	before, ready := a.player.audioTrackIdx, nativeSnapshotReady(snap)
	defer func() {
		if a.player.audioTrackIdx != before {
			a.restartASRAfterNativeAudioTrackChange()
		}
	}()
	if !explicit {
		for i, track := range snap.AudioTracks {
			if track.Selected {
				a.player.audioTrackIdx = i
				return
			}
		}
		return
	}
	if ready && len(snap.AudioTracks) > 0 {
		switch {
		case desired >= len(snap.AudioTracks):
			fallback := 0
			for i, track := range snap.AudioTracks {
				if track.Selected {
					fallback = i
					break
				}
			}
			a.player.audioTrackIdx = fallback
		case a.player.audioTrackIdx != desired:
			a.player.audioTrackIdx = desired
		}
	}
	i := a.player.audioTrackIdx
	if i < 0 || i >= len(snap.AudioTracks) || !ready {
		return
	}
	track := snap.AudioTracks[i]
	if !track.Selected && track.ID >= 0 && (!nativeSnapshotReady(prev) || i >= len(prev.AudioTracks) ||
		prev.AudioTracks[i].ID != track.ID || !strings.EqualFold(prev.ActiveEngine, snap.ActiveEngine)) {
		applyLiveAudioTrack(surf, track.ID)
	}
}

func (a *app) restartASRAfterNativeAudioTrackChange() {
	if a.player.subtitleMode >= 2 && a.player.subASRCancel != nil && !a.hasImportedSubtitleCues() {
		a.startCurrentLiveSubtitleSession(a.currentPlayerPosition())
	}
}

func applyLiveAudioTrack(surf nativePlayerSurface, trackID int) bool {
	if surf == nil {
		return false
	}
	surf.SelectAudioTrack(trackID)
	return true
}

const relayAudioTrackProbeTimeout = 6 * time.Second

func relayAudioProbeHeaders(hdrs map[string]string, referer string) map[string]string {
	referer = strings.TrimSpace(referer)
	if referer == "" {
		return hdrs
	}
	for key := range hdrs {
		if strings.EqualFold(key, "Referer") {
			return hdrs
		}
	}
	merged := make(map[string]string, len(hdrs)+1)
	for key, value := range hdrs {
		merged[key] = value
	}
	merged["Referer"] = referer
	return merged
}

func relayAudioCrossOrigin(originURL, targetURL string) bool {
	origin, target := source.CanonicalOrigin(originURL), source.CanonicalOrigin(targetURL)
	return origin != "" && target != "" && origin != target
}

func relayAudioProbeHeadersForTarget(hdrs map[string]string, originURL, targetURL string) map[string]string {
	if !relayAudioCrossOrigin(originURL, targetURL) {
		return hdrs
	}
	return source.StripCredentialHeaders(hdrs)
}

func relayAudioScopedTargetURL(originURL, targetURL string) string {
	if !relayAudioCrossOrigin(originURL, targetURL) {
		return targetURL
	}
	u, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil || u.User == nil {
		return targetURL
	}
	u.User = nil
	return u.String()
}

// pinRelayAudioVariant pins opts to a directly preselected variant whose track
// list was validated, stripping credentials if the variant crosses origins.
func pinRelayAudioVariant(opts *player.StreamOptions, variantURL string) {
	if opts == nil {
		return
	}
	variantURL = strings.TrimSpace(relayAudioScopedTargetURL(opts.URL, variantURL))
	if variantURL == "" || variantURL == strings.TrimSpace(opts.URL) {
		return
	}
	crossOrigin := relayAudioCrossOrigin(opts.URL, variantURL)
	opts.URL = variantURL
	if crossOrigin {
		opts.Headers = source.StripCredentialHeaders(opts.Headers)
		opts.Referer = ""
	}
}

// applyRelayAudioStartupResult syncs audioTrackIdx with the track the relay opened
// while keeping audioTrackDesiredIdx intact for later recovery.
func (a *app) applyRelayAudioStartupResult(fellBack bool, target int) {
	if target < 0 {
		return
	}
	if !fellBack {
		if target > 0 && a.player.audioTrackIdx != target {
			a.player.audioTrackIdx = target
		}
		return
	}
	if !a.player.audioTrackRestored && !a.player.audioTrackDesiredSet {
		return
	}
	if a.player.audioTrackDesiredSet {
		if a.player.audioTrackDesiredIdx != target {
			return
		}
	} else if a.player.audioTrackIdx != target {
		return
	}
	a.player.audioTrackIdx = 0
}

// validateRestoredRelayAudioOptions clears a restored audio ordinal unless the
// stream probe confirms it, avoiding `-map 0:a:<idx>?` silent output.
func validateRestoredRelayAudioOptions(ctx context.Context, opts *player.StreamOptions, restored bool, probe func(context.Context) (*player.StreamMetrics, error)) bool {
	if opts == nil || !restored || opts.ExplicitAudioTrack || opts.AudioTrackIndex <= 0 {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, relayAudioTrackProbeTimeout)
	defer cancel()
	if m, err := probe(probeCtx); err != nil || m == nil || opts.AudioTrackIndex >= len(m.AudioTracks) {
		opts.AudioTrackIndex = 0
	}
	return true
}

// relayAudioTargetOrdinal resolves the relay audio ordinal, revalidating desired
// or native-selected non-zero ordinals against FFmpeg's stream list.
func (a *app) relayAudioTargetOrdinal() (idx int, explicit, restored bool) {
	idx, explicit, restored = a.player.audioTrackIdx, a.player.audioTrackExplicit, a.player.audioTrackRestored
	if a.player.audioTrackDesiredSet {
		if desired := a.player.audioTrackDesiredIdx; desired >= 0 && desired != idx {
			return desired, false, true
		}
	}
	if explicit && a.playerExtra().audioTrackFromNative {
		if idx > 0 {
			return idx, false, true
		}
		return 0, false, false
	}
	return idx, explicit, restored
}

// relayAudioProbeTarget returns the effective relay input URL to probe, whether
// it is directly pinnable, and whether the track list can be confirmed.
func relayAudioProbeTarget(ctx context.Context, opts *player.StreamOptions, resolve func(context.Context) (*player.HLSResolution, error)) (string, bool, bool) {
	if opts == nil || strings.TrimSpace(opts.URL) == "" {
		return "", false, false
	}
	if !opts.HLSPreselect || resolve == nil || !isHTTPOrHTTPSURL(opts.URL) {
		return opts.URL, false, true
	}
	resolveCtx, cancel := context.WithTimeout(ctx, relayAudioTrackProbeTimeout)
	res, err := resolve(resolveCtx)
	cancel()
	if err != nil {
		return "", false, false
	}
	if res == nil {
		return opts.URL, false, true
	}
	if res.IsMiniMaster || strings.TrimSpace(res.MiniMasterBody) != "" {
		return "", false, false
	}
	if resolved := strings.TrimSpace(res.URL); resolved != "" {
		pinnable := resolved != strings.TrimSpace(opts.URL)
		if pinnable && len(res.Cookies) > 0 {
			return "", false, false
		}
		return resolved, pinnable, true
	}
	return opts.URL, false, true
}

// validateRestoredRelayAudioTrack validates and optionally pins a restored relay
// audio target; returns true if dropped to default audio.
func validateRestoredRelayAudioTrack(ctx context.Context, opts *player.StreamOptions, resolve func(context.Context) (*player.HLSResolution, error), probe func(context.Context, string) (*player.StreamMetrics, error)) bool {
	if opts == nil || opts.AudioTrackIndex <= 0 {
		return false
	}
	target, pinnable, ok := relayAudioProbeTarget(ctx, opts, resolve)
	if !ok {
		opts.AudioTrackIndex = 0
		return true
	}
	probeTarget, want := relayAudioScopedTargetURL(opts.URL, target), opts.AudioTrackIndex
	probed := validateRestoredRelayAudioOptions(ctx, opts, true, func(probeCtx context.Context) (*player.StreamMetrics, error) {
		return probe(probeCtx, probeTarget)
	})
	if opts.AudioTrackIndex == 0 {
		return true
	}
	if probed && pinnable && opts.AudioTrackIndex == want {
		pinRelayAudioVariant(opts, target)
	}
	return false
}

// validateRelayVideoAudioLeg validates the main relay leg's saved audio target
// (skipped when a fusion companion audio leg owns the audio).
func validateRelayVideoAudioLeg(ctx context.Context, opts *player.StreamOptions, target int, fusionAudioURL string, resolve func(context.Context) (*player.HLSResolution, error), probe func(context.Context, string) (*player.StreamMetrics, error)) bool {
	if strings.TrimSpace(fusionAudioURL) != "" || target <= 0 {
		return false
	}
	validateRestoredRelayAudioTrack(ctx, opts, resolve, probe)
	return opts != nil && opts.AudioTrackIndex == 0
}

func applyLiveSubtitleTrack(surf nativePlayerSurface, trackID int) bool {
	if surf == nil {
		return false
	}
	surf.SelectSubtitleTrack(trackID)
	return true
}

// applyLiveVideoEffects applies quality enhance live; returns false when frame
// interpolation requires reloading onto the FFmpeg relay.
func applyLiveVideoEffects(surf nativePlayerSurface, qualityEnhance, frameInterp bool) bool {
	if surf == nil {
		return false
	}
	surf.SetQualityEnhance(qualityEnhance)
	if frameInterp && !nativeSurfaceRunsFrameInterp(surf) {
		return false
	}
	surf.SetFrameInterp(frameInterp)
	return true
}

func nativeSurfaceRunsFrameInterp(surf nativePlayerSurface) bool {
	if surf == nil {
		return false
	}
	switch surf.BackendKind() {
	case backendKindAppleplayer, backendKindLibmpv:
		return false
	default:
		return true
	}
}
