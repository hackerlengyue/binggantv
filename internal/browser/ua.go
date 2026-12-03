package browser

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// Built-in User-Agent presets for the sniffing browser.
const (
	UAPresetDefault       = "default"
	UAPresetDesktopChrome = "desktop_chrome"
	UAPresetDesktopSafari = "desktop_safari"
	UAPresetMobileIOS     = "mobile_ios"
	UAPresetMobileAndroid = "mobile_android"
	UAPresetCustom        = "custom"

	// MaxCustomUALen caps literal custom browser User-Agent strings, matching
	// netx.DefaultMaxUAOutputLen.
	MaxCustomUALen = 512

	// UASettingKey persists the device-local browser UA preference in kv_settings.
	// It is intentionally excluded from v2 backups to preserve backward compatibility.
	UASettingKey = "browser_ua_v1"

	// HistoryPausedSettingKey persists the device-local history pause flag ("0"/"1")
	// in kv_settings. It is intentionally excluded from v2 backups.
	HistoryPausedSettingKey = "browser_history_paused_v1"
)

// ErrCustomUAEmpty is returned when preset "custom" is selected with an empty UA string.
var ErrCustomUAEmpty = errors.New("自定义 User-Agent 不能为空")

// ErrCustomUATooLong is returned when a custom UA exceeds MaxCustomUALen bytes.
var ErrCustomUATooLong = fmt.Errorf("自定义 User-Agent 长度不能超过 %d 字节", MaxCustomUALen)

// ErrCustomUAControlChar is returned when a custom UA contains ASCII or Unicode control runes.
var ErrCustomUAControlChar = errors.New("User-Agent 不能包含控制字符")

// UAPresetSpec describes one selectable User-Agent mode in the browser toolbar switcher.
type UAPresetSpec struct {
	ID            string
	LabelKey      string // zh-Hans i18n key
	ShortBadgeKey string // compact badge shown in the toolbar pill when active (empty for default)
	UserAgent     string // literal UA string for built-in presets (empty for default/custom)
	Mobile        bool
}

// UAConfig is the device-local JSON envelope persisted under UASettingKey.
type UAConfig struct {
	Preset string `json:"preset"`
	Custom string `json:"custom"`
}

var uaPresets = []UAPresetSpec{
	{
		ID:            UAPresetDefault,
		LabelKey:      "默认（系统）",
		ShortBadgeKey: "",
		UserAgent:     "",
		Mobile:        false,
	},
	{
		ID:            UAPresetDesktopChrome,
		LabelKey:      "桌面 Chrome",
		ShortBadgeKey: "Chrome",
		UserAgent:     "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36",
		Mobile:        false,
	},
	{
		ID:            UAPresetDesktopSafari,
		LabelKey:      "桌面 Safari",
		ShortBadgeKey: "Safari",
		UserAgent:     "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.3 Safari/605.1.15",
		Mobile:        false,
	},
	{
		ID:            UAPresetMobileIOS,
		LabelKey:      "移动 iPhone (Safari)",
		ShortBadgeKey: "iPhone",
		UserAgent:     "Mozilla/5.0 (iPhone; CPU iPhone OS 18_3 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.3 Mobile/15E148 Safari/604.1",
		Mobile:        true,
	},
	{
		ID:            UAPresetMobileAndroid,
		LabelKey:      "移动 Android (Chrome)",
		ShortBadgeKey: "Android",
		UserAgent:     "Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Mobile Safari/537.36",
		Mobile:        true,
	},
	{
		ID:            UAPresetCustom,
		LabelKey:      "自定义 UA",
		ShortBadgeKey: "自定义",
		UserAgent:     "",
		Mobile:        false,
	},
}

// UAPresets returns a copy of the built-in User-Agent preset list in display order.
func UAPresets() []UAPresetSpec {
	out := make([]UAPresetSpec, len(uaPresets))
	copy(out, uaPresets)
	return out
}

// UAPresetByID returns the preset spec for id, falling back to UAPresetDefault.
func UAPresetByID(id string) UAPresetSpec {
	id = NormalizeUAPreset(id)
	for _, spec := range uaPresets {
		if spec.ID == id {
			return spec
		}
	}
	return uaPresets[0]
}

// NormalizeUAPreset validates preset against the strict allowlist, falling back to UAPresetDefault.
func NormalizeUAPreset(preset string) string {
	switch strings.TrimSpace(preset) {
	case UAPresetDefault, UAPresetDesktopChrome, UAPresetDesktopSafari,
		UAPresetMobileIOS, UAPresetMobileAndroid, UAPresetCustom:
		return strings.TrimSpace(preset)
	default:
		return UAPresetDefault
	}
}

// HasUAControlChar reports whether s contains any ASCII control byte (< 0x20, 0x7f)
// or Unicode control rune, blocking CR/LF header injection and NUL truncation.
func HasUAControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return true
		}
	}
	return false
}

// ValidateCustomUA validates a literal-only custom browser User-Agent string.
// It rejects ASCII/Unicode control characters before trimming spaces, rejects empty
// strings, and enforces the 512-byte ceiling. Random UA expressions are never evaluated.
func ValidateCustomUA(raw string) (string, error) {
	if HasUAControlChar(raw) {
		return "", ErrCustomUAControlChar
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ErrCustomUAEmpty
	}
	if len(trimmed) > MaxCustomUALen {
		return "", ErrCustomUATooLong
	}
	return trimmed, nil
}

// ResolveUA returns the effective literal User-Agent string and normalized preset ID.
// For UAPresetDefault, it returns ("", UAPresetDefault). If preset is UAPresetCustom
// and custom is invalid or empty, it safely falls back to ("", UAPresetDefault).
func ResolveUA(preset, custom string) (ua string, effectivePreset string) {
	p := NormalizeUAPreset(preset)
	switch p {
	case UAPresetDefault:
		return "", UAPresetDefault
	case UAPresetCustom:
		cleaned, err := ValidateCustomUA(custom)
		if err != nil {
			return "", UAPresetDefault
		}
		return cleaned, UAPresetCustom
	default:
		spec := UAPresetByID(p)
		return spec.UserAgent, spec.ID
	}
}

// NormalizeUAConfig enforces preset allowlist and custom UA invariants on a persisted config.
func NormalizeUAConfig(cfg UAConfig) UAConfig {
	out := UAConfig{
		Preset: NormalizeUAPreset(cfg.Preset),
	}
	if cfg.Custom != "" {
		if cleaned, err := ValidateCustomUA(cfg.Custom); err == nil {
			out.Custom = cleaned
		}
	}
	if out.Preset == UAPresetCustom && out.Custom == "" {
		out.Preset = UAPresetDefault
	}
	return out
}

// ParseUAConfigJSON decodes a device-local kv_settings browser_ua_v1 value, falling back
// safely to the default preset on empty or malformed JSON.
func ParseUAConfigJSON(raw string) UAConfig {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return UAConfig{Preset: UAPresetDefault}
	}
	var cfg UAConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return UAConfig{Preset: UAPresetDefault}
	}
	return NormalizeUAConfig(cfg)
}

// MarshalUAConfigJSON normalizes and encodes a UAConfig for kv_settings persistence.
func MarshalUAConfigJSON(cfg UAConfig) (string, error) {
	norm := NormalizeUAConfig(cfg)
	data, err := json.Marshal(norm)
	if err != nil {
		return "", err
	}
	return string(data), nil
}
