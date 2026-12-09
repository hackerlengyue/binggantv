package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	_ "time/tzdata"
	"unicode"
	"unsafe"

	"github.com/MoeForge/moego/json"
	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/netimage"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/overlay"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/dlna"
	"binggantv/internal/epg"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/netx"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/player"
	"binggantv/internal/preview"
	"binggantv/internal/scan"
	"binggantv/internal/source"
	"binggantv/internal/store"
	"binggantv/internal/subtitle"
	"binggantv/internal/updater"
)

const (
	kvKeyUIState           = "ui_state_v1"
	kvKeyQuickPlayHist     = "quick_play_history_v1"
	kvKeyLocalVideoHist    = "local_video_history_v1"
	kvKeyChannelASRModels  = "channel_asr_models_v1"
	kvKeyChannelAudioTrks  = "channel_audio_tracks_v1"
	maxQuickPlayHistory    = 30
	maxLocalVideoHistory   = 50
	defaultCastUserAgent   = "AptvPlayer"
	maxFavoriteLookupCache = 8192
)

// defaultPlatformUserAgent returns a platform-derived default User-Agent matching source.DefaultUserAgent().
func defaultPlatformUserAgent() string {
	return source.DefaultUserAgent()
}

// uiSettings holds preferences aligned with APTV Ch. 1.5 & Ch. 13.1 factory defaults.
type uiSettings struct {
	// 通用
	appearance      string // "跟随系统" / "浅色" / "深色"
	defaultTab      string // "频道" / "收藏" / "配置" / "搜索"
	showChannelTab  bool
	showFavoriteTab bool
	showConfigTab   bool
	showSearchTab   bool

	// 语言
	language string // "跟随系统" / "简体中文" / "繁體中文" / "English"

	// 视频
	defaultPlayer          string // "自动 1" / "自动 2" / "增强播放器" / "系统播放器" / "IINA"
	preferredDPI           string // "默认" / "高清优先" / "流畅优先"
	defaultAspect          string // "自动" / "16:9" / "铺满"
	autoFitPlayerWindow    bool
	subtitleSelection      string // "自动" / "关闭"
	videoEnhanceEnabled    bool
	videoEnhanceKeep       bool
	playTimeout            float64
	miniBufferTime         float64
	secondOpen             bool
	clearVideoOnSwitch     bool
	autoPlayNext           bool
	showChannelInfo        bool
	recordPlaybackProgress bool

	// 频道
	listStyle      string // "宫格" / "单列表" / "简洁"
	showGroup      bool
	showIPv6Icon   bool
	showDelay      bool
	showResolution bool
	showPreview    bool
	useBuiltinLogo bool
	showRecently   bool
	recentlyMax    float64
	switchReversal bool

	// EPG
	enableEPG       bool
	epgDefaultURL   string
	epgBackupURL1   string
	epgBackupURL2   string
	epgBackupURL3   string
	refreshInterval float64

	// 高级
	hardwareDecode        bool
	autoDeinterlace       bool
	deinterlaceDoubleRate bool
	customUserAgent       string
	customHTTPHeaders     string
	previewConcurrency    float64
	previewTimeout        float64
	useSystemHTTPProxy    bool
	useCustomProxy        bool
	customProxyType       string // "HTTP" / "SOCKS5"
	customProxyAddr       string
	hlsVariantPreselect   bool
	rtspRedirect          bool
	rtspOverTCP           bool
	optimizeMulticast     bool

	// AI 字幕
	asrModelName         string
	autoRealtimeSubtitle bool
	enableSubTranslation bool
	validateTranslation  bool
	subTargetLang        string // "简体中文" / "繁體中文" / "English" / "日本語"
	subTranslationMode   string // "双语" / "仅译文"
	subProvider          string // "Apple 系统翻译" / "微软" / "谷歌" / "DeepL" / "腾讯" / "MTranServer" / "LLM"
	subMainFontSize      float64
	subOrigFontSize      float64
	subOutlineWidth      float64
	subLLMDisableThink   bool

	// 实验室
	homePodMode          bool
	floatPlayer          bool
	enhancedSystemPlayer bool

	// 回看与投屏高级项
	lookBackReplacePLTV bool
	castUserAgent       string

	// AI 字幕样式与各服务商凭据参数
	subTextColor     string
	subBgOpacity     float64
	subMSKey         string
	subMSRegion      string
	subMSCustom      bool
	subGoogleKey     string
	subGoogleCustom  bool
	subDeepLKey      string
	subDeepLEndpoint string
	subTencentID     string
	subTencentKey    string
	subTencentRegion string
	subMTranURL      string
	subMTranKey      string
	subLLMBaseURL    string
	subLLMKey        string
	subLLMModel      string
	subLLMEnableCtx  bool
	subLLMMaxCtx     float64
	subBilingualSwap bool
	subFloating      bool

	// 启动播放 (APTV Ch. 13.1)
	playOnLaunch         bool
	launchPlaySource     string // "recently" / "config" / "favorite"
	checkUpdatesOnLaunch bool

	// 分屏与字幕显示 (APTV Ch. 13.1)
	splitLayoutMode           string // "grid2" / "mainSub" / "grid" / "grid6" / "grid9"
	subDisplayMode            string // "实时模式" / "平滑模式" / "稳定模式"
	subMainFontSizeFullscreen float64
	subOrigFontSizeFullscreen float64
	subFloatCenterX           float64
	subFloatCenterY           float64
	subFloatFullCenterX       float64
	subFloatFullCenterY       float64
	enableSubPunctuation      bool

	// APTV Ch. 13.1 L2529-2543 & Ch. 8.5.2 dual-track subtitle style.
	subMainBold         bool   // 主字幕加粗
	subBgMode           string // "transparent" / "color" / "blur"
	subBgColor          string
	subOutlineColor     string
	subOrigTextColor    string
	subOrigBold         bool
	subOrigBgColor      string
	subOrigBgOpacity    float64
	subOrigOutlineWidth float64
	subOrigOutlineColor string

	// APTV Ch. 13.1 L2442-2445 & Ch. 1.5 desktop playback & enhancement.
	playbackVolume          float64
	videoQualityEnhancement bool
	videoFrameInterpolation bool
	forceAVSync             bool

	// Tier-2 player controls (portable preferences).
	allowVolumeBoost bool   // 200% volume boost ceiling
	mouseWheelMode   string // "volume" / "channel" / "disabled"
	loopMode         string // "off" / "single" / "list"

	// APTV Ch. 13.1 global proxy selection, translation provider overrides & UX flags.
	selectProxyID             string // saved model.UserProxy ID used as the global proxy
	subDeepLCustom            bool
	subMTranCustom            bool
	showBlankConfigTip        bool
	addConfigAdvancedExpanded bool
	themeColor                string

	// WebDAV 云同步 (APTV Tier-1 parity): credentials for the remote backup location.
	// These are device-local UI state: they are persisted under
	// store.WebDAVLocalSettingKey (see saveWebDAVLocalSettings) and deliberately never
	// enter ui_state_v1 or a backup payload, which is plaintext JSON.
	webdavEndpointURL string
	webdavUsername    string
	webdavPassword    string
	webdavRemotePath  string

	// 系统托盘 (Tier-2 Batch 2B)
	showTrayIcon   bool
	minimizeToTray bool
}

type persistedSettingsDTO struct {
	Appearance                string   `json:"appearance"`
	DefaultTab                string   `json:"defaultTab"`
	ShowChannelTab            *bool    `json:"showChannelTab,omitempty"`
	ShowFavoriteTab           bool     `json:"showFavoriteTab"`
	ShowConfigTab             bool     `json:"showConfigTab"`
	ShowSearchTab             bool     `json:"showSearchTab"`
	Language                  string   `json:"language"`
	DefaultPlayer             string   `json:"defaultPlayer"`
	PreferredDPI              string   `json:"preferredDPI"`
	DefaultAspect             string   `json:"defaultAspect"`
	AutoFitPlayerWindow       bool     `json:"autoFitPlayerWindow"`
	SubtitleSelection         string   `json:"subtitleSelection"`
	VideoEnhanceEnabled       bool     `json:"videoEnhanceEnabled"`
	VideoEnhanceKeep          bool     `json:"videoEnhanceKeep"`
	PlayTimeout               float64  `json:"playTimeout"`
	MiniBufferTime            float64  `json:"miniBufferTime"`
	SecondOpen                bool     `json:"secondOpen"`
	ClearVideoOnSwitch        bool     `json:"clearVideoOnSwitch"`
	AutoPlayNext              bool     `json:"autoPlayNext"`
	ShowChannelInfo           bool     `json:"showChannelInfo"`
	RecordPlaybackProgress    bool     `json:"recordPlaybackProgress"`
	ListStyle                 string   `json:"listStyle"`
	ShowGroup                 bool     `json:"showGroup"`
	ShowIPv6Icon              bool     `json:"showIPv6Icon"`
	ShowDelay                 bool     `json:"showDelay"`
	ShowResolution            bool     `json:"showResolution"`
	ShowPreview               bool     `json:"showPreview"`
	UseBuiltinLogo            bool     `json:"useBuiltinLogo"`
	ShowRecently              bool     `json:"showRecently"`
	RecentlyMax               float64  `json:"recentlyMax"`
	SwitchReversal            bool     `json:"switchReversal"`
	EnableEPG                 bool     `json:"enableEPG"`
	EPGDefaultURL             string   `json:"epgDefaultURL"`
	EPGBackupURL1             string   `json:"epgBackupURL1"`
	EPGBackupURL2             string   `json:"epgBackupURL2"`
	EPGBackupURL3             string   `json:"epgBackupURL3"`
	RefreshInterval           float64  `json:"refreshInterval"`
	HardwareDecode            bool     `json:"hardwareDecode"`
	AutoDeinterlace           bool     `json:"autoDeinterlace"`
	DeinterlaceDoubleRate     bool     `json:"deinterlaceDoubleRate"`
	CustomUserAgent           string   `json:"customUserAgent"`
	CustomHTTPHeaders         string   `json:"customHTTPHeaders"`
	PreviewConcurrency        float64  `json:"previewConcurrency"`
	PreviewTimeout            float64  `json:"previewTimeout"`
	UseSystemHTTPProxy        bool     `json:"useSystemHTTPProxy"`
	UseCustomProxy            bool     `json:"useCustomProxy"`
	CustomProxyType           string   `json:"customProxyType"`
	CustomProxyAddr           string   `json:"customProxyAddr"`
	HLSVariantPreselect       bool     `json:"hlsVariantPreselect"`
	RTSPRedirect              bool     `json:"rtspRedirect"`
	RTSPOverTCP               bool     `json:"rtspOverTCP"`
	OptimizeMulticast         bool     `json:"optimizeMulticast"`
	ASRModelName              string   `json:"asrModelName"`
	AutoRealtimeSubtitle      bool     `json:"autoRealtimeSubtitle"`
	EnableSubTranslation      bool     `json:"enableSubTranslation"`
	ValidateTranslation       bool     `json:"validateTranslation"`
	SubTargetLang             string   `json:"subTargetLang"`
	SubTranslationMode        string   `json:"subTranslationMode"`
	SubProvider               string   `json:"subProvider"`
	SubMainFontSize           float64  `json:"subMainFontSize"`
	SubOrigFontSize           float64  `json:"subOrigFontSize"`
	SubOutlineWidth           float64  `json:"subOutlineWidth"`
	SubTextColor              string   `json:"subTextColor,omitempty"`
	SubBgOpacity              *float64 `json:"subBgOpacity,omitempty"`
	SubLLMDisableThink        bool     `json:"subLLMDisableThink"`
	HomePodMode               bool     `json:"homePodMode"`
	FloatPlayer               bool     `json:"floatPlayer"`
	EnhancedSystemPlayer      *bool    `json:"enhancedSystemPlayer,omitempty"`
	LookBackReplacePLTV       bool     `json:"lookBackReplacePLTV"`
	CastUserAgent             string   `json:"castUserAgent"`
	SubMSKey                  string   `json:"subMSKey"`
	SubMSRegion               string   `json:"subMSRegion"`
	SubMSCustom               bool     `json:"subMSCustom"`
	SubGoogleKey              string   `json:"subGoogleKey"`
	SubGoogleCustom           bool     `json:"subGoogleCustom"`
	SubDeepLKey               string   `json:"subDeepLKey"`
	SubDeepLEndpoint          string   `json:"subDeepLEndpoint"`
	SubTencentID              string   `json:"subTencentID"`
	SubTencentKey             string   `json:"subTencentKey"`
	SubTencentRegion          string   `json:"subTencentRegion"`
	SubMTranURL               string   `json:"subMTranURL"`
	SubMTranKey               string   `json:"subMTranKey"`
	SubLLMBaseURL             string   `json:"subLLMBaseURL"`
	SubLLMKey                 string   `json:"subLLMKey"`
	SubLLMModel               string   `json:"subLLMModel"`
	SubLLMEnableCtx           bool     `json:"subLLMEnableCtx"`
	SubLLMMaxCtx              float64  `json:"subLLMMaxCtx"`
	SubBilingualSwap          bool     `json:"subBilingualSwap"`
	SubFloating               bool     `json:"subFloating"`
	PlayOnLaunch              bool     `json:"playOnLaunch,omitempty"`
	LaunchPlaySource          string   `json:"launchPlaySource,omitempty"`
	CheckUpdatesOnLaunch      bool     `json:"checkUpdatesOnLaunch,omitempty"`
	SplitLayoutMode           string   `json:"splitLayoutMode,omitempty"`
	SubDisplayMode            string   `json:"subDisplayMode,omitempty"`
	SubMainFontSizeFullscreen float64  `json:"subMainFontSizeFullscreen,omitempty"`
	SubOrigFontSizeFullscreen float64  `json:"subOrigFontSizeFullscreen,omitempty"`
	SubFloatCenterX           float64  `json:"subFloatCenterX,omitempty"`
	SubFloatCenterY           float64  `json:"subFloatCenterY,omitempty"`
	SubFloatFullCenterX       float64  `json:"subFloatFullCenterX,omitempty"`
	SubFloatFullCenterY       float64  `json:"subFloatFullCenterY,omitempty"`
	EnableSubPunctuation      *bool    `json:"enableSubPunctuation,omitempty"`
	SubMainBold               *bool    `json:"subMainBold,omitempty"`
	SubBgMode                 string   `json:"subBgMode,omitempty"`
	SubBgColor                string   `json:"subBgColor,omitempty"`
	SubOutlineColor           string   `json:"subOutlineColor,omitempty"`
	SubOrigTextColor          string   `json:"subOrigTextColor,omitempty"`
	SubOrigBold               bool     `json:"subOrigBold,omitempty"`
	SubOrigBgColor            string   `json:"subOrigBgColor,omitempty"`
	SubOrigBgOpacity          *float64 `json:"subOrigBgOpacity,omitempty"`
	SubOrigOutlineWidth       *float64 `json:"subOrigOutlineWidth,omitempty"`
	SubOrigOutlineColor       string   `json:"subOrigOutlineColor,omitempty"`
	PlaybackVolume            *float64 `json:"playbackVolume,omitempty"`
	VideoQualityEnhancement   bool     `json:"videoQualityEnhancement,omitempty"`
	VideoFrameInterpolation   bool     `json:"videoFrameInterpolation,omitempty"`
	ForceAVSync               bool     `json:"forceAVSync,omitempty"`
	AllowVolumeBoost          bool     `json:"allowVolumeBoost,omitempty"`
	MouseWheelMode            string   `json:"mouseWheelMode,omitempty"`
	LoopMode                  string   `json:"loopMode,omitempty"`
	SelectProxyID             string   `json:"selectProxyID,omitempty"`
	SubDeepLCustom            bool     `json:"subDeepLCustom,omitempty"`
	SubMTranCustom            bool     `json:"subMTranCustom,omitempty"`
	ShowBlankConfigTip        *bool    `json:"showBlankConfigTip,omitempty"`
	AddConfigAdvancedExpanded bool     `json:"addConfigAdvancedExpanded,omitempty"`
	ThemeColor                string   `json:"themeColor,omitempty"`
	ShowTrayIcon              *bool    `json:"showTrayIcon,omitempty"`
	MinimizeToTray            bool     `json:"minimizeToTray,omitempty"`
	SidebarWidth              float32  `json:"sidebarWidth"`
	SidebarCollapsed          bool     `json:"sidebarCollapsed"`
}

func sanitizeFloat64(v, fallback, minVal, maxVal float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fallback
	}
	if minVal != maxVal {
		if v < minVal {
			return minVal
		}
		if v > maxVal {
			return maxVal
		}
	}
	return v
}

func sanitizeFloat32(v, fallback, minVal, maxVal float32) float32 {
	if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
		return fallback
	}
	if minVal != maxVal {
		if v < minVal {
			return minVal
		}
		if v > maxVal {
			return maxVal
		}
	}
	return v
}

func sanitizeSettingsHexColor(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if len(s) == 0 || s[0] != '#' {
		return fallback
	}
	hex := s[1:]
	switch len(hex) {
	case 3, 4, 6, 8:
	default:
		return fallback
	}
	for i := 0; i < len(hex); i++ {
		c := hex[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return fallback
		}
	}
	return s
}

// sanitizeFloat64ZeroDefault treats an omitted (zero) DTO value as "use the
// factory default", while every explicit value is clamped to its legal range.
func sanitizeFloat64ZeroDefault(v, fallback, minVal, maxVal float64) float64 {
	if v == 0 {
		return sanitizeFloat64(fallback, fallback, minVal, maxVal)
	}
	return sanitizeFloat64(v, fallback, minVal, maxVal)
}

func sanitizeEnum(val, fallback string, allowed ...string) string {
	trimmed := strings.TrimSpace(val)
	for _, ok := range allowed {
		if trimmed == ok {
			return trimmed
		}
	}
	return fallback
}

// settingsDTOLanguageValues lists every APTV Ch. 13.1 UI language name and its
// BCP-47 code (plus legacy zh-CN/zh-TW aliases) accepted by the settings sanitizer.
var settingsDTOLanguageValues = []string{
	"跟随系统",
	"简体中文", "繁體中文", "繁體中文（香港）",
	"English", "日本語", "Deutsch", "Español", "Português", "Русский", "العربية", "ไทย", "Türkçe", "Tiếng Việt",
	"zh-Hans", "zh-Hant", "zh-HK", "zh-CN", "zh-TW",
	"en", "ja", "de", "es", "pt", "ru", "ar", "th", "tr", "vi",
}

// canonicalizeSettingLanguage sanitizes a persisted language value and maps
// legacy/BCP-47 tags (e.g. "en", "ar", "zh-CN") to the picker's canonical
// setting name so the Language picker always shows the active checkmark,
// while leaving "跟随系统" untouched.
func canonicalizeSettingLanguage(raw, fallback string) string {
	lang := sanitizeEnum(raw, fallback, settingsDTOLanguageValues...)
	if lang == i18n.FollowSystem {
		return lang
	}
	switch lang {
	case "zh-Hans", "zh-CN":
		return "简体中文"
	case "zh-Hant", "zh-TW":
		return "繁體中文"
	case "zh-HK":
		return "繁體中文（香港）"
	case "en":
		return "English"
	case "ja":
		return "日本語"
	case "de":
		return "Deutsch"
	case "es":
		return "Español"
	case "pt":
		return "Português"
	case "ru":
		return "Русский"
	case "ar":
		return "العربية"
	case "th":
		return "ไทย"
	case "tr":
		return "Türkçe"
	case "vi":
		return "Tiếng Việt"
	default:
		return lang
	}
}

// canonicalizePreferredDPI sanitizes a persisted quality preference and
// migrates legacy "high"/"low" values to their canonical picker labels.
func canonicalizePreferredDPI(raw, fallback string) string {
	dpi := sanitizeEnum(raw, fallback, "默认", "高清优先", "流畅优先", "high", "low")
	switch dpi {
	case "high":
		return "高清优先"
	case "low":
		return "流畅优先"
	default:
		return dpi
	}
}

// settingsDTOLaunchPlaySources lists the accepted APTV Ch. 13.1 startup auto-play sources.
var settingsDTOLaunchPlaySources = []string{"recently", "config", "favorite"}

func isDefaultTabVisible(tab string, showCh, showFav, showCfg, showSearch bool) bool {
	switch tab {
	case "频道":
		return showCh
	case "收藏":
		return showFav
	case "配置":
		return showCfg
	case "搜索":
		return showSearch
	default:
		return false
	}
}

func firstVisibleDefaultTab(showCh, showFav, showCfg, showSearch bool) string {
	switch {
	case showCh:
		return "频道"
	case showFav:
		return "收藏"
	case showCfg:
		return "配置"
	case showSearch:
		return "搜索"
	default:
		return "频道"
	}
}

type settingsFieldPair struct {
	dtoIdx int
	uiIdx  int
	dtoPtr bool
}

var (
	settingsFieldPairsOnce sync.Once
	settingsFieldPairs     []settingsFieldPair
)

func getSettingsFieldPairs() []settingsFieldPair {
	settingsFieldPairsOnce.Do(func() {
		dt := reflect.TypeFor[persistedSettingsDTO]()
		ut := reflect.TypeFor[uiSettings]()
		uiByLower := make(map[string]int, ut.NumField())
		for i := range ut.NumField() {
			uiByLower[strings.ToLower(ut.Field(i).Name)] = i
		}
		for i := range dt.NumField() {
			df := dt.Field(i)
			uiIdx, ok := uiByLower[strings.ToLower(df.Name)]
			if !ok {
				continue
			}
			settingsFieldPairs = append(settingsFieldPairs, settingsFieldPair{
				dtoIdx: i,
				uiIdx:  uiIdx,
				dtoPtr: df.Type.Kind() == reflect.Pointer,
			})
		}
	})
	return settingsFieldPairs
}

func (s uiSettings) toDTO(sideW float32, collapsed bool) persistedSettingsDTO {
	def := defaultUISettings()
	var d persistedSettingsDTO
	dv := reflect.ValueOf(&d).Elem()
	sv := reflect.ValueOf(&s).Elem()
	for _, p := range getSettingsFieldPairs() {
		df := dv.Field(p.dtoIdx)
		sf := sv.Field(p.uiIdx)
		sfVal := reflect.NewAt(sf.Type(), unsafe.Pointer(sf.UnsafeAddr())).Elem()
		if p.dtoPtr {
			ptr := reflect.New(sf.Type())
			ptr.Elem().Set(sfVal)
			df.Set(ptr)
		} else {
			df.Set(sfVal)
		}
	}
	d.PlayTimeout = sanitizeFloat64(s.playTimeout, def.playTimeout, 1, 99)
	d.MiniBufferTime = sanitizeFloat64(s.miniBufferTime, def.miniBufferTime, 0, 30)
	d.RecentlyMax = sanitizeFloat64(s.recentlyMax, def.recentlyMax, 1, 50)
	d.RefreshInterval = sanitizeFloat64(s.refreshInterval, def.refreshInterval, 30, 1440)
	d.PreviewConcurrency = sanitizeFloat64(s.previewConcurrency, def.previewConcurrency, -1, preview.MaxConcurrency)
	d.PreviewTimeout = sanitizeFloat64(s.previewTimeout, def.previewTimeout, 1, 99)
	d.SubMainFontSize = sanitizeFloat64(s.subMainFontSize, def.subMainFontSize, 10, 150)
	d.SubOrigFontSize = sanitizeFloat64(s.subOrigFontSize, def.subOrigFontSize, 10, 150)
	d.SubOutlineWidth = sanitizeFloat64(s.subOutlineWidth, def.subOutlineWidth, 0, 5)
	d.SubTextColor = sanitizeSettingsHexColor(s.subTextColor, def.subTextColor)
	*d.SubBgOpacity = sanitizeFloat64(s.subBgOpacity, def.subBgOpacity, 0, 1)
	d.SubLLMMaxCtx = sanitizeFloat64(s.subLLMMaxCtx, def.subLLMMaxCtx, 1, 20)
	d.LaunchPlaySource = sanitizeEnum(s.launchPlaySource, def.launchPlaySource, settingsDTOLaunchPlaySources...)
	d.SplitLayoutMode = sanitizeEnum(s.splitLayoutMode, def.splitLayoutMode, "grid2", "mainSub", "grid", "grid6", "grid9")
	d.SubDisplayMode = sanitizeEnum(s.subDisplayMode, def.subDisplayMode, "实时模式", "平滑模式", "稳定模式")
	d.SubMainFontSizeFullscreen = sanitizeFloat64(s.subMainFontSizeFullscreen, def.subMainFontSizeFullscreen, 10, 150)
	d.SubOrigFontSizeFullscreen = sanitizeFloat64(s.subOrigFontSizeFullscreen, def.subOrigFontSizeFullscreen, 10, 150)
	d.SubFloatCenterX = sanitizeFloat64(s.subFloatCenterX, def.subFloatCenterX, 0.1, 0.9)
	d.SubFloatCenterY = sanitizeFloat64(s.subFloatCenterY, def.subFloatCenterY, 0.1, 0.95)
	d.SubFloatFullCenterX = sanitizeFloat64(s.subFloatFullCenterX, def.subFloatFullCenterX, 0.1, 0.9)
	d.SubFloatFullCenterY = sanitizeFloat64(s.subFloatFullCenterY, def.subFloatFullCenterY, 0.1, 0.95)
	d.SubBgMode = sanitizeEnum(s.subBgMode, def.subBgMode, "transparent", "color", "blur")
	d.SubBgColor = sanitizeSettingsHexColor(s.subBgColor, def.subBgColor)
	d.SubOutlineColor = sanitizeSettingsHexColor(s.subOutlineColor, def.subOutlineColor)
	d.SubOrigTextColor = sanitizeSettingsHexColor(s.subOrigTextColor, def.subOrigTextColor)
	d.SubOrigBgColor = sanitizeSettingsHexColor(s.subOrigBgColor, def.subOrigBgColor)
	*d.SubOrigBgOpacity = sanitizeFloat64(s.subOrigBgOpacity, def.subOrigBgOpacity, 0, 1)
	*d.SubOrigOutlineWidth = sanitizeFloat64(s.subOrigOutlineWidth, def.subOrigOutlineWidth, 0, 5)
	d.SubOrigOutlineColor = sanitizeSettingsHexColor(s.subOrigOutlineColor, def.subOrigOutlineColor)
	*d.PlaybackVolume = clampPlaybackVolume(s.playbackVolume, s.allowVolumeBoost)
	d.MouseWheelMode = sanitizeEnum(s.mouseWheelMode, def.mouseWheelMode, "volume", "channel", "disabled")
	d.LoopMode = sanitizeEnum(s.loopMode, def.loopMode, "off", "single", "list")
	d.SelectProxyID = strings.TrimSpace(s.selectProxyID)
	d.ThemeColor = strings.TrimSpace(s.themeColor)
	d.SidebarWidth = sanitizeFloat32(sideW, minInitSidebarW, minSidebarWidth, maxSidebarWidth)
	d.SidebarCollapsed = collapsed
	return d
}

func (d persistedSettingsDTO) toSettings() uiSettings {
	def := defaultUISettings()
	s := def
	dv := reflect.ValueOf(&d).Elem()
	sv := reflect.ValueOf(&s).Elem()
	for _, p := range getSettingsFieldPairs() {
		df := dv.Field(p.dtoIdx)
		sf := sv.Field(p.uiIdx)
		sfVal := reflect.NewAt(sf.Type(), unsafe.Pointer(sf.UnsafeAddr())).Elem()
		if p.dtoPtr {
			if !df.IsNil() {
				sfVal.Set(df.Elem())
			}
		} else {
			sfVal.Set(df)
		}
	}
	if !s.showChannelTab && !s.showFavoriteTab && !s.showConfigTab && !s.showSearchTab {
		s.showChannelTab = true
	}
	s.defaultTab = sanitizeEnum(d.DefaultTab, def.defaultTab, "频道", "收藏", "配置", "搜索")
	if !isDefaultTabVisible(s.defaultTab, s.showChannelTab, s.showFavoriteTab, s.showConfigTab, s.showSearchTab) {
		s.defaultTab = firstVisibleDefaultTab(s.showChannelTab, s.showFavoriteTab, s.showConfigTab, s.showSearchTab)
	}
	allowedSubTargetLangs := append(slices.Clone(subtitleTargetLanguageOptions), "繁體中文")
	s.appearance = sanitizeEnum(d.Appearance, def.appearance, "跟随系统", "浅色", "深色")
	s.language = canonicalizeSettingLanguage(d.Language, def.language)
	s.defaultPlayer = sanitizeEnum(d.DefaultPlayer, def.defaultPlayer, "自动 1", "自动 2", "增强播放器", "系统播放器", "IINA")
	s.preferredDPI = canonicalizePreferredDPI(d.PreferredDPI, def.preferredDPI)
	s.defaultAspect = sanitizeEnum(d.DefaultAspect, def.defaultAspect, "自动", "16:9", "铺满", "4:3")
	s.subtitleSelection = sanitizeEnum(d.SubtitleSelection, def.subtitleSelection, "自动", "关闭")
	s.playTimeout = sanitizeFloat64(d.PlayTimeout, def.playTimeout, 1, 99)
	s.miniBufferTime = sanitizeFloat64(d.MiniBufferTime, def.miniBufferTime, 0, 30)
	s.listStyle = sanitizeEnum(d.ListStyle, def.listStyle, "宫格", "单列表", "列表", "简洁")
	s.recentlyMax = sanitizeFloat64(d.RecentlyMax, def.recentlyMax, 1, 50)
	s.refreshInterval = sanitizeFloat64(d.RefreshInterval, def.refreshInterval, 30, 1440)
	s.previewConcurrency = sanitizeFloat64(d.PreviewConcurrency, def.previewConcurrency, -1, preview.MaxConcurrency)
	s.previewTimeout = sanitizeFloat64(d.PreviewTimeout, def.previewTimeout, 1, 99)
	s.customProxyType = sanitizeEnum(strings.ToUpper(strings.TrimSpace(d.CustomProxyType)), def.customProxyType, "HTTP", "HTTPS", "SOCKS5", "SOCKS5H")
	s.asrModelName = sanitizeEnum(d.ASRModelName, def.asrModelName, "", "未选择", "中文流式", "英语流式", "粤语", "日语", "韩语", "西班牙语", "德语", "法语")
	s.subTargetLang = sanitizeEnum(d.SubTargetLang, def.subTargetLang, allowedSubTargetLangs...)
	s.subTranslationMode = sanitizeEnum(d.SubTranslationMode, def.subTranslationMode, "双语", "仅译文")
	s.subProvider = sanitizeEnum(d.SubProvider, def.subProvider, "免费翻译（Edge 通道）", "微软", "谷歌", "DeepL", "腾讯", "MTranServer", "LLM")
	s.subMainFontSize = sanitizeFloat64(d.SubMainFontSize, def.subMainFontSize, 10, 150)
	s.subOrigFontSize = sanitizeFloat64(d.SubOrigFontSize, def.subOrigFontSize, 10, 150)
	s.subOutlineWidth = sanitizeFloat64(d.SubOutlineWidth, def.subOutlineWidth, 0, 5)
	s.subTextColor = sanitizeSettingsHexColor(d.SubTextColor, def.subTextColor)
	if d.SubBgOpacity != nil {
		s.subBgOpacity = sanitizeFloat64(*d.SubBgOpacity, def.subBgOpacity, 0, 1)
	}
	s.subLLMMaxCtx = sanitizeFloat64(d.SubLLMMaxCtx, def.subLLMMaxCtx, 1, 20)
	s.launchPlaySource = sanitizeEnum(d.LaunchPlaySource, def.launchPlaySource, settingsDTOLaunchPlaySources...)
	s.splitLayoutMode = sanitizeEnum(d.SplitLayoutMode, def.splitLayoutMode, "grid2", "mainSub", "grid", "grid6", "grid9")
	s.subDisplayMode = sanitizeEnum(d.SubDisplayMode, def.subDisplayMode, "实时模式", "平滑模式", "稳定模式")
	s.subMainFontSizeFullscreen = sanitizeFloat64ZeroDefault(d.SubMainFontSizeFullscreen, def.subMainFontSizeFullscreen, 10, 150)
	s.subOrigFontSizeFullscreen = sanitizeFloat64ZeroDefault(d.SubOrigFontSizeFullscreen, def.subOrigFontSizeFullscreen, 10, 150)
	s.subFloatCenterX = sanitizeFloat64ZeroDefault(d.SubFloatCenterX, def.subFloatCenterX, 0.1, 0.9)
	s.subFloatCenterY = sanitizeFloat64ZeroDefault(d.SubFloatCenterY, def.subFloatCenterY, 0.1, 0.95)
	s.subFloatFullCenterX = sanitizeFloat64ZeroDefault(d.SubFloatFullCenterX, def.subFloatFullCenterX, 0.1, 0.9)
	s.subFloatFullCenterY = sanitizeFloat64ZeroDefault(d.SubFloatFullCenterY, def.subFloatFullCenterY, 0.1, 0.95)
	s.subBgMode = sanitizeEnum(d.SubBgMode, def.subBgMode, "transparent", "color", "blur")
	s.subBgColor = sanitizeSettingsHexColor(d.SubBgColor, def.subBgColor)
	s.subOutlineColor = sanitizeSettingsHexColor(d.SubOutlineColor, def.subOutlineColor)
	s.subOrigTextColor = sanitizeSettingsHexColor(d.SubOrigTextColor, def.subOrigTextColor)
	s.subOrigBgColor = sanitizeSettingsHexColor(d.SubOrigBgColor, def.subOrigBgColor)
	if d.SubOrigBgOpacity != nil {
		s.subOrigBgOpacity = sanitizeFloat64(*d.SubOrigBgOpacity, def.subOrigBgOpacity, 0, 1)
	}
	if d.SubOrigOutlineWidth != nil {
		s.subOrigOutlineWidth = sanitizeFloat64(*d.SubOrigOutlineWidth, def.subOrigOutlineWidth, 0, 5)
	}
	s.subOrigOutlineColor = sanitizeSettingsHexColor(d.SubOrigOutlineColor, def.subOrigOutlineColor)
	if d.PlaybackVolume != nil {
		maxVol := 1.0
		if d.AllowVolumeBoost {
			maxVol = playerVolumeBoostMax
		}
		s.playbackVolume = sanitizeFloat64(*d.PlaybackVolume, def.playbackVolume, 0, maxVol)
	}
	s.mouseWheelMode = sanitizeEnum(d.MouseWheelMode, def.mouseWheelMode, "volume", "channel", "disabled")
	s.loopMode = sanitizeEnum(d.LoopMode, def.loopMode, "off", "single", "list")
	s.selectProxyID = strings.TrimSpace(d.SelectProxyID)
	s.themeColor = strings.TrimSpace(d.ThemeColor)
	s.minimizeToTray = s.showTrayIcon && d.MinimizeToTray
	if s.webdavRemotePath == "" {
		s.webdavRemotePath = store.DefaultWebDAVRemotePath
	}
	migrateLegacyDefaultEPGURLs(&s)
	return s
}

const (
	defaultEPGPrimaryURL = "https://epg.112114.xyz/"
	defaultEPGBackup1URL = "https://epg.112114.xyz/pp.xml.gz"
	defaultEPGBackup2URL = "https://epg.v1.mk/fy.xml"
)

// migrateLegacyDefaultEPGURLs upgrades persisted settings that still carry the
// legacy APTV-only default EPG endpoints (which return HTTP 403 from Cloudflare
// WAF for third-party clients) to open public EPG endpoints, without touching
// user-customized or intentionally cleared EPG URLs.
func migrateLegacyDefaultEPGURLs(s *uiSettings) bool {
	if s == nil {
		return false
	}
	changed := false
	defNorm := strings.TrimRight(strings.ToLower(strings.TrimSpace(s.epgDefaultURL)), "/")
	if defNorm == "https://epg.aptv.app" {
		s.epgDefaultURL = defaultEPGPrimaryURL
		changed = true
	}
	b1Norm := strings.ToLower(strings.TrimSpace(s.epgBackupURL1))
	if b1Norm == "https://epg.aptv.app/pp.xml.gz" {
		s.epgBackupURL1 = defaultEPGBackup1URL
		changed = true
	}
	if changed && strings.TrimSpace(s.epgBackupURL2) == "" {
		s.epgBackupURL2 = defaultEPGBackup2URL
	}
	return changed
}

func defaultUISettings() uiSettings {
	return uiSettings{
		appearance:             "跟随系统",
		defaultTab:             "频道",
		showChannelTab:         true,
		showFavoriteTab:        true,
		showConfigTab:          true,
		showSearchTab:          true,
		language:               "跟随系统",
		defaultPlayer:          "自动 1",
		preferredDPI:           "默认",
		defaultAspect:          "自动",
		autoFitPlayerWindow:    false,
		subtitleSelection:      "自动",
		videoEnhanceEnabled:    true,
		videoEnhanceKeep:       false,
		playTimeout:            5,
		miniBufferTime:         3,
		secondOpen:             true,
		clearVideoOnSwitch:     false,
		autoPlayNext:           false,
		showChannelInfo:        true,
		recordPlaybackProgress: true,
		listStyle:              "宫格",
		showGroup:              true,
		showIPv6Icon:           true,
		showDelay:              true,
		showResolution:         false,
		showPreview:            true,
		useBuiltinLogo:         true,
		showRecently:           false,
		recentlyMax:            10,
		switchReversal:         false,
		enableEPG:              true,
		epgDefaultURL:          defaultEPGPrimaryURL,
		epgBackupURL1:          defaultEPGBackup1URL,
		epgBackupURL2:          defaultEPGBackup2URL,
		epgBackupURL3:          "",
		refreshInterval:        480,
		hardwareDecode:         true,
		autoDeinterlace:        false,
		deinterlaceDoubleRate:  false,
		customUserAgent:        defaultPlatformUserAgent(),
		customHTTPHeaders:      "",
		previewConcurrency:     2,
		previewTimeout:         5,
		useSystemHTTPProxy:     true,
		useCustomProxy:         false,
		customProxyType:        "SOCKS5",
		customProxyAddr:        "",
		hlsVariantPreselect:    false,
		rtspRedirect:           false,
		rtspOverTCP:            false,
		optimizeMulticast:      false,
		asrModelName:           "未选择",
		autoRealtimeSubtitle:   false,
		enableSubTranslation:   false,
		validateTranslation:    true,
		subTargetLang:          "简体中文",
		subTranslationMode:     "双语",
		subProvider:            "免费翻译（Edge 通道）",
		subMainFontSize:        24,
		subOrigFontSize:        18,
		subOutlineWidth:        1,
		subTextColor:           "#FFFFFF",
		subBgOpacity:           1.0,
		subLLMDisableThink:     true,
		enhancedSystemPlayer:   false,
		castUserAgent:          defaultCastUserAgent,
		subMSRegion:            "global",
		subTencentRegion:       "ap-guangzhou",
		subLLMEnableCtx:        false,
		subLLMMaxCtx:           5,

		// APTV Ch. 13.1 启动 / 分屏 / 字幕显示 factory defaults.
		playOnLaunch:              false,
		launchPlaySource:          "recently",
		checkUpdatesOnLaunch:      false,
		splitLayoutMode:           "mainSub",
		subDisplayMode:            "平滑模式",
		subMainFontSizeFullscreen: 40,
		subOrigFontSizeFullscreen: 30,
		subFloatCenterX:           0.5,
		subFloatCenterY:           0.85,
		subFloatFullCenterX:       0.5,
		subFloatFullCenterY:       0.88,
		enableSubPunctuation:      true,

		// APTV Ch. 13.1 L2529-2543 & Ch. 8.5.2 dual-track subtitle style defaults.
		subMainBold:         true,
		subBgMode:           "color",
		subBgColor:          "",
		subOutlineColor:     "",
		subOrigTextColor:    "",
		subOrigBold:         false,
		subOrigBgColor:      "",
		subOrigBgOpacity:    1.0,
		subOrigOutlineWidth: 0.5,
		subOrigOutlineColor: "",

		// APTV Ch. 13.1 L2442-2445 & Ch. 1.5 desktop playback & enhancement defaults.
		playbackVolume:          1.0,
		videoQualityEnhancement: false,
		videoFrameInterpolation: false,
		forceAVSync:             false,
		allowVolumeBoost:        false,
		mouseWheelMode:          "volume",
		loopMode:                "off",

		// APTV Ch. 13.1 proxy, translation & UX flag defaults.
		selectProxyID:             "",
		subDeepLCustom:            false,
		subMTranCustom:            false,
		showBlankConfigTip:        true,
		addConfigAdvancedExpanded: false,
		themeColor:                "",
		showTrayIcon:              defaultShowTrayIcon(),
		minimizeToTray:            false,

		// WebDAV 云同步 defaults.
		webdavEndpointURL: "",
		webdavUsername:    "",
		webdavPassword:    "",
		webdavRemotePath:  store.DefaultWebDAVRemotePath,
	}
}

const (
	maxGlobalSearchHistory           = 10
	maxGlobalSearchHistoryQueryRunes = 120
	maxGlobalSearchHistoryQueryBytes = 480
)

func sanitizeSearchHistoryQuery(raw string) string {
	var b strings.Builder
	b.Grow(min(len(raw), maxGlobalSearchHistoryQueryBytes))
	runes := 0
	for _, r := range strings.TrimSpace(raw) {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		if runes >= maxGlobalSearchHistoryQueryRunes {
			break
		}
		if b.Len()+len(string(r)) > maxGlobalSearchHistoryQueryBytes {
			break
		}
		b.WriteRune(r)
		runes++
	}
	return strings.TrimSpace(b.String())
}

func normalizeSearchHistorySlice(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(raw), maxGlobalSearchHistory))
	seen := make(map[string]bool, min(len(raw), maxGlobalSearchHistory))
	for _, item := range raw {
		q := sanitizeSearchHistoryQuery(item)
		if q == "" {
			continue
		}
		key := strings.ToLower(q)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, q)
		if len(out) >= maxGlobalSearchHistory {
			break
		}
	}
	return out
}

func parseSearchHistory(encoded string) []string {
	if strings.TrimSpace(encoded) == "" {
		return nil
	}
	var raw []string
	if err := json.Unmarshal([]byte(encoded), &raw); err != nil {
		return nil
	}
	return normalizeSearchHistorySlice(raw)
}

func encodeSearchHistory(items []string) string {
	clean := normalizeSearchHistorySlice(items)
	if len(clean) == 0 {
		return ""
	}
	data, err := json.Marshal(clean)
	if err != nil {
		return ""
	}
	return string(data)
}

func recordSearchHistory(items []string, query string) []string {
	q := sanitizeSearchHistoryQuery(query)
	if q == "" {
		return normalizeSearchHistorySlice(items)
	}
	qKey := strings.ToLower(q)
	out := make([]string, 0, min(len(items)+1, maxGlobalSearchHistory))
	out = append(out, q)
	seen := map[string]bool{qKey: true}
	for _, item := range items {
		clean := sanitizeSearchHistoryQuery(item)
		if clean == "" {
			continue
		}
		key := strings.ToLower(clean)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, clean)
		if len(out) >= maxGlobalSearchHistory {
			break
		}
	}
	return out
}

func removeSearchHistoryItem(items []string, query string) []string {
	target := strings.ToLower(sanitizeSearchHistoryQuery(query))
	if target == "" || len(items) == 0 {
		return normalizeSearchHistorySlice(items)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		clean := sanitizeSearchHistoryQuery(item)
		if clean == "" || strings.ToLower(clean) == target {
			continue
		}
		out = append(out, clean)
	}
	return out
}

func (a *app) globalSearchHistory() []string {
	return a.pagesExtra().searchHistoryItems
}

func (a *app) recordGlobalSearchHistory(query string) {
	a.setGlobalSearchHistory(recordSearchHistory(a.globalSearchHistory(), query))
}

func (a *app) removeGlobalSearchHistory(query string) {
	a.setGlobalSearchHistory(removeSearchHistoryItem(a.globalSearchHistory(), query))
}

func (a *app) clearGlobalSearchHistory() {
	a.setGlobalSearchHistory(nil)
}

func (a *app) setGlobalSearchHistory(items []string) {
	extra := a.pagesExtra()
	if slices.Equal(extra.searchHistoryItems, items) {
		return
	}
	extra.searchHistoryItems = items
	if a.store != nil {
		snapshot := encodeSearchHistory(items)
		a.runSerializedStoreMutation(func(st *store.Store) func() {
			if err := st.SetSearchHistory(snapshot); err != nil {
				log.Printf("kankan: 保存搜索历史失败: %v", err)
			}
			return nil
		})
	}
}

type quickPlayRecord struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	URL          string    `json:"url"`
	UA           string    `json:"ua,omitempty"`
	Referer      string    `json:"referer,omitempty"`
	Headers      string    `json:"headers,omitempty"`
	HTTPProxy    string    `json:"httpProxy,omitempty"`
	SOCKS5Proxy  string    `json:"socks5Proxy,omitempty"`
	Fingerprint  string    `json:"fingerprint,omitempty"`
	LastPlayedAt time.Time `json:"lastPlayedAt,omitempty"`
}

// normalizeQuickPlayURL lowercases the scheme and host, drops default ports and
// fragments, and sorts the query, so cosmetic URL variants dedupe to one record.
func normalizeQuickPlayURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return raw
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Host)
	if h, p, splitErr := net.SplitHostPort(host); splitErr == nil {
		if (scheme == "http" && p == "80") || (scheme == "https" && p == "443") {
			if strings.Contains(h, ":") {
				h = "[" + h + "]"
			}
			host = h
		}
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	var b strings.Builder
	b.WriteString(scheme)
	b.WriteString("://")
	if u.User != nil {
		b.WriteString(u.User.String())
		b.WriteByte('@')
	}
	b.WriteString(host)
	b.WriteString(path)
	query, queryErr := url.ParseQuery(u.RawQuery)
	enc := query.Encode()
	if queryErr != nil {
		// Preserve query syntax that net/url cannot decode, including literal semicolons.
		enc = u.RawQuery
	}
	if enc != "" {
		b.WriteString("?")
		b.WriteString(enc)
	}
	return b.String()
}

// Derive the fingerprint from the current request fields. Older persisted
// fingerprints omit the User-Agent, Referer and URL user info.
func (r quickPlayRecord) fingerprint() string {
	return strings.Join([]string{
		normalizeQuickPlayURL(r.URL),
		strings.TrimSpace(r.UA),
		strings.TrimSpace(r.Referer),
		strings.TrimSpace(r.Headers),
		strings.TrimSpace(r.HTTPProxy),
		strings.TrimSpace(r.SOCKS5Proxy),
	}, "\x00")
}

func (r quickPlayRecord) dedupeKey() string {
	return r.fingerprint()
}

type localVideoRecord struct {
	Name                 string  `json:"name"`
	Path                 string  `json:"path"`
	FileSizeBytes        int64   `json:"fileSizeBytes,omitempty"`
	LastPlaybackPosition float64 `json:"lastPlaybackPosition,omitempty"`
}

type playerUIState struct {
	configID          string
	channel           model.Channel
	playlist          []model.Channel
	playlistConfigIDs []string
	playlistIdx       int
	activeRoute       int
	playing           bool
	muted             bool
	volume            float64
	seekPos           float64
	aspectIdx         int
	rateIdx           int
	pinned            bool
	fullScreen        bool
	miniMode          bool
	drawerOpen        bool
	drawerTab         int // 0=信息 1=节目单 2=备选线路 3=频道列表
	channelFilter     string
	audioOffsetM      int
	subtitleMode      int // 0=关闭 1=自动 2=实时字幕 3=双语翻译
	subOffsetMs       int // 字幕延迟偏移（ms），范围 [-30000, +30000]
	qualityEnhance    bool
	frameInterp       bool
	dlnaModalOpen     bool
	statusHint        string

	// Session-local picture controls. Reset to neutral on every channel switch
	// and on close, so one rotated camera stream never leaks into the next
	// channel. They are deliberately absent from ui_state_v1.
	videoTransform player.VideoTransform
	videoColor     player.VideoColor

	// Active native video, fusion audio, & relay playback runtime.
	video                *ui.VideoPlayer
	videoReqID           uint64
	videoAttachedURL     string
	activeProbeURL       string
	fusionAudioVideo     *ui.VideoPlayer
	fusionAudioMounted   bool
	fusionEngine         *player.FusionSyncEngine
	relaySess            *player.Session
	fusionAudioRelaySess *player.Session

	// Native in-process backend (appleplayer / libmpv). nil means the
	// RelayServer + ui/video pipeline; every existing path must keep working.
	// nativeSurf is created lazily by newNativePlayerSurface and deliberately
	// kept alive across channel switches: only a full player-window close or
	// app shutdown closes it.
	nativeSurf               nativePlayerSurface
	nativeUnsub              io.Closer // OnUpdate subscription, closed before Stop
	nativeActive             bool      // nativeSurf is playing the current load
	nativeFallbackToRelay    bool      // this load failed on native; stay on relay
	nativeAirPlayRect        ui.Rect   // measured pw-cast anchor for the AirPlay picker
	loadReqID                uint64
	loadCancel               context.CancelFunc
	sessionActive            bool
	isDLNAReceived           bool
	skipPlaybackProgress     bool // Remains set for received media after the receiver stops.
	dlnaMediaGen             uint64
	dlnaCommandSeq           uint64
	savedOrdinaryVolume      float64
	savedOrdinaryMuted       bool
	hasSavedOrdinaryAudio    bool
	loading                  bool
	loadErr                  string
	failoverHandled          bool
	triedEnhancedFallback    bool
	triedSystemFallback      bool
	triedCompatTranscode     bool
	compatTranscodeExhausted bool
	loadStartedAt            time.Time
	videoAttachedAt          time.Time
	videoStartPos            time.Duration
	connectLatencyMs         int64
	volumePopoverOpen        bool
	controlsHidden           bool
	autoNextHops             int
	isLocalFile              bool
	trustedLocalFile         bool
	localPath                string
	knownDuration            time.Duration // Latest positive duration for the current playback source.
	resumeSec                float64
	appliedResume            bool
	lastSavedProgAt          time.Time
	pendingSeek              *playbackSeek
	audioTrackIdx            int
	audioTrackExplicit       bool
	// audioTrackRestored marks a per-channel saved preference loaded on a
	// primary live route. Unlike an in-session explicit selection, the native
	// engines can apply it live once they publish their track list, so it must
	// not pin playback to the FFmpeg relay.
	audioTrackRestored bool
	// audioTrackDesiredIdx is the restored or explicitly selected ordinal
	// itself, kept apart from the active audioTrackIdx. An engine that publishes
	// fewer tracks falls back in memory (the menus keep showing the track
	// actually playing), but the saved ordinal survives so a later snapshot or
	// handed-over engine that does publish it can still target it (Codex Lane 5
	// #1 / 6.2 #4). A negative value means "no target".
	audioTrackDesiredIdx int
	// audioTrackDesiredSet arms audioTrackDesiredIdx. It keeps the zero value of
	// a raw playerUIState from being mistaken for a saved ordinal-0 target by
	// callers that never selected or restored a track.
	audioTrackDesiredSet bool
	subTrackIdx          int

	// Stream probe telemetry & fusion calibration.
	metrics     *player.StreamMetrics
	probeCancel context.CancelFunc

	// Latest telemetry pushed by the in-process native backend. UI-thread only.
	nativeSnap player.BackendSnapshot

	// Catchup lookback state.
	lookback *player.LookBackSession

	// EPG lookup state.
	epgResult      *epg.LookupResult
	epgLoading     bool
	epgReqID       uint64
	epgDiagOpen    bool
	epgSelectedDay string
	epgCancel      context.CancelFunc

	// DLNA casting modal state.
	dlnaDevices             []dlna.Device
	dlnaScanning            bool
	dlnaScanReqID           uint64
	dlnaCastReqID           uint64
	dlnaCastCancel          context.CancelFunc
	dlnaCmdCtx              context.Context
	dlnaCmdCancel           context.CancelFunc
	dlnaScanErr             string
	dlnaEnhanced            bool
	dlnaStatus              dlna.CastStatus
	dlnaVolume              float64
	dlnaMuted               bool
	dlnaSeekPos             float64
	dlnaScanCancel          context.CancelFunc
	dlnaVolInFlight         bool
	dlnaVolHasPending       bool
	dlnaVolPending          int
	dlnaVolGen              uint64
	dlnaSeekInFlight        bool
	dlnaSeekHasPending      bool
	dlnaSeekPending         time.Duration
	dlnaSeekGen             uint64
	dlnaSeekTrackRev        uint64
	dlnaSeekPendingTrackRev uint64
	dlnaMuteInFlight        bool
	dlnaMuteHasPending      bool
	dlnaMutePending         bool
	dlnaMuteGen             uint64
	dlnaMuteConfirmed       bool
	dlnaActiveCtrlID        uint64

	// Live & embedded subtitle state.
	subGen           uint64
	subTransGen      uint64
	subCues          []subtitle.Cue
	subFromEmbedded  bool
	subLiveLines     []subtitle.LiveSubtitleLine
	subStatus        string
	sidecarImportSeq uint64
	sidecarCancel    context.CancelFunc
	subEmbedCancel   context.CancelFunc
	subASRCancel     context.CancelFunc
	subSession       *subtitle.LiveASRSession
	subSessionFinite bool
	lastCueAttempt   subtitle.Cue
	lastCueTriedAt   time.Time
}

type app struct {
	signals               appSignals
	dispatchUIFn          func(uiChange, func())
	dispatchUIQuietFn     func(func() uiChange)
	shortcutEpoch         uint64
	browserCreatingConfig bool
	browserPendingAdds    []model.Channel
	browserStoreQueue     browserStoreQueue
	store                 *store.Store
	storeWriteMu          sync.Mutex
	storeWriteClosed      bool
	storeWriteWG          sync.WaitGroup
	storeSerialMu         sync.Mutex
	storeSerialTail       chan struct{}
	storeRestoreMu        sync.RWMutex
	uiStoreBarrierDepth   int // UI thread only, including barrier release
	storeEpoch            atomic.Uint64
	// storeRestorePending marks the window between a restore's SQLite commit
	// (worker goroutine) and the UI-thread reload that applies it. UI-thread
	// writers must not copy the pre-restore in-memory state into the new
	// snapshot, and refresh admission must wait for the reload.
	storeRestorePending  atomic.Bool
	testBeforeStoreWrite func()
	// shutdownStoreWriteTimeout overrides shutdownStoreWriteWait for tests; zero
	// means the package default.
	shutdownStoreWriteTimeout time.Duration
	// shutdownTaskWG tracks bounded shutdown teardown tasks and long-lived
	// workers (LAN upload server close, DLNA receiver/controller, relays,
	// ASR/scan/preview cleanup) so app.shutdown joins their real completion
	// instead of leaving fire-and-forget goroutines or fixed grace sleeps.
	shutdownTaskMu      sync.Mutex
	shutdownTasksSealed bool
	shutdownTaskWG      sync.WaitGroup
	shutdownTaskTimeout time.Duration // zero uses shutdownAsyncTimeout
	shutdownCleanupMu   sync.Mutex
	shutdownCleanupFns  []func(context.Context)
	thumbCacheDir       string
	httpClient          *http.Client
	managedHTTPClient   *http.Client
	managedProxyCfg     source.ProxyConfig
	// detachedSnapshot marks the copy returned by exportRequestSnapshot: a
	// background export may build its own clients but must never repoint the
	// process-global image client or close the live app's pooled connections.
	detachedSnapshot bool
	detachedClients  []*http.Client
	// Per-proxy clients are pooled so repeated per-channel construction reuses one
	// *http.Transport (and its keep-alive pool) instead of leaking a transport per call.
	proxyClientsMu     sync.Mutex
	proxyClients       map[source.ProxyConfig]*pooledProxyClient
	proxyClientsClock  uint64
	proxyClientsClosed bool
	appCtx             context.Context
	appCancel          context.CancelFunc

	backupBusy               bool
	webdavTestBusy           bool // Settings "测试连接" probe; upload/download reuse backupBusy
	backupReplaceConfirmOpen bool
	// WebDAV sync configuration is device-local: it is persisted under
	// store.WebDAVLocalSettingKey by a dedicated debounce, never inside ui_state_v1 or a
	// backup payload. webdavLocalMu guards only the timer/generation, never SQLite I/O.
	webdavLocalMu      sync.Mutex
	webdavLocalTimer   *time.Timer
	webdavLocalGen     uint64
	webdavLocalWriteMu sync.Mutex
	// settingsOpsCtx scopes in-flight Settings probes and WebDAV sync work to the Settings
	// window lifecycle, so closing Settings cancels a pull before it can commit a restore.
	settingsOpsCtxMu  sync.Mutex
	settingsOpsCtx    context.Context
	settingsOpsCancel context.CancelFunc
	// Selective backup/restore scope. backupScopeSel zero value is treated as
	// "all sections" until the user opens the scope sheet.
	backupScopeOpen        bool
	backupScopeAction      string // "export" or "restore"
	backupScopeSel         store.BackupSelection
	backupScopeCounts      store.BackupRestoreSummary
	backupScopeHasCounts   bool
	backupScopePendingPath   string
	backupScopePendingMode   store.BackupRestoreMode
	backupScopePendingSHA256 [32]byte
	backupScopeHasSHA256     bool
	// Online GitHub Releases update check state (Settings → About).
	updateCheckBusy             bool
	updateCheckGen              uint64
	updateCheckCancel           context.CancelFunc
	updateCheckResult           *updater.Result
	updateCheckErr              string
	updateCheckLastAt           time.Time
	updateCheckEndpoint         string // test-only loopback override; empty uses updater.DefaultEndpoint
	startupUpdateCheckScheduled bool
	startupUpdateTimer          *time.Timer
	// aptv:// share-link modal and incoming play confirmation.
	shareLinkOpen           bool
	shareLinkCfg            *model.Config
	shareLinkChannel        model.Channel
	shareLinkURL            string
	shareLinkErr            string
	shareLinkReport         model.ShareDeepLinkReport
	shareLinkSecretCapable  bool
	shareIncludeSecrets     bool
	deepLinkPlayConfirmOpen bool
	deepLinkPlayPending     *pendingDeepLinkPlay
	proxyTestGen            map[string]uint64
	proxyTesting            map[string]bool
	subTestGen              uint64
	asrDeleteConfirmOpen    bool
	asrDeleteConfirmSpec    subtitle.ASRModelSpec
	asrDeleteConfirmName    string
	autoRefreshLastErrAt    map[string]time.Time

	// Main window navigation: "home" / "favorites" / "configs" / "search"
	activeTab            string
	sidebarSel           string
	activeConfigID       string
	selectedFilter       string
	searchQuery          string // channel page search
	favSearchQuery       string // favorites page search
	favGroupFilter       string // favorites page group filter ("" = all, favGroupUngroupedFilter = ungrouped)
	favGroupModalOpen    bool
	favGroupModalKey     string
	favGroupModalName    string
	favGroupModalVal     string
	favGroupModalErr     string
	favGroupModalSnap    model.Favorite
	favGroupModalHasSnap bool
	cfgSearchQuery       string // configs page search
	globalSearchQuery    string // 聚合搜索 page search
	// mainPop is the mounted main window's toolbar popover state, kept here so
	// bindings can follow it without asking MyGo for the current window.
	mainPop                *mainPopoverPair
	configsEditMode        bool
	configsEditSelected    map[string]bool
	configsBatchDeleteOpen bool
	configsBatchDeleteIDs  []string
	previewPaused          bool
	searchStripLimit       map[string]int
	showArchivedConfigs    bool

	// Stable entry-ID selection per page; the virtualized view state lives in
	// the pages' own projection (pagesExtra).
	homeSelectedID     string
	favSelectedID      string
	searchSelectedKey  string
	channelMenuOpenKey string
	// toolbarFilterCache memoizes renderHomeToolbar's filter options and group
	// counts, keyed by config identity and generation (Perf #2).
	toolbarFilterCache    toolbarFilterStats
	toolbarFilterCacheKey toolbarFilterStatsKey
	toolbarFilterCacheOK  bool

	configs               []*model.Config
	hasAutoRefreshConfigs atomic.Bool
	configsByID           map[string]*model.Config
	configsViewRev        uint64 // Changes when the ordered config list or its metadata changes.
	configRevs            map[string]uint64
	localPlaylistImports  map[string]pendingLocalPlaylistImport
	// channelsLoaded tracks which configs' channel JSON has been hydrated from
	// SQLite. Cold start lists summaries only and hydrates the active config plus
	// whatever the user actually opens (Perf #1); nil bypasses lazy loading when
	// the app has no store.
	channelsLoaded     map[string]bool
	activeChannelLoad  *activeConfigChannelLoad
	selectionEpoch     uint64
	selectionCommitMu  sync.Mutex    // serializes SQLite selection commits; always acquired inside storeRestoreMu.RLock
	selectionCommitSeq atomic.Uint64 // monotonic across manual and async config selection commits
	favorites          []model.Favorite
	favoritesRev       uint64
	favoriteKeys       map[string]bool
	// favoriteLookup memoizes isChannelFavorited by (cfgID, cfgRev, favoritesRev,
	// entryID) so a 60fps grid never re-marshals SubChannels per tile (Perf #3).
	favoriteLookup map[favoriteLookupCacheKey]bool
	// Channel-scoped ASR model and audio track preferences (APTV Ch. 13.1),
	// persisted in kv_settings and keyed by the channel's stable key.
	channelASRModelMap     map[string]string
	channelASRModelOrder   []string
	channelAudioTrackMap   map[string]int
	channelAudioTrackOrder []string
	sidebarWidth         float32
	defaultSidebarWidth  float32
	sidebarSized         bool
	sidebarWidthLoaded   bool
	collapsed            bool
	onCollapsedChange    func(bool)
	// UI settings persistence is debounced so a mouse drag does not write SQLite
	// on every frame; the timer stores a UI-thread snapshot, never live state.
	// uiPersistMu guards only short-lived in-memory state (never held across
	// SQLite or filesystem I/O); uiPersistWriteMu serializes the actual writes
	// off uiPersistMu. Lock order is always uiPersistWriteMu -> uiPersistMu.
	uiPersistWriteMu        sync.Mutex
	uiPersistMu             sync.Mutex
	uiPersistGen            uint64
	uiPersistClosed         bool
	uiPersistSuspend        int
	shuttingDown            bool
	shuttingDownFlag        atomic.Bool
	sidebarPersistTimer     *time.Timer
	sidebarPersistDTO       *persistedSettingsDTO
	sidebarPersistVer       uint64
	sidebarPersistHasVer    bool
	sidebarPersistBaseRaw   string
	sidebarPersistBaseOK    bool
	sidebarPersistBaseKnown bool
	uiCommittedRaw          string
	uiCommittedOK           bool
	uiCommittedKnown        bool
	// shutdownVolumeMerge carries the playback volume that was still pending
	// when shutdown began. If the closing snapshot conflicts with a newer
	// committed revision, the flush reloads the persisted settings and merges
	// only this value instead of replacing newer fields (such as a language
	// change made elsewhere) with the stale shutdown snapshot.
	shutdownVolumeMerge      *float64
	testBeforeUIPersistWrite func()
	settings                 uiSettings
	settingsCategoryID       string
	settingsSubSheet         string // "" / "tabbar" / "asr" / "substyle" / "translator" / "proxy"
	resetConfirmOpen         bool

	// Custom shortcut registry & Settings → 快捷键 UI state (shortcuts.go).
	shortcuts                *shortcutRegistry
	shortcutsEpoch           uint64
	shortcutsLoaded          bool
	shortcutRecordingID      string
	shortcutConflict         *ShortcutConflictError
	shortcutConflictActionID string
	shortcutError            string

	dispatchMu               sync.RWMutex
	dispatchFn               func(func())
	dispatchSyncFn           func(func()) bool
	mainWinFn                func() *mygo.Window
	playerWinFn              func() *mygo.Window
	quickWinFn               func() *mygo.Window
	mainWinGenFn             func() uint64
	quickWinGenFn            func() uint64
	openPlayerFn             func()
	openPlayerInfoFn         func()
	openPlayerEPGFn          func()
	openPlayerCastFn         func()
	closePlayerCompanionsFn  func()
	togglePlayerFullScreenFn func()
	togglePlayerMiniModeFn   func()
	openQuickFn              func()
	closeQuickFn             func()
	openSettingsFn           func()
	openScanFn               func()
	closeScanFn              func()
	openBrowserFn            func()
	closeBrowserFn           func()
	openSplitFn              func()
	closeSplitFn             func()
	openConfigFormFn         func(title string)
	closeConfigFormFn        func()
	focusMainFn              func()
	settingsWinFn            func() *mygo.Window
	setPlayerTitleFn         func(string)

	// Startup auto-play (APTV Ch. 13.1) is attempted at most once per process.
	startupAutoPlayed      bool
	startupAutoPlayWaiting bool
	// launchIntentHandled records that an explicit cold-start URL/file delivery
	// (or a user playback request) already chose media, so deferred startup
	// auto-play stands down instead of overriding what the user asked to open.
	launchIntentHandled atomic.Bool
	// playbackIntentGen advances whenever a new user playback or media-open
	// intent claims the player, so a delayed async drag-and-drop video probe
	// or older Finder batch cannot interrupt newer playback.
	playbackIntentGen   atomic.Uint64
	launchFileCancelMu  sync.Mutex
	launchFileCancel    context.CancelFunc // invalidates the pending metadata batch
	launchFileCancelGen uint64

	// Settings → About sheets & destructive Settings confirmations.
	updateLogModalOpen bool
	faqModalOpen       bool
	dangerConfirmKind  string // "" / "deinterlace" / "doubleRate" / "homePod"

	// Async feedback drained into the active window's retained toast host.
	busyMessage       string
	refreshBusyGen    uint64             // UI-owned generation of the current refresh busy latch
	refreshBusyCancel context.CancelFunc // cancels the refresh work that owns busyMessage
	pendingToasts     []ui.Toast
	scopedNotices     []scopedNotice
	testSaveM3UDialog func(mygo.SaveDialogOptions) (string, error)
	configM3UExports  sync.Map // Config ID -> in-flight export, released by its worker.

	// Add-config modal state (type-specific form opened directly per source type).
	addModalOpen           bool
	addModalBusy           bool
	addModalGen            uint64
	addTabIndex            int // 0=订阅 1=本地粘贴 2=空白 3=聚合 4=Xtream 5=Stalker
	formTitle              string
	formURL                string
	formUA                 string
	formReferer            string
	formHeaders            string
	formEPGURL             string
	formPasteText          string
	formUsername           string
	formPassword           string
	formMAC                string
	formAutoRefresh        bool
	formRefreshMins        float64
	formNoPreview          bool
	formAutoRefreshPreview bool
	formHideDelay          bool
	formHideBuiltinLogo    bool
	formHideGroup          bool
	formFetchWithHeaders   bool
	formProxyChoice        string // "" = global, "__direct__" = direct, else proxy ID
	formAdvancedOpen       bool
	mergeSelectedIDs       []string
	mergeSearchQuery       string
	formError              string

	// Edit-config modal state.
	editCfgModalOpen          bool
	editCfgSaving             bool
	editCfgID                 string
	editCfgType               model.ConfigType
	editCfgTitle              string
	editCfgURL                string
	editCfgUA                 string
	editCfgReferer            string
	editCfgHeaders            string
	editCfgUsername           string
	editCfgPassword           string
	editCfgEPGURL             string
	editCfgRefreshMins        float64
	editCfgAutoRefresh        bool
	editCfgAutoRefreshPreview bool
	editCfgNoPreview          bool
	editCfgHideDelay          bool
	editCfgHideBuiltinLogo    bool
	editCfgHideGroup          bool
	editCfgFetchWithHeaders   bool
	editCfgProxyID            string // "" = global, "__direct__" = direct, else proxy ID
	editCfgAdvancedOpen       bool
	editCfgMergeSelectedIDs   []string
	editCfgError              string

	// Onboarding / guide modal.
	guideModalOpen  bool
	guideModalTitle string

	// Independent Quick Play window state.
	quickPlayTab         int // 0=网络播放 1=本地播放
	quickPlayURL         string
	quickPlayName        string
	quickPlayUA          string
	quickPlayReferer     string
	quickPlayHeaders     string
	quickPlayHTTPProxy   string
	quickPlaySOCKS5Proxy string
	quickPlayHistQuery   string
	quickPlayError       string
	quickPlayHistory     []quickPlayRecord
	localVideoHistory    []localVideoRecord

	// Add-channel modal state (single / batch / fusion).
	channelModalOpen    bool
	channelModalBusy    bool
	channelModalGen     uint64
	channelModalCfgID   string
	channelModalTab     int // 0=单个 1=批量 2=融合
	chFormURL           string
	chFormName          string
	chFormGroup         string
	chFormTvgID         string
	chFormTvgName       string
	chFormLogo          string
	chFormLogoRev       uint64
	chFormUA            string
	chFormReferer       string
	chFormHeaders       string
	chFormCatchup       string
	chFormCatchupSource string
	chFormHTTPProxy     string
	chFormSOCKS5Proxy   string
	chFormBatchText     string
	chFusionVideoURL    string
	chFusionAudioURL    string
	chFusionVideoDelay  float64
	chFusionAudioDelay  float64
	channelFormError    string

	// Read-only Channel Detail modal state.
	detailChModalOpen bool
	detailChCfgID     string
	detailCh          model.Channel

	// LAN upload modal state (FIFO queue requiring explicit desktop confirmation before persisting).
	lanModalOpen       bool
	lanSessionID       uint64
	lanServer          *source.LANUploadServer
	lanURL             string
	lanStatus          string
	lanError           string
	lanPendingSession  uint64
	lanPendingTitle    string
	lanPendingCount    int
	lanPendingPrepared *store.PreparedConfigSave
	lanPendingQueue    []lanPendingUpload
	lanConfirmBusy     bool
	lanConfirmGen      uint64

	// Delete confirmation AlertDialog state.
	deleteConfirmOpen         bool
	deleteConfirmCfgTitle     string
	deleteConfirmTarget       configDeleteTarget
	configsBatchDeleteTargets []configDeleteTarget

	// Scan tool window / modal state.
	scanModalOpen     bool
	scanWinGen        uint64
	scanTemplate      string
	scanMode          int // 0=HTTP 模式 1=增强模式
	scanConcurrency   float64
	scanTimeout       float64
	scanCustomUA      string
	scanRunUA         string
	scanRunUACaptured bool
	scanAdvancedOpen  bool
	scanGen           uint64
	scanCancel        context.CancelFunc
	scanRunning       bool
	scanPhase         scan.Phase
	scanTotal         int
	scanCompleted     int
	scanFound         int
	scanResults       []scan.Result
	scanErr           string

	// Category management modal state.
	catModalOpen   bool
	catModalCfgID  string
	catModalError  string
	catSearchQuery string
	catNewName     string
	catRenameOrig  string
	catRenameNew   string
	// catModalGen identifies one open/close generation of the category manager.
	// Async category mutations capture it and drop their completion when the
	// modal moved to another config (or closed) before it landed, so a slow
	// write for config A can never clear config B's drafts or error line.
	catModalGen uint64

	// Batch channel selection state on Channels page.
	batchSelectMode    bool
	batchSelected      map[string]bool
	batchSelectionRev  uint64
	batchMoveGroup     string
	batchMoveModalOpen bool

	// Core subsystem engines & runtime data.
	uaSession  *netx.UASession
	epgMgr     *epg.Manager
	previewMgr *preview.Manager
	// ipv6Detector answers AAAA/IPv6 capability badges for channel rows (Ch. 7);
	// pages.go owns the detector and creates it on first use.
	memGuard       *preview.MemoryPressureGuard
	logoResolver   *preview.LogoResolver
	relaySrv       *player.RelayServer
	lanRelaySrv    *player.RelayServer
	dlnaHTTPClient *http.Client
	dlnaCtrl       *dlna.Controller
	dlnaRecv       *dlna.Receiver
	subTranslator  *subtitle.Translator

	testOpenVideoURL         func(string) (*ui.VideoPlayer, error)
	testVideoReady           func(*ui.VideoPlayer) bool
	testLaunchExternalPlayer func(player.ExternalPlayerKind, string) error
	// testBeforePreferenceWrite runs at the admission point of
	// persistChannelPreferenceMap so a test can commit a backup restore in the
	// window between the pre-lock pending check and the barrier acquisition.
	testBeforePreferenceWrite func()
	// testAfterRefreshAdmission runs after refreshConfigForEpochAsync admits a
	// refresh and before it hydrates anything, so a test can commit a restore
	// in that window.
	testAfterRefreshAdmission    func()
	testBeforeRefreshHydrateRead func(id string)

	recentPlayed             []model.RecentlyPlay
	recentPlayedRev          uint64
	userProxies              []model.UserProxy
	netStatus                netx.NetworkStatus
	netStatusRequest         uint64
	dlnaRecvRunning          bool
	dlnaRecvGen              uint64
	dlnaCastOpenMu           sync.Mutex // lock order: receiver cmdLock -> dlnaCastOpenMu -> dlnaPositionMu
	dlnaDeferRecvState       bool       // UI thread only: defer setReceivedTransportState while holding dlnaCastOpenMu
	dlnaDeferredRecvState    string
	dlnaDeferredRecvMediaGen uint64
	dlnaDeferredRecvCmdSeq   uint64
	dlnaPositionMu           sync.Mutex
	dlnaRecvActiveGen        uint64 // guarded by dlnaPositionMu
	dlnaActiveMediaGen       uint64 // guarded by dlnaPositionMu
	dlnaActiveCommandSeq     uint64 // guarded by dlnaPositionMu
	dlnaSeekSeq              uint64 // guarded by dlnaPositionMu
	dlnaVolumeSeq            uint64 // guarded by dlnaPositionMu
	dlnaMuteSeq              uint64 // guarded by dlnaPositionMu
	dlnaPendingSeekCount     atomic.Int32
	dlnaCastGen              atomic.Uint64
	dlnaCastSeek             dlnaCastSeekState
	testBeforeDLNACast       func(reqID uint64)
	testBeforeDLNAStop       func(reqID uint64)
	testDLNARelayFunc        func(opts player.StreamOptions, requireRelay bool) dlna.RelayFunc
	dlnaRecvAddr             string
	dlnaRecvErr              string
	dlnaLastReceivedURL      string
	dlnaPendingSeek          *time.Duration
	dlnaPendingSeekRecvGen   uint64
	dlnaPendingSeekMediaGen  uint64
	dlnaLastReceivedTitle    string
	dlnaPosNano              atomic.Int64
	dlnaPosKnown             atomic.Bool
	dlnaDurNano              atomic.Int64
	castSleepRelease         func()
	castSleepCastReqID       uint64
	asrDownloading           bool
	asrDownloadMsg           string
	thumbBitmaps             map[string]*ui.Bitmap
	thumbBitmapGen           uint64
	logoBitmaps              map[string]*ui.Bitmap
	remoteLogoMu             sync.Mutex
	remoteLogoBitmaps        map[string]*ui.Bitmap
	remoteLogoLastUsed       map[string]uint64
	remoteLogoAccessSeq      uint64
	remoteLogoInFlight       map[string]bool
	remoteLogoFailCount      map[string]int
	remoteLogoRetryAfter     map[string]time.Time
	remoteLogoEpoch          uint64
	uaPreviewResult          string
	subTestBusy              bool
	subTestResult            string
	subTestErr               string
	proxyEditID              string
	proxyEditCanonical       bool
	proxyFormName            string
	proxyFormType            string
	proxyFormHost            string
	proxyFormPort            string
	proxyFormUser            string
	proxyFormPass            string
	proxyFormErr             string
	proxyTestResults         map[string]string
	proxyTestErrors          map[string]bool
	settingsEPGTimer         *time.Timer
	settingsEPGGen           uint64
	previewCacheClearing     bool
	disableVideoOpen         bool
	enableAutoProbes         bool

	// Edit channel / favorite modal state (source-targeted by cfgID + entryID + rev).
	editChModalOpen      bool
	editChIsFav          bool
	editChCfgID          string
	editChConfigRev      uint64
	editChEntryID        string
	editChOrigKey        string
	editChOrigName       string
	editChOrigURL        string
	editChOrigGroup      string
	editChOrigTvgID      string
	editChOrigLogo       string
	editChOrigStreamID   string
	editChOrigStalkerCmd string
	editChOrigSnap       model.Channel
	editChName           string
	editChURL            string
	editChGroup          string
	editChTvgID          string
	editChTvgName        string
	editChTvgShift       string
	editChLogo           string
	editChLogoRev        uint64
	editChUA             string
	editChReferer        string
	editChHeaders        string
	editChCatchup        string
	editChCatchupSource  string
	editChHTTPProxy      string
	editChSOCKS5Proxy    string
	editChIsFusion       bool
	editChFusionVideo    string
	editChFusionAudio    string
	editChVideoDelay     string
	editChAudioDelay     string
	editChError          string

	// Independent player window UI state.
	player playerUIState
}

type lanPendingUpload struct {
	session  uint64
	title    string
	count    int
	prepared *store.PreparedConfigSave
}

func defaultDemoConfigs() ([]*model.Config, []model.Favorite) {
	categories := []string{"分类一", "分类二", "分类三"}
	const total = 48
	cards := make([]model.Channel, total)
	favs := make([]model.Favorite, 0, 16)
	for i := range cards {
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("示例项目 %d", i+1),
			model.KeyURL:        fmt.Sprintf("http://[2409:8087::%d]/live/%d.m3u8", i+1, i+1),
			model.KeyGroupTitle: categories[i%len(categories)],
			model.KeyTvgID:      fmt.Sprintf("item-%d", i+1),
			model.KeyEntryID:    fmt.Sprintf("demo-entry-%d", i+1),
		}
		ch.EnsureKey()
		cards[i] = ch
		if i < 16 {
			fav := ch.Clone()
			fav[model.KeyEntryID] = ch.Key()
			favs = append(favs, model.Favorite{
				Key:     ch.Key(),
				Channel: fav,
				Seq:     i,
			})
		}
	}

	cfg1 := &model.Config{
		ID:           "cfg-1",
		Title:        "示例配置 A",
		Type:         model.ConfigTypeRemote,
		RemoteURL:    "https://example.com/a.m3u",
		Channels:     cards,
		CategoryList: categories,
		ChannelCount: 120,
	}
	cfg2 := &model.Config{
		ID:           "cfg-2",
		Title:        "示例配置 B",
		Type:         model.ConfigTypeLocal,
		Channels:     cards,
		CategoryList: categories,
		ChannelCount: 48,
	}
	cfg3 := &model.Config{
		ID:           "cfg-3",
		Title:        "默认配置",
		Type:         model.ConfigTypeRemote,
		RemoteURL:    "https://example.com/default.m3u",
		Channels:     cards,
		CategoryList: categories,
		ChannelCount: 48,
		Selected:     true,
	}
	return []*model.Config{cfg1, cfg2, cfg3}, favs
}

// defaultPlaybackVolume is the volume used when the persisted playback volume
// preference is unset or invalid.
const defaultPlaybackVolume = 1.0

// clampPlaybackVolume normalizes the persisted playback volume to [0,1], or
// [0,2] when the volume-boost preference is enabled, falling back to full
// volume for unset or invalid values.
func clampPlaybackVolume(v float64, allowBoost bool) float64 {
	return clampPlayerVolume(v, allowBoost)
}

func defaultPlayerState(s uiSettings) playerUIState {
	st := playerUIState{
		playing:              true,
		volume:               clampPlaybackVolume(s.playbackVolume, s.allowVolumeBoost),
		videoTransform:       neutralPlayerVideoTransform(),
		rateIdx:              2,
		dlnaVolume:           50,
		dlnaStatus:           dlna.CastStatus{State: dlna.CastIdle},
		audioTrackDesiredIdx: -1,
	}
	st.applyPreferences(s)
	return st
}

func (p *playerUIState) applyAspectPreference(aspect string) {
	switch aspect {
	case "16:9":
		p.aspectIdx = 1
	case "铺满":
		p.aspectIdx = 2
	case "4:3":
		p.aspectIdx = 3
	default:
		p.aspectIdx = 0
	}
}

func (p *playerUIState) applyPreferences(s uiSettings) {
	p.applyAspectPreference(s.defaultAspect)
	// The persisted playback volume seeds a fresh player instead of playback
	// always starting at full volume. A player that already has an active
	// session keeps the volume the user set there; applyPreferences also runs
	// on every channel switch, which must not reset it.
	if !p.sessionActive {
		p.volume = clampPlaybackVolume(s.playbackVolume, s.allowVolumeBoost)
	} else if !s.allowVolumeBoost && p.volume > 1 {
		// Turning the boost preference off mid-session must not leave the
		// engine above 100% where a later Open would silently clamp.
		p.volume = 1
	}
	if s.subtitleSelection == "关闭" {
		p.subtitleMode = 0
	} else {
		p.subtitleMode = 1
	}
	if !s.videoEnhanceEnabled {
		p.qualityEnhance = false
		p.frameInterp = false
	}
}

func (a *app) initEngines(diskBacked bool) {
	a.uaSession = netx.NewUASession()
	var epgDir, thumbDir string
	if diskBacked {
		if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
			epgDir = filepath.Join(cfgDir, "kankan", "cache", "epg")
			thumbDir = filepath.Join(cfgDir, "kankan", "cache", "thumbs")
		}
	}
	epgTTL := time.Duration(max(30, int(a.settings.refreshInterval))) * time.Minute
	a.epgMgr = epg.NewManager(epgDir, epgTTL)
	a.thumbCacheDir = thumbDir
	a.previewMgr = preview.NewManager(
		thumbDir,
		"",
		int(a.settings.previewConcurrency),
		time.Duration(max(1, int(a.settings.previewTimeout)))*time.Second,
	)
	a.logoResolver = preview.NewLogoResolver()
	a.relaySrv = player.NewRelayServer(false)
	a.lanRelaySrv = player.NewRelayServer(true)
	a.dlnaHTTPClient = newDLNADirectHTTPClient()
	ctrl := dlna.NewController(dlna.NewClient(a.dlnaHTTPClient))
	ctrl.SetOnExternalStop(func(castID uint64) {
		a.dispatch(func() {
			if a.dlnaCtrl != ctrl || castID == 0 {
				return
			}
			// Ignore external stops from an older cast while a newer cast is preparing
			// (e.g. resolving a Stalker URL) or after a newer cast became active.
			if a.player.dlnaStatus.State == dlna.CastPreparing || a.player.dlnaStatus.State == dlna.CastConnecting ||
				(a.player.dlnaActiveCtrlID != 0 && castID != a.player.dlnaActiveCtrlID) {
				return
			}
			st := ctrl.Status()
			a.player.dlnaStatus = st
			if st.State == dlna.CastIdle {
				a.player.dlnaActiveCtrlID = 0
				a.clearDLNACastSeekMetadata()
				a.releaseCastSleepLock()
				a.setNotice(i18n.T(a.settings.language, "投屏设备已结束播放"), false)
			}
			a.publishUI(changePlayerChrome)
		})
	})
	a.dlnaCtrl = ctrl
	a.subTranslator = subtitle.NewTranslator(a.buildTranslatorConfig())
	a.thumbBitmaps = make(map[string]*ui.Bitmap)
	a.logoBitmaps = make(map[string]*ui.Bitmap)
	a.batchSelected = make(map[string]bool)
	a.proxyTestResults = make(map[string]string)
	a.proxyFormType = "HTTP"
	a.netStatus = netx.StatusChecking
}

// newDLNADirectHTTPClient returns a dedicated direct-only HTTP client (Proxy: nil)
// so LAN UPnP/DLNA device discovery and SOAP control never route through user/system proxies.
func newDLNADirectHTTPClient() *http.Client {
	return dlna.NewLANHTTPClient()
}

func (a *app) dlnaDirectHTTPClient() *http.Client {
	if a.dlnaHTTPClient == nil {
		a.dlnaHTTPClient = newDLNADirectHTTPClient()
	}
	return a.dlnaHTTPClient
}

var subtitleTargetLanguageOptions = []string{
	"简体中文",
	"繁體中文（台灣）",
	"繁體中文（香港）",
	"English",
	"日本語",
	"한국어",
	"Français",
	"Deutsch",
	"Español",
	"Русский",
	"العربية",
}

func mapSubtitleTargetLanguage(label string) string {
	switch strings.TrimSpace(label) {
	case "简体中文":
		return "zh-Hans"
	case "繁體中文（台灣）":
		return "zh-Hant-TW"
	case "繁體中文（香港）":
		return "zh-Hant-HK"
	case "繁體中文":
		return "zh-Hant"
	case "English":
		return "en"
	case "日本語":
		return "ja"
	case "한국어":
		return "ko"
	case "Français":
		return "fr"
	case "Deutsch":
		return "de"
	case "Español":
		return "es"
	case "Русский":
		return "ru"
	case "العربية":
		return "ar"
	default:
		return "zh-Hans"
	}
}

func (a *app) buildTranslatorConfig() subtitle.TranslatorConfig {
	prov := subtitle.ProviderSystem
	switch a.settings.subProvider {
	case "微软":
		prov = subtitle.ProviderMicrosoft
	case "谷歌":
		prov = subtitle.ProviderGoogle
	case "DeepL":
		prov = subtitle.ProviderDeepL
	case "腾讯":
		prov = subtitle.ProviderTencent
	case "MTranServer":
		prov = subtitle.ProviderMTranServer
	case "LLM":
		prov = subtitle.ProviderLLM
	}
	target := mapSubtitleTargetLanguage(a.settings.subTargetLang)
	maxCtx := int(a.settings.subLLMMaxCtx)
	if maxCtx <= 0 {
		maxCtx = 5
	}
	proxyType, proxyAddr := a.resolveGlobalProxyTypeAddr()
	return subtitle.TranslatorConfig{
		Provider:           prov,
		SourceLang:         a.translatorSourceLang(),
		TargetLang:         target,
		MicrosoftAPIKey:    strings.TrimSpace(a.settings.subMSKey),
		MicrosoftRegion:    strings.TrimSpace(a.settings.subMSRegion),
		HasCustomMicrosoft: a.settings.subMSCustom,
		GoogleAPIKey:       strings.TrimSpace(a.settings.subGoogleKey),
		HasCustomGoogle:    a.settings.subGoogleCustom,
		DeepLAuthKey:       strings.TrimSpace(a.settings.subDeepLKey),
		DeepLEndpoint:      strings.TrimSpace(a.settings.subDeepLEndpoint),
		DeepLCustom:        a.settings.subDeepLCustom,
		TencentSecretID:    strings.TrimSpace(a.settings.subTencentID),
		TencentSecretKey:   strings.TrimSpace(a.settings.subTencentKey),
		TencentRegion:      strings.TrimSpace(a.settings.subTencentRegion),
		MTranServerBaseURL: strings.TrimSpace(a.settings.subMTranURL),
		MTranServerAPIKey:  strings.TrimSpace(a.settings.subMTranKey),
		MTranCustom:        a.settings.subMTranCustom,
		LLMBaseURL:         strings.TrimSpace(a.settings.subLLMBaseURL),
		LLMAPIKey:          strings.TrimSpace(a.settings.subLLMKey),
		LLMModel:           strings.TrimSpace(a.settings.subLLMModel),
		LLMDisableThinking: a.settings.subLLMDisableThink,
		LLMEnableContext:   a.settings.subLLMEnableCtx,
		LLMMaxContextLines: maxCtx,
		SystemFallback:     subtitle.ProviderMicrosoft,
		DisableSystemProxy: !a.settings.useSystemHTTPProxy,
		UseCustomProxy:     a.settings.useCustomProxy,
		CustomProxyType:    proxyType,
		CustomProxyAddr:    proxyAddr,
	}
}

// builtinASRModelLang maps every built-in ASR model ID (and case-folded model
// name) to its ISO language code in memory so translatorSourceLang never touches
// the filesystem via subtitle.BuiltinASRModels().
var builtinASRModelLang = map[string]string{
	"english":   "en",
	"mandarin":  "zh",
	"cantonese": "yue",
	"japanese":  "ja",
	"korean":    "ko",
	"spanish":   "es",
	"german":    "de",
	"french":    "fr",
}

func asrModelLanguageForID(id string) string {
	return builtinASRModelLang[strings.ToLower(strings.TrimSpace(id))]
}

// translatorSourceLang resolves APTV Ch. 14.1 L2778: when live ASR is driving
// translation and the selected ASR model advertises a known language,
// translation uses that language as the source instead of auto-detection.
// Sidecar and embedded subtitle cues are independent of the ASR model and must
// keep "auto".
func (a *app) translatorSourceLang() string {
	if a.player.subtitleMode < 2 || a.hasImportedSubtitleCues() || a.player.subFromEmbedded || len(a.player.subCues) > 0 {
		return "auto"
	}
	id := a.channelASRModel(a.player.channel)
	if id == "" {
		id = globalASRModelID(a.settings.asrModelName)
	}
	if lang := asrModelLanguageForID(id); lang != "" {
		return lang
	}
	return "auto"
}

// newIsolatedSubtitleTranslator builds a standalone Translator from the current
// settings without mutating the shared active translator, its cache/generation,
// or any retained playback subtitle translations. Callers must Close it when done.
func (a *app) newIsolatedSubtitleTranslator() *subtitle.Translator {
	return subtitle.NewTranslator(a.buildTranslatorConfig())
}

func (a *app) syncSubtitleTranslator() {
	if a.subTranslator != nil {
		a.subTranslator.UpdateConfig(a.buildTranslatorConfig())
	}
	a.player.subTransGen++
	// Clear cached per-cue and live translations so provider/target changes re-translate immediately.
	for i := range a.player.subCues {
		a.player.subCues[i].Translated = ""
	}
	for i := range a.player.subLiveLines {
		a.player.subLiveLines[i].Translated = ""
	}
	a.player.lastCueAttempt = subtitle.Cue{}
	a.player.lastCueTriedAt = time.Time{}
}

func (a *app) acquireCastSleepLock(castReqID uint64) {
	if a.castSleepRelease == nil && a.isLiveUI() {
		var power desktopPower = mygo.Power
		if s := a.desktopMediaPower(); s != nil {
			power = s.hooks.power
		}
		a.castSleepRelease = power.KeepAwake("binggantv DLNA enhanced cast relay", false)
	}
	if a.castSleepRelease != nil {
		a.castSleepCastReqID = castReqID
	}
}

func (a *app) releaseCastSleepLockFor(castReqID uint64) {
	if castReqID != 0 && a.castSleepCastReqID != 0 && a.castSleepCastReqID != castReqID {
		return
	}
	a.releaseCastSleepLock()
}

func (a *app) releaseCastSleepLock() {
	if a.castSleepRelease != nil {
		a.castSleepRelease()
		a.castSleepRelease = nil
	}
	a.castSleepCastReqID = 0
}

func (a *app) refreshNetworkStatusAsync() {
	a.netStatus = netx.StatusChecking
	a.netStatusRequest++
	req := a.netStatusRequest
	go func() {
		st := netx.DetectNetworkStatus()
		a.dispatchUI(changeSettings, func() {
			if req == a.netStatusRequest {
				a.netStatus = st
			}
		})
	}()
}

func (a *app) beginStoreWrite() bool {
	a.storeWriteMu.Lock()
	defer a.storeWriteMu.Unlock()
	if a.storeWriteClosed {
		return false
	}
	a.storeWriteWG.Add(1)
	return true
}

// beginUIStoreWrite guards synchronous mutations without making the UI wait
// for a restore. The caller defers the returned cleanup through publication.
func (a *app) beginUIStoreWrite(busyPrefix string) (func(), error) {
	return a.beginUIStoreBarrier(busyPrefix)
}

// beginUIStoreBarrier guards synchronous UI-thread store access. An empty
// prefix returns restore refusals to the caller without showing a toast.
func (a *app) beginUIStoreBarrier(busyPrefix string) (func(), error) {
	// Nested calls belong to the operation already admitted to the shutdown
	// tracker. Reuse its read lock because a queued restore bars new readers.
	if a.uiStoreBarrierDepth == 0 {
		if a.isShuttingDown() {
			return nil, errors.New(a.locText("应用正在退出"))
		}
		if a.store == nil {
			return func() {}, nil
		}
		if !a.storeRestoreMu.TryRLock() {
			msg := a.locText("正在导入...")
			if busyPrefix != "" {
				msg = a.locText(busyPrefix) + msg
				a.setNotice(msg, true)
			}
			return nil, errors.New(msg)
		}
		if !a.beginStoreWrite() {
			a.storeRestoreMu.RUnlock()
			return nil, errors.New(a.locText("应用正在退出"))
		}
	}
	a.uiStoreBarrierDepth++
	released := false
	return func() {
		if released {
			return
		}
		released = true
		a.uiStoreBarrierDepth--
		if a.uiStoreBarrierDepth == 0 {
			a.storeRestoreMu.RUnlock()
			a.endStoreWrite()
		}
	}, nil
}

// runStoreMutation tracks SQLite work for shutdown and serializes it against
// backup restore. Only the store epoch that started the mutation may publish it,
// and mutations admitted during a restore commit→reload gap are dropped before
// and under storeRestoreMu.RLock so stale UI actions never mutate restored rows.
func (a *app) runStoreMutation(work func(*store.Store) func()) {
	if a.storeRestorePending.Load() {
		return
	}
	epoch := a.storeEpoch.Load()
	st := a.store
	if !a.beginStoreWrite() {
		return
	}
	run := func() {
		var complete func()
		func() {
			defer a.endStoreWrite()
			a.storeRestoreMu.RLock()
			defer a.storeRestoreMu.RUnlock()
			if !a.storeRestorePending.Load() && a.storeEpoch.Load() == epoch {
				complete = work(st)
			}
		}()
		if complete != nil && !a.isShuttingDown() {
			a.dispatch(func() {
				if !a.storeRestorePending.Load() && a.storeEpoch.Load() == epoch {
					complete()
				}
			})
		}
	}
	if a.hasDispatcher() {
		go run()
	} else {
		run()
	}
}

// runSerializedStoreMutation runs work on a background worker serialized in
// strict FIFO order when a dispatcher is attached, or inline in headless mode.
// Every queued mutation honors the same shutdown and restore-epoch barriers as
// runStoreMutation without holding an idle worker goroutine between actions.
func (a *app) runSerializedStoreMutation(work func(*store.Store) func()) {
	if a.storeRestorePending.Load() {
		return
	}
	epoch := a.storeEpoch.Load()
	st := a.store
	if !a.beginStoreWrite() {
		return
	}
	runOne := func() {
		var complete func()
		func() {
			defer a.endStoreWrite()
			a.storeRestoreMu.RLock()
			defer a.storeRestoreMu.RUnlock()
			if !a.storeRestorePending.Load() && a.storeEpoch.Load() == epoch {
				complete = work(st)
			}
		}()
		if complete != nil && !a.isShuttingDown() {
			a.dispatch(func() {
				// A restore only supersedes a completed mutation once it commits.
				if a.storeEpoch.Load() == epoch {
					complete()
				}
			})
		}
	}
	if !a.hasDispatcher() {
		runOne()
		return
	}
	a.storeSerialMu.Lock()
	prev := a.storeSerialTail
	done := make(chan struct{})
	a.storeSerialTail = done
	a.storeSerialMu.Unlock()
	go func() {
		defer close(done)
		if prev != nil {
			<-prev
		}
		runOne()
	}()
}

func (a *app) endStoreWrite() {
	a.storeWriteWG.Done()
}

// shutdownStoreWriteWait bounds the tracked store-write drain during shutdown.
// Tests override it via a.shutdownStoreWriteTimeout.
const shutdownStoreWriteWait = 5 * time.Second

func (a *app) waitStoreWrites(timeout time.Duration) bool {
	a.storeWriteMu.Lock()
	a.storeWriteClosed = true
	a.storeWriteMu.Unlock()
	done := make(chan struct{})
	go func() {
		a.storeWriteWG.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

const (
	// shutdownAsyncTimeout bounds how long app.shutdown waits for background
	// server/subprocess teardown (LAN upload, DLNA receiver/controller, relays,
	// preview/ASR/scan helpers) so exit neither orphans helpers nor hangs forever.
	shutdownAsyncTimeout = 2500 * time.Millisecond
)

func (a *app) effectiveShutdownTimeout() time.Duration {
	if a != nil && a.shutdownTaskTimeout > 0 {
		return a.shutdownTaskTimeout
	}
	return shutdownAsyncTimeout
}

// beginShutdownWorker registers an in-flight background worker (DLNA receiver
// start/stop, LAN upload close, live ASR, scan tool, or preview teardown) on
// shutdownTaskWG and returns an idempotent completion callback. Calling the
// callback via defer after cleanup lets app.shutdown() join the worker's real
// completion under the bounded shutdown deadline instead of polling flags or
// sleeping a fixed grace interval.
func (a *app) beginShutdownWorker() func() {
	if a == nil {
		return func() {}
	}
	a.shutdownTaskMu.Lock()
	if a.shutdownTasksSealed {
		a.shutdownTaskMu.Unlock()
		return func() {}
	}
	a.shutdownTaskWG.Add(1)
	a.shutdownTaskMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(a.shutdownTaskWG.Done)
	}
}

// trackDLNAReceiverWorker tracks an async DLNA receiver start/stop worker from
// launch through recv.Stop() and uploaded-media cleanup.
func (a *app) trackDLNAReceiverWorker() func() {
	return a.beginShutdownWorker()
}

// trackSubprocessWorker tracks an ASR or scan worker goroutine from launch
// through full subprocess reaping and temp-directory cleanup.
func (a *app) trackSubprocessWorker() func() {
	return a.beginShutdownWorker()
}

// trackLANUploadServerClose closes a detached LAN upload server off the UI
// thread while tracking it on shutdownTaskWG so app.shutdown() joins it even
// when Main window teardown detached a.lanServer before app.shutdown() ran.
func (a *app) trackLANUploadServerClose(srv *source.LANUploadServer) {
	if a == nil || srv == nil {
		return
	}
	a.trackShutdownTask(func() { _ = srv.Close() })
}

func (a *app) trackShutdownTask(fn func()) {
	if a == nil || fn == nil {
		return
	}
	a.shutdownTaskMu.Lock()
	if a.shutdownTasksSealed {
		a.shutdownTaskMu.Unlock()
		go fn()
		return
	}
	a.shutdownTaskWG.Add(1)
	a.shutdownTaskMu.Unlock()
	go func() {
		defer a.shutdownTaskWG.Done()
		fn()
	}()
}

func (a *app) registerShutdownCleanup(fn func(context.Context)) {
	if a == nil || fn == nil {
		return
	}
	a.shutdownCleanupMu.Lock()
	a.shutdownCleanupFns = append(a.shutdownCleanupFns, fn)
	a.shutdownCleanupMu.Unlock()
}

func (a *app) takeShutdownCleanups() []func(context.Context) {
	a.shutdownCleanupMu.Lock()
	fns := a.shutdownCleanupFns
	a.shutdownCleanupFns = nil
	a.shutdownCleanupMu.Unlock()
	return fns
}

func (a *app) waitShutdownTasks(timeout time.Duration) bool {
	a.shutdownTaskMu.Lock()
	a.shutdownTasksSealed = true
	a.shutdownTaskMu.Unlock()
	done := make(chan struct{})
	go func() {
		a.shutdownTaskWG.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func waitPlayerNativeSurfaceClose(ctx context.Context) {
	_ = playerNativeSurfaceCloseWait.WaitContext(ctx)
}

func waitPreviewManagerShutdown(ctx context.Context, mgr *preview.Manager) {
	if mgr == nil {
		return
	}
	// Wait for the background startup disk sweep / index snapshot.
	indexDone := make(chan struct{})
	go func() {
		mgr.WaitDiskIndexReady()
		close(indexDone)
	}()
	select {
	case <-indexDone:
	case <-ctx.Done():
		return
	}
	// If preview.Manager exposes a worker-drain method, await worker completion
	// directly rather than polling cache directory contents.
	switch w := any(mgr).(type) {
	case interface{ Wait(context.Context) error }:
		_ = w.Wait(ctx)
	case interface{ WaitWorkers(context.Context) }:
		w.WaitWorkers(ctx)
	case interface{ Close(context.Context) error }:
		_ = w.Close(ctx)
	}
}

func (a *app) shutdown() {
	// Seal UI-state persistence and stand down any deferred startup auto-play
	// before tearing down the player and the store.
	if !a.markShuttingDown() {
		return
	}
	a.activeChannelLoad = nil
	a.startupAutoPlayWaiting = false
	a.destroyAppTray()

	// Snapshot active servers and subsystems before cancellation so shutdown
	// tracks and awaits them with a bounded deadline instead of detaching
	// fire-and-forget goroutines.
	lanSrv := a.lanServer
	a.lanServer = nil
	dlnaRecv := a.dlnaRecv
	a.dlnaRecv = nil
	previewMgr := a.previewMgr
	relaySrv := a.relaySrv
	lanRelaySrv := a.lanRelaySrv
	dlnaCtrl := a.dlnaCtrl
	subTranslator := a.subTranslator
	extraCleanups := a.takeShutdownCleanups()

	// Cancel the app-wide context first: in-flight background refreshes, HTTP
	// fetches, EPG loads and scheduler goroutines keyed on a.baseContext() must
	// start unwinding now instead of running while player, browser, DLNA and
	// relay teardown below blocks on them.
	if a.appCancel != nil {
		a.appCancel()
	}
	a.resetScanSave()
	a.cancelSettingsEPGReload()
	a.cancelASRModelDownload()
	a.shutdownVODSeries()
	a.cancelUpdateCheck()
	if v, ok := pagesExtraByApp.LoadAndDelete(a); ok {
		if extra, ok := v.(*pagesExtraState); ok && extra != nil {
			extra.resetLogoDecodes()
		}
	}
	clearLogoAdaptedBitmaps()
	a.dlnaCastGen.Add(1)
	if a.player.dlnaCastCancel != nil {
		a.player.dlnaCastCancel()
		a.player.dlnaCastCancel = nil
	}
	volumePending := a.playerExtra().volumePersistDirty
	a.closePlayerSession()
	if volumePending {
		// The player applied the volume to settings while ordinary persistence
		// was sealed. Stage it for the final flush alongside any sidebar edits.
		volume := a.settings.playbackVolume
		a.uiPersistMu.Lock()
		if a.sidebarPersistDTO != nil {
			// A debounced UI snapshot was captured before this shutdown
			// snapshot; keep the revision captured with it. Pairing it with the
			// latest store revision would silently overwrite settings committed
			// after that snapshot (for example a language change made in
			// another window), which the revision check would otherwise catch.
			dto := *a.sidebarPersistDTO
			dto.PlaybackVolume = &volume
			a.sidebarPersistDTO = &dto
		}
		// Without a revisioned snapshot (nothing was pending, or a pre-quit
		// flush already discarded a conflicting one) the closing flush reloads
		// the latest persisted settings and merges ONLY this volume, so stale
		// in-memory fields never replace newer commits.
		a.shutdownVolumeMerge = &volume
		a.uiPersistMu.Unlock()
	}
	// closePlayerSession detaches the native subscription and stops the engine;
	// app shutdown is one of the two places allowed to close it for good.
	a.stopNativePlayerSurface()
	// Split-window slots and browser tabs own their own engines, relay sessions,
	// sniffer timers, and native WebViews; tear them down before shared servers close.
	a.closeSplitRuntime()
	a.closeBrowserRuntime()
	a.stopScanTool()
	a.stopLANUploadServer()
	a.stopDLNAReceiver()
	a.releaseCastSleepLock()
	if previewMgr != nil {
		previewMgr.CancelAll()
	}

	shutdownTimeout := a.effectiveShutdownTimeout()
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancelShutdown()

	a.trackShutdownTask(func() {
		waitPlayerNativeSurfaceClose(shutdownCtx)
	})
	if lanSrv != nil {
		a.trackLANUploadServerClose(lanSrv)
	}
	if dlnaRecv != nil {
		a.trackShutdownTask(func() { _ = dlnaRecv.Stop() })
	}
	if dlnaCtrl != nil {
		dlnaCtrl.SetOnExternalStop(nil)
		a.trackShutdownTask(func() {
			_ = dlnaCtrl.Stop(shutdownCtx)
			dlnaCtrl.Close()
		})
	}
	if relaySrv != nil {
		a.trackShutdownTask(func() { _ = relaySrv.Close() })
	}
	if lanRelaySrv != nil {
		a.trackShutdownTask(func() { _ = lanRelaySrv.Close() })
	}
	if previewMgr != nil {
		a.trackShutdownTask(func() {
			waitPreviewManagerShutdown(shutdownCtx, previewMgr)
		})
	}
	if subTranslator != nil {
		a.trackShutdownTask(func() { subTranslator.Close() })
	}
	for _, fn := range extraCleanups {
		cleanup := fn
		a.trackShutdownTask(func() { cleanup(shutdownCtx) })
	}
	a.waitShutdownTasks(shutdownTimeout)

	a.memGuard = nil
	// Commit the last WebDAV edit before closing admission to tracked writes.
	a.flushPendingWebDAVLocalPersist()
	// Wait for in-flight tracked store writes (such as backup import) before flushing
	// any pending sidebar width so the import outcome resolves the restore guard first.
	storeWriteWait := a.shutdownStoreWriteTimeout
	if storeWriteWait <= 0 {
		storeWriteWait = shutdownStoreWriteWait
	}
	a.waitStoreWrites(storeWriteWait)
	// Flush any pending debounced UI/sidebar settings and release pooled/idle sockets.
	a.flushUIStatePersist(true)
	a.closePooledProxyClients(true)
	if a.managedHTTPClient != nil {
		a.managedHTTPClient.CloseIdleConnections()
	}
	if a.dlnaHTTPClient != nil {
		a.dlnaHTTPClient.CloseIdleConnections()
	}
	// Cancel transient modal probes and drop global *app-keyed entries so a shut-down
	// app does not leak references in package-level maps.
	a.resetConfigFormTransientState()
	a.clearFavoriteEditSnapshot()
	a.clearEditChannelModalGen()
	appLinkProbesByApp.Delete(a)
	duplicateConfigPrompts.Delete(a)
	asrDownloadProgress.Delete(a)
	unregisterWindowManager(a)
	// Drop this app's cached sniffers so no transport client outlives the window.
	a.clearPlaylistSniffers()
	// Prune stale EPG calendar exports (>1m old) while keeping freshly opened files intact.
	epg.CleanupCalendarTempDir()
}

// memoryPressureCheckInterval paces the low-memory probe. The guard itself has a
// 30s cooldown, so a transient allocation spike cannot pause previews twice.
const memoryPressureCheckInterval = 15 * time.Second

// startMemoryPressureGuard watches heap pressure in the background and pauses
// preview generation when memory runs low (Wave 1.3). It stops with ctx.
func (a *app) startMemoryPressureGuard(ctx context.Context) {
	if ctx == nil || a.previewMgr == nil {
		return
	}
	guard := preview.NewMemoryPressureGuard(0, func(uint64) {
		if a.hasDispatcher() {
			a.dispatch(func() { a.handleMemoryPressure() })
			return
		}
		a.handleMemoryPressure()
	})
	a.memGuard = guard
	go func() {
		ticker := time.NewTicker(memoryPressureCheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				guard.Check()
			}
		}
	}()
}

// clearThumbBitmaps drops every decoded thumbnail bitmap and resets the LRU
// bookkeeping. Bumping the generation invalidates captures that were queued
// before the clear: their UI callback checks the generation and refuses to
// recreate an entry the clear (or the memory-pressure guard) just dropped.
func (a *app) clearThumbBitmaps() {
	a.thumbBitmapGen++
	clear(a.thumbBitmaps)
	a.pagesExtra().thumbLRU = pagesBitmapLRU{}
	a.clearManualPreviewKeys()
}

// handleMemoryPressure frees memory in APTV Ch. 8.6 order: an active live ASR
// capture (the largest transient buffer) stops FIRST, then queued/in-flight
// preview captures are cancelled, decoded thumbnails evicted, and the user told
// previews pause until a manual refresh.
func (a *app) handleMemoryPressure() {
	// Live ASR holds rolling PCM + decoder state; release it before preview work
	// so the memory spike from cancelling both never stacks.
	a.stopLiveASRCapture(true)
	a.player.subTransGen++
	if a.player.subtitleMode >= 2 && !a.hasImportedSubtitleCues() {
		if a.settings.subtitleSelection == "关闭" {
			a.player.subtitleMode = 0
		} else {
			a.player.subtitleMode = 1
		}
	}
	if a.previewMgr != nil {
		a.previewMgr.HandleMemoryPressure()
	}
	if a.logoResolver != nil {
		a.logoResolver.ClearDecodedCache()
	}
	a.previewPaused = true
	a.clearThumbBitmaps()
	a.clearManualPreviewKeys()
	a.clearSearchCaches(false)
	a.trimVODSeriesCaches()
	a.setNotice(i18n.T(a.settings.language, "⚠️ 低内存提醒：已暂停预览图抓取，长按频道可手动刷新预览"), true)
	a.publishUI(changeCatalog | changeCatalogCards)
}

func newApp() *app {
	defaultSide := initialSidebarWidth(fallbackWindowWidth)
	configs, favs := defaultDemoConfigs()
	settings := defaultUISettings()
	a := &app{
		activeTab:           "home",
		activeConfigID:      "cfg-3",
		selectedFilter:      "",
		configRevs:          make(map[string]uint64),
		favorites:           favs,
		favoriteKeys:        make(map[string]bool, len(favs)),
		sidebarWidth:        defaultSide,
		defaultSidebarWidth: defaultSide,
		settings:            settings,
		settingsCategoryID:  "general",
		scanConcurrency:     8,
		scanTimeout:         5,
		configsEditSelected: make(map[string]bool),
		player:              defaultPlayerState(settings),
	}
	a.setConfigs(configs)
	a.initEngines(false)
	a.syncManagedHTTPClient()
	a.rebuildFavoriteIndex()
	return a
}

func newAppWithStore(st *store.Store) *app {
	defaultSide := initialSidebarWidth(fallbackWindowWidth)
	settings := defaultUISettings()
	a := &app{
		store:               st,
		activeTab:           "home",
		selectedFilter:      "",
		configRevs:          make(map[string]uint64),
		favoriteKeys:        make(map[string]bool),
		sidebarWidth:        defaultSide,
		defaultSidebarWidth: defaultSide,
		settings:            settings,
		settingsCategoryID:  "general",
		scanConcurrency:     8,
		scanTimeout:         5,
		configsEditSelected: make(map[string]bool),
		player:              defaultPlayerState(settings),
	}
	a.loadPersistedStateFromStore()
	a.initEngines(st != nil && !st.IsInMemory())
	a.syncManagedHTTPClient()
	a.reloadFromStore()
	a.activeTab = a.resolveStartupTab()
	a.player = defaultPlayerState(a.settings)
	return a
}

func (a *app) baseContext() context.Context {
	if a.appCtx != nil {
		return a.appCtx
	}
	return context.Background()
}

func (a *app) currentProxyConfig() source.ProxyConfig {
	proxyType, proxyAddr := a.resolveGlobalProxyTypeAddr()
	return source.ProxyConfig{
		UseSystemProxy:  a.settings.useSystemHTTPProxy,
		UseCustomProxy:  a.settings.useCustomProxy,
		CustomProxyType: proxyType,
		CustomProxyAddr: proxyAddr,
	}
}

// resolveGlobalProxyTypeAddr returns the type/address the global proxy settings
// resolve to. A saved proxy selected in APTV Ch. 13.1's selectProxyID wins; a
// stale selection falls back to the legacy customProxyAddr.
func (a *app) resolveGlobalProxyTypeAddr() (string, string) {
	proxyType := a.settings.customProxyType
	addr := strings.TrimSpace(a.settings.customProxyAddr)
	id := strings.TrimSpace(a.settings.selectProxyID)
	if id == "" {
		return proxyType, addr
	}
	if p, ok := a.userProxyByID(id); ok {
		return p.Type, p.URLString()
	}
	return proxyType, addr
}

type failClosedRoundTripper struct{ err error }

func (f failClosedRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, f.err
}

// syncManagedHTTPClient updates the app-managed HTTP client to match current proxy settings
// without overwriting a custom httpClient injected by tests or callers. When proxy settings are
// invalid, netimage is switched to a fail-closed client so logos never fall back to the old route.
func (a *app) syncManagedHTTPClient() {
	if a.httpClient != nil && a.httpClient != a.managedHTTPClient {
		return
	}
	if a.detachedSnapshot {
		// A background export snapshot must not repoint process-global image
		// fetching at its stale proxy view or close the live app's pools.
		return
	}
	cfg := a.currentProxyConfig()
	if a.managedHTTPClient != nil && a.managedProxyCfg == cfg {
		return
	}
	prev := a.managedHTTPClient
	if prev != nil {
		// Proxy settings changed: drop pooled per-proxy sockets on the old routes.
		a.closePooledProxyClients(false)
	}
	c, err := source.NewHTTPClient(0, cfg)
	if err != nil {
		failClient := &http.Client{Transport: failClosedRoundTripper{err: err}}
		a.managedHTTPClient = nil
		a.httpClient = nil
		if prev != nil {
			prev.CloseIdleConnections()
		}
		netimage.SetClient(failClient)
		return
	}
	a.managedHTTPClient = c
	a.managedProxyCfg = cfg
	a.httpClient = c
	if prev != nil && prev != c {
		prev.CloseIdleConnections()
	}
	netimage.SetClient(c)
}

// effectiveHTTPClient returns the HTTP client to use for live-source network requests.
// Test-injected custom clients take precedence; otherwise proxy settings are enforced.
func (a *app) effectiveHTTPClient() (*http.Client, error) {
	if a.httpClient != nil && a.httpClient != a.managedHTTPClient {
		return a.httpClient, nil
	}
	cfg := a.currentProxyConfig()
	if a.managedHTTPClient != nil && a.managedProxyCfg == cfg {
		return a.managedHTTPClient, nil
	}
	if a.detachedSnapshot {
		// Build a private client for this export snapshot: never repoint the
		// process-global image client, never close a client borrowed from the
		// live app, and remember the new one so the worker can close it.
		c, err := source.NewHTTPClient(0, cfg)
		if err != nil {
			return nil, err
		}
		a.managedHTTPClient = c
		a.managedProxyCfg = cfg
		a.httpClient = c
		a.detachedClients = append(a.detachedClients, c)
		return c, nil
	}
	prev := a.managedHTTPClient
	if prev != nil {
		a.closePooledProxyClients(false)
	}
	c, err := source.NewHTTPClient(0, cfg)
	if err != nil {
		failClient := &http.Client{Transport: failClosedRoundTripper{err: err}}
		a.managedHTTPClient = nil
		a.httpClient = nil
		if prev != nil {
			prev.CloseIdleConnections()
		}
		netimage.SetClient(failClient)
		return nil, err
	}
	a.managedHTTPClient = c
	a.managedProxyCfg = cfg
	a.httpClient = c
	if prev != nil && prev != c {
		prev.CloseIdleConnections()
	}
	netimage.SetClient(c)
	return c, nil
}

// httpClientForConfig returns an HTTP client honoring cfg.ProxyID when bound to a named UserProxy,
// otherwise falling back to effectiveHTTPClient().
func (a *app) httpClientForConfig(cfg *model.Config) (*http.Client, error) {
	return a.httpClientForChannel(cfg, nil)
}

const (
	defaultChannelHTTPTimeout = 15 * time.Second
	maxPooledProxyClients     = 16
)

// pooledProxyClient is one cached client for a proxy policy. Clients with the
// same policy share the underlying round tripper (a *http.Transport possibly
// wrapped by the source retrier), so different timeouts wrap the same keep-alive
// pool instead of allocating a transport each call.
type pooledProxyClient struct {
	client    *http.Client
	transport http.RoundTripper
	lastUsed  uint64
}

// pooledHTTPClient returns a client for proxyCfg from the bounded LRU cache,
// creating (and evicting, with CloseIdleConnections) when absent.
func (a *app) pooledHTTPClient(proxyCfg source.ProxyConfig, timeout time.Duration) (*http.Client, error) {
	if timeout <= 0 {
		timeout = defaultChannelHTTPTimeout
	}
	a.proxyClientsMu.Lock()
	defer a.proxyClientsMu.Unlock()
	if a.proxyClients == nil {
		a.proxyClients = make(map[source.ProxyConfig]*pooledProxyClient)
	}
	a.proxyClientsClock++
	clock := a.proxyClientsClock
	if entry := a.proxyClients[proxyCfg]; entry != nil {
		entry.lastUsed = clock
		if entry.client.Timeout == timeout {
			return entry.client, nil
		}
		// Share the pooled transport; only the deadline differs.
		return &http.Client{Transport: entry.transport, Timeout: timeout}, nil
	}
	c, err := source.NewHTTPClient(timeout, proxyCfg)
	if err != nil {
		return nil, err
	}
	entry := &pooledProxyClient{client: c, transport: c.Transport, lastUsed: clock}
	if a.proxyClientsClosed {
		// Shutdown already ran: hand out a usable client without retaining it.
		return c, nil
	}
	if len(a.proxyClients) >= maxPooledProxyClients {
		oldestKey := proxyCfg
		oldest := clock
		first := true
		for key, e := range a.proxyClients {
			if first || e.lastUsed < oldest {
				oldestKey, oldest, first = key, e.lastUsed, false
			}
		}
		if evicted := a.proxyClients[oldestKey]; evicted != nil {
			delete(a.proxyClients, oldestKey)
			evicted.client.CloseIdleConnections()
		}
	}
	a.proxyClients[proxyCfg] = entry
	return c, nil
}

// closePooledProxyClients closes every idle pooled connection. Proxy changes call
// it so stale routes cannot keep sockets alive; shutdown marks the pool closed.
func (a *app) closePooledProxyClients(closed bool) {
	a.proxyClientsMu.Lock()
	entries := a.proxyClients
	a.proxyClients = nil
	if closed {
		a.proxyClientsClosed = true
	}
	a.proxyClientsMu.Unlock()
	for _, e := range entries {
		if e != nil && e.client != nil {
			e.client.CloseIdleConnections()
		}
	}
}

// httpClientForChannel honors per-channel proxy / merged source proxy ID before cfg.ProxyID.
func (a *app) httpClientForChannel(cfg *model.Config, ch model.Channel) (*http.Client, error) {
	if source.IsDetachedSourceSnapshot(cfg, ch) {
		cfg = nil
	}
	if ch != nil {
		if s5 := strings.TrimSpace(ch[model.KeySOCKS5Proxy]); s5 != "" {
			return a.pooledHTTPClient(source.ProxyConfig{
				UseSystemProxy:  a.settings.useSystemHTTPProxy,
				UseCustomProxy:  true,
				CustomProxyType: "SOCKS5",
				CustomProxyAddr: s5,
			}, 0)
		}
		if hp := strings.TrimSpace(ch[model.KeyHTTPProxy]); hp != "" {
			return a.pooledHTTPClient(source.ProxyConfig{
				UseSystemProxy:  a.settings.useSystemHTTPProxy,
				UseCustomProxy:  true,
				CustomProxyType: "HTTP",
				CustomProxyAddr: hp,
			}, 0)
		}
		if srcPID := strings.TrimSpace(ch[model.KeySourceProxyID]); srcPID != "" {
			for _, p := range a.userProxies {
				if p.ID == srcPID {
					return a.pooledHTTPClient(source.ProxyConfig{
						UseSystemProxy:  a.settings.useSystemHTTPProxy,
						UseCustomProxy:  true,
						CustomProxyType: p.Type,
						CustomProxyAddr: p.URLString(),
					}, 0)
				}
			}
			return nil, fmt.Errorf("频道绑定的代理 %q 不存在或已被删除", srcPID)
		}
		if strings.TrimSpace(ch[model.KeySourceDirectProxy]) == "1" {
			return a.pooledHTTPClient(source.ProxyConfig{
				UseSystemProxy: false,
				UseCustomProxy: false,
			}, 0)
		}
	}
	if cfg != nil && cfg.DirectProxy() {
		return a.pooledHTTPClient(source.ProxyConfig{
			UseSystemProxy: false,
			UseCustomProxy: false,
		}, 0)
	}
	if cfg != nil && strings.TrimSpace(cfg.ProxyID) != "" {
		for _, p := range a.userProxies {
			if p.ID == cfg.ProxyID {
				return a.pooledHTTPClient(source.ProxyConfig{
					UseSystemProxy:  a.settings.useSystemHTTPProxy,
					UseCustomProxy:  true,
					CustomProxyType: p.Type,
					CustomProxyAddr: p.URLString(),
				}, 0)
			}
		}
		return nil, fmt.Errorf("配置绑定的代理 %q 不存在或已被删除", cfg.ProxyID)
	}
	return a.effectiveHTTPClient()
}

func (a *app) firstVisibleTab() string {
	switch {
	case a.settings.showChannelTab:
		return "home"
	case a.settings.showFavoriteTab:
		return "favorites"
	case a.settings.showConfigTab:
		return "configs"
	case a.settings.showSearchTab:
		return "search"
	default:
		return "home"
	}
}

func (a *app) resolveStartupTab() string {
	switch a.settings.defaultTab {
	case "频道":
		if a.settings.showChannelTab {
			return "home"
		}
	case "收藏":
		if a.settings.showFavoriteTab {
			return "favorites"
		}
	case "配置":
		if a.settings.showConfigTab {
			return "configs"
		}
	case "搜索":
		if a.settings.showSearchTab {
			return "search"
		}
	}
	return a.firstVisibleTab()
}

// switchPrimaryTab selects the index-th visible primary tab, matching the
// APTV ⌘1–⌘4 desktop shortcuts. Hidden tabs are skipped, so the numbering
// always follows what the sidebar actually shows.
func (a *app) switchPrimaryTab(index int) bool {
	tabs := make([]string, 0, 4)
	if a.settings.showChannelTab {
		tabs = append(tabs, "home")
	}
	if a.settings.showFavoriteTab {
		tabs = append(tabs, "favorites")
	}
	if a.settings.showConfigTab {
		tabs = append(tabs, "configs")
	}
	if a.settings.showSearchTab {
		tabs = append(tabs, "search")
	}
	if index < 0 || index >= len(tabs) {
		return false
	}
	prevTab := a.activeTab
	a.activeTab = tabs[index]
	a.sidebarSel = a.activeTab
	if a.activeTab == prevTab {
		return false
	}
	a.resetPrimaryTabSelection()
	a.publishUI(changeNavigation | changeCatalog)
	return true
}

func (a *app) clearConfigsBatchDelete() {
	a.configsBatchDeleteOpen = false
	a.configsBatchDeleteIDs = nil
	a.configsBatchDeleteTargets = nil
}

func (a *app) resetPrimaryTabSelection() {
	a.clearConfigsBatchDelete()
	a.resetChannelBatchViewState()
	a.configsEditMode = false
	clear(a.configsEditSelected)
	if a.activeTab != "search" {
		a.clearSearchCaches(true)
	}
}

func (a *app) resetChannelBatchViewState() {
	a.batchSelectMode = false
	a.clearBatchSelection()
	a.closeBatchMoveDialog()
	a.channelMenuOpenKey = ""
}

func (a *app) resetActiveConfigChannelFocus() {
	a.previewPaused = false
	a.selectedFilter = ""
	a.homeSelectedID = ""
}

func (a *app) resetActiveConfigViewState() {
	a.resetActiveConfigChannelFocus()
	a.resetChannelBatchViewState()
	a.resetVODSeriesOnConfigSwitch()
}

// refreshCurrentContext implements the context-aware ⌘R shortcut: it refreshes
// whichever surface the active tab presents.
func (a *app) refreshCurrentContext() {
	switch a.activeTab {
	case "favorites":
		a.refreshFavoritesAsync()
	case "configs":
		a.refreshAllConfigsAsync()
	default:
		if cfg := a.activeConfig(); cfg != nil {
			if a.refreshActiveVODSeriesIfNeeded(cfg) {
				return
			}
			if isConfigRefreshable(cfg) {
				a.previewPaused = false
				a.refreshConfigAsync(cfg)
			}
		}
	}
}

// applyPersistedSettings applies a decoded settings DTO to the live app, filling
// platform-dependent defaults and normalizing legacy migrations in one place.
func (a *app) applyPersistedSettings(dto persistedSettingsDTO) {
	prevAutoFit := a.settings.autoFitPlayerWindow
	a.settings = dto.toSettings()
	if a.settings.autoFitPlayerWindow != prevAutoFit {
		a.consumePlayerChannelSelectionForFit()
	}
	if a.settings.customUserAgent == "" {
		a.settings.customUserAgent = defaultPlatformUserAgent()
	}
	if a.settings.subProvider == "" || a.settings.subProvider == "Apple 系统翻译" {
		a.settings.subProvider = "免费翻译（Edge 通道）"
	}
	if dto.SidebarWidth > 0 {
		a.sidebarWidth = clampSidebarWidth(dto.SidebarWidth)
		a.sidebarWidthLoaded = true
	}
	a.collapsed = dto.SidebarCollapsed
	// A reloaded/restored profile can disable realtime subtitles underneath a live
	// session; the shared transition is a no-op while realtime stays enabled.
	a.syncSubtitleRuntimeFromSettings()
}

// syncSubtitleRuntimeFromSettings stops a live ASR pipeline when the current
// settings no longer ask for realtime subtitles, and drops subtitle mode back to
// auto (or off). Settings reset and backup restore already call the shared
// pipeline reset in settings_page.go; this covers settings reloads in main.go.
func (a *app) syncSubtitleRuntimeFromSettings() {
	if a.settings.autoRealtimeSubtitle && a.settings.subtitleSelection != "关闭" {
		return
	}
	a.stopLiveASRCapture(true)
	a.player.subTransGen++
	if a.settings.subtitleSelection == "关闭" {
		a.player.subtitleMode = 0
	} else if a.player.subtitleMode >= 2 {
		a.player.subtitleMode = 1
	}
}

func (a *app) loadPersistedStateFromStore() {
	if a.store == nil {
		return
	}
	if raw, err := a.store.SearchHistory(); err == nil {
		a.pagesExtra().searchHistoryItems = parseSearchHistory(raw)
	}
	migratedEPGDefaults := false
	if raw, ok, err := a.store.GetSetting(kvKeyUIState); err == nil {
		a.recordCommittedUIState(raw, ok)
		if ok && strings.TrimSpace(raw) != "" {
			dto := defaultUISettings().toDTO(a.sidebarWidth, a.collapsed)
			if err := json.Unmarshal([]byte(raw), &dto); err == nil {
				prevDef, prevB1 := dto.EPGDefaultURL, dto.EPGBackupURL1
				a.applyPersistedSettings(dto)
				migratedEPGDefaults = a.settings.epgDefaultURL != prevDef || a.settings.epgBackupURL1 != prevB1
			}
		}
	}
	if raw, ok, err := a.store.GetSetting(kvKeyQuickPlayHist); err == nil && ok && strings.TrimSpace(raw) != "" {
		var hist []quickPlayRecord
		if err := json.Unmarshal([]byte(raw), &hist); err == nil {
			clean := make([]quickPlayRecord, 0, min(len(hist), maxQuickPlayHistory))
			seenID := make(map[string]bool, len(hist))
			seenKey := make(map[string]bool, len(hist))
			for _, rec := range hist {
				rec.URL = strings.TrimSpace(rec.URL)
				if rec.URL == "" {
					continue
				}
				dk := rec.dedupeKey()
				if seenKey[dk] {
					continue
				}
				if rec.ID != "" && seenID[rec.ID] {
					rec.ID = store.NewID("qp")
				}
				seenKey[dk] = true
				if rec.ID != "" {
					seenID[rec.ID] = true
				}
				rec.Fingerprint = dk
				clean = append(clean, rec)
				if len(clean) >= maxQuickPlayHistory {
					break
				}
			}
			a.quickPlayHistory = clean
		}
	}
	if raw, ok, err := a.store.GetSetting(kvKeyLocalVideoHist); err == nil && ok && strings.TrimSpace(raw) != "" {
		var hist []localVideoRecord
		if err := json.Unmarshal([]byte(raw), &hist); err == nil {
			clean := make([]localVideoRecord, 0, min(len(hist), maxLocalVideoHistory))
			seenPath := make(map[string]bool, len(hist))
			for _, rec := range hist {
				if strings.TrimSpace(rec.Path) == "" {
					continue
				}
				norm := normalizeLocalVideoPath(rec.Path)
				if norm == "" || seenPath[norm] {
					continue
				}
				seenPath[norm] = true
				rec.Path = norm
				if strings.TrimSpace(rec.Name) == "" {
					rec.Name = localVideoDisplayName(norm)
				}
				clean = append(clean, rec)
				if len(clean) >= maxLocalVideoHistory {
					break
				}
			}
			a.localVideoHistory = clean
		}
	}
	a.loadChannelPreferenceMaps()
	// Preserve legacy WebDAV fields before the EPG defaults migration rewrites ui_state_v1.
	if a.loadWebDAVLocalSettings() && migratedEPGDefaults {
		a.saveUIState()
	}
	a.loadShortcutsFromStore()
}

const maxChannelPreferenceEntries = 2048

// capChannelPreferenceMap reconciles order with m, puts preserveKey (if present
// in m) at the newest tail, and evicts oldest entries so len(m) <= 2048 without
// unbounded slice growth. Any untracked keys in m are sorted lexicographically
// and appended before preserveKey so direct map assignments stay deterministic.
func capChannelPreferenceMap[V any](m map[string]V, order []string, preserveKey string) []string {
	if len(m) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(m))
	compact := make([]string, 0, min(len(m), maxChannelPreferenceEntries)+1)
	for _, k := range order {
		if k == preserveKey {
			continue
		}
		if _, ok := m[k]; !ok {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		compact = append(compact, k)
	}
	if len(seen) < len(m) {
		var untracked []string
		for k := range m {
			if k == preserveKey {
				continue
			}
			if _, ok := seen[k]; !ok {
				untracked = append(untracked, k)
			}
		}
		slices.Sort(untracked)
		compact = append(compact, untracked...)
	}
	if preserveKey != "" {
		if _, ok := m[preserveKey]; ok {
			compact = append(compact, preserveKey)
		}
	}
	if len(compact) > maxChannelPreferenceEntries {
		evictCount := len(compact) - maxChannelPreferenceEntries
		for _, k := range compact[:evictCount] {
			delete(m, k)
		}
		kept := make([]string, maxChannelPreferenceEntries)
		copy(kept, compact[evictCount:])
		return kept
	}
	return compact
}

func normalizeChannelPreferenceMap[V any](m map[string]V, normalize func(V) (V, bool)) (map[string]V, []string) {
	rawKeys := make([]string, 0, len(m))
	for rawKey := range m {
		rawKeys = append(rawKeys, rawKey)
	}
	slices.Sort(rawKeys)

	out := make(map[string]V, min(len(rawKeys), maxChannelPreferenceEntries))
	exactMatched := make(map[string]bool, len(rawKeys))
	order := make([]string, 0, len(rawKeys))
	for _, rawKey := range rawKeys {
		k := strings.TrimSpace(rawKey)
		if k == "" {
			continue
		}
		v, ok := normalize(m[rawKey])
		if !ok {
			continue
		}
		isExact := rawKey == k
		if _, exists := out[k]; !exists {
			order = append(order, k)
			out[k] = v
			exactMatched[k] = isExact
		} else if isExact || !exactMatched[k] {
			out[k] = v
			if isExact {
				exactMatched[k] = true
			}
		}
	}
	slices.Sort(order)
	order = capChannelPreferenceMap(out, order, "")
	return out, order
}

// loadChannelPreferenceMaps restores the per-channel ASR model and audio track
// choices persisted in kv_settings (APTV Ch. 13.1).
func (a *app) loadChannelPreferenceMaps() {
	if a.store == nil {
		return
	}
	if raw, ok, err := a.store.GetSetting(kvKeyChannelASRModels); err == nil && ok && strings.TrimSpace(raw) != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(raw), &m); err == nil {
			a.channelASRModelMap, a.channelASRModelOrder = normalizeChannelPreferenceMap(m, func(v string) (string, bool) {
				v = strings.TrimSpace(v)
				return v, v != ""
			})
		}
	}
	if raw, ok, err := a.store.GetSetting(kvKeyChannelAudioTrks); err == nil && ok && strings.TrimSpace(raw) != "" {
		var m map[string]int
		if err := json.Unmarshal([]byte(raw), &m); err == nil {
			a.channelAudioTrackMap, a.channelAudioTrackOrder = normalizeChannelPreferenceMap(m, func(v int) (int, bool) {
				return v, v >= 0
			})
		}
	}
}

func channelPreferenceEntryKey(cfgID string, ch model.Channel) string {
	if entryID := strings.TrimSpace(ch[model.KeyEntryID]); cfgID != "" && entryID != "" {
		return "entry:" + cfgID + ":" + entryID
	}
	return ch.Key()
}

func (a *app) playbackASRPreferenceKey(chKey string) string {
	ch := a.player.channel
	if ch != nil && ch.Key() == chKey {
		return channelPreferenceEntryKey(a.player.configID, ch)
	}
	return chKey
}

// persistedChannelASRModel returns the stable entry preference or its legacy name-based value.
func (a *app) persistedChannelASRModel(chKey string) string {
	chKey = strings.TrimSpace(chKey)
	if chKey == "" {
		return ""
	}
	if modelID := a.channelASRModelMap[a.playbackASRPreferenceKey(chKey)]; modelID != "" {
		return modelID
	}
	return a.channelASRModelMap[chKey]
}

// setChannelASRModel persists a per-channel ASR model override; an empty model
// clears it.
func (a *app) setPersistedChannelASRModel(chKey, modelID string) {
	chKey = strings.TrimSpace(chKey)
	if chKey == "" {
		return
	}
	modelID = strings.TrimSpace(modelID)
	preferenceKey := a.playbackASRPreferenceKey(chKey)
	changed := a.updateChannelASRPreference(preferenceKey, modelID)
	if modelID == "" && preferenceKey != chKey {
		changed = a.updateChannelASRPreference(chKey, "") || changed
	}
	if changed {
		a.persistChannelPreferenceMap(kvKeyChannelASRModels, a.channelASRModelMap)
	}
}

func (a *app) updateChannelASRPreference(key, modelID string) bool {
	if a.channelASRModelMap[key] == modelID {
		return false
	}
	if modelID == "" {
		delete(a.channelASRModelMap, key)
		a.channelASRModelOrder = capChannelPreferenceMap(a.channelASRModelMap, a.channelASRModelOrder, "")
	} else {
		if a.channelASRModelMap == nil {
			a.channelASRModelMap = make(map[string]string)
		}
		a.channelASRModelMap[key] = modelID
		a.channelASRModelOrder = capChannelPreferenceMap(a.channelASRModelMap, a.channelASRModelOrder, key)
	}
	return true
}

// playbackAudioTrackPreferenceKey returns the stable entry preference key for
// the channel being played, falling back to the channel's own key.
func (a *app) playbackAudioTrackPreferenceKey(chKey string) string {
	ch := a.player.channel
	if ch != nil && ch.Key() == chKey {
		return channelPreferenceEntryKey(a.player.configID, ch)
	}
	return chKey
}

// persistedChannelAudioTrack returns the persisted per-channel audio track
// index, preferring the stable entry key over a legacy name-based value.
func (a *app) persistedChannelAudioTrack(chKey string) (int, bool) {
	chKey = strings.TrimSpace(chKey)
	if chKey == "" {
		return 0, false
	}
	if idx, ok := a.channelAudioTrackMap[a.playbackAudioTrackPreferenceKey(chKey)]; ok {
		return idx, true
	}
	idx, ok := a.channelAudioTrackMap[chKey]
	return idx, ok
}

// setPersistedChannelAudioTrack persists a per-channel audio track index; only
// a real track ordinal (>= 0) is stored.
func (a *app) setPersistedChannelAudioTrack(chKey string, idx int) {
	chKey = strings.TrimSpace(chKey)
	if chKey == "" || idx < 0 {
		return
	}
	preferenceKey := a.playbackAudioTrackPreferenceKey(chKey)
	if existing, ok := a.channelAudioTrackMap[preferenceKey]; ok && existing == idx {
		return
	}
	if a.channelAudioTrackMap == nil {
		a.channelAudioTrackMap = make(map[string]int)
	}
	a.channelAudioTrackMap[preferenceKey] = idx
	a.channelAudioTrackOrder = capChannelPreferenceMap(a.channelAudioTrackMap, a.channelAudioTrackOrder, preferenceKey)
	a.persistChannelPreferenceMap(kvKeyChannelAudioTrks, a.channelAudioTrackMap)
}

// persistChannelPreferenceMap writes one per-channel preference map to
// kv_settings; failures are logged, never fatal (the choice stays in memory).
func (a *app) persistChannelPreferenceMap(key string, value any) {
	switch key {
	case kvKeyChannelASRModels:
		a.channelASRModelOrder = capChannelPreferenceMap(a.channelASRModelMap, a.channelASRModelOrder, "")
	case kvKeyChannelAudioTrks:
		a.channelAudioTrackOrder = capChannelPreferenceMap(a.channelAudioTrackMap, a.channelAudioTrackOrder, "")
	}
	if a.store == nil {
		return
	}
	// The epoch is sampled before the gap flag on purpose: if the gap reads
	// false, this load is ordered before a restore's commit+bump, so the value
	// is the pre-restore epoch. A restore that commits before this writer owns
	// the reader lock therefore always leaves expectedEpoch stale, even after
	// applyRestoredBackupState cleared the gap flag (it clears the flag before
	// modal reconciliation, not at the very end).
	expectedEpoch := a.storeEpoch.Load()
	// A restore commits on a worker goroutine; until applyRestoredBackupState
	// reloads the in-memory maps on the UI thread they still describe the
	// previous snapshot, and writing them would overwrite the restored rows.
	if a.storeRestorePending.Load() {
		return
	}
	if hook := a.testBeforePreferenceWrite; hook != nil {
		hook()
	}
	finish, err := a.beginUIStoreBarrier("")
	if err != nil {
		return
	}
	defer finish()
	// Admission above only observed the flag before the barrier. A restore that
	// committed in between would otherwise let this writer wait-free acquire
	// the reader lock after the commit and copy the stale pre-restore map over
	// the freshly restored row. runTrackedBackupImport sets storeRestorePending
	// before restoreBackup takes the write lock and commits, and the UI reload
	// clears it, so a reader admitted after the commit observes the gap here.
	// Once the UI reload has already cleared the flag, the captured epoch is
	// the remaining proof that this writer belongs to the replaced snapshot
	// (Codex Lane 5 #4 / 6.2 #6).
	if a.storeRestorePending.Load() || a.storeEpoch.Load() != expectedEpoch {
		return
	}
	data, err := json.Marshal(value)
	if err != nil {
		log.Printf("kankan: 保存频道偏好失败: %v", err)
		return
	}
	if err := a.store.SetSetting(key, string(data)); err != nil {
		log.Printf("kankan: 保存频道偏好失败: %v", err)
	}
}

// toPersistedSettings snapshots the live settings for JSON persistence.
func (a *app) toPersistedSettings() persistedSettingsDTO {
	return a.settings.toDTO(a.sidebarWidth, a.collapsed)
}

// webdavLocalSettings is the device-local WebDAV sync configuration. It lives under
// store.WebDAVLocalSettingKey, outside ui_state_v1 and outside every backup payload, so
// exporting a backup never writes the remote credential in plaintext and restoring one never
// erases this device's connection.
type webdavLocalSettings struct {
	EndpointURL string `json:"endpointURL,omitempty"`
	Username    string `json:"username,omitempty"`
	Password    string `json:"password,omitempty"`
	RemotePath  string `json:"remotePath,omitempty"`
}

// webdavLocalSnapshot copies the live fields for persistence. The remote path is
// normalized so the stored value is exactly what the request builder will use.
func (a *app) webdavLocalSnapshot() webdavLocalSettings {
	remote := strings.TrimSpace(a.settings.webdavRemotePath)
	if normalized, err := store.NormalizeWebDAVRemotePath(remote); err == nil {
		remote = normalized
	}
	return webdavLocalSettings{
		EndpointURL: strings.TrimSpace(a.settings.webdavEndpointURL),
		Username:    a.settings.webdavUsername,
		Password:    a.settings.webdavPassword,
		RemotePath:  remote,
	}
}

func (a *app) applyWebDAVLocalSettings(local webdavLocalSettings) {
	a.settings.webdavEndpointURL = strings.TrimSpace(local.EndpointURL)
	a.settings.webdavUsername = local.Username
	a.settings.webdavPassword = local.Password
	if remote := strings.TrimSpace(local.RemotePath); remote != "" {
		a.settings.webdavRemotePath = remote
	} else {
		a.settings.webdavRemotePath = store.DefaultWebDAVRemotePath
	}
}

// loadWebDAVLocalSettings restores the device-local WebDAV configuration. When the
// dedicated key is absent, a store written by the first WebDAV build still carries the
// fields inside ui_state_v1; migrate them once so upgrading does not lose the connection.
// It reports whether the UI state can safely be rewritten.
func (a *app) loadWebDAVLocalSettings() bool {
	if a.store == nil {
		return true
	}
	raw, ok, err := a.store.GetSetting(store.WebDAVLocalSettingKey)
	if err != nil {
		return false
	}
	if ok && strings.TrimSpace(raw) != "" {
		var local webdavLocalSettings
		if err := json.Unmarshal([]byte(raw), &local); err == nil {
			a.applyWebDAVLocalSettings(local)
			return true
		}
	}
	raw, ok, err = a.store.GetSetting(kvKeyUIState)
	if err != nil {
		return false
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return true
	}
	var legacy struct {
		EndpointURL string `json:"webdavEndpointURL"`
		Username    string `json:"webdavUsername"`
		Password    string `json:"webdavPassword"`
		RemotePath  string `json:"webdavRemotePath"`
	}
	if json.Unmarshal([]byte(raw), &legacy) != nil {
		return false
	}
	if legacy.EndpointURL == "" && legacy.Username == "" && legacy.Password == "" && legacy.RemotePath == "" {
		return true
	}
	local := webdavLocalSettings{
		EndpointURL: strings.TrimSpace(legacy.EndpointURL),
		Username:    legacy.Username,
		Password:    legacy.Password,
		RemotePath:  strings.TrimSpace(legacy.RemotePath),
	}
	a.applyWebDAVLocalSettings(local)
	return a.flushWebDAVLocalPersistIf(false)
}

func (a *app) saveWebDAVLocalSettingsSnapshot(local webdavLocalSettings, gen uint64) bool {
	a.webdavLocalWriteMu.Lock()
	defer a.webdavLocalWriteMu.Unlock()

	// A flush may have committed a newer snapshot while this callback waited.
	a.webdavLocalMu.Lock()
	if a.webdavLocalGen != gen {
		a.webdavLocalMu.Unlock()
		return false
	}
	// Track the write before clearing the timer so shutdown can see the
	// running callback even when there is no longer a pending debounce.
	admitted := a.beginStoreWrite()
	a.webdavLocalTimer = nil
	a.webdavLocalMu.Unlock()

	if !admitted {
		return false
	}
	defer a.endStoreWrite()

	data, err := json.Marshal(local)
	if err != nil {
		return false
	}
	if err := a.store.SaveDeviceLocalSetting(store.WebDAVLocalSettingKey, string(data)); err != nil {
		if !a.isShuttingDown() {
			log.Printf("kankan: 保存 WebDAV 同步设置失败: %v", err)
		}
		return false
	}
	return true
}

// scheduleWebDAVLocalPersist debounces WebDAV field edits exactly like the other Settings
// text inputs, without routing them through ui_state_v1. The snapshot is taken on the UI
// thread; the timer only performs the SQLite write.
func (a *app) scheduleWebDAVLocalPersist() {
	if a.store == nil {
		return
	}
	local := a.webdavLocalSnapshot()
	a.webdavLocalMu.Lock()
	if a.webdavLocalTimer != nil {
		a.webdavLocalTimer.Stop()
	}
	a.webdavLocalGen++
	gen := a.webdavLocalGen
	a.webdavLocalTimer = time.AfterFunc(uiStatePersistDebounce, func() {
		a.saveWebDAVLocalSettingsSnapshot(local, gen)
	})
	a.webdavLocalMu.Unlock()
}

// flushWebDAVLocalPersist writes the latest WebDAV configuration immediately.
// Settings close and sync actions use it to commit the current values.
func (a *app) flushWebDAVLocalPersist() {
	a.flushWebDAVLocalPersistIf(false)
}

func (a *app) flushPendingWebDAVLocalPersist() {
	a.flushWebDAVLocalPersistIf(true)
}

func (a *app) flushWebDAVLocalPersistIf(pendingOnly bool) bool {
	if a.store == nil {
		return false
	}
	a.webdavLocalMu.Lock()
	if pendingOnly && a.webdavLocalTimer == nil {
		a.webdavLocalMu.Unlock()
		return false
	}
	local := a.webdavLocalSnapshot()
	if a.webdavLocalTimer != nil {
		a.webdavLocalTimer.Stop()
		a.webdavLocalTimer = nil
	}
	a.webdavLocalGen++
	gen := a.webdavLocalGen
	a.webdavLocalMu.Unlock()
	return a.saveWebDAVLocalSettingsSnapshot(local, gen)
}

// settingsOperationsContext returns the lifecycle context shared by Settings probes and
// WebDAV sync requests. Closing the Settings window cancels it; a later open gets a fresh
// child of the app context.
func (a *app) settingsOperationsContext() context.Context {
	a.settingsOpsCtxMu.Lock()
	defer a.settingsOpsCtxMu.Unlock()
	if a.settingsOpsCtx == nil {
		a.settingsOpsCtx, a.settingsOpsCancel = context.WithCancel(a.baseContext())
	}
	return a.settingsOpsCtx
}

// cancelSettingsOperations cancels every in-flight Settings probe or WebDAV request and
// clears the context so the next Settings session starts with a fresh one.
func (a *app) cancelSettingsOperations() {
	a.settingsOpsCtxMu.Lock()
	cancel := a.settingsOpsCancel
	a.settingsOpsCtx, a.settingsOpsCancel = nil, nil
	a.settingsOpsCtxMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// markShuttingDown claims shutdown and seals ordinary settings persistence.
// It never waits on SQLite or sidecar I/O.
func (a *app) markShuttingDown() bool {
	a.uiPersistMu.Lock()
	defer a.uiPersistMu.Unlock()
	if a.shuttingDown || a.shuttingDownFlag.Load() {
		a.shuttingDown = true
		a.shuttingDownFlag.Store(true)
		return false
	}
	a.shuttingDown = true
	a.shuttingDownFlag.Store(true)
	return true
}

// isShuttingDown reports whether shutdown has begun, so deferred work cannot
// touch windows or the store after teardown. It never blocks on SQLite or
// sidecar I/O because uiPersistMu is never held across persistence I/O.
func (a *app) isShuttingDown() bool {
	if a.shuttingDownFlag.Load() {
		return true
	}
	a.uiPersistMu.Lock()
	shuttingDown := a.shuttingDown
	a.uiPersistMu.Unlock()
	return shuttingDown
}

// recordCommittedUIState remembers the exact ui_state_v1 row that this app last
// loaded, wrote, or reset, so a CAS conflict retry can distinguish an unrelated
// kv_settings revision bump from a concurrent ui_state_v1 commit.
func (a *app) recordCommittedUIState(raw string, ok bool) {
	a.uiPersistMu.Lock()
	a.uiCommittedRaw = raw
	a.uiCommittedOK = ok
	a.uiCommittedKnown = true
	a.uiPersistMu.Unlock()
}

// persistUIState snapshots the live settings and writes them synchronously.
// Serializing writes under uiPersistWriteMu (off uiPersistMu) keeps explicit
// and debounced writes in a single commit order without blocking UI-thread
// shutdown/schedule reads on SQLite or sidecar chmod I/O.
func (a *app) persistUIState() error {
	if a.store == nil {
		return nil
	}
	expectedVer := a.store.SettingsVersion()
	dto := a.toPersistedSettings()
	a.uiPersistWriteMu.Lock()
	defer a.uiPersistWriteMu.Unlock()
	a.uiPersistMu.Lock()
	if a.shuttingDown || a.shuttingDownFlag.Load() || a.uiPersistClosed {
		a.uiPersistMu.Unlock()
		return nil
	}
	a.uiPersistGen++
	a.stopSidebarPersistTimerLocked()
	a.sidebarPersistDTO = &dto
	a.sidebarPersistVer = expectedVer
	a.sidebarPersistHasVer = true
	baseRaw, baseOK, baseKnown := a.uiCommittedRaw, a.uiCommittedOK, a.uiCommittedKnown
	a.sidebarPersistBaseRaw = baseRaw
	a.sidebarPersistBaseOK = baseOK
	a.sidebarPersistBaseKnown = baseKnown
	if a.uiPersistSuspend > 0 {
		a.uiPersistMu.Unlock()
		return nil
	}
	writeGen := a.uiPersistGen
	a.uiPersistMu.Unlock()
	return a.writeSnapshottedUIState(dto, expectedVer, true, baseRaw, baseOK, baseKnown, writeGen, false)
}

func (a *app) persistSettingsDTOWithVersion(dto persistedSettingsDTO, expectedVer uint64, hasExpectedVer bool) (uint64, string, bool, error) {
	if a.store == nil {
		return 0, "", false, nil
	}
	if hook := a.testBeforeUIPersistWrite; hook != nil {
		hook()
	}
	data, err := json.Marshal(dto)
	if err != nil {
		return 0, "", false, err
	}
	var nextVer uint64
	if hasExpectedVer {
		nextVer, err = a.store.SaveUIStateIfCurrent(expectedVer, string(data))
		if err != nil {
			return nextVer, "", false, err
		}
	} else {
		if err := a.store.SetSetting(kvKeyUIState, string(data)); err != nil {
			return 0, "", false, err
		}
		nextVer = a.store.SettingsVersion()
	}
	committedRaw, committedOK := string(data), true
	if stored, ok, readErr := a.store.GetSetting(kvKeyUIState); readErr == nil {
		committedRaw, committedOK = stored, ok
	}
	return nextVer, committedRaw, committedOK, nil
}

// reloadPersistedSettingsDTO reads the last committed UI settings snapshot.
// A closing flush that conflicts with a newer revision uses it as the base for
// merging only the fields that are still pending, so newer committed settings
// are never reverted.
func (a *app) reloadPersistedSettingsDTO() (persistedSettingsDTO, bool) {
	if a.store == nil {
		return persistedSettingsDTO{}, false
	}
	raw, ok, err := a.store.GetSetting(kvKeyUIState)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return persistedSettingsDTO{}, false
	}
	var dto persistedSettingsDTO
	if err := json.Unmarshal([]byte(raw), &dto); err != nil {
		return persistedSettingsDTO{}, false
	}
	return dto, true
}

// writeVolumeOnlyUIState merges a pending playback volume into the latest
// persisted settings with a compare-and-swap loop, leaving every other field as
// another window committed it. Shutdown uses it when no revisioned UI snapshot
// exists (nothing was edited, or a pre-quit flush discarded a conflicting
// snapshot): pairing stale in-memory settings with the current revision would
// silently revert newer fields such as the language.
func (a *app) writeVolumeOnlyUIState(volume float64) error {
	if a.store == nil {
		return nil
	}
	var err error
	for attempts := 0; attempts < 4; attempts++ {
		// Read the revision before the snapshot: a commit landing in between
		// leaves the snapshot newer than expectedVer, so SaveUIStateIfCurrent
		// reports a conflict instead of writing mismatched content.
		expectedVer := a.store.SettingsVersion()
		current, ok := a.reloadPersistedSettingsDTO()
		if !ok {
			// No committed settings snapshot exists yet, so there are no newer
			// fields to preserve; seed the row from the live settings.
			current = a.toPersistedSettings()
		}
		current.PlaybackVolume = &volume
		var committedRaw string
		var committedOK bool
		_, committedRaw, committedOK, err = a.persistSettingsDTOWithVersion(current, expectedVer, true)
		if !errors.Is(err, store.ErrSettingsConflict) {
			if err == nil {
				a.recordCommittedUIState(committedRaw, committedOK)
			}
			return err
		}
	}
	return err
}

// writeSnapshottedUIState writes dto off uiPersistMu (caller holds
// uiPersistWriteMu), then updates the pending snapshot under uiPersistMu only
// if no newer snapshot superseded writeGen while I/O was in flight.
//
// When SaveUIStateIfCurrent reports store.ErrSettingsConflict, we retry the
// snapshotted DTO ONLY if the ui_state_v1 row itself has not changed since the
// snapshot's base (meaning an unrelated kv_settings key advanced the shared
// revision). If ui_state_v1 changed (for example due to a language change
// committed elsewhere, DeleteUserProxyWithRevs, or ImportBackup), the stale
// snapshot is never written onto the newer revision: on shutdown, only a
// pending playback volume is merged via CAS; when live, a clean UI-thread
// re-snapshot is scheduled from current in-memory state.
func (a *app) writeSnapshottedUIState(dto persistedSettingsDTO, expectedVer uint64, hasExpectedVer bool, baseRaw string, baseOK, baseKnown bool, writeGen uint64, closed bool) error {
	origExpectedVer := expectedVer
	epoch := a.storeEpoch.Load()
	nextVer, committedRaw, committedOK, err := a.persistSettingsDTOWithVersion(dto, expectedVer, hasExpectedVer)
	for attempts := 0; attempts < 2 && hasExpectedVer && errors.Is(err, store.ErrSettingsConflict); attempts++ {
		if a.store == nil || a.storeRestorePending.Load() || a.storeEpoch.Load() != epoch {
			break
		}
		// Read the revision before reading ui_state_v1 so a commit landing
		// between the check and SaveUIStateIfCurrent fails CAS instead of being
		// overwritten by this stale DTO.
		curVer := a.store.SettingsVersion()
		curRaw, curOK, readErr := a.store.GetSetting(kvKeyUIState)
		if readErr != nil {
			break
		}
		unchanged := (!baseKnown && !curOK) || (baseKnown && curOK == baseOK && curRaw == baseRaw)
		if !unchanged {
			break
		}
		expectedVer = curVer
		nextVer, committedRaw, committedOK, err = a.persistSettingsDTOWithVersion(dto, curVer, true)
	}
	if closed && errors.Is(err, store.ErrSettingsConflict) {
		// The closing snapshot predates a newer committed revision (for example
		// a language change committed while playback volume was still pending).
		// Reload the persisted settings and retry with ONLY the pending volume
		// merged, so the newer commit is never reverted by the stale snapshot.
		var mergeVolume *float64
		a.uiPersistMu.Lock()
		if a.shutdownVolumeMerge != nil {
			v := *a.shutdownVolumeMerge
			mergeVolume = &v
		}
		a.uiPersistMu.Unlock()
		for attempts := 0; mergeVolume != nil && attempts < 3 && errors.Is(err, store.ErrSettingsConflict); attempts++ {
			curVer := a.store.SettingsVersion()
			current, ok := a.reloadPersistedSettingsDTO()
			if !ok {
				break
			}
			current.PlaybackVolume = mergeVolume
			expectedVer = curVer
			nextVer, committedRaw, committedOK, err = a.persistSettingsDTOWithVersion(current, curVer, true)
		}
	}
	shouldResnapshot := false
	a.uiPersistMu.Lock()
	if errors.Is(err, store.ErrSettingsConflict) {
		if a.uiPersistGen == writeGen {
			a.sidebarPersistDTO = nil
			a.sidebarPersistHasVer = false
			if !closed && !a.shuttingDown && !a.shuttingDownFlag.Load() && !a.uiPersistClosed && a.uiPersistSuspend == 0 && !a.storeRestorePending.Load() {
				shouldResnapshot = true
			}
		}
		a.uiPersistMu.Unlock()
		if shouldResnapshot && a.hasDispatcher() {
			a.dispatchUIQuiet(func() uiChange {
				if a.isShuttingDown() || a.storeRestorePending.Load() {
					return 0
				}
				a.scheduleUIStatePersist()
				return 0
			})
		}
		return err
	}
	if err != nil {
		if !closed && !errors.Is(err, sql.ErrConnDone) && a.uiPersistGen == writeGen && !a.shuttingDown && !a.shuttingDownFlag.Load() && !a.uiPersistClosed && a.uiPersistSuspend == 0 {
			a.armUIStatePersistTimerLocked()
		}
		a.uiPersistMu.Unlock()
		return err
	}
	a.uiCommittedRaw = committedRaw
	a.uiCommittedOK = committedOK
	a.uiCommittedKnown = true
	if a.uiPersistGen == writeGen {
		a.sidebarPersistDTO = nil
		a.sidebarPersistHasVer = false
	} else if hasExpectedVer && a.sidebarPersistDTO != nil && a.sidebarPersistHasVer &&
		(a.sidebarPersistVer == origExpectedVer || a.sidebarPersistVer == expectedVer) {
		// A newer UI snapshot was captured while this write was in flight against
		// the same base version that this write just advanced to nextVer.
		a.sidebarPersistVer = nextVer
		a.sidebarPersistBaseRaw = committedRaw
		a.sidebarPersistBaseOK = committedOK
		a.sidebarPersistBaseKnown = true
	}
	a.uiPersistMu.Unlock()
	return nil
}

// saveUIState persists UI preferences for user-initiated changes and logs the
// failure instead of silently discarding it (P2-2).
func (a *app) saveUIState() {
	if err := a.persistUIState(); err != nil && !errors.Is(err, store.ErrSettingsConflict) {
		log.Printf("kankan: 保存界面设置失败: %v", err)
	}
}

// uiStatePersistDebounce is the idle window after the last drag frame or text/numeric
// Settings keystroke before the snapshotted UI preferences reach SQLite.
const uiStatePersistDebounce = 300 * time.Millisecond

// stopSidebarPersistTimerLocked stops and clears the debounce timer. The caller
// must hold uiPersistMu.
func (a *app) stopSidebarPersistTimerLocked() {
	if a.sidebarPersistTimer != nil {
		a.sidebarPersistTimer.Stop()
		a.sidebarPersistTimer = nil
	}
}

// scheduleUIStatePersist snapshots the current settings on the UI thread and
// restarts a short idle timer, so sidebar drags and text/numeric Settings edits
// never write SQLite on every frame or keystroke and never block on in-flight
// SQLite/chmod writes.
func (a *app) scheduleUIStatePersist() {
	if a.store == nil {
		return
	}
	expectedVer := a.store.SettingsVersion()
	dto := a.toPersistedSettings()
	a.uiPersistMu.Lock()
	defer a.uiPersistMu.Unlock()
	if a.shuttingDown || a.shuttingDownFlag.Load() || a.uiPersistClosed {
		return
	}
	a.uiPersistGen++
	a.sidebarPersistDTO = &dto
	a.sidebarPersistVer = expectedVer
	a.sidebarPersistHasVer = true
	a.sidebarPersistBaseRaw = a.uiCommittedRaw
	a.sidebarPersistBaseOK = a.uiCommittedOK
	a.sidebarPersistBaseKnown = a.uiCommittedKnown
	a.stopSidebarPersistTimerLocked()
	if a.uiPersistSuspend > 0 {
		// Record the latest snapshot while suspended, without arming a timer:
		// resumeUIStatePersist(false) will flush it if an import fails, while
		// resumeUIStatePersist(true) discards it after a successful restore.
		return
	}
	a.armUIStatePersistTimerLocked()
}

func (a *app) armUIStatePersistTimerLocked() {
	gen := a.uiPersistGen
	a.sidebarPersistTimer = time.AfterFunc(uiStatePersistDebounce, func() {
		a.flushUIStatePersistFor(gen)
	})
}

// scheduleSidebarWidthPersist is a semantic alias for scheduleUIStatePersist.
func (a *app) scheduleSidebarWidthPersist() {
	a.scheduleUIStatePersist()
}

// flushUIStatePersistFor writes the snapshot only when it is still the
// newest generation, so a replaced timer - or one racing an explicit
// persistUIState - never writes stale settings. SQLite/chmod I/O runs off
// uiPersistMu under uiPersistWriteMu.
func (a *app) flushUIStatePersistFor(gen uint64) {
	a.uiPersistWriteMu.Lock()
	defer a.uiPersistWriteMu.Unlock()
	a.uiPersistMu.Lock()
	if a.shuttingDown || a.shuttingDownFlag.Load() || a.uiPersistClosed || a.uiPersistSuspend > 0 || a.uiPersistGen != gen || a.sidebarPersistDTO == nil {
		a.uiPersistMu.Unlock()
		return
	}
	a.sidebarPersistTimer = nil
	a.uiPersistGen++
	writeGen := a.uiPersistGen
	dto := *a.sidebarPersistDTO
	expectedVer := a.sidebarPersistVer
	hasExpectedVer := a.sidebarPersistHasVer
	baseRaw := a.sidebarPersistBaseRaw
	baseOK := a.sidebarPersistBaseOK
	baseKnown := a.sidebarPersistBaseKnown
	a.uiPersistMu.Unlock()
	if err := a.writeSnapshottedUIState(dto, expectedVer, hasExpectedVer, baseRaw, baseOK, baseKnown, writeGen, false); err != nil && !errors.Is(err, store.ErrSettingsConflict) {
		log.Printf("kankan: 保存界面设置失败: %v", err)
	}
}

// cancelUIStatePersist drops any pending debounced snapshot and invalidates
// in-flight timer callbacks.
func (a *app) cancelUIStatePersist() {
	a.uiPersistMu.Lock()
	a.stopSidebarPersistTimerLocked()
	a.uiPersistGen++
	a.sidebarPersistDTO = nil
	a.sidebarPersistHasVer = false
	a.uiPersistMu.Unlock()
}

func (a *app) cancelSidebarWidthPersist() {
	a.cancelUIStatePersist()
}

// suspendUIStatePersist pauses any pending debounced persist timer, drains any
// in-flight UI-state SQLite write, and blocks new UI preference writes until a
// matching resumeUIStatePersist call completes. Used across backup restore so a
// concurrent edit cannot overwrite the restored blob before the UI reloads it,
// while still preserving pending changes if the import fails.
func (a *app) suspendUIStatePersist() {
	a.uiPersistWriteMu.Lock()
	defer a.uiPersistWriteMu.Unlock()
	a.uiPersistMu.Lock()
	a.uiPersistSuspend++
	a.stopSidebarPersistTimerLocked()
	a.uiPersistGen++
	a.uiPersistMu.Unlock()
}

// resumeUIStatePersist releases one suspendUIStatePersist guard. Pass
// discardPending=true after a successful restore so stale pre-restore snapshots
// are dropped; pass discardPending=false on failure so any pending settings
// edit still persists.
func (a *app) resumeUIStatePersist(discardPending bool) {
	a.uiPersistMu.Lock()
	defer a.uiPersistMu.Unlock()
	if a.uiPersistSuspend > 0 {
		a.uiPersistSuspend--
	}
	if discardPending {
		a.stopSidebarPersistTimerLocked()
		a.uiPersistGen++
		a.sidebarPersistDTO = nil
		a.sidebarPersistHasVer = false
		return
	}
	if a.uiPersistSuspend == 0 && !a.shuttingDown && !a.shuttingDownFlag.Load() && !a.uiPersistClosed && a.sidebarPersistDTO != nil {
		a.uiPersistGen++
		a.stopSidebarPersistTimerLocked()
		a.armUIStatePersistTimerLocked()
	}
}

// flushUIStatePersist writes any pending debounced UI state immediately and returns only
// after the write commits. Shutdown passes closed=true: it marks the app as
// shutting down and seals the persistence gate, draining any write already in
// flight under uiPersistWriteMu so no timer, drag frame, or explicit save can
// touch the store after this returns.
func (a *app) flushUIStatePersist(closed bool) error {
	a.uiPersistWriteMu.Lock()
	defer a.uiPersistWriteMu.Unlock()
	a.uiPersistMu.Lock()
	if a.uiPersistClosed || (!closed && a.uiPersistSuspend > 0) {
		a.uiPersistMu.Unlock()
		return nil
	}
	a.stopSidebarPersistTimerLocked()
	a.uiPersistGen++
	writeGen := a.uiPersistGen
	if closed {
		a.shuttingDown = true
		a.shuttingDownFlag.Store(true)
		a.uiPersistClosed = true
	}
	var dto *persistedSettingsDTO
	var expectedVer uint64
	var hasExpectedVer bool
	var baseRaw string
	var baseOK, baseKnown bool
	if a.uiPersistSuspend == 0 && a.sidebarPersistDTO != nil {
		cp := *a.sidebarPersistDTO
		dto = &cp
		expectedVer = a.sidebarPersistVer
		hasExpectedVer = a.sidebarPersistHasVer
		baseRaw = a.sidebarPersistBaseRaw
		baseOK = a.sidebarPersistBaseOK
		baseKnown = a.sidebarPersistBaseKnown
	}
	var volumeOnly float64
	hasVolumeOnly := false
	if closed && dto == nil && a.shutdownVolumeMerge != nil {
		// No revisioned snapshot survived to the closing flush. Reload the
		// latest persisted settings and merge only the pending volume instead
		// of pairing stale in-memory settings with the current revision.
		volumeOnly = *a.shutdownVolumeMerge
		hasVolumeOnly = true
	}
	if closed {
		a.sidebarPersistDTO = nil
		a.sidebarPersistHasVer = false
	}
	a.uiPersistMu.Unlock()

	var err error
	var lang string
	switch {
	case dto != nil:
		lang = dto.Language
		err = a.writeSnapshottedUIState(*dto, expectedVer, hasExpectedVer, baseRaw, baseOK, baseKnown, writeGen, closed)
	case hasVolumeOnly:
		err = a.writeVolumeOnlyUIState(volumeOnly)
	}
	if errors.Is(err, store.ErrSettingsConflict) {
		return nil
	}
	if err != nil {
		log.Printf("kankan: 保存界面设置失败: %v", err)
		if !closed {
			a.dispatchUI(0, func() {
				a.setNotice(i18n.T(lang, "保存设置失败：")+err.Error(), true)
			})
		}
	}
	return err
}

func (a *app) persistQuickPlayHistory() error {
	if a.store == nil {
		return nil
	}
	data, err := json.Marshal(a.quickPlayHistory)
	if err != nil {
		return err
	}
	return a.store.SetSetting(kvKeyQuickPlayHist, string(data))
}

func (a *app) persistLocalVideoHistory() error {
	if a.store == nil {
		return nil
	}
	data, err := json.Marshal(a.localVideoHistory)
	if err != nil {
		return err
	}
	return a.store.SetSetting(kvKeyLocalVideoHist, string(data))
}

type windowHooks struct {
	dispatch               func(func())
	dispatchSync           func(func()) bool
	mainWin                func() *mygo.Window
	playerWin              func() *mygo.Window
	quickWin               func() *mygo.Window
	mainWinGen             func() uint64
	quickWinGen            func() uint64
	openPlayer             func()
	openPlayerInfo         func()
	openPlayerEPG          func()
	openPlayerCast         func()
	closePlayerCompanions  func()
	togglePlayerFullScreen func()
	togglePlayerMiniMode   func()
	openQuick              func()
	closeQuick             func()
	openSettings           func()
	openScan               func()
	closeScan              func()
	openBrowser            func()
	closeBrowser           func()
	openSplit              func()
	closeSplit             func()
	openConfigForm         func(title string)
	closeConfigForm        func()
	focusMain              func()
	// Optional per-window hooks. They are nil-safe: callers fall back to the main
	// window, the plain dispatcher, or a no-op when unbound.
	settingsWin     func() *mygo.Window
	setPlayerTitle  func(string)
	dispatchUI      func(uiChange, func())
	dispatchUIQuiet func(func() uiChange)
}

func (a *app) setWindowHooks(h windowHooks) {
	a.dispatchMu.Lock()
	a.dispatchFn = h.dispatch
	a.dispatchSyncFn = h.dispatchSync
	a.mainWinFn = h.mainWin
	a.playerWinFn = h.playerWin
	a.quickWinFn = h.quickWin
	a.mainWinGenFn = h.mainWinGen
	a.quickWinGenFn = h.quickWinGen
	a.openPlayerFn = h.openPlayer
	a.openPlayerInfoFn = h.openPlayerInfo
	a.openPlayerEPGFn = h.openPlayerEPG
	a.openPlayerCastFn = h.openPlayerCast
	a.closePlayerCompanionsFn = h.closePlayerCompanions
	a.togglePlayerFullScreenFn = h.togglePlayerFullScreen
	a.togglePlayerMiniModeFn = h.togglePlayerMiniMode
	a.openQuickFn = h.openQuick
	a.closeQuickFn = h.closeQuick
	a.openSettingsFn = h.openSettings
	a.openScanFn = h.openScan
	a.closeScanFn = h.closeScan
	a.openBrowserFn = h.openBrowser
	a.closeBrowserFn = h.closeBrowser
	a.openSplitFn = h.openSplit
	a.closeSplitFn = h.closeSplit
	a.openConfigFormFn = h.openConfigForm
	a.closeConfigFormFn = h.closeConfigForm
	a.focusMainFn = h.focusMain
	a.settingsWinFn = h.settingsWin
	a.setPlayerTitleFn = h.setPlayerTitle
	a.dispatchUIFn = h.dispatchUI
	a.dispatchUIQuietFn = h.dispatchUIQuiet
	a.dispatchMu.Unlock()
}

func (a *app) hasDispatcher() bool {
	a.dispatchMu.RLock()
	has := a.dispatchFn != nil
	a.dispatchMu.RUnlock()
	return has
}

func (a *app) isLiveUI() bool {
	if a.enableAutoProbes {
		return true
	}
	a.dispatchMu.RLock()
	live := a.mainWinFn != nil
	a.dispatchMu.RUnlock()
	return live
}

func (a *app) dispatch(fn func()) {
	a.dispatchMu.RLock()
	d := a.dispatchFn
	a.dispatchMu.RUnlock()
	if d != nil {
		d(fn)
		return
	}
	fn()
}

func (a *app) dispatchSync(fn func()) bool {
	if fn == nil || a.isShuttingDown() {
		return false
	}
	a.dispatchMu.RLock()
	d := a.dispatchSyncFn
	a.dispatchMu.RUnlock()
	if d != nil {
		return d(fn)
	}
	return runDispatchCallback(fn)
}

func (a *app) mainWindow() *mygo.Window {
	a.dispatchMu.RLock()
	fn := a.mainWinFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		return fn()
	}
	return nil
}

// currentPlayerWindow returns the live player window when the window manager
// has bound the hook, so the AirPlay route picker can anchor to it. It stays
// nil in headless tests, where callers fall back to the DLNA path.
func (a *app) currentPlayerWindow() *mygo.Window {
	a.dispatchMu.RLock()
	fn := a.playerWinFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		return fn()
	}
	return nil
}

func (a *app) quickWindow() *mygo.Window {
	a.dispatchMu.RLock()
	fn := a.quickWinFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		return fn()
	}
	return nil
}

func (a *app) currentMainWinGen() uint64 {
	a.dispatchMu.RLock()
	fn := a.mainWinGenFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		return fn()
	}
	return 0
}

func (a *app) currentQuickWinGen() uint64 {
	a.dispatchMu.RLock()
	fn := a.quickWinGenFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		return fn()
	}
	return 0
}

func (a *app) focusMainWindow() {
	a.dispatchMu.RLock()
	fn := a.focusMainFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn()
	}
}

// chromeHiddenDedup remembers the last chrome-hidden state a native surface
// forwarded, so the player window can call SetChromeHidden on every painted
// frame without paying a main-thread Swift FFI hop per frame for a state that
// did not change (BUG-084). The zero value means "nothing forwarded yet", so
// the first call of either polarity always passes through.
//
// It lives here rather than beside a single platform's surface because every
// native surface that can hide window chrome carries one, and the dedup rule is
// the same on all of them.
type chromeHiddenDedup struct {
	last atomic.Int32 // 0 = unset, 1 = shown, 2 = hidden
}

const (
	chromeHiddenShown  int32 = 1
	chromeHiddenActive int32 = 2
)

// SwapState records want and reports whether it differs from the state already
// held. A caller that gets false must not forward the value.
func (d *chromeHiddenDedup) SwapState(hidden bool) bool {
	want := chromeHiddenShown
	if hidden {
		want = chromeHiddenActive
	}
	return d.last.Swap(want) != want
}

// State returns the recorded state for tests: 0 unset, 1 shown, 2 hidden.
func (d *chromeHiddenDedup) State() int32 {
	return d.last.Load()
}

// settingsWindow returns the live Settings window when the window manager has
// bound the hook, falling back to the main window so title/dialog parents keep
// working on builds that predate the dedicated hook.
func (a *app) settingsWindow() *mygo.Window {
	a.dispatchMu.RLock()
	fn := a.settingsWinFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		if w := fn(); w != nil {
			return w
		}
	}
	return a.mainWindow()
}

// setPlayerWindowTitle retitles the native player window when the hook is bound;
// otherwise it is a safe no-op.
func (a *app) setPlayerWindowTitle(title string) {
	a.dispatchMu.RLock()
	fn := a.setPlayerTitleFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn(title)
	}
}

func (a *app) openQuickPlayWindow() {
	a.quickPlayError = ""
	a.dispatchMu.RLock()
	fn := a.openQuickFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (a *app) closeQuickPlayWindow() {
	a.dispatchMu.RLock()
	fn := a.closeQuickFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (a *app) openSettingsWindow() {
	a.dispatchMu.RLock()
	fn := a.openSettingsFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (a *app) hasScanWindow() bool {
	a.dispatchMu.RLock()
	has := a.openScanFn != nil
	a.dispatchMu.RUnlock()
	return has
}

func (a *app) openScanWindow() {
	a.dispatchMu.RLock()
	fn := a.openScanFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (a *app) closeScanWindow() {
	a.dispatchMu.RLock()
	fn := a.closeScanFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn()
	}
}

// openBrowserWindow opens the built-in sniffer browser when browser_window.go
// has wired its hook; otherwise it is a safe no-op.
func (a *app) openBrowserWindow() {
	a.dispatchMu.RLock()
	fn := a.openBrowserFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn()
	}
}

// openSplitWindow opens the multi-view split-screen window when split_window.go
// has wired its hook; otherwise it is a safe no-op.
func (a *app) openSplitWindow() {
	a.dispatchMu.RLock()
	fn := a.openSplitFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (a *app) hasConfigFormWindow() bool {
	a.dispatchMu.RLock()
	has := a.openConfigFormFn != nil
	a.dispatchMu.RUnlock()
	return has
}

func (a *app) currentConfigFormWindow() *mygo.Window {
	v, ok := windowManagers.Load(a)
	if !ok {
		return nil
	}
	m := v.(*windowManager)
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.configFormWin
}

func (a *app) openConfigFormWindow(title string) {
	a.dispatchMu.RLock()
	fn := a.openConfigFormFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn(title)
	}
}

func (a *app) closeConfigFormWindow() {
	a.dispatchMu.RLock()
	fn := a.closeConfigFormFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (a *app) hasPlayerCompanionWindows() bool {
	a.dispatchMu.RLock()
	has := a.openPlayerInfoFn != nil
	a.dispatchMu.RUnlock()
	return has
}

func (a *app) openPlayerInfoWindow() {
	a.dispatchMu.RLock()
	fn := a.openPlayerInfoFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (a *app) openPlayerEPGWindow() {
	a.dispatchMu.RLock()
	fn := a.openPlayerEPGFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (a *app) openPlayerCastWindow() {
	a.dispatchMu.RLock()
	fn := a.openPlayerCastFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (a *app) openChannelInPlayer(ch model.Channel, playlist []model.Channel, idx int) {
	// An explicit user playback request outranks any deferred startup auto-play.
	a.noteLaunchIntent()
	a.openChannelInPlayerFromConfig(a.activeConfigID, ch, playlist, idx)
}

// maybePlayOnLaunch performs the APTV Ch. 13.1 startup auto-play once per process.
// It returns true when a channel was handed to the player. Empty sources are
// treated as a graceful no-op so a fresh install never blocks startup.
func (a *app) maybePlayOnLaunch() bool {
	if !a.settings.playOnLaunch || a.startupAutoPlayed {
		return false
	}
	a.startupAutoPlayed = true
	a.startupAutoPlayWaiting = false
	// A deep link or restore may already have opened a channel before the main
	// window became ready; never clobber that session.
	if a.player.sessionActive {
		return false
	}

	play := func(cfgID string, ch model.Channel) bool {
		if ch == nil {
			return false
		}
		a.openChannelInPlayerFromConfig(cfgID, ch, []model.Channel{ch}, 0)
		return true
	}

	switch a.settings.launchPlaySource {
	case "recently":
		if len(a.recentPlayed) == 0 {
			return false
		}
		rec := a.recentPlayed[0]
		// History entries that carry no config are standalone: never borrow the
		// active config, whose missing/broken proxy could block their playback.
		return play(rec.ConfigID, rec.Channel)
	case "favorite":
		if len(a.favorites) == 0 {
			return false
		}
		// Favorites are standalone entries; an unrelated active config's proxy
		// policy must not leak into their launch.
		return play("", a.favorites[0].Channel)
	case "config":
		cfg := a.activeConfig()
		if cfg == nil {
			return false
		}
		if a.store != nil && !a.channelsLoaded[cfg.ID] {
			if a.activeChannelLoad != nil && a.activeChannelLoad.err == nil {
				a.startupAutoPlayed = false
				a.startupAutoPlayWaiting = true
			}
			return false
		}
		playlist, idx := a.startupConfigPlaylist(cfg)
		if idx < 0 {
			return false
		}
		a.openChannelInPlayerFromConfig(cfg.ID, playlist[idx], playlist, idx)
		return true
	default:
		return false
	}
}

// launchAutoPlayGraceWindow delays the cold-start auto-play past the window in
// which MyGo delivers launch URLs/files right after WhenReady, so an explicit
// intent the user asked for always wins over the settings default.
const launchAutoPlayGraceWindow = 150 * time.Millisecond

// nextLaunchIntent records that an explicit launch file/URL (or a user playback
// request) already chose media, cancels any pending CLI file-metadata probe,
// and returns the new monotonic playback-intent generation.
func (a *app) nextLaunchIntent() uint64 {
	a.launchIntentHandled.Store(true)
	gen := a.playbackIntentGen.Add(1)
	a.cancelPendingLaunchFiles()
	return gen
}

// noteLaunchIntent records that an explicit launch file/URL (or a user playback
// request) already chose media.
func (a *app) noteLaunchIntent() {
	_ = a.nextLaunchIntent()
}

func (a *app) cancelPendingLaunchFiles() {
	a.launchFileCancelMu.Lock()
	cancel := a.launchFileCancel
	a.launchFileCancel = nil
	a.launchFileCancelGen = 0
	a.launchFileCancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (a *app) setLaunchFileCancel(gen uint64, cancel context.CancelFunc) {
	a.launchFileCancelMu.Lock()
	prev := a.launchFileCancel
	a.launchFileCancel = cancel
	a.launchFileCancelGen = gen
	a.launchFileCancelMu.Unlock()
	if prev != nil {
		prev()
	}
}

func (a *app) clearLaunchFileCancel(gen uint64, cancel context.CancelFunc) {
	a.launchFileCancelMu.Lock()
	if a.launchFileCancelGen == gen {
		a.launchFileCancel = nil
		a.launchFileCancelGen = 0
	}
	a.launchFileCancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// hasPlayerSession reports whether the player already holds a channel or an
// in-flight load, even before playback starts, so a deferred startup auto-play
// never replaces an explicit launch that is still starting up.
func (a *app) hasPlayerSession() bool {
	return a.player.sessionActive || a.player.channel != nil || a.player.loading || a.player.loadCancel != nil
}

// autoPlayOnLaunchIfIdle is the deferred cold-start auto-play decision: explicit
// launch intents and any existing player session always win over autoplay.
func (a *app) autoPlayOnLaunchIfIdle() bool {
	if a.launchIntentHandled.Load() || a.hasPlayerSession() {
		return false
	}
	return a.maybePlayOnLaunch()
}

// scheduleLaunchAutoPlay defers the one-shot startup auto-play long enough for
// OnOpenURL/OnOpenFile deliveries to mark their explicit intent first.
func (a *app) scheduleLaunchAutoPlay() {
	if !a.settings.playOnLaunch || !a.hasDispatcher() {
		return
	}
	time.AfterFunc(launchAutoPlayGraceWindow, func() {
		a.dispatch(func() {
			if a.isShuttingDown() {
				return
			}
			a.autoPlayOnLaunchIfIdle()
		})
	})
}

func (a *app) bumpConfigRev(id string) {
	if a.configRevs == nil {
		a.configRevs = make(map[string]uint64)
	}
	a.configRevs[id]++
	a.configsViewRev++
}

func isConfigRefreshable(cfg *model.Config) bool {
	if cfg == nil || cfg.Archive {
		return false
	}
	switch cfg.Type {
	case model.ConfigTypeRemote, model.ConfigTypeMerge, model.ConfigTypeXtream, model.ConfigTypeStalker:
		return true
	default:
		return false
	}
}

func isConfigWritable(cfg *model.Config) bool {
	if cfg == nil {
		return false
	}
	return cfg.Type == model.ConfigTypeBlank || cfg.Type == model.ConfigTypeLocal
}

func (a *app) reloadFromStore() {
	if a.store == nil {
		return
	}
	var firstErr error
	if cfgs, err := a.store.ListConfigSummaries(); err == nil {
		// Cold start reads metadata only (Perf #1): the active config's channel
		// JSON is hydrated below, every other config on demand.
		a.channelsLoaded = make(map[string]bool, len(cfgs))
		for _, c := range cfgs {
			normalizeConfigSummary(c)
		}
		// A reload can replace a row with another snapshot using the same ID
		// and persisted revision. Invalidate readers and jobs holding the old
		// in-memory generation before publishing the replacement catalog.
		for _, c := range a.configs {
			a.bumpConfigRev(c.ID)
		}
		a.setConfigs(cfgs)
	} else if firstErr == nil {
		firstErr = err
	}
	if err := a.reloadFavoritesFromStore(); err != nil && firstErr == nil {
		firstErr = err
	}
	maxRec := int(a.settings.recentlyMax)
	if maxRec < 1 {
		maxRec = 10
	}
	if rec, err := a.store.ListRecentlyPlayed(maxRec); err == nil {
		a.recentPlayed = rec
		a.recentPlayedRev++
	} else if firstErr == nil {
		firstErr = err
	}
	if proxies, err := a.store.ListUserProxies(); err == nil {
		a.userProxies = proxies
		// Named global proxy selection resolves against the freshly loaded list;
		// legacy customProxyAddr remains the fallback when it no longer exists.
		a.applySelectProxySetting()
	} else if firstErr == nil {
		firstErr = err
	}
	if firstErr != nil {
		a.setNotice(i18n.T(a.settings.language, "读取本地数据异常：")+firstErr.Error(), true)
	}
	a.reconcileActiveConfig()
}

// normalizeConfigSummary applies metadata-only defaults to a lazily listed
// config without letting NormalizeDefaults' channel-derived fields collapse the
// persisted channel count to zero.
func normalizeConfigSummary(cfg *model.Config) {
	if cfg == nil {
		return
	}
	count := cfg.ChannelCount
	categories := cfg.CategoryList
	cfg.NormalizeDefaults()
	cfg.ChannelCount = count
	cfg.CategoryList = categories
}

// markConfigChannelsLoaded records that id's in-memory channel slice is complete.
func (a *app) markConfigChannelsLoaded(id string) {
	if a.store == nil || strings.TrimSpace(id) == "" {
		return
	}
	if a.channelsLoaded == nil {
		a.channelsLoaded = make(map[string]bool)
	}
	a.channelsLoaded[id] = true
}

// ensureConfigChannelsLoaded hydrates one config's channels from SQLite the first
// time the UI needs them. It reports whether channels are available; without a
// store every config is already fully in memory.
func (a *app) ensureConfigChannelsLoaded(id string) bool {
	return a.ensureConfigChannelsLoadedErr(id) == nil
}

// errStoreRestorePending marks store reads/writes refused by the gap between a
// backup restore's SQLite commit and the UI-thread reload that applies it.
// Callers that were admitted before the restore abort silently instead of
// reporting the old snapshot as a read failure.
var errStoreRestorePending = &storeRestorePendingError{message: "store restore pending"}

type storeRestorePendingError struct{ message string }

func (e *storeRestorePendingError) Error() string { return e.message }

func (e *storeRestorePendingError) Is(target error) bool { return target == errStoreRestorePending }

// ensureConfigChannelsLoadedErr is ensureConfigChannelsLoaded with the store read
// error kept: callers that are about to write the config must abort instead of
// snapshotting a metadata-only summary whose Channels are still empty.
func (a *app) ensureConfigChannelsLoadedErr(id string) error {
	if a.store == nil {
		if a.findConfigByID(id) == nil {
			return fmt.Errorf("配置不存在：%s", id)
		}
		return nil
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("配置不存在：%s", id)
	}
	if a.channelsLoaded[id] {
		return nil
	}
	cfg := a.findConfigByID(id)
	if cfg == nil {
		return fmt.Errorf("配置不存在：%s", id)
	}
	finish, err := a.beginUIStoreBarrier("")
	if err != nil {
		return err
	}
	defer finish()
	// The barrier's admission check and this read can straddle a restore that
	// committed in between: the pre-restore in-memory config must not hydrate
	// from the restored rows. The pending flag is set before the commit and
	// cleared only by the UI reload, so it is visible here whenever the restore
	// got ahead of this reader (Codex Lane 5 #5).
	if a.storeRestorePending.Load() {
		return &storeRestorePendingError{message: a.locText("正在导入...")}
	}
	fresh, err := a.store.GetConfig(id)
	if err != nil {
		return err
	}
	fresh.NormalizeDefaults()
	// Preserve the selection flag the sidebar reconciliation already settled on.
	fresh.Selected = cfg.Selected
	if cfg.Rev != fresh.Rev {
		a.bumpConfigRev(id)
	} else if cfg.Title != fresh.Title || cfg.RemoteURL != fresh.RemoteURL || cfg.Archive != fresh.Archive {
		a.configsViewRev++
	}
	*cfg = *fresh
	a.markConfigChannelsLoaded(id)
	return nil
}

type configChannelLoad struct {
	config *model.Config
	id     string
	rev    int64
	memRev uint64
}

func (a *app) captureConfigChannelLoad(cfg *model.Config) configChannelLoad {
	return configChannelLoad{config: cfg, id: cfg.ID, rev: cfg.Rev, memRev: a.configRevs[cfg.ID]}
}

func (a *app) configChannelLoadCurrent(load configChannelLoad) bool {
	cur := a.findConfigByID(load.id)
	return cur != nil && cur == load.config && !cur.Archive && cur.Rev == load.rev && a.configRevs[load.id] == load.memRev
}

type activeConfigChannelLoad struct {
	target configChannelLoad
	epoch  uint64
	err    error
}

type configChannelLoadScope uint8

const (
	configLoadForSelection configChannelLoadScope = iota
	configLoadForTarget
)

// loadConfigChannelsAsync loads missing snapshots while the store generation
// and target revisions match. Selection-scoped loads also follow the active view.
func (a *app) loadConfigChannelsAsync(configs []*model.Config, scope configChannelLoadScope, done func(current bool, err error)) bool {
	if a.store == nil || !a.hasDispatcher() {
		return false
	}
	type readJob struct {
		target configChannelLoad
		fresh  *model.Config
		needed bool
		err    error
	}
	jobs := make([]readJob, 0, len(configs))
	needed := false
	for _, cfg := range configs {
		read := !a.channelsLoaded[cfg.ID]
		needed = needed || read
		jobs = append(jobs, readJob{target: a.captureConfigChannelLoad(cfg), needed: read})
	}
	if !needed || a.isShuttingDown() || !a.beginStoreWrite() {
		return false
	}
	epoch, selected := a.selectionEpoch, a.activeConfigID
	st, ctx := a.store, a.baseContext()
	// Capture the epoch this loader may hydrate under before any restore could
	// move it, then re-read the gap flag. The flag is set before the restore
	// commits and bumps the epoch and is cleared only by the UI-thread reload,
	// which cannot interleave with this UI-thread helper, so observing it false
	// here proves the captured epoch still describes the in-memory configs.
	storeEpoch := a.storeEpoch.Load()
	if a.storeRestorePending.Load() {
		a.endStoreWrite()
		return false
	}
	go func() {
		defer a.endStoreWrite()
		for i := range jobs {
			job := &jobs[i]
			if !job.needed || ctx.Err() != nil {
				continue
			}
			job.fresh, job.err = a.readConfigForEpoch(st, storeEpoch, job.target.id)
			if job.err == nil {
				if job.fresh.ID != job.target.id || job.fresh.Archive || job.fresh.Rev < job.target.rev {
					job.err = store.ErrConfigConflict
				} else {
					job.fresh.NormalizeDefaults()
				}
			}
		}
		a.dispatchConfigLoad(func() {
			// A restore that committed while the reads were in flight may have
			// already published its rows; installing them under the pre-restore
			// in-memory configs would mix two snapshots. The epoch check below
			// covers a commit that bumped it; the explicit gap check covers the
			// commit→UI-reload window before applyRestoredBackupState runs.
			if a.isShuttingDown() || a.storeRestorePending.Load() || ctx.Err() != nil || a.store != st || a.storeEpoch.Load() != storeEpoch ||
				(scope == configLoadForSelection && (a.selectionEpoch != epoch || a.activeConfigID != selected)) {
				done(false, nil)
				return
			}
			for _, job := range jobs {
				if !a.configChannelLoadCurrent(job.target) {
					done(false, nil)
					return
				}
			}
			var firstErr error
			for _, job := range jobs {
				if !job.needed || a.channelsLoaded[job.target.id] {
					continue
				}
				if job.err != nil {
					if firstErr == nil {
						firstErr = job.err
					}
				} else {
					a.installConfigChannels(job.target.id, job.target.rev, job.fresh)
				}
			}
			done(true, firstErr)
		})
	}()
	return true
}

// ensureMergeMembersLoaded hydrates a merge config's members so merge builds and
// dependency snapshots never run against summary-only configs. It returns the
// store read error of the first required member that could not be hydrated:
// building the merge from the remaining members would silently persist a partial
// playlist that drops the failed member's channels (P0 #1b).
func (a *app) ensureMergeMembersLoaded(cfg *model.Config) error {
	if a.store == nil {
		return nil
	}
	for _, member := range a.mergeConfigMembers(cfg) {
		if err := a.ensureConfigChannelsLoadedErr(member.ID); err != nil {
			return err
		}
	}
	return nil
}

func (a *app) mergeConfigMembers(cfg *model.Config) []*model.Config {
	if cfg == nil || cfg.Type != model.ConfigTypeMerge {
		return nil
	}
	var members []*model.Config
	for _, id := range cfg.MergeSourceIDs {
		member := a.findConfigByID(id)
		if member != nil && !member.Archive && member.Type != model.ConfigTypeMerge {
			members = append(members, member)
		}
	}
	return members
}

func (a *app) reloadFavoritesFromStore() error {
	if a.store == nil {
		return nil
	}
	favs, err := a.store.ListFavorites()
	if err != nil {
		return err
	}
	a.favorites = favs
	a.favoritesRev++
	a.rebuildFavoriteIndex()
	return nil
}

func (a *app) refreshFavoritesAsync() {
	if a.isShuttingDown() {
		return
	}
	if a.store == nil {
		a.setNoticeFor(winScopeMain, i18n.T(a.settings.language, "收藏列表已刷新"), false)
		return
	}
	st, epoch := a.store, a.storeEpoch.Load()
	startRev := a.favoritesRev
	if !a.beginStoreWrite() {
		return
	}
	go func() {
		var favs []model.Favorite
		var err error
		read := func() bool {
			defer a.endStoreWrite()
			a.storeRestoreMu.RLock()
			defer a.storeRestoreMu.RUnlock()
			if a.storeEpoch.Load() != epoch || a.isShuttingDown() {
				return false
			}
			favs, err = st.ListFavorites()
			return true
		}
		if !read() {
			return
		}
		a.dispatch(func() {
			if a.storeEpoch.Load() != epoch || a.isShuttingDown() {
				return
			}
			if err != nil {
				// Feedback belongs to the Main window that started the refresh;
				// scoping prevents another focused window from stealing it (P1).
				a.setNoticeFor(winScopeMain, i18n.T(a.settings.language, "刷新收藏列表失败：")+err.Error(), true)
				return
			}
			if a.favoritesRev != startRev {
				// Newer favorite mutation already applied in memory; discard stale snapshot.
				return
			}
			a.favorites = favs
			a.rebuildFavoriteIndex()
			// The snapshot replaced every per-window favorites projection, and favoritesRev
			// is what those projections and the memoized favorite lookups key on. Without
			// the bump the pages kept painting the list read at the previous rev, so a
			// refresh that brought in new favorites showed nothing (BUG-175).
			a.favoritesRev++
			a.publishUI(changeCatalog)
			a.setNoticeFor(winScopeMain, i18n.T(a.settings.language, "收藏列表已刷新"), false)
		})
	}()
}

func (a *app) setActiveConfigID(id string) {
	if a.activeConfigID != id {
		a.activeConfigID = id
		a.pagesExtra().resetHomeSortAndFilters()
		a.clearManualPreviewKeys()
	}
}

// adoptActiveConfig records the active config settled by store reconciliation
// and starts loading its channels if it was listed as a summary.
func (a *app) adoptActiveConfig(id string) {
	a.setActiveConfigID(id)
	a.activeConfig()
}

func (a *app) reconcileActiveConfig() {
	if cur := a.findConfigByID(a.activeConfigID); cur != nil && !cur.Archive {
		a.activeConfig()
		return
	}
	a.setActiveConfigID("")
	for _, c := range a.configs {
		if c.Selected && !c.Archive {
			a.adoptActiveConfig(c.ID)
			return
		}
	}
}

func (a *app) rebuildFavoriteIndex() {
	idx := make(map[string]bool, len(a.favorites))
	for _, f := range a.favorites {
		idx[f.Key] = true
		if f.Channel != nil {
			idx[f.Channel.Key()] = true
		}
	}
	a.favoriteKeys = idx
	clear(a.favoriteLookup)
}

// setConfigs publishes the ordered list and its ID index together on the UI thread.
func (a *app) setConfigs(configs []*model.Config) {
	index := make(map[string]*model.Config, len(configs))
	for _, cfg := range configs {
		if index[cfg.ID] == nil {
			index[cfg.ID] = cfg
		}
	}
	a.configs = configs
	a.configsByID = index
	a.configsViewRev++
	a.updateAutoRefreshAvailability()
	if state, ok := pagesExtraByApp.Load(a); ok {
		lowered := state.(*pagesExtraState).loweredChannels
		for id, entry := range lowered {
			if index[id] != entry.key.config {
				delete(lowered, id)
			}
		}
	}
}

func (a *app) findConfigByID(id string) *model.Config {
	if a.configsByID != nil {
		return a.configsByID[id]
	}
	for _, cfg := range a.configs {
		if cfg.ID == id {
			return cfg
		}
	}
	return nil
}

// activeConfig returns the explicitly selected non-archived configuration, or nil if none is applied.
func (a *app) activeConfig() *model.Config {
	cfg := a.findConfigByID(a.activeConfigID)
	if cfg == nil || cfg.Archive {
		return nil
	}
	if a.store != nil && !a.channelsLoaded[cfg.ID] {
		if !a.hasDispatcher() {
			a.ensureConfigChannelsLoaded(cfg.ID)
		} else {
			target := a.captureConfigChannelLoad(cfg)
			epoch := a.selectionEpoch
			load := a.activeChannelLoad
			if load == nil || load.target != target || load.epoch != epoch {
				load = &activeConfigChannelLoad{target: target, epoch: epoch}
				a.activeChannelLoad = load
				if !a.loadConfigChannelsAsync([]*model.Config{cfg}, configLoadForSelection, func(current bool, err error) {
					if a.activeChannelLoad != load {
						return
					}
					if current && err != nil {
						load.err = err
					} else {
						a.activeChannelLoad = nil
					}
					if a.startupAutoPlayWaiting {
						a.startupAutoPlayWaiting = false
						if current && err == nil {
							a.autoPlayOnLaunchIfIdle()
						}
					}
					a.publishUI(changeCatalog | changeCatalogCards)
				}) {
					a.activeChannelLoad = nil
					a.startupAutoPlayWaiting = false
				}
			}
		}
	} else {
		a.activeChannelLoad = nil
	}
	return cfg
}

func (a *app) selectConfig(id string) error {
	return a.selectConfigWithPageSelection(id, false)
}

func (a *app) selectConfigWithPageSelection(id string, keepPageSelection bool) error {
	const errorPrefix = "切换配置失败："
	if id != "" {
		cfg := a.findConfigByID(id)
		if cfg == nil {
			err := errors.New(a.locText("配置不存在"))
			a.setNotice(a.locText(errorPrefix)+err.Error(), true)
			return err
		}
		if cfg.Archive {
			err := errors.New(a.locText("已归档的配置不能应用"))
			a.setNotice(a.locText(errorPrefix)+err.Error(), true)
			return err
		}
	}
	finish, err := a.beginUIStoreWrite(errorPrefix)
	if err != nil {
		return err
	}
	defer finish()
	a.selectionCommitMu.Lock()
	if a.store != nil {
		if err := a.store.SelectConfig(id); err != nil {
			a.selectionCommitMu.Unlock()
			a.setNotice(a.locText(errorPrefix)+err.Error(), true)
			return err
		}
	}
	a.selectionCommitSeq.Add(1)
	a.selectionCommitMu.Unlock()
	a.selectionEpoch++
	a.activeChannelLoad = nil
	a.setActiveConfigID(id)
	if keepPageSelection {
		a.resetActiveConfigChannelFocus()
	} else {
		a.resetActiveConfigViewState()
	}
	// The batch-move sheet holds channel IDs captured from the config that was
	// applied when it opened; switching configs would let its confirm act on a
	// stale projection, so close it instead of leaving a dead modal.
	a.closeBatchMoveDialog()
	for _, cfg := range a.configs {
		cfg.Selected = cfg.ID == id
	}
	a.activeConfig()
	// The applied playlist changed, so every other open window still paints the
	// previous one: the split picker, the Edit Config merge checkbox list and the
	// player's own config-bound chrome must repaint instead of serving stale rows
	// until the user touches them (BUG-072).
	a.publishUI(changeCatalog | changeCatalogCards | changeNavigation | changePlayerChrome)
	return nil
}

// applyCommittedNewConfig inserts an already-normalized, already-persisted new Config into
// in-memory state with zero cloning, zero re-normalization, and zero JSON marshaling.
func (a *app) applyCommittedNewConfig(cfg *model.Config, activate bool) {
	if existing := a.findConfigByID(cfg.ID); existing != nil {
		*existing = *cfg
	} else {
		a.setConfigs(append(a.configs, cfg))
	}
	// A freshly committed config always carries its own (possibly empty) channels.
	a.markConfigChannelsLoaded(cfg.ID)
	a.bumpConfigRev(cfg.ID)
	if activate {
		a.selectionEpoch++
		a.previewPaused = false
		a.setActiveConfigID(cfg.ID)
		a.selectedFilter = ""
		a.homeSelectedID = ""
		for _, c := range a.configs {
			c.Selected = c.ID == cfg.ID
		}
	} else {
		for _, c := range a.configs {
			c.Selected = c.ID == a.activeConfigID
		}
	}
}

// commitPreparedNewConfigAsync persists a pre-marshaled new Config off the UI thread and applies
// it in memory with minimal UI-thread work (zero cloning, normalization, or marshaling).
func (a *app) commitPreparedNewConfigAsync(prepared *store.PreparedConfigSave, onSuccess func(*model.Config), onError func(error)) {
	a.commitPreparedNewConfigWithDepsAsync(prepared, nil, onSuccess, onError)
}

// commitPreparedNewConfigWithDepsAsync atomically verifies expectedDeps (if any) and persists a
// pre-marshaled new Config off the UI thread in a single SQLite transaction.
func (a *app) commitPreparedNewConfigWithDepsAsync(prepared *store.PreparedConfigSave, expectedDeps map[string]store.ExpectedDepState, onSuccess func(*model.Config), onError func(error)) {
	a.commitPreparedNewConfigAndDispatch(prepared, expectedDeps, a.dispatch, onSuccess, onError)
}

func (a *app) commitPreparedNewConfigAndDispatch(prepared *store.PreparedConfigSave, expectedDeps map[string]store.ExpectedDepState, dispatchCompletion func(func()), onSuccess func(*model.Config), onError func(error)) {
	a.commitPreparedNewConfigForEpoch(a.storeEpoch.Load(), prepared, expectedDeps, dispatchCompletion, onSuccess, onError)
}

func (a *app) commitPreparedNewConfigForEpoch(epoch uint64, prepared *store.PreparedConfigSave, expectedDeps map[string]store.ExpectedDepState, dispatchCompletion func(func()), onSuccess func(*model.Config), onError func(error)) {
	a.commitPreparedNewConfigForEpochWithActivate(epoch, prepared, expectedDeps, false, dispatchCompletion, onSuccess, onError)
}

func (a *app) commitPreparedNewConfigForEpochWithActivate(epoch uint64, prepared *store.PreparedConfigSave, expectedDeps map[string]store.ExpectedDepState, activate bool, dispatchCompletion func(func()), onSuccess func(*model.Config), onError func(error)) {
	if a.storeEpoch.Load() != epoch {
		return
	}
	if a.storeRestorePending.Load() {
		if onError != nil {
			onError(errors.New(a.locText("正在导入...")))
		}
		return
	}
	if prepared == nil || prepared.Config == nil {
		if onError != nil {
			onError(fmt.Errorf("配置为空"))
		}
		return
	}
	// The named proxy this config was bound to when its fetch started may have been deleted
	// in Settings meanwhile. Re-resolve it on the UI thread against the live proxy list so a
	// deleted proxy is never resurrected by this commit (Round 56). SavePreparedConfigWithDeps
	// repeats the check inside its SQLite transaction for the window between here and the
	// write, and hands the persisted binding back on prepared.Config.
	prepared.Config.ProxyID = a.resolveNamedProxyChoice(prepared.Config.ProxyID)
	applyOnUI := func(shouldActivate bool) {
		a.applyCommittedNewConfig(prepared.Config, shouldActivate)
		if shouldActivate {
			a.activeChannelLoad = nil
			a.resetActiveConfigViewState()
			a.guideModalOpen = false
			a.publishUI(changeCatalog | changeCatalogCards | changeNavigation | changeModal)
			return
		}
		// A config committed without activation still appears in (or updates)
		// the sidebar, the Configs page, and every open group popover, so the
		// catalog publishes whether or not it became the applied one.
		a.publishUI(changeCatalog)
	}
	if a.store == nil {
		for depID, want := range expectedDeps {
			cur := a.findConfigByID(depID)
			exists := cur != nil
			if exists != want.Exists || (exists && (cur.Archive != want.Archive || cur.Rev != want.Rev)) {
				if onError != nil {
					onError(store.ErrConfigConflict)
				}
				return
			}
		}
		if a.findConfigByID(prepared.Config.ID) == nil {
			prepared.Config.Seq = a.nextConfigSeq()
		}
		prepared.Config.Selected = activate
		applyOnUI(activate)
		if onSuccess != nil {
			onSuccess(prepared.Config)
		}
		return
	}
	prepared.AutoAssignSeq = true
	prepared.Config.Selected = false
	st := a.store
	beforeWrite := a.testBeforeStoreWrite
	startSelEpoch := a.selectionEpoch
	startCommitSeq := a.selectionCommitSeq.Load()
	if !a.beginStoreWrite() {
		if onError != nil {
			onError(errors.New("应用正在退出"))
		}
		return
	}
	go func() {
		var saveErr error
		committedSelected := false
		func() {
			defer a.endStoreWrite()
			if beforeWrite != nil {
				beforeWrite()
			}
			a.storeRestoreMu.RLock()
			defer a.storeRestoreMu.RUnlock()
			if a.storeEpoch.Load() != epoch {
				return
			}
			if a.storeRestorePending.Load() {
				saveErr = errors.New(a.locText("正在导入..."))
				return
			}
			if activate {
				a.selectionCommitMu.Lock()
				if a.selectionCommitSeq.Load() == startCommitSeq {
					saveErr = st.SavePreparedAndSelectConfigWithDeps(prepared, expectedDeps)
					if saveErr == nil {
						committedSelected = true
						a.selectionCommitSeq.Add(1)
					}
				} else {
					// A newer manual selection already committed before this import reached
					// SQLite. Persist the imported config without overwriting that selection.
					saveErr = st.SavePreparedConfigWithDeps(prepared, expectedDeps)
				}
				a.selectionCommitMu.Unlock()
			} else {
				saveErr = st.SavePreparedConfigWithDeps(prepared, expectedDeps)
			}
		}()
		dispatchCompletion(func() {
			if a.storeEpoch.Load() != epoch {
				return
			}
			if saveErr != nil {
				if onError != nil {
					onError(saveErr)
				}
				return
			}
			if a.storeRestorePending.Load() {
				if onError != nil {
					onError(errors.New(a.locText("正在导入...")))
				}
				return
			}
			shouldActivate := committedSelected && a.selectionEpoch == startSelEpoch
			prepared.Config.Selected = shouldActivate
			applyOnUI(shouldActivate)
			if onSuccess != nil {
				onSuccess(prepared.Config)
			}
		})
	}()
}

// nextConfigSeq returns one greater than the highest existing Config.Seq (or 0 when empty)
// so newly appended configs always sort after existing ones even after earlier deletions.
func (a *app) nextConfigSeq() int {
	if len(a.configs) == 0 {
		return 0
	}
	maxSeq := a.configs[0].Seq
	for _, c := range a.configs[1:] {
		if c.Seq > maxSeq {
			maxSeq = c.Seq
		}
	}
	return maxSeq + 1
}

func (a *app) saveAndActivateConfig(cfg *model.Config, activate bool) error {
	if cfg == nil {
		return errors.New(a.locText("配置为空"))
	}
	if a.store != nil {
		finish, err := a.beginUIStoreBarrier("")
		if err != nil {
			return err
		}
		defer finish()
	}
	cp := cloneConfig(cfg)
	existing := a.findConfigByID(cp.ID)
	// A config listed as a lazy summary carries no channels in memory; a
	// metadata-only edit must not persist an empty channel set over SQLite.
	if a.store != nil && cp.ID != "" && len(cp.Channels) == 0 && !a.channelsLoaded[cp.ID] {
		fresh, err := a.store.GetConfig(cp.ID)
		if err == nil {
			cp.Channels = fresh.Channels
		} else if existing != nil || !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if cp.ID == "" {
		cp.ID = store.NewID("cfg")
		cp.Seq = a.nextConfigSeq()
	} else if existing == nil && cp.Seq == 0 && len(a.configs) > 0 {
		cp.Seq = a.nextConfigSeq()
	}
	cp.NormalizeDefaults()
	effectiveActivate := activate
	if existing := a.findConfigByID(cp.ID); existing != nil {
		cp.Seq = existing.Seq
	}
	if effectiveActivate {
		if cp.Archive {
			return errors.New(a.locText("已归档的配置不能设为当前应用配置"))
		}
		cp.Selected = true
	} else {
		// Preserve live active selection when saving edits/updates without activating.
		if existing := a.findConfigByID(cp.ID); existing != nil {
			cp.Selected = existing.Selected
		} else {
			cp.Selected = false
		}
	}
	if a.store != nil {
		p, pErr := store.PrepareConfigSave(cp)
		if pErr != nil {
			return pErr
		}
		if existing == nil {
			p.AutoAssignSeq = true
		}
		var err error
		if effectiveActivate {
			a.selectionCommitMu.Lock()
			err = a.store.SavePreparedAndSelectConfig(p)
			if err == nil {
				a.selectionCommitSeq.Add(1)
			}
			a.selectionCommitMu.Unlock()
		} else {
			err = a.store.SavePreparedConfig(p)
		}
		if err != nil {
			return err
		}
	}

	if existing := a.findConfigByID(cp.ID); existing != nil {
		*existing = *cp
	} else {
		a.setConfigs(append(a.configs, cp))
	}
	a.markConfigChannelsLoaded(cp.ID)
	a.bumpConfigRev(cp.ID)
	if effectiveActivate {
		a.selectionEpoch++
		a.previewPaused = false
		a.setActiveConfigID(cp.ID)
		a.selectedFilter = ""
		a.homeSelectedID = ""
		for _, c := range a.configs {
			c.Selected = c.ID == cp.ID
		}
	} else {
		a.reconcileActiveConfig()
	}
	cfg.ID = cp.ID
	cfg.Rev = cp.Rev
	return nil
}

// deleteListedConfigs snapshots the confirmed IDs. A later selection change
// owns the UI even if its callback arrives before this transaction's result.
func (a *app) deleteConfirmedConfigs(ids []string, targets []configDeleteTarget) {
	if len(ids) == 0 || len(ids) != len(targets) {
		return
	}
	for _, target := range targets {
		if !a.configDeleteTargetCurrent(target) {
			a.setNotice(a.locText("删除配置失败：")+store.ErrConfigConflict.Error(), true)
			return
		}
	}
	a.deleteListedConfigsWithTargets(ids, targets)
}

func (a *app) deleteListedConfigs(ids []string) {
	a.deleteListedConfigsWithTargets(ids, nil)
}

func (a *app) deleteListedConfigsWithTargets(ids []string, targets []configDeleteTarget) {
	if len(ids) == 0 {
		return
	}
	if a.store == nil {
		for _, id := range ids {
			_ = a.deleteConfig(id)
		}
		return
	}
	epoch := a.selectionEpoch
	storeEpoch := a.storeEpoch.Load()
	removed := make(map[string]bool, len(ids))
	for _, id := range ids {
		removed[id] = true
	}
	a.runStoreMutation(func(st *store.Store) func() {
		if a.storeEpoch.Load() != storeEpoch {
			return nil
		}
		for _, target := range targets {
			if rev, err := st.GetConfigRev(target.id); err != nil || rev != target.rev || storeEpoch != target.epoch {
				return func() { a.setNotice(a.locText("删除配置失败：")+store.ErrConfigConflict.Error(), true) }
			}
		}
		var nextID string
		var err error
		if batch, ok := any(st).(interface {
			DeleteConfigsAndReconcile([]string) (string, error)
		}); ok {
			nextID, err = batch.DeleteConfigsAndReconcile(ids)
		} else {
			// A single-row store cannot commit a multi-row request atomically.
			if len(ids) == 1 {
				nextID, err = st.DeleteConfigAndReconcile(ids[0])
			} else {
				err = errors.New("当前数据库版本不支持批量删除配置")
			}

		}
		var next *model.Config
		if err == nil && nextID != "" {
			next, _ = st.GetConfig(nextID)
			if next != nil {
				next.NormalizeDefaults()
			}
		}
		return func() {
			if err != nil {
				a.setNotice(a.locText("删除配置失败：")+err.Error(), true)
				return
			}
			prev := a.activeConfigID
			a.setConfigs(slices.DeleteFunc(a.configs, func(cfg *model.Config) bool { return removed[cfg.ID] }))
			for _, id := range ids {
				delete(a.channelsLoaded, id)
				delete(a.configsEditSelected, id)
				a.bumpConfigRev(id)
				a.closeModalsForDeletedConfig(id)
			}
			if epoch == a.selectionEpoch || removed[prev] {
				a.selectionEpoch++
				a.setActiveConfigID(nextID)
				if cur := a.findConfigByID(nextID); cur != nil && next != nil && cur.Rev <= next.Rev {
					next.Seq = cur.Seq
					*cur = *next
					a.markConfigChannelsLoaded(nextID)
					a.bumpConfigRev(nextID)
				}
				for _, cfg := range a.configs {
					cfg.Selected = cfg.ID == nextID
				}
			}
			if prev != a.activeConfigID {
				a.resetActiveConfigViewState()
			}
			if len(a.configs) == 0 {
				a.configsEditMode = false
				clear(a.configsEditSelected)
			}
			a.setNotice(a.locText("已删除配置"), false)
			a.publishUI(changeCatalog | changeCatalogCards | changeNavigation | changeModal)
		}
	})
}

func (a *app) deleteConfig(id string) error {
	prevActive := a.activeConfigID
	if a.store != nil {
		nextID, err := a.store.DeleteConfigAndReconcile(id)
		if err != nil {
			a.setNotice(i18n.T(a.settings.language, "删除配置失败：")+err.Error(), true)
			return err
		}
		a.setConfigs(slices.DeleteFunc(a.configs, func(c *model.Config) bool { return c.ID == id }))
		a.bumpConfigRev(id)
		a.selectionEpoch++
		// The store reconciled a replacement; hydrate it before the sidebar renders.
		a.adoptActiveConfig(nextID)
		for _, c := range a.configs {
			c.Selected = c.ID == nextID
		}
	} else {
		a.setConfigs(slices.DeleteFunc(a.configs, func(c *model.Config) bool { return c.ID == id }))
		a.bumpConfigRev(id)
		a.selectionEpoch++
		a.reconcileActiveConfig()
		for _, c := range a.configs {
			c.Selected = c.ID == a.activeConfigID
		}
	}
	if a.activeConfigID != prevActive {
		a.resetActiveConfigViewState()
	}
	delete(a.channelsLoaded, id)
	// A deleted config must not stay selected in Edit Mode: a stale selection
	// would keep 删除所选 armed for a row that no longer exists. Deleting the
	// last config leaves nothing to batch-select, so Edit Mode ends and the
	// toolbar returns with its + Add button (BUG-107).
	delete(a.configsEditSelected, id)
	if len(a.configs) == 0 {
		a.configsEditMode = false
		clear(a.configsEditSelected)
	}
	a.closeModalsForDeletedConfig(id)
	a.setNotice(i18n.T(a.settings.language, "已删除配置"), false)
	// Open windows still paint the deleted row (sidebar, split picker, merge
	// member list); publish the catalog so they show its removal instead of
	// leaving a config that no longer exists clickable until the next
	// interaction (BUG-072).
	a.publishUI(changeCatalog | changeCatalogCards | changeNavigation | changeModal)
	return nil
}

func (a *app) closeModalsForDeletedConfig(id string) {
	a.dropVODSeriesConfig(id)
	a.closeEditConfigForDeletedConfig(id)
	if a.catModalOpen && a.catModalCfgID == id {
		a.catModalOpen = false
		a.catModalCfgID = ""
		a.catModalError = ""
		a.catRenameOrig, a.catRenameNew = "", ""
		a.bumpCategoryModalGen()
		a.pagesExtra().catDeleteConfirmName = ""
	}
	if a.channelModalOpen && a.channelModalCfgID == id {
		a.closeAddChannelModal()
		a.channelModalCfgID = ""
	}
	if a.editChModalOpen && a.editChCfgID == id {
		a.editChModalOpen = false
		a.editChCfgID = ""
		a.bumpEditChannelModalGen()
		a.clearFavoriteEditSnapshot()
		a.clearModalWrites(modalWriteEditChannel)
	}
	if a.detailChModalOpen && a.detailChCfgID == id {
		a.detailChModalOpen = false
		a.detailChCfgID = ""
		a.detailCh = nil
	}
	if a.shareLinkCfg != nil && a.shareLinkCfg.ID == id {
		a.closeShareLinkModal()
	}
	if a.deleteConfirmOpen && a.deleteConfirmTarget.id == id {
		a.deleteConfirmOpen = false
		a.deleteConfirmTarget = configDeleteTarget{}
		a.deleteConfirmCfgTitle = ""
	}
	if a.configsBatchDeleteOpen && slices.Contains(a.configsBatchDeleteIDs, id) {
		a.clearConfigsBatchDelete()
	}
	if v, ok := pagesExtraByApp.Load(a); ok {
		extra := v.(*pagesExtraState)
		// A Batch Move sheet captured channels from the deleted config. Left
		// open it would keep offering 移动 against a projection that is gone.
		if a.batchMoveModalOpen && extra.batchMoveCfgID == id {
			a.closeBatchMoveDialog()
		}
		if extra.batchDeleteConfirmOpen && !extra.batchDeleteFav && extra.batchDeleteCfgID == id {
			a.clearBatchDeleteConfirm(extra)
		}
	}
}

// closeEditConfigForDeletedConfig closes an Edit Config form that targets the
// id just deleted. Left open, its merge member checkbox keeps the deleted config
// and its 保存 recreates the row the user asked to delete; a form editing a
// *different* config is untouched. The flags are reset before the window hook
// runs so a headless app (no config form window) still ends up closed, and
// closeEditConfigModal additionally drops the form's probes, origin snapshot
// and save-in-flight ownership.
func (a *app) closeEditConfigForDeletedConfig(id string) {
	if !a.editCfgModalOpen || a.editCfgID != id {
		return
	}
	a.editCfgModalOpen = false
	a.editCfgID = ""
	a.editCfgError = ""
	// closeConfigFormWindow is nil-safe, so this covers headless mode too, and the
	// add guard mirrors closeEditConfigModal: the two forms share one window.
	if !a.addModalOpen {
		a.closeConfigFormWindow()
	}
	a.resetConfigFormTransientState()
}

func (a *app) toggleArchiveConfig(cfg *model.Config) error {
	if cfg == nil {
		return nil
	}
	const errorPrefix = "更新归档状态失败："
	finish, err := a.beginUIStoreWrite(errorPrefix)
	if err != nil {
		return err
	}
	defer finish()
	prevActive := a.activeConfigID
	nextArchive := !cfg.Archive
	title := cfg.DisplayTitle()

	if a.store != nil {
		activeID, rowRev, err := a.store.SetConfigArchiveAndReconcileWithRev(cfg.ID, nextArchive)
		if err != nil {
			a.setNotice(a.locText(errorPrefix)+err.Error(), true)
			return err
		}
		if live := a.findConfigByID(cfg.ID); live != nil {
			if rowRev != live.Rev+1 {
				// A concurrent background CAS write committed before archive; reload so in-memory
				// channels never lag behind SQLite and later metadata edits cannot lose channels.
				if fresh, getErr := a.store.GetConfig(cfg.ID); getErr == nil {
					fresh.NormalizeDefaults()
					*live = *fresh
					a.markConfigChannelsLoaded(fresh.ID)
				} else {
					// The full row could not be reread, so live.Channels may predate the write
					// that advanced the revision. Advancing Rev while keeping them would let a
					// later channel mutation pass CAS with stale channels and overwrite the
					// intervening update: drop them and force a reload on next use.
					live.Archive = nextArchive
					live.Rev = rowRev
					live.Channels = nil
					delete(a.channelsLoaded, live.ID)
				}
			} else {
				live.Archive = nextArchive
				live.Rev = rowRev
			}
		}
		a.bumpConfigRev(cfg.ID)
		a.selectionEpoch++
		// Archiving the applied config makes the store reconcile a replacement;
		// hydrate it before the sidebar renders it as an empty playlist.
		a.adoptActiveConfig(activeID)
		for _, c := range a.configs {
			c.Selected = c.ID == activeID
		}
	} else {
		cfg.Archive = nextArchive
		if nextArchive {
			cfg.Selected = false
		}
		a.bumpConfigRev(cfg.ID)
		a.selectionEpoch++
		if nextArchive && cfg.ID == a.activeConfigID {
			a.setActiveConfigID("")
		}
		a.reconcileActiveConfig()
		for _, c := range a.configs {
			c.Selected = c.ID == a.activeConfigID
		}
	}
	if a.activeConfigID != prevActive {
		a.resetActiveConfigViewState()
	}

	a.updateAutoRefreshAvailability()
	noticeKey := "已移出归档「"
	if nextArchive {
		noticeKey = "已归档「"
	}
	prefix := a.locText(noticeKey)
	a.setNotice(prefix+title+playerClosingQuote(prefix), false)
	// Archiving can reconcile a different applied config, so an open split
	// picker or merge member list is stale either way (BUG-072).
	a.publishUI(changeCatalog | changeCatalogCards | changeNavigation | changeModal)
	return nil
}

// sortFavorites orders favorites identically to Store.ListFavorites (seq ASC, created_at DESC, key ASC).
func sortFavorites(favs []model.Favorite) {
	slices.SortStableFunc(favs, func(a, b model.Favorite) int {
		if c := cmp.Compare(a.Seq, b.Seq); c != 0 {
			return c
		}
		if c := cmp.Compare(b.CreatedAt.Unix(), a.CreatedAt.Unix()); c != 0 {
			return c
		}
		return cmp.Compare(a.Key, b.Key)
	})
}

func (a *app) isChannelFavorited(cfg *model.Config, ch model.Channel) bool {
	if len(a.favoriteKeys) == 0 {
		// Fast path: with no favorites at all, nothing can be favorited and the
		// expensive source snapshot/re-key is never needed (Perf #3).
		return false
	}
	ch = a.sanitizeDLNARecentlyPlayedChannel(ch)
	chKey := ch.Key()
	if cfg == nil {
		return a.favoriteKeys[chKey]
	}
	// Plain-M3U fast path: when cfg carries no source-level header/portal/account
	// overrides and ch has no pre-stored KeyChannelKey that could diverge from
	// RecomputeKey(), ch.Key() already computed the exact snapshot key.
	if cfg.Type != model.ConfigTypeStalker && cfg.Type != model.ConfigTypeXtream &&
		len(cfg.Headers) == 0 && ch[model.KeyChannelKey] == "" {
		return a.favoriteKeys[chKey]
	}
	key := favoriteLookupCacheKey{
		cfgID:        cfg.ID,
		cfgRev:       a.configRevs[cfg.ID],
		favoritesRev: a.favoritesRev,
		entryID:      ch.EntryID(),
		chKey:        chKey,
	}
	if v, ok := a.favoriteLookup[key]; ok {
		return v
	}
	favorited := a.favoriteKeys[source.SnapshotChannelKeyWithSource(ch, cfg)]
	if a.favoriteLookup == nil {
		a.favoriteLookup = make(map[favoriteLookupCacheKey]bool, 256)
	} else if len(a.favoriteLookup) >= maxFavoriteLookupCache {
		clear(a.favoriteLookup)
	}
	a.favoriteLookup[key] = favorited
	return favorited
}

func (a *app) toggleFavorite(ch model.Channel) error {
	ch = a.sanitizeDLNARecentlyPlayedChannel(ch)
	var ownerCfg *model.Config
	if active := a.activeConfig(); active != nil {
		eid := ch.EntryID()
		ck := ch.Key()
		for _, cch := range active.Channels {
			if (eid != "" && cch.EntryID() == eid) || (ck != "" && cch.Key() == ck) {
				ownerCfg = active
				break
			}
		}
	}
	return a.toggleFavoriteFromConfig(ownerCfg, ch)
}

// stampFavoriteLocalSource records the owning local/blank config ID and source
// entry identity on a favorite snapshot so Favorites can verify local-file
// ownership against the live config on playback. Non-local configs have any
// local-origin tags stripped so they can never authorize local file playback.
func stampFavoriteLocalSource(cp model.Channel, cfg *model.Config, orig model.Channel) {
	if cfg == nil {
		return
	}
	clearKeys := func(c model.Channel) {
		delete(c, model.KeySourceConfigID)
		delete(c, model.KeySourceEntryID)
	}
	if (cfg.Type != model.ConfigTypeLocal && cfg.Type != model.ConfigTypeBlank) ||
		strings.TrimSpace(cfg.ID) == "" ||
		source.IsDetachedSourceSnapshot(cfg, orig) {
		clearKeys(cp)
		if subs := cp.SubChannels(); len(subs) > 0 {
			for i := range subs {
				clearKeys(subs[i])
			}
			cp.SetSubChannels(subs)
		}
		return
	}
	srcCfgID := strings.TrimSpace(cfg.ID)
	srcEntryID := ""
	if orig != nil {
		if strings.TrimSpace(orig[model.KeySourceConfigID]) == srcCfgID {
			srcEntryID = strings.TrimSpace(orig[model.KeySourceEntryID])
		}
		if srcEntryID == "" {
			srcEntryID = orig.EntryID()
		}
	}
	applyKeys := func(c model.Channel) {
		c[model.KeySourceConfigID] = srcCfgID
		if srcEntryID != "" {
			c[model.KeySourceEntryID] = srcEntryID
		} else {
			delete(c, model.KeySourceEntryID)
		}
	}
	applyKeys(cp)
	if subs := cp.SubChannels(); len(subs) > 0 {
		for i := range subs {
			applyKeys(subs[i])
		}
		cp.SetSubChannels(subs)
	}
}

func (a *app) toggleFavoriteFromConfig(cfg *model.Config, ch model.Channel) error {
	tr := i18n.Translator(a.settings.language)
	ch = a.sanitizeDLNARecentlyPlayedChannel(ch)
	// Snapshot source-config proxy/direct policy, auth headers, and Stalker/Xtream context
	// onto BOTH primary channel and all alternate routes (Round 17 P1-1 & P2-12).
	cp := source.SnapshotChannelWithSource(ch, cfg)
	stampFavoriteLocalSource(cp, cfg, ch)
	key := cp.RecomputeKey()
	cp[model.KeyEntryID] = key
	if a.store != nil && a.hasDispatcher() {
		if a.storeRestorePending.Load() {
			err := &storeRestorePendingError{message: a.locText("正在导入...")}
			a.setNotice(tr("更新收藏失败：")+err.Error(), true)
			return err
		}
		if a.isShuttingDown() {
			return errors.New("应用正在退出")
		}
		lang := a.settings.language
		a.runSerializedStoreMutation(func(st *store.Store) func() {
			added, err := st.ToggleFavorite(cp)
			var favs []model.Favorite
			var reloadErr error
			if err == nil {
				favs, reloadErr = st.ListFavorites()
			}
			return func() {
				trUI := i18n.Translator(lang)
				if err != nil {
					a.setNotice(trUI("更新收藏失败：")+err.Error(), true)
					return
				}
				a.applyToggledFavorite(cp, key, added, favs, reloadErr, lang)
			}
		})
		return nil
	}
	finish, err := a.beginUIStoreWrite("更新收藏失败：")
	if err != nil {
		return err
	}
	defer finish()
	if st := a.store; st != nil {
		added, err := st.ToggleFavorite(cp)
		if err != nil {
			a.setNotice(tr("更新收藏失败：")+err.Error(), true)
			return err
		}
		favs, reloadErr := st.ListFavorites()
		a.applyToggledFavorite(cp, key, added, favs, reloadErr, a.settings.language)
		return nil
	}
	a.favoritesRev++
	if a.favoriteKeys[key] {
		a.favorites = slices.DeleteFunc(a.favorites, func(f model.Favorite) bool { return f.Key == key })
	} else {
		a.favorites = append([]model.Favorite{{Key: key, Channel: cp, CreatedAt: time.Now()}}, a.favorites...)
		sortFavorites(a.favorites)
	}
	a.rebuildFavoriteIndex()
	a.publishUI(changeCatalog | changeCatalogCards)
	return nil
}

func (a *app) applyToggledFavorite(cp model.Channel, key string, added bool, favs []model.Favorite, reloadErr error, lang string) {
	tr := i18n.Translator(lang)
	a.favoritesRev++
	if reloadErr == nil {
		a.favorites = favs
	} else if added {
		a.favorites = append([]model.Favorite{{Key: key, Channel: cp, CreatedAt: time.Now()}}, slices.DeleteFunc(a.favorites, func(f model.Favorite) bool { return f.Key == key })...)
		sortFavorites(a.favorites)
	} else {
		a.favorites = slices.DeleteFunc(a.favorites, func(f model.Favorite) bool { return f.Key == key })
	}
	a.rebuildFavoriteIndex()
	prefix := tr("已取消收藏「")
	if added {
		prefix = tr("已收藏「")
	}
	// The German dictionary falls back to English for these two notices.
	if i18n.ResolveLanguage(lang) == i18n.LangDe {
		prefix = "Aus Favoriten entfernt «"
		if added {
			prefix = "Als Favorit gespeichert «"
		}
	}
	a.setNotice(prefix+cp.Name()+playerClosingQuote(prefix), false)
	a.publishUI(changeCatalog | changeCatalogCards)
}

type filterTabOption struct {
	value      string // "" represents all channels; non-empty is an exact group-title
	label      string
	lowerLabel string
}

// toolbarFilterStatsKey identifies one pass over a config's channels for the
// home toolbar: the config generation plus the lengths it was computed from.
type toolbarFilterStatsKey struct {
	cfgID  string
	cfgRev uint64
	chLen  int
	banLen int
	catLen int
}

// toolbarFilterOptionsBuildCount tracks uncached filterOptionsForConfig calls
// for performance regression tests.
var toolbarFilterOptionsBuildCount atomic.Int64

// toolbarFilterStats is the memoized result of the home toolbar's filter scan.
type toolbarFilterStats struct {
	opts         []filterTabOption
	groupLabels  map[string]string
	groupCounts  map[string]string
	totalVisible string
}

// favoriteLookupCacheKey scopes one isChannelFavorited answer to the config
// generation, the favorites generation, and the channel's stable identities.
type favoriteLookupCacheKey struct {
	cfgID        string
	cfgRev       uint64
	favoritesRev uint64
	entryID      string
	chKey        string
}

// filterOptionsForConfig builds the 全部频道 ▾ entries for cfg, honoring its
// banned groups and de-duplicating its category list in order.
func filterOptionsForConfig(cfg *model.Config) []filterTabOption {
	toolbarFilterOptionsBuildCount.Add(1)
	opts := []filterTabOption{{value: "", label: model.FilterAllChannels}}
	if cfg == nil {
		return opts
	}
	banned := groupSet(cfg.BanCategoryList)
	orderedCats := cfg.OrderedCategories()
	seen := make(map[string]bool, len(orderedCats))
	for _, cat := range orderedCats {
		if banned[cat] || seen[cat] {
			continue
		}
		seen[cat] = true
		lbl := cat
		if cat == model.FilterAllChannels {
			lbl = cat + "（分组）"
		}
		opts = append(opts, filterTabOption{value: cat, label: lbl, lowerLabel: strings.ToLower(lbl)})
	}
	return opts
}

// toolbarFilterStatsFor memoizes the home toolbar's filter menu data
// (Perf #2): without it every 60fps frame rescanned up to 20k channels to
// recount group totals. The cache is keyed by the config generation, so any
// edit, refresh, or config switch recomputes exactly once.
func (a *app) toolbarFilterStatsFor(cfg *model.Config) toolbarFilterStats {
	if cfg == nil {
		return toolbarFilterStats{opts: filterOptionsForConfig(nil), totalVisible: "0"}
	}
	key := toolbarFilterStatsKey{
		cfgID:  cfg.ID,
		cfgRev: a.configRevs[cfg.ID],
		chLen:  len(cfg.Channels),
		banLen: len(cfg.BanCategoryList),
		catLen: len(cfg.CategoryList),
	}
	if a.toolbarFilterCacheOK && a.toolbarFilterCacheKey == key {
		return a.toolbarFilterCache
	}
	opts := filterOptionsForConfig(cfg)
	stats := toolbarFilterStats{
		opts:        opts,
		groupLabels: make(map[string]string, len(opts)),
		groupCounts: make(map[string]string, len(opts)),
	}
	for _, opt := range opts[1:] {
		if opt.value != "" {
			stats.groupLabels[opt.value] = opt.label
		}
	}
	banned := groupSet(cfg.BanCategoryList)
	counts := make(map[string]int, len(opts))
	total := 0
	for _, ch := range cfg.Channels {
		group := ch.Group()
		if banned[group] {
			continue
		}
		total++
		counts[group]++
	}
	stats.totalVisible = strconv.Itoa(total)
	for _, opt := range opts[1:] {
		stats.groupCounts[opt.value] = strconv.Itoa(counts[opt.value])
	}
	a.toolbarFilterCacheKey = key
	a.toolbarFilterCache = stats
	a.toolbarFilterCacheOK = true
	return stats
}

// scopedNotice is one toast addressed to a specific native window, so an action
// in Settings/Player/Quick Play/Scan never surfaces over the background Main window.
type scopedNotice struct {
	scope windowScope
	toast ui.Toast
}

const maxScopedNotices = 64

// maxPendingToasts bounds the window-agnostic toast queue. Background
// auto-refresh failures can keep arriving while no window is focused (inactive
// windows skip draining), so an uncapped queue would grow without limit.
const maxPendingToasts = 64

// appendPendingToast bounds the window-agnostic toast queue, evicting the oldest
// entry once full, so repeated background errors can never grow it without limit.
func (a *app) appendPendingToast(toast ui.Toast) {
	if len(a.pendingToasts) >= maxPendingToasts {
		a.pendingToasts = append(a.pendingToasts[:0], a.pendingToasts[1:]...)
	}
	a.pendingToasts = append(a.pendingToasts, toast)
}

// appendScopedNotice applies the same cap to the per-window queue, which has the
// same unbounded background-writer risk.
func (a *app) appendScopedNotice(n scopedNotice) {
	if len(a.scopedNotices) >= maxScopedNotices {
		a.scopedNotices = append(a.scopedNotices[:0], a.scopedNotices[1:]...)
	}
	a.scopedNotices = append(a.scopedNotices, n)
}

// queueNotice appends one toast to the queue of scope on the UI FIFO and
// publishes changeNotices once the batch drains. winScopeAll and winScopeNone
// keep the legacy window-agnostic queue.
func (a *app) queueNotice(scope windowScope, toast ui.Toast) {
	a.dispatchUI(changeNotices, func() {
		if scope == winScopeAll || scope == winScopeNone {
			a.appendPendingToast(toast)
			return
		}
		a.appendScopedNotice(scopedNotice{scope: scope, toast: toast})
	})
}

// setBackgroundNotice coalesces an identical background error already waiting in
// the global queue. Unlike user-action feedback - which keeps one notice per
// event - a repeated auto-refresh failure while no window drains the queue is
// redundant and must not crowd out newer messages.
func (a *app) setBackgroundNotice(msg string, isErr bool) {
	if strings.TrimSpace(msg) == "" {
		return
	}
	// Scrub before the dedup check so an identical message that only differs in
	// its credentials does not queue twice (BUG-102).
	msg = scrubNoticeCredentials(msg)
	typ := "success"
	if isErr {
		typ = "error"
	}
	a.dispatchUI(changeNotices, func() {
		for _, queued := range a.pendingToasts {
			if queued.ID == msg && queued.Type == typ {
				return
			}
		}
		a.appendPendingToast(ui.Toast{
			ID:    msg,
			Title: msg,
			Type:  typ,
		})
	})
}

// setBackgroundNoticeFor is setBackgroundNotice for one window's queue.
func (a *app) setBackgroundNoticeFor(scope windowScope, msg string, isErr bool) {
	if strings.TrimSpace(msg) == "" {
		return
	}
	msg = scrubNoticeCredentials(msg)
	if scope == winScopeAll || scope == winScopeNone {
		a.setBackgroundNotice(msg, isErr)
		return
	}
	typ := "success"
	if isErr {
		typ = "error"
	}
	a.dispatchUI(changeNotices, func() {
		for _, queued := range a.scopedNotices {
			if queued.scope == scope && queued.toast.ID == msg && queued.toast.Type == typ {
				return
			}
		}
		a.appendScopedNotice(scopedNotice{
			scope: scope,
			toast: ui.Toast{ID: msg, Title: msg, Type: typ},
		})
	})
}

// scrubNoticeCredentials hides the credentials a toast can inherit from an error string:
// user:pass@ userinfo, Xtream username/password path segments,
// password/token/key style query values, and Authorization/Cookie values. Plain URLs - the
// LAN upload address, a stream origin, an EPG link - keep their scheme, host and harmless query
// so the notice still tells the user what happened.
func scrubNoticeCredentials(msg string) string {
	// No cheap "@"/"=" pre-check: Xtream path credentials and Bearer-style header values
	// contain neither, and those are exactly what a source error pastes into a toast.
	return scrubModalErrorCredentials(msg)
}

func (a *app) copyToClipboard(text, success string) {
	c := ui.Current()
	c.WriteClipboardThen(text, func(err error) {
		if err != nil {
			a.setNotice(a.locText("无法写入剪贴板"), true)
			return
		}
		a.setNotice(a.locText(success), false)
	})
}

func (a *app) setNotice(msg string, isErr bool) {
	if strings.TrimSpace(msg) == "" {
		return
	}
	msg = scrubNoticeCredentials(msg)
	typ := "success"
	if isErr {
		typ = "error"
	}
	a.queueNotice(winScopeAll, ui.Toast{
		ID:    msg,
		Title: msg,
		Type:  typ,
	})
}

// setNoticeFor queues msg for one window only. winScopeAll and winScopeNone keep
// the legacy global behavior so existing callers and headless tests are unchanged.
func (a *app) setNoticeFor(scope windowScope, msg string, isErr bool) {
	if strings.TrimSpace(msg) == "" {
		return
	}
	msg = scrubNoticeCredentials(msg)
	if scope == winScopeAll || scope == winScopeNone {
		a.setNotice(msg, isErr)
		return
	}
	typ := "success"
	if isErr {
		typ = "error"
	}
	a.queueNotice(scope, ui.Toast{ID: msg, Title: msg, Type: typ})
}

// setInfoNoticeFor queues an informational toast for one window only.
func (a *app) setInfoNoticeFor(scope windowScope, msg string) {
	if strings.TrimSpace(msg) == "" {
		return
	}
	msg = scrubNoticeCredentials(msg)
	if scope == winScopeAll || scope == winScopeNone {
		a.setInfoNotice(msg)
		return
	}
	a.queueNotice(scope, ui.Toast{ID: msg, Title: msg, Type: "info"})
}

func (a *app) setInfoNotice(msg string) {
	if strings.TrimSpace(msg) == "" {
		return
	}
	msg = scrubNoticeCredentials(msg)
	a.queueNotice(winScopeAll, ui.Toast{
		ID:    msg,
		Title: msg,
		Type:  "info",
	})
}

// mountToastFor projects the notice queues into the window's toast host: the
// window-agnostic queue and the notices addressed to its own scope are shown
// only while the window is visible and active, so a background window never
// steals a toast meant for the focused surface. The host mounts once.
func (a *app) mountToastFor(w *windowSignals) {
	c := ui.Current()
	feedback.ToastHost(feedback.ToastHostProps{Placement: feedback.ToastBottomRight})
	a.ensureRevisionSlots()
	idxs := changeSlotIndices(changeNotices)
	ui.Watch(func() watchSlotState {
		if w == nil || !w.alive || (w.hidden != nil && w.hidden.Get()) {
			return watchSlotState{}
		}
		if w.active != nil && !w.active.Get() {
			return watchSlotState{}
		}
		return watchSlotState{
			visible: true,
			revSum:  a.readSlotSum(idxs),
		}
	}, func(cur, _ watchSlotState) {
		if !cur.visible || w == nil || !w.alive {
			return
		}
		a.postWindowUI(w, c, func() {
			if (w.hidden != nil && w.hidden.Peek()) || (w.active != nil && !w.active.Peek()) {
				return
			}
			a.flushNoticesFor(w.scope)
		})
	})
}

// flushNoticesFor drains the global queue and the scoped notices addressed to
// scope into the calling window's toast host. It runs in a Watch apply.
func (a *app) flushNoticesFor(scope windowScope) {
	if len(a.pendingToasts) > 0 {
		for _, toast := range a.pendingToasts {
			a.showToast(toast)
		}
		a.pendingToasts = a.pendingToasts[:0]
	}
	if len(a.scopedNotices) == 0 {
		return
	}
	kept := a.scopedNotices[:0]
	for _, n := range a.scopedNotices {
		if n.scope == winScopeAll || n.scope&scope != 0 {
			a.showToast(n.toast)
			continue
		}
		kept = append(kept, n)
	}
	a.scopedNotices = kept
}

// showToast maps the app's toast model onto the Lobe toast host.
func (a *app) showToast(toast ui.Toast) {
	feedback.ShowToast(feedback.ToastProps{
		ID:          toast.ID,
		Title:       toast.Title,
		Description: toast.Description,
		Type:        lobeToastType(toast.Type),
		Timeout:     toast.Timeout,
		Action:      toast.Action,
		OnAction:    toast.OnAction,
	})
}

func lobeToastType(typ string) feedback.ToastType {
	switch typ {
	case "info":
		return feedback.ToastInfo
	case "success":
		return feedback.ToastSuccess
	case "warning":
		return feedback.ToastWarning
	case "error":
		return feedback.ToastError
	case "loading":
		return feedback.ToastLoading
	default:
		return feedback.ToastDefault
	}
}

func cloneConfig(cfg *model.Config) *model.Config {
	if cfg == nil {
		return nil
	}
	cp := *cfg
	cp.URLTvgs = slices.Clone(cfg.URLTvgs)
	cp.CategoryList = slices.Clone(cfg.CategoryList)
	cp.CategoryMap = maps.Clone(cfg.CategoryMap)
	cp.BanCategoryList = slices.Clone(cfg.BanCategoryList)
	cp.MergeSourceIDs = slices.Clone(cfg.MergeSourceIDs)
	if cfg.Headers != nil {
		cp.Headers = make(map[string]string, len(cfg.Headers))
		for k, v := range cfg.Headers {
			cp.Headers[k] = v
		}
	}
	if cfg.MetaData != nil {
		cp.MetaData = make(map[string]string, len(cfg.MetaData))
		for k, v := range cfg.MetaData {
			cp.MetaData[k] = v
		}
	}
	if len(cfg.Channels) > 0 {
		cp.Channels = make([]model.Channel, len(cfg.Channels))
		for i, ch := range cfg.Channels {
			cp.Channels[i] = ch.Clone()
		}
	}
	return &cp
}

// shallowCloneConfig clones Config metadata and shares the channel slice header read-only
// with capped capacity (O(1), zero channel allocation on UI thread). Published channel slices
// are never mutated in place, and capping capacity forces any worker append to allocate a new array.
func shallowCloneConfig(cfg *model.Config) *model.Config {
	if cfg == nil {
		return nil
	}
	cp := *cfg
	cp.URLTvgs = slices.Clone(cfg.URLTvgs)
	cp.CategoryList = slices.Clone(cfg.CategoryList)
	cp.CategoryMap = maps.Clone(cfg.CategoryMap)
	cp.BanCategoryList = slices.Clone(cfg.BanCategoryList)
	cp.MergeSourceIDs = slices.Clone(cfg.MergeSourceIDs)
	if cfg.Headers != nil {
		cp.Headers = make(map[string]string, len(cfg.Headers))
		for k, v := range cfg.Headers {
			cp.Headers[k] = v
		}
	}
	if cfg.MetaData != nil {
		cp.MetaData = make(map[string]string, len(cfg.MetaData))
		for k, v := range cfg.MetaData {
			cp.MetaData[k] = v
		}
	}
	cp.Channels = cfg.Channels[:len(cfg.Channels):len(cfg.Channels)]
	return &cp
}

type depRevState struct {
	exists  bool
	archive bool
	rev     uint64
	dbRev   int64
}

func (a *app) captureMergeDepState(cfg *model.Config) map[string]depRevState {
	if cfg == nil || cfg.Type != model.ConfigTypeMerge || len(cfg.MergeSourceIDs) == 0 {
		return nil
	}
	snap := make(map[string]depRevState, len(cfg.MergeSourceIDs))
	for _, depID := range cfg.MergeSourceIDs {
		cur := a.findConfigByID(depID)
		var dbRev int64
		if cur != nil {
			dbRev = cur.Rev
		}
		snap[depID] = depRevState{
			exists:  cur != nil,
			archive: cur != nil && cur.Archive,
			rev:     a.configRevs[depID],
			dbRev:   dbRev,
		}
	}
	return snap
}

func (a *app) mergeDepsUnchanged(depSnap map[string]depRevState) bool {
	for depID, want := range depSnap {
		cur := a.findConfigByID(depID)
		var dbRev int64
		if cur != nil {
			dbRev = cur.Rev
		}
		got := depRevState{
			exists:  cur != nil,
			archive: cur != nil && cur.Archive,
			rev:     a.configRevs[depID],
			dbRev:   dbRev,
		}
		if got != want {
			return false
		}
	}
	return true
}

func toExpectedStoreDeps(depSnap map[string]depRevState) map[string]store.ExpectedDepState {
	if len(depSnap) == 0 {
		return nil
	}
	out := make(map[string]store.ExpectedDepState, len(depSnap))
	for id, st := range depSnap {
		out[id] = store.ExpectedDepState{
			Exists:  st.exists,
			Archive: st.archive,
			Rev:     st.dbRev,
		}
	}
	return out
}

// withEffectiveRequestHeaders applies the config's subscription header preference.
func (a *app) withEffectiveRequestHeaders(cfg *model.Config) *model.Config {
	return a.withMergedRequestHeaders(cfg, cfg != nil && cfg.FetchWithHeaders())
}

func (a *app) withEffectiveEPGHeaders(cfg *model.Config) *model.Config {
	return a.withMergedRequestHeaders(cfg, true)
}

func (a *app) withMergedRequestHeaders(cfg *model.Config, includeConfigHeaders bool) *model.Config {
	cp := shallowCloneConfig(cfg)
	if cp == nil {
		return nil
	}
	merged := make(map[string]string)
	setHeaderCI := func(k, v string) {
		k = strings.TrimSpace(k)
		if k == "" {
			return
		}
		for existing := range merged {
			if strings.EqualFold(existing, k) {
				delete(merged, existing)
				break
			}
		}
		merged[k] = strings.TrimSpace(v)
	}
	// 1. Global fallback UA (non-Stalker), evaluating random UA expressions once per session.
	if cp.Type != model.ConfigTypeStalker {
		if ua := strings.TrimSpace(a.settings.customUserAgent); ua != "" {
			setHeaderCI("User-Agent", a.resolveUA(ua))
		}
	}
	// 2. Global custom HTTP headers from Advanced Settings.
	customHeaders := source.ParseCustomHeaders(a.settings.customHTTPHeaders)
	customKeys := make([]string, 0, len(customHeaders))
	for k := range customHeaders {
		customKeys = append(customKeys, k)
	}
	slices.Sort(customKeys)
	for _, k := range customKeys {
		v := customHeaders[k]
		// An empty User-Agent is an explicit clear: resolving it would put the
		// platform default back and silently undo the clear.
		if strings.EqualFold(k, "User-Agent") && strings.TrimSpace(v) != "" {
			v = a.resolveUA(v)
		}
		setHeaderCI(k, v)
	}
	// 3. Per-config explicit headers override global defaults.
	if includeConfigHeaders {
		cfgKeys := make([]string, 0, len(cp.Headers))
		for k := range cp.Headers {
			cfgKeys = append(cfgKeys, k)
		}
		slices.Sort(cfgKeys)
		for _, k := range cfgKeys {
			v := cp.Headers[k]
			if strings.EqualFold(k, "User-Agent") && strings.TrimSpace(v) != "" {
				v = a.resolveUA(v)
			}
			setHeaderCI(k, v)
		}
	}
	cp.Headers = merged
	return cp
}

func reconcileRefreshedChannelEPG(previous, refreshed []model.Channel) {
	model.ReconcileRefreshedEntryIDs(previous, refreshed)
	overrides := map[string]model.Channel{}
	for _, ch := range previous {
		if ch[model.KeyManualTvgID] == "1" || ch[model.KeyManualTvgShift] == "1" {
			overrides[ch.EntryID()] = ch
		}
	}
	for _, ch := range refreshed {
		override := overrides[ch.EntryID()]
		if override == nil {
			continue
		}
		ch[model.KeyEPGProviderSeed] = ch.EntryIdentitySeed()
		if override[model.KeyManualTvgID] == "1" {
			ch[model.KeyManualTvgID] = "1"
			copyChannelEPGField(ch, override, model.KeyTvgID)
		}
		if override[model.KeyManualTvgShift] == "1" {
			ch[model.KeyManualTvgShift] = "1"
			copyChannelEPGField(ch, override, model.KeyTvgShift)
		}
	}
}

// applyRefreshResult merges ONLY provider-owned refresh fields onto the live config if it still exists,
// has not been modified since the refresh began, and (for merge configs) none of its upstream deps changed.
func (a *app) applyRefreshResult(targetID string, startRev uint64, depSnap map[string]depRevState, refreshed *model.Config, refreshErr error) (applied bool, err error) {
	cur := a.findConfigByID(targetID)
	if cur == nil || a.configRevs[targetID] != startRev {
		// Config was deleted or edited while refresh was in flight; discard stale result.
		return false, nil
	}
	if len(depSnap) > 0 && !a.mergeDepsUnchanged(depSnap) {
		// An upstream merge dependency changed while merge refresh was in flight; discard stale result.
		return false, nil
	}
	// Lazy summaries carry no channels; hydrate before reconciling EntryIDs so
	// refreshes preserve favorite identities. A failed read must abort the apply:
	// writing the summary back would erase the persisted channel list.
	if err := a.ensureConfigChannelsLoadedErr(targetID); err != nil {
		return false, fmt.Errorf("读取配置失败：%w", err)
	}
	updated := cloneConfig(cur)
	expectedDeps := toExpectedStoreDeps(depSnap)
	if refreshErr != nil {
		updated.Invalid = true
		// Belt-and-suspenders: never persist a summary-shaped payload over a row that
		// still has channels. Re-read the authoritative channels or abort.
		if a.store != nil && updated.ID != "" && len(updated.Channels) == 0 && updated.ChannelCount > 0 {
			fresh, getErr := a.store.GetConfig(updated.ID)
			if getErr != nil {
				return false, fmt.Errorf("读取配置失败：%w", getErr)
			}
			fresh.NormalizeDefaults()
			updated.Channels = fresh.Channels
			updated.CategoryList = fresh.CategoryList
			updated.ChannelCount = fresh.ChannelCount
		}
		if a.store != nil {
			prep, prepErr := store.PrepareConfigSave(updated)
			if prepErr != nil {
				return false, prepErr
			}
			newRev, saveErr := a.store.SavePreparedConfigCASWithDeps(prep, cur.Rev, expectedDeps)
			if errors.Is(saveErr, store.ErrConfigConflict) {
				return false, nil
			}
			if saveErr != nil {
				return false, saveErr
			}
			updated.Rev = newRev
		}
		*cur = *updated
		a.markConfigChannelsLoaded(targetID)
		a.bumpConfigRev(targetID)
		return true, nil
	}

	// Reconcile channel EntryIDs against previous channels before normalizing so unambiguous entries
	// preserve identity and ambiguous duplicates never collide with prior order-swapped IDs.
	nextChannels := make([]model.Channel, len(refreshed.Channels))
	for i, ch := range refreshed.Channels {
		nextChannels[i] = ch.Clone()
	}
	reconcileRefreshedChannelEPG(cur.Channels, nextChannels)

	// Replace the FULL set of provider-owned fields (including cleared/empty values),
	// preserving user-owned Title, EPGURL, Selected, Archive, Seq, Headers, RefreshInterval, etc.
	updated.Channels = nextChannels
	updated.CategoryList = model.ApplyCategoryOrder(refreshed.CategoryList, cur.CategoryMap)
	updated.URLTvgs = slices.Clone(refreshed.URLTvgs)
	updated.Catchup = refreshed.Catchup
	updated.CatchupSource = refreshed.CatchupSource
	updated.ExpDate = refreshed.ExpDate
	updated.ExtraInfo = refreshed.ExtraInfo
	updated.MetaData = model.PreserveUserMetaData(refreshed.MetaData, cur.MetaData)
	updated.Invalid = false
	updated.UpdatedAt = refreshed.UpdatedAt
	updated.NormalizeDefaults()

	if a.store != nil {
		prep, prepErr := store.PrepareConfigSaveNormalized(updated)
		if prepErr != nil {
			return false, prepErr
		}
		newRev, saveErr := a.store.SavePreparedConfigCASWithDeps(prep, cur.Rev, expectedDeps)
		if errors.Is(saveErr, store.ErrConfigConflict) {
			// Target or an upstream merge dependency already advanced in SQLite; discard stale refresh.
			return false, nil
		}
		if saveErr != nil {
			return false, saveErr
		}
		updated.Rev = newRev
	}
	*cur = *updated
	a.markConfigChannelsLoaded(targetID)
	a.bumpConfigRev(targetID)
	return true, nil
}

// prepareRefreshedConfig builds the merged, ID-reconciled, normalized, and pre-marshaled Config
// payload off the UI thread so large refreshes never block UI rendering. When the provider
// refresh failed and a store is supplied, a summary-shaped base (empty Channels with a positive
// ChannelCount) is re-read from SQLite first: a failed refresh must never serialize an empty
// channel list over the saved one.
func (a *app) prepareRefreshedConfig(st *store.Store, epoch uint64, base, refreshed *model.Config, refreshErr error) (*store.PreparedConfigSave, error) {
	updated := shallowCloneConfig(base)
	if refreshErr != nil {
		updated.Invalid = true
		if st != nil && updated.ID != "" && len(updated.Channels) == 0 && updated.ChannelCount > 0 {
			fresh, err := a.readConfigForEpoch(st, epoch, updated.ID)
			if err != nil {
				return nil, fmt.Errorf("读取配置失败：%w", err)
			}
			fresh.NormalizeDefaults()
			updated.Channels = fresh.Channels
			updated.CategoryList = fresh.CategoryList
			updated.ChannelCount = fresh.ChannelCount
		}
		return store.PrepareConfigSaveNormalized(updated)
	}

	nextChannels := refreshed.Channels
	reconcileRefreshedChannelEPG(base.Channels, nextChannels)

	// Replace the FULL set of provider-owned fields (including cleared/empty values),
	// preserving user-owned Title, EPGURL, Selected, Archive, Seq, Headers, RefreshInterval, etc.
	updated.Channels = nextChannels
	updated.CategoryList = model.ApplyCategoryOrder(refreshed.CategoryList, base.CategoryMap)
	updated.URLTvgs = slices.Clone(refreshed.URLTvgs)
	updated.Catchup = refreshed.Catchup
	updated.CatchupSource = refreshed.CatchupSource
	updated.ExpDate = refreshed.ExpDate
	updated.ExtraInfo = refreshed.ExtraInfo
	updated.MetaData = model.PreserveUserMetaData(refreshed.MetaData, base.MetaData)
	updated.Invalid = false
	updated.UpdatedAt = refreshed.UpdatedAt
	updated.NormalizeDefaults()
	return store.PrepareConfigSaveNormalized(updated)
}

func (a *app) savePreparedRefreshForEpoch(st *store.Store, epoch uint64, prepared *store.PreparedConfigSave, expectedRev int64, deps map[string]store.ExpectedDepState) (int64, error) {
	a.storeRestoreMu.RLock()
	defer a.storeRestoreMu.RUnlock()
	if a.storeEpoch.Load() != epoch {
		return 0, store.ErrConfigConflict
	}
	return st.SavePreparedConfigCASWithDeps(prepared, expectedRev, deps)
}

func (a *app) readConfigForEpoch(st *store.Store, epoch uint64, id string) (*model.Config, error) {
	a.storeRestoreMu.RLock()
	defer a.storeRestoreMu.RUnlock()
	// storeRestorePending is set before the restore commits and cleared by the
	// UI reload, so refusing while it is set keeps a reader admitted just
	// before the gap from hydrating restored rows into pre-restore UI state.
	if a.storeEpoch.Load() != epoch || a.storeRestorePending.Load() || a.isShuttingDown() {
		return nil, store.ErrConfigConflict
	}
	return st.GetConfig(id)
}

// reloadConfigFromStoreAsync reloads a persisted Config off the UI thread and installs it
// only if in-memory state is still behind the reloaded revision (and at least minRev).
func (a *app) reloadConfigFromStoreAsync(id string, minRev int64) {
	epoch := a.storeEpoch.Load()
	st := a.store
	current := a.findConfigByID(id)
	if st == nil || current == nil || a.isShuttingDown() || !a.beginStoreWrite() {
		return
	}
	go func() {
		defer a.endStoreWrite()
		fresh, err := a.readConfigForEpoch(st, epoch, id)
		if err != nil {
			return
		}
		fresh.NormalizeDefaults()
		a.dispatchUI(changeCatalog, func() {
			if a.storeEpoch.Load() != epoch || a.isShuttingDown() {
				return
			}
			cur := a.findConfigByID(id)
			if cur != current || cur.Rev >= fresh.Rev || fresh.Rev < minRev {
				return
			}
			fresh.Selected = a.activeConfigID == id && !fresh.Archive
			// ReorderConfigs updates cur.Seq directly on the UI thread without bumping rev,
			// so preserve cur.Seq against an older deferred SQLite snapshot.
			fresh.Seq = cur.Seq
			*cur = *fresh
			a.markConfigChannelsLoaded(id)
			a.bumpConfigRev(id)
		})
	}()
}

// applyPreparedCommittedRefresh applies an already-prepared (and when persisted, already-committed)
// refresh result to in-memory state in O(1) on the UI thread (zero clone/reconcile/marshal/disk I/O).
func (a *app) applyPreparedCommittedRefresh(
	targetID string,
	startRev uint64,
	depSnap map[string]depRevState,
	prepared *store.PreparedConfigSave,
	newRev int64,
	persisted bool,
	saveErr error,
) (applied bool, err error) {
	if errors.Is(saveErr, store.ErrConfigConflict) {
		return false, nil
	}
	if saveErr != nil {
		return false, saveErr
	}
	cur := a.findConfigByID(targetID)
	if !persisted {
		if cur == nil || a.configRevs[targetID] != startRev {
			return false, nil
		}
		if len(depSnap) > 0 && !a.mergeDepsUnchanged(depSnap) {
			return false, nil
		}
		prepared.Config.Selected = cur.Selected
		prepared.Config.Seq = cur.Seq
		*cur = *prepared.Config
		a.markConfigChannelsLoaded(targetID)
		a.bumpConfigRev(targetID)
		a.invalidateConfigThumbnailsMaybeAsync(cur)
		return true, nil
	}
	if cur == nil {
		return false, nil
	}
	if a.configRevs[targetID] == startRev {
		prepared.Config.Selected = cur.Selected
		prepared.Config.Seq = cur.Seq
		prepared.Config.Rev = newRev
		*cur = *prepared.Config
		a.markConfigChannelsLoaded(targetID)
		a.bumpConfigRev(targetID)
		a.invalidateConfigThumbnailsMaybeAsync(cur)
		return true, nil
	}
	// If cur.Rev >= newRev, in-memory state already holds newRev (or a newer revision); skip
	// any redundant reload. Only when cur.Rev is still behind newRev do we reconcile off-thread.
	if cur.Rev < newRev && a.store != nil {
		a.reloadConfigFromStoreAsync(targetID, newRev)
	}
	return true, nil
}

// invalidateConfigThumbnailsMaybeAsync offloads channel probe-key hashing and
// previewMgr.InvalidateThumbnails (which scans the thumbnail cache directory)
// off the UI thread when running with a live dispatcher, while keeping the
// synchronous path when !a.hasDispatcher() for deterministic unit tests.
func (a *app) invalidateConfigThumbnailsMaybeAsync(cfg *model.Config) {
	if cfg == nil || !cfg.AutoRefreshPreview || cfg.NoPreview || a.previewMgr == nil || len(cfg.Channels) == 0 {
		return
	}
	if !a.hasDispatcher() {
		a.invalidateConfigThumbnails(cfg)
		return
	}
	cfgSnap := shallowCloneConfig(cfg)
	appSnap := &app{
		settings:    a.settings,
		userProxies: slices.Clone(a.userProxies),
		uaSession:   a.uaSession,
		previewMgr:  a.previewMgr,
	}
	go appSnap.invalidateConfigThumbnails(cfgSnap)
}

// mergeMemberRefreshJob snapshots one refreshable upstream member of a merge
// config so a merge rebuild can refresh it first (APTV Ch. 4.8).
type mergeMemberRefreshJob struct {
	id            string
	startRev      uint64
	expectedDBRev int64
	baseSnap      *model.Config
	snapshot      *model.Config
	client        *http.Client
	// clientErr records that the member's proxy client could not be built. The
	// job is still queued so the failure is counted instead of silently
	// refreshing the merge from a member nobody tried to refresh.
	clientErr error
}

// mergeMemberRefreshOutcome is one upstream member's refresh result, applied to
// memory on the UI thread ahead of the merge result.
type mergeMemberRefreshOutcome struct {
	id        string
	startRev  uint64
	prepared  *store.PreparedConfigSave
	newRev    int64
	persisted bool
	saveErr   error
	failed    bool
}

// mergeMemberRefreshJobs collects cfg's already hydrated, refreshable upstream members.
func (a *app) mergeMemberRefreshJobs(cfg *model.Config) []mergeMemberRefreshJob {
	if cfg == nil || cfg.Type != model.ConfigTypeMerge || len(cfg.MergeSourceIDs) == 0 {
		return nil
	}
	jobs := make([]mergeMemberRefreshJob, 0, len(cfg.MergeSourceIDs))
	seen := make(map[string]bool, len(cfg.MergeSourceIDs))
	for _, id := range cfg.MergeSourceIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		member := a.findConfigByID(id)
		if member == nil || member.Archive || !isConfigRefreshable(member) || member.Type == model.ConfigTypeMerge {
			continue
		}
		client, clientErr := a.httpClientForConfig(member)
		jobs = append(jobs, mergeMemberRefreshJob{
			id:            member.ID,
			startRev:      a.configRevs[member.ID],
			expectedDBRev: member.Rev,
			baseSnap:      shallowCloneConfig(member),
			snapshot:      a.withEffectiveRequestHeaders(member),
			client:        client,
			clientErr:     clientErr,
		})
	}
	return jobs
}

// Both single and batch refreshes hold busyMessage until their final UI update.
func (a *app) setRefreshBusyMessage(message string) {
	a.busyMessage = message
	state := mygo.ProgressIndeterminate
	if message == "" {
		state = mygo.ProgressNone
	}
	a.setWindowProgress(winScopeMain, 0, state)
	a.publishUI(changeCatalogCards)
}

// beginRefreshBusy claims the refresh busy latch for one refresh operation and
// returns its generation plus the context that cancels its work. A newer
// operation supersedes the previous one: a stale callback sees a different
// generation and can no longer clear the latch.
func (a *app) beginRefreshBusy(parent context.Context, message string) (uint64, context.Context) {
	if parent == nil {
		parent = context.Background()
	}
	a.refreshBusyGen++
	gen := a.refreshBusyGen
	if a.refreshBusyCancel != nil {
		a.refreshBusyCancel()
	}
	ctx, cancel := context.WithCancel(parent)
	a.refreshBusyCancel = cancel
	a.setRefreshBusyMessage(message)
	return gen, ctx
}

// clearRefreshBusy releases the latch only for the generation that still owns
// it; a stale completion must not clear a newer refresh's busy state.
func (a *app) clearRefreshBusy(gen uint64) {
	if a.refreshBusyGen != gen {
		return
	}
	if a.refreshBusyCancel != nil {
		a.refreshBusyCancel()
		a.refreshBusyCancel = nil
	}
	a.setRefreshBusyMessage("")
}

// cancelActiveRefresh cancels in-flight refresh work and drops its latch. A
// backup restore calls this: the pre-restore refresh belongs to the previous
// store snapshot and must not leave its busy message on screen.
func (a *app) cancelActiveRefresh() {
	a.refreshBusyGen++
	if a.refreshBusyCancel != nil {
		a.refreshBusyCancel()
		a.refreshBusyCancel = nil
	}
	a.setRefreshBusyMessage("")
}

// refreshConfigAsync refreshes the configuration presented by the current view.
func (a *app) refreshConfigAsync(cfg *model.Config) {
	a.refreshConfigForEpochAsync(cfg, configLoadForSelection, a.storeEpoch.Load())
}

func (a *app) refreshConfigInScopeAsync(cfg *model.Config, scope configChannelLoadScope) {
	a.refreshConfigForEpochAsync(cfg, scope, a.storeEpoch.Load())
}

func (a *app) refreshConfigForEpochAsync(cfg *model.Config, scope configChannelLoadScope, epoch uint64) {
	// A restore commit is followed by a UI-thread reload: until it runs, the
	// captured epoch and a.configs describe different snapshots, so a refresh
	// admitted here would hydrate pre-restore configs under the new epoch.
	if a.storeRestorePending.Load() {
		return
	}
	if a.storeEpoch.Load() != epoch || !isConfigRefreshable(cfg) || a.busyMessage != "" {
		return
	}
	gen, reqCtx := a.beginRefreshBusy(a.baseContext(), a.locText("刷新中")+" · "+cfg.DisplayTitle())
	if hook := a.testAfterRefreshAdmission; hook != nil {
		hook()
	}
	// The admission above raced a restore that may have committed since: the
	// captured epoch now belongs to the restored store while a.configs still
	// describes the previous one. Abort before hydrating or writing anything;
	// the restore's own UI reload republishes the restored snapshot.
	if a.storeRestorePending.Load() {
		a.clearRefreshBusy(gen)
		return
	}
	if a.hasDispatcher() && a.store != nil {
		targets := append([]*model.Config{cfg}, a.mergeConfigMembers(cfg)...)
		if a.loadConfigChannelsAsync(targets, scope, func(current bool, err error) {
			a.clearRefreshBusy(gen)
			if !current || a.storeRestorePending.Load() || a.storeEpoch.Load() != epoch || a.refreshBusyGen != gen {
				return
			}
			if err != nil {
				a.setNoticeFor(winScopeMain, a.locText("刷新失败：读取配置失败：")+err.Error(), true)
				return
			}
			// A newer SQLite snapshot can name a different set of merge members.
			a.refreshConfigForEpochAsync(cfg, scope, epoch)
		}) {
			return
		}
	}
	// Lazy summaries carry no channels: hydrate the target before snapshotting so
	// refresh reconciliation never re-issues every channel's EntryID. A failed read
	// aborts the refresh: snapshotting the summary could later persist an empty list.
	if err := a.ensureConfigChannelsLoadedErr(cfg.ID); err != nil {
		a.clearRefreshBusy(gen)
		if errors.Is(err, errStoreRestorePending) {
			// The restore's UI reload takes over; this refresh belongs to the
			// pre-restore snapshot and must not report it as a read failure.
			return
		}
		a.setNoticeFor(winScopeMain, i18n.T(a.settings.language, "刷新失败：读取配置失败：")+err.Error(), true)
		return
	}
	a.invalidateConfigThumbnailsMaybeAsync(cfg)
	var client *http.Client
	if cfg.Type != model.ConfigTypeMerge {
		var clientErr error
		client, clientErr = a.httpClientForConfig(cfg)
		if clientErr != nil {
			a.clearRefreshBusy(gen)
			a.setNoticeFor(winScopeMain, i18n.T(a.settings.language, "刷新失败：")+clientErr.Error(), true)
			return
		}
	}
	// APTV Ch. 4.8: a merge refresh first refreshes its refreshable members, so
	// the rebuilt merged config sees fresh upstream channels.
	var memberJobs []mergeMemberRefreshJob
	if cfg.Type == model.ConfigTypeMerge {
		// Every required member must be hydrated before the merge snapshot is
		// captured. A member that stays a summary would contribute zero channels,
		// and saving that build would delete the member's channels from the merge
		// (P0 #1b): abort instead of persisting a partial playlist.
		if err := a.ensureMergeMembersLoaded(cfg); err != nil {
			a.clearRefreshBusy(gen)
			if errors.Is(err, errStoreRestorePending) {
				return
			}
			a.setNoticeFor(winScopeMain, i18n.T(a.settings.language, "刷新失败：读取配置失败：")+err.Error(), true)
			return
		}
		memberJobs = a.mergeMemberRefreshJobs(cfg)
	}
	targetID := cfg.ID
	targetTitle := cfg.DisplayTitle()
	startRev := a.configRevs[targetID]
	expectedDBRev := cfg.Rev
	depSnap := a.captureMergeDepState(cfg)
	expectedDeps := toExpectedStoreDeps(depSnap)
	baseSnap := shallowCloneConfig(cfg)
	cfgCopy := a.withEffectiveRequestHeaders(cfg)
	var allCopy []*model.Config
	if cfg.Type == model.ConfigTypeMerge {
		allCopy = make([]*model.Config, len(a.configs))
		for i, c := range a.configs {
			allCopy[i] = shallowCloneConfig(c)
		}
	}
	st := a.store

	// The toolbar busy label carries the config's own title, which no dictionary can hold:
	// the localized status word is composed with it instead of hardcoding the zh-Hans
	// sentence the toolbar used to show in every language (BUG-176). beginRefreshBusy
	// already installed that message for this generation.

	if !a.beginStoreWrite() {
		a.clearRefreshBusy(gen)
		return
	}
	go func() {
		writeDone := false
		finishWrite := func() {
			if !writeDone {
				writeDone = true
				a.endStoreWrite()
			}
		}
		defer finishWrite()
		memberOutcomes := make([]mergeMemberRefreshOutcome, 0, len(memberJobs))
		memberIdx := make(map[string]int, len(memberJobs))
		for _, mj := range memberJobs {
			if reqCtx.Err() != nil {
				break
			}
			out := mergeMemberRefreshOutcome{id: mj.id, startRev: mj.startRev}
			if mj.clientErr != nil {
				// No probe could run for this member; report it below instead of
				// letting the merge refresh look fully successful.
				out.failed = true
				memberIdx[mj.id] = len(memberOutcomes)
				memberOutcomes = append(memberOutcomes, out)
				continue
			}
			merr := source.RefreshConfig(reqCtx, mj.client, mj.snapshot, nil)
			if reqCtx.Err() != nil || errors.Is(merr, context.Canceled) {
				break
			}
			if merr != nil {
				out.failed = true
				// Mirror a single-config refresh failure: keep the member's saved
				// channels and persist Invalid=true, so the merge build consumes the
				// same channel list the store holds and the member shows as failed.
				out.prepared, out.saveErr = a.prepareRefreshedConfig(st, epoch, mj.baseSnap, nil, merr)
				if out.saveErr == nil && st != nil && out.prepared != nil {
					out.newRev, out.saveErr = a.savePreparedRefreshForEpoch(st, epoch, out.prepared, mj.expectedDBRev, nil)
					out.persisted = out.saveErr == nil
				}
			} else {
				out.prepared, out.saveErr = a.prepareRefreshedConfig(st, epoch, mj.baseSnap, mj.snapshot, nil)
				if out.saveErr == nil && st != nil && out.prepared != nil {
					out.newRev, out.saveErr = a.savePreparedRefreshForEpoch(st, epoch, out.prepared, mj.expectedDBRev, nil)
					out.persisted = out.saveErr == nil
				}
			}
			memberIdx[mj.id] = len(memberOutcomes)
			memberOutcomes = append(memberOutcomes, out)
		}
		if len(memberOutcomes) > 0 {
			for i, c := range allCopy {
				if c == nil {
					continue
				}
				idx, ok := memberIdx[c.ID]
				if !ok {
					continue
				}
				if out := memberOutcomes[idx]; out.prepared != nil && out.saveErr == nil {
					allCopy[i] = out.prepared.Config
				}
			}
			for _, out := range memberOutcomes {
				if out.prepared == nil || !out.persisted {
					continue
				}
				if dep, ok := expectedDeps[out.id]; ok {
					dep.Rev = out.newRev
					expectedDeps[out.id] = dep
				}
			}
		}
		err := source.RefreshConfig(reqCtx, client, cfgCopy, allCopy)
		if reqCtx.Err() != nil || errors.Is(err, context.Canceled) {
			finishWrite()
			a.dispatch(func() {
				a.clearRefreshBusy(gen)
			})
			return
		}
		// Reconcile IDs, normalize, marshal JSON, and atomically commit to SQLite completely off the UI thread.
		prepared, saveErr := a.prepareRefreshedConfig(st, epoch, baseSnap, cfgCopy, err)
		var newRev int64
		persisted := false
		if saveErr == nil && st != nil {
			newRev, saveErr = a.savePreparedRefreshForEpoch(st, epoch, prepared, expectedDBRev, expectedDeps)
			persisted = saveErr == nil
		}
		finishWrite()
		a.dispatchUI(changeCatalog, func() {
			// Evaluate cancellation before clearRefreshBusy releases (and cancels)
			// this generation's context; otherwise every success would look stale.
			stale := a.storeEpoch.Load() != epoch || a.storeRestorePending.Load() || reqCtx.Err() != nil ||
				errors.Is(err, context.Canceled) || a.refreshBusyGen != gen
			a.clearRefreshBusy(gen)
			if stale {
				return
			}
			// Upstream member results land first so memory holds the same member
			// revisions the merge build consumed.
			failedMembers := 0
			for _, out := range memberOutcomes {
				if out.failed {
					failedMembers++
				}
				if out.prepared == nil || out.saveErr != nil {
					continue
				}
				_, _ = a.applyPreparedCommittedRefresh(out.id, out.startRev, nil, out.prepared, out.newRev, out.persisted, nil)
			}
			applyDeps := depSnap
			if !persisted && len(depSnap) > 0 {
				// A store-less build has no SQLite dep check; re-read the in-memory
				// dependency generations after applying the member results.
				applyDeps = a.captureMergeDepState(cfg)
			}
			applied, commitErr := a.applyPreparedCommittedRefresh(targetID, startRev, applyDeps, prepared, newRev, persisted, saveErr)
			if commitErr != nil {
				a.setNoticeFor(winScopeMain, i18n.T(a.settings.language, "保存刷新结果失败：")+commitErr.Error(), true)
				return
			}
			if !applied {
				a.setNoticeFor(winScopeMain, i18n.T(a.settings.language, "配置或其来源在刷新期间已变更，已跳过本次结果"), false)
				return
			}
			if err != nil {
				a.setNoticeFor(winScopeMain, i18n.T(a.settings.language, "刷新失败：")+err.Error(), true)
				return
			}
			notice := fmt.Sprintf(i18n.T(a.settings.language, "已刷新「%s」，共 %d 个频道"), targetTitle, prepared.Config.ChannelCount)
			if failedMembers > 0 {
				// The merge was rebuilt from member playlists that were not
				// refreshed (or could not be probed), so this is not a clean
				// success: say how many upstream members failed.
				failure := fmt.Sprintf(i18n.T(a.settings.language, "%d 个配置刷新失败"), failedMembers)
				a.setNoticeFor(winScopeMain, notice+" · "+failure, true)
				return
			}
			a.setNoticeFor(winScopeMain, notice, false)
		})
	}()
}

type batchRefreshJob struct {
	id            string
	title         string
	startRev      uint64
	expectedDBRev int64
	depSnap       map[string]depRevState
	expectedDeps  map[string]store.ExpectedDepState
	baseSnap      *model.Config
	snapshot      *model.Config
	client        *http.Client
}

// formatBatchRefreshSummary renders the final notice of a batch refresh. Every branch goes
// through the dictionary: the summaries used to be hardcoded zh-Hans, so a user on any other
// language got Chinese text for the headline result of the whole operation (BUG-176).
func (a *app) formatBatchRefreshSummary(succeeded, failed, skipped int) (string, bool) {
	t := a.locText
	switch {
	case failed == 0 && skipped == 0 && succeeded > 0:
		return fmt.Sprintf(t("已刷新全部 %d 个配置"), succeeded), false
	case succeeded == 0 && failed == 0 && skipped > 0:
		return fmt.Sprintf(t("已跳过 %d 个已变更的配置"), skipped), false
	case failed == 0 && skipped > 0:
		return fmt.Sprintf(t("已刷新 %d 个配置，%d 个跳过"), succeeded, skipped), false
	case succeeded > 0 && failed > 0 && skipped > 0:
		return fmt.Sprintf(t("已刷新 %d 个配置，%d 个失败，%d 个跳过"), succeeded, failed, skipped), true
	case succeeded > 0 && failed > 0:
		return fmt.Sprintf(t("已刷新 %d 个配置，%d 个失败"), succeeded, failed), true
	case failed > 0 && skipped > 0:
		return fmt.Sprintf(t("%d 个配置刷新失败，%d 个跳过"), failed, skipped), true
	case failed > 0:
		return fmt.Sprintf(t("%d 个配置刷新失败"), failed), true
	default:
		return "", false
	}
}

func (a *app) refreshAllConfigsAsync() {
	ids := make([]string, 0, len(a.configs))
	for _, c := range a.configs {
		if isConfigRefreshable(c) {
			ids = append(ids, c.ID)
		}
	}
	if len(ids) == 0 {
		a.setNoticeFor(winScopeMain, i18n.T(a.settings.language, "当前没有可远程刷新的配置"), false)
		return
	}
	a.refreshConfigIDsWithContextAsync(a.baseContext(), ids, false)
}

// dueAutoRefreshConfigs returns IDs of non-archived refreshable configs with AutoRefresh enabled
// whose refresh interval has elapsed at now.
func (a *app) dueAutoRefreshConfigs(now time.Time) []string {
	var due []string
	for _, c := range a.configs {
		if !isConfigRefreshable(c) || !c.AutoRefresh {
			continue
		}
		mins := c.RefreshInterval
		if mins <= 0 {
			mins = model.DefaultRefreshIntervalMinutes
		}
		if c.UpdatedAt.IsZero() || now.Sub(c.UpdatedAt) >= time.Duration(mins)*time.Minute {
			due = append(due, c.ID)
		}
	}
	return due
}

// triggerDueAutoRefreshes kicks off background refreshes for all due AutoRefresh configs when idle.
func (a *app) triggerDueAutoRefreshes(now time.Time) int {
	return a.triggerDueAutoRefreshesWithContext(a.baseContext(), now)
}

func (a *app) triggerDueAutoRefreshesWithContext(ctx context.Context, now time.Time) int {
	if ctx != nil && ctx.Err() != nil {
		return 0
	}
	if a.busyMessage != "" {
		return 0
	}
	due := a.dueAutoRefreshConfigs(now)
	if len(due) == 0 {
		return 0
	}
	a.refreshConfigIDsWithContextAsync(ctx, due, true)
	return len(due)
}

// foregroundRefreshReport summarizes one APTV Ch. 2.4 foreground refresh pass.
type foregroundRefreshReport struct {
	dueRefresh int
	epgStale   bool
	epgRefresh bool
}

// handleAppForeground is the APTV Ch. 2.4 AppForegroundRefreshCoordinator: when
// the app returns to the foreground, a stale guide for the config in playback is
// refreshed and due auto-refresh configs are kicked. It is a no-op while another
// refresh owns the busy latch or the app is shutting down.
func (a *app) handleAppForeground(now time.Time) foregroundRefreshReport {
	var report foregroundRefreshReport
	if a.isShuttingDown() || a.busyMessage != "" {
		return report
	}
	report.epgStale = a.activeEPGStale(now)
	if report.epgStale {
		report.epgRefresh = a.refreshActiveEPGOnForeground()
	}
	report.dueRefresh = a.triggerDueAutoRefreshes(now)
	return report
}

// activeEPGStale reports whether the guide the player would serve right now is
// missing or older than the configured refresh interval (APTV Ch. 2.4). It
// probes the exact cache keys the player lookup writes, so credentialed guide
// URLs, url-tvg fallbacks and inherited merge-member guides resolve to the
// guide actually in playback instead of the sidebar's raw URL string. When a
// channel is playing, the probe is scoped to that channel and to the civil day
// the drawer is showing: a DIYP schedule cached for another channel or day
// must not make the playing guide look fresh.
func (a *app) activeEPGStale(now time.Time) bool {
	if !a.settings.enableEPG || a.epgMgr == nil {
		return false
	}
	specs := a.activeEPGSources()
	if len(specs) == 0 {
		return false
	}
	interval := time.Duration(max(30, int(a.settings.refreshInterval))) * time.Minute
	var ch model.Channel
	var day time.Time
	if a.player.channel != nil {
		ch = a.activeRouteChannel()
		if ch == nil {
			ch = a.player.channel
		}
		// A zero selection means the normal "now" lookup; the manager defaults
		// it to now, while a backfilled past day is probed as that day.
		day = a.playerExtra().epgSelectedDate
	}
	return !a.epgMgr.HasFreshCacheForChannel(specs, ch, day, now, interval)
}

// refreshActiveEPGOnForeground re-runs the player's guide lookup for a guide the
// foreground pass judged stale. The refresh is forced: a plain lookup would
// serve the same cached schedule that just failed the staleness check, so
// foreground refresh would never actually refetch a guide aged past the refresh
// interval (P2 #13). A lookup already in flight is left running: restarting it
// would cancel the request whose result is about to be published. A backfilled
// date the user is viewing is preserved, so the foreground pass never silently
// jumps back to today.
func (a *app) refreshActiveEPGOnForeground() bool {
	if a.player.channel == nil || !a.hasDispatcher() || a.player.epgLoading {
		return false
	}
	if selDate := a.playerExtra().epgSelectedDate; !selDate.IsZero() {
		a.loadPlayerEPGForDateAsync(selDate, true)
	} else {
		a.loadPlayerEPGAsyncWithForce(true)
	}
	return true
}

// activeEPGSources resolves the guide sources a player EPG lookup would query
// right now. With live playback it mirrors loadPlayerEPGAsyncWithForce: the
// playing channel's config, url-tvg lists, inherited merge-member guides and
// legacy Xtream owners, all bound to the same proxy transport. Without
// playback it falls back to the sidebar config plus the global default and
// backup guides, and returns nil when no guide source is configured.
func (a *app) activeEPGSources() []epg.SourceSpec {
	if !a.settings.enableEPG || a.epgMgr == nil {
		return nil
	}
	cfg := a.activeConfig()
	playing := a.player.channel != nil
	if playing {
		if a.player.channel[model.KeySkipGlobalHeaders] == "1" {
			// loadPlayerEPGAsyncWithForce refuses to query guides for routes that
			// opt out of global headers, so no cache entry can exist for them.
			return nil
		}
		cfg = a.findConfigByID(a.player.configID)
	}
	effCfg := a.withEffectiveEPGHeaders(cfg)

	var route model.Channel
	var members []*model.Config
	var memberConfigs map[string]*model.Config
	var legacyOwner *model.Config
	if playing {
		route = a.activeRouteChannel()
		if route == nil {
			route = a.player.channel
		}
		route = route.Clone()
		stalkerCmd, _, _, _, _ := a.stalkerParamsForChannel(nil, route)
		det := source.DetectURL(route.URL())
		if cfg != nil && cfg.Type == model.ConfigTypeMerge && stalkerCmd == "" &&
			(strings.TrimSpace(route[model.KeyStreamID]) != "" || det.Kind == source.URLKindXtreamChannel) &&
			strings.TrimSpace(route[model.KeyXtreamServer]) == "" &&
			strings.TrimSpace(route[model.KeyXtreamUser]) == "" &&
			strings.TrimSpace(route[model.KeyXtreamPass]) == "" {
			if owner := a.findLegacyXtreamOwner(cfg, route); owner != nil {
				legacyOwner = owner
				route[model.KeyXtreamServer] = strings.TrimSpace(owner.RemoteURL)
				route[model.KeyXtreamUser] = strings.TrimSpace(owner.Username)
				route[model.KeyXtreamPass] = strings.TrimSpace(owner.Password)
				if strings.TrimSpace(route[model.KeyStreamID]) == "" {
					route[model.KeyStreamID] = det.StreamID
				}
			}
		}
		members, memberConfigs = a.mergeEPGMembers(cfg, route)
	}
	sources := epg.BuildSourcePriorityWithMergeMembers(
		effCfg,
		route,
		members,
		a.settings.epgDefaultURL,
		a.settings.epgBackupURL1,
		a.settings.epgBackupURL2,
		a.settings.epgBackupURL3,
	)
	if len(sources) == 0 {
		return nil
	}
	a.bindEPGSourceTransports(sources, cfg, route, memberConfigs, legacyOwner)
	return sources
}

// bindEPGSourceTransports attaches the proxy client and cache identity that
// loadPlayerEPGAsyncWithForce resolves for each source, so a cache probe asks
// for the exact keys the lookup writes instead of a transport-agnostic guess.
// Headers, transport keys and cache-validity snapshots must stay byte-identical
// to that lookup: they are hash inputs of the EPG cache key.
func (a *app) bindEPGSourceTransports(sources []epg.SourceSpec, cfg *model.Config, route model.Channel, memberConfigs map[string]*model.Config, legacyOwner *model.Config) {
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
	var globalHdrs map[string]string
	globalUA := defaultPlatformUserAgent()
	if route == nil || route[model.KeySkipGlobalHeaders] != "1" {
		globalHdrs = source.ParseCustomHeaders(a.settings.customHTTPHeaders)
		globalUA = a.resolveUA(a.settings.customUserAgent)
	}
	transports := make(map[requestScope]requestTransport)
	var snap *source.SystemProxySnapshot
	for i := range sources {
		spec := &sources[i]
		scope := requestScope{cfg: cfg}
		routeCh := route
		switch {
		case spec.MergeMemberID != "":
			scope.cfg = memberConfigs[spec.MergeMemberID]
			if spec.MergeMemberID != route[model.KeyMergeSourceID] {
				scope.configOnly = true
				routeCh = nil
			}
		case spec.FromConfig && cfg != nil && cfg.Type == model.ConfigTypeMerge:
			scope.configOnly = true
			routeCh = nil
		case !spec.FromConfig && strings.EqualFold(spec.Kind, "xtream") && legacyOwner != nil:
			scope.cfg = legacyOwner
			ua, _, headers := a.resolveChannelHeaders(legacyOwner, route)
			headers["User-Agent"] = ua
			spec.Headers = headers
		}
		if len(spec.Headers) == 0 {
			merged := make(map[string]string, len(globalHdrs)+1)
			if globalUA != "" {
				merged["User-Agent"] = globalUA
			}
			if !spec.FromConfig {
				for k, v := range globalHdrs {
					if strings.EqualFold(k, "User-Agent") {
						v = a.resolveUA(v)
					}
					merged[k] = v
				}
			}
			spec.Headers = merged
		}
		transport, ok := transports[scope]
		if !ok {
			transport.proxyURL, transport.err = a.resolveProxyURLForChannel(scope.cfg, routeCh)
			if transport.err == nil {
				transport.client, transport.err = a.httpClientForChannel(scope.cfg, routeCh)
			}
			transport.disableSystemProxy = a.disableSystemProxyForChannel(scope.cfg, routeCh)
			transports[scope] = transport
		}
		spec.Client, spec.ClientErr = transport.client, transport.err
		if transport.err != nil {
			continue
		}
		switch {
		case transport.proxyURL != "":
			spec.TransportKey = "proxy:" + transport.proxyURL
		case transport.disableSystemProxy:
			spec.TransportKey = "direct"
		default:
			if snap == nil {
				snap = source.CaptureSystemProxySnapshot()
			}
			rawURL := spec.URL
			spec.TransportKey = snap.TransportKey(rawURL)
			// The callback runs during the cache probe, after the player's own
			// snapshot is gone, so bind the URL by value.
			spec.CacheValid = func() bool { return snap.CacheValid(rawURL) }
			spec.NativeHops = snap.ObservedNativeHops
			spec.ValidateHops = snap.ValidateNativeHops
		}
	}
}

func (a *app) updateAutoRefreshAvailability() {
	a.hasAutoRefreshConfigs.Store(slices.ContainsFunc(a.configs, func(cfg *model.Config) bool {
		return isConfigRefreshable(cfg) && cfg.AutoRefresh
	}))
}

func (a *app) startAutoRefreshScheduler(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	go func() {
		ticker := time.NewTicker(1 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if ctx.Err() != nil {
					return
				}
				if !a.hasAutoRefreshConfigs.Load() {
					continue
				}
				a.dispatchUIQuiet(func() uiChange {
					if a.triggerDueAutoRefreshesWithContext(ctx, now) > 0 {
						return changeCatalog | changeCatalogCards
					}
					return 0
				})
			}
		}
	}()
}

const autoRefreshErrorCooldown = 10 * time.Minute

func (a *app) shouldEmitAutoRefreshError(failedIDs []string) bool {
	if a.autoRefreshLastErrAt == nil {
		a.autoRefreshLastErrAt = make(map[string]time.Time)
	}
	now := time.Now()
	if len(failedIDs) == 0 {
		if now.Sub(a.autoRefreshLastErrAt[""]) >= autoRefreshErrorCooldown {
			a.autoRefreshLastErrAt[""] = now
			return true
		}
		return false
	}
	emit := false
	for _, id := range failedIDs {
		if now.Sub(a.autoRefreshLastErrAt[id]) >= autoRefreshErrorCooldown {
			a.autoRefreshLastErrAt[id] = now
			emit = true
		}
	}
	return emit
}

func (a *app) refreshConfigIDsWithContextAsync(ctx context.Context, ids []string, isAuto bool) {
	epoch := a.storeEpoch.Load()
	if ctx == nil {
		ctx = a.baseContext()
	}
	if ctx.Err() != nil || a.busyMessage != "" || len(ids) == 0 || a.storeRestorePending.Load() {
		return
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}

	type hydratedConfigResult struct {
		target configChannelLoad
		fresh  *model.Config
		err    error
	}

	installHydrated := func(target configChannelLoad, fresh *model.Config, readErr error) error {
		cur := a.findConfigByID(target.id)
		if cur == nil || a.channelsLoaded[target.id] {
			return nil
		}
		if readErr != nil {
			return readErr
		}
		if fresh == nil || fresh.ID != target.id || cur != target.config || cur.Rev != target.rev ||
			a.configRevs[target.id] != target.memRev || fresh.Rev < cur.Rev {
			return store.ErrConfigConflict
		}
		fresh.Selected = cur.Selected
		if cur.Rev != fresh.Rev {
			a.bumpConfigRev(target.id)
		} else {
			fresh.Seq = cur.Seq
			if cur.Title != fresh.Title || cur.RemoteURL != fresh.RemoteURL || cur.Archive != fresh.Archive {
				a.configsViewRev++
			}
		}
		*cur = *fresh
		a.markConfigChannelsLoaded(target.id)
		return nil
	}

	hydrateOffThread := func(st *store.Store, gen uint64, reqCtx context.Context, targets []configChannelLoad, done func(map[string]error)) {
		if a.isShuttingDown() || !a.beginStoreWrite() {
			a.clearRefreshBusy(gen)
			return
		}
		go func() {
			writeDone := false
			finishWrite := func() {
				if !writeDone {
					writeDone = true
					a.endStoreWrite()
				}
			}
			defer finishWrite()
			hydrated := make([]hydratedConfigResult, len(targets))
			for i, target := range targets {
				hydrated[i].target = target
				if reqCtx.Err() != nil {
					break
				}
				if hook := a.testBeforeRefreshHydrateRead; hook != nil {
					hook(target.id)
				}
				fresh, err := a.readConfigForEpoch(st, epoch, target.id)
				if err == nil {
					fresh.NormalizeDefaults()
				}
				hydrated[i].fresh = fresh
				hydrated[i].err = err
			}
			finishWrite()
			a.dispatchUI(changeCatalog, func() {
				if a.isShuttingDown() || a.store != st || a.storeEpoch.Load() != epoch ||
					a.storeRestorePending.Load() || reqCtx.Err() != nil || a.refreshBusyGen != gen {
					a.clearRefreshBusy(gen)
					return
				}
				errs := make(map[string]error, len(hydrated))
				for _, h := range hydrated {
					if err := installHydrated(h.target, h.fresh, h.err); err != nil {
						errs[h.target.id] = err
					}
				}
				done(errs)
			})
		}()
	}

	startRefreshStages := func(claimedGen uint64, curCtx context.Context, stage1HydrateErrs map[string]error) {
		var primaryJobs []batchRefreshJob
		mergeIDs := make([]string, 0)
		var preFailed int
		var preFailedIDs []string
		var firstPreErr error
		notePreFailure := func(id string, err error) {
			if err == nil {
				return
			}
			preFailed++
			preFailedIDs = append(preFailedIDs, id)
			if firstPreErr == nil {
				firstPreErr = err
			}
		}
		asyncHydrated := stage1HydrateErrs != nil
		for _, c := range a.configs {
			if !want[c.ID] || !isConfigRefreshable(c) {
				continue
			}
			// A lazily listed config must be hydrated before its refresh baseline is
			// snapshotted, or a failed refresh could later persist an empty channel list.
			// A failed store read aborts this config instead of snapshotting its summary.
			if asyncHydrated {
				if !a.channelsLoaded[c.ID] {
					if err := stage1HydrateErrs[c.ID]; err != nil {
						notePreFailure(c.ID, fmt.Errorf("读取配置失败：%w", err))
					}
					continue
				}
			} else if err := a.ensureConfigChannelsLoadedErr(c.ID); err != nil {
				if errors.Is(err, errStoreRestorePending) {
					// A restore overtook this refresh; its UI reload republishes the
					// restored snapshot and this pre-restore batch has nothing to add.
					if claimedGen != 0 {
						a.clearRefreshBusy(claimedGen)
					}
					return
				}
				notePreFailure(c.ID, fmt.Errorf("读取配置失败：%w", err))
				continue
			}
			if c.Type == model.ConfigTypeMerge {
				mergeIDs = append(mergeIDs, c.ID)
			} else {
				jobClient, clientErr := a.httpClientForConfig(c)
				if clientErr != nil {
					notePreFailure(c.ID, clientErr)
					continue
				}
				primaryJobs = append(primaryJobs, batchRefreshJob{
					id:            c.ID,
					title:         c.DisplayTitle(),
					startRev:      a.configRevs[c.ID],
					expectedDBRev: c.Rev,
					baseSnap:      shallowCloneConfig(c),
					snapshot:      a.withEffectiveRequestHeaders(c),
					client:        jobClient,
				})
			}
		}
		totalJobs := len(primaryJobs) + len(mergeIDs)
		if totalJobs == 0 {
			if claimedGen != 0 {
				a.clearRefreshBusy(claimedGen)
			}
			if firstPreErr != nil {
				if !isAuto || a.shouldEmitAutoRefreshError(preFailedIDs) {
					if isAuto {
						// Background failures coalesce while the Main queue is undrained.
						a.setBackgroundNoticeFor(winScopeMain, i18n.T(a.settings.language, "刷新失败：")+firstPreErr.Error(), true)
					} else {
						a.setNoticeFor(winScopeMain, i18n.T(a.settings.language, "刷新失败：")+firstPreErr.Error(), true)
					}
				}
			}
			return
		}
		var client *http.Client
		message := fmt.Sprintf(a.locText("正在刷新 %d 个配置..."), totalJobs)
		if isAuto {
			message = fmt.Sprintf(a.locText("正在自动刷新 %d 个配置..."), totalJobs)
		}
		gen := claimedGen
		refreshCtx := curCtx
		if gen == 0 {
			gen, refreshCtx = a.beginRefreshBusy(curCtx, message)
		} else if a.refreshBusyGen == gen && a.busyMessage != message {
			a.setRefreshBusyMessage(message)
		}
		// Same restore gap as the single-config path: a commit between the
		// admission check at the top and here leaves `epoch` naming the previous
		// snapshot while the store already holds the restored one.
		if a.storeRestorePending.Load() || a.storeEpoch.Load() != epoch || refreshCtx.Err() != nil || a.refreshBusyGen != gen {
			a.clearRefreshBusy(gen)
			return
		}
		st := a.store

		// Stage 2 builds and commits merge configs strictly against successfully persisted upstream configs.
		runMergeStage := func(succeeded, failed, skipped int, failedIDs []string) {
			if a.storeEpoch.Load() != epoch || a.storeRestorePending.Load() || refreshCtx.Err() != nil || a.refreshBusyGen != gen {
				a.clearRefreshBusy(gen)
				return
			}
			launchMergeWorkers := func(memberHydrateErrs map[string]error) {
				var mergeJobs []batchRefreshJob
				asyncMembers := memberHydrateErrs != nil || (a.hasDispatcher() && st != nil)
				for _, mid := range mergeIDs {
					mCfg := a.findConfigByID(mid)
					if !isConfigRefreshable(mCfg) {
						skipped++
						continue
					}
					// Merge builds read member channels: hydrate them before capturing the
					// committed copy the stage-2 worker consumes. A member that cannot be
					// hydrated aborts this merge as failed; rebuilding from the remaining
					// members would persist a partial playlist (P0 #1b).
					if asyncMembers {
						memberFailed := false
						for _, member := range a.mergeConfigMembers(mCfg) {
							if !a.channelsLoaded[member.ID] || (memberHydrateErrs != nil && memberHydrateErrs[member.ID] != nil) {
								memberFailed = true
								break
							}
						}
						if memberFailed {
							failed++
							failedIDs = append(failedIDs, mCfg.ID)
							continue
						}
					} else if err := a.ensureMergeMembersLoaded(mCfg); err != nil {
						if errors.Is(err, errStoreRestorePending) {
							a.clearRefreshBusy(gen)
							return
						}
						failed++
						failedIDs = append(failedIDs, mCfg.ID)
						continue
					}
					depSnap := a.captureMergeDepState(mCfg)
					mergeJobs = append(mergeJobs, batchRefreshJob{
						id:            mCfg.ID,
						title:         mCfg.DisplayTitle(),
						startRev:      a.configRevs[mCfg.ID],
						expectedDBRev: mCfg.Rev,
						depSnap:       depSnap,
						expectedDeps:  toExpectedStoreDeps(depSnap),
						baseSnap:      shallowCloneConfig(mCfg),
						snapshot:      shallowCloneConfig(mCfg),
					})
				}
				if len(mergeJobs) == 0 {
					a.clearRefreshBusy(gen)
					if !isAuto || (failed > 0 && a.shouldEmitAutoRefreshError(failedIDs)) {
						if msg, isErr := a.formatBatchRefreshSummary(succeeded, failed, skipped); msg != "" {
							if isAuto {
								a.setBackgroundNoticeFor(winScopeMain, msg, isErr)
							} else {
								a.setNoticeFor(winScopeMain, msg, isErr)
							}
						}
					}
					return
				}
				committedCopy := make([]*model.Config, len(a.configs))
				for i, c := range a.configs {
					committedCopy[i] = shallowCloneConfig(c)
				}
				if !a.beginStoreWrite() {
					a.clearRefreshBusy(gen)
					return
				}
				go func() {
					writeDone := false
					finishWrite := func() {
						if !writeDone {
							writeDone = true
							a.endStoreWrite()
						}
					}
					defer finishWrite()
					type outcome struct {
						job       batchRefreshJob
						err       error
						prepared  *store.PreparedConfigSave
						newRev    int64
						persisted bool
						saveErr   error
					}
					results := make([]outcome, 0, len(mergeJobs))
					for _, job := range mergeJobs {
						if refreshCtx.Err() != nil {
							break
						}
						err := source.RefreshConfig(refreshCtx, client, job.snapshot, committedCopy)
						if refreshCtx.Err() != nil || errors.Is(err, context.Canceled) {
							break
						}
						prepared, saveErr := a.prepareRefreshedConfig(st, epoch, job.baseSnap, job.snapshot, err)
						var newRev int64
						persisted := false
						if saveErr == nil && st != nil {
							newRev, saveErr = a.savePreparedRefreshForEpoch(st, epoch, prepared, job.expectedDBRev, job.expectedDeps)
							persisted = saveErr == nil
						}
						results = append(results, outcome{
							job:       job,
							err:       err,
							prepared:  prepared,
							newRev:    newRev,
							persisted: persisted,
							saveErr:   saveErr,
						})
					}
					finishWrite()
					a.dispatchUI(changeCatalog, func() {
						// The pending-check must precede clearRefreshBusy: releasing the
						// latch cancels refreshCtx, which would otherwise mark this refresh stale.
						stale := a.storeEpoch.Load() != epoch || a.storeRestorePending.Load() ||
							refreshCtx.Err() != nil || a.refreshBusyGen != gen
						a.clearRefreshBusy(gen)
						if stale {
							return
						}
						for _, r := range results {
							applied, commitErr := a.applyPreparedCommittedRefresh(r.job.id, r.job.startRev, r.job.depSnap, r.prepared, r.newRev, r.persisted, r.saveErr)
							switch {
							case commitErr != nil || (applied && r.err != nil):
								failed++
								failedIDs = append(failedIDs, r.job.id)
							case !applied:
								skipped++
							default:
								succeeded++
							}
						}
						if !isAuto || (failed > 0 && a.shouldEmitAutoRefreshError(failedIDs)) {
							if msg, isErr := a.formatBatchRefreshSummary(succeeded, failed, skipped); msg != "" {
								if isAuto {
									a.setBackgroundNoticeFor(winScopeMain, msg, isErr)
								} else {
									a.setNoticeFor(winScopeMain, msg, isErr)
								}
							}
						}
					})
				}()
			}

			if a.hasDispatcher() && st != nil {
				var uncachedMembers []configChannelLoad
				seenUncached := make(map[string]bool)
				for _, mid := range mergeIDs {
					mCfg := a.findConfigByID(mid)
					if !isConfigRefreshable(mCfg) {
						continue
					}
					for _, member := range a.mergeConfigMembers(mCfg) {
						if !a.channelsLoaded[member.ID] && !seenUncached[member.ID] {
							seenUncached[member.ID] = true
							uncachedMembers = append(uncachedMembers, a.captureConfigChannelLoad(member))
						}
					}
				}
				if len(uncachedMembers) > 0 {
					hydrateOffThread(st, gen, refreshCtx, uncachedMembers, launchMergeWorkers)
					return
				}
			}
			launchMergeWorkers(nil)
		}

		if len(primaryJobs) == 0 {
			runMergeStage(0, preFailed, 0, preFailedIDs)
			return
		}

		// Stage 1 refreshes and commits all primary (non-merge) configs off the UI thread first.
		if !a.beginStoreWrite() {
			a.clearRefreshBusy(gen)
			return
		}
		go func() {
			writeDone := false
			finishWrite := func() {
				if !writeDone {
					writeDone = true
					a.endStoreWrite()
				}
			}
			defer finishWrite()
			type outcome struct {
				job       batchRefreshJob
				err       error
				prepared  *store.PreparedConfigSave
				newRev    int64
				persisted bool
				saveErr   error
			}
			results := make([]outcome, 0, len(primaryJobs))
			for _, job := range primaryJobs {
				if refreshCtx.Err() != nil {
					break
				}
				err := source.RefreshConfig(refreshCtx, job.client, job.snapshot, nil)
				if refreshCtx.Err() != nil || errors.Is(err, context.Canceled) {
					break
				}
				prepared, saveErr := a.prepareRefreshedConfig(st, epoch, job.baseSnap, job.snapshot, err)
				var newRev int64
				persisted := false
				if saveErr == nil && st != nil {
					newRev, saveErr = a.savePreparedRefreshForEpoch(st, epoch, prepared, job.expectedDBRev, nil)
					persisted = saveErr == nil
				}
				results = append(results, outcome{
					job:       job,
					err:       err,
					prepared:  prepared,
					newRev:    newRev,
					persisted: persisted,
					saveErr:   saveErr,
				})
			}
			finishWrite()
			a.dispatchUI(changeCatalog, func() {
				if a.storeEpoch.Load() != epoch || a.storeRestorePending.Load() || refreshCtx.Err() != nil || a.refreshBusyGen != gen {
					a.clearRefreshBusy(gen)
					return
				}
				succeeded, failed, skipped := 0, 0, 0
				failedIDs := slices.Clone(preFailedIDs)
				for _, r := range results {
					applied, commitErr := a.applyPreparedCommittedRefresh(r.job.id, r.job.startRev, nil, r.prepared, r.newRev, r.persisted, r.saveErr)
					switch {
					case commitErr != nil || (applied && r.err != nil):
						failed++
						failedIDs = append(failedIDs, r.job.id)
					case !applied:
						skipped++
					default:
						succeeded++
					}
				}
				runMergeStage(succeeded, failed+preFailed, skipped, failedIDs)
			})
		}()
	}

	if a.hasDispatcher() && a.store != nil {
		var candidateCount int
		var uncached []configChannelLoad
		for _, c := range a.configs {
			if !want[c.ID] || !isConfigRefreshable(c) {
				continue
			}
			candidateCount++
			if !a.channelsLoaded[c.ID] {
				uncached = append(uncached, a.captureConfigChannelLoad(c))
			}
		}
		if candidateCount == 0 {
			return
		}
		if len(uncached) > 0 {
			initMsg := fmt.Sprintf(a.locText("正在刷新 %d 个配置..."), candidateCount)
			if isAuto {
				initMsg = fmt.Sprintf(a.locText("正在自动刷新 %d 个配置..."), candidateCount)
			}
			gen, refreshCtx := a.beginRefreshBusy(ctx, initMsg)
			if a.storeRestorePending.Load() || a.storeEpoch.Load() != epoch || a.isShuttingDown() {
				a.clearRefreshBusy(gen)
				return
			}
			hydrateOffThread(a.store, gen, refreshCtx, uncached, func(errs map[string]error) {
				startRefreshStages(gen, refreshCtx, errs)
			})
			return
		}
	}

	startRefreshStages(0, ctx, nil)
}

const localPlaylistPathKey = "localPlaylistPath"

type pendingLocalPlaylistImport struct {
	epoch, winGen uint64
}

func (a *app) findImportedLocalPlaylist(path string) *model.Config {
	for _, cfg := range a.configs {
		if cfg.Type == model.ConfigTypeLocal && !cfg.Archive && cfg.MetaData[localPlaylistPathKey] == path {
			return cfg
		}
	}
	return nil
}

func (a *app) reuseImportedLocalPlaylist(path, pathKey string) bool {
	cfg := a.findImportedLocalPlaylist(pathKey)
	if cfg == nil {
		return false
	}
	if a.selectConfig(cfg.ID) == nil {
		a.recordRecentFiles(a.baseContext(), []string{path}, winScopeMain)
	}
	return true
}

// importDroppedFileAsync does playlist I/O off the UI thread and publishes recents after save.
func (a *app) importDroppedFileAsync(pathCopy string, winGen uint64) {
	a.importDroppedFileForEpochAsync(pathCopy, winGen, a.storeEpoch.Load())
}

func (a *app) importDroppedFileForEpochAsync(pathCopy string, winGen uint64, expectedEpoch uint64) {
	if a.storeRestorePending.Load() || a.storeEpoch.Load() != expectedEpoch {
		return
	}
	abs, err := filepath.Abs(pathCopy)
	if err != nil {
		return
	}
	pathKey := launchEchoFileTargetForOS(abs, runtime.GOOS)
	if a.reuseImportedLocalPlaylist(abs, pathKey) {
		return
	}
	epoch := expectedEpoch
	if pending, ok := a.localPlaylistImports[pathKey]; ok && pending.epoch == epoch {
		// A reopened Main window can adopt the already-running import.
		pending.winGen = winGen
		a.localPlaylistImports[pathKey] = pending
		return
	}
	if a.localPlaylistImports == nil {
		a.localPlaylistImports = make(map[string]pendingLocalPlaylistImport)
	}
	a.localPlaylistImports[pathKey] = pendingLocalPlaylistImport{epoch: epoch, winGen: winGen}
	finish := func() {
		if pending, ok := a.localPlaylistImports[pathKey]; ok && pending.epoch == epoch {
			delete(a.localPlaylistImports, pathKey)
		}
	}
	seq := a.nextConfigSeq()
	go func() {
		cfg, err := source.ImportLocalFile(abs, "")
		var prepared *store.PreparedConfigSave
		if err == nil {
			if cfg.MetaData == nil {
				cfg.MetaData = make(map[string]string)
			}
			cfg.MetaData[localPlaylistPathKey] = pathKey
			cfg.ID = store.NewID("cfg")
			cfg.Seq = seq
			cfg.Selected = true
			prepared, err = store.PrepareConfigSaveNormalized(cfg)
		}
		a.dispatch(func() {
			pendingWinGen := a.localPlaylistImports[pathKey].winGen
			if a.isShuttingDown() || (pendingWinGen != 0 && a.currentMainWinGen() != pendingWinGen) ||
				a.storeRestorePending.Load() || a.storeEpoch.Load() != epoch {
				finish()
				return
			}
			if err != nil {
				finish()
				a.setNotice(i18n.T(a.settings.language, "拖入导入失败：")+err.Error(), true)
				return
			}
			if a.reuseImportedLocalPlaylist(abs, pathKey) {
				finish()
				return
			}
			a.commitPreparedNewConfigForEpochWithActivate(epoch, prepared, nil, true, a.dispatch, func(saved *model.Config) {
				finish()
				a.recordRecentFiles(a.baseContext(), []string{abs}, winScopeMain)
				a.setNotice(fmt.Sprintf(i18n.T(a.settings.language, "已导入拖入文件「%s」（%d 个频道）"), saved.DisplayTitle(), saved.ChannelCount), false)
			}, func(saveErr error) {
				finish()
				a.setNotice(i18n.T(a.settings.language, "保存失败：")+saveErr.Error(), true)
			})
		})
	}()
}

var localPlaylistOpenDialog = mygo.Dialog.Open

func (a *app) importLocalFileDialogAsync(fromAddModal bool) {
	modalGen := a.addModalGen
	epoch := a.storeEpoch.Load()
	winGen := a.currentMainWinGen()
	customTitle, epgURL := "", ""
	var win *mygo.Window
	var submitSeq uint64
	if fromAddModal {
		if a.addConfigSubmitBlocked() || !a.validateAddConfigEPGURL() {
			return
		}
		if a.hasConfigFormWindow() {
			win = a.currentConfigFormWindow()
		}
		epgURL = strings.TrimSpace(a.formEPGURL)
		customTitle = strings.TrimSpace(a.formTitle)
		submitSeq = a.beginAddConfigSubmit()
		a.formError = ""
		a.addModalBusy = true
	}
	if win == nil {
		win = a.mainWindow()
	}
	seq := a.nextConfigSeq()
	// The dialog runs on its own goroutine, so its localized title and filter names are
	// resolved here, on the UI thread, before it starts (BUG-176).
	dialogTitle := a.locText("选择直播源文件")
	dialogFilterName := a.locText("直播源列表")
	openDialog := localPlaylistOpenDialog
	go func() {
		paths, err := openDialog(mygo.OpenDialogOptions{
			Parent:      win,
			Title:       dialogTitle,
			DefaultPath: defaultOpenDialogPath(),
			Filters: []mygo.FileFilter{
				{Name: dialogFilterName, Extensions: []string{"m3u", "m3u8", "txt"}},
			},
		})
		if submitSeq == 0 && err == nil && len(paths) == 0 {
			return
		}
		errorPrefix := "打开文件对话框失败："
		var prepared *store.PreparedConfigSave
		if err == nil && len(paths) != 0 {
			errorPrefix = "导入本地文件失败："
			var cfg *model.Config
			cfg, err = source.ImportLocalFile(paths[0], customTitle)
			if err == nil {
				cfg.EPGURL = epgURL
				if abs, absErr := filepath.Abs(paths[0]); absErr == nil {
					if cfg.MetaData == nil {
						cfg.MetaData = make(map[string]string)
					}
					cfg.MetaData[localPlaylistPathKey] = launchEchoFileTargetForOS(abs, runtime.GOOS)
				}
				cfg.ID = store.NewID("cfg")
				cfg.Seq = seq
				cfg.Selected = true
				prepared, err = store.PrepareConfigSaveNormalized(cfg)
			}
		}
		// The result lands on the UI thread and publishes the modal domain, so
		// the Add Config sheet's error and cleared busy state show even when the
		// import fails or is cancelled before any config commit publishes.
		a.dispatchUI(changeModal, func() {
			a.applyLocalFileDialogResult(epoch, modalGen, winGen, submitSeq, prepared, err, errorPrefix)
		})
	}()
}

func (a *app) applyLocalFileImportResult(fromAddModal bool, modalGen, winGen uint64, cfg *model.Config, importErr error) {
	if fromAddModal {
		if !a.addModalOpen || a.addModalGen != modalGen {
			return
		}
		a.addModalBusy = false
		if importErr != nil {
			a.formError = a.locText("导入本地文件失败：") + importErr.Error()
			return
		}
		if err := a.saveAndActivateConfig(cfg, false); err != nil {
			a.formError = a.locText("保存失败：") + err.Error()
			return
		}
		a.closeAddConfigModal()
		a.guideModalOpen = false
		a.setNotice(fmt.Sprintf(i18n.T(a.settings.language, "已导入本地配置「%s」（%d 个频道）"), cfg.DisplayTitle(), cfg.ChannelCount), false)
		return
	}
	if a.currentMainWinGen() != winGen {
		return
	}
	if importErr != nil {
		a.setNotice(i18n.T(a.settings.language, "导入本地文件失败：")+importErr.Error(), true)
		return
	}
	if err := a.saveAndActivateConfig(cfg, false); err != nil {
		a.setNotice(i18n.T(a.settings.language, "保存失败：")+err.Error(), true)
		return
	}
	a.guideModalOpen = false
	a.setNotice(fmt.Sprintf(i18n.T(a.settings.language, "已导入本地配置「%s」（%d 个频道）"), cfg.DisplayTitle(), cfg.ChannelCount), false)
}

func (a *app) applyLocalFileDialogResult(epoch, modalGen, winGen, submitSeq uint64, prepared *store.PreparedConfigSave, resultErr error, errorPrefix string) {
	fromAddModal := submitSeq != 0
	finishSubmit := func() bool {
		if !fromAddModal {
			return false
		}
		seq, submitting := a.addLinkProbeOwner()
		a.endAddConfigSubmit(submitSeq)
		if !submitting || seq != submitSeq || !a.addModalOpen || a.addModalGen != modalGen {
			return false
		}
		a.addModalBusy = false
		return true
	}
	dispatchCompletion := a.dispatch
	if fromAddModal {
		if !a.addModalOpen || a.addModalGen != modalGen || !a.addSubmitOwnsForm(submitSeq, epoch) {
			finishSubmit()
			return
		}
		// A store restore can skip both save callbacks. Release the submit slot
		// when that completion reaches the UI thread too.
		dispatchCompletion = func(fn func()) {
			a.dispatch(func() {
				defer finishSubmit()
				fn()
			})
		}
	} else if a.currentMainWinGen() != winGen || a.storeEpoch.Load() != epoch {
		return
	}
	reportError := func(prefix string, err error) {
		if !fromAddModal {
			a.setNotice(a.locText(prefix)+err.Error(), true)
		} else if finishSubmit() {
			a.formError = a.locText(prefix) + err.Error()
		}
	}
	if resultErr != nil {
		reportError(errorPrefix, resultErr)
		return
	}
	if prepared == nil {
		finishSubmit()
		return
	}
	a.commitPreparedNewConfigForEpoch(epoch, prepared, nil, dispatchCompletion, func(saved *model.Config) {
		if finishSubmit() {
			a.closeAddConfigModal()
		}
		a.guideModalOpen = false
		a.setNotice(fmt.Sprintf(i18n.T(a.settings.language, "已导入本地配置「%s」（%d 个频道）"), saved.DisplayTitle(), saved.ChannelCount), false)
	}, func(err error) {
		reportError("保存失败：", err)
	})
	if a.storeEpoch.Load() != epoch {
		finishSubmit()
	}
}

func (a *app) pickLocalVideoFileAsync() {
	win := a.quickWindow()
	qGen := a.currentQuickWinGen()
	// Resolved on the UI thread before the dialog's goroutine starts (BUG-176).
	dialogTitle := a.locText("选择本地视频文件")
	dialogFilterName := a.locText("视频文件")
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent:      win,
			Title:       dialogTitle,
			DefaultPath: defaultOpenDialogPath(),
			Multiple:    true,
			Filters: []mygo.FileFilter{
				{Name: dialogFilterName, Extensions: []string{"mp4", "m4v", "mkv", "mov", "ts", "flv", "webm", "avi"}},
			},
		})
		if err != nil {
			a.dispatch(func() {
				if a.currentQuickWinGen() != qGen {
					return
				}
				a.setNotice(i18n.T(a.settings.language, "选择视频文件失败：")+err.Error(), true)
			})
			return
		}
		picked := make([]localVideoRecord, 0, len(paths))
		for _, p := range paths {
			cleanPath := normalizeLocalVideoPath(p)
			if cleanPath == "" {
				continue
			}
			rec := localVideoRecord{Name: localVideoDisplayName(cleanPath), Path: cleanPath}
			// A file picker can return a path on a slow or disconnected mount.
			if fi, statErr := os.Stat(cleanPath); statErr == nil && !fi.IsDir() {
				rec.FileSizeBytes = fi.Size()
			}
			picked = append(picked, rec)
		}
		if len(picked) == 0 {
			return
		}
		a.dispatch(func() {
			if a.currentQuickWinGen() != qGen {
				return
			}
			prev := slices.Clone(a.localVideoHistory)
			next := slices.Clone(a.localVideoHistory)
			for _, rec := range picked {
				for _, v := range next {
					if v.Path == rec.Path {
						rec.LastPlaybackPosition = v.LastPlaybackPosition
						break
					}
				}
				next = slices.DeleteFunc(next, func(v localVideoRecord) bool {
					return v.Path == rec.Path
				})
				next = slices.Insert(next, 0, rec)
			}
			if len(next) > maxLocalVideoHistory {
				next = next[:maxLocalVideoHistory]
			}
			a.localVideoHistory = next
			failure := i18n.T(a.settings.language, "保存本地视频记录失败：")
			if err := a.saveLocalVideoHistory(failure); err != nil {
				a.localVideoHistory = prev
				a.setNotice(failure+err.Error(), true)
				return
			}
			// The Quick Play window shows the local-video history, so the new
			// records publish to it instead of waiting for an unrelated repaint.
			a.publishUI(changeQuick)
			for _, rec := range picked {
				evictLocalVideoSizeCache(rec.Path)
			}
			a.pruneLocalVideoSizeCache()
		})
	}()
}

func isWindowsDrivePath(p string) bool {
	return len(p) >= 2 && p[1] == ':' && ((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z'))
}

func stripWindowsExtendedPrefix(p string) string {
	if strings.HasPrefix(p, `\\?\UNC\`) || strings.HasPrefix(p, `\\?\unc\`) {
		return `\\` + p[len(`\\?\UNC\`):]
	}
	if strings.HasPrefix(p, `\\?\`) {
		rest := p[len(`\\?\`):]
		if isWindowsDrivePath(rest) {
			return rest
		}
	}
	return p
}

func normalizeLocalVideoPath(p string) string {
	// Preserve exact filename characters including legitimate leading/trailing spaces.
	p = stripWindowsExtendedPrefix(p)
	if p == "" || isWindowsDrivePath(p) || strings.HasPrefix(p, `\\`) {
		return p
	}
	return filepath.Clean(p)
}

func localVideoDisplayName(p string) string {
	p = stripWindowsExtendedPrefix(p)
	if isWindowsDrivePath(p) || strings.HasPrefix(p, `\\`) {
		slashed := strings.TrimRight(strings.ReplaceAll(p, `\`, "/"), "/")
		if idx := strings.LastIndex(slashed, "/"); idx >= 0 && idx+1 < len(slashed) {
			return slashed[idx+1:]
		}
		return slashed
	}
	return filepath.Base(filepath.Clean(p))
}

// filePathToURL converts a local filesystem path (macOS, Linux, or Windows drive/UNC/extended)
// into a valid RFC 8089 file:// URL while preserving exact path characters (including trailing spaces).
func filePathToURL(p string) string {
	p = stripWindowsExtendedPrefix(p)
	if strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//") {
		slashed := strings.ReplaceAll(p, `\`, "/")
		rest := strings.TrimPrefix(slashed, "//")
		host, pathPart, _ := strings.Cut(rest, "/")
		u := url.URL{Scheme: "file", Host: host, Path: "/" + pathPart}
		return u.String()
	}
	if isWindowsDrivePath(p) {
		slashed := strings.ReplaceAll(p, `\`, "/")
		u := url.URL{Scheme: "file", Path: "/" + slashed}
		return u.String()
	}
	cleaned := filepath.ToSlash(filepath.Clean(p))
	if !strings.HasPrefix(cleaned, "/") {
		cleaned = "/" + cleaned
	}
	u := url.URL{Scheme: "file", Path: cleaned}
	return u.String()
}

func sanitizeFilename(name string) string {
	replacer := strings.NewReplacer(
		"/", "_", "\\", "_", ":", "_", "*", "_",
		"?", "_", "\"", "_", "<", "_", ">", "_", "|", "_",
	)
	out := strings.TrimSpace(replacer.Replace(name))
	if out == "" || out == "." || out == ".." {
		return "playlist"
	}
	return out
}

// exportSafeEPGURLs keeps valid public guides for the exported playlist header.
func exportSafeEPGURLs(urls []string) []string {
	if len(urls) == 0 {
		return nil
	}
	safe := make([]string, 0, len(urls))
	seen := make(map[string]struct{}, len(urls))
	for _, raw := range urls {
		trimmed := strings.TrimSpace(raw)
		// The playlist writer uses a literal comma between guides.
		if trimmed == "" || strings.Contains(trimmed, ",") {
			continue
		}
		u, err := url.Parse(trimmed)
		if err != nil || u.Scheme == "" || u.Host == "" || model.ShareURLHasEmbeddedSecrets(trimmed) {
			continue
		}
		if _, err := url.ParseQuery(u.RawQuery); err != nil {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		safe = append(safe, trimmed)
	}
	return safe
}

func (a *app) buildExportM3U(ctx context.Context, cfg *model.Config, channels []model.Channel, chCfgIDs []string, meta *model.PlaylistResult) (content string, exported int, skipped int, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	type sessionKey struct {
		portal, mac, endpoint, proxy, token, headers string
		direct                                       bool
	}
	sessions := make(map[sessionKey]*source.StalkerClient)
	resolve := func(ch model.Channel, cfg *model.Config) {
		cmd, portal, mac, endpoint, token := a.stalkerParamsForChannel(cfg, ch)
		if cmd == "" {
			return
		}
		ch[model.KeyURL] = ""
		ua, _, headers := a.resolveChannelHeaders(cfg, ch)
		// These attributes may carry portal credentials and are only used to resolve the link.
		delete(ch, model.KeyHTTPHeader)
		delete(ch, model.KeyHTTPReferrer)
		if portal == "" || mac == "" || ctx.Err() != nil {
			return
		}
		if ua != defaultPlatformUserAgent() {
			headers["User-Agent"] = ua
		}
		proxyURL, err := a.resolveProxyURLForChannel(cfg, ch)
		if err != nil {
			return
		}
		direct := proxyURL == "" && (ch[model.KeySourceDirectProxy] == "1" ||
			(cfg != nil && !source.IsDetachedSourceSnapshot(cfg, ch) && cfg.DirectProxy()))
		pairs := make([]string, 0, len(headers))
		for name, value := range headers {
			pairs = append(pairs, fmt.Sprintf("%q: %q", strings.ToLower(name), value))
		}
		slices.Sort(pairs)
		key := sessionKey{
			portal: portal, mac: strings.ToLower(mac), endpoint: endpoint, proxy: proxyURL,
			token: token, headers: strings.Join(pairs, "\n"), direct: direct,
		}
		client := sessions[key]
		if client == nil {
			httpClient, err := a.httpClientForChannel(cfg, ch)
			if err != nil {
				return
			}
			client = &source.StalkerClient{PortalURL: portal, MAC: mac, Client: httpClient, Headers: headers}
			if endpoint != "" && token != "" {
				client.SeedSession(endpoint, token)
			}
			sessions[key] = client
		}
		linkCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		mediaType, seriesEp := stalkerMediaParamsForChannel(ch)
		if u, err := client.CreateLinkForMedia(linkCtx, cmd, mediaType, seriesEp); err == nil && u != "" {
			ch[model.KeyURL] = u
		}
	}
	resolveRoute := func(route model.Channel, owner *model.Config) {
		if owner == nil || owner.Type != model.ConfigTypeStalker || source.IsDetachedSourceSnapshot(owner, route) {
			owner = nil
			if id := a.favoriteExportConfigID(route); id != "" {
				owner = a.findConfigByID(id)
			}
		}
		resolve(route, owner)
	}

	var result model.PlaylistResult
	if meta != nil {
		result = *meta
	}
	// The guide list is written into the playlist header as url-tvg. An Xtream account's
	// xmltv.php address carries the account password and username, so anything that needs
	// credentials is dropped here: a plain-text M3U handed to another app must not leak them.
	result.URLTvgs = exportSafeEPGURLs(result.URLTvgs)
	perRouteCatchup := cfg != nil && (result.Catchup != "" || result.CatchupSource != "") &&
		slices.ContainsFunc(channels, func(ch model.Channel) bool {
			return source.IsDetachedSourceSnapshot(cfg, ch) ||
				slices.ContainsFunc(ch.SubChannels(), func(sub model.Channel) bool {
					return source.IsDetachedSourceSnapshot(cfg, sub)
				})
		})
	if perRouteCatchup {
		result.Catchup, result.CatchupSource = "", ""
	}
	prepareRoute := func(route model.Channel, owner *model.Config) {
		if cfg != nil && (cfg.Catchup != "" || cfg.CatchupSource != "") && (meta == nil || perRouteCatchup) {
			source.ApplySourceCatchupDefaults(route, cfg)
		}
		if owner != nil && owner.Type != model.ConfigTypeStalker && !source.IsDetachedSourceSnapshot(owner, route) && len(owner.Headers) > 0 {
			chHdrs := source.ParseCustomHeaders(route[model.KeyHTTPHeader])
			hasChHeader := func(name string) bool {
				for k := range chHdrs {
					if strings.EqualFold(strings.TrimSpace(k), name) {
						// Presence counts even with an empty value: that is an
						// explicit clear and must suppress the owner's value.
						return true
					}
				}
				return false
			}
			merged := make(map[string]string, len(owner.Headers)+len(chHdrs))
			setCI := func(k, v string, preserveEmpty bool) {
				k = strings.TrimSpace(k)
				v = strings.TrimSpace(v)
				if k == "" {
					return
				}
				for existing := range merged {
					if strings.EqualFold(existing, k) {
						delete(merged, existing)
						break
					}
				}
				if v == "" && !preserveEmpty {
					// Explicit clear of a non-UA header: drop the inherited field
					// rather than exporting an empty header.
					return
				}
				merged[k] = v
			}
			addedCustom := false
			ownerKeys := make([]string, 0, len(owner.Headers))
			for k := range owner.Headers {
				ownerKeys = append(ownerKeys, k)
			}
			slices.Sort(ownerKeys)
			for _, rawKey := range ownerKeys {
				k := strings.TrimSpace(rawKey)
				v := strings.TrimSpace(owner.Headers[rawKey])
				if k == "" {
					continue
				}
				switch strings.ToLower(k) {
				case "user-agent":
					if strings.TrimSpace(route[model.KeyHTTPUserAgent]) == "" && !hasChHeader("User-Agent") {
						if v != "" {
							route[model.KeyHTTPUserAgent] = v
						} else {
							// Preserve an owner-level explicit User-Agent clear so
							// re-importing does not re-apply the app default UA.
							setCI("User-Agent", "", true)
							addedCustom = true
						}
					}
				case "referer":
					if v != "" && strings.TrimSpace(route[model.KeyHTTPReferrer]) == "" && !hasChHeader("Referer") {
						route[model.KeyHTTPReferrer] = v
					}
				default:
					// Never export origin-scoped/secret headers (Authorization, Cookie, X-API-Key, etc.)
					// into plain-text M3U files.
					if v != "" && !source.IsCredentialHeader(k) {
						setCI(k, v, false)
						addedCustom = true
					}
				}
			}
			if addedCustom {
				chKeys := make([]string, 0, len(chHdrs))
				for k := range chHdrs {
					chKeys = append(chKeys, k)
				}
				slices.Sort(chKeys)
				for _, k := range chKeys {
					// Preserve explicit User-Agent: clears when no explicit
					// http-user-agent attribute overrides it, so rebuilding
					// http-header with safe owner headers never drops the clear.
					preserveEmpty := strings.EqualFold(strings.TrimSpace(k), "User-Agent") &&
						strings.TrimSpace(route[model.KeyHTTPUserAgent]) == ""
					setCI(k, chHdrs[k], preserveEmpty)
				}
				if len(merged) > 0 {
					keys := make([]string, 0, len(merged))
					for k := range merged {
						keys = append(keys, k)
					}
					slices.Sort(keys)
					lines := make([]string, len(keys))
					for i, k := range keys {
						if merged[k] == "" {
							lines[i] = k + ":"
						} else {
							lines[i] = k + ": " + merged[k]
						}
					}
					route[model.KeyHTTPHeader] = strings.Join(lines, "\n")
				}
			}
		}
		resolveRoute(route, owner)
		// Apply playback's exact origin-scoping policy (including dedicated Referer)
		// plus the shared plain-text M3U credential-header filter after Stalker
		// resolution so portal link resolution still receives its headers while
		// neither cross-origin Xtream Referers nor Authorization/Cookie/API keys
		// leak into exported playlists. For Fusion routes, playback prefers an
		// explicit fusion-video over the primary URL and M3U serializes fusion-video
		// and fusion-audio alongside http-referrer, so every active playback target
		// must be allowed to receive the portal Referer; if any target is cross-origin
		// (or non-HTTP), strip the portal Referer and scoped headers.
		rawHdrs := strings.TrimSpace(route[model.KeyHTTPHeader])
		var parsed map[string]string
		if rawHdrs != "" {
			parsed = source.ParseCustomHeaders(rawHdrs)
		}
		origHdrCount := len(parsed)
		scopedRef := strings.TrimSpace(route[model.KeyHTTPReferrer])
		scopedHdrs := parsed
		targets := exportRoutePlaybackTargets(route)
		if len(targets) == 0 {
			if _, isXtream := a.xtreamPortalContextForChannel(owner, route); isXtream {
				scopedRef = ""
				scopedHdrs = source.StripCredentialHeaders(scopedHdrs)
			}
		} else {
			for _, targetURL := range targets {
				scopedRef, scopedHdrs = a.scopePlaybackHeadersForTarget(owner, route, targetURL, scopedRef, scopedHdrs)
			}
		}
		if scopedRef == "" {
			delete(route, model.KeyHTTPReferrer)
		} else {
			route[model.KeyHTTPReferrer] = scopedRef
		}
		if rawHdrs != "" {
			for k := range scopedHdrs {
				if source.IsCredentialHeader(k) {
					delete(scopedHdrs, k)
				}
			}
			if len(scopedHdrs) != origHdrCount {
				if len(scopedHdrs) == 0 {
					delete(route, model.KeyHTTPHeader)
				} else {
					keys := make([]string, 0, len(scopedHdrs))
					for k := range scopedHdrs {
						keys = append(keys, k)
					}
					slices.Sort(keys)
					lines := make([]string, len(keys))
					for i, k := range keys {
						if v := strings.TrimSpace(scopedHdrs[k]); v == "" {
							lines[i] = k + ":"
						} else {
							lines[i] = k + ": " + v
						}
					}
					route[model.KeyHTTPHeader] = strings.Join(lines, "\n")
				}
			}
		}
	}
	result.Channels = make([]model.Channel, len(channels))
	for i, ch := range channels {
		owner := cfg
		if i < len(chCfgIDs) && chCfgIDs[i] != "" {
			if sourceCfg := a.findConfigByID(chCfgIDs[i]); sourceCfg != nil {
				owner = sourceCfg
			}
		}
		cp := ch.Clone()
		prepareRoute(cp, owner)
		if subs := cp.SubChannels(); len(subs) > 0 {
			for _, sub := range subs {
				prepareRoute(sub, owner)
			}
			cp.SetSubChannels(subs)
		}
		result.Channels[i] = cp
	}
	content, exported, skipped = m3u.ExportM3UWithStats(&result)
	if exported == 0 {
		return "", 0, skipped, fmt.Errorf("没有可导出的有效播放地址（已跳过 %d 个无法解析的频道）", skipped)
	}
	return content, exported, skipped, nil
}

// exportRoutePlaybackTargets returns every deduplicated non-empty stream target
// serialized for route, preferring explicit fusion-video first (matching
// player_window.go:3190) and also including primary URL and fusion-audio so
// origin-scoped portal headers/Referer are retained only when every exported
// target is allowed to receive them.
func exportRoutePlaybackTargets(route model.Channel) []string {
	if route == nil {
		return nil
	}
	var targets []string
	add := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" || slices.Contains(targets, raw) {
			return
		}
		targets = append(targets, raw)
	}
	add(route[model.KeyFusionVideo])
	add(route.URL())
	add(route[model.KeyFusionAudio])
	return targets
}

// exportRequestSnapshot captures the request settings on the UI thread.
func (a *app) exportRequestSnapshot() *app {
	configs := make([]*model.Config, len(a.configs))
	for i, cfg := range a.configs {
		configs[i] = shallowCloneConfig(cfg)
	}
	snapshot := &app{
		settings:          a.settings,
		userProxies:       slices.Clone(a.userProxies),
		httpClient:        a.httpClient,
		managedHTTPClient: a.managedHTTPClient,
		managedProxyCfg:   a.managedProxyCfg,
		uaSession:         a.uaSession,
		detachedSnapshot:  true,
	}
	snapshot.setConfigs(configs)
	return snapshot
}

// closeDetachedSnapshotClients closes every client an export snapshot built for
// its worker, so a finished export does not leave transport pools behind.
func (a *app) closeDetachedSnapshotClients() {
	if a == nil {
		return
	}
	for _, c := range a.detachedClients {
		if c != nil {
			c.CloseIdleConnections()
		}
	}
	a.detachedClients = nil
}

func (a *app) writeM3UExport(path string, content string, exported, skipped int, err error) {
	if err == nil {
		err = writeFileAtomic(path, []byte(content), 0o600)
	}
	a.dispatch(func() {
		switch {
		case err != nil:
			a.setNotice(i18n.T(a.settings.language, "导出失败：")+err.Error(), true)
		case skipped > 0:
			a.setInfoNotice(fmt.Sprintf(i18n.T(a.settings.language, "已导出 %d 个频道到 %s，已跳过 %d 个无法解析的频道"), exported, path, skipped))
		default:
			a.setNotice(fmt.Sprintf(i18n.T(a.settings.language, "已导出 %d 个频道到 %s"), exported, path), false)
		}
	})
}

// m3uExportDialog holds one M3U save dialog's strings, resolved on the UI thread before the
// worker that opens the native dialog starts. The worker never reads a.settings, so a language
// change or a Settings reset while the dialog is up cannot race the strings it shows.
type m3uExportDialog struct {
	title       string
	defaultName string
	filterName  string
	failPrefix  string
}

// captureM3UExportDialog resolves a save dialog's title, default filename and filter name in the
// current UI language. titleKey and defaultNameKey are dictionary keys of the export being
// started.
func (a *app) captureM3UExportDialog(titleKey, defaultNameKey string) m3uExportDialog {
	return m3uExportDialog{
		title:       a.locText(titleKey),
		defaultName: a.locText(defaultNameKey),
		filterName:  a.locText("M3U 播放列表"),
		failPrefix:  a.locText("打开保存对话框失败："),
	}
}

// saveM3UExportPath opens the save dialog for a resolved export scope. It runs on the export
// worker, so everything it shows comes from dialog; a dialog without a filter name (a caller
// that only supplied a title) is opened without a filter.
var (
	fileDialogGOOS        = runtime.GOOS
	fileDialogUserHomeDir = os.UserHomeDir
	fileDialogGetenv      = os.Getenv
)

// defaultFileDialogDir returns a writable user-facing folder so native Open/Save
// dialogs never land in C:\Windows\System32 (Explorer/shortcut launches on Windows)
// or "." (relative bare filename passed to DefaultPath).
func defaultFileDialogDir() string {
	home := ""
	if fileDialogGOOS == "windows" && fileDialogGetenv != nil {
		home = strings.TrimSpace(fileDialogGetenv("USERPROFILE"))
	}
	if home == "" && fileDialogUserHomeDir != nil {
		if h, err := fileDialogUserHomeDir(); err == nil {
			home = strings.TrimSpace(h)
		}
	}
	if home == "" {
		return ""
	}
	home = filepath.Clean(home)
	for _, sub := range []string{"Documents", "Desktop"} {
		cand := filepath.Join(home, sub)
		if info, err := os.Stat(cand); err == nil && info.IsDir() {
			return cand
		}
	}
	if info, err := os.Stat(home); err == nil && info.IsDir() {
		return home
	}
	return ""
}

// defaultSaveDialogPath anchors a bare default filename inside defaultFileDialogDir
// so native Save dialogs open in a writable user folder while keeping the suggested name.
func defaultSaveDialogPath(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return defaultFileDialogDir()
	}
	if filepath.IsAbs(name) {
		return name
	}
	if dir := defaultFileDialogDir(); dir != "" {
		return filepath.Join(dir, name)
	}
	return name
}

// defaultOpenDialogPath supplies a writable starting folder on Windows (where an empty
// DefaultPath can open in C:\Windows\System32 when launched via Explorer/shortcuts) while
// leaving macOS/Linux empty so OS last-folder memory remains intact.
func defaultOpenDialogPath() string {
	if fileDialogGOOS == "windows" {
		return defaultFileDialogDir()
	}
	return ""
}

func (a *app) saveM3UExportPath(win *mygo.Window, dialog m3uExportDialog) string {
	save := mygo.Dialog.Save
	if a.testSaveM3UDialog != nil {
		save = a.testSaveM3UDialog
	}
	opts := mygo.SaveDialogOptions{
		Parent:      win,
		Title:       dialog.title,
		DefaultPath: defaultSaveDialogPath(dialog.defaultName),
	}
	if dialog.filterName != "" {
		opts.Filters = []mygo.FileFilter{{Name: dialog.filterName, Extensions: []string{"m3u"}}}
	}
	path, err := save(opts)
	if err != nil {
		a.dispatch(func() {
			a.setNotice(dialog.failPrefix+err.Error(), true)
		})
		return ""
	}
	return path
}

func (a *app) exportConfigM3UAsync(cfg *model.Config) {
	if cfg == nil || a.findConfigByID(cfg.ID) != cfg || a.isShuttingDown() {
		return
	}
	target := a.captureConfigChannelLoad(cfg)
	if _, pending := a.configM3UExports.LoadOrStore(target.id, struct{}{}); pending {
		return
	}
	st, storeEpoch := a.store, a.storeEpoch.Load()
	needsRead := st != nil && !a.channelsLoaded[target.id]
	if needsRead && !a.beginStoreWrite() {
		a.configM3UExports.Delete(target.id)
		return
	}
	cp := shallowCloneConfig(cfg)
	ctx := a.baseContext()
	requests := a.exportRequestSnapshot()
	// Resolve the save dialog's title, default filename and filter on the UI thread: the worker
	// must not read a.settings while the user can change the language or reset Settings.
	dialog := a.captureM3UExportDialog("导出 M3U 播放列表", sanitizeFilename(cp.DisplayTitle())+".m3u")
	win := a.mainWindow()

	go func() {
		defer a.configM3UExports.Delete(target.id)
		defer requests.closeDetachedSnapshotClients()
		defer requests.closePooledProxyClients(true)
		if needsRead {
			// Export can also target an archived config. Read a private snapshot for
			// the export and check that the action still targets the same UI state.
			fresh, err := func() (*model.Config, error) {
				// Only the SQLite read participates in the shutdown drain.
				defer a.endStoreWrite()
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return a.readConfigForEpoch(st, storeEpoch, target.id)
			}()
			if ctx.Err() != nil || a.isShuttingDown() || a.storeEpoch.Load() != storeEpoch {
				return
			}
			if err == nil {
				fresh.NormalizeDefaults()
			}
			ready := false
			a.dispatchSync(func() {
				live := a.findConfigByID(target.id)
				if ctx.Err() != nil || a.store != st || a.storeEpoch.Load() != storeEpoch ||
					live != target.config || live.Rev != target.rev || a.configRevs[target.id] != target.memRev ||
					live.Archive != cp.Archive || a.mainWindow() != win {
					return
				}
				if err != nil || fresh.ID != target.id || fresh.Rev < target.rev || fresh.Archive != cp.Archive {
					a.setNotice(a.locText("读取配置内容失败：")+live.DisplayTitle(), true)
					return
				}
				ready = true
			})
			if !ready {
				return
			}
			cp = fresh
			dialog.defaultName = sanitizeFilename(cp.DisplayTitle()) + ".m3u"
		}
		if ctx.Err() != nil || a.isShuttingDown() || (needsRead && a.storeEpoch.Load() != storeEpoch) {
			return
		}
		outPath := a.saveM3UExportPath(win, dialog)
		if strings.TrimSpace(outPath) == "" || ctx.Err() != nil {
			return
		}
		content, exported, skipped, err := requests.buildExportM3U(ctx, cp, cp.Channels, nil, &model.PlaylistResult{
			Categories:    cp.CategoryList,
			URLTvgs:       cp.URLTvgs,
			Catchup:       cp.Catchup,
			CatchupSource: cp.CatchupSource,
		})
		if ctx.Err() == nil {
			a.writeM3UExport(outPath, content, exported, skipped, err)
		}
	}()
}

func (a *app) favoriteExportConfigID(ch model.Channel) string {
	// Favorites store a channel snapshot. Recover an owner only when its saved
	// Stalker account identifies a single config.
	cmd, portal, mac, _, _ := a.stalkerParamsForChannel(nil, ch)
	if cmd == "" || portal == "" || mac == "" {
		return ""
	}
	var id string
	for _, cfg := range a.configs {
		if cfg.Type != model.ConfigTypeStalker || strings.TrimSpace(cfg.RemoteURL) != portal ||
			!strings.EqualFold(strings.TrimSpace(cfg.Password), mac) {
			continue
		}
		if id != "" {
			return ""
		}
		id = cfg.ID
	}
	return id
}

func (a *app) exportFavoritesM3UAsync() {
	if len(a.favorites) == 0 {
		a.setNotice(i18n.T(a.settings.language, "暂无可导出的收藏频道"), false)
		return
	}
	chs := make([]model.Channel, len(a.favorites))
	chCfgIDs := make([]string, len(a.favorites))
	for i, f := range a.favorites {
		chs[i] = f.Channel.Clone()
		chCfgIDs[i] = a.favoriteExportConfigID(chs[i])
	}
	ctx := a.baseContext()
	requests := a.exportRequestSnapshot()
	// Resolve the save dialog's strings on the UI thread: the worker must not read a.settings
	// while the user can change the language or reset Settings.
	dialog := a.captureM3UExportDialog("导出收藏列表", "我的收藏.m3u")
	win := a.mainWindow()

	go func() {
		defer requests.closeDetachedSnapshotClients()
		defer requests.closePooledProxyClients(true)
		outPath := a.saveM3UExportPath(win, dialog)
		if strings.TrimSpace(outPath) == "" {
			return
		}
		content, exported, skipped, err := requests.buildExportM3U(ctx, nil, chs, chCfgIDs, nil)
		a.writeM3UExport(outPath, content, exported, skipped, err)
	}()
}

func clampSidebarWidth(w float32) float32 {
	if math.IsNaN(float64(w)) || math.IsInf(float64(w), 0) {
		return minSidebarWidth
	}
	if w < minSidebarWidth {
		return minSidebarWidth
	}
	if w > maxSidebarWidth {
		return maxSidebarWidth
	}
	return w
}

// mainShell holds the element refs and mount-local controls of one main window
// mount. The cross-lane model projections live in windowSignals; these are the
// refs and ephemeral controls the shell owns alone.
type mainShell struct {
	searchEl  ui.Element
	headerEl  ui.Element
	sidebarEl ui.Element
	// epoch advances on menu commands that change page-local state the model
	// does not signal (sort, filter and search-scope selections), remounting the
	// small subtrees that show them.
	epoch *ui.Signal[uint64]
	// busy mirrors the refresh busy latch for the busy indicator.
	busy *ui.Signal[string]
}

func (s *mainShell) dirty() {
	if s == nil || s.epoch == nil {
		return
	}
	s.epoch.Set(s.epoch.Peek() + 1)
}

// mainShellKey remounts the shell when the resolved language changes, as when
// a FollowSystem OS locale flips. The appearance is deliberately not part of
// the key: theme changes re-color the shell's theme-bound attributes in place,
// so a live OS dark/light switch or theme toggle keeps the search box's focus.
type mainShellKey struct {
	language string
}

// homeGroupPopoverState is the main window's channel-group popover. The plain
// fields mirror the signals so command guards read the latest committed state
// without following a signal.
type homeGroupPopoverState struct {
	open   bool
	query  string
	openS  *ui.Signal[bool]
	queryS *ui.Signal[string]
}

func (p *homeGroupPopoverState) isOpen() bool { return p != nil && p.open }

// favGroupPopoverState is the main window's favorites-group popover.
type favGroupPopoverState struct {
	open   bool
	query  string
	openS  *ui.Signal[bool]
	queryS *ui.Signal[string]
}

func (p *favGroupPopoverState) isOpen() bool { return p != nil && p.open }

type mainPopoverPair struct {
	home *homeGroupPopoverState
	fav  *favGroupPopoverState
}

var mainPopoverPairs sync.Map // map[ui.Element]*mainPopoverPair

// mainPopovers returns the popover state of the calling window mount, creating
// it on first use. The state belongs to the mount: it goes with the window.
func mainPopovers() *mainPopoverPair {
	c := ui.Current()
	root := c.Root()
	if v, ok := mainPopoverPairs.Load(root); ok {
		return v.(*mainPopoverPair)
	}
	pair := &mainPopoverPair{
		home: &homeGroupPopoverState{openS: ui.NewSignal(false), queryS: ui.NewSignal("")},
		fav:  &favGroupPopoverState{openS: ui.NewSignal(false), queryS: ui.NewSignal("")},
	}
	mainPopoverPairs.Store(root, pair)
	ui.OnCleanup(func() { mainPopoverPairs.Delete(root) })
	ui.Watch(pair.home.openS.Get, func(v, _ bool) {
		pair.home.open = v
		if !v {
			pair.home.queryS.Set("")
		}
	})
	ui.Watch(pair.home.queryS.Get, func(v, _ string) { pair.home.query = v })
	ui.Watch(pair.fav.openS.Get, func(v, _ bool) {
		pair.fav.open = v
		if !v {
			pair.fav.queryS.Set("")
		}
	})
	ui.Watch(pair.fav.queryS.Get, func(v, _ string) { pair.fav.query = v })
	return pair
}

func homeGroupPopover() *homeGroupPopoverState { return mainPopovers().home }
func favGroupPopover() *favGroupPopoverState   { return mainPopovers().fav }

func (a *app) notifyCollapsedChange() {
	if a.onCollapsedChange != nil {
		a.onCollapsedChange(a.collapsed)
	}
}

func (a *app) setCollapsed(collapsed bool) {
	if a.collapsed == collapsed {
		return
	}
	a.collapsed = collapsed
	a.notifyCollapsedChange()
	if err := a.persistUIState(); err != nil {
		a.setNotice(i18n.T(a.settings.language, "保存侧边栏状态失败：")+err.Error(), true)
	}
	a.publishUI(changeNavigation)
}

func (a *app) toggleSidebar() {
	a.setCollapsed(!a.collapsed)
}

func (a *app) toggleSidebarCollapsed() {
	a.toggleSidebar()
}

func (a *app) resetWidth() float32 {
	if a.defaultSidebarWidth > 0 {
		return clampSidebarWidth(a.defaultSidebarWidth)
	}
	return initialSidebarWidth(fallbackWindowWidth)
}

func mainSidebarMinWidth(dir ui.Direction, bar ui.TitleBar) float32 {
	if dir == ui.RightToLeft && bar.Right > 0 {
		// The sidebar shares the right edge with the Windows caption buttons.
		return max(minSidebarWidth, bar.Right+56)
	}
	return minSidebarWidth
}

func mainContentBarPadding(dir ui.Direction, bar ui.TitleBar, showToggle bool) (leftPad, rightPad float32) {
	var barLeft, barRight float32
	if showToggle {
		barLeft, barRight = bar.Left, bar.Right
	} else {
		barLeft, barRight = titleBarEdgeInsets(dir, bar, false)
	}
	isRTL := dir == ui.RightToLeft
	leftPad, rightPad = 16, 12
	if isRTL {
		leftPad, rightPad = 12, 16
	}
	if showToggle {
		if isRTL {
			rightPad = 10
		} else {
			leftPad = 10
		}
	}
	if barLeft > 0 {
		pad := barLeft + 12
		if showToggle && !isRTL {
			pad = barLeft + 8
		}
		leftPad = max(leftPad, pad)
	}
	if barRight > 0 {
		pad := barRight + 12
		if showToggle && isRTL {
			pad = barRight + 8
		}
		rightPad = max(rightPad, pad)
	}
	return leftPad, rightPad
}

// isNarrowContentBar reports whether the content bar must trade its full-width
// controls for icon-only ones. It reads the window size, sidebar and title bar
// through their readers, so call it in a binding.
func (a *app) isNarrowContentBar(w *windowSignals) bool {
	winW := w.size.Get().Width
	if winW <= 0 {
		return false
	}
	dir := lobeLangDirection(w.appearance.language.Get())
	bar := w.titleBar.Get()
	collapsed := w.catalog.collapsed != nil && w.catalog.collapsed.Get()
	sidebarWidth := float32(0)
	if w.catalog.sidebarWidth != nil {
		sidebarWidth = w.catalog.sidebarWidth.Get()
	}
	leftPad, rightPad := mainContentBarPadding(dir, bar, collapsed)
	available := winW - leftPad - rightPad
	if collapsed {
		available -= 28 + 8 // Sidebar toggle and its gap in the content bar.
	} else {
		available -= max(clampSidebarWidth(sidebarWidth), mainSidebarMinWidth(dir, bar)) + 1 // Split divider.
	}
	// Leave room for the title, refresh status, and full-width search controls.
	return available < 600
}

// view is the main window's retained entry point.
func (a *app) view() {
	a.mountWindowUI(windowMain, a.mountMain)()
}

// mountMain builds the main window once: it seeds the window-local projections,
// subscribes each model area separately so unrelated publications do no work,
// and mounts the retained shell.
func (a *app) mountMain(w *windowSignals) {
	a.seedMainSignals(w)
	a.watchWindowUI(w, changeNavigation, func() { a.projectMainNavigation(w) })
	a.watchWindowUI(w, changeCatalog, func() { a.projectMainCatalog(w) })
	a.watchWindowUI(w, changeCatalogCards, func() { a.projectMainCards(w) })
	a.watchWindowUI(w, changeModal, func() { a.projectMainModal(w) })
	a.watchWindowUI(w, changeSettings, func() {
		a.repairMainTabSelection()
		a.projectMainSettings(w)
		a.projectMainNavigation(w)
	})
	applyAPTVTheme(w, false)
	// Style the actual window root (c.Root()), not only a child wrapper: MyGo's
	// root paints the theme background unless explicitly set transparent, which
	// would otherwise mask macOS/Win11 vibrancy behind the sidebar.
	rootCtx := ui.Current()
	rootVibrant := func() bool {
		return rootCtx.Vibrancy().Get() && w.appearance.appearance.Get() == "跟随系统"
	}
	rootCtx.Root().Style(theme.Style(func(tk *theme.Tokens) s.Attr {
		if rootVibrant() {
			return s.Background(s.Transparent)
		}
		return s.Background(tk.BgLayout)
	}))
	a.mountToastFor(w)

	shell := &mainShell{
		epoch: ui.NewSignal[uint64](0),
		busy:  ui.NewSignal(a.busyMessage),
	}
	a.watchWindowUI(w, changeCatalogCards, func() {
		shell.busy.Set(a.busyMessage)
	})

	ui.DynamicOn(func() mainShellKey {
		return mainShellKey{
			language: string(w.appearance.resolvedLang.Get()),
		}
	}, func(k mainShellKey) {
		a.mountMainShell(w, shell, k)
	})
	a.mountModals(w)
}

// seedMainSignals allocates the main window's model projections and seeds them
// from the canonical model so the first frame shows committed state.
func (a *app) seedMainSignals(w *windowSignals) {
	a.sidebarWidth = clampSidebarWidth(a.sidebarWidth)
	cfg := &w.catalog
	cfg.activeTab = ui.NewSignal(a.activeTab)
	cfg.sidebarSel = ui.NewSignal(a.sidebarSel)
	cfg.activeConfigID = ui.NewSignal(a.activeConfigID)
	cfg.selectedFilter = ui.NewSignal(a.selectedFilter)
	cfg.searchQuery = ui.NewSignal(a.searchQuery)
	cfg.favSearchQuery = ui.NewSignal(a.favSearchQuery)
	cfg.favGroupFilter = ui.NewSignal(a.favGroupFilter)
	cfg.cfgSearchQuery = ui.NewSignal(a.cfgSearchQuery)
	cfg.globalSearchQuery = ui.NewSignal(a.globalSearchQuery)
	cfg.homeSelectedID = ui.NewSignal(a.homeSelectedID)
	cfg.favSelectedID = ui.NewSignal(a.favSelectedID)
	cfg.searchSelectedKey = ui.NewSignal(a.searchSelectedKey)
	cfg.sidebarWidth = ui.NewSignal(a.sidebarWidth)
	cfg.collapsed = ui.NewSignal(a.collapsed)
	cfg.previewPaused = ui.NewSignal(a.previewPaused)
	cfg.configsEditMode = ui.NewSignal(a.configsEditMode)
	cfg.showArchivedConfigs = ui.NewSignal(a.showArchivedConfigs)
	cfg.batchSelectMode = ui.NewSignal(a.batchSelectMode)
	cfg.homeMediaMode = ui.NewSignal(a.homeMediaModeForActive())
	cfg.homeMediaBusy = ui.NewSignal(a.vodSeriesBusy(a.activeConfig()))
	cfg.configsRev = ui.NewSignal(a.configsViewRev)
	cfg.activeConfigRev = ui.NewSignal(a.configRevs[a.activeConfigID])
	cfg.favoritesRev = ui.NewSignal(a.favoritesRev)
	cfg.cardsRev = ui.NewSignal[uint64](0)
	cfg.selectionEpoch = ui.NewSignal(a.selectionEpoch)
	cfg.configs = ui.NewSignalFunc(slices.Clone(a.configs), nil)
	cfg.recordConfigs(a.configs, a.configsViewRev)
	cfg.favorites = ui.NewSignalFunc(slices.Clone(a.favorites), nil)
	cfg.recordFavorites(a.favorites, a.favoritesRev)
	cfg.recentPlayed = ui.NewSignalFunc(slices.Clone(a.recentPlayed), nil)
	cfg.recordRecentPlayed(a.recentPlayed, a.recentPlayedRev)
	var batchIDs []string
	for id, on := range a.batchSelected {
		if on {
			batchIDs = append(batchIDs, id)
		}
	}
	cfg.batchSelected = ui.NewSet(batchIDs...)

	modal := &w.modal
	modal.addConfigOpen = ui.NewSignal(a.addModalOpen)
	modal.editConfigOpen = ui.NewSignal(a.editCfgModalOpen)
	modal.guideOpen = ui.NewSignal(a.guideModalOpen)
	modal.shareOpen = ui.NewSignal(a.shareLinkOpen)
	modal.deepLinkConfirmOpen = ui.NewSignal(a.deepLinkPlayConfirmOpen)
	modal.addChannelOpen = ui.NewSignal(a.channelModalOpen)
	modal.editChannelOpen = ui.NewSignal(a.editChModalOpen)
	modal.channelDetailOpen = ui.NewSignal(a.detailChModalOpen)
	modal.categoryOpen = ui.NewSignal(a.catModalOpen)
	modal.batchMoveOpen = ui.NewSignal(a.batchMoveModalOpen)
	modal.lanOpen = ui.NewSignal(a.lanModalOpen)
	modal.configFormRev = ui.NewSignal[uint64](0)
	modal.channelFormRev = ui.NewSignal[uint64](0)
	modal.shareRev = ui.NewSignal[uint64](0)
	modal.lanRev = ui.NewSignal[uint64](0)

	settings := &w.settings
	settings.values = ui.NewSignal(a.settings)
	settings.categoryID = ui.NewSignal(a.settingsCategoryID)
	settings.subSheet = ui.NewSignal(a.settingsSubSheet)
	settings.dangerConfirmKind = ui.NewSignal(a.dangerConfirmKind)
	settings.updateCheckErr = ui.NewSignal(a.updateCheckErr)
	settings.resetConfirmOpen = ui.NewSignal(a.resetConfirmOpen)
	settings.backupBusy = ui.NewSignal(a.backupBusy)
	settings.webdavTestBusy = ui.NewSignal(a.webdavTestBusy)
	settings.updateCheckBusy = ui.NewSignal(a.updateCheckBusy)
	settings.updateLogModalOpen = ui.NewSignal(a.updateLogModalOpen)
	settings.faqModalOpen = ui.NewSignal(a.faqModalOpen)
	settings.updateCheckResult = ui.NewSignal(a.updateCheckResult)
	settings.updateCheckLastAt = ui.NewSignal(a.updateCheckLastAt)
	settings.userProxies = ui.NewSignalFunc(slices.Clone(a.userProxies), nil)
	settings.opsRev = ui.NewSignal[uint64](0)
}

// projectMainNavigation publishes the navigation model into the window.
func (a *app) projectMainNavigation(w *windowSignals) {
	cfg := &w.catalog
	a.sidebarWidth = clampSidebarWidth(a.sidebarWidth)
	cfg.activeTab.Set(a.activeTab)
	cfg.sidebarSel.Set(a.projectedSidebarSelection())
	cfg.activeConfigID.Set(a.activeConfigID)
	cfg.selectedFilter.Set(a.selectedFilter)
	cfg.sidebarWidth.Set(a.sidebarWidth)
	cfg.collapsed.Set(a.collapsed)
}

// projectMainCatalog publishes the catalog and search model into the window.
func (a *app) projectMainCatalog(w *windowSignals) {
	cfg := &w.catalog
	cfg.syncConfigs(a.configs, a.configsViewRev, true)
	cfg.activeConfigRev.Set(a.configRevs[a.activeConfigID])
	cfg.configsRev.Set(a.configsViewRev)
	cfg.syncFavorites(a.favorites, a.favoritesRev, true)
	cfg.favoritesRev.Set(a.favoritesRev)
	cfg.syncRecentPlayed(a.recentPlayed, a.recentPlayedRev, true)
	cfg.selectedFilter.Set(a.selectedFilter)
	cfg.searchQuery.Set(a.searchQuery)
	cfg.favSearchQuery.Set(a.favSearchQuery)
	cfg.favGroupFilter.Set(a.normalizeFavoriteGroupFilter())
	cfg.cfgSearchQuery.Set(a.cfgSearchQuery)
	cfg.globalSearchQuery.Set(a.globalSearchQuery)
	cfg.homeSelectedID.Set(a.homeSelectedID)
	cfg.favSelectedID.Set(a.favSelectedID)
	cfg.searchSelectedKey.Set(a.searchSelectedKey)
	cfg.selectionEpoch.Set(a.selectionEpoch)
	cfg.batchSelectMode.Set(a.batchSelectMode)
	cfg.configsEditMode.Set(a.configsEditMode)
	cfg.showArchivedConfigs.Set(a.showArchivedConfigs)
	cfg.homeMediaMode.Set(a.homeMediaModeForActive())
	cfg.homeMediaBusy.Set(a.vodSeriesBusy(a.activeConfig()))
	if len(a.batchSelected) > 0 || cfg.batchSelected.Len() > 0 {
		sync := make(map[string]bool, len(a.batchSelected))
		for id, on := range a.batchSelected {
			if on {
				sync[id] = true
				cfg.batchSelected.Add(id)
			}
		}
		for _, id := range cfg.batchSelected.PeekKeys() {
			if !sync[id] {
				cfg.batchSelected.Delete(id)
			}
		}
	}
}

// projectMainCards publishes card-level state that changes on preview and busy
// updates.
func (a *app) projectMainCards(w *windowSignals) {
	cfg := &w.catalog
	cfg.cardsRev.Set(cfg.cardsRev.Peek() + 1)
	cfg.previewPaused.Set(a.previewPaused)
}

// projectMainModal publishes the modal flags the main window hosts.
func (a *app) projectMainModal(w *windowSignals) {
	m := &w.modal
	m.addConfigOpen.Set(a.addModalOpen)
	m.editConfigOpen.Set(a.editCfgModalOpen)
	m.guideOpen.Set(a.guideModalOpen)
	m.shareOpen.Set(a.shareLinkOpen)
	m.deepLinkConfirmOpen.Set(a.deepLinkPlayConfirmOpen)
	m.addChannelOpen.Set(a.channelModalOpen)
	m.editChannelOpen.Set(a.editChModalOpen)
	m.channelDetailOpen.Set(a.detailChModalOpen)
	m.categoryOpen.Set(a.catModalOpen)
	m.batchMoveOpen.Set(a.batchMoveModalOpen)
	m.lanOpen.Set(a.lanModalOpen)
	// The revision counters key the modals' own drafts; every modal publication
	// moves them so a reopened form starts from the committed model.
	m.configFormRev.Set(m.configFormRev.Peek() + 1)
	m.channelFormRev.Set(m.channelFormRev.Peek() + 1)
	m.shareRev.Set(m.shareRev.Peek() + 1)
	m.lanRev.Set(m.lanRev.Peek() + 1)
}

// projectMainSettings publishes the settings snapshot and the state the main
// window reads from it.
func (a *app) projectMainSettings(w *windowSignals) {
	s := &w.settings
	s.values.Set(a.settings)
	s.categoryID.Set(a.settingsCategoryID)
	s.subSheet.Set(a.settingsSubSheet)
	s.dangerConfirmKind.Set(a.dangerConfirmKind)
	s.updateCheckErr.Set(a.updateCheckErr)
	s.resetConfirmOpen.Set(a.resetConfirmOpen)
	s.backupBusy.Set(a.backupBusy)
	s.webdavTestBusy.Set(a.webdavTestBusy)
	s.updateCheckBusy.Set(a.updateCheckBusy)
	s.updateLogModalOpen.Set(a.updateLogModalOpen)
	s.faqModalOpen.Set(a.faqModalOpen)
	s.updateCheckResult.Set(a.updateCheckResult)
	s.updateCheckLastAt.Set(a.updateCheckLastAt)
	s.userProxies.Set(slices.Clone(a.userProxies))
}

// repairMainTabSelection restores the active tab when settings hid it. It runs
// at startup and from the settings projection instead of during render.
func (a *app) repairMainTabSelection() {
	if (a.activeTab == "home" && !a.settings.showChannelTab) ||
		(a.activeTab == "favorites" && !a.settings.showFavoriteTab) ||
		(a.activeTab == "configs" && !a.settings.showConfigTab) ||
		(a.activeTab == "search" && !a.settings.showSearchTab) {
		a.activeTab = a.firstVisibleTab()
		a.resetPrimaryTabSelection()
	}
}

// projectedSidebarSelection reconciles the sidebar selection with the active
// tab and the active config, returning the value the sidebar should show.
func (a *app) projectedSidebarSelection() string {
	if strings.HasPrefix(a.sidebarSel, "cfg:") {
		cfgID := strings.TrimPrefix(a.sidebarSel, "cfg:")
		cfg := a.findConfigByID(cfgID)
		if a.activeTab != "home" || cfg == nil || cfg.Archive || cfgID != a.activeConfigID {
			a.sidebarSel = a.activeTab
		}
		return a.sidebarSel
	}
	a.sidebarSel = a.activeTab
	return a.sidebarSel
}

// mainTextColor binds a text color to the window's live Lobe tokens, so a
// system dark/light flip or an app theme toggle re-colors the Main shell in
// place instead of leaving mount-time colors behind.
func mainTextColor(pick func(*theme.Tokens) s.Color) s.Attr {
	return theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(pick(tk)) })
}

// mainShortcutTooltip attaches a tooltip whose hotkey tag follows shortcut
// rebinds and unbinds: the chord is re-read from the registry whenever the
// window's shortcut epoch publishes, instead of freezing the mount-time chord.
func mainShortcutTooltip[L ui.StringValue](a *app, w *windowSignals, anchor ui.Element, text L, actionID string) {
	hotkey := func() string {
		if actionID == "" {
			return ""
		}
		if w != nil && w.appearance.shortcutEpoch != nil {
			_ = w.appearance.shortcutEpoch.Get()
		}
		return a.shortcutTooltipHotkey(actionID)
	}
	ui.DynamicOn(hotkey, func(hk string) {
		overlay.Tooltip(anchor, text, overlay.TooltipProps{Hotkey: hk})
	})
}

// mountMainShell builds the retained element tree of one main window.
func (a *app) mountMainShell(w *windowSignals, shell *mainShell, k mainShellKey) {
	tr := func(key string) string { return i18n.T(k.language, key) }
	dir := lobeLangDirection(k.language)
	pop := homeGroupPopover()
	favPop := favGroupPopover()
	a.mainPop = &mainPopoverPair{home: pop, fav: favPop}

	guardShortcut := func(fn func()) func() {
		return func() {
			if a.pageModalOpen() || pop.isOpen() || favPop.isOpen() {
				return
			}
			fn()
		}
	}
	guardBareMainShortcut := func(actionID string, fn func()) func() {
		return func() {
			// The binding is read at delivery, not at mount: a rebind from a bare
			// key to a chorded one (or back) must take effect without remounting
			// the shell, changing whether the page guard applies.
			b := a.shortcutReg().BindingFor(actionID)
			bareOrShiftOnly := normalizeShortcutModifiers(b.Mods)&^ui.Shift == 0
			if bareOrShiftOnly && (a.pageModalOpen() || pop.isOpen() || favPop.isOpen()) {
				return
			}
			fn()
		}
	}

	toggleSidebar := func() {
		if ui.Current().ShortcutRepeated() {
			return
		}
		a.toggleSidebarCollapsed()
	}
	a.bindMainShortcut(w, "main.toggle_sidebar", guardBareMainShortcut("main.toggle_sidebar", toggleSidebar))
	// Preserve Cmd+Alt+S as a secondary sidebar toggle alias when not assigned
	// elsewhere. The registration follows the shortcut epoch, so rebinding or
	// unbinding main.toggle_sidebar (and a capture session) updates the alias
	// in place instead of leaving the mount-time chord behind.
	ui.DynamicOn(func() shortcutBindKey {
		return a.shortcutBindingKey(w, "main.toggle_sidebar")
	}, func(k shortcutBindKey) {
		if k.recording || k.key == ui.KeyUnknown {
			return
		}
		altSidebar := ShortcutBinding{Mods: ui.Cmd | ui.Alt, Key: ui.KeyS}
		b := a.shortcutReg().BindingFor("main.toggle_sidebar")
		if b != altSidebar && a.isShortcutBindingFreeInScope(ScopeMain, altSidebar) {
			ui.Shortcut(altSidebar.Mods, altSidebar.Key, toggleSidebar)
		}
	})
	a.bindMainShortcut(w, "main.open_settings", guardBareMainShortcut("main.open_settings", a.openSettingsWindow))
	a.bindMainShortcut(w, "main.open_quick_play", guardBareMainShortcut("main.open_quick_play", a.openQuickPlayWindow))
	a.bindMainShortcut(w, "main.focus_search", guardShortcut(func() {
		ui.Flush()
		if shell.searchEl.Valid() {
			shell.searchEl.Focus()
		}
	}))
	for i, actionID := range []string{"main.tab_1", "main.tab_2", "main.tab_3", "main.tab_4"} {
		idx := i
		a.bindMainShortcut(w, actionID, guardShortcut(func() {
			if a.switchPrimaryTab(idx) && a.activeTab == "search" && len(ui.Current().KeysDown()) == 0 {
				// Entering 聚合搜索 by shortcut puts the caret in the box.
				ui.Flush()
				if shell.searchEl.Valid() {
					shell.searchEl.Focus()
				}
			}
		}))
	}
	a.bindMainShortcut(w, "main.refresh", guardShortcut(a.refreshCurrentContext))
	a.bindMainShortcut(w, "main.add_config", guardShortcut(func() { a.openAddConfigModal(0) }))
	a.bindMainShortcut(w, "main.open_browser", guardShortcut(a.openBrowserWindow))
	a.bindMainShortcut(w, "main.open_split", guardShortcut(a.openSplitWindow))

	c := ui.Current()
	// Vibrancy is theme state, not mount state: following the system's
	// appearance keeps the native translucent backdrop, while a forced light or
	// dark window paints its own layout color.
	vibrant := func() bool {
		return c.Vibrancy().Get() && w.appearance.appearance.Get() == "跟随系统"
	}
	root := ui.Box().Key("main-root")
	root.Style(s.Width(s.Fill), s.Height(s.Fill))
	root.Children(func() {
		ui.Show(func() bool { return w.catalog.collapsed.Get() }, func() {
			a.contentPane(w, shell, tr, dir, true)
		}, func() {
			a.splitMainPane(w, shell, tr, dir, vibrant)
		})
	})
}

// splitMainPane lays out the sidebar and content panes with the drag divider.
func (a *app) splitMainPane(w *windowSignals, shell *mainShell, tr func(string) string, dir ui.Direction, vibrant func() bool) {
	minWidth := mainSidebarMinWidth(dir, w.titleBar.Peek())
	split := ui.Split(w.catalog.sidebarWidth, func() {
		a.sidebarPane(w, shell, tr, dir, vibrant)
	}, func() {
		a.contentPane(w, shell, tr, dir, false)
	})
	// Gap(0) keeps the sidebar/content seam flush without a hard opaque divider
	// over macOS/Win11 vibrancy, while still showing the accent resize line on
	// hover/drag; non-vibrant windows draw a subtle 1-DIP hairline on sidebarPane.
	split.Gap(0)
	split.Reset(max(a.resetWidth(), minWidth))
	split.Limits(ui.SplitLimits{FirstMin: minWidth})
	ui.Watch(func() float32 {
		return mainSidebarMinWidth(dir, w.titleBar.Get())
	}, func(minW, _ float32) {
		split.Limits(ui.SplitLimits{FirstMin: minW})
		split.Reset(max(a.resetWidth(), minW))
	})
	split.OnChange(func() {
		curMin := mainSidebarMinWidth(dir, w.titleBar.Peek())
		width := max(clampSidebarWidth(w.catalog.sidebarWidth.Peek()), curMin)
		if width != w.catalog.sidebarWidth.Peek() {
			w.catalog.sidebarWidth.Set(width)
		}
		a.sidebarWidth = width
		// Persist after the drag settles instead of writing SQLite per frame.
		a.scheduleSidebarWidthPersist()
	})
	split.Style(s.Width(s.Fill), s.Height(s.Fill))
}

// sidebarPane draws the navigation rail.
func (a *app) sidebarPane(w *windowSignals, shell *mainShell, tr func(string) string, dir ui.Direction, vibrant func() bool) {
	c := ui.Current()
	col := ui.Column().Key("sidebar-pane")
	col.Style(s.Width(s.Fill), s.Height(s.Fill), s.MinWidth(0))
	col.Style(theme.Style(func(tk *theme.Tokens) s.Attr {
		if vibrant() {
			return s.Attr{}
		}
		border := s.BorderWidth(0, 1, 0, 0)
		if dir == ui.RightToLeft {
			border = s.BorderWidth(0, 0, 0, 1)
		}
		return s.Of(s.Background(tk.BgLayout), border, s.BorderColor(tk.BorderSecondary))
	}))
	col.Children(func() {
		ui.Row().Style(
			s.Height(func() float32 { return resolvedTitleBarHeight(w.titleBar.Get()) }),
			s.NoShrink(true),
			s.Align(s.Center),
			s.Dynamic(func() s.Attr {
				barLeft, barRight := titleBarEdgeInsets(dir, w.titleBar.Get(), true)
				leftPad := float32(12)
				if barLeft > 0 {
					leftPad = max(barLeft+6, 12)
				}
				rightPad := float32(8)
				if barRight > 0 {
					rightPad = max(barRight+6, 12)
				}
				return s.Padding(0, rightPad, 0, leftPad)
			}),
		).DragWindow().Children(func() {
			ui.Show(func() bool {
				barLeft, barRight := titleBarEdgeInsets(dir, w.titleBar.Get(), true)
				return barLeft == 0 && barRight == 0
			}, func() {
				ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
					if bmp := aboutAppIconBitmap(); bmp != nil {
						ui.Box().Key("sidebar-app-icon").Style(s.Width(18), s.Height(18), s.Radius(4), s.Overflow(s.Clip)).Children(func() {
							ui.Image(bmp).Fit(ui.Cover).Style(s.Width(s.Fill), s.Height(s.Fill))
						})
					} else {
						ui.Icon(lucide.Tv()).Style(s.FontSize(15), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.Text }))
					}
					ui.Text(tr("饼干TV")).Style(s.FontSize(13.5), s.FontWeight(600), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextHeading }), s.SingleLine(true))
				})
			})
			ui.Spacer()
			a.renderSidebarToggleButton(w, shell, tr)
		})
		theme.Scope(func() *ui.Theme { return kankanSidebarThemeFor(c.Theme()) }).Style(
			s.Grow(1), s.Width(s.Fill), s.MinHeight(0), s.Background(s.Transparent),
		).Children(func() {
			a.renderSidebarNavigation(w, shell, tr, dir)
		})
	})
}

func (a *app) renderSidebarToggleButton(w *windowSignals, shell *mainShell, tr func(string) string) {
	title := func() string {
		if w.catalog.collapsed.Get() {
			return tr("展开侧边栏")
		}
		return tr("收起侧边栏")
	}
	btn := lobeActionIcon(lucide.PanelLeft(), title, nil, nil, a.toggleSidebarCollapsed)
	btn.Key("sidebar-toggle").Label(title)
	mainShortcutTooltip(a, w, btn, title, "main.toggle_sidebar")
}

// mainSidebarConfigRow is one value-typed configuration row of the sidebar.
// Projecting the fields ui.For compares means an in-place config edit,
// refresh, or archive toggle makes exactly the changed rows anew: the row
// body follows the catalog revision instead of the mount-time pointer.
type mainSidebarConfigRow struct {
	id       string
	title    string
	count    int
	archived bool
}

// renderSidebarNavigation draws the primary tabs, the inline Settings launcher
// and the config rows. The selections are bindings, so the rail keeps its focus
// across catalog updates instead of remounting.
func (a *app) renderSidebarNavigation(w *windowSignals, shell *mainShell, tr func(string) string, dir ui.Direction) {
	sidebarSel := w.catalog.sidebarSel
	activeID := w.catalog.activeConfigID
	focused := func() bool { return shell.sidebarEl.Focused() }
	sidebarItem := func(id string, icon *ui.SVG, label string) ui.Element {
		item := ui.SidebarItem(id, nil, label)
		item.Style(
			s.PaddingStart(float32(32)),
			s.FontSize(sidebarNavFontSize),
			s.FontWeight(func() s.Weight {
				if sidebarSel.Get() == id {
					return s.Weight(sidebarNavWeightSelected)
				}
				return s.Weight(sidebarNavWeightIdle)
			}),
		)
		item.Children(func() {
			ui.Box().Style(s.Position(s.Absolute), s.InsetStart(float32(8)), s.Top(0), s.Bottom(0), s.Width(16), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
				ui.Icon(icon).Style(s.FontSize(16), theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.TextColor(func() s.Color {
						if focused() && sidebarSel.Get() == id {
							return tk.TextHeading
						}
						return tk.TextSecondary
					})
				}))
			})
		})
		return item
	}
	configRows := ui.NewMemoFunc(func() []mainSidebarConfigRow {
		cfgs := w.catalog.configs.Get()
		_ = w.catalog.configsRev.Get()
		rows := make([]mainSidebarConfigRow, 0, len(cfgs))
		for _, cfg := range cfgs {
			if cfg == nil {
				continue
			}
			rows = append(rows, mainSidebarConfigRow{
				id:       cfg.ID,
				title:    cfg.DisplayTitle(),
				count:    cfg.ChannelCount,
				archived: cfg.Archive,
			})
		}
		return rows
	}, slices.Equal)

	sb := ui.Sidebar(sidebarSel, func() {
		ui.Show(func() bool { return w.settings.values.Get().showChannelTab }, func() {
			sidebarItem("home", iconGlobe, tr("主页"))
		})
		ui.Show(func() bool { return w.settings.values.Get().showFavoriteTab }, func() {
			sidebarItem("favorites", iconHeartOutline, tr("收藏"))
		})
		ui.Show(func() bool { return w.settings.values.Get().showConfigTab }, func() {
			sidebarItem("configs", iconFolderGear, tr("配置"))
		})

		// Inline Settings command styled identically to SidebarItem (no footer, no divider line).
		// The hint follows the shortcut epoch so a rebind updates the tooltip in
		// place, and the resolved language so a FollowSystem locale flip does too.
		settingsTooltip := func() string {
			_ = w.appearance.shortcutEpoch.Get()
			text := tr("打开设置")
			if hint := a.shortcutReg().BindingFor("main.open_settings").DisplayString(); hint != "" {
				text += " " + i18n.IsolateDisplayLTR(w.appearance.resolvedLang.Get(), "("+hint+")")
			}
			return text
		}
		setLabel := tr("设置")
		setBtn := ui.ButtonBase().Key("sidebar-settings-btn")
		setBtn.Style(
			s.Direction(s.Horizontal), s.Width(s.Fill), s.Align(s.Center), s.Justify(s.Start),
			s.Gap(float32(8)), s.Padding(float32(6), float32(8)),
			s.NoShrink(true),
			s.Cursor(s.CursorPointer),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(
					s.Radius(tk.BorderRadius),
					s.Hover(s.Background(tk.FillSecondary)),
					s.Pressed(s.Background(tk.Fill)),
				)
			}),
		)
		setBtn.Label(setLabel).Tooltip(settingsTooltip)
		setBtn.Children(func() {
			ui.Icon(iconSettings).Style(s.FontSize(16), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextSecondary }))
			// The launcher opens a window and has no selected state, so its label
			// stays on the idle weight of the shared sidebar type scale.
			ui.Text(setLabel).Style(s.FontSize(sidebarNavFontSize), s.FontWeight(s.Weight(sidebarNavWeightIdle)), s.Grow(1), s.SingleLine(true))
		})
		setBtn.OnClick(a.openSettingsWindow)

		ui.Show(func() bool { return w.settings.values.Get().showSearchTab }, func() {
			sidebarItem("search", iconSearch, tr("搜索"))
		})

		// Retain the 我的配置 section heading even when empty, matching real APTV.
		ui.SidebarSection(tr("我的配置"), nil, func() {
			ui.For(configRows, func(row mainSidebarConfigRow) string { return row.id }, func(row mainSidebarConfigRow) {
				if row.archived {
					return
				}
				id := "cfg:" + row.id
				item := sidebarItem(id, iconFolder, row.title)
				chosenFocused := func() bool {
					return shell.sidebarEl.Focused() && activeID.Get() == row.id && sidebarSel.Get() == id
				}
				item.Children(func() {
					ui.Text(func() string { return fmt.Sprintf("%d", row.count) }).Style(
						s.FontSize(11), s.FontWeight(400), s.SingleLine(true),
						theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.TextColor(func() s.Color {
								if chosenFocused() {
									return tk.TextHeading
								}
								return tk.TextDescription
							})
						}),
					)
					ui.Show(func() bool { return activeID.Get() == row.id }, func() {
						ui.Icon(lucide.Check()).Style(s.FontSize(13), theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.TextColor(func() s.Color {
								if chosenFocused() {
									return tk.TextHeading
								}
								return tk.Primary
							})
						}))
					})
				})
			})
			ui.Show(func() bool { return len(configRows.Get()) == 0 }, func() {
				ui.Text(tr("暂无配置")).Style(s.FontSize(12), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextDescription }), s.Padding(6, 8))
			})
		})
	})
	sb.Style(s.Grow(1), s.Width(s.Fill), s.Background(s.Transparent))
	sb.Label(tr("主导航"))
	sb.OnChange(func() { a.commitSidebarSelection(w, shell) })
	shell.sidebarEl = sb
}

// commitSidebarSelection applies a sidebar choice to the model and publishes
// the navigation state the rest of the app reads.
func (a *app) commitSidebarSelection(w *windowSignals, shell *mainShell) {
	sel := w.catalog.sidebarSel.Peek()
	pointer := len(ui.Current().KeysDown()) == 0
	prevTab := a.activeTab
	a.sidebarSel = sel
	if strings.HasPrefix(sel, "cfg:") {
		cfgID := strings.TrimPrefix(sel, "cfg:")
		if err := a.selectConfigWithPageSelection(cfgID, !a.settings.showChannelTab); err != nil {
			a.sidebarSel = a.activeTab
			w.catalog.sidebarSel.Set(a.sidebarSel)
		} else if a.settings.showChannelTab {
			a.activeTab = "home"
		}
	} else {
		a.activeTab = sel
	}
	focusSearch := false
	if a.activeTab != prevTab {
		a.resetPrimaryTabSelection()
		if a.activeTab == "search" && pointer {
			// A pointer switch to 聚合搜索 puts the caret in the box; keyboard
			// traversal keeps its focus on the sidebar so Down still walks items.
			focusSearch = true
		}
	}
	a.publishUI(changeNavigation | changeCatalog)
	if focusSearch {
		ui.Flush()
		if shell.searchEl.Valid() {
			shell.searchEl.Focus()
		}
	}
}

// contentPane draws the content header and mounts the tab body.
func (a *app) contentPane(w *windowSignals, shell *mainShell, tr func(string) string, dir ui.Direction, showToggle bool) {
	col := ui.Column().Key("content-pane")
	col.Style(s.Width(s.Fill), s.Height(s.Fill), s.MinWidth(0),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgLayout) }))
	col.Children(func() {
		// The focus wrapper and the window drag live on separate nodes: MyGo's
		// DragWindow answers only when the node under the pointer is a drag handle
		// and nothing else, and TabStop itself sets flagFocusable. The wrapper
		// holds the focus (TabStop(false): clicks and Focus reach it, Tab skips
		// it) while the row inside stays a pure drag handle.
		headerWrap := ui.Box().Key("content-header-wrap")
		headerWrap.Style(s.Width(s.Fill), s.NoShrink(true),
			s.Height(func() float32 { return resolvedTitleBarHeight(w.titleBar.Get()) }))
		headerWrap.TabStop(false).FocusRing(false)
		headerWrap.Children(func() {
			ui.Row().Style(
				s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Gap(8),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgContainer) }),
				s.Dynamic(func() s.Attr {
					leftPad, rightPad := mainContentBarPadding(dir, w.titleBar.Get(), showToggle)
					return s.Padding(0, rightPad, 0, leftPad)
				}),
			).DragWindow().Children(func() {
				if showToggle {
					a.renderSidebarToggleButton(w, shell, tr)
				}
				a.renderContentHeaderBody(w, shell, tr)
			})
		})
		shell.headerEl = headerWrap
		layout.Divider(layout.DividerProps{})
		ui.Column().Key("content-body").Style(s.Grow(1), s.Width(s.Fill), s.MinHeight(0)).Children(func() {
			a.mountTabBody(w)
		})
	})
}

// renderContentHeaderBody builds the per-tab title and toolbar.
func (a *app) renderContentHeaderBody(w *windowSignals, shell *mainShell, tr func(string) string) {
	ui.Dynamic(func() {
		tab := w.catalog.activeTab.Get()
		_ = w.catalog.configsEditMode.Get()
		_ = w.catalog.batchSelectMode.Get()
		switch tab {
		case "home":
			a.renderHomeHeader(w, shell, tr)
		case "favorites":
			a.renderFavoritesHeader(w, shell, tr)
		case "configs":
			a.renderConfigsHeader(w, shell, tr)
		case "search":
			a.renderSearchHeader(w, shell, tr)
		}
	})
}

// projectedActiveConfig returns the active config from the window's catalog
// projection, reading the signals so bindings follow catalog updates.
func projectedActiveConfig(w *windowSignals) *model.Config {
	id := w.catalog.activeConfigID.Get()
	if id == "" {
		return nil
	}
	for _, cfg := range w.catalog.configs.Get() {
		if cfg != nil && cfg.ID == id && !cfg.Archive {
			return cfg
		}
	}
	return nil
}

// homeToolbarKey is what remounts the Home toolbar: the applied config, the
// Live/VOD/Series media mode, and whether that mode is loading. It is computed
// through a memo so unrelated catalog publishes (a search keystroke, say) do
// not remount the toolbar and steal the search field's focus.
type homeToolbarKey struct {
	cfgID string
	mode  int
	busy  bool
}

func (a *app) homeMediaModeForActive() int {
	cfg := a.activeConfig()
	if a.isVODOrSeriesMode(cfg) {
		return a.vodSeries().activeTab
	}
	return homeModeLive
}

func (a *app) renderHomeHeader(w *windowSignals, shell *mainShell, tr func(string) string) {
	ui.Column().Style(s.Grow(1), s.Shrink(1), s.MinWidth(64), s.Gap(1)).Children(func() {
		ui.Text(func() string {
			if cfg := projectedActiveConfig(w); cfg != nil {
				return cfg.DisplayTitle()
			}
			return tr("频道列表")
		}).Style(s.FontSize(14), s.FontWeight(600), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextHeading }), s.SingleLine(true)).TooltipTruncated()
		ui.Show(func() bool { return w.catalog.homeMediaMode.Get() == homeModeLive }, func() {
			ui.Text(func() string {
				_ = w.catalog.activeConfigRev.Get()
				if cfg := projectedActiveConfig(w); cfg != nil {
					return fmt.Sprintf(tr("共%d个频道"), cfg.ChannelCount)
				}
				return tr("共 0 个频道")
			}).Style(s.FontSize(11), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextDescription }), s.SingleLine(true))
		})
	})
	a.renderBusyIndicator(w, shell, tr)
	// The media mode and its loading state are projected into scalar signals so
	// switching Live/VOD/Series or finishing a catalog load remounts the toolbar
	// without forcing a slice clone on unrelated catalog publishes.
	key := ui.NewMemo(func() homeToolbarKey {
		cfgID := w.catalog.activeConfigID.Get()
		mode := w.catalog.homeMediaMode.Get()
		busy := w.catalog.homeMediaBusy.Get()
		return homeToolbarKey{cfgID: cfgID, mode: mode, busy: busy}
	})
	ui.DynamicOn(key.Get, func(homeToolbarKey) {
		a.renderHomeToolbar(w, shell, tr)
	})
}

func (a *app) renderFavoritesHeader(w *windowSignals, shell *mainShell, tr func(string) string) {
	ui.Column().Style(s.Grow(1), s.MinWidth(48), s.Gap(1)).Children(func() {
		ui.Text(tr("收藏")).Style(s.FontSize(14), s.FontWeight(600), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextHeading }), s.SingleLine(true))
		ui.Text(func() string { return fmt.Sprintf(tr("共 %d 个频道"), len(w.catalog.favorites.Get())) }).
			Style(s.FontSize(11), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextDescription }), s.SingleLine(true))
	})
	a.renderBusyIndicator(w, shell, tr)
	a.renderFavoritesToolbar(w, shell, tr)
}

func (a *app) renderConfigsHeader(w *windowSignals, shell *mainShell, tr func(string) string) {
	ui.Column().Style(s.Grow(1), s.MinWidth(56), s.Gap(1)).Children(func() {
		ui.Text(tr("配置中心")).Style(s.FontSize(14), s.FontWeight(600), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextHeading }), s.SingleLine(true))
		ui.Text(func() string { return fmt.Sprintf(tr("共 %d 项配置"), len(w.catalog.configs.Get())) }).
			Style(s.FontSize(11), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextDescription }), s.SingleLine(true))
	})
	a.renderBusyIndicator(w, shell, tr)
	a.renderConfigsToolbar(w, shell, tr)
}

func (a *app) renderSearchHeader(w *windowSignals, shell *mainShell, tr func(string) string) {
	extra := a.pagesExtra()
	scoped := func() bool {
		_ = w.catalog.activeConfigID.Get()
		return a.activeConfigID != "" && a.findConfigByID(a.activeConfigID) != nil && extra.searchScope == pagesSearchScopeCurrent
	}
	ui.Column().Style(s.Grow(1), s.MinWidth(56), s.Gap(1)).Children(func() {
		ui.Text(tr("聚合搜索")).Style(s.FontSize(14), s.FontWeight(600), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextHeading }), s.SingleLine(true))
		ui.Text(func() string {
			// The scope switch publishes through the shell epoch, so the subtitle
			// follows All Configs <-> Current Config without a remount.
			_ = shell.epoch.Get()
			if scoped() {
				return tr("在当前配置中搜索频道")
			}
			return tr("在您添加的所有配置中搜索频道")
		}).Style(s.FontSize(11), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextDescription }), s.SingleLine(true))
	})
	a.renderBusyIndicator(w, shell, tr)
	ui.Dynamic(func() {
		_ = shell.epoch.Get()
		// Follow the window's active-config projection: deleting or switching the
		// applied config must add or drop the scope switcher without a remount.
		_ = w.catalog.activeConfigID.Get()
		hasActiveCfg := a.activeConfigID != "" && a.findConfigByID(a.activeConfigID) != nil
		if !hasActiveCfg {
			return
		}
		scopeIsCurrent := extra.searchScope == pagesSearchScopeCurrent
		scopeLabel := tr("全部配置")
		if scopeIsCurrent {
			scopeLabel = tr("当前配置")
		}
		scopeBtn := action.StyleButton(ui.ButtonBase(), "", action.ButtonProps{
			Variant: action.Filled,
			Size:    theme.Small,
		})
		scopeBtn.Key("global-search-scope").Style(s.PaddingX(9), s.Gap(5), s.NoShrink(true), s.Cursor(s.CursorPointer))
		if scopeIsCurrent {
			scopeBtn.Style(s.BorderWidth(1), theme.Style(func(tk *theme.Tokens) s.Attr { return s.BorderColor(tk.Border) }))
		}
		scopeBtn.Label(tr("搜索范围")).Tooltip(tr("切换搜索范围"))
		scopeBtn.Children(func() {
			ui.Show(func() bool { return a.isNarrowContentBar(w) }, func() {
				ui.Icon(lucide.Filter()).Style(s.FontSize(14), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextHeading }), s.NoShrink(true))
			}, func() {
				ui.Text(scopeLabel).Style(s.FontWeight(500), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextHeading }), s.SingleLine(true), s.NoShrink(true))
			})
			ui.Icon(lucide.ChevronDown()).Style(s.FontSize(12), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextSecondary }), s.NoShrink(true))
		})
		scopeBtn.Menu(func(m *ui.Menu) {
			m.Item(tr("全部配置")).Checked(!scopeIsCurrent).OnClick(func() {
				extra.searchScope = pagesSearchScopeAll
				shell.dirty()
				a.publishUI(changeCatalog)
			})
			m.Item(tr("当前配置")).Checked(scopeIsCurrent).OnClick(func() {
				extra.searchScope = pagesSearchScopeCurrent
				shell.dirty()
				a.publishUI(changeCatalog)
			})
		})
	})
	input := a.renderToolbarSearch(w, shell, w.catalog.globalSearchQuery, "global-search-field", tr("搜索"), tr("聚合搜索输入"), 210, func(query string) {
		a.globalSearchQuery = query
		a.publishUI(changeCatalog)
	})
	input.OnSubmit(func() {
		a.recordGlobalSearchHistory(a.globalSearchQuery)
		a.publishUI(changeCatalog)
	})
}

// renderBusyIndicator shows the refresh spinner while the busy latch is set.
func (a *app) renderBusyIndicator(w *windowSignals, shell *mainShell, tr func(string) string) {
	ui.Show(func() bool { return shell.busy.Get() != "" }, func() {
		ui.Row().Key("busy-indicator").Style(s.Align(s.Center), s.Gap(5), s.MaxWidth(96), s.MinWidth(16), s.Shrink(1)).
			Tooltip(func() string { return shell.busy.Get() }).Children(func() {
			feedback.Spin(feedback.SpinProps{Size: theme.Small}, nil).Style(s.AlignSelf(s.Center))
			ui.Show(func() bool { return !a.isNarrowContentBar(w) }, func() {
				ui.Text(tr("刷新中")).Style(s.FontSize(11), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextDescription }), s.SingleLine(true), s.Shrink(1))
			})
		})
	})
}

// renderToolbarButton draws an icon command; the caller runs its action in the
// button's handler. hotkeyAction names the rebindable action whose chord the
// tooltip shows, so rebinding or unbinding updates the hint in place.
func (a *app) renderToolbarButton(w *windowSignals, svg *ui.SVG, key, label, tooltip, hotkeyAction string, disabled func() bool, onClick func()) ui.Element {
	title := staticStr(label)
	btn := lobeStyledActionIcon(svg, action.ActionIconProps{
		Variant:   action.ActionIconBorderless,
		BlockSize: 28,
		GlyphSize: 15,
		Title:     label,
	}, disabled)
	btn.Key(key).Label(title).OnClick(onClick)
	mainShortcutTooltip(a, w, btn, staticStr(tooltip), hotkeyAction)
	return btn
}

// renderToolbarToggleButton draws an icon command with a dynamic label and an
// active state. hotkeyAction names the rebindable action whose chord the
// tooltip shows.
func (a *app) renderToolbarToggleButton(w *windowSignals, svg *ui.SVG, key string, label, tooltip func() string, hotkeyAction string, active func() bool, disabled func() bool, onClick func()) ui.Element {
	btn := lobeStyledActionIcon(svg, action.ActionIconProps{
		Variant:    action.ActionIconBorderless,
		BlockSize:  28,
		GlyphSize:  15,
		TitleText:  label,
		ActiveWhen: active,
	}, disabled)
	btn.Key(key).Label(label).OnClick(onClick)
	mainShortcutTooltip(a, w, btn, tooltip, hotkeyAction)
	return btn
}

// renderToolbarSearch draws the shared search field with its shortcut hint and
// commits user edits through commit.
func (a *app) renderToolbarSearch(w *windowSignals, shell *mainShell, query *ui.Signal[string], key, placeholder, label string, width float32, commit func(string)) *ui.TextInputElement {
	shortKey := func() string {
		// The hint follows the shortcut epoch and hides while a chord is being
		// recorded, so a rebind or an unbind updates it in place; the field itself
		// stays mounted and keeps the caret.
		if w.appearance.shortcutEpoch != nil {
			_ = w.appearance.shortcutEpoch.Get()
		}
		if w.appearance.shortcutRecordingID != nil && w.appearance.shortcutRecordingID.Get() != "" {
			return ""
		}
		if width < 150 || a.isNarrowContentBar(w) {
			return ""
		}
		// Follow the group popovers through their published signals: the hint
		// must leave while a popover owns the keyboard, exactly as the page
		// shortcut guard does. Read the app-held pair, not ui.Current, since
		// bindings run outside a window during direct model callbacks; modals
		// stay with the page guard.
		pair := a.mainPop
		if pair == nil {
			return shortcutSearchHotkey(a.shortcutReg().BindingFor("main.focus_search"), false)
		}
		if pair.home != nil && pair.home.openS != nil {
			_ = pair.home.openS.Get()
		}
		if pair.fav != nil && pair.fav.openS != nil {
			_ = pair.fav.openS.Get()
		}
		if pair.home.isOpen() || pair.fav.isOpen() {
			return ""
		}
		return shortcutSearchHotkey(a.shortcutReg().BindingFor("main.focus_search"), false)
	}
	minWidth := float32(92)
	if width >= 150 && !a.shortcutReg().BindingFor("main.focus_search").IsEmpty() {
		minWidth = 124
	}
	// registerShortcut stays false: main.focus_search is registered only through
	// bindMainShortcut, so rebinding or unbinding it never leaves the mount-time
	// chord registered by the search helper itself.
	input := lobeToolbarSearch(query, staticStr(placeholder), staticStr(label), trFunc(w)("清除"), shortKey, false, width, minWidth)
	input.Key(key)
	input.Style(s.Width(func() float32 {
		if width >= 150 && a.isNarrowContentBar(w) {
			return 100
		}
		return width
	}))
	input.OnChange(func() {
		commit(query.Peek())
		a.publishUI(changeCatalog)
	})
	input.OnShortcut(0, ui.KeyEscape, func() {
		if ui.Current().ShortcutRepeated() {
			return
		}
		if query.Peek() != "" {
			query.Set("")
			commit("")
			a.publishUI(changeCatalog)
		} else {
			shell.headerEl.Focus()
		}
	})
	shell.searchEl = input.Element
	return input
}

func (a *app) renderHomeToolbar(w *windowSignals, shell *mainShell, tr func(string) string) {
	cfg := a.activeConfig()
	busyOrVOD := func() bool {
		_ = w.catalog.cardsRev.Get()
		return shell.busy.Get() != "" || a.vodSeriesBusy(cfg)
	}

	// Match real APTV's calm top-right rhythm: Quick Play, Category Picker, Refresh, More (···), Search.
	// Browser (⌘B) and Split View (⇧⌘M) live cleanly inside the More menu so the toolbar stays uncluttered.
	a.renderToolbarButton(w, lucide.Tv(), "toolbar-quick-play", tr("快速播放"), tr("快速播放"),
		"main.open_quick_play", nil, a.openQuickPlayWindow)

	if cfg != nil {
		a.renderHomeGroupPopover(w, shell, cfg, tr)
	}

	ui.Toolbar(func() {
		if isConfigRefreshable(cfg) {
			a.renderToolbarButton(w, lucide.RefreshCw(), "toolbar-refresh", tr("刷新"), tr("刷新当前配置"),
				"main.refresh", busyOrVOD, func() {
					if !a.refreshActiveVODSeriesIfNeeded(cfg) {
						a.previewPaused = false
						a.refreshConfigAsync(cfg)
					}
				})
		}

		if cfg != nil && !a.isVODOrSeriesMode(cfg) {
			a.renderHomeSortFilterMenu(w, shell, tr)
		}

		moreBtn := lobeStyledActionIcon(lucide.Ellipsis(), action.ActionIconProps{
			Variant:   action.ActionIconBorderless,
			BlockSize: 28,
			GlyphSize: 15,
			Title:     tr("更多操作"),
		}, nil)
		moreBtn.Key("home-more-menu").Label(tr("更多操作"))
		moreBtn.Menu(func(m *ui.Menu) {
			m.Item(tr("快速播放")).OnClick(a.openQuickPlayWindow)
			m.Item(tr("嗅探浏览器")).OnClick(a.openBrowserWindow)
			m.Item(tr("多屏分屏")).OnClick(a.openSplitWindow)
			if cfg != nil {
				// VOD/Series grids never apply the Live view style, batch selection
				// or preview capture, so those live-only actions must not mutate live
				// state or start preview probes while a VOD/Series tab is showing.
				liveToolbar := !a.isVODOrSeriesMode(cfg)
				if liveToolbar {
					m.Separator()
					a.appendListStyleMenuItems(m, tr)
					m.Separator()
					a.renderPreviewRefreshMenuItems(w, shell, tr, m)
				}
				if isConfigWritable(cfg) {
					m.Separator()
					m.Item(tr("添加单个频道")).OnClick(func() { a.openAddChannelModalTab(cfg.ID, 0) })
					m.Item(tr("添加多个频道")).OnClick(func() { a.openAddChannelModalTab(cfg.ID, 1) })
					m.Item(tr("添加融合频道")).OnClick(func() { a.openAddChannelModalTab(cfg.ID, 2) })
				}
				if liveToolbar {
					m.Separator()
					batchLbl := tr("批量选择频道")
					if w.catalog.batchSelectMode.Peek() {
						batchLbl = tr("退出批量选择")
					}
					m.Item(batchLbl).Disabled(len(cfg.Channels) == 0 && !w.catalog.batchSelectMode.Peek()).OnClick(func() {
						a.setBatchSelectMode(w, !a.batchSelectMode)
					})
				}
			}
		})
	}).Label(tr("频道操作")).Style(s.Shrink(1))

	if cfg != nil {
		a.renderToolbarSearch(w, shell, w.catalog.searchQuery, "toolbar-search", tr("搜索频道"), tr("搜索频道"), 156, func(query string) {
			a.searchQuery = query
			a.publishUI(changeCatalog)
		})
	}
}

func (a *app) setListStyle(style string) {
	a.settings.listStyle = style
	a.saveUIState()
	a.publishUI(changeSettings | changeCatalog | changeCatalogCards)
}

func (a *app) appendListStyleMenuItems(m *ui.Menu, tr func(string) string) {
	styleIsList := a.settings.listStyle == "单列表" || a.settings.listStyle == "列表"
	m.Item(tr("宫格")).Checked(a.settings.listStyle == "宫格" || a.settings.listStyle == "").OnClick(func() {
		a.setListStyle("宫格")
	})
	m.Item(tr("单列表")).Checked(styleIsList).OnClick(func() {
		a.setListStyle("单列表")
	})
	m.Item(tr("简洁")).Checked(a.settings.listStyle == "简洁").OnClick(func() {
		a.setListStyle("简洁")
	})
}

func (a *app) setBatchSelectMode(w *windowSignals, on bool) {
	a.batchSelectMode = on
	a.clearBatchSelection()
	w.catalog.batchSelectMode.Set(on)
	a.publishUI(changeCatalog)
}

func (a *app) renderHomeSortFilterMenu(w *windowSignals, shell *mainShell, tr func(string) string) {
	extra := a.pagesExtra()
	btn := lobeStyledActionIcon(lucide.SlidersHorizontal(), action.ActionIconProps{
		Variant:   action.ActionIconBorderless,
		BlockSize: 28,
		GlyphSize: 15,
		ActiveWhen: func() bool {
			_ = shell.epoch.Get()
			return extra.hasHomeSortOrFilter()
		},
		Title: tr("排序与筛选"),
	}, nil)
	btn.Key("home-sort-filter-menu").Label(tr("排序与筛选"))
	btn.Menu(func(m *ui.Menu) {
		commit := func() {
			shell.dirty()
			a.publishUI(changeCatalog | changeCatalogCards)
		}
		m.Item(tr("默认排序")).Checked(extra.homeSortMode == homeSortDefault).OnClick(func() { extra.homeSortMode = homeSortDefault; commit() })
		m.Item(tr("按名称排序")).Checked(extra.homeSortMode == homeSortName).OnClick(func() { extra.homeSortMode = homeSortName; commit() })
		m.Item(tr("延迟优先")).Checked(extra.homeSortMode == homeSortLatency).OnClick(func() { extra.homeSortMode = homeSortLatency; commit() })
		m.Item(tr("按分组排序")).Checked(extra.homeSortMode == homeSortGroup).OnClick(func() { extra.homeSortMode = homeSortGroup; commit() })
		m.Separator()
		m.Item(tr("仅看可用")).Checked(extra.homeFilterMask&homeFilterReachable != 0).OnClick(func() { extra.homeFilterMask ^= homeFilterReachable; commit() })
		m.Item(tr("仅看 IPv6")).Checked(extra.homeFilterMask&homeFilterIPv6 != 0).OnClick(func() { extra.homeFilterMask ^= homeFilterIPv6; commit() })
		m.Item(tr("仅看支持回看")).Checked(extra.homeFilterMask&homeFilterCatchup != 0).OnClick(func() { extra.homeFilterMask ^= homeFilterCatchup; commit() })
		m.Item(tr("仅看高清/4K")).Checked(extra.homeFilterMask&homeFilterHD != 0).OnClick(func() { extra.homeFilterMask ^= homeFilterHD; commit() })
		if extra.hasHomeSortOrFilter() {
			m.Separator()
			m.Item(tr("重置筛选与排序")).OnClick(func() { extra.resetHomeSortAndFilters(); commit() })
		}
	})
}

func (a *app) renderHomeGroupPopover(w *windowSignals, shell *mainShell, cfg *model.Config, tr func(string) string) {
	pop := homeGroupPopover()
	// The catch-all entry carries the model's Chinese sentinel, not a group
	// name: display it in the app language on the trigger, the rows and their
	// accessibility labels, and match the search against what is shown so
	// typing "all" finds it in English (BUG-106).
	allLabel := tr(model.FilterAllChannels)
	// The trigger label follows the catalog: a config edit, refresh, or group
	// change re-reads the (cached) filter stats without remounting the button.
	curFilterLabel := func() string {
		sel := w.catalog.selectedFilter.Get()
		_ = w.catalog.activeConfigRev.Get()
		_ = w.catalog.homeMediaMode.Get()
		_ = w.catalog.homeMediaBusy.Get()
		_ = w.catalog.configs.Get()
		stats := a.effectiveHomeToolbarFilterStats(cfg)
		if label, ok := stats.groupLabels[sel]; ok {
			return label
		}
		return allLabel
	}
	btn := action.StyleButton(ui.ButtonBase(), "", action.ButtonProps{
		Variant: action.Filled,
		Size:    theme.Small,
	})
	btn.Key("home-group-menu").Style(s.PaddingX(9), s.Gap(5), s.MaxWidth(136), s.NoShrink(true), s.Cursor(s.CursorPointer))
	btn.Label(tr("频道分类筛选")).Tooltip(tr("切换频道分组或编辑分类"))
	btn.Children(func() {
		ui.Icon(lucide.Filter()).Style(s.FontSize(13), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextHeading }), s.NoShrink(true)).Hidden(func() bool {
			return !a.isNarrowContentBar(w)
		})
		ui.Text(curFilterLabel).Style(s.FontWeight(500), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextHeading }), s.SingleLine(true), s.MinWidth(0), s.Shrink(1)).
			Hidden(func() bool { return a.isNarrowContentBar(w) })
		ui.Icon(lucide.ChevronDown()).Style(s.FontSize(12), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextSecondary }), s.NoShrink(true)).Hidden(func() bool {
			return a.isNarrowContentBar(w)
		})
	})
	btn.OnClick(func() {
		pop.openS.Set(!pop.openS.Peek())
		if pop.openS.Peek() {
			pop.queryS.Set("")
		}
	})

	type homeGroupPopoverRow struct {
		value    string
		rowLabel string
		rowKey   string
		count    string
		active   bool
	}

	ui.PopoverBase(btn, pop.openS, func(panel ui.Element) {
		panel.Style(s.Width(276), s.Margin(6, 0, 0, 0), s.Padding(10), s.Gap(8),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.Radius(tk.BorderRadiusLG), s.Background(tk.BgElevated))
			}))
		theme.Elevate(panel, theme.BoxShadowSecondary)
		buildRows := func(stats toolbarFilterStats, query, selected string) []homeGroupPopoverRow {
			q := strings.ToLower(strings.TrimSpace(query))
			out := make([]homeGroupPopoverRow, 0, len(stats.opts))
			for _, opt := range stats.opts {
				label := opt.label
				rowKey := "home-grp-val:" + opt.value
				cnt := stats.groupCounts[opt.value]
				if opt.value == "" {
					label = allLabel
					rowKey = "home-grp-all"
					cnt = stats.totalVisible
				}
				if q != "" && !strings.Contains(strings.ToLower(label), q) {
					continue
				}
				out = append(out, homeGroupPopoverRow{
					value:    opt.value,
					rowLabel: label,
					rowKey:   rowKey,
					count:    cnt,
					active:   selected == opt.value,
				})
			}
			return out
		}
		selectFilter := func(value string) {
			a.selectedFilter = value
			a.homeSelectedID = ""
			pop.openS.Set(false)
			pop.queryS.Set("")
			a.publishUI(changeCatalog | changeCatalogCards)
		}
		highlightKey := ui.NewSignal("")
		ui.Watch(pop.queryS.Get, func(string, string) {
			highlightKey.Set("")
		})
		rowsMemo := ui.NewMemoFunc(func() []homeGroupPopoverRow {
			q := pop.queryS.Get()
			sel := w.catalog.selectedFilter.Get()
			_ = w.catalog.activeConfigRev.Get()
			_ = w.catalog.homeMediaMode.Get()
			_ = w.catalog.homeMediaBusy.Get()
			_ = w.catalog.configs.Get()
			stats := a.effectiveHomeToolbarFilterStats(cfg)
			return buildRows(stats, q, sel)
		}, slices.Equal)
		var listEl *ui.ListElement[homeGroupPopoverRow, string]
		stepHighlight := func(delta int) {
			rows := rowsMemo.Peek()
			if len(rows) == 0 {
				highlightKey.Set("")
				return
			}
			curKey := highlightKey.Peek()
			idx := slices.IndexFunc(rows, func(r homeGroupPopoverRow) bool { return r.rowKey == curKey })
			var next int
			if idx < 0 {
				if delta > 0 {
					next = 0
				} else {
					next = len(rows) - 1
				}
			} else {
				next = (idx + delta + len(rows)) % len(rows)
			}
			highlightKey.Set(rows[next].rowKey)
			if listEl != nil && listEl.Valid() {
				listEl.ScrollTo(next, 0)
			}
		}
		panel.Children(func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
				ui.Column().Style(s.Grow(1), s.MinWidth(0)).Children(func() {
					label := tr("搜索分类")
					search := field.SearchBar(pop.queryS, field.SearchBarProps{
						Placeholder: label,
						Variant:     field.InputFilled,
						Size:        theme.Small,
					})
					search.Key("home-group-search").Label(label).AutoFocus()
					search.OnKey(func(ev ui.KeyEvent) bool {
						if ev.Mods != 0 {
							return false
						}
						switch ev.Key {
						case ui.KeyDown:
							stepHighlight(1)
							return true
						case ui.KeyUp:
							stepHighlight(-1)
							return true
						default:
							return false
						}
					})
					search.OnSubmit(func() {
						rows := rowsMemo.Peek()
						if curKey := highlightKey.Peek(); curKey != "" {
							if idx := slices.IndexFunc(rows, func(r homeGroupPopoverRow) bool { return r.rowKey == curKey }); idx >= 0 {
								selectFilter(rows[idx].value)
								return
							}
						}
						if len(rows) > 0 {
							selectFilter(rows[0].value)
						}
					})
				})
				if !a.isVODOrSeriesMode(cfg) {
					edit := action.Button(tr("编辑分类"), action.ButtonProps{
						Variant: action.Filled,
						Size:    theme.Small,
					})
					edit.Style(s.NoShrink(true)).OnClick(func() {
						pop.openS.Set(false)
						pop.queryS.Set("")
						a.openCategoryManageModal(cfg)
					})
				}
			})
			layout.Divider(layout.DividerProps{})
			listEl = ui.List(rowsMemo, func(item homeGroupPopoverRow) string { return item.rowKey }, func(item homeGroupPopoverRow, row ui.ListRow) {
				row.Element().OnClick(func() { selectFilter(item.value) })
				cell := ui.Row().Style(
					s.Width(s.Fill), s.Height(32), s.Padding(0, 10),
					s.Align(s.Center), s.Justify(s.Start), s.Gap(8), s.Cursor(s.CursorPointer),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						highlighted := highlightKey.Get() == item.rowKey
						attrs := []s.Attr{s.Radius(tk.BorderRadius)}
						switch {
						case highlighted && item.active:
							attrs = append(attrs, s.Background(tk.Fill))
						case highlighted:
							attrs = append(attrs, s.Background(tk.FillTertiary))
						case item.active:
							attrs = append(attrs, s.Background(tk.FillSecondary))
						default:
							attrs = append(attrs,
								s.Hover(s.Background(tk.FillQuaternary)),
								s.Pressed(s.Background(tk.Fill)),
							)
						}
						return s.Of(attrs...)
					}),
				)
				cell.Children(func() {
					ui.Box().Style(s.Width(14), s.Height(14), s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true)).Children(func() {
						if item.active {
							ui.Icon(lucide.Check()).Style(s.FontSize(13), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.Primary }))
						}
					})
					weight := s.Weight(400)
					if item.active {
						weight = 500
					}
					ui.Text(item.rowLabel).Style(
						s.FontSize(13), s.FontWeight(weight),
						mainTextColor(func(tk *theme.Tokens) s.Color { return tk.Text }),
						s.Grow(1), s.MinWidth(0), s.SingleLine(true),
					)
					ui.Text(item.count).Style(
						s.FontSize(11), s.Font("monospace"),
						mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextDescription }),
						s.NoShrink(true), s.SingleLine(true),
					)
				})
			}).RowHeight(32).
				RowLabel(func(item homeGroupPopoverRow) string { return tr("分类：") + item.rowLabel })
			listEl.Element.KeepFocus()
			listEl.Key("home-group-list").Label(tr("频道分类筛选")).
				Style(s.Width(s.Fill), s.MaxHeight(300), s.Gap(2)).
				Hidden(func() bool { return len(rowsMemo.Get()) == 0 })
			ui.Show(func() bool { return len(rowsMemo.Get()) == 0 }, func() {
				ui.Column().Style(s.Width(s.Fill), s.Padding(20, 8), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
					ui.Text(tr("无匹配分类")).Style(s.FontSize(12), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextDescription }))
				})
			})
		})
	})
}

func (a *app) renderPreviewRefreshMenuItems(w *windowSignals, shell *mainShell, tr func(string) string, m *ui.Menu) {
	// The Home and Favorites toolbars share this menu; each tab refreshes its
	// own listed channels, never the other tab's hidden catalog.
	favorites := a.activeTab == "favorites"
	m.Item(tr("刷新全部预览图")).OnClick(func() {
		if favorites {
			a.refreshAllPreviewsForFavorites()
		} else {
			a.refreshAllPreviewsForActive()
		}
		a.publishUI(changeCatalog | changeCatalogCards)
	})
	m.Item(tr("刷新无预览频道")).OnClick(func() {
		if favorites {
			a.refreshMissingPreviewsForFavorites()
		} else {
			a.refreshMissingPreviewsForActive()
		}
		a.publishUI(changeCatalog | changeCatalogCards)
	})
	if a.previewPaused {
		m.Item(tr("恢复获取预览图")).OnClick(func() {
			a.resumeFetchingPreviews()
			w.catalog.previewPaused.Set(false)
			a.publishUI(changeCatalog | changeCatalogCards)
		})
	} else {
		m.Item(tr("停止获取预览图")).OnClick(func() {
			a.stopFetchingPreviews()
			w.catalog.previewPaused.Set(true)
			a.publishUI(changeCatalog | changeCatalogCards)
		})
	}
}

const favGroupUngroupedFilter = "\x00ungrouped"

type favGroupOption struct {
	value string // "" = all, favGroupUngroupedFilter = ungrouped, else group name
	label string
	count int
}

func favoriteGroupBucket(ch model.Channel) string {
	if ch == nil {
		return favGroupUngroupedFilter
	}
	g := strings.TrimSpace(ch[model.KeyGroupTitle])
	if g == "" || g == model.DefaultUncategorizedGroup {
		return favGroupUngroupedFilter
	}
	return g
}

func (a *app) favoriteGroupOptions() ([]favGroupOption, bool) {
	total := len(a.favorites)
	counts := make(map[string]int)
	var order []string
	ungrouped := 0
	for _, fav := range a.favorites {
		bucket := favoriteGroupBucket(fav.Channel)
		if bucket == favGroupUngroupedFilter {
			ungrouped++
			continue
		}
		if _, seen := counts[bucket]; !seen {
			order = append(order, bucket)
		}
		counts[bucket]++
	}
	opts := make([]favGroupOption, 0, len(order)+2)
	opts = append(opts, favGroupOption{value: "", label: "全部分组", count: total})
	for _, g := range order {
		opts = append(opts, favGroupOption{value: g, label: g, count: counts[g]})
	}
	if ungrouped > 0 {
		opts = append(opts, favGroupOption{value: favGroupUngroupedFilter, label: "未分组", count: ungrouped})
	}
	activeValid := a.favGroupFilter == ""
	if !activeValid {
		for _, opt := range opts[1:] {
			if opt.value == a.favGroupFilter {
				activeValid = true
				break
			}
		}
	}
	return opts, activeValid
}

type favGroupPopoverRow struct {
	opt      favGroupOption
	rowLabel string
	rowKey   string
}

func filterFavoriteGroupRows(opts []favGroupOption, query, allLabel, ungroupedLabel string) []favGroupPopoverRow {
	q := strings.ToLower(strings.TrimSpace(query))
	matches := make([]favGroupPopoverRow, 0, len(opts))
	for _, opt := range opts {
		rowLabel := opt.label
		rowKey := "fav-grp-user-" + opt.value
		switch opt.value {
		case "":
			rowLabel = allLabel
			rowKey = "fav-grp-builtin-all"
		case favGroupUngroupedFilter:
			rowLabel = ungroupedLabel
			rowKey = "fav-grp-builtin-ungrouped"
		}
		if q != "" && !strings.Contains(strings.ToLower(rowLabel), q) {
			continue
		}
		matches = append(matches, favGroupPopoverRow{
			opt:      opt,
			rowLabel: rowLabel,
			rowKey:   rowKey,
		})
	}
	return matches
}

func (a *app) renderFavoritesGroupPopover(w *windowSignals, shell *mainShell, tr func(string) string) {
	pop := favGroupPopover()
	allLabel := tr("全部分组")
	ungroupedLabel := tr("未分组")
	// The trigger label follows the favorites projection, so adding, removing,
	// or regrouping a favorite updates the button in place.
	curLabel := func() string {
		_ = w.catalog.favorites.Get()
		switch f := w.catalog.favGroupFilter.Get(); f {
		case "":
			return allLabel
		case favGroupUngroupedFilter:
			return ungroupedLabel
		default:
			return f
		}
	}

	btn := action.StyleButton(ui.ButtonBase(), "", action.ButtonProps{
		Variant: action.Filled,
		Size:    theme.Small,
	})
	btn.Key("fav-group-menu").Style(s.PaddingX(9), s.Gap(5), s.MaxWidth(136), s.NoShrink(true), s.Cursor(s.CursorPointer))
	btn.Label(tr("收藏分组筛选")).Tooltip(tr("切换收藏分组"))
	btn.Children(func() {
		ui.Icon(lucide.Filter()).Style(s.FontSize(13), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextHeading }), s.NoShrink(true)).Hidden(func() bool {
			return !a.isNarrowContentBar(w)
		})
		ui.Text(curLabel).Style(s.FontWeight(500), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextHeading }), s.SingleLine(true), s.MinWidth(0), s.Shrink(1)).
			Hidden(func() bool { return a.isNarrowContentBar(w) })
		ui.Icon(lucide.ChevronDown()).Style(s.FontSize(12), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextSecondary }), s.NoShrink(true)).Hidden(func() bool {
			return a.isNarrowContentBar(w)
		})
	})
	btn.OnClick(func() {
		pop.openS.Set(!pop.openS.Peek())
		if pop.openS.Peek() {
			pop.queryS.Set("")
		}
	})

	type favGroupListRow struct {
		favGroupPopoverRow
		countText string
		active    bool
	}

	ui.PopoverBase(btn, pop.openS, func(panel ui.Element) {
		panel.Style(s.Width(256), s.Margin(6, 0, 0, 0), s.Padding(10), s.Gap(8),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.Radius(tk.BorderRadiusLG), s.Background(tk.BgElevated))
			}))
		theme.Elevate(panel, theme.BoxShadowSecondary)
		selectGroup := func(value string) {
			a.favGroupFilter = value
			a.favSelectedID = ""
			pop.openS.Set(false)
			pop.queryS.Set("")
			a.publishUI(changeCatalog | changeCatalogCards)
		}
		highlightKey := ui.NewSignal("")
		ui.Watch(pop.queryS.Get, func(string, string) {
			highlightKey.Set("")
		})
		rowsMemo := ui.NewMemoFunc(func() []favGroupListRow {
			q := pop.queryS.Get()
			curFilter := w.catalog.favGroupFilter.Get()
			_ = w.catalog.favorites.Get()
			opts, activeValid := a.favoriteGroupOptions()
			if !activeValid {
				a.favGroupFilter = ""
				curFilter = ""
			}
			matches := filterFavoriteGroupRows(opts, q, allLabel, ungroupedLabel)
			rows := make([]favGroupListRow, len(matches))
			for i, m := range matches {
				rows[i] = favGroupListRow{
					favGroupPopoverRow: m,
					countText:          strconv.Itoa(m.opt.count),
					active:             curFilter == m.opt.value,
				}
			}
			return rows
		}, slices.Equal)
		var listEl *ui.ListElement[favGroupListRow, string]
		stepHighlight := func(delta int) {
			rows := rowsMemo.Peek()
			if len(rows) == 0 {
				highlightKey.Set("")
				return
			}
			curKey := highlightKey.Peek()
			idx := slices.IndexFunc(rows, func(r favGroupListRow) bool { return r.rowKey == curKey })
			var next int
			if idx < 0 {
				if delta > 0 {
					next = 0
				} else {
					next = len(rows) - 1
				}
			} else {
				next = (idx + delta + len(rows)) % len(rows)
			}
			highlightKey.Set(rows[next].rowKey)
			if listEl != nil && listEl.Valid() {
				listEl.ScrollTo(next, 0)
			}
		}
		submitSelection := func() bool {
			rows := rowsMemo.Peek()
			if curKey := highlightKey.Peek(); curKey != "" {
				if idx := slices.IndexFunc(rows, func(r favGroupListRow) bool { return r.rowKey == curKey }); idx >= 0 {
					selectGroup(rows[idx].opt.value)
					return true
				}
			}
			if len(rows) == 1 {
				selectGroup(rows[0].opt.value)
				return true
			}
			return false
		}
		showSearch := func() bool {
			_ = w.catalog.favorites.Get()
			opts, _ := a.favoriteGroupOptions()
			return len(opts) > 6
		}
		panel.Key("fav-group-panel").TabStop(false)
		if initOpts, _ := a.favoriteGroupOptions(); len(initOpts) <= 6 {
			panel.AutoFocus()
		}
		ui.Watch(showSearch, func(cur, prev bool) {
			if prev && !cur && panel.Valid() {
				panel.Focus()
			}
		})
		panel.OnKey(func(ev ui.KeyEvent) bool {
			if ev.Mods != 0 {
				return false
			}
			switch ev.Key {
			case ui.KeyDown:
				stepHighlight(1)
				return true
			case ui.KeyUp:
				stepHighlight(-1)
				return true
			case ui.KeyEnter:
				if ev.Repeat {
					return true
				}
				return submitSelection()
			default:
				return false
			}
		})
		panel.Children(func() {
			ui.Show(showSearch, func() {
				label := tr("搜索分组")
				search := field.SearchBar(pop.queryS, field.SearchBarProps{
					Placeholder: label,
					Variant:     field.InputFilled,
					Size:        theme.Small,
				})
				search.Key("fav-group-search").Label(label).AutoFocus()
				search.OnKey(func(ev ui.KeyEvent) bool {
					if ev.Mods != 0 {
						return false
					}
					switch ev.Key {
					case ui.KeyDown:
						stepHighlight(1)
						return true
					case ui.KeyUp:
						stepHighlight(-1)
						return true
					default:
						return false
					}
				})
				search.OnSubmit(func() {
					submitSelection()
				})
				layout.Divider(layout.DividerProps{})
			})
			listEl = ui.List(rowsMemo, func(item favGroupListRow) string { return item.rowKey }, func(item favGroupListRow, row ui.ListRow) {
				row.Element().OnClick(func() { selectGroup(item.opt.value) })
				cell := ui.Row().Style(
					s.Width(s.Fill), s.Height(32), s.Padding(0, 10),
					s.Align(s.Center), s.Justify(s.Start), s.Gap(8), s.Cursor(s.CursorPointer),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						highlighted := highlightKey.Get() == item.rowKey
						attrs := []s.Attr{s.Radius(tk.BorderRadius)}
						switch {
						case highlighted && item.active:
							attrs = append(attrs, s.Background(tk.Fill))
						case highlighted:
							attrs = append(attrs, s.Background(tk.FillTertiary))
						case item.active:
							attrs = append(attrs, s.Background(tk.FillSecondary))
						default:
							attrs = append(attrs,
								s.Hover(s.Background(tk.FillQuaternary)),
								s.Pressed(s.Background(tk.Fill)),
							)
						}
						return s.Of(attrs...)
					}),
				)
				cell.Children(func() {
					ui.Box().Style(s.Width(14), s.Height(14), s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true)).Children(func() {
						if item.active {
							ui.Icon(lucide.Check()).Style(s.FontSize(13), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.Primary }))
						}
					})
					weight := s.Weight(400)
					if item.active {
						weight = 500
					}
					ui.Text(item.rowLabel).Style(
						s.FontSize(13), s.FontWeight(weight),
						mainTextColor(func(tk *theme.Tokens) s.Color { return tk.Text }),
						s.Grow(1), s.MinWidth(0), s.SingleLine(true),
					)
					ui.Text(item.countText).Style(
						s.FontSize(11), s.Font("monospace"),
						mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextDescription }),
						s.NoShrink(true), s.SingleLine(true),
					)
				})
			}).RowHeight(32).
				RowLabel(func(item favGroupListRow) string { return tr("分组：") + item.rowLabel })
			listEl.Element.KeepFocus()
			listEl.Key("fav-group-list").Label(tr("收藏分组筛选")).
				Style(s.Width(s.Fill), s.MaxHeight(300), s.Gap(2)).
				Hidden(func() bool { return len(rowsMemo.Get()) == 0 })
			ui.Show(func() bool { return len(rowsMemo.Get()) == 0 }, func() {
				ui.Column().Style(s.Width(s.Fill), s.Padding(20, 8), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
					ui.Text(tr("无匹配分组")).Style(s.FontSize(12), mainTextColor(func(tk *theme.Tokens) s.Color { return tk.TextDescription }))
				})
			})
		})
	})
}

func (a *app) renderFavoritesToolbar(w *windowSignals, shell *mainShell, tr func(string) string) {
	// The guard follows the window's favorites projection so the popover appears
	// and disappears with the first and last favorite without a tab remount.
	ui.Show(func() bool { return len(w.catalog.favorites.Get()) > 0 }, func() {
		a.renderFavoritesGroupPopover(w, shell, tr)
	})
	ui.Toolbar(func() {
		a.renderToolbarButton(w, lucide.RefreshCw(), "fav-sync", tr("同步收藏"), tr("刷新收藏列表"), "", nil, a.refreshFavoritesAsync)
		a.renderToolbarButton(w, lucide.Share(), "fav-share", tr("导出收藏"), tr("导出收藏为 M3U"), "", nil, a.exportFavoritesM3UAsync)
		batchLabel := func() string {
			if w.catalog.batchSelectMode.Get() {
				return tr("退出批量选择")
			}
			return tr("批量选择频道")
		}
		a.renderToolbarToggleButton(w, lucide.ListChecks(), "fav-batch-toggle", batchLabel, batchLabel,
			"", func() bool { return w.catalog.batchSelectMode.Get() },
			func() bool { return len(w.catalog.favorites.Get()) == 0 && !w.catalog.batchSelectMode.Get() },
			func() {
				a.setBatchSelectMode(w, !a.batchSelectMode)
				if a.batchSelectMode {
					ui.Flush()
					if shell.headerEl.Valid() {
						shell.headerEl.Focus()
					}
				}
			})
		styleBtn := lobeStyledActionIcon(lucide.LayoutGrid(), action.ActionIconProps{
			Variant:   action.ActionIconBorderless,
			BlockSize: 28,
			GlyphSize: 15,
			Title:     tr("列表样式"),
		}, nil)
		styleBtn.Key("fav-style-menu").Label(tr("列表样式"))
		styleBtn.Menu(func(m *ui.Menu) {
			a.appendListStyleMenuItems(m, tr)
		})
		moreBtn := lobeStyledActionIcon(lucide.Ellipsis(), action.ActionIconProps{
			Variant:   action.ActionIconBorderless,
			BlockSize: 28,
			GlyphSize: 15,
			Title:     tr("更多操作"),
		}, nil)
		moreBtn.Key("fav-more-menu").Label(tr("更多操作"))
		moreBtn.Menu(func(m *ui.Menu) {
			a.renderPreviewRefreshMenuItems(w, shell, tr, m)
		})
	}).Label(tr("收藏操作")).Style(s.Shrink(1))

	a.renderToolbarSearch(w, shell, w.catalog.favSearchQuery, "fav-search-field", tr("搜索"), tr("搜索收藏"), 150, func(query string) {
		a.favSearchQuery = query
		a.publishUI(changeCatalog)
	})
}

func (a *app) renderConfigsToolbar(w *windowSignals, shell *mainShell, tr func(string) string) {
	if w.catalog.configsEditMode.Get() {
		if a.configsEditSelected == nil {
			a.configsEditSelected = make(map[string]bool)
		}
		// The selection lives on the app model. Every checkbox, row, select-all
		// or shortcut publishes changeCatalogCards, and these bindings read that
		// revision, so the labels, counts and disabled states follow the
		// selection in place instead of freezing the mount-time count.
		selection := func() (visibleIDs, selectedVisible []string) {
			_ = w.catalog.cardsRev.Get()
			visibleIDs = a.configsPageProjection().ids
			for _, id := range visibleIDs {
				if a.configsEditSelected[id] {
					selectedVisible = append(selectedVisible, id)
				}
			}
			return visibleIDs, selectedVisible
		}
		ui.Toolbar(func() {
			selLbl := func() string {
				visibleIDs, selectedVisible := selection()
				if len(visibleIDs) > 0 && len(selectedVisible) == len(visibleIDs) {
					return tr("取消全选")
				}
				return tr("全选")
			}
			lobeButton(selLbl, action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}, func() bool { visibleIDs, _ := selection(); return len(visibleIDs) == 0 }).Key("cfg-edit-sel-all").OnClick(func() {
				visibleIDs, selectedVisible := selection()
				if len(visibleIDs) > 0 && len(selectedVisible) == len(visibleIDs) {
					for _, id := range visibleIDs {
						delete(a.configsEditSelected, id)
					}
				} else {
					for _, id := range visibleIDs {
						a.configsEditSelected[id] = true
					}
				}
				a.publishUI(changeCatalogCards)
			})
			delLbl := func() string {
				_, selectedVisible := selection()
				if n := len(selectedVisible); n > 0 {
					return fmt.Sprintf(tr("删除所选 (%d)"), n)
				}
				return tr("删除所选")
			}
			lobeButton(delLbl, action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}, func() bool { _, selectedVisible := selection(); return len(selectedVisible) == 0 }).Key("cfg-edit-del-sel").
				Style(theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Error) })).OnClick(func() {
				_, selectedVisible := selection()
				if len(selectedVisible) == 0 {
					return
				}
				a.configsBatchDeleteIDs = slices.Clone(selectedVisible)
				a.configsBatchDeleteTargets = a.captureConfigDeleteTargets(selectedVisible)
				a.configsBatchDeleteOpen = true
				a.publishUI(changeModal)
			})
			action.Button(tr("完成"), action.ButtonProps{
				Variant: action.Primary,
				Size:    theme.Small,
			}).Key("cfg-edit-done").OnClick(func() {
				a.configsEditMode = false
				w.catalog.configsEditMode.Set(false)
				clear(a.configsEditSelected)
				a.publishUI(changeCatalog | changeCatalogCards)
			})
		}).Label(tr("编辑配置操作")).Style(s.Shrink(1))
		ui.Show(func() bool { return !a.isNarrowContentBar(w) }, func() {
			a.renderToolbarSearch(w, shell, w.catalog.cfgSearchQuery, "cfg-search-field", tr("搜索配置"), tr("搜索配置"), 150, func(query string) {
				a.cfgSearchQuery = query
				a.publishUI(changeCatalog)
			})
		})
		return
	}

	ui.Toolbar(func() {
		a.renderToolbarButton(w, lucide.ScanSearch(), "cfg-scan", tr("扫源工具"), tr("扫源工具"), "", nil, a.openScanModal)
		a.renderToolbarButton(w, lucide.RefreshCw(), "cfg-refresh-all", tr("刷新全部配置"), tr("刷新全部可远程刷新的配置"), "",
			func() bool { return shell.busy.Get() != "" }, a.refreshAllConfigsAsync)

		addBtn := action.StyleButton(ui.ButtonBase(), "", action.ButtonProps{
			Variant: action.Primary,
			Size:    theme.Small,
		})
		addBtn.Style(s.Gap(2), s.PaddingX(6), s.Cursor(s.CursorPointer)).Key("cfg-add-menu")
		addBtn.Label(tr("添加配置"))
		mainShortcutTooltip(a, w, addBtn, staticStr(tr("添加配置")), "main.add_config")
		addBtn.Children(func() {
			ui.Icon(lucide.Plus()).Style(s.FontSize(14))
			ui.Icon(lucide.ChevronDown()).Style(s.FontSize(11))
		})
		addBtn.Menu(func(m *ui.Menu) {
			m.Item(tr("订阅配置")).OnClick(func() { a.openAddConfigModal(0) })
			// Match real APTV: selecting 本地配置 opens the native file chooser directly.
			m.Item(tr("本地配置")).OnClick(func() { a.importLocalFileDialogAsync(false) })
			m.Item(tr("空白配置")).OnClick(func() { a.openAddConfigModal(2) })
			m.Item(tr("聚合配置")).OnClick(func() { a.openAddConfigModal(3) })
			m.Item("Xtream Codes").OnClick(func() { a.openAddConfigModal(4) })
			m.Item("Stalker Portal").OnClick(func() { a.openAddConfigModal(5) })
			m.Separator()
			m.Item(tr("粘贴文本导入...")).OnClick(func() { a.openAddConfigModal(1) })
			m.Item(tr("局域网传源...")).OnClick(func() { a.openLANUploadModal() })
		})

		lobeButton(tr("编辑"), action.ButtonProps{
			Variant: action.Filled,
			Size:    theme.Small,
		}, func() bool { return len(w.catalog.configs.Get()) == 0 }).Key("cfg-edit-toggle").OnClick(func() {
			a.configsEditMode = true
			w.catalog.configsEditMode.Set(true)
			clear(a.configsEditSelected)
			a.publishUI(changeCatalog | changeCatalogCards)
			ui.Flush()
			if shell.headerEl.Valid() {
				shell.headerEl.Focus()
			}
		})
	}).Label(tr("配置操作")).Style(s.Shrink(1))
	a.renderToolbarSearch(w, shell, w.catalog.cfgSearchQuery, "cfg-search-field", tr("搜索配置"), tr("搜索配置"), 150, func(query string) {
		a.cfgSearchQuery = query
		a.publishUI(changeCatalog)
	})
}

func (a *app) desktopVideoChannel(path string) (model.Channel, string, bool) {
	return buildDroppedLocalVideoChannel(path, a.settings.language)
}

func (a *app) openDesktopFile(path string, openMainWindow func() *mygo.Window) bool {
	switch classifyDroppedFile(path) {
	case droppedFilePlaylist:
		a.launchIntentHandled.Store(true)
		epoch := a.storeEpoch.Load()
		if a.storeRestorePending.Load() {
			return true
		}
		var winGen uint64
		if openMainWindow != nil {
			openMainWindow()
			winGen = a.currentMainWinGen()
		}
		importDroppedPlaylistForEpoch(a, path, winGen, epoch)
	case droppedFileVideo:
		ch, cleanPath, ok := a.desktopVideoChannel(path)
		if !ok {
			return false
		}
		a.openDesktopVideos([]model.Channel{ch}, []string{cleanPath})
	default:
		return false
	}
	return true
}

func (a *app) openDesktopVideos(playlist []model.Channel, paths []string) {
	a.openDesktopVideosForIntent(playlist, paths, 0)
}

func (a *app) openDesktopVideosForIntent(playlist []model.Channel, paths []string, expectedIntentGen uint64) {
	if len(playlist) == 0 {
		return
	}
	if expectedIntentGen != 0 {
		if a.playbackIntentGen.Load() != expectedIntentGen {
			return
		}
	} else {
		a.noteLaunchIntent()
	}
	a.recordRecentFiles(a.baseContext(), paths, winScopePlayer)
	openDroppedLocalVideo(a, playlist[0], playlist, 0)
}

// MyGo dispatches each file in a native batch in the same main-loop turn. Gather
// that batch before opening the player so Finder and Dock opens keep every video.
func (a *app) desktopOpenFileHandler(openMainWindow func() *mygo.Window, post func(func())) func(string) {
	handle := a.desktopOpenFileIntentHandler(openMainWindow, post)
	return func(path string) {
		handle(path, 0)
	}
}

func (a *app) desktopOpenFileIntentHandler(openMainWindow func() *mygo.Window, post func(func())) func(string, uint64) {
	var pending []model.Channel
	var recent []string
	var batchIntentGen uint64
	return func(path string, intentGen uint64) {
		if classifyDroppedFile(path) != droppedFileVideo {
			a.openDesktopFile(path, openMainWindow)
			return
		}
		ch, clean, ok := a.desktopVideoChannel(path)
		if !ok {
			return
		}
		if intentGen == 0 {
			intentGen = a.nextLaunchIntent()
		}
		// Successive Finder deliveries of one native batch claim consecutive
		// generations. A gap means another playback intent (a second-instance
		// media open, a user channel change, …) intervened, so the earlier
		// files belong to a superseded batch and must not join this playlist.
		if len(pending) > 0 && intentGen != batchIntentGen+1 {
			pending, recent = nil, nil
			batchIntentGen = 0
		}
		batchIntentGen = intentGen
		pending = append(pending, ch)
		recent = append(recent, clean)
		if len(pending) == 1 {
			post(func() {
				playlist, paths, gen := pending, recent, batchIntentGen
				pending, recent, batchIntentGen = nil, nil, 0
				if a.playbackIntentGen.Load() != gen {
					return
				}
				a.openDesktopVideosForIntent(playlist, paths, gen)
			})
		}
	}
}

func isKnownDesktopActionFlag(arg string) bool {
	switch arg {
	case "--quick-play", "--browser", "--split", "--settings":
		return true
	}
	return false
}

// isSkippedDesktopLaunchFlag reports whether arg is a CLI flag that must not
// be treated as a media/playlist file path. Known app flags, double-dash flags,
// macOS LaunchServices "-psn_..." tokens, and unknown single-dash flags are
// skipped, while supported relative filenames starting with '-' (such as
// "-episode.mp4" or "-channels.m3u") are preserved for background probing.
func isSkippedDesktopLaunchFlag(arg string) bool {
	if !strings.HasPrefix(arg, "-") {
		return false
	}
	if arg == "-" || strings.HasPrefix(arg, "--") || strings.HasPrefix(arg, "-psn_") {
		return true
	}
	return classifyDroppedFile(arg) == droppedFileUnknown
}

// MyGo v0.10 runs fileArgs on the UI thread after our launch callbacks. Take
// ownership of file arguments before that replay can stat the same slow mount.
// Keep URL arguments available for MyGo, including its scheme:opaque form.
func takeDesktopLaunchArgs(replay []string) []string {
	args := slices.Clone(replay)
	for i, arg := range args {
		if arg == "" || isKnownDesktopActionFlag(arg) || isSkippedDesktopLaunchFlag(arg) {
			continue
		}
		if desktopURLLinkScheme(arg) != "" {
			continue
		}
		scheme, _, _ := strings.Cut(arg, ":")
		if strings.EqualFold(scheme, "file") || classifyDroppedFile(arg) != droppedFileUnknown {
			replay[i] = ""
		}
	}
	return args
}

// desktopURLLinkScheme reports the lower-case scheme of a supported app deep
// link. url.Parse (and therefore model.ParseDeepLink) accepts `kankan://host…`,
// `kankan:/path…` and the opaque `kankan:action…`, so every launch path that
// decides whether an argument is a link or a file — argv routing, playback
// intent classification and replay de-duplication — must use this one
// classifier instead of looking for "://".
func desktopURLLinkScheme(target string) string {
	scheme, rest, ok := strings.Cut(target, ":")
	if !ok || scheme == "" || rest == "" {
		return ""
	}
	switch strings.ToLower(scheme) {
	case "aptv", "binggantv", "kankan":
		return strings.ToLower(scheme)
	}
	return ""
}

// desktopPlayLinkTarget reports whether target is a play deep link the
// playback handler will accept: a supported network stream URL. A rejected
// play link opens nothing, so it must not claim playback intent or cancel a
// pending local-file probe before handleDeepLink refuses it.
func desktopPlayLinkTarget(target string) bool {
	dl, err := model.ParseDeepLink(target)
	return err == nil && dl.Action == "play" && m3u.IsSupportedStreamURL(dl.URL)
}

// desktopLaunchGOOS and desktopLaunchDriveDirLookup default to the running OS
// and Windows per-drive directory lookup; tests may override them to exercise
// Windows launch routing deterministically on any host OS.
var (
	desktopLaunchGOOS           = runtime.GOOS
	desktopLaunchDriveDirLookup = defaultWindowsDriveDir
)

// isWindowsDriveRelativePath reports whether p is a Windows drive-relative path
// such as "C:clip.mp4" or "d:sub\video.mkv" (single ASCII drive letter + ':'
// not immediately followed by '\' or '/'). Multi-letter URL schemes (http://,
// file://, binggantv://, rtsp://, etc.) and drive-absolute paths (C:\...,
// C:/...) return false.
func isWindowsDriveRelativePath(p string) bool {
	return isWindowsDrivePath(p) && (len(p) == 2 || (p[2] != '\\' && p[2] != '/'))
}

func windowsVolumeName(p string) string {
	if isWindowsDrivePath(p) {
		return p[:2]
	}
	if len(p) >= 2 && (p[0] == '\\' || p[0] == '/') && (p[1] == '\\' || p[1] == '/') {
		rest := p[2:]
		sep1 := strings.IndexAny(rest, `\/`)
		if sep1 <= 0 {
			return ""
		}
		afterHost := rest[sep1+1:]
		sep2 := strings.IndexAny(afterHost, `\/`)
		if sep2 == 0 {
			return ""
		}
		var share string
		if sep2 < 0 {
			share = afterHost
		} else {
			share = afterHost[:sep2]
		}
		if share == "" {
			return ""
		}
		return `\\` + rest[:sep1] + `\` + share
	}
	return ""
}

func isWindowsAbsPath(p string) bool {
	if isWindowsDrivePath(p) {
		return len(p) >= 3 && (p[2] == '\\' || p[2] == '/')
	}
	return len(p) >= 2 && (p[0] == '\\' || p[0] == '/') && (p[1] == '\\' || p[1] == '/')
}

func cleanWindowsPath(p string) string {
	vol := windowsVolumeName(p)
	rest := strings.ReplaceAll(p[len(vol):], `\`, "/")
	rooted := strings.HasPrefix(rest, "/")
	parts := strings.Split(rest, "/")
	out := make([]string, 0, len(parts))
	for _, seg := range parts {
		switch seg {
		case "", ".":
			continue
		case "..":
			if len(out) > 0 && out[len(out)-1] != ".." {
				out = out[:len(out)-1]
			} else if !rooted {
				out = append(out, "..")
			}
		default:
			out = append(out, seg)
		}
	}
	if rooted {
		return vol + `\` + strings.Join(out, `\`)
	}
	if len(out) == 0 {
		if isWindowsDrivePath(vol) {
			return vol + "."
		}
		return vol
	}
	return vol + strings.Join(out, `\`)
}

// defaultWindowsDriveDir looks up the current working directory for a Windows
// drive such as "D:". On Windows it checks the per-drive "=D:" environment
// variable and falls back to filepath.Abs("D:."), which queries Win32
// GetFullPathNameW.
func defaultWindowsDriveDir(drive string) string {
	if runtime.GOOS != "windows" || !isWindowsDrivePath(drive) {
		return ""
	}
	d := strings.ToUpper(drive[:2])
	if dir := strings.TrimSpace(os.Getenv("=" + d)); dir != "" {
		return dir
	}
	if abs, err := filepath.Abs(d + "."); err == nil && isWindowsAbsPath(abs) {
		return abs
	}
	return ""
}

// resolveWindowsDriveRelativePath resolves a Windows drive-relative path
// ("C:clip.mp4", "d:sub\clip.mp4") against workingDir (when on the same drive)
// or lookupDriveDir (when on another drive, falling back to the drive root).
func resolveWindowsDriveRelativePath(p, workingDir string, lookupDriveDir func(string) string) (string, bool) {
	if !isWindowsDriveRelativePath(p) {
		return "", false
	}
	drive := strings.ToUpper(p[:2])
	rel := p[2:]
	base := ""
	if strings.EqualFold(windowsVolumeName(workingDir), drive) && isWindowsAbsPath(workingDir) {
		base = workingDir
	} else if lookupDriveDir != nil {
		if dir := strings.TrimSpace(lookupDriveDir(drive)); dir != "" && strings.EqualFold(windowsVolumeName(dir), drive) && isWindowsAbsPath(dir) {
			base = dir
		}
	}
	if base == "" {
		base = drive + `\`
	}
	if rel == "" {
		return cleanWindowsPath(base), true
	}
	return cleanWindowsPath(base + `\` + rel), true
}

// resolveWindowsDriveRelativeLaunchArgs rewrites Windows drive-relative CLI
// arguments in place using the launching process's workingDir and per-drive
// current directories. Calling this before mygo.App.RequestSingleInstanceLock
// ensures a second instance forwards already-resolved paths to the running
// instance, which cannot observe the sender's per-drive "=D:" directories.
func resolveWindowsDriveRelativeLaunchArgs(goos string, args []string, workingDir string, lookupDriveDir func(string) string) {
	if goos != "windows" || len(args) == 0 {
		return
	}
	for i, arg := range args {
		if arg == "" || isKnownDesktopActionFlag(arg) || isSkippedDesktopLaunchFlag(arg) {
			continue
		}
		if desktopURLLinkScheme(arg) != "" || strings.Contains(arg, "://") {
			continue
		}
		if resolved, ok := resolveWindowsDriveRelativePath(arg, workingDir, lookupDriveDir); ok {
			args[i] = resolved
		}
	}
}

func desktopLaunchTargets(args []string, workingDir string) []string {
	return desktopLaunchTargetsForOS(desktopLaunchGOOS, args, workingDir, desktopLaunchDriveDirLookup)
}

func desktopLaunchTargetsForOS(goos string, args []string, workingDir string, lookupDriveDir func(string) string) (targets []string) {
	for _, arg := range args {
		if isKnownDesktopActionFlag(arg) {
			targets = append(targets, arg)
			continue
		}
		if arg == "" || isSkippedDesktopLaunchFlag(arg) {
			continue
		}
		if desktopURLLinkScheme(arg) != "" {
			targets = append(targets, arg)
			continue
		}
		path := arg
		if localPath, ok := fileURLToLocalPathForOS(arg, goos); ok {
			path = localPath
		} else if strings.Contains(arg, "://") {
			continue
		}
		if goos == "windows" {
			switch {
			case isWindowsDriveRelativePath(path):
				path, _ = resolveWindowsDriveRelativePath(path, workingDir, lookupDriveDir)
			case isWindowsAbsPath(path):
				path = cleanWindowsPath(path)
			case len(path) > 0 && (path[0] == '\\' || path[0] == '/'):
				// A single leading separator is rooted on the sender's volume.
				path = cleanWindowsPath(windowsVolumeName(workingDir) + path)
			default:
				if workingDir != "" {
					path = cleanWindowsPath(workingDir + `\` + path)
				} else {
					path = cleanWindowsPath(path)
				}
			}
		} else {
			if !filepath.IsAbs(path) {
				path = filepath.Join(workingDir, path)
			}
			path = filepath.Clean(path)
		}
		switch classifyDroppedFile(path) {
		case droppedFileVideo, droppedFilePlaylist:
			targets = append(targets, path)
		}
	}
	return
}

// desktopLaunchFileStat is the os.Stat hook used by handleDesktopLaunchArgsForIntent
// so tests can deterministically block or inspect background launch file probes.
var desktopLaunchFileStat = os.Stat

// desktopLaunchTargetsHaveMedia reports whether any target is an explicit media
// playback choice: a local video file or an accepted play deep link. Playlist
// files go through the import path, and other deep links (add, remote, blank,
// …) and malformed links choose no playback media either, so they must not bump
// the playback intent or cancel a pending video file probe — the same rule
// onOpenURL and onOpenFile apply.
func desktopLaunchTargetsHaveMedia(targets []string) bool {
	for _, target := range targets {
		if isKnownDesktopActionFlag(target) {
			continue
		}
		if desktopURLLinkScheme(target) != "" {
			if desktopPlayLinkTarget(target) {
				return true
			}
			continue
		}
		if classifyDroppedFile(target) == droppedFileVideo {
			return true
		}
	}
	return false
}

func (a *app) handleDesktopLaunchArgs(args []string, workingDir string, openMainWindow func() *mygo.Window, reserveEchoes ...func([]string)) []string {
	return a.handleDesktopLaunchArgsForIntent(args, workingDir, openMainWindow, 0, reserveEchoes...)
}

func (a *app) handleDesktopLaunchArgsForIntent(args []string, workingDir string, openMainWindow func() *mygo.Window, intentGen uint64, reserveEchoes ...func([]string)) []string {
	return a.handleDesktopLaunchArgsForIntentWithOS(desktopLaunchGOOS, args, workingDir, desktopLaunchDriveDirLookup, openMainWindow, intentGen, reserveEchoes...)
}

func (a *app) handleDesktopLaunchArgsForIntentWithOS(goos string, args []string, workingDir string, lookupDriveDir func(string) string, openMainWindow func() *mygo.Window, intentGen uint64, reserveEchoes ...func([]string)) []string {
	targets := desktopLaunchTargetsForOS(goos, args, workingDir, lookupDriveDir)
	for _, reserve := range reserveEchoes {
		reserve(targets)
	}
	if len(targets) == 0 {
		if openMainWindow != nil {
			openMainWindow()
		}
		return nil
	}
	hasMedia := desktopLaunchTargetsHaveMedia(targets)
	staleMedia := false
	if hasMedia {
		if intentGen != 0 {
			staleMedia = a.playbackIntentGen.Load() != intentGen
		} else {
			intentGen = a.nextLaunchIntent()
		}
	} else {
		a.launchIntentHandled.Store(true)
	}
	// Flags, non-play deep links, and playlist imports choose no playback media.
	// A superseded batch still routes all of them because a newer playback
	// request replaces only the media choice, not independent actions or imports
	// delivered alongside it.
	var playlistPaths []string
	var videoPaths []string
	playLinkStarted := false
	for _, target := range targets {
		switch target {
		case "--quick-play":
			a.openQuickPlayWindow()
		case "--browser":
			a.openBrowserWindow()
		case "--split":
			a.openSplitWindow()
		case "--settings":
			a.openSettingsWindow()
		default:
			if desktopURLLinkScheme(target) != "" {
				if desktopPlayLinkTarget(target) {
					if staleMedia {
						continue
					}
					playLinkStarted = true
				}
				a.handleDeepLink(target)
			} else if classifyDroppedFile(target) == droppedFilePlaylist {
				playlistPaths = append(playlistPaths, target)
			} else if !staleMedia {
				videoPaths = append(videoPaths, target)
			}
		}
	}
	if len(playlistPaths) == 0 && len(videoPaths) == 0 {
		return targets
	}
	statFn := desktopLaunchFileStat
	if statFn == nil {
		statFn = os.Stat
	}
	fallbackToMain := openMainWindow != nil && len(playlistPaths)+len(videoPaths) == len(targets)
	pendingFileProbes := 0
	if len(playlistPaths) > 0 {
		pendingFileProbes++
	}
	if len(videoPaths) > 0 {
		pendingFileProbes++
	}
	anyAccepted := false
	finishFileProbe := func(acceptedCount int) {
		if acceptedCount > 0 {
			anyAccepted = true
		}
		pendingFileProbes--
		if pendingFileProbes == 0 && !anyAccepted && fallbackToMain {
			openMainWindow()
		}
	}

	// Keep mixed-batch playlist and video probes independent so a slow or
	// unresponsive playlist share never blocks a ready video from opening. If
	// this batch already opened playback or a newer playback intent superseded
	// this mixed batch, still import accepted playlists without raising Main
	// over the player and suppress the all-rejected Main fallback.
	videoOpened := false

	// Probe playlist files independently of playbackIntentGen and launchFileCancel
	// so importing a playlist never cancels an in-flight video probe and survives
	// if a video request in the same batch is superseded.
	if len(playlistPaths) > 0 {
		playlistCtx := a.baseContext()
		playlistWork := func() {
			var accepted []string
			for _, path := range playlistPaths {
				if playlistCtx.Err() != nil {
					return
				}
				if info, err := statFn(path); err == nil && info.Mode().IsRegular() {
					accepted = append(accepted, path)
				}
			}
			if playlistCtx.Err() != nil {
				return
			}
			a.dispatch(func() {
				if playlistCtx.Err() != nil || a.isShuttingDown() {
					return
				}
				superseded := hasMedia && a.playbackIntentGen.Load() != intentGen
				if !superseded {
					finishFileProbe(len(accepted))
				}
				playlistMainWindow := openMainWindow
				if videoOpened || playLinkStarted || superseded {
					playlistMainWindow = nil
				}
				for _, path := range accepted {
					a.openDesktopFile(path, playlistMainWindow)
				}
			})
		}
		if a.hasDispatcher() {
			runFileMetadata(playlistCtx, playlistWork)
		} else {
			playlistWork() // Headless callers have no UI event loop.
		}
	}

	if len(videoPaths) > 0 {
		if hasMedia {
			// A play deep link in this batch bumped the intent while the loop above
			// called handleDeepLink. This runs synchronously on the UI thread, so only
			// this batch's own link can have moved it: adopt the current generation so
			// the batch's video probe is not dropped as superseded by its own URL.
			intentGen = a.playbackIntentGen.Load()
		}
		ctx, cancel := context.WithCancel(a.baseContext())
		a.setLaunchFileCancel(intentGen, cancel)
		videoWork := func() {
			var accepted []string
			for _, path := range videoPaths {
				if ctx.Err() != nil {
					return
				}
				if info, err := statFn(path); err == nil && info.Mode().IsRegular() {
					accepted = append(accepted, path)
				}
			}
			if ctx.Err() != nil {
				return
			}
			a.dispatch(func() {
				// A newer launch or user playback action cancels this generation,
				// even if the worker had already queued its result.
				if ctx.Err() != nil || a.isShuttingDown() || a.playbackIntentGen.Load() != intentGen {
					a.clearLaunchFileCancel(intentGen, cancel)
					return
				}
				a.clearLaunchFileCancel(intentGen, cancel)
				finishFileProbe(len(accepted))
				if len(accepted) == 0 {
					return
				}
				videoOpened = true
				a.routeDesktopLaunchFilesForIntent(accepted, openMainWindow, intentGen)
			})
		}
		if a.hasDispatcher() {
			runFileMetadata(ctx, videoWork)
		} else {
			videoWork() // Headless callers have no UI event loop.
		}
	}
	return targets
}

func (a *app) routeDesktopLaunchFilesForIntent(paths []string, openMainWindow func() *mygo.Window, intentGen uint64) {
	var videos []model.Channel
	var recentVideos []string
	for _, path := range paths {
		if classifyDroppedFile(path) == droppedFilePlaylist {
			a.openDesktopFile(path, openMainWindow)
		} else if ch, clean, ok := a.desktopVideoChannel(path); ok {
			videos = append(videos, ch)
			recentVideos = append(recentVideos, clean)
		}
	}
	a.openDesktopVideosForIntent(videos, recentVideos, intentGen)
}

// launchEchoFileTargetForOS normalizes a local file path for launch-echo deduplication.
// On Windows, drive/path casing can differ between os.Args and MyGo's OnOpenFile replay,
// so file echoes compare case-insensitively after cleaning.
func launchEchoFileTargetForOS(path, goos string) string {
	if goos == "windows" {
		return strings.ToLower(cleanWindowsPath(path))
	}
	return filepath.Clean(path)
}

// launchEchoKey names one recognized launch argument. MyGo replays packaged launches through
// OnOpenURL and OnOpenFile, so an echo is matched by kind as well as value: a file path that
// equals a URL string must never consume the other's echo.
type launchEchoKey struct {
	kind, target string
}

// launchEchoKeyForOS classifies an argument that handleDesktopLaunchArgs handed to the app. Flags
// return the zero key: MyGo never replays them through OnOpenURL or OnOpenFile, so they need no
// echo. A deep link is a "url" echo, anything else a "file" echo, which keeps a file whose name
// happens to look like a link from consuming the link's echo.
func launchEchoKeyForOS(target, goos string) launchEchoKey {
	if target == "" || isKnownDesktopActionFlag(target) || isSkippedDesktopLaunchFlag(target) {
		return launchEchoKey{}
	}
	if desktopURLLinkScheme(target) != "" {
		return launchEchoKey{kind: "url", target: target}
	}
	return launchEchoKey{kind: "file", target: launchEchoFileTargetForOS(target, goos)}
}

type launchEchoes map[launchEchoKey]int

func (echoes launchEchoes) consume(key launchEchoKey) bool {
	switch echoes[key] {
	case 0:
		return false
	case 1:
		delete(echoes, key)
	default:
		echoes[key]--
	}
	return true
}

func addLaunchEchoesForOS(dst *launchEchoes, opened []string, goos string, afterReplay func(func())) {
	if len(opened) == 0 {
		return
	}
	if *dst == nil {
		*dst = make(launchEchoes)
	}
	added := 0
	for _, target := range opened {
		if key := launchEchoKeyForOS(target, goos); key.kind != "" {
			(*dst)[key]++
			added++
		}
	}
	if added != 0 && afterReplay != nil {
		echoes := *dst
		afterReplay(func() { clear(echoes) })
	}
}

// desktopLaunchCoordinator buffers OS file/URL/second-instance/activate events
// that arrive before MyGo's WhenReady finishes initializing the main window
// (preventing pre-ready mygo.NewWindow panics on macOS OnOpenFile and Windows
// OnSecondInstance), while still suppressing synchronous MyGo replay echoes
// immediately and draining buffered events in FIFO order once ready.
type desktopLaunchCoordinator struct {
	app                   *app
	openMainWindow        func() *mygo.Window
	post                  func(func())
	openDesktopFileIntent func(string, uint64)
	startupEchoes         launchEchoes
	secondInstanceEchoes  launchEchoes
	// startupIntentGen is the playback intent claimed for the startup argv
	// before any launch callback was enabled. When a pre-ready second-instance
	// or file request claims a newer generation, the readiness handler drops
	// the older startup argv instead of assigning a fresh generation that
	// would cancel the newer request.
	startupIntentGen uint64

	mu      sync.Mutex
	ready   bool
	pending []func()
}

func newDesktopLaunchCoordinator(a *app, openMainWindow func() *mygo.Window, post func(func())) *desktopLaunchCoordinator {
	if post == nil {
		post = func(fn func()) { fn() }
	}
	return &desktopLaunchCoordinator{
		app:                   a,
		openMainWindow:        openMainWindow,
		post:                  post,
		openDesktopFileIntent: a.desktopOpenFileIntentHandler(openMainWindow, post),
	}
}

func (c *desktopLaunchCoordinator) consumeEcho(key launchEchoKey) bool {
	return c.secondInstanceEchoes.consume(key) || c.startupEchoes.consume(key)
}

func (c *desktopLaunchCoordinator) runOrQueue(fn func()) {
	if fn == nil {
		return
	}
	c.mu.Lock()
	if !c.ready {
		c.pending = append(c.pending, fn)
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	fn()
}

func (c *desktopLaunchCoordinator) markReadyAndDrain() {
	for {
		c.mu.Lock()
		c.ready = true
		pending := c.pending
		c.pending = nil
		c.mu.Unlock()
		if len(pending) == 0 {
			return
		}
		for _, fn := range pending {
			fn()
		}
	}
}

func (c *desktopLaunchCoordinator) onSecondInstance(args []string, workingDir string) {
	// Always claim file arguments and reserve replay echoes synchronously:
	// MyGo replays deliverArgs(args, workingDir) immediately after this callback.
	// Use nil for lookupDriveDir because the running instance does not have the
	// sender process's per-drive "=D:" working directories (resolved by the
	// sender before RequestSingleInstanceLock).
	goos := desktopLaunchGOOS
	taken := takeDesktopLaunchArgs(args)
	targets := desktopLaunchTargetsForOS(goos, taken, workingDir, nil)
	var intentGen uint64
	if len(targets) > 0 {
		if desktopLaunchTargetsHaveMedia(targets) {
			intentGen = c.app.nextLaunchIntent()
		} else {
			c.app.launchIntentHandled.Store(true)
		}
		addLaunchEchoesForOS(&c.secondInstanceEchoes, targets, goos, c.post)
	}
	c.runOrQueue(func() {
		c.app.handleDesktopLaunchArgsForIntentWithOS(goos, taken, workingDir, nil, c.openMainWindow, intentGen)
	})
}

func (c *desktopLaunchCoordinator) onOpenURL(rawURL string) {
	if c.consumeEcho(launchEchoKey{kind: "url", target: rawURL}) {
		return
	}
	// Assign monotonic playback intent only for playback deep links so a
	// config add/edit deep link never cancels a concurrent local-video open.
	// A play link the handler will reject (unsupported stream URL) chooses no
	// media either, so it must not claim an intent that would discard a
	// pending local-file probe.
	var intentGen uint64
	if desktopPlayLinkTarget(rawURL) {
		intentGen = c.app.nextLaunchIntent()
	} else {
		c.app.launchIntentHandled.Store(true)
	}
	c.runOrQueue(func() {
		if intentGen != 0 && c.app.playbackIntentGen.Load() != intentGen {
			return
		}
		c.app.handleDeepLink(rawURL)
	})
}

func (c *desktopLaunchCoordinator) onOpenFile(path string) {
	if c.consumeEcho(launchEchoKey{kind: "file", target: launchEchoFileTargetForOS(path, desktopLaunchGOOS)}) {
		return
	}
	var intentGen uint64
	switch classifyDroppedFile(path) {
	case droppedFileVideo:
		// Assign playback intent at arrival time rather than when the deferred
		// Finder batch callback eventually runs, so a newer second-instance
		// open always supersedes an older buffered video batch.
		intentGen = c.app.nextLaunchIntent()
	case droppedFilePlaylist:
		c.app.launchIntentHandled.Store(true)
	}
	c.runOrQueue(func() {
		c.openDesktopFileIntent(path, intentGen)
	})
}

func (c *desktopLaunchCoordinator) onActivate(hasVisibleWindows bool) {
	if !hasVisibleWindows {
		c.runOrQueue(func() {
			if c.openMainWindow != nil {
				c.openMainWindow()
			}
		})
	}
}

// claimStartupIntent reserves the startup argv's playback intent before any
// launch callback is registered. handleStartupArgs reuses the generation at
// readiness, so a pre-ready OS playback request (second instance, URL, or
// file) that claims a newer generation supersedes the older argv instead of
// being cancelled by a fresh generation claimed when readiness drains.
func (c *desktopLaunchCoordinator) claimStartupIntent(rawArgs []string, workingDir string) {
	if len(rawArgs) == 0 {
		return
	}
	// Take from a copy: takeDesktopLaunchArgs clears file arguments in the
	// slice it is given, and handleStartupArgs still needs the original
	// os.Args slice intact to hand to MyGo's replay pass.
	targets := desktopLaunchTargets(takeDesktopLaunchArgs(slices.Clone(rawArgs)), workingDir)
	if len(targets) == 0 {
		return
	}
	if desktopLaunchTargetsHaveMedia(targets) {
		c.startupIntentGen = c.app.nextLaunchIntent()
	} else {
		c.app.launchIntentHandled.Store(true)
	}
}

// handleStartupArgs takes ownership of CLI file arguments on macOS, Linux, and
// Windows before MyGo's queued launchArgs() pass can call os.Stat on the UI
// thread, restoring rawArgs after replay and probing files off the UI thread.
func (c *desktopLaunchCoordinator) handleStartupArgs(goos string, rawArgs []string, workingDir string, afterReplay func(func())) {
	if (goos != "linux" && goos != "windows" && goos != "darwin") || len(rawArgs) == 0 {
		return
	}
	startupArgs := takeDesktopLaunchArgs(rawArgs)
	if !slices.Equal(rawArgs, startupArgs) && afterReplay != nil {
		afterReplay(func() { copy(rawArgs, startupArgs) })
	}
	if len(desktopLaunchTargetsForOS(goos, startupArgs, workingDir, desktopLaunchDriveDirLookup)) == 0 {
		return
	}
	c.app.handleDesktopLaunchArgsForIntentWithOS(goos, startupArgs, workingDir, desktopLaunchDriveDirLookup, c.openMainWindow, c.startupIntentGen, func(targets []string) {
		addLaunchEchoesForOS(&c.startupEchoes, targets, goos, afterReplay)
	})
}

// dbRecoveredBackupDisplay formats the quarantined corrupt database path for
// user-facing recovery notices, preserving the unique quarantine subdirectory
// name (e.g. "binggantv.db.corrupt-123456/binggantv.db") when present.
func dbRecoveredBackupDisplay(backupPath string) string {
	clean := filepath.Clean(strings.TrimSpace(backupPath))
	if clean == "" || clean == "." {
		return ""
	}
	base := filepath.Base(clean)
	dir := filepath.Dir(clean)
	parent := filepath.Base(dir)
	if parent != "" && parent != "." && parent != string(filepath.Separator) {
		lowerParent := strings.ToLower(parent)
		if strings.Contains(lowerParent, ".corrupt") || strings.Contains(lowerParent, "quarantine") {
			return filepath.Join(parent, base)
		}
	}
	return base
}

// dbRecoveredNotice is the startup notice for a quarantined corrupt database.
// It is one complete format template so every locale can agree the database —
// not the backup file — is what was rebuilt.
func dbRecoveredNotice(lang, backupPath string) string {
	return fmt.Sprintf(i18n.T(lang, "检测到本地数据库损坏，已隔离备份至 %s 并重建数据库"), dbRecoveredBackupDisplay(backupPath))
}

func runDesktopLifecycle(st io.Closer, run func() error, cleanup func()) error {
	if st != nil {
		defer st.Close()
	}
	var runErr error
	if run != nil {
		runErr = run()
	}
	if cleanup != nil {
		cleanup()
	}
	return runErr
}

func main() {
	if err := runMain(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func runMain() error {
	if runtime.GOOS == "windows" {
		cwd, _ := os.Getwd()
		resolveWindowsDriveRelativeLaunchArgs(runtime.GOOS, os.Args[1:], cwd, desktopLaunchDriveDirLookup)
	}
	if !mygo.App.RequestSingleInstanceLock() {
		return nil
	}

	dbPath, err := store.DefaultDBPath()
	if err != nil {
		return fmt.Errorf("resolve db path: %w", err)
	}
	st, recoveredBackup, err := store.OpenOrRecover(dbPath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}

	a := newAppWithStore(st)
	if recoveredBackup != "" {
		a.setNotice(dbRecoveredNotice(a.settings.language, recoveredBackup), true)
	}
	wm := &windowManager{app: a}
	// Install before the first StateKey window is created: the wrapper keeps
	// MyGo's window-state.json semantics but refuses to persist a compact Mini
	// frame as the player's normal bounds.
	mygo.App.SetWindowStateStore(playerWindowStateStore{manager: wm})
	a.onCollapsedChange = wm.syncSidebarMenu
	wm.bindAppHooks()
	wm.setupMenu()

	// MyGo v0.10 replays second-instance arguments synchronously after OnSecondInstance.
	// Cold-start replay runs on the queue after the initial WhenReady callbacks return.
	// Pre-ready OS callbacks are queued until WhenReady finishes creating the main window.
	launchCoord := newDesktopLaunchCoordinator(a, wm.openMainWindow, mygo.App.WhenReady)
	// Claim the startup argv's playback intent before any launch callback can
	// run: a pre-ready second-instance open or URL that claims a newer
	// generation must supersede the older argv, not be cancelled by a fresh
	// generation claimed when readiness drains.
	startupArgs := os.Args[1:]
	startupCwd, _ := os.Getwd()
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" || runtime.GOOS == "windows" {
		launchCoord.claimStartupIntent(startupArgs, startupCwd)
	}
	mygo.App.OnSecondInstance(launchCoord.onSecondInstance)
	mygo.App.OnOpenURL(launchCoord.onOpenURL)
	mygo.App.OnOpenFile(launchCoord.onOpenFile)
	mygo.App.OnWindowAllClosed(func() {
		if runtime.GOOS != "darwin" && !wm.shouldKeepRunningInTray() {
			mygo.App.Quit()
		}
	})
	mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) {
		wm.quitting.Store(true)
	})
	mygo.App.OnQuitCanceled(wm.handleQuitCanceled)
	mygo.App.OnActivate(launchCoord.onActivate)
	// macOS reports foreground transitions separately from Dock reactivation.
	// Windows and Linux handle them through the debounced window focus callback.
	if runtime.GOOS == "darwin" {
		mygo.App.OnDidBecomeActive(func() {
			a.handleAppForeground(time.Now())
		})
	}
	schedulerCtx, cancelScheduler := context.WithCancel(context.Background())
	defer cancelScheduler()
	a.appCtx = schedulerCtx
	a.appCancel = cancelScheduler

	var cleanupOS, cleanupMediaPower func()
	cleanupDesktop := sync.OnceFunc(func() {
		wm.closeDispatch()
		a.releaseCastSleepLock()
		a.flushUIStatePersist(false)
		if cleanupOS != nil {
			cleanupOS()
		}
		if cleanupMediaPower != nil {
			cleanupMediaPower()
		}
		a.shutdownDesktopMediaAndPower()
	})
	// Release native resources before MyGo exits its backend, including on session end.
	mygo.App.OnWillQuit(func(*mygo.QuitEvent) {
		wm.quitting.Store(true)
		wm.destroyTray()
		// A pending 300ms debounced sidebar/settings edit must reach SQLite before the
		// dispatcher closes and the OS session can be cut short, because OnQuit may not
		// get to run on a fast macOS/Windows logout. This is idempotent: cleanupDesktop
		// and shutdown() flush again, and the second call is a no-op once nothing pends.
		a.flushUIStatePersist(false)
		a.flushPendingWebDAVLocalPersist()
	})
	mygo.App.OnQuit(cleanupDesktop)
	mygo.App.WhenReady(func() {
		// Apply the saved native appearance through OS integration before creating windows.
		cleanupOS = wm.initDesktopOSIntegration()
		cleanupMediaPower = a.initDesktopMediaAndPower()
		wm.openMainWindow()
		if len(startupArgs) > 0 {
			// Restore argv after MyGo's queued launchArgs pass (e.g. for relaunch).
			afterReplay := func(fn func()) {
				mygo.App.WhenReady(func() { mygo.App.WhenReady(fn) })
			}
			launchCoord.handleStartupArgs(runtime.GOOS, startupArgs, startupCwd, afterReplay)
		}
		launchCoord.markReadyAndDrain()
		a.startAutoRefreshScheduler(schedulerCtx)
		a.startMemoryPressureGuard(schedulerCtx)
		// Built-in logo indexing scans several directories; keep it off the startup
		// path and repaint once the index is ready.
		if a.logoResolver != nil {
			go func() {
				a.logoResolver.Index()
				a.dispatchUI(changeCatalogCards, nil)
			}()
		}
		a.refreshNetworkStatusAsync()
		// Launch auto-play (APTV Ch. 13.1) runs only once the live window
		// dispatcher is wired, never inside bare headless app construction. It is
		// deferred past the cold-start file/URL delivery window so an explicit
		// launch intent always wins.
		if a.hasDispatcher() {
			a.scheduleLaunchAutoPlay()
			a.scheduleStartupUpdateCheck()
		}
	})
	return runDesktopLifecycle(st, mygo.App.Run, func() {
		cancelScheduler()
		cleanupDesktop()
		a.shutdown()
	})
}
