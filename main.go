package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/netimage"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"kankan/internal/dlna"
	"kankan/internal/epg"
	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/netx"
	"kankan/internal/parser/m3u"
	"kankan/internal/player"
	"kankan/internal/preview"
	"kankan/internal/scan"
	"kankan/internal/source"
	"kankan/internal/store"
	"kankan/internal/subtitle"
)

const (
	kvKeyUIState         = "ui_state_v1"
	kvKeyQuickPlayHist   = "quick_play_history_v1"
	kvKeyLocalVideoHist  = "local_video_history_v1"
	maxQuickPlayHistory  = 30
	maxLocalVideoHistory = 50
	defaultCastUserAgent = "AptvPlayer"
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
}

type persistedSettingsDTO struct {
	Appearance             string   `json:"appearance"`
	DefaultTab             string   `json:"defaultTab"`
	ShowChannelTab         *bool    `json:"showChannelTab,omitempty"`
	ShowFavoriteTab        bool     `json:"showFavoriteTab"`
	ShowConfigTab          bool     `json:"showConfigTab"`
	ShowSearchTab          bool     `json:"showSearchTab"`
	Language               string   `json:"language"`
	DefaultPlayer          string   `json:"defaultPlayer"`
	PreferredDPI           string   `json:"preferredDPI"`
	DefaultAspect          string   `json:"defaultAspect"`
	SubtitleSelection      string   `json:"subtitleSelection"`
	VideoEnhanceEnabled    bool     `json:"videoEnhanceEnabled"`
	VideoEnhanceKeep       bool     `json:"videoEnhanceKeep"`
	PlayTimeout            float64  `json:"playTimeout"`
	MiniBufferTime         float64  `json:"miniBufferTime"`
	SecondOpen             bool     `json:"secondOpen"`
	ClearVideoOnSwitch     bool     `json:"clearVideoOnSwitch"`
	AutoPlayNext           bool     `json:"autoPlayNext"`
	ShowChannelInfo        bool     `json:"showChannelInfo"`
	RecordPlaybackProgress bool     `json:"recordPlaybackProgress"`
	ListStyle              string   `json:"listStyle"`
	ShowGroup              bool     `json:"showGroup"`
	ShowIPv6Icon           bool     `json:"showIPv6Icon"`
	ShowDelay              bool     `json:"showDelay"`
	ShowResolution         bool     `json:"showResolution"`
	ShowPreview            bool     `json:"showPreview"`
	UseBuiltinLogo         bool     `json:"useBuiltinLogo"`
	ShowRecently           bool     `json:"showRecently"`
	RecentlyMax            float64  `json:"recentlyMax"`
	SwitchReversal         bool     `json:"switchReversal"`
	EnableEPG              bool     `json:"enableEPG"`
	EPGDefaultURL          string   `json:"epgDefaultURL"`
	EPGBackupURL1          string   `json:"epgBackupURL1"`
	EPGBackupURL2          string   `json:"epgBackupURL2"`
	EPGBackupURL3          string   `json:"epgBackupURL3"`
	RefreshInterval        float64  `json:"refreshInterval"`
	HardwareDecode         bool     `json:"hardwareDecode"`
	AutoDeinterlace        bool     `json:"autoDeinterlace"`
	DeinterlaceDoubleRate  bool     `json:"deinterlaceDoubleRate"`
	CustomUserAgent        string   `json:"customUserAgent"`
	CustomHTTPHeaders      string   `json:"customHTTPHeaders"`
	PreviewConcurrency     float64  `json:"previewConcurrency"`
	PreviewTimeout         float64  `json:"previewTimeout"`
	UseSystemHTTPProxy     bool     `json:"useSystemHTTPProxy"`
	UseCustomProxy         bool     `json:"useCustomProxy"`
	CustomProxyType        string   `json:"customProxyType"`
	CustomProxyAddr        string   `json:"customProxyAddr"`
	HLSVariantPreselect    bool     `json:"hlsVariantPreselect"`
	RTSPRedirect           bool     `json:"rtspRedirect"`
	RTSPOverTCP            bool     `json:"rtspOverTCP"`
	OptimizeMulticast      bool     `json:"optimizeMulticast"`
	ASRModelName           string   `json:"asrModelName"`
	AutoRealtimeSubtitle   bool     `json:"autoRealtimeSubtitle"`
	EnableSubTranslation   bool     `json:"enableSubTranslation"`
	ValidateTranslation    bool     `json:"validateTranslation"`
	SubTargetLang          string   `json:"subTargetLang"`
	SubTranslationMode     string   `json:"subTranslationMode"`
	SubProvider            string   `json:"subProvider"`
	SubMainFontSize        float64  `json:"subMainFontSize"`
	SubOrigFontSize        float64  `json:"subOrigFontSize"`
	SubOutlineWidth        float64  `json:"subOutlineWidth"`
	SubTextColor           string   `json:"subTextColor,omitempty"`
	SubBgOpacity           *float64 `json:"subBgOpacity,omitempty"`
	SubLLMDisableThink     bool     `json:"subLLMDisableThink"`
	HomePodMode            bool     `json:"homePodMode"`
	FloatPlayer            bool     `json:"floatPlayer"`
	EnhancedSystemPlayer   *bool    `json:"enhancedSystemPlayer,omitempty"`
	LookBackReplacePLTV    bool     `json:"lookBackReplacePLTV"`
	CastUserAgent          string   `json:"castUserAgent"`
	SubMSKey               string   `json:"subMSKey"`
	SubMSRegion            string   `json:"subMSRegion"`
	SubMSCustom            bool     `json:"subMSCustom"`
	SubGoogleKey           string   `json:"subGoogleKey"`
	SubGoogleCustom        bool     `json:"subGoogleCustom"`
	SubDeepLKey            string   `json:"subDeepLKey"`
	SubDeepLEndpoint       string   `json:"subDeepLEndpoint"`
	SubTencentID           string   `json:"subTencentID"`
	SubTencentKey          string   `json:"subTencentKey"`
	SubTencentRegion       string   `json:"subTencentRegion"`
	SubMTranURL            string   `json:"subMTranURL"`
	SubMTranKey            string   `json:"subMTranKey"`
	SubLLMBaseURL          string   `json:"subLLMBaseURL"`
	SubLLMKey              string   `json:"subLLMKey"`
	SubLLMModel            string   `json:"subLLMModel"`
	SubLLMEnableCtx        bool     `json:"subLLMEnableCtx"`
	SubLLMMaxCtx           float64  `json:"subLLMMaxCtx"`
	SubBilingualSwap       bool     `json:"subBilingualSwap"`
	SubFloating            bool     `json:"subFloating"`
	SidebarWidth           float32  `json:"sidebarWidth"`
	SidebarCollapsed       bool     `json:"sidebarCollapsed"`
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

func sanitizeEnum(val, fallback string, allowed ...string) string {
	trimmed := strings.TrimSpace(val)
	for _, ok := range allowed {
		if trimmed == ok {
			return trimmed
		}
	}
	return fallback
}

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

func (s uiSettings) toDTO(sideW float32, collapsed bool) persistedSettingsDTO {
	def := defaultUISettings()
	showCh := s.showChannelTab
	enhSys := s.enhancedSystemPlayer
	subColor := sanitizeSettingsHexColor(s.subTextColor, def.subTextColor)
	subBgOpacity := sanitizeFloat64(s.subBgOpacity, def.subBgOpacity, 0, 1)
	return persistedSettingsDTO{
		Appearance:             s.appearance,
		DefaultTab:             s.defaultTab,
		ShowChannelTab:         &showCh,
		ShowFavoriteTab:        s.showFavoriteTab,
		ShowConfigTab:          s.showConfigTab,
		ShowSearchTab:          s.showSearchTab,
		Language:               s.language,
		DefaultPlayer:          s.defaultPlayer,
		PreferredDPI:           s.preferredDPI,
		DefaultAspect:          s.defaultAspect,
		SubtitleSelection:      s.subtitleSelection,
		VideoEnhanceEnabled:    s.videoEnhanceEnabled,
		VideoEnhanceKeep:       s.videoEnhanceKeep,
		PlayTimeout:            sanitizeFloat64(s.playTimeout, def.playTimeout, 0, 99),
		MiniBufferTime:         sanitizeFloat64(s.miniBufferTime, def.miniBufferTime, 0, 30),
		SecondOpen:             s.secondOpen,
		ClearVideoOnSwitch:     s.clearVideoOnSwitch,
		AutoPlayNext:           s.autoPlayNext,
		ShowChannelInfo:        s.showChannelInfo,
		RecordPlaybackProgress: s.recordPlaybackProgress,
		ListStyle:              s.listStyle,
		ShowGroup:              s.showGroup,
		ShowIPv6Icon:           s.showIPv6Icon,
		ShowDelay:              s.showDelay,
		ShowResolution:         s.showResolution,
		ShowPreview:            s.showPreview,
		UseBuiltinLogo:         s.useBuiltinLogo,
		ShowRecently:           s.showRecently,
		RecentlyMax:            sanitizeFloat64(s.recentlyMax, def.recentlyMax, 1, 50),
		SwitchReversal:         s.switchReversal,
		EnableEPG:              s.enableEPG,
		EPGDefaultURL:          s.epgDefaultURL,
		EPGBackupURL1:          s.epgBackupURL1,
		EPGBackupURL2:          s.epgBackupURL2,
		EPGBackupURL3:          s.epgBackupURL3,
		RefreshInterval:        sanitizeFloat64(s.refreshInterval, def.refreshInterval, 30, 1440),
		HardwareDecode:         s.hardwareDecode,
		AutoDeinterlace:        s.autoDeinterlace,
		DeinterlaceDoubleRate:  s.deinterlaceDoubleRate,
		CustomUserAgent:        s.customUserAgent,
		CustomHTTPHeaders:      s.customHTTPHeaders,
		PreviewConcurrency:     sanitizeFloat64(s.previewConcurrency, def.previewConcurrency, 0, 99),
		PreviewTimeout:         sanitizeFloat64(s.previewTimeout, def.previewTimeout, 1, 99),
		UseSystemHTTPProxy:     s.useSystemHTTPProxy,
		UseCustomProxy:         s.useCustomProxy,
		CustomProxyType:        s.customProxyType,
		CustomProxyAddr:        s.customProxyAddr,
		HLSVariantPreselect:    s.hlsVariantPreselect,
		RTSPRedirect:           s.rtspRedirect,
		RTSPOverTCP:            s.rtspOverTCP,
		OptimizeMulticast:      s.optimizeMulticast,
		ASRModelName:           s.asrModelName,
		AutoRealtimeSubtitle:   s.autoRealtimeSubtitle,
		EnableSubTranslation:   s.enableSubTranslation,
		ValidateTranslation:    s.validateTranslation,
		SubTargetLang:          s.subTargetLang,
		SubTranslationMode:     s.subTranslationMode,
		SubProvider:            s.subProvider,
		SubMainFontSize:        sanitizeFloat64(s.subMainFontSize, def.subMainFontSize, 10, 150),
		SubOrigFontSize:        sanitizeFloat64(s.subOrigFontSize, def.subOrigFontSize, 10, 150),
		SubOutlineWidth:        sanitizeFloat64(s.subOutlineWidth, def.subOutlineWidth, 0, 5),
		SubTextColor:           subColor,
		SubBgOpacity:           &subBgOpacity,
		SubLLMDisableThink:     s.subLLMDisableThink,
		HomePodMode:            s.homePodMode,
		FloatPlayer:            s.floatPlayer,
		EnhancedSystemPlayer:   &enhSys,
		LookBackReplacePLTV:    s.lookBackReplacePLTV,
		CastUserAgent:          s.castUserAgent,
		SubMSKey:               s.subMSKey,
		SubMSRegion:            s.subMSRegion,
		SubMSCustom:            s.subMSCustom,
		SubGoogleKey:           s.subGoogleKey,
		SubGoogleCustom:        s.subGoogleCustom,
		SubDeepLKey:            s.subDeepLKey,
		SubDeepLEndpoint:       s.subDeepLEndpoint,
		SubTencentID:           s.subTencentID,
		SubTencentKey:          s.subTencentKey,
		SubTencentRegion:       s.subTencentRegion,
		SubMTranURL:            s.subMTranURL,
		SubMTranKey:            s.subMTranKey,
		SubLLMBaseURL:          s.subLLMBaseURL,
		SubLLMKey:              s.subLLMKey,
		SubLLMModel:            s.subLLMModel,
		SubLLMEnableCtx:        s.subLLMEnableCtx,
		SubLLMMaxCtx:           sanitizeFloat64(s.subLLMMaxCtx, def.subLLMMaxCtx, 1, 20),
		SubBilingualSwap:       s.subBilingualSwap,
		SubFloating:            s.subFloating,
		SidebarWidth:           sanitizeFloat32(sideW, minInitSidebarW, minSidebarWidth, maxSidebarWidth),
		SidebarCollapsed:       collapsed,
	}
}

func (d persistedSettingsDTO) toSettings() uiSettings {
	def := defaultUISettings()
	showCh := true
	if d.ShowChannelTab != nil {
		showCh = *d.ShowChannelTab
	}
	showFav := d.ShowFavoriteTab
	showCfg := d.ShowConfigTab
	showSearch := d.ShowSearchTab
	if !showCh && !showFav && !showCfg && !showSearch {
		showCh = true
	}
	defaultTab := sanitizeEnum(d.DefaultTab, def.defaultTab, "频道", "收藏", "配置", "搜索")
	if !isDefaultTabVisible(defaultTab, showCh, showFav, showCfg, showSearch) {
		defaultTab = firstVisibleDefaultTab(showCh, showFav, showCfg, showSearch)
	}
	enhSys := true
	if d.EnhancedSystemPlayer != nil {
		enhSys = *d.EnhancedSystemPlayer
	}
	subColor := sanitizeSettingsHexColor(d.SubTextColor, def.subTextColor)
	subBg := def.subBgOpacity
	if d.SubBgOpacity != nil {
		subBg = sanitizeFloat64(*d.SubBgOpacity, def.subBgOpacity, 0, 1)
	}
	allowedSubTargetLangs := append(slices.Clone(subtitleTargetLanguageOptions), "繁體中文")
	return uiSettings{
		appearance:             sanitizeEnum(d.Appearance, def.appearance, "跟随系统", "浅色", "深色"),
		defaultTab:             defaultTab,
		showChannelTab:         showCh,
		showFavoriteTab:        showFav,
		showConfigTab:          showCfg,
		showSearchTab:          showSearch,
		language:               sanitizeEnum(d.Language, def.language, "跟随系统", "简体中文", "繁體中文", "English", "zh-Hans", "zh-CN", "zh-Hant", "zh-HK", "zh-TW", "en"),
		defaultPlayer:          sanitizeEnum(d.DefaultPlayer, def.defaultPlayer, "自动 1", "自动 2", "增强播放器", "系统播放器", "IINA"),
		preferredDPI:           sanitizeEnum(d.PreferredDPI, def.preferredDPI, "默认", "高清优先", "流畅优先", "high", "low"),
		defaultAspect:          sanitizeEnum(d.DefaultAspect, def.defaultAspect, "自动", "16:9", "铺满", "4:3"),
		subtitleSelection:      sanitizeEnum(d.SubtitleSelection, def.subtitleSelection, "自动", "关闭"),
		videoEnhanceEnabled:    d.VideoEnhanceEnabled,
		videoEnhanceKeep:       d.VideoEnhanceKeep,
		playTimeout:            sanitizeFloat64(d.PlayTimeout, def.playTimeout, 0, 99),
		miniBufferTime:         sanitizeFloat64(d.MiniBufferTime, def.miniBufferTime, 0, 30),
		secondOpen:             d.SecondOpen,
		clearVideoOnSwitch:     d.ClearVideoOnSwitch,
		autoPlayNext:           d.AutoPlayNext,
		showChannelInfo:        d.ShowChannelInfo,
		recordPlaybackProgress: d.RecordPlaybackProgress,
		listStyle:              sanitizeEnum(d.ListStyle, def.listStyle, "宫格", "单列表", "列表", "简洁"),
		showGroup:              d.ShowGroup,
		showIPv6Icon:           d.ShowIPv6Icon,
		showDelay:              d.ShowDelay,
		showResolution:         d.ShowResolution,
		showPreview:            d.ShowPreview,
		useBuiltinLogo:         d.UseBuiltinLogo,
		showRecently:           d.ShowRecently,
		recentlyMax:            sanitizeFloat64(d.RecentlyMax, def.recentlyMax, 1, 50),
		switchReversal:         d.SwitchReversal,
		enableEPG:              d.EnableEPG,
		epgDefaultURL:          d.EPGDefaultURL,
		epgBackupURL1:          d.EPGBackupURL1,
		epgBackupURL2:          d.EPGBackupURL2,
		epgBackupURL3:          d.EPGBackupURL3,
		refreshInterval:        sanitizeFloat64(d.RefreshInterval, def.refreshInterval, 30, 1440),
		hardwareDecode:         d.HardwareDecode,
		autoDeinterlace:        d.AutoDeinterlace,
		deinterlaceDoubleRate:  d.DeinterlaceDoubleRate,
		customUserAgent:        d.CustomUserAgent,
		customHTTPHeaders:      d.CustomHTTPHeaders,
		previewConcurrency:     sanitizeFloat64(d.PreviewConcurrency, def.previewConcurrency, 0, 99),
		previewTimeout:         sanitizeFloat64(d.PreviewTimeout, def.previewTimeout, 1, 99),
		useSystemHTTPProxy:     d.UseSystemHTTPProxy,
		useCustomProxy:         d.UseCustomProxy,
		customProxyType:        sanitizeEnum(strings.ToUpper(strings.TrimSpace(d.CustomProxyType)), def.customProxyType, "HTTP", "HTTPS", "SOCKS5", "SOCKS5H"),
		customProxyAddr:        d.CustomProxyAddr,
		hlsVariantPreselect:    d.HLSVariantPreselect,
		rtspRedirect:           d.RTSPRedirect,
		rtspOverTCP:            d.RTSPOverTCP,
		optimizeMulticast:      d.OptimizeMulticast,
		asrModelName:           sanitizeEnum(d.ASRModelName, def.asrModelName, "", "未选择", "中文流式", "英语流式", "粤语", "日语", "韩语", "西班牙语", "德语", "法语"),
		autoRealtimeSubtitle:   d.AutoRealtimeSubtitle,
		enableSubTranslation:   d.EnableSubTranslation,
		validateTranslation:    d.ValidateTranslation,
		subTargetLang:          sanitizeEnum(d.SubTargetLang, def.subTargetLang, allowedSubTargetLangs...),
		subTranslationMode:     sanitizeEnum(d.SubTranslationMode, def.subTranslationMode, "双语", "仅译文"),
		subProvider:            sanitizeEnum(d.SubProvider, def.subProvider, "免费翻译（Edge 通道）", "微软", "谷歌", "DeepL", "腾讯", "MTranServer", "LLM"),
		subMainFontSize:        sanitizeFloat64(d.SubMainFontSize, def.subMainFontSize, 10, 150),
		subOrigFontSize:        sanitizeFloat64(d.SubOrigFontSize, def.subOrigFontSize, 10, 150),
		subOutlineWidth:        sanitizeFloat64(d.SubOutlineWidth, def.subOutlineWidth, 0, 5),
		subTextColor:           subColor,
		subBgOpacity:           subBg,
		subLLMDisableThink:     d.SubLLMDisableThink,
		homePodMode:            d.HomePodMode,
		floatPlayer:            d.FloatPlayer,
		enhancedSystemPlayer:   enhSys,
		lookBackReplacePLTV:    d.LookBackReplacePLTV,
		castUserAgent:          d.CastUserAgent,
		subMSKey:               d.SubMSKey,
		subMSRegion:            d.SubMSRegion,
		subMSCustom:            d.SubMSCustom,
		subGoogleKey:           d.SubGoogleKey,
		subGoogleCustom:        d.SubGoogleCustom,
		subDeepLKey:            d.SubDeepLKey,
		subDeepLEndpoint:       d.SubDeepLEndpoint,
		subTencentID:           d.SubTencentID,
		subTencentKey:          d.SubTencentKey,
		subTencentRegion:       d.SubTencentRegion,
		subMTranURL:            d.SubMTranURL,
		subMTranKey:            d.SubMTranKey,
		subLLMBaseURL:          d.SubLLMBaseURL,
		subLLMKey:              d.SubLLMKey,
		subLLMModel:            d.SubLLMModel,
		subLLMEnableCtx:        d.SubLLMEnableCtx,
		subLLMMaxCtx:           sanitizeFloat64(d.SubLLMMaxCtx, def.subLLMMaxCtx, 1, 20),
		subBilingualSwap:       d.SubBilingualSwap,
		subFloating:            d.SubFloating,
	}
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
		epgDefaultURL:          "https://epg.aptv.app/",
		epgBackupURL1:          "https://epg.aptv.app/pp.xml.gz",
		epgBackupURL2:          "",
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
		customProxyAddr:        "127.0.0.1:7890",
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
		subBgOpacity:           0.74,
		subLLMDisableThink:     true,
		enhancedSystemPlayer:   true,
		castUserAgent:          defaultCastUserAgent,
		subMSRegion:            "global",
		subTencentRegion:       "ap-guangzhou",
		subLLMEnableCtx:        true,
		subLLMMaxCtx:           5,
	}
}

type quickPlayRecord struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	UA          string `json:"ua,omitempty"`
	Referer     string `json:"referer,omitempty"`
	Headers     string `json:"headers,omitempty"`
	HTTPProxy   string `json:"httpProxy,omitempty"`
	SOCKS5Proxy string `json:"socks5Proxy,omitempty"`
}

func (r quickPlayRecord) dedupeKey() string {
	return strings.Join([]string{
		strings.TrimSpace(r.Name),
		strings.TrimSpace(r.URL),
		strings.TrimSpace(r.UA),
		strings.TrimSpace(r.Referer),
		strings.TrimSpace(r.Headers),
		strings.TrimSpace(r.HTTPProxy),
		strings.TrimSpace(r.SOCKS5Proxy),
	}, "\x00")
}

type localVideoRecord struct {
	Name string `json:"name"`
	Path string `json:"path"`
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
	qualityEnhance    bool
	frameInterp       bool
	dlnaModalOpen     bool
	statusHint        string

	// Active native video, fusion audio, & relay playback runtime.
	video                 *ui.VideoPlayer
	videoReqID            uint64
	videoAttachedURL      string
	activeProbeURL        string
	fusionAudioVideo      *ui.VideoPlayer
	fusionAudioMounted    bool
	fusionEngine          *player.FusionSyncEngine
	relaySess             *player.Session
	fusionAudioRelaySess  *player.Session
	loadReqID             uint64
	loadCancel            context.CancelFunc
	sessionActive         bool
	isDLNAReceived        bool
	skipPlaybackProgress  bool // Remains set for received media after the receiver stops.
	dlnaMediaGen          uint64
	savedOrdinaryVolume   float64
	savedOrdinaryMuted    bool
	hasSavedOrdinaryAudio bool
	loading               bool
	loadErr               string
	failoverHandled       bool
	triedEnhancedFallback bool
	triedSystemFallback      bool
	triedCompatTranscode     bool
	compatTranscodeExhausted bool
	loadStartedAt         time.Time
	videoAttachedAt       time.Time
	videoStartPos         time.Duration
	connectLatencyMs      int64
	volumePopoverOpen     bool
	controlsHidden        bool
	autoNextHops          int
	isLocalFile           bool
	trustedLocalFile      bool
	localPath             string
	knownDuration         time.Duration // Latest positive duration for the current playback source.
	resumeSec             float64
	appliedResume         bool
	lastSavedProgAt       time.Time
	pendingSeek           *playbackSeek
	audioTrackIdx         int
	audioTrackExplicit    bool
	subTrackIdx           int

	// Stream probe telemetry & fusion calibration.
	metrics     *player.StreamMetrics
	probeCancel context.CancelFunc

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
	dlnaDevices        []dlna.Device
	dlnaScanning       bool
	dlnaScanReqID      uint64
	dlnaCastReqID      uint64
	dlnaCastCancel     context.CancelFunc
	dlnaCmdCtx         context.Context
	dlnaCmdCancel      context.CancelFunc
	dlnaScanErr        string
	dlnaEnhanced       bool
	dlnaStatus         dlna.CastStatus
	dlnaVolume         float64
	dlnaMuted          bool
	dlnaSeekPos        float64
	dlnaScanCancel     context.CancelFunc
	dlnaVolInFlight    bool
	dlnaVolHasPending  bool
	dlnaVolPending     int
	dlnaVolGen         uint64
	dlnaSeekInFlight   bool
	dlnaSeekHasPending bool
	dlnaSeekPending    time.Duration
	dlnaSeekGen        uint64
	dlnaMuteInFlight   bool
	dlnaMuteHasPending bool
	dlnaMutePending    bool
	dlnaMuteGen        uint64
	dlnaMuteConfirmed  bool
	dlnaActiveCtrlID   uint64

	// Live & embedded subtitle state.
	subGen            uint64
	subTransGen       uint64
	subCues           []subtitle.Cue
	subFromEmbedded   bool
	subLiveLines      []subtitle.LiveSubtitleLine
	subStatus         string
	subEmbedCancel    context.CancelFunc
	subASRCancel      context.CancelFunc
	subSession        *subtitle.LiveASRSession
	subSessionFinite  bool
	lastCueTranslated string
	lastCueTriedAt    time.Time
}

type app struct {
	store                *store.Store
	storeWriteMu         sync.Mutex
	storeWriteClosed     bool
	storeWriteWG         sync.WaitGroup
	testBeforeStoreWrite func()
	httpClient           *http.Client
	managedHTTPClient    *http.Client
	managedProxyCfg      source.ProxyConfig
	appCtx               context.Context
	appCancel            context.CancelFunc

	backupBusy               bool
	backupReplaceConfirmOpen bool
	proxyTestGen             map[string]uint64
	proxyTesting             map[string]bool
	subTestGen               uint64
	asrDeleteConfirmOpen     bool
	asrDeleteConfirmSpec     subtitle.ASRModelSpec
	asrDeleteConfirmName     string
	autoRefreshLastErrAt     map[string]time.Time

	// Main window navigation: "home" / "favorites" / "configs" / "search"
	activeTab              string
	sidebarSel             string
	activeConfigID         string
	selectedFilter         string
	searchQuery            string // channel page search
	favSearchQuery         string // favorites page search
	cfgSearchQuery         string // configs page search
	globalSearchQuery      string // 聚合搜索 page search
	configsEditMode        bool
	configsEditSelected    map[string]bool
	configsBatchDeleteOpen bool
	configsBatchDeleteIDs  []string
	previewPaused          bool
	searchStripLimit       map[string]int
	showArchivedConfigs    bool

	// Separate virtualized GridView / List states per view style + stable entry-ID selection.
	homeGridState       ui.GridState
	homeSimpleGridState ui.GridState
	homeListGridState   ui.GridState
	homeListState       ui.ListState
	homeSelectedID      string
	favGridState        ui.GridState
	favSimpleGridState  ui.GridState
	favListGridState    ui.GridState
	favListState        ui.ListState
	favSelectedID       string
	searchListState     ui.ListState
	searchSelectedKey   string
	channelMenuOpenKey  string

	configs             []*model.Config
	configRevs          map[string]uint64
	selectionEpoch      uint64
	favorites           []model.Favorite
	favoritesRev        uint64
	favoriteKeys        map[string]bool
	sidebarWidth        float32
	defaultSidebarWidth float32
	sidebarSized        bool
	collapsed           bool
	onCollapsedChange   func(bool)

	settings           uiSettings
	settingsCategoryID string
	settingsSubSheet   string // "" / "tabbar" / "asr" / "substyle" / "translator" / "proxy"
	resetConfirmOpen   bool

	dispatchMu               sync.RWMutex
	dispatchFn               func(func())
	dispatchSyncFn           func(func())
	mainWinFn                func() *mygo.Window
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
	openConfigFormFn         func(title string)
	closeConfigFormFn        func()
	focusMainFn              func()
	invalidateAllFn          func()

	// Async feedback flushed via standard ui.Context.AddToast.
	busyMessage       string
	pendingToasts     []ui.Toast
	testSaveM3UDialog func(mygo.SaveDialogOptions) (string, error)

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
	deleteConfirmOpen     bool
	deleteConfirmCfgID    string
	deleteConfirmCfgTitle string

	// Scan tool window / modal state.
	scanModalOpen    bool
	scanWinGen       uint64
	scanTemplate     string
	scanMode         int // 0=HTTP 模式 1=增强模式
	scanConcurrency  float64
	scanTimeout      float64
	scanCustomUA     string
	scanAdvancedOpen bool
	scanGen          uint64
	scanCancel       context.CancelFunc
	scanRunning      bool
	scanPhase        scan.Phase
	scanTotal        int
	scanCompleted    int
	scanFound        int
	scanResults      []scan.Result
	scanErr          string

	// Category management modal state.
	catModalOpen   bool
	catModalCfgID  string
	catModalError  string
	catSearchQuery string
	catNewName     string
	catRenameOrig  string
	catRenameNew   string

	// Batch channel selection state on Channels page.
	batchSelectMode    bool
	batchSelected      map[string]bool
	batchMoveGroup     string
	batchMoveModalOpen bool

	// Core subsystem engines & runtime data.
	uaSession      *netx.UASession
	epgMgr         *epg.Manager
	previewMgr     *preview.Manager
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

	recentPlayed          []model.RecentlyPlay
	userProxies           []model.UserProxy
	netStatus             netx.NetworkStatus
	dlnaRecvRunning       bool
	dlnaRecvGen           uint64
	dlnaPositionMu        sync.Mutex
	dlnaRecvActiveGen     uint64 // guarded by dlnaPositionMu
	dlnaActiveMediaGen    uint64 // guarded by dlnaPositionMu
	dlnaSeekSeq           uint64 // guarded by dlnaPositionMu
	dlnaVolumeSeq         uint64 // guarded by dlnaPositionMu
	dlnaMuteSeq           uint64 // guarded by dlnaPositionMu
	dlnaPendingSeekCount  atomic.Int32
	dlnaCastGen           atomic.Uint64
	testBeforeDLNACast    func(reqID uint64)
	testBeforeDLNAStop    func(reqID uint64)
	dlnaRecvAddr          string
	dlnaRecvErr           string
	dlnaLastReceivedURL   string
	dlnaPendingSeek       *time.Duration
	dlnaLastReceivedTitle string
	dlnaPosNano           atomic.Int64
	dlnaPosKnown          atomic.Bool
	dlnaDurNano           atomic.Int64
	castSleepRelease      func()
	castSleepCastReqID    uint64
	asrDownloading        bool
	asrDownloadMsg        string
	thumbBitmaps          map[string]*ui.Bitmap
	logoBitmaps           map[string]*ui.Bitmap
	remoteLogoMu          sync.Mutex
	remoteLogoBitmaps     map[string]*ui.Bitmap
	remoteLogoLastUsed    map[string]uint64
	remoteLogoAccessSeq   uint64
	remoteLogoInFlight    map[string]bool
	remoteLogoFailCount   map[string]int
	remoteLogoRetryAfter  map[string]time.Time
	remoteLogoEpoch       uint64
	uaPreviewResult       string
	subTestBusy           bool
	subTestResult         string
	subTestErr            string
	proxyEditID           string
	proxyEditCanonical    bool
	proxyFormName         string
	proxyFormType         string
	proxyFormHost         string
	proxyFormPort         string
	proxyFormUser         string
	proxyFormPass         string
	proxyFormErr          string
	proxyTestResults      map[string]string
	disableVideoOpen      bool
	enableAutoProbes      bool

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
	editChLogo           string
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
			favs = append(favs, model.Favorite{
				Key:     ch.Key(),
				Channel: ch.Clone(),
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

func defaultPlayerState(s uiSettings) playerUIState {
	st := playerUIState{
		playing:    true,
		volume:     1.0,
		rateIdx:    2,
		dlnaVolume: 50,
		dlnaStatus: dlna.CastStatus{State: dlna.CastIdle},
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
			if a.player.dlnaStatus.State == dlna.CastPreparing ||
				(a.player.dlnaActiveCtrlID != 0 && castID != a.player.dlnaActiveCtrlID) {
				return
			}
			st := ctrl.Status()
			a.player.dlnaStatus = st
			if st.State == dlna.CastIdle {
				a.player.dlnaActiveCtrlID = 0
				a.releaseCastSleepLockFor(a.player.dlnaCastReqID)
				a.setNotice("投屏设备已结束播放", false)
			}
			a.invalidateOtherWindows()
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
	return &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   4 * time.Second,
				KeepAlive: 15 * time.Second,
			}).DialContext,
			IdleConnTimeout:     30 * time.Second,
			MaxIdleConnsPerHost: 4,
		},
	}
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
	return subtitle.TranslatorConfig{
		Provider:           prov,
		SourceLang:         "auto",
		TargetLang:         target,
		MicrosoftAPIKey:    strings.TrimSpace(a.settings.subMSKey),
		MicrosoftRegion:    strings.TrimSpace(a.settings.subMSRegion),
		HasCustomMicrosoft: a.settings.subMSCustom,
		GoogleAPIKey:       strings.TrimSpace(a.settings.subGoogleKey),
		HasCustomGoogle:    a.settings.subGoogleCustom,
		DeepLAuthKey:       strings.TrimSpace(a.settings.subDeepLKey),
		DeepLEndpoint:      strings.TrimSpace(a.settings.subDeepLEndpoint),
		TencentSecretID:    strings.TrimSpace(a.settings.subTencentID),
		TencentSecretKey:   strings.TrimSpace(a.settings.subTencentKey),
		TencentRegion:      strings.TrimSpace(a.settings.subTencentRegion),
		MTranServerBaseURL: strings.TrimSpace(a.settings.subMTranURL),
		MTranServerAPIKey:  strings.TrimSpace(a.settings.subMTranKey),
		LLMBaseURL:         strings.TrimSpace(a.settings.subLLMBaseURL),
		LLMAPIKey:          strings.TrimSpace(a.settings.subLLMKey),
		LLMModel:           strings.TrimSpace(a.settings.subLLMModel),
		LLMDisableThinking: a.settings.subLLMDisableThink,
		LLMEnableContext:   a.settings.subLLMEnableCtx,
		LLMMaxContextLines: maxCtx,
		SystemFallback:     subtitle.ProviderMicrosoft,
		DisableSystemProxy: !a.settings.useSystemHTTPProxy,
		UseCustomProxy:     a.settings.useCustomProxy,
		CustomProxyType:    a.settings.customProxyType,
		CustomProxyAddr:    strings.TrimSpace(a.settings.customProxyAddr),
	}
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
	a.player.lastCueTranslated = ""
	a.player.lastCueTriedAt = time.Time{}
}

func (a *app) acquireCastSleepLock(castReqID uint64) {
	if a.castSleepRelease == nil && a.isLiveUI() {
		a.castSleepRelease = mygo.Power.KeepRunning("DLNA 增强投屏中继")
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
	go func() {
		st := netx.DetectNetworkStatus()
		a.dispatch(func() {
			a.netStatus = st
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

func (a *app) endStoreWrite() {
	a.storeWriteWG.Done()
}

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

func (a *app) shutdown() {
	a.dlnaCastGen.Add(1)
	if a.player.dlnaCastCancel != nil {
		a.player.dlnaCastCancel()
		a.player.dlnaCastCancel = nil
	}
	a.closePlayerSession()
	a.stopScanTool()
	a.stopLANUploadServer()
	a.stopDLNAReceiver()
	if a.dlnaCtrl != nil {
		a.dlnaCtrl.SetOnExternalStop(nil)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = a.dlnaCtrl.Stop(ctx)
		cancel()
		a.dlnaCtrl.Close()
	}
	a.releaseCastSleepLock()
	if a.previewMgr != nil {
		a.previewMgr.CancelAll()
	}
	if a.relaySrv != nil {
		_ = a.relaySrv.Close()
	}
	if a.lanRelaySrv != nil {
		_ = a.lanRelaySrv.Close()
	}
	if a.appCancel != nil {
		a.appCancel()
	}
	a.waitStoreWrites(0)
}

func newApp() *app {
	defaultSide := initialSidebarWidth(fallbackWindowWidth)
	configs, favs := defaultDemoConfigs()
	settings := defaultUISettings()
	a := &app{
		activeTab:           "home",
		activeConfigID:      "cfg-3",
		selectedFilter:      "",
		configs:             configs,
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
	return source.ProxyConfig{
		UseSystemProxy:  a.settings.useSystemHTTPProxy,
		UseCustomProxy:  a.settings.useCustomProxy,
		CustomProxyType: a.settings.customProxyType,
		CustomProxyAddr: a.settings.customProxyAddr,
	}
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
	cfg := a.currentProxyConfig()
	if a.managedHTTPClient != nil && a.managedProxyCfg == cfg {
		return
	}
	c, err := source.NewHTTPClient(0, cfg)
	if err != nil {
		failClient := &http.Client{Transport: failClosedRoundTripper{err: err}}
		a.managedHTTPClient = nil
		a.httpClient = nil
		netimage.SetClient(failClient)
		return
	}
	a.managedHTTPClient = c
	a.managedProxyCfg = cfg
	a.httpClient = c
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
	c, err := source.NewHTTPClient(0, cfg)
	if err != nil {
		failClient := &http.Client{Transport: failClosedRoundTripper{err: err}}
		a.managedHTTPClient = nil
		a.httpClient = nil
		netimage.SetClient(failClient)
		return nil, err
	}
	a.managedHTTPClient = c
	a.managedProxyCfg = cfg
	a.httpClient = c
	netimage.SetClient(c)
	return c, nil
}

// httpClientForConfig returns an HTTP client honoring cfg.ProxyID when bound to a named UserProxy,
// otherwise falling back to effectiveHTTPClient().
func (a *app) httpClientForConfig(cfg *model.Config) (*http.Client, error) {
	return a.httpClientForChannel(cfg, nil)
}

// httpClientForChannel honors per-channel proxy / merged source proxy ID before cfg.ProxyID.
func (a *app) httpClientForChannel(cfg *model.Config, ch model.Channel) (*http.Client, error) {
	if source.IsDetachedSourceSnapshot(cfg, ch) {
		cfg = nil
	}
	if ch != nil {
		if s5 := strings.TrimSpace(ch[model.KeySOCKS5Proxy]); s5 != "" {
			return source.NewHTTPClient(0, source.ProxyConfig{
				UseSystemProxy:  a.settings.useSystemHTTPProxy,
				UseCustomProxy:  true,
				CustomProxyType: "SOCKS5",
				CustomProxyAddr: s5,
			})
		}
		if hp := strings.TrimSpace(ch[model.KeyHTTPProxy]); hp != "" {
			return source.NewHTTPClient(0, source.ProxyConfig{
				UseSystemProxy:  a.settings.useSystemHTTPProxy,
				UseCustomProxy:  true,
				CustomProxyType: "HTTP",
				CustomProxyAddr: hp,
			})
		}
		if srcPID := strings.TrimSpace(ch[model.KeySourceProxyID]); srcPID != "" {
			for _, p := range a.userProxies {
				if p.ID == srcPID {
					return source.NewHTTPClient(0, source.ProxyConfig{
						UseSystemProxy:  a.settings.useSystemHTTPProxy,
						UseCustomProxy:  true,
						CustomProxyType: p.Type,
						CustomProxyAddr: p.URLString(),
					})
				}
			}
			return nil, fmt.Errorf("频道绑定的代理 %q 不存在或已被删除", srcPID)
		}
		if strings.TrimSpace(ch[model.KeySourceDirectProxy]) == "1" {
			return source.NewHTTPClient(0, source.ProxyConfig{
				UseSystemProxy: false,
				UseCustomProxy: false,
			})
		}
	}
	if cfg != nil && cfg.DirectProxy() {
		return source.NewHTTPClient(0, source.ProxyConfig{
			UseSystemProxy: false,
			UseCustomProxy: false,
		})
	}
	if cfg != nil && strings.TrimSpace(cfg.ProxyID) != "" {
		for _, p := range a.userProxies {
			if p.ID == cfg.ProxyID {
				return source.NewHTTPClient(0, source.ProxyConfig{
					UseSystemProxy:  a.settings.useSystemHTTPProxy,
					UseCustomProxy:  true,
					CustomProxyType: p.Type,
					CustomProxyAddr: p.URLString(),
				})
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

func (a *app) loadPersistedStateFromStore() {
	if a.store == nil {
		return
	}
	if raw, ok, err := a.store.GetSetting(kvKeyUIState); err == nil && ok && strings.TrimSpace(raw) != "" {
		dto := a.settings.toDTO(a.sidebarWidth, a.collapsed)
		if err := json.Unmarshal([]byte(raw), &dto); err == nil {
			a.settings = dto.toSettings()
			if a.settings.customUserAgent == "" {
				a.settings.customUserAgent = defaultPlatformUserAgent()
			}
			if a.settings.subProvider == "" || a.settings.subProvider == "Apple 系统翻译" {
				a.settings.subProvider = "免费翻译（Edge 通道）"
			}
			if dto.SidebarWidth > 0 {
				a.sidebarWidth = clampSidebarWidth(dto.SidebarWidth)
			}
			a.collapsed = dto.SidebarCollapsed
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
}

func (a *app) persistUIState() error {
	if a.store == nil {
		return nil
	}
	dto := a.settings.toDTO(a.sidebarWidth, a.collapsed)
	data, err := json.Marshal(dto)
	if err != nil {
		return err
	}
	return a.store.SetSetting(kvKeyUIState, string(data))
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
	dispatchSync           func(func())
	mainWin                func() *mygo.Window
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
	openConfigForm         func(title string)
	closeConfigForm        func()
	focusMain              func()
	invalidateAll          func()
}

func (a *app) setWindowHooks(h windowHooks) {
	a.dispatchMu.Lock()
	a.dispatchFn = h.dispatch
	a.dispatchSyncFn = h.dispatchSync
	a.mainWinFn = h.mainWin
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
	a.openConfigFormFn = h.openConfigForm
	a.closeConfigFormFn = h.closeConfigForm
	a.focusMainFn = h.focusMain
	a.invalidateAllFn = h.invalidateAll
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

func (a *app) dispatchSync(fn func()) {
	a.dispatchMu.RLock()
	d := a.dispatchSyncFn
	a.dispatchMu.RUnlock()
	if d != nil {
		d(fn)
		return
	}
	fn()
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

func (a *app) invalidateOtherWindows() {
	a.dispatchMu.RLock()
	fn := a.invalidateAllFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn()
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

func (a *app) hasConfigFormWindow() bool {
	a.dispatchMu.RLock()
	has := a.openConfigFormFn != nil
	a.dispatchMu.RUnlock()
	return has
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
	a.openChannelInPlayerFromConfig(a.activeConfigID, ch, playlist, idx)
}

func (a *app) bumpConfigRev(id string) {
	if a.configRevs == nil {
		a.configRevs = make(map[string]uint64)
	}
	a.configRevs[id]++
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
	if cfgs, err := a.store.ListConfigs(); err == nil {
		for _, c := range cfgs {
			c.NormalizeDefaults()
		}
		a.configs = cfgs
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
	} else if firstErr == nil {
		firstErr = err
	}
	if proxies, err := a.store.ListUserProxies(); err == nil {
		a.userProxies = proxies
	} else if firstErr == nil {
		firstErr = err
	}
	if firstErr != nil {
		a.setNotice("读取本地数据异常："+firstErr.Error(), true)
	}
	a.reconcileActiveConfig()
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
	a.rebuildFavoriteIndex()
	return nil
}

func (a *app) refreshFavoritesAsync() {
	if a.store == nil {
		a.setNotice("收藏列表已刷新", false)
		return
	}
	st := a.store
	startRev := a.favoritesRev
	if !a.beginStoreWrite() {
		return
	}
	go func() {
		favs, err := st.ListFavorites()
		a.endStoreWrite()
		a.dispatch(func() {
			if err != nil {
				a.setNotice("刷新收藏列表失败："+err.Error(), true)
				return
			}
			if a.favoritesRev != startRev {
				// Newer favorite mutation already applied in memory; discard stale snapshot.
				return
			}
			a.favorites = favs
			a.rebuildFavoriteIndex()
			a.setNotice("收藏列表已刷新", false)
		})
	}()
}

func (a *app) reconcileActiveConfig() {
	if cur := a.findConfigByID(a.activeConfigID); cur != nil && !cur.Archive {
		return
	}
	a.activeConfigID = ""
	for _, c := range a.configs {
		if c.Selected && !c.Archive {
			a.activeConfigID = c.ID
			return
		}
	}
}

func (a *app) rebuildFavoriteIndex() {
	idx := make(map[string]bool, len(a.favorites))
	for _, f := range a.favorites {
		idx[f.Key] = true
	}
	a.favoriteKeys = idx
}

func (a *app) findConfigByID(id string) *model.Config {
	for _, cfg := range a.configs {
		if cfg.ID == id {
			return cfg
		}
	}
	return nil
}

// activeConfig returns the explicitly selected non-archived configuration, or nil if none is applied.
func (a *app) activeConfig() *model.Config {
	if cfg := a.findConfigByID(a.activeConfigID); cfg != nil && !cfg.Archive {
		return cfg
	}
	return nil
}

func (a *app) selectConfig(id string) error {
	if id != "" {
		cfg := a.findConfigByID(id)
		if cfg == nil {
			err := fmt.Errorf("配置不存在")
			a.setNotice("切换配置失败："+err.Error(), true)
			return err
		}
		if cfg.Archive {
			err := fmt.Errorf("已归档的配置不能应用")
			a.setNotice("切换配置失败："+err.Error(), true)
			return err
		}
	}
	if a.store != nil {
		if err := a.store.SelectConfig(id); err != nil {
			a.setNotice("切换配置失败："+err.Error(), true)
			return err
		}
	}
	a.selectionEpoch++
	a.previewPaused = false
	a.activeConfigID = id
	a.selectedFilter = ""
	a.homeSelectedID = ""
	a.batchSelectMode = false
	clear(a.batchSelected)
	a.batchMoveModalOpen = false
	a.channelMenuOpenKey = ""
	for _, cfg := range a.configs {
		cfg.Selected = cfg.ID == id
	}
	return nil
}

// applyCommittedNewConfig inserts an already-normalized, already-persisted new Config into
// in-memory state with zero cloning, zero re-normalization, and zero JSON marshaling.
func (a *app) applyCommittedNewConfig(cfg *model.Config, activate bool) {
	if existing := a.findConfigByID(cfg.ID); existing != nil {
		*existing = *cfg
	} else {
		a.configs = append(a.configs, cfg)
	}
	a.bumpConfigRev(cfg.ID)
	if activate {
		a.selectionEpoch++
		a.previewPaused = false
		a.activeConfigID = cfg.ID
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
		prepared.Config.Selected = false
		a.applyCommittedNewConfig(prepared.Config, false)
		if onSuccess != nil {
			onSuccess(prepared.Config)
		}
		return
	}
	prepared.AutoAssignSeq = true
	prepared.Config.Selected = false
	st := a.store
	beforeWrite := a.testBeforeStoreWrite
	if !a.beginStoreWrite() {
		if onError != nil {
			onError(errors.New("应用正在退出"))
		}
		return
	}
	go func() {
		var saveErr error
		func() {
			defer a.endStoreWrite()
			if beforeWrite != nil {
				beforeWrite()
			}
			saveErr = st.SavePreparedConfigWithDeps(prepared, expectedDeps)
		}()
		a.dispatch(func() {
			if saveErr != nil {
				if onError != nil {
					onError(saveErr)
				}
				return
			}
			a.applyCommittedNewConfig(prepared.Config, false)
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
		return fmt.Errorf("配置为空")
	}
	cp := cloneConfig(cfg)
	existing := a.findConfigByID(cp.ID)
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
			return fmt.Errorf("已归档的配置不能设为当前应用配置")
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
			err = a.store.SavePreparedAndSelectConfig(p)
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
		a.configs = append(a.configs, cp)
	}
	a.bumpConfigRev(cp.ID)
	if effectiveActivate {
		a.selectionEpoch++
		a.previewPaused = false
		a.activeConfigID = cp.ID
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

func (a *app) deleteConfig(id string) error {
	prevActive := a.activeConfigID
	if a.store != nil {
		nextID, err := a.store.DeleteConfigAndReconcile(id)
		if err != nil {
			a.setNotice("删除配置失败："+err.Error(), true)
			return err
		}
		a.configs = slices.DeleteFunc(a.configs, func(c *model.Config) bool { return c.ID == id })
		a.bumpConfigRev(id)
		a.selectionEpoch++
		a.activeConfigID = nextID
		for _, c := range a.configs {
			c.Selected = c.ID == nextID
		}
	} else {
		a.configs = slices.DeleteFunc(a.configs, func(c *model.Config) bool { return c.ID == id })
		a.bumpConfigRev(id)
		a.selectionEpoch++
		a.reconcileActiveConfig()
		for _, c := range a.configs {
			c.Selected = c.ID == a.activeConfigID
		}
	}
	if a.activeConfigID != prevActive {
		a.previewPaused = false
		a.selectedFilter = ""
		a.homeSelectedID = ""
	}
	a.setNotice("已删除配置", false)
	return nil
}

func (a *app) toggleArchiveConfig(cfg *model.Config) error {
	if cfg == nil {
		return nil
	}
	prevActive := a.activeConfigID
	nextArchive := !cfg.Archive
	title := cfg.DisplayTitle()

	if a.store != nil {
		activeID, rowRev, err := a.store.SetConfigArchiveAndReconcileWithRev(cfg.ID, nextArchive)
		if err != nil {
			a.setNotice("更新归档状态失败："+err.Error(), true)
			return err
		}
		if live := a.findConfigByID(cfg.ID); live != nil {
			if rowRev != live.Rev+1 {
				// A concurrent background CAS write committed before archive; reload so in-memory
				// channels never lag behind SQLite and later metadata edits cannot lose channels.
				if fresh, getErr := a.store.GetConfig(cfg.ID); getErr == nil {
					fresh.NormalizeDefaults()
					*live = *fresh
				} else {
					live.Archive = nextArchive
					live.Rev = rowRev
				}
			} else {
				live.Archive = nextArchive
				live.Rev = rowRev
			}
		}
		a.bumpConfigRev(cfg.ID)
		a.selectionEpoch++
		a.activeConfigID = activeID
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
			a.activeConfigID = ""
		}
		a.reconcileActiveConfig()
		for _, c := range a.configs {
			c.Selected = c.ID == a.activeConfigID
		}
	}
	if a.activeConfigID != prevActive {
		a.previewPaused = false
		a.selectedFilter = ""
		a.homeSelectedID = ""
	}

	if nextArchive {
		a.setNotice("已归档「"+title+"」", false)
	} else {
		a.setNotice("已移出归档「"+title+"」", false)
	}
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
	if cfg != nil {
		cp := source.SnapshotChannelWithSource(ch, cfg)
		return a.favoriteKeys[cp.RecomputeKey()]
	}
	return a.favoriteKeys[ch.Key()]
}

func (a *app) toggleFavorite(ch model.Channel) error {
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

func (a *app) toggleFavoriteFromConfig(cfg *model.Config, ch model.Channel) error {
	// Snapshot source-config proxy/direct policy, auth headers, and Stalker/Xtream context
	// onto BOTH primary channel and all alternate routes (Round 17 P1-1 & P2-12).
	cp := source.SnapshotChannelWithSource(ch, cfg)
	key := cp.RecomputeKey()
	cp[model.KeyEntryID] = key
	if a.store != nil {
		added, err := a.store.ToggleFavorite(cp)
		if err != nil {
			a.setNotice("更新收藏失败："+err.Error(), true)
			return err
		}
		a.favoritesRev++
		if favs, reloadErr := a.store.ListFavorites(); reloadErr == nil {
			a.favorites = favs
		} else if added {
			a.favorites = append([]model.Favorite{{Key: key, Channel: cp, CreatedAt: time.Now()}}, slices.DeleteFunc(a.favorites, func(f model.Favorite) bool { return f.Key == key })...)
			sortFavorites(a.favorites)
		} else {
			a.favorites = slices.DeleteFunc(a.favorites, func(f model.Favorite) bool { return f.Key == key })
		}
		a.rebuildFavoriteIndex()
		if added {
			a.setNotice("已收藏「"+cp.Name()+"」", false)
		} else {
			a.setNotice("已取消收藏「"+cp.Name()+"」", false)
		}
		a.invalidateOtherWindows()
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
	a.invalidateOtherWindows()
	return nil
}

type filterTabOption struct {
	value string // "" represents all channels; non-empty is an exact group-title
	label string // displayed tab label
}

func (a *app) filterOptionsForActive() []filterTabOption {
	opts := []filterTabOption{{value: "", label: model.FilterAllChannels}}
	cfg := a.activeConfig()
	if cfg == nil {
		return opts
	}
	banned := make(map[string]bool, len(cfg.BanCategoryList))
	for _, b := range cfg.BanCategoryList {
		banned[b] = true
	}
	seen := make(map[string]bool, len(cfg.CategoryList))
	for _, cat := range cfg.CategoryList {
		if banned[cat] || seen[cat] {
			continue
		}
		seen[cat] = true
		lbl := cat
		if cat == model.FilterAllChannels {
			lbl = cat + "（分组）"
		}
		opts = append(opts, filterTabOption{value: cat, label: lbl})
	}
	return opts
}

func (a *app) setNotice(msg string, isErr bool) {
	if strings.TrimSpace(msg) == "" {
		return
	}
	typ := "success"
	if isErr {
		typ = "error"
	}
	a.pendingToasts = append(a.pendingToasts, ui.Toast{
		ID:    msg,
		Title: msg,
		Type:  typ,
	})
}

func (a *app) setInfoNotice(msg string) {
	if strings.TrimSpace(msg) == "" {
		return
	}
	a.pendingToasts = append(a.pendingToasts, ui.Toast{
		ID:    msg,
		Title: msg,
		Type:  "info",
	})
}

func (a *app) flushToasts(c *ui.Context) {
	if len(a.pendingToasts) == 0 {
		return
	}
	for _, toast := range a.pendingToasts {
		c.AddToast(toast)
	}
	a.pendingToasts = a.pendingToasts[:0]
}

func cloneConfig(cfg *model.Config) *model.Config {
	if cfg == nil {
		return nil
	}
	cp := *cfg
	cp.URLTvgs = slices.Clone(cfg.URLTvgs)
	cp.CategoryList = slices.Clone(cfg.CategoryList)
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
	for k, v := range source.ParseCustomHeaders(a.settings.customHTTPHeaders) {
		if strings.EqualFold(k, "User-Agent") {
			v = a.resolveUA(v)
		}
		setHeaderCI(k, v)
	}
	// 3. Per-config explicit headers override global defaults.
	if includeConfigHeaders {
		for k, v := range cp.Headers {
			if strings.EqualFold(k, "User-Agent") {
				v = a.resolveUA(v)
			}
			setHeaderCI(k, v)
		}
	}
	cp.Headers = merged
	return cp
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
	updated := cloneConfig(cur)
	expectedDeps := toExpectedStoreDeps(depSnap)
	if refreshErr != nil {
		updated.Invalid = true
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
		a.bumpConfigRev(targetID)
		return true, nil
	}

	// Reconcile channel EntryIDs against previous channels before normalizing so unambiguous entries
	// preserve identity and ambiguous duplicates never collide with prior order-swapped IDs.
	nextChannels := make([]model.Channel, len(refreshed.Channels))
	for i, ch := range refreshed.Channels {
		nextChannels[i] = ch.Clone()
	}
	model.ReconcileRefreshedEntryIDs(cur.Channels, nextChannels)

	// Replace the FULL set of provider-owned fields (including cleared/empty values),
	// preserving user-owned Title, EPGURL, Selected, Archive, Seq, Headers, RefreshInterval, etc.
	updated.Channels = nextChannels
	updated.CategoryList = slices.Clone(refreshed.CategoryList)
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
	a.bumpConfigRev(targetID)
	return true, nil
}

// prepareRefreshedConfig builds the merged, ID-reconciled, normalized, and pre-marshaled Config
// payload off the UI thread so large refreshes never block UI rendering.
func prepareRefreshedConfig(base *model.Config, prevChannels []model.Channel, refreshed *model.Config, refreshErr error) (*store.PreparedConfigSave, error) {
	updated := shallowCloneConfig(base)
	if refreshErr != nil {
		updated.Invalid = true
		return store.PrepareConfigSaveNormalized(updated)
	}

	nextChannels := refreshed.Channels
	model.ReconcileRefreshedEntryIDs(prevChannels, nextChannels)

	// Replace the FULL set of provider-owned fields (including cleared/empty values),
	// preserving user-owned Title, EPGURL, Selected, Archive, Seq, Headers, RefreshInterval, etc.
	updated.Channels = nextChannels
	updated.CategoryList = slices.Clone(refreshed.CategoryList)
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

// reloadConfigFromStoreAsync reloads a persisted Config off the UI thread and installs it
// only if in-memory state is still behind the reloaded revision (and at least minRev).
func (a *app) reloadConfigFromStoreAsync(id string, minRev int64) {
	st := a.store
	if st == nil {
		return
	}
	go func() {
		fresh, err := st.GetConfig(id)
		if err != nil {
			return
		}
		fresh.NormalizeDefaults()
		a.dispatch(func() {
			cur := a.findConfigByID(id)
			if cur == nil || cur.Rev >= fresh.Rev || fresh.Rev < minRev {
				return
			}
			fresh.Selected = a.activeConfigID == id && !fresh.Archive
			// ReorderConfigs updates cur.Seq directly on the UI thread without bumping rev,
			// so preserve cur.Seq against an older deferred SQLite snapshot.
			fresh.Seq = cur.Seq
			*cur = *fresh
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
		a.bumpConfigRev(targetID)
		a.invalidateConfigThumbnails(cur)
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
		a.bumpConfigRev(targetID)
		a.invalidateConfigThumbnails(cur)
		return true, nil
	}
	// If cur.Rev >= newRev, in-memory state already holds newRev (or a newer revision); skip
	// any redundant reload. Only when cur.Rev is still behind newRev do we reconcile off-thread.
	if cur.Rev < newRev && a.store != nil {
		a.reloadConfigFromStoreAsync(targetID, newRev)
	}
	return true, nil
}

func (a *app) refreshConfigAsync(cfg *model.Config) {
	if !isConfigRefreshable(cfg) || a.busyMessage != "" {
		return
	}
	var client *http.Client
	if cfg.Type != model.ConfigTypeMerge {
		var clientErr error
		client, clientErr = a.httpClientForConfig(cfg)
		if clientErr != nil {
			a.setNotice("刷新失败："+clientErr.Error(), true)
			return
		}
	}
	reqCtx := a.baseContext()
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

	a.busyMessage = "正在刷新「" + targetTitle + "」..."

	if !a.beginStoreWrite() {
		a.busyMessage = ""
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
		err := source.RefreshConfig(reqCtx, client, cfgCopy, allCopy)
		if reqCtx.Err() != nil || errors.Is(err, context.Canceled) {
			finishWrite()
			a.dispatch(func() {
				a.busyMessage = ""
			})
			return
		}
		// Reconcile IDs, normalize, marshal JSON, and atomically commit to SQLite completely off the UI thread.
		prepared, saveErr := prepareRefreshedConfig(baseSnap, baseSnap.Channels, cfgCopy, err)
		var newRev int64
		persisted := false
		if saveErr == nil && st != nil {
			newRev, saveErr = st.SavePreparedConfigCASWithDeps(prepared, expectedDBRev, expectedDeps)
			persisted = saveErr == nil
		}
		finishWrite()
		a.dispatch(func() {
			a.busyMessage = ""
			if reqCtx.Err() != nil || errors.Is(err, context.Canceled) {
				return
			}
			applied, commitErr := a.applyPreparedCommittedRefresh(targetID, startRev, depSnap, prepared, newRev, persisted, saveErr)
			if commitErr != nil {
				a.setNotice("保存刷新结果失败："+commitErr.Error(), true)
				return
			}
			if !applied {
				a.setNotice("配置或其来源在刷新期间已变更，已跳过本次结果", false)
				return
			}
			if err != nil {
				a.setNotice("刷新失败："+err.Error(), true)
				return
			}
			a.setNotice(fmt.Sprintf("已刷新「%s」，共 %d 个频道", targetTitle, prepared.Config.ChannelCount), false)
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

func formatBatchRefreshSummary(succeeded, failed, skipped int) (string, bool) {
	switch {
	case failed == 0 && skipped == 0 && succeeded > 0:
		return fmt.Sprintf("已刷新全部 %d 个配置", succeeded), false
	case succeeded == 0 && failed == 0 && skipped > 0:
		return fmt.Sprintf("已跳过 %d 个已变更的配置", skipped), false
	case failed == 0 && skipped > 0:
		return fmt.Sprintf("已刷新 %d 个配置，%d 个跳过", succeeded, skipped), false
	case succeeded > 0 && failed > 0 && skipped > 0:
		return fmt.Sprintf("已刷新 %d 个配置，%d 个失败，%d 个跳过", succeeded, failed, skipped), true
	case succeeded > 0 && failed > 0:
		return fmt.Sprintf("已刷新 %d 个配置，%d 个失败", succeeded, failed), true
	case failed > 0 && skipped > 0:
		return fmt.Sprintf("%d 个配置刷新失败，%d 个跳过", failed, skipped), true
	case failed > 0:
		return fmt.Sprintf("%d 个配置刷新失败", failed), true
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
		a.setNotice("当前没有可远程刷新的配置", false)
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
				a.dispatch(func() {
					a.triggerDueAutoRefreshesWithContext(ctx, now)
				})
			}
		}
	}()
}

func (a *app) refreshConfigIDsAsync(ids []string, isAuto bool) {
	a.refreshConfigIDsWithContextAsync(a.baseContext(), ids, isAuto)
}

func (a *app) refreshConfigIDsWithContextAsync(ctx context.Context, ids []string, isAuto bool) {
	if ctx == nil {
		ctx = a.baseContext()
	}
	if ctx.Err() != nil || a.busyMessage != "" || len(ids) == 0 {
		return
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	var primaryJobs []batchRefreshJob
	mergeIDs := make([]string, 0)
	var preFailed int
	var firstClientErr error
	var firstClientErrID string
	for _, c := range a.configs {
		if !want[c.ID] || !isConfigRefreshable(c) {
			continue
		}
		if c.Type == model.ConfigTypeMerge {
			mergeIDs = append(mergeIDs, c.ID)
		} else {
			jobClient, clientErr := a.httpClientForConfig(c)
			if clientErr != nil {
				preFailed++
				if firstClientErr == nil {
					firstClientErr = clientErr
					firstClientErrID = c.ID
				}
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
		if firstClientErr != nil {
			showNotice := !isAuto
			if isAuto {
				if a.autoRefreshLastErrAt == nil {
					a.autoRefreshLastErrAt = make(map[string]time.Time)
				}
				now := time.Now()
				if now.Sub(a.autoRefreshLastErrAt[firstClientErrID]) >= 10*time.Minute {
					a.autoRefreshLastErrAt[firstClientErrID] = now
					showNotice = true
				}
			}
			if showNotice {
				a.setNotice("刷新失败："+firstClientErr.Error(), true)
			}
		}
		return
	}
	_ = preFailed
	var client *http.Client
	if isAuto {
		a.busyMessage = fmt.Sprintf("正在自动刷新 %d 个配置...", totalJobs)
	} else {
		a.busyMessage = fmt.Sprintf("正在刷新 %d 个配置...", totalJobs)
	}
	st := a.store

	// Stage 2 builds and commits merge configs strictly against successfully persisted upstream configs.
	runMergeStage := func(succeeded, failed, skipped int) {
		if ctx.Err() != nil {
			a.busyMessage = ""
			return
		}
		var mergeJobs []batchRefreshJob
		for _, mid := range mergeIDs {
			mCfg := a.findConfigByID(mid)
			if !isConfigRefreshable(mCfg) {
				skipped++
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
			a.busyMessage = ""
			if !isAuto || failed > 0 {
				if msg, isErr := formatBatchRefreshSummary(succeeded, failed, skipped); msg != "" {
					a.setNotice(msg, isErr)
				}
			}
			return
		}
		committedCopy := make([]*model.Config, len(a.configs))
		for i, c := range a.configs {
			committedCopy[i] = shallowCloneConfig(c)
		}
		if !a.beginStoreWrite() {
			a.busyMessage = ""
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
				if ctx.Err() != nil {
					break
				}
				err := source.RefreshConfig(ctx, client, job.snapshot, committedCopy)
				if ctx.Err() != nil || errors.Is(err, context.Canceled) {
					break
				}
				prepared, saveErr := prepareRefreshedConfig(job.baseSnap, job.baseSnap.Channels, job.snapshot, err)
				var newRev int64
				persisted := false
				if saveErr == nil && st != nil {
					newRev, saveErr = st.SavePreparedConfigCASWithDeps(prepared, job.expectedDBRev, job.expectedDeps)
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
			a.dispatch(func() {
				a.busyMessage = ""
				if ctx.Err() != nil {
					return
				}
				for _, r := range results {
					applied, commitErr := a.applyPreparedCommittedRefresh(r.job.id, r.job.startRev, r.job.depSnap, r.prepared, r.newRev, r.persisted, r.saveErr)
					switch {
					case commitErr != nil || (applied && r.err != nil):
						failed++
					case !applied:
						skipped++
					default:
						succeeded++
					}
				}
				if !isAuto || failed > 0 {
					if msg, isErr := formatBatchRefreshSummary(succeeded, failed, skipped); msg != "" {
						a.setNotice(msg, isErr)
					}
				}
			})
		}()
	}

	if len(primaryJobs) == 0 {
		runMergeStage(0, 0, 0)
		return
	}

	// Stage 1 refreshes and commits all primary (non-merge) configs off the UI thread first.
	if !a.beginStoreWrite() {
		a.busyMessage = ""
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
			if ctx.Err() != nil {
				break
			}
			err := source.RefreshConfig(ctx, job.client, job.snapshot, nil)
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				break
			}
			prepared, saveErr := prepareRefreshedConfig(job.baseSnap, job.baseSnap.Channels, job.snapshot, err)
			var newRev int64
			persisted := false
			if saveErr == nil && st != nil {
				newRev, saveErr = st.SavePreparedConfigCASWithDeps(prepared, job.expectedDBRev, nil)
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
		a.dispatch(func() {
			if ctx.Err() != nil {
				a.busyMessage = ""
				return
			}
			succeeded, failed, skipped := 0, 0, 0
			for _, r := range results {
				applied, commitErr := a.applyPreparedCommittedRefresh(r.job.id, r.job.startRev, nil, r.prepared, r.newRev, r.persisted, r.saveErr)
				switch {
				case commitErr != nil || (applied && r.err != nil):
					failed++
				case !applied:
					skipped++
				default:
					succeeded++
				}
			}
			runMergeStage(succeeded, failed, skipped)
		})
	}()
}

// importDroppedFileAsync parses, normalizes, marshals, and persists a drag-and-dropped playlist
// completely off the UI thread so large drops never stall frame rendering.
func (a *app) importDroppedFileAsync(pathCopy string, winGen uint64) {
	seq := a.nextConfigSeq()
	go func() {
		cfg, err := source.ImportLocalFile(pathCopy, "")
		var prepared *store.PreparedConfigSave
		if err == nil {
			cfg.ID = store.NewID("cfg")
			cfg.Seq = seq
			cfg.Selected = true
			prepared, err = store.PrepareConfigSaveNormalized(cfg)
		}
		a.dispatch(func() {
			if a.currentMainWinGen() != winGen {
				return
			}
			if err != nil {
				a.setNotice("拖入导入失败："+err.Error(), true)
				return
			}
			a.commitPreparedNewConfigAsync(prepared, func(saved *model.Config) {
				a.setNotice(fmt.Sprintf("已导入拖入文件「%s」（%d 个频道）", saved.DisplayTitle(), saved.ChannelCount), false)
			}, func(saveErr error) {
				a.setNotice("保存失败："+saveErr.Error(), true)
			})
		})
	}()
}

func (a *app) importLocalFileDialogAsync(fromAddModal bool) {
	win := a.mainWindow()
	modalGen := a.addModalGen
	winGen := a.currentMainWinGen()
	customTitle := ""
	if fromAddModal {
		customTitle = strings.TrimSpace(a.formTitle)
		a.formError = ""
		a.addModalBusy = true
	}
	seq := a.nextConfigSeq()
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent: win,
			Title:  "选择直播源文件",
			Filters: []mygo.FileFilter{
				{Name: "直播源列表", Extensions: []string{"m3u", "m3u8", "txt"}},
			},
		})
		if err != nil {
			a.dispatch(func() {
				if fromAddModal {
					if a.addModalOpen && a.addModalGen == modalGen {
						a.addModalBusy = false
						a.formError = "打开文件对话框失败：" + err.Error()
					}
					return
				}
				if a.currentMainWinGen() != winGen {
					return
				}
				a.setNotice("打开文件对话框失败："+err.Error(), true)
			})
			return
		}
		if len(paths) == 0 {
			if fromAddModal {
				a.dispatch(func() {
					if a.addModalOpen && a.addModalGen == modalGen {
						a.addModalBusy = false
					}
				})
			}
			return
		}
		cfg, importErr := source.ImportLocalFile(paths[0], customTitle)
		var prepared *store.PreparedConfigSave
		if importErr == nil {
			cfg.ID = store.NewID("cfg")
			cfg.Seq = seq
			cfg.Selected = true
			prepared, importErr = store.PrepareConfigSaveNormalized(cfg)
		}
		a.dispatch(func() {
			a.applyPreparedLocalFileImportResult(fromAddModal, modalGen, winGen, prepared, importErr)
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
			a.formError = importErr.Error()
			return
		}
		if err := a.saveAndActivateConfig(cfg, false); err != nil {
			a.formError = "保存失败：" + err.Error()
			return
		}
		a.closeAddConfigModal()
		a.guideModalOpen = false
		a.setNotice(fmt.Sprintf("已导入本地配置「%s」（%d 个频道）", cfg.DisplayTitle(), cfg.ChannelCount), false)
		return
	}
	if a.currentMainWinGen() != winGen {
		return
	}
	if importErr != nil {
		a.setNotice("导入本地文件失败："+importErr.Error(), true)
		return
	}
	if err := a.saveAndActivateConfig(cfg, false); err != nil {
		a.setNotice("保存失败："+err.Error(), true)
		return
	}
	a.guideModalOpen = false
	a.setNotice(fmt.Sprintf("已导入本地配置「%s」（%d 个频道）", cfg.DisplayTitle(), cfg.ChannelCount), false)
}

func (a *app) applyPreparedLocalFileImportResult(fromAddModal bool, modalGen, winGen uint64, prepared *store.PreparedConfigSave, importErr error) {
	if fromAddModal {
		if !a.addModalOpen || a.addModalGen != modalGen {
			return
		}
		if importErr != nil {
			a.addModalBusy = false
			a.formError = importErr.Error()
			return
		}
		a.commitPreparedNewConfigAsync(prepared, func(saved *model.Config) {
			if a.addModalOpen && a.addModalGen == modalGen {
				a.closeAddConfigModal()
			}
			a.guideModalOpen = false
			a.setNotice(fmt.Sprintf("已导入本地配置「%s」（%d 个频道）", saved.DisplayTitle(), saved.ChannelCount), false)
		}, func(err error) {
			if a.addModalOpen && a.addModalGen == modalGen {
				a.addModalBusy = false
				a.formError = "保存失败：" + err.Error()
			}
		})
		return
	}
	if a.currentMainWinGen() != winGen {
		return
	}
	if importErr != nil {
		a.setNotice("导入本地文件失败："+importErr.Error(), true)
		return
	}
	a.commitPreparedNewConfigAsync(prepared, func(saved *model.Config) {
		a.guideModalOpen = false
		a.setNotice(fmt.Sprintf("已导入本地配置「%s」（%d 个频道）", saved.DisplayTitle(), saved.ChannelCount), false)
	}, func(err error) {
		a.setNotice("保存失败："+err.Error(), true)
	})
}

func (a *app) pickLocalVideoFileAsync() {
	win := a.quickWindow()
	qGen := a.currentQuickWinGen()
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent:   win,
			Title:    "选择本地视频文件",
			Multiple: true,
			Filters: []mygo.FileFilter{
				{Name: "视频文件", Extensions: []string{"mp4", "mkv", "mov", "ts", "flv", "webm", "avi"}},
			},
		})
		if err != nil {
			a.dispatch(func() {
				if a.currentQuickWinGen() != qGen {
					return
				}
				a.setNotice("选择视频文件失败："+err.Error(), true)
			})
			return
		}
		if len(paths) == 0 {
			return
		}
		a.dispatch(func() {
			if a.currentQuickWinGen() != qGen {
				return
			}
			prev := slices.Clone(a.localVideoHistory)
			next := slices.Clone(a.localVideoHistory)
			for _, p := range paths {
				cleanPath := normalizeLocalVideoPath(p)
				if cleanPath == "" {
					continue
				}
				name := localVideoDisplayName(cleanPath)
				next = slices.DeleteFunc(next, func(v localVideoRecord) bool {
					return normalizeLocalVideoPath(v.Path) == cleanPath
				})
				next = append([]localVideoRecord{{Name: name, Path: cleanPath}}, next...)
			}
			if len(next) > maxLocalVideoHistory {
				next = next[:maxLocalVideoHistory]
			}
			a.localVideoHistory = next
			if err := a.persistLocalVideoHistory(); err != nil {
				a.localVideoHistory = prev
				a.setNotice("保存本地视频记录失败："+err.Error(), true)
			}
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
		if u, err := client.CreateLink(linkCtx, cmd); err == nil && u != "" {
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
				for k, v := range chHdrs {
					if strings.EqualFold(strings.TrimSpace(k), name) && strings.TrimSpace(v) != "" {
						return true
					}
				}
				return false
			}
			merged := make(map[string]string, len(owner.Headers)+len(chHdrs))
			setCI := func(k, v string) {
				k = strings.TrimSpace(k)
				v = strings.TrimSpace(v)
				if k == "" || v == "" {
					return
				}
				for existing := range merged {
					if strings.EqualFold(existing, k) {
						delete(merged, existing)
						break
					}
				}
				merged[k] = v
			}
			addedCustom := false
			for k, v := range owner.Headers {
				k = strings.TrimSpace(k)
				v = strings.TrimSpace(v)
				if k == "" || v == "" {
					continue
				}
				switch strings.ToLower(k) {
				case "user-agent":
					if strings.TrimSpace(route[model.KeyHTTPUserAgent]) == "" && !hasChHeader("User-Agent") {
						if ua := a.resolveUA(v); ua != "" {
							route[model.KeyHTTPUserAgent] = ua
						}
					}
				case "referer":
					if strings.TrimSpace(route[model.KeyHTTPReferrer]) == "" && !hasChHeader("Referer") {
						route[model.KeyHTTPReferrer] = v
					}
				default:
					// Never export origin-scoped/secret headers (Authorization, Cookie, X-API-Key, etc.)
					// into plain-text M3U files.
					if !source.IsCredentialHeader(k) {
						setCI(k, v)
						addedCustom = true
					}
				}
			}
			if addedCustom {
				for k, v := range chHdrs {
					setCI(k, v)
				}
				if len(merged) > 0 {
					keys := make([]string, 0, len(merged))
					for k := range merged {
						keys = append(keys, k)
					}
					slices.Sort(keys)
					lines := make([]string, len(keys))
					for i, k := range keys {
						lines[i] = k + ": " + merged[k]
					}
					route[model.KeyHTTPHeader] = strings.Join(lines, "\n")
				}
			}
		}
		resolveRoute(route, owner)
		// Apply the shared credential-header policy after Stalker resolution so portal
		// link resolution still receives its headers while neither Authorization/Cookie
		// nor custom API keys (e.g. X-API-Key) leak into plain-text M3U exports.
		if rawHdrs := strings.TrimSpace(route[model.KeyHTTPHeader]); rawHdrs != "" {
			parsed := source.ParseCustomHeaders(rawHdrs)
			hadCred := false
			for k := range parsed {
				if source.IsCredentialHeader(k) {
					delete(parsed, k)
					hadCred = true
				}
			}
			if hadCred {
				if len(parsed) == 0 {
					delete(route, model.KeyHTTPHeader)
				} else {
					keys := make([]string, 0, len(parsed))
					for k := range parsed {
						keys = append(keys, k)
					}
					slices.Sort(keys)
					lines := make([]string, len(keys))
					for i, k := range keys {
						lines[i] = k + ": " + parsed[k]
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

// exportRequestSnapshot captures the request settings on the UI thread.
func (a *app) exportRequestSnapshot() *app {
	configs := make([]*model.Config, len(a.configs))
	for i, cfg := range a.configs {
		configs[i] = shallowCloneConfig(cfg)
	}
	return &app{
		configs:           configs,
		settings:          a.settings,
		userProxies:       slices.Clone(a.userProxies),
		httpClient:        a.httpClient,
		managedHTTPClient: a.managedHTTPClient,
		managedProxyCfg:   a.managedProxyCfg,
		uaSession:         a.uaSession,
	}
}

func (a *app) writeM3UExport(path string, content string, exported, skipped int, err error) {
	if err == nil {
		err = writeFileAtomic(path, []byte(content), 0o644)
	}
	a.dispatch(func() {
		switch {
		case err != nil:
			a.setNotice("导出失败："+err.Error(), true)
		case skipped > 0:
			a.setInfoNotice(fmt.Sprintf("已导出 %d 个频道到 %s，已跳过 %d 个无法解析的频道", exported, path, skipped))
		default:
			a.setNotice(fmt.Sprintf("已导出 %d 个频道到 %s", exported, path), false)
		}
	})
}

func (a *app) saveM3UExportPath(win *mygo.Window, title, defaultName string) string {
	save := mygo.Dialog.Save
	if a.testSaveM3UDialog != nil {
		save = a.testSaveM3UDialog
	}
	path, err := save(mygo.SaveDialogOptions{
		Parent:      win,
		Title:       title,
		DefaultPath: defaultName,
		Filters:     []mygo.FileFilter{{Name: "M3U 播放列表", Extensions: []string{"m3u"}}},
	})
	if err != nil {
		a.dispatch(func() {
			a.setNotice("打开保存对话框失败："+err.Error(), true)
		})
		return ""
	}
	return path
}

func (a *app) exportConfigM3UAsync(cfg *model.Config) {
	if cfg == nil {
		return
	}
	cp := shallowCloneConfig(cfg)
	ctx := a.baseContext()
	requests := a.exportRequestSnapshot()
	defaultName := sanitizeFilename(cp.DisplayTitle()) + ".m3u"
	win := a.mainWindow()

	go func() {
		outPath := a.saveM3UExportPath(win, "导出 M3U 播放列表", defaultName)
		if strings.TrimSpace(outPath) == "" {
			return
		}
		content, exported, skipped, err := requests.buildExportM3U(ctx, cp, cp.Channels, nil, &model.PlaylistResult{
			Categories:    cp.CategoryList,
			URLTvgs:       cp.URLTvgs,
			Catchup:       cp.Catchup,
			CatchupSource: cp.CatchupSource,
		})
		a.writeM3UExport(outPath, content, exported, skipped, err)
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
		a.setNotice("暂无可导出的收藏频道", false)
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
	win := a.mainWindow()

	go func() {
		outPath := a.saveM3UExportPath(win, "导出收藏列表", "我的收藏.m3u")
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
		a.setNotice("保存侧边栏状态失败："+err.Error(), true)
	}
}

func (a *app) toggleSidebar() {
	a.setCollapsed(!a.collapsed)
}

func (a *app) toggleSidebarCollapsed() {
	a.toggleSidebar()
	a.invalidateOtherWindows()
}

func (a *app) resetWidth() float32 {
	if a.defaultSidebarWidth > 0 {
		return clampSidebarWidth(a.defaultSidebarWidth)
	}
	return initialSidebarWidth(fallbackWindowWidth)
}

func (a *app) view(c *ui.Context) {
	if (a.activeTab == "home" && !a.settings.showChannelTab) ||
		(a.activeTab == "favorites" && !a.settings.showFavoriteTab) ||
		(a.activeTab == "configs" && !a.settings.showConfigTab) ||
		(a.activeTab == "search" && !a.settings.showSearchTab) {
		a.activeTab = a.firstVisibleTab()
	}

	_ = applyAPTVTheme(c, false, a.settings.appearance)
	tk := lobeTokens(c)
	vibrant := c.Vibrancy() && a.settings.appearance == "跟随系统"
	if vibrant {
		c.Root().Background(ui.Transparent)
	} else {
		c.Root().Background(tk.BgLayout)
	}

	c.OnShortcut(ui.Cmd, ui.KeyBackslash, a.toggleSidebarCollapsed)
	c.OnShortcut(ui.Cmd|ui.Alt, ui.KeyS, a.toggleSidebarCollapsed)
	c.OnShortcut(ui.Cmd, ui.KeyComma, a.openSettingsWindow)
	c.OnShortcut(ui.Cmd, ui.KeyL, a.openQuickPlayWindow)

	a.sidebarWidth = clampSidebarWidth(a.sidebarWidth)
	bar := c.TitleBar()
	barH := resolvedTitleBarHeight(bar)

	if a.collapsed {
		a.contentPane(c, bar, barH, true)
	} else {
		split := ui.Split(c.Key("main-split"), &a.sidebarWidth, func() {
			a.sidebarPane(c, vibrant, bar, barH)
		}, func() {
			a.contentPane(c, bar, barH, false)
		}).SplitReset(a.resetWidth()).Fill()
		if split.Changed() {
			a.sidebarWidth = clampSidebarWidth(a.sidebarWidth)
			if err := a.persistUIState(); err != nil {
				a.setNotice("保存侧边栏宽度失败："+err.Error(), true)
			}
		}
	}

	a.renderModals(c)
	a.flushToasts(c)
}

func (a *app) renderSidebarToggleButton(c *ui.Context) {
	label := "收起侧边栏"
	if a.collapsed {
		label = "展开侧边栏"
	}
	if lobeActionIcon(c.Key("sidebar-toggle"), lucide.PanelLeft(), label, false, false) {
		a.toggleSidebar()
	}
}

func (a *app) sidebarPane(c *ui.Context, vibrant bool, bar ui.TitleBar, barH float32) {
	tk := lobeTokens(c)
	col := ui.Column(c.Key("sidebar-pane")).Fill().MinWidth(0)
	if !vibrant {
		col.Background(tk.BgLayout)
	}
	col.Children(func() {
		ui.Row(c).Height(barH).Shrink(0).AlignItems(ui.Center).
			Padding(0, 8, 0, max(bar.Left+6, 12)).DragWindow().Children(func() {
			if bar.Left == 0 {
				ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
					ui.Icon(c, lucide.Tv()).FontSize(15).TextColor(tk.Text)
					ui.Text(c, "kankan").FontSize(13.5).FontWeight(600).TextColor(tk.TextHeading).SingleLine()
				})
			}
			ui.Spacer(c)
			ui.Toolbar(c.Key("sidebar-header-toolbar"), func() {
				a.renderSidebarToggleButton(c)
			}).Label("侧边栏控制")
		})

		// Primary APTV navigation sequence: 频道, 收藏, 配置, 设置 (inline window launcher), 搜索, then 我的配置.
		// Settings sits flush in slot 4 without a footer bar or harsh divider, while keeping Sidebar Up/Down
		// keyboard traversal strictly on persistent views so arrowing never pops the Settings window.
		a.syncSidebarSelection()
		tLang := func(s string) string { return i18n.T(a.settings.language, s) }
		th := c.Theme()
		sb := ui.Sidebar(c.Key("main-sidebar"), &a.sidebarSel, func() {
			if a.settings.showChannelTab {
				ui.SidebarItem(c, "home", iconGlobe, tLang("频道"))
			}
			if a.settings.showFavoriteTab {
				ui.SidebarItem(c, "favorites", iconHeartOutline, tLang("收藏"))
			}
			if a.settings.showConfigTab {
				ui.SidebarItem(c, "configs", iconFolderGear, tLang("配置"))
			}

			// Inline Settings command styled identically to SidebarItem (no footer, no divider line).
			setBtn := ui.ButtonBase(c.Key("sidebar-settings-btn")).Row().FillWidth().
				AlignItems(ui.Center).Justify(ui.Start).
				Gap(th.Space(2)).Padding(th.Space(1.5), th.Space(2)).Radius(th.Radius).Shrink(0).
				Cursor(ui.CursorPointer).Label(tLang("设置")).Tooltip("打开设置 (⌘,)")
			switch {
			case setBtn.Pressed():
				setBtn.Background(th.SurfacePressed)
			case setBtn.Hovered():
				setBtn.Background(th.SurfaceHover)
			}
			setBtn.Children(func() {
				ui.Icon(c, iconSettings).FontSize(16).TextColor(th.Accent)
				ui.Text(c, tLang("设置")).Grow(1).SingleLine()
			})
			if setBtn.Clicked() {
				a.openSettingsWindow()
			}

			if a.settings.showSearchTab {
				ui.SidebarItem(c, "search", iconSearch, tLang("搜索"))
			}

			// Retain the 我的配置 section heading even when empty, matching real APTV.
			ui.SidebarSection(c, tLang("我的配置"), nil, func() {
				for _, cfg := range a.configs {
					if cfg.Archive {
						continue
					}
					item := ui.SidebarItem(c, "cfg:"+cfg.ID, iconFolder, cfg.DisplayTitle())
					item.Children(func() {
						ui.Text(c, fmt.Sprintf("%d", cfg.ChannelCount)).FontSize(11).TextColor(tk.TextDescription).SingleLine()
						if cfg.ID == a.activeConfigID {
							ui.Icon(c, lucide.Check()).FontSize(13).TextColor(tk.Primary)
						}
					})
				}
			})
		}).Grow(1).FillWidth().Background(ui.Transparent).Label("主导航")

		if sb.Changed() {
			prevTab := a.activeTab
			if strings.HasPrefix(a.sidebarSel, "cfg:") {
				cfgID := strings.TrimPrefix(a.sidebarSel, "cfg:")
				if err := a.selectConfig(cfgID); err == nil {
					a.activeTab = "home"
				} else {
					a.sidebarSel = a.activeTab
				}
			} else {
				a.activeTab = a.sidebarSel
			}
			if a.activeTab != prevTab {
				a.batchSelectMode = false
				clear(a.batchSelected)
				a.batchMoveModalOpen = false
				a.channelMenuOpenKey = ""
			}
		}
	})
}

func (a *app) syncSidebarSelection() {
	if strings.HasPrefix(a.sidebarSel, "cfg:") {
		cfgID := strings.TrimPrefix(a.sidebarSel, "cfg:")
		cfg := a.findConfigByID(cfgID)
		if a.activeTab != "home" || cfg == nil || cfg.Archive || cfgID != a.activeConfigID {
			a.sidebarSel = a.activeTab
		}
		return
	}
	a.sidebarSel = a.activeTab
}

func (a *app) contentPane(c *ui.Context, bar ui.TitleBar, barH float32, showToggle bool) {
	tk := lobeTokens(c)
	cfg := a.activeConfig()

	leftPad := float32(16)
	if showToggle {
		if bar.Left > 0 {
			leftPad = bar.Left + 8
		} else {
			leftPad = 10
		}
	}
	rightPad := bar.Right + 12

	ui.Column(c.Key("content-pane")).Fill().MinWidth(0).Background(tk.BgLayout).Children(func() {
		ui.Row(c).Height(barH).Shrink(0).AlignItems(ui.Center).
			Padding(0, rightPad, 0, leftPad).Gap(8).Background(tk.BgContainer).DragWindow().Children(func() {
			if showToggle {
				ui.Toolbar(c.Key("collapsed-sidebar-toolbar"), func() {
					a.renderSidebarToggleButton(c)
				}).Label("侧边栏控制").Shrink(0)
			}

			switch a.activeTab {
			case "home":
				title := "频道列表"
				sub := "共 0 个频道"
				if cfg != nil {
					title = cfg.DisplayTitle()
					sub = fmt.Sprintf("共%d个频道", cfg.ChannelCount)
				}
				// Title shrinks cleanly at 720-DIP minimum width so search & toolbar controls stay inside bounds.
				ui.Column(c).Grow(1).MinWidth(32).Gap(1).Children(func() {
					ui.Text(c, title).FontSize(14).FontWeight(600).TextColor(tk.TextHeading).SingleLine()
					ui.Text(c, sub).FontSize(11).TextColor(tk.TextDescription).SingleLine()
				})
				a.renderBusyIndicator(c)
				a.renderHomeToolbar(c, cfg)

			case "favorites":
				ui.Column(c).Grow(1).MinWidth(48).Gap(1).Children(func() {
					ui.Text(c, i18n.T(a.settings.language, "收藏")).FontSize(14).FontWeight(600).TextColor(tk.TextHeading).SingleLine()
					ui.Text(c, fmt.Sprintf("共 %d 个频道", len(a.favorites))).FontSize(11).TextColor(tk.TextDescription).SingleLine()
				})
				a.renderBusyIndicator(c)
				a.renderFavoritesToolbar(c)

			case "configs":
				ui.Column(c).Grow(1).MinWidth(56).Gap(1).Children(func() {
					ui.Text(c, i18n.T(a.settings.language, "配置中心")).FontSize(14).FontWeight(600).TextColor(tk.TextHeading).SingleLine()
					ui.Text(c, fmt.Sprintf("共 %d 项配置", len(a.configs))).FontSize(11).TextColor(tk.TextDescription).SingleLine()
				})
				a.renderBusyIndicator(c)
				a.renderConfigsToolbar(c)

			case "search":
				ui.Column(c).Grow(1).MinWidth(56).Gap(1).Children(func() {
					ui.Text(c, i18n.T(a.settings.language, "聚合搜索")).FontSize(14).FontWeight(600).TextColor(tk.TextHeading).SingleLine()
					ui.Text(c, "在您添加的所有配置中搜索频道").FontSize(11).TextColor(tk.TextDescription).SingleLine()
				})
				lobeToolbarSearch(c.Key("global-search-field"), &a.globalSearchQuery, "搜索", "聚合搜索输入", 210, 88)
			}
		})
		layout.Divider(c, layout.DividerProps{})

		ui.Column(c.Key("content-body-" + a.activeTab)).Grow(1).FillWidth().MinHeight(0).Children(func() {
			a.renderTabBody(c)
		})
	})
}

func (a *app) isNarrowContentBar(c *ui.Context) bool {
	winW, _ := c.Size()
	if winW <= 0 {
		return false
	}
	sideW := float32(0)
	if !a.collapsed {
		sideW = clampSidebarWidth(a.sidebarWidth)
	}
	bar := c.TitleBar()
	return (winW - sideW - bar.Right) < 420
}

func (a *app) renderBusyIndicator(c *ui.Context) {
	if a.busyMessage == "" {
		return
	}
	tk := lobeTokens(c)
	narrow := a.isNarrowContentBar(c)
	ui.Row(c.Key("busy-indicator")).AlignItems(ui.Center).Gap(5).MaxWidth(96).MinWidth(16).Shrink(1).Tooltip(a.busyMessage).Children(func() {
		feedback.Spin(c, feedback.SpinProps{Size: theme.Small}, nil)
		if !narrow {
			ui.Text(c, "刷新中").FontSize(11).TextColor(tk.TextDescription).SingleLine().Shrink(1)
		}
	})
}

func (a *app) renderToolbarButton(c *ui.Context, key, label, tooltip string, icon *ui.SVG, disabled bool) bool {
	return lobeActionIcon(c.Key(key), icon, label, false, disabled)
}

func (a *app) renderHomeToolbar(c *ui.Context, cfg *model.Config) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	narrow := a.isNarrowContentBar(c)

	ui.Toolbar(c.Key("home-toolbar"), func() {
		if a.renderToolbarButton(c, "toolbar-quick-play", "快速播放", "快速播放 (⌘L)", lucide.Tv(), false) {
			a.openQuickPlayWindow()
		}

		if cfg != nil {
			// Real APTV toolbar group popover: 全部频道 ▾ with 编辑分类 + per-group counts.
			opts := a.filterOptionsForActive()
			curFilterLabel := tr("全部频道")
			for _, opt := range opts {
				if opt.value == a.selectedFilter {
					curFilterLabel = opt.label
					break
				}
			}
			groupCounts := make(map[string]int, len(opts))
			banned := make(map[string]bool, len(cfg.BanCategoryList))
			for _, b := range cfg.BanCategoryList {
				banned[b] = true
			}
			totalVisible := 0
			for _, ch := range cfg.Channels {
				if banned[ch.Group()] {
					continue
				}
				totalVisible++
				groupCounts[ch.Group()]++
			}
			buildFilterMenu := func(m *ui.Menu) {
				if m.Item(tr("编辑分类")).Chosen() {
					a.openCategoryManageModal(cfg)
				}
				m.Separator()
				for _, opt := range opts {
					cnt := totalVisible
					if opt.value != "" {
						cnt = groupCounts[opt.value]
					}
					itemLabel := fmt.Sprintf("%s (%d)", opt.label, cnt)
					if m.Item(itemLabel).Checked(a.selectedFilter == opt.value).Chosen() {
						a.selectedFilter = opt.value
						a.homeSelectedID = ""
					}
				}
			}
			if narrow {
				fBtn := action.ActionIcon(c.Key("home-group-menu"), lucide.Filter(), action.ActionIconProps{
					Variant:   action.ActionIconBorderless,
					Active:    a.selectedFilter != "",
					BlockSize: 28,
					GlyphSize: 15,
					Title:     "频道分类筛选",
				})
				fBtn.Menu(buildFilterMenu)
			} else {
				lobeMenuButton(c.Key("home-group-menu"), curFilterLabel, "频道分类筛选", "切换频道分组或编辑分类", a.selectedFilter != "", buildFilterMenu)
			}

			if isConfigRefreshable(cfg) {
				if a.renderToolbarButton(c, "toolbar-refresh", "刷新", "刷新当前配置", lucide.RefreshCw(), a.busyMessage != "") {
					a.previewPaused = false
					a.refreshConfigAsync(cfg)
				}
			}

			// Real APTV ellipsis menu: quick play, list style, preview controls, add channel, batch mode.
			moreBtn := action.ActionIcon(c.Key("home-more-menu"), lucide.Ellipsis(), action.ActionIconProps{
				Variant:   action.ActionIconBorderless,
				BlockSize: 28,
				GlyphSize: 15,
				Title:     "更多操作",
			})
			moreBtn.Menu(func(m *ui.Menu) {
				if m.Item(tr("快速播放")).Chosen() {
					a.openQuickPlayWindow()
				}
				m.Separator()
				styleIsList := a.settings.listStyle == "单列表" || a.settings.listStyle == "列表"
				if m.Item(tr("宫格")).Checked(a.settings.listStyle == "宫格" || a.settings.listStyle == "").Chosen() {
					a.settings.listStyle = "宫格"
					_ = a.persistUIState()
				}
				if m.Item(tr("单列表")).Checked(styleIsList).Chosen() {
					a.settings.listStyle = "单列表"
					_ = a.persistUIState()
				}
				if m.Item(tr("简洁")).Checked(a.settings.listStyle == "简洁").Chosen() {
					a.settings.listStyle = "简洁"
					_ = a.persistUIState()
				}
				m.Separator()
				if m.Item("刷新无预览频道").Chosen() {
					a.refreshMissingPreviewsForActive()
				}
				if a.previewPaused {
					if m.Item("恢复获取预览图").Chosen() {
						a.resumeFetchingPreviews()
					}
				} else {
					if m.Item("停止获取预览图").Chosen() {
						a.stopFetchingPreviews()
					}
				}
				if isConfigWritable(cfg) {
					m.Separator()
					if m.Item("添加单个频道").Chosen() {
						a.openAddChannelModalTab(cfg.ID, 0)
					}
					if m.Item("添加多个频道").Chosen() {
						a.openAddChannelModalTab(cfg.ID, 1)
					}
					if m.Item("添加融合频道").Chosen() {
						a.openAddChannelModalTab(cfg.ID, 2)
					}
				}
				m.Separator()
				batchLbl := "批量选择频道"
				if a.batchSelectMode {
					batchLbl = "退出批量选择"
				}
				if m.Item(batchLbl).Chosen() {
					a.batchSelectMode = !a.batchSelectMode
					clear(a.batchSelected)
				}
			})
		}
	}).Label("频道操作").Shrink(0)

	if cfg != nil {
		if narrow {
			lobeToolbarSearch(c.Key("toolbar-search"), &a.searchQuery, "搜索频道", "搜索频道", 112, 56)
		} else {
			lobeToolbarSearch(c.Key("toolbar-search"), &a.searchQuery, "搜索频道", "搜索频道", 148, 72)
		}
	}
}

func (a *app) renderFavoritesToolbar(c *ui.Context) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	ui.Toolbar(c.Key("fav-toolbar"), func() {
		if a.renderToolbarButton(c, "fav-sync", "同步收藏", "刷新收藏列表", lucide.RefreshCw(), false) {
			a.refreshFavoritesAsync()
		}
		if a.renderToolbarButton(c, "fav-share", "导出收藏", "导出收藏为 M3U", lucide.Share(), false) {
			a.exportFavoritesM3UAsync()
		}
		styleBtn := action.ActionIcon(c.Key("fav-style-menu"), lucide.LayoutGrid(), action.ActionIconProps{
			Variant:   action.ActionIconBorderless,
			BlockSize: 28,
			GlyphSize: 15,
			Title:     "列表样式",
		})
		styleBtn.Menu(func(m *ui.Menu) {
			styleIsList := a.settings.listStyle == "单列表" || a.settings.listStyle == "列表"
			if m.Item(tr("宫格")).Checked(a.settings.listStyle == "宫格" || a.settings.listStyle == "").Chosen() {
				a.settings.listStyle = "宫格"
				_ = a.persistUIState()
			}
			if m.Item(tr("单列表")).Checked(styleIsList).Chosen() {
				a.settings.listStyle = "单列表"
				_ = a.persistUIState()
			}
			if m.Item(tr("简洁")).Checked(a.settings.listStyle == "简洁").Chosen() {
				a.settings.listStyle = "简洁"
				_ = a.persistUIState()
			}
		})
	}).Label("收藏操作").Shrink(1)

	lobeToolbarSearch(c.Key("fav-search-field"), &a.favSearchQuery, "搜索", "搜索收藏", 150, 76)
}

func (a *app) renderConfigsToolbar(c *ui.Context) {
	if a.configsEditMode {
		if a.configsEditSelected == nil {
			a.configsEditSelected = make(map[string]bool)
		}
		visibleIDs := a.visibleConfigIDs()
		var selectedVisible []string
		for _, id := range visibleIDs {
			if a.configsEditSelected[id] {
				selectedVisible = append(selectedVisible, id)
			}
		}
		selectedCount := len(selectedVisible)
		allSelected := len(visibleIDs) > 0 && selectedCount == len(visibleIDs)
		ui.Toolbar(c.Key("cfg-edit-toolbar"), func() {
			selLbl := "全选"
			if allSelected {
				selLbl = "取消全选"
			}
			if action.Button(c.Key("cfg-edit-sel-all"), selLbl, action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(len(visibleIDs) == 0).Clicked() {
				if allSelected {
					for _, id := range visibleIDs {
						delete(a.configsEditSelected, id)
					}
				} else {
					for _, id := range visibleIDs {
						a.configsEditSelected[id] = true
					}
				}
			}
			delLbl := "删除所选"
			if selectedCount > 0 {
				delLbl = fmt.Sprintf("删除所选 (%d)", selectedCount)
			}
			if action.Button(c.Key("cfg-edit-del-sel"), delLbl, action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(selectedCount == 0).TextColor(lobeTokens(c).Error).Clicked() {
				a.configsBatchDeleteIDs = slices.Clone(selectedVisible)
				a.configsBatchDeleteOpen = true
			}
			if action.Button(c.Key("cfg-edit-done"), "完成", action.ButtonProps{
				Variant: action.Primary,
				Size:    theme.Small,
			}).Clicked() {
				a.configsEditMode = false
				clear(a.configsEditSelected)
			}
		}).Label("编辑配置操作").Shrink(0)
		return
	}

	lobeToolbarSearch(c.Key("cfg-search-field"), &a.cfgSearchQuery, "搜索配置", "搜索配置", 148, 76)

	ui.Toolbar(c.Key("cfg-toolbar"), func() {
		if a.renderToolbarButton(c, "cfg-scan", "扫源工具", "扫源工具", lucide.ScanSearch(), false) {
			a.openScanModal()
		}
		if a.renderToolbarButton(c, "cfg-refresh-all", "刷新全部配置", "刷新全部可远程刷新的配置", lucide.RefreshCw(), a.busyMessage != "") {
			a.refreshAllConfigsAsync()
		}

		kc := c.Key("cfg-add-menu")
		addBtn := action.StyleButton(kc, ui.ButtonBase(kc), "", action.ButtonProps{
			Variant: action.Primary,
			Size:    theme.Small,
		}).Label("添加配置").Tooltip("添加配置")
		addBtn.Children(func() {
			ui.Icon(c, lucide.Plus()).FontSize(14)
			ui.Icon(c, lucide.ChevronDown()).FontSize(11)
		})
		addBtn.Menu(func(m *ui.Menu) {
			if m.Item("订阅配置").Chosen() {
				a.openAddConfigModal(0)
			}
			if m.Item("本地配置").Chosen() {
				// Match real APTV: selecting 本地配置 opens the native file chooser directly.
				a.importLocalFileDialogAsync(false)
			}
			if m.Item("空白配置").Chosen() {
				a.openAddConfigModal(2)
			}
			if m.Item("聚合配置").Chosen() {
				a.openAddConfigModal(3)
			}
			if m.Item("Xtream Codes").Chosen() {
				a.openAddConfigModal(4)
			}
			if m.Item("Stalker Portal").Chosen() {
				a.openAddConfigModal(5)
			}
			m.Separator()
			if m.Item("粘贴文本导入...").Chosen() {
				a.openAddConfigModal(1)
			}
			if m.Item("局域网传源...").Chosen() {
				a.openLANUploadModal()
			}
		})

		if action.Button(c.Key("cfg-edit-toggle"), "编辑", action.ButtonProps{
			Variant: action.Filled,
			Size:    theme.Small,
		}).Disabled(len(a.configs) == 0).Clicked() {
			a.configsEditMode = true
			clear(a.configsEditSelected)
		}
	}).Label("配置操作").Shrink(1)
}

func (a *app) visibleConfigIDs() []string {
	q := strings.TrimSpace(strings.ToLower(a.cfgSearchQuery))
	ids := make([]string, 0, len(a.configs))
	for _, cfg := range a.configs {
		if cfg.Archive && !a.showArchivedConfigs {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(cfg.DisplayTitle()), q) && !strings.Contains(strings.ToLower(cfg.RemoteURL), q) {
			continue
		}
		ids = append(ids, cfg.ID)
	}
	return ids
}

func main() {
	if !mygo.App.RequestSingleInstanceLock() {
		return
	}

	dbPath, err := store.DefaultDBPath()
	if err != nil {
		log.Fatalf("resolve db path: %v", err)
	}
	st, recoveredBackup, err := store.OpenOrRecover(dbPath)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer st.Close()

	a := newAppWithStore(st)
	if recoveredBackup != "" {
		a.setNotice("检测到本地数据库损坏，已隔离备份至 "+filepath.Base(recoveredBackup)+" 并重建", true)
	}
	wm := &windowManager{app: a}
	a.onCollapsedChange = wm.syncSidebarMenu
	wm.bindAppHooks()
	wm.setupMenu()

	mygo.App.OnSecondInstance(func(_ []string, _ string) {
		// Both URL schemes (aptv://, kankan://) and registered playlist file associations
		// (.m3u, .m3u8, .txt) are forwarded automatically by MyGo to OnOpenURL and OnOpenFile.
		wm.openMainWindow()
	})
	mygo.App.OnOpenURL(func(rawURL string) {
		a.handleDeepLink(rawURL)
	})
	mygo.App.OnOpenFile(func(path string) {
		ext := strings.ToLower(filepath.Ext(path))
		switch ext {
		case ".m3u", ".m3u8", ".txt":
			wm.openMainWindow()
			a.importDroppedFileAsync(path, a.currentMainWinGen())
		case ".mp4", ".mkv", ".mov", ".ts", ".flv", ".webm", ".avi":
			cleanPath := normalizeLocalVideoPath(path)
			ch := model.Channel{
				model.KeyName:       localVideoDisplayName(cleanPath),
				model.KeyURL:        filePathToURL(cleanPath),
				model.KeyGroupTitle: "本地视频",
			}
			ch.EnsureKey()
			a.openTrustedLocalVideo(ch, []model.Channel{ch}, 0)
		}
	})
	mygo.App.OnWindowAllClosed(func() {
		if runtime.GOOS != "darwin" {
			mygo.App.Quit()
		}
	})
	mygo.App.OnActivate(func(hasVisibleWindows bool) {
		if !hasVisibleWindows {
			wm.openMainWindow()
		}
	})
	schedulerCtx, cancelScheduler := context.WithCancel(context.Background())
	defer cancelScheduler()
	a.appCtx = schedulerCtx
	a.appCancel = cancelScheduler

	mygo.App.WhenReady(func() {
		wm.openMainWindow()
		a.startAutoRefreshScheduler(schedulerCtx)
		a.refreshNetworkStatusAsync()
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
	cancelScheduler()
	wm.closeDispatch()
	a.shutdown()
}
