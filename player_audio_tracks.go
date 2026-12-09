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

// formatAudioTrackLabel formats one live backend audio track as a compact,
// APTV-style menu label: "中文 · AAC · stereo · 48kHz". Empty fields are
// omitted. When the track has no usable name or language, it falls back to
// "音轨 N", where index is the 0-based position in the audio track list.
func formatAudioTrackLabel(t player.BackendTrack, index int, uiLang i18n.Lang) string {
	rawLang := strings.TrimSpace(t.Language)
	name := strings.TrimSpace(t.Name)
	// Some engines echo the raw language code as the track title ("eng").
	// Prefer the readable language name in that case instead of repeating it.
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
	parts := []string{primary}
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

// formatAudioTrackFallback names a track that carries no name, language, or
// codec metadata.
func formatAudioTrackFallback(index int, uiLang i18n.Lang) string {
	label := i18n.TForLang(uiLang, "音轨")
	if index < 0 {
		return label
	}
	return label + " " + strconv.Itoa(index+1)
}

// formatAudioChannelLayout prefers the engine-reported layout (mpv reports
// "stereo", AVPlayer "5.1", and so on) and otherwise derives the conventional
// name from the channel count.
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

// formatAudioSampleRate formats a sample rate as "48kHz" or "44.1kHz".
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

// audioLanguageNames maps ISO 639-1/-2 language codes to the Chinese names
// shown in the player menus.
var audioLanguageNames = map[string]string{
	"zh": "中文", "zho": "中文", "cmn": "中文", "yue": "粤语",
	"en": "英语", "eng": "英语",
	"ja": "日语", "jpn": "日语",
	"ko": "韩语", "kor": "韩语",
	"fr": "法语", "fra": "法语",
	"de": "德语", "deu": "德语",
	"es": "西班牙语", "spa": "西班牙语",
	"ru": "俄语", "rus": "俄语",
	"it": "意大利语", "ita": "意大利语",
	"pt": "葡萄牙语", "por": "葡萄牙语",
	"ar": "阿拉伯语", "ara": "阿拉伯语",
	"hi": "印地语", "hin": "印地语",
	"th": "泰语", "tha": "泰语",
	"vi": "越南语", "vie": "越南语",
	"id": "印尼语", "ind": "印尼语",
	"ms": "马来语", "msa": "马来语",
	"tr": "土耳其语", "tur": "土耳其语",
	"nl": "荷兰语", "nld": "荷兰语",
	"pl": "波兰语", "pol": "波兰语",
	"sv": "瑞典语", "swe": "瑞典语",
	"da": "丹麦语", "dan": "丹麦语",
	"no": "挪威语", "nor": "挪威语", "nb": "挪威语", "nob": "挪威语",
	"fi": "芬兰语", "fin": "芬兰语",
	"el": "希腊语", "ell": "希腊语",
	"he": "希伯来语", "heb": "希伯来语",
	"uk": "乌克兰语", "ukr": "乌克兰语",
	"cs": "捷克语", "ces": "捷克语",
	"hu": "匈牙利语", "hun": "匈牙利语",
	"ro": "罗马尼亚语", "ron": "罗马尼亚语",
	"bg": "保加利亚语", "bul": "保加利亚语",
	"fa": "波斯语", "fas": "波斯语",
	"tl": "菲律宾语", "tgl": "菲律宾语", "fil": "菲律宾语",
	"my": "缅甸语", "mya": "缅甸语",
	"km": "高棉语", "khm": "高棉语",
	"lo": "老挝语", "lao": "老挝语",
	"si": "僧伽罗语", "sin": "僧伽罗语",
	"ta": "泰米尔语", "tam": "泰米尔语",
	"te": "泰卢固语", "tel": "泰卢固语",
	"bn": "孟加拉语", "ben": "孟加拉语",
	"ur": "乌尔都语", "urd": "乌尔都语",
	"hy": "亚美尼亚语", "hye": "亚美尼亚语",
	"ka": "格鲁吉亚语", "kat": "格鲁吉亚语",
	"az": "阿塞拜疆语", "aze": "阿塞拜疆语",
	"kk": "哈萨克语", "kaz": "哈萨克语",
	"mn": "蒙古语", "mon": "蒙古语",
	"bo": "藏语", "bod": "藏语",
	"ug": "维吾尔语", "uig": "维吾尔语",
	"sq": "阿尔巴尼亚语", "sqi": "阿尔巴尼亚语",
	"eu": "巴斯克语", "eus": "巴斯克语",
	"is": "冰岛语", "isl": "冰岛语",
	"mk": "马其顿语", "mkd": "马其顿语",
	"mi": "毛利语", "mri": "毛利语",
	"sk": "斯洛伐克语", "slk": "斯洛伐克语",
	"cy": "威尔士语", "cym": "威尔士语",
}

// Only known ISO codes and resolved UI locales enter this cache.
var localizedAudioNames sync.Map

// audioLanguageDisplayName renders one backend language tag as a menu label.
// It accepts "zh", "zho", and region variants such as "zh-CN" or "zh_Hans".
// Unknown but code-shaped tags stay visible in upper case ("HAW"); empty and
// "undetermined" tags are omitted so the formatter can skip them.
func audioLanguageDisplayName(code string, uiLang i18n.Lang) string {
	code = strings.TrimSpace(code)
	if code == "" {
		return ""
	}
	base := strings.ToLower(code)
	base = strings.ReplaceAll(base, "_", "-")
	if i := strings.IndexByte(base, '-'); i >= 0 {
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

// isShortLanguageCode reports whether s looks like a bare ISO 639 code
// ("en", "eng"), so unknown codes still label the track readably.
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

// applyLiveAudioDelay applies an audio delay offset to a playing native
// surface without restarting playback. HomePod mode pulls the offset earlier by
// player.HomePodAudioDelayCompensationMs (AirPlay wireless latency). effectiveMs
// is returned even when no surface is attached, so the caller can persist it and
// reuse it on the next Open.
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

// selectPlayerAudioTrack records the menu ordinal. A probe can populate the
// menu before the native engine has published its own track IDs.
func (a *app) selectPlayerAudioTrack(idx int) {
	changed := a.player.audioTrackIdx != idx
	a.player.audioTrackIdx, a.player.audioTrackExplicit = idx, true
	a.player.audioTrackRestored = false
	// Remember the explicit choice as a target too. A transient native snapshot
	// with fewer tracks falls back in memory, and without the target the user's
	// ordinal would be lost for good once the full track list is published
	// (Codex 6.2 Lane 5 #4). A negative ordinal clears it.
	if idx >= 0 {
		a.player.audioTrackDesiredIdx = idx
		a.player.audioTrackDesiredSet = true
	} else {
		a.player.audioTrackDesiredIdx = -1
		a.player.audioTrackDesiredSet = false
	}
	// Remember the choice for this channel's own live route. Alternate routes,
	// catch-up sessions and DLNA-received media are never persisted: a track
	// picked while watching a catch-up programme must not replace the live
	// channel's saved preference.
	if idx >= 0 && a.player.channel != nil && !a.player.isDLNAReceived &&
		a.player.lookback == nil && a.player.activeRoute == 0 {
		a.setPersistedChannelAudioTrack(a.player.channel.Key(), idx)
	}
	if surf := a.activeNativeSurface(); surf != nil {
		a.playerExtra().audioTrackFromNative = true
		snap := a.player.nativeSnap
		if nativeSnapshotReady(snap) && idx >= 0 && idx < len(snap.AudioTracks) && snap.AudioTracks[idx].ID >= 0 {
			// The selected flag can still describe the choice before the last click.
			applyLiveAudioTrack(surf, snap.AudioTracks[idx].ID)
		}
		if changed {
			a.restartASRAfterNativeAudioTrackChange()
		}
	} else {
		a.playerExtra().audioTrackFromNative = false
		a.restartPlayerPlayback()
	}
}

func (a *app) syncNativeAudioTrack(surf nativePlayerSurface, prev, snap player.BackendSnapshot) {
	// An in-session explicit selection and a restored per-channel preference
	// both name a target ordinal; only the former used to exist, but both must
	// survive engine handovers and track-list publication.
	explicit := a.player.audioTrackExplicit || a.player.audioTrackRestored
	// A restored preference and an explicit selection keep their own target
	// separate from the active ordinal. A snapshot from an engine with fewer
	// tracks falls back in memory so the menus show the track actually playing,
	// but the saved ordinal must still reach a later snapshot or handed-over
	// engine that publishes it (Codex Lane 5 #1 / 6.2 #4): overwriting the
	// target here used to lose track 2 for good when the first engine only saw
	// one audio track, and an explicit choice had no target at all.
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
	before := a.player.audioTrackIdx
	ready := nativeSnapshotReady(snap)
	if explicit && ready && len(snap.AudioTracks) > 0 {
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
			// A previous engine fell back; this one publishes the saved ordinal,
			// so target it again and let the apply step below select it.
			a.player.audioTrackIdx = desired
		}
	}
	if !explicit {
		for i, track := range snap.AudioTracks {
			if track.Selected {
				a.player.audioTrackIdx = i
				break
			}
		}
		if a.player.audioTrackIdx != before {
			a.restartASRAfterNativeAudioTrackChange()
		}
		return
	}
	i := a.player.audioTrackIdx
	if i < 0 || i >= len(snap.AudioTracks) || !ready {
		if a.player.audioTrackIdx != before {
			a.restartASRAfterNativeAudioTrackChange()
		}
		return
	}
	track := snap.AudioTracks[i]
	if !track.Selected && track.ID >= 0 && (!nativeSnapshotReady(prev) || i >= len(prev.AudioTracks) ||
		prev.AudioTracks[i].ID != track.ID || !strings.EqualFold(prev.ActiveEngine, snap.ActiveEngine)) {
		applyLiveAudioTrack(surf, track.ID)
	}
	// A fallback (shorter list) or recovery (full list re-targeting the saved
	// ordinal) changes which track feeds live captions. Restart the ASR session
	// on a real ordinal change only, so steady-state snapshots do not thrash it
	// (Codex 6.2 Lane 5 #5).
	if a.player.audioTrackIdx != before {
		a.restartASRAfterNativeAudioTrackChange()
	}
}

func (a *app) restartASRAfterNativeAudioTrackChange() {
	if a.player.subtitleMode >= 2 && a.player.subASRCancel != nil && !a.hasImportedSubtitleCues() {
		a.startCurrentLiveSubtitleSession(a.currentPlayerPosition())
	}
}

// applyLiveAudioTrack switches the audio track of a playing native surface.
// It reports false when no native surface is attached, so the caller falls
// back to the legacy reload path.
func applyLiveAudioTrack(surf nativePlayerSurface, trackID int) bool {
	if surf == nil {
		return false
	}
	surf.SelectAudioTrack(trackID)
	return true
}

// relayAudioTrackProbeTimeout bounds the pre-open validation probe a restored
// per-channel audio preference may trigger. A saved ordinal must never stall
// startup; when the probe cannot confirm it, the relay opens on default audio.
const relayAudioTrackProbeTimeout = 6 * time.Second

// relayAudioProbeHeaders returns the HTTP headers a pre-open audio-track probe
// should send: the relay's own headers plus the Referer the relay would add.
// The input map is never mutated.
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

// relayAudioCrossOrigin reports whether targetURL leaves the origin (scheme,
// host, default-normalized port) of originURL. Non-HTTP URLs carry no origin
// and are treated as same-origin so callers keep their existing behavior; HLS
// preselection only ever resolves HTTP(S) variants.
func relayAudioCrossOrigin(originURL, targetURL string) bool {
	origin := source.CanonicalOrigin(originURL)
	target := source.CanonicalOrigin(targetURL)
	return origin != "" && target != "" && origin != target
}

// relayAudioProbeHeadersForTarget scopes the audio-track probe headers to the
// probe target's origin. HLS variant preselection can pick a variant on a
// different origin than the master playlist; the master's origin-scoped
// headers (Authorization, Cookie, Proxy-Authorization, Referer, custom tokens)
// must never be sent there, so they are dropped exactly as the relay drops them
// for cross-origin redirects and sub-resources (source.StripCredentialHeaders).
// Same-origin probes keep every header.
func relayAudioProbeHeadersForTarget(hdrs map[string]string, originURL, targetURL string) map[string]string {
	if !relayAudioCrossOrigin(originURL, targetURL) {
		return hdrs
	}
	return source.StripCredentialHeaders(hdrs)
}

// relayAudioScopedTargetURL removes credential-bearing URL userinfo when the
// probe target is on a different origin from the configured playlist URL.
// Relative variant URIs inherit the master URL's userinfo through
// url.ResolveReference, and the relay itself clears req.URL.User whenever a
// redirect crosses origins.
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

// pinRelayAudioVariant fixes opts to the exact preselected variant whose track
// list the probe confirmed. StartSession would otherwise fetch the master
// playlist again and run its own preselection; if the master changed between
// the two requests, FFmpeg could open a variant that lacks the confirmed
// ordinal and `-map 0:a:<idx>?` would drop every audio stream (Codex 6.2
// Lane 5 #2). A cross-origin variant carries only cross-origin-safe headers:
// origin-scoped credentials, Referer and URL userinfo are removed, matching
// the relay's own cross-origin scoping.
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

// applyRelayAudioStartupResult points the active ordinal at the track the relay
// actually opened: the confirmed saved target, or FFmpeg's default audio when
// the target had to be dropped. The saved target stays in audioTrackDesiredIdx,
// so a later stream or engine handover that publishes it can restore it; the
// menus and live ASR follow the track actually playing now. A startup
// superseded by a newer in-session selection is ignored: the fallback is only
// applied while the desired target still names the startup's target.
func (a *app) applyRelayAudioStartupResult(fellBack bool, target int) {
	if target < 0 {
		return
	}
	if !fellBack {
		// The relay opened the saved ordinal after confirming it; a native
		// engine may have left a shorter-list fallback active (Codex 6.2 Lane 5
		// #2), and the UI must report the track that is really playing.
		if target > 0 && a.player.audioTrackIdx != target {
			a.player.audioTrackIdx = target
		}
		return
	}
	if !a.player.audioTrackRestored && !a.player.audioTrackDesiredSet {
		return
	}
	// Compare against the desired target, not the active ordinal. A native
	// engine that already fell back to a shorter track list can leave a
	// different active ordinal behind (saved 2 -> active 1), and comparing
	// that ordinal would hide the relay's real default-audio fallback while
	// the UI kept claiming the stale track (Codex 6.2 Lane 5 #3).
	if a.player.audioTrackDesiredSet {
		if a.player.audioTrackDesiredIdx != target {
			return
		}
	} else if a.player.audioTrackIdx != target {
		return
	}
	a.player.audioTrackIdx = 0
}

// validateRestoredRelayAudioOptions clears a restored (persisted, not
// in-session) audio-track ordinal from a relay open unless the stream itself
// confirms the track. FFmpeg maps relay audio with `-map 0:a:<idx>?`, whose
// optional flag silently drops the audio output when the ordinal does not
// exist, so a 1-track stream with a saved track 2 would otherwise open muted.
// An explicit in-session selection came from a real track list and passes
// through untouched. It reports whether it probed (and thus may have rewritten
// opts), so callers can test the decision without re-deriving it.
func validateRestoredRelayAudioOptions(ctx context.Context, opts *player.StreamOptions, restored bool, probe func(context.Context) (*player.StreamMetrics, error)) bool {
	if opts == nil || !restored || opts.ExplicitAudioTrack || opts.AudioTrackIndex <= 0 {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, relayAudioTrackProbeTimeout)
	defer cancel()
	m, err := probe(probeCtx)
	if err != nil || m == nil || opts.AudioTrackIndex >= len(m.AudioTracks) {
		// Stay on FFmpeg's default audio mapping instead of risking a muted
		// output. The saved ordinal remains in the per-channel map, so a later
		// open whose track list confirms it can still restore it.
		opts.AudioTrackIndex = 0
	}
	return true
}

// relayAudioTargetOrdinal resolves the audio target a relay open must apply.
// A native engine that only published a shorter track list leaves the active
// ordinal on its fallback while the saved target stays in audioTrackDesiredIdx.
// The relay must target the saved ordinal again and treat it as a restored
// preference so it is revalidated against the stream the relay opens, instead
// of inheriting the fallback the old engine left active (Codex 6.2 Lane 5 #2).
// Likewise, an explicit track chosen while a native engine was active came from
// the native engine's track list rather than FFmpeg's input: when restarting onto
// the relay, revalidate non-zero ordinals so a 1-track relay input falls back to
// default audio instead of mapping `-map 0:a:<idx>?` into silence, and never let
// an explicit track-0 choice force an unnecessary FFmpeg track override.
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

// relayAudioProbeTarget names the URL whose audio track list matches the input
// the relay will hand to FFmpeg. HLS variant preselection replaces the master
// playlist with the chosen variant (or with an in-memory mini-master), so an
// ordinal validated against the master's aggregate stream list may not exist
// on the input FFmpeg actually opens; `-map 0:a:<idx>?` then silently drops
// every audio stream (Codex 6.2 Lane 5 #1). The bool reports whether the
// target can be probed at all; false means the caller must open on default
// audio because the effective input's track list cannot be confirmed.
//
// The second result reports whether the target is a directly preselected
// variant StartSession could be pinned to. A master response that set cookies
// cannot be pinned without skipping StartSession's own master fetch and the
// origin-scoped cookie jar that fetch feeds; because StartSession would then
// refetch the master and could pick a different variant, such a stream falls
// back to default audio rather than risking muted playback.
func relayAudioProbeTarget(ctx context.Context, opts *player.StreamOptions, resolve func(context.Context) (*player.HLSResolution, error)) (string, bool, bool) {
	if opts == nil || strings.TrimSpace(opts.URL) == "" {
		return "", false, false
	}
	// Preselection only rewrites HTTP(S) relay inputs; every other input (and
	// the default path) is opened exactly as given.
	if !opts.HLSPreselect || resolve == nil || !isHTTPOrHTTPSURL(opts.URL) {
		return opts.URL, false, true
	}
	resolveCtx, cancel := context.WithTimeout(ctx, relayAudioTrackProbeTimeout)
	res, err := resolve(resolveCtx)
	cancel()
	if err != nil {
		// The relay retries this resolution before opening. If that retry
		// succeeds, FFmpeg reads a variant whose track list is unknown here, so
		// a confirmed-looking master ordinal is not trustworthy.
		return "", false, false
	}
	if res == nil {
		// Not a master playlist: preselection is a no-op and FFmpeg opens the
		// entry URL itself, so probing it is exact.
		return opts.URL, false, true
	}
	if res.IsMiniMaster || strings.TrimSpace(res.MiniMasterBody) != "" {
		// FFmpeg opens the relay's in-memory mini-master. Its origin equivalent
		// cannot be fetched, and the chosen variant's media playlist is not
		// authoritative (external audio renditions only exist in the master),
		// so the saved ordinal cannot be confirmed from here.
		return "", false, false
	}
	if resolved := strings.TrimSpace(res.URL); resolved != "" {
		if resolved != strings.TrimSpace(opts.URL) && len(res.Cookies) > 0 {
			// Cannot pin without losing the master's Set-Cookie jar, so
			// StartSession will refetch the master and could pick a different
			// variant. Fall back to default audio instead of risking mute.
			return "", false, false
		}
		// Direct variant preselection: this is the URL StartSession opens.
		pinnable := resolved != strings.TrimSpace(opts.URL)
		return resolved, pinnable, true
	}
	return opts.URL, false, true
}

// validateRestoredRelayAudioTrack confirms a restored (or fallback-replaced)
// audio target against the exact input the relay opens, then drops it to
// FFmpeg's default audio when it cannot be confirmed. It reports whether the
// ordinal was dropped. Callers use the report to point the in-memory active
// ordinal at the track that is really playing. When the probe confirms the
// ordinal on a directly preselected variant, opts is pinned to that exact
// variant so the relay cannot refetch the master and open a different input
// than the one that was validated (Codex 6.2 Lane 5 #2).
func validateRestoredRelayAudioTrack(ctx context.Context, opts *player.StreamOptions, resolve func(context.Context) (*player.HLSResolution, error), probe func(context.Context, string) (*player.StreamMetrics, error)) bool {
	if opts == nil || opts.AudioTrackIndex <= 0 {
		return false
	}
	target, pinnable, ok := relayAudioProbeTarget(ctx, opts, resolve)
	if !ok {
		opts.AudioTrackIndex = 0
		return true
	}
	probeTarget := relayAudioScopedTargetURL(opts.URL, target)
	want := opts.AudioTrackIndex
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

// validateRelayVideoAudioLeg validates the main relay leg's saved target and
// reports whether it fell back to default audio. A fusion video leg is opened
// with AudioTrackIndex 0 on purpose because its companion leg carries the
// audio, so that mapping must never be read as the saved target having been
// dropped; only the companion's own validation may report a fallback there
// (Codex 6.2 Lane 5 #3).
func validateRelayVideoAudioLeg(ctx context.Context, opts *player.StreamOptions, target int, fusionAudioURL string, resolve func(context.Context) (*player.HLSResolution, error), probe func(context.Context, string) (*player.StreamMetrics, error)) bool {
	if strings.TrimSpace(fusionAudioURL) != "" || target <= 0 {
		return false
	}
	validateRestoredRelayAudioTrack(ctx, opts, resolve, probe)
	return opts != nil && opts.AudioTrackIndex == 0
}

// applyLiveSubtitleTrack switches the embedded subtitle track of a playing
// native surface; a negative trackID disables subtitles. It reports false
// when no native surface is attached.
func applyLiveSubtitleTrack(surf nativePlayerSurface, trackID int) bool {
	if surf == nil {
		return false
	}
	surf.SelectSubtitleTrack(trackID)
	return true
}

// applyLiveVideoEffects applies the quality-enhance and frame-interpolation
// toggles to a playing native surface.
//
// It reports whether every requested effect was applied live. A false result
// means the caller must restart playback so the right pipeline rebuilds:
//
//   - no native surface is attached (the relay + ui/video path owns the
//     picture); or
//   - frame interpolation was requested on a native engine. Neither KSPlayer /
//     AVPlayer nor libmpv runs the 2x interpolator the toggle promises — only
//     the FFmpeg relay does — so reporting true here would let the UI show
//     "帧率增强 开" while no interpolator runs. The quality-enhance half is
//     still applied live before returning false; the reload then routes the
//     stream through the FFmpeg relay (player.NeedsFFmpegTransmux sees
//     FrameInterp) where both filters run.
//
// Turning frame interpolation off always succeeds on an attached surface: the
// native engine simply has no interpolator to stop.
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

// nativeSurfaceRunsFrameInterp reports whether the surface can run the 2x frame
// interpolator behind 帧率增强. Both in-process engines cannot; unknown kinds
// (test doubles, future backends) are trusted instead of second-guessed.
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
