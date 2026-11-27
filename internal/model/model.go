package model

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
)

// ConfigType matches the 8 configuration source types in APTV.
type ConfigType string

const (
	ConfigTypeRemote  ConfigType = "remote"
	ConfigTypeLocal   ConfigType = "local"
	ConfigTypeBlank   ConfigType = "blank"
	ConfigTypeLike    ConfigType = "like"
	ConfigTypeAll     ConfigType = "all"
	ConfigTypeXtream  ConfigType = "xtream"
	ConfigTypeStalker ConfigType = "stalker"
	ConfigTypeMerge   ConfigType = "merge"
)

// DisplayName returns the Chinese UI label for a ConfigType.
func (t ConfigType) DisplayName() string {
	switch t {
	case ConfigTypeRemote:
		return "订阅"
	case ConfigTypeLocal:
		return "本地"
	case ConfigTypeBlank:
		return "空白"
	case ConfigTypeLike:
		return "收藏模板"
	case ConfigTypeAll:
		return "全部"
	case ConfigTypeXtream:
		return "Xtream"
	case ConfigTypeStalker:
		return "Stalker"
	case ConfigTypeMerge:
		return "聚合"
	default:
		return string(t)
	}
}

// Standard kebab-case channel dictionary keys (import/export zero-mapping).
const (
	KeyName             = "name"
	KeyURL              = "url"
	KeyTvgID            = "tvg-id"
	KeyTvgName          = "tvg-name"
	KeyTvgLogo          = "tvg-logo"
	KeyTvgCountry       = "tvg-country"
	KeyTvgLanguage      = "tvg-language"
	KeyTvgChno          = "tvg-chno"
	KeyTvgShift         = "tvg-shift"
	KeyGroupTitle       = "group-title"
	KeyCatchup          = "catchup"
	KeyCatchupSource    = "catchup-source"
	KeyHTTPUserAgent    = "http-user-agent"
	KeyHTTPReferrer     = "http-referrer"
	KeyHTTPHeader       = "http-header"
	KeyHTTPProxy        = "http-proxy"
	KeySOCKS5Proxy      = "socks5-proxy"
	KeySubChannels      = "sub-channels"
	KeySubChannelsCount = "sub-channels-count"
	KeyChannelKey       = "key"
	KeySeq              = "seq"
	KeyStalkerCmd       = "stalker-cmd"
	KeyStreamID         = "stream-id"
)

const (
	DefaultRefreshIntervalMinutes = 480
	DefaultUntitledChannel        = "无标题"
	DefaultUncategorizedGroup     = "未分类"
	FilterAllChannels             = "全部频道"
)

// Channel stores channel metadata and playback attributes in a flexible dictionary.
type Channel map[string]string

// Clone returns a shallow copy of the channel map.
func (ch Channel) Clone() Channel {
	if ch == nil {
		return Channel{}
	}
	cp := make(Channel, len(ch))
	for k, v := range ch {
		cp[k] = v
	}
	return cp
}

// Name returns the display title, falling back to tvg-name or "无标题".
func (ch Channel) Name() string {
	if v := strings.TrimSpace(ch[KeyName]); v != "" {
		return v
	}
	if v := strings.TrimSpace(ch[KeyTvgName]); v != "" {
		return v
	}
	return DefaultUntitledChannel
}

// URL returns the primary stream URL.
func (ch Channel) URL() string {
	return strings.TrimSpace(ch[KeyURL])
}

// Group returns the category name, falling back to "未分类".
func (ch Channel) Group() string {
	if v := strings.TrimSpace(ch[KeyGroupTitle]); v != "" {
		return v
	}
	return DefaultUncategorizedGroup
}

// TvgID returns tvg-id.
func (ch Channel) TvgID() string { return strings.TrimSpace(ch[KeyTvgID]) }

// TvgName returns tvg-name.
func (ch Channel) TvgName() string { return strings.TrimSpace(ch[KeyTvgName]) }

// TvgLogo returns tvg-logo.
func (ch Channel) TvgLogo() string { return strings.TrimSpace(ch[KeyTvgLogo]) }

// Key returns a stable deduplication key derived from name + url (cached in KeyChannelKey).
func (ch Channel) Key() string {
	if v := strings.TrimSpace(ch[KeyChannelKey]); v != "" {
		return v
	}
	sum := sha1.Sum([]byte(strings.ToLower(strings.TrimSpace(ch.Name())) + "\x00" + ch.URL()))
	return hex.EncodeToString(sum[:8])
}

// EnsureKey populates KeyChannelKey if missing.
func (ch Channel) EnsureKey() {
	if strings.TrimSpace(ch[KeyChannelKey]) == "" {
		ch[KeyChannelKey] = ch.Key()
	}
}

// IsIPv6 reports whether the channel's URL host is a literal IPv6 address.
func (ch Channel) IsIPv6() bool {
	u, err := url.Parse(ch.URL())
	if err != nil {
		return false
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	return ip != nil && ip.To4() == nil
}

// SubChannels decodes alternate routes stored in KeySubChannels.
func (ch Channel) SubChannels() []Channel {
	raw := strings.TrimSpace(ch[KeySubChannels])
	if raw == "" {
		return nil
	}
	var subs []Channel
	if err := json.Unmarshal([]byte(raw), &subs); err != nil {
		return nil
	}
	return subs
}

// SetSubChannels stores alternate routes and updates sub-channels-count.
func (ch Channel) SetSubChannels(subs []Channel) {
	if len(subs) == 0 {
		delete(ch, KeySubChannels)
		delete(ch, KeySubChannelsCount)
		return
	}
	data, err := json.Marshal(subs)
	if err != nil {
		return
	}
	ch[KeySubChannels] = string(data)
	ch[KeySubChannelsCount] = strconv.Itoa(len(subs))
}

// SubChannelCount returns the number of alternate routes.
func (ch Channel) SubChannelCount() int {
	if v := strings.TrimSpace(ch[KeySubChannelsCount]); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return len(ch.SubChannels())
}

// Config represents a live-TV source configuration (remote, local, blank, merge, xtream, stalker).
type Config struct {
	ID                 string            `json:"id"`
	Title              string            `json:"title"`
	Type               ConfigType        `json:"configType"`
	RemoteURL          string            `json:"remoteUrl,omitempty"`
	Username           string            `json:"username,omitempty"`
	Password           string            `json:"password,omitempty"` // Reused for MAC address on Stalker
	EPGURL             string            `json:"epgUrl,omitempty"`
	URLTvgs            []string          `json:"urlTvgs,omitempty"`
	Catchup            string            `json:"catchup,omitempty"`
	CatchupSource      string            `json:"catchupSource,omitempty"`
	Headers            map[string]string `json:"headers,omitempty"`
	MetaData           map[string]string `json:"metaData,omitempty"`
	ExtraInfo          string            `json:"extraInfo,omitempty"`
	Channels           []Channel         `json:"channels,omitempty"`
	CategoryList       []string          `json:"categoryList,omitempty"`
	BanCategoryList    []string          `json:"banCategoryList,omitempty"`
	SelectedCategory   string            `json:"selectedCategory,omitempty"`
	ChannelCount       int               `json:"channelCount"`
	Seq                int               `json:"seq"`
	RefreshInterval    int               `json:"refreshInterval"`
	AutoRefresh        bool              `json:"autoRefresh"`
	AutoRefreshPreview bool              `json:"autoRefreshPreview"`
	NoPreview          bool              `json:"noPreview"`
	HideDelay          bool              `json:"hideDelay"`
	Archive            bool              `json:"archive"`
	Invalid            bool              `json:"invalid"`
	ExpDate            string            `json:"expDate,omitempty"`
	MergeSourceIDs     []string          `json:"mergeSourceIds,omitempty"`
	ProxyID            string            `json:"proxyId,omitempty"`
	Selected           bool              `json:"selected"`
	CreatedAt          time.Time         `json:"createdAt"`
	UpdatedAt          time.Time         `json:"updatedAt"`
}

// DisplayTitle returns the config title or "无标题".
func (c *Config) DisplayTitle() string {
	if c == nil || strings.TrimSpace(c.Title) == "" {
		return DefaultUntitledChannel
	}
	return strings.TrimSpace(c.Title)
}

// NormalizeDefaults ensures required defaults and cached counts are consistent.
func (c *Config) NormalizeDefaults() {
	if c.RefreshInterval <= 0 {
		c.RefreshInterval = DefaultRefreshIntervalMinutes
	}
	if c.Type == "" {
		c.Type = ConfigTypeRemote
	}
	if c.Type == ConfigTypeStalker {
		c.NoPreview = true
	}
	for i := range c.Channels {
		c.Channels[i].EnsureKey()
	}
	c.ChannelCount = len(c.Channels)
	if len(c.CategoryList) == 0 && len(c.Channels) > 0 {
		c.CategoryList = ExtractCategories(c.Channels)
	}
	now := time.Now()
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = now
	}
}

// ExtractCategories builds a deduplicated ordered list of categories from channels.
func ExtractCategories(channels []Channel) []string {
	seen := make(map[string]struct{}, 16)
	var out []string
	for _, ch := range channels {
		g := ch.Group()
		if _, ok := seen[g]; ok {
			continue
		}
		seen[g] = struct{}{}
		out = append(out, g)
	}
	return out
}

// Favorite stores a standalone snapshot of a favorited channel.
type Favorite struct {
	Key       string    `json:"key"`
	Channel   Channel   `json:"channel"`
	Seq       int       `json:"seq"`
	CreatedAt time.Time `json:"createdAt"`
}

// PlaylistResult is the unified output of every parser and source provider (1-5).
type PlaylistResult struct {
	Channels      []Channel
	Categories    []string
	URLTvgs       []string
	Catchup       string
	CatchupSource string
	ExpDate       string
	ExtraInfo     string
	MetaData      map[string]string
}

// ErrorKind categorizes source fetch & parse failures for actionable UI feedback.
type ErrorKind string

const (
	ErrKindNetwork        ErrorKind = "network"
	ErrKindHTTPStatus     ErrorKind = "http_status"
	ErrKindInvalidContent ErrorKind = "invalid_content"
	ErrKindZeroChannels   ErrorKind = "zero_channels"
	ErrKindAuth           ErrorKind = "auth"
	ErrKindExpired        ErrorKind = "expired"
	ErrKindDisabled       ErrorKind = "disabled"
	ErrKindValidation     ErrorKind = "validation"
)

// SourceError is a structured error with stage and user-facing Chinese guidance.
type SourceError struct {
	Kind       ErrorKind
	Stage      string
	StatusCode int
	Detail     string
	Err        error
}

func (e *SourceError) Error() string {
	if e == nil {
		return ""
	}
	prefix := ""
	if e.Stage != "" {
		prefix = "[" + e.Stage + "] "
	}
	if e.Detail != "" {
		return prefix + e.Detail
	}
	switch e.Kind {
	case ErrKindNetwork:
		return prefix + "网络不可达，请检查网络连接或代理设置"
	case ErrKindHTTPStatus:
		return fmt.Sprintf("%s服务器返回异常状态码 HTTP %d", prefix, e.StatusCode)
	case ErrKindInvalidContent:
		return prefix + "该地址返回了无效的内容，请检查网络或地址内容"
	case ErrKindZeroChannels:
		return prefix + "播放列表已失效（0 个分组、0 个频道），请检查配置内容或联系直播源提供方"
	case ErrKindAuth:
		return prefix + "认证失败，请检查账号、密码或 MAC 地址"
	case ErrKindExpired:
		return prefix + "账号已过期，请检查订阅有效期"
	case ErrKindDisabled:
		return prefix + "账号已被禁用"
	default:
		if e.Err != nil {
			return prefix + e.Err.Error()
		}
		return prefix + "未知错误"
	}
}

func (e *SourceError) Unwrap() error { return e.Err }
