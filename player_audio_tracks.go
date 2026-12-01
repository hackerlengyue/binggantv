package main

import (
	"strconv"
	"strings"
	"sync"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"

	"binggantv/internal/i18n"
	"binggantv/internal/player"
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
	if surf == nil || strings.EqualFold(strings.TrimSpace(surf.Snapshot().ActiveEngine), player.EngineAVPlayer) {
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
	if surf := a.activeNativeSurface(); surf != nil {
		snap := a.player.nativeSnap
		if nativeSnapshotReady(snap) && idx >= 0 && idx < len(snap.AudioTracks) && snap.AudioTracks[idx].ID >= 0 {
			// The selected flag can still describe the choice before the last click.
			applyLiveAudioTrack(surf, snap.AudioTracks[idx].ID)
		}
		if changed {
			a.restartASRAfterNativeAudioTrackChange()
		}
	} else {
		a.restartPlayerPlayback()
	}
}

func (a *app) syncNativeAudioTrack(surf nativePlayerSurface, prev, snap player.BackendSnapshot) {
	if !a.player.audioTrackExplicit {
		for i, track := range snap.AudioTracks {
			if track.Selected {
				if a.player.audioTrackIdx != i {
					a.player.audioTrackIdx = i
					a.restartASRAfterNativeAudioTrackChange()
				}
				break
			}
		}
		return
	}
	i := a.player.audioTrackIdx
	if i < 0 || i >= len(snap.AudioTracks) || !nativeSnapshotReady(snap) {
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
