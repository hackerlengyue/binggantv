package i18n

import "testing"

// round60PlayerHUDKeys is the native player HUD surface added in Round 60:
// the buffering capsule status word, dropped-frame, volume/mute and
// audio-offset gesture labels, the hardware/software decode badges, the
// Picture-in-Picture and AirPlay labels, the native-engine compatibility
// fallback notice and the compact EPG remaining-time labels.
var round60PlayerHUDKeys = []string{
	"网速",
	"正在缓冲",
	"丢帧",
	"音量",
	"已静音",
	"音画偏移",
	"硬解",
	"软解",
	"画中画不可用，已切换迷你窗口",
	"隔空播放",
	"剩 %d 分钟",
	"原生引擎初始化失败，已切换兼容模式",
	"已结束",
	"剩不到 1 分钟",
	"剩 %d 小时",
	"剩 %d 小时 %d 分钟",
}

// TestRound60PlayerHUDKeysAllLocales requires every supported locale to carry
// an explicit, non-empty translation for each new player HUD key. Falling back
// to English is acceptable for rarely used strings, but not for the player HUD.
func TestRound60PlayerHUDKeysAllLocales(t *testing.T) {
	for _, key := range round60PlayerHUDKeys {
		if _, ok := dictEn[key]; !ok {
			t.Errorf("round60 key %q missing from dictEn", key)
		}
		if _, ok := dictZhHant[key]; !ok {
			t.Errorf("round60 key %q missing from dictZhHant", key)
		}
		kv, vv := formatVerbs(key), formatVerbs(dictEn[key])
		if !sameVerbs(kv, vv) {
			t.Errorf("dictEn key %q has format verbs %v but translation %q has %v", key, kv, dictEn[key], vv)
		}

		// zh-Hans is the identity translation by design.
		if got := T(string(LangZhHans), key); got != key {
			t.Errorf("T(zh-Hans, %q) = %q, want identity", key, got)
		}

		for _, opt := range SupportedLanguages() {
			if opt.Code == LangZhHans {
				continue
			}
			dict := dictionaryForTest(opt.Code)
			if dict == nil {
				t.Fatalf("no test dictionary for language %q", opt.Code)
			}
			val, ok := dict[key]
			if !ok {
				t.Errorf("language %s is missing round60 player key %q", opt.Code, key)
				continue
			}
			if val == "" {
				t.Errorf("language %s has an empty translation for %q", opt.Code, key)
				continue
			}
			if got := T(string(opt.Code), key); got != val {
				t.Errorf("T(%s, %q) = %q, want %q", opt.Code, key, got, val)
			}
			if got := TForLang(opt.Code, key); got != val {
				t.Errorf("TForLang(%s, %q) = %q, want %q", opt.Code, key, got, val)
			}
			kv, vv := formatVerbs(key), formatVerbs(val)
			if !sameVerbs(kv, vv) {
				t.Errorf("language %s key %q has format verbs %v but translation %q has %v", opt.Code, key, kv, val, vv)
			}
		}
	}
}

// TestRound60PlayerHUDEnglishValues pins the canonical English wording used by
// the player HUD so a refactor cannot silently regress it to the Chinese key.
func TestRound60PlayerHUDEnglishValues(t *testing.T) {
	want := map[string]string{
		"网速":   "Speed",
		"正在缓冲": "Buffering",
		"丢帧":   "Dropped",
		"音量":   "Volume",
		"已静音":  "Muted",
		"音画偏移": "Audio Offset",
		"硬解":   "HW Decode",
		"软解":   "SW Decode",
		"画中画不可用，已切换迷你窗口": "Picture in Picture unavailable; switched to mini window",
		"隔空播放":    "AirPlay",
		"剩 %d 分钟": "%d min left",
		"原生引擎初始化失败，已切换兼容模式": "Native engine initialization failed; switched to compatibility mode",
		"已结束":           "Ended",
		"剩不到 1 分钟":      "Less than 1 min left",
		"剩 %d 小时":       "%d h left",
		"剩 %d 小时 %d 分钟": "%d h %d min left",
	}
	for key, wantVal := range want {
		if got := T("English", key); got != wantVal {
			t.Errorf("T(English, %q) = %q, want %q", key, got, wantVal)
		}
	}
}

// TestRound60PlayerHUDFormatting exercises the remaining-time labels through
// Tf so the format verbs and locale ordering both stay intact.
func TestRound60PlayerHUDFormatting(t *testing.T) {
	if got := Tf("English", "剩 %d 分钟", 28); got != "28 min left" {
		t.Errorf("Tf(English, 剩 %%d 分钟, 28) = %q, want %q", got, "28 min left")
	}
	if got := Tf("繁體中文", "剩 %d 小时 %d 分钟", 1, 5); got != "剩 1 小時 5 分鐘" {
		t.Errorf("Tf(zh-Hant, 剩 %%d 小时 %%d 分钟, 1, 5) = %q, want %q", got, "剩 1 小時 5 分鐘")
	}
	if got := Tf("日本語", "剩 %d 分钟", 28); got != "残り 28 分" {
		t.Errorf("Tf(日本語, 剩 %%d 分钟, 28) = %q, want %q", got, "残り 28 分")
	}
}

// TestRound60PlayerHUDHongKongWording verifies zh-HK inherits every new phrase
// and applies its own vocabulary where Hong Kong usage differs from Taiwan.
func TestRound60PlayerHUDHongKongWording(t *testing.T) {
	for _, key := range round60PlayerHUDKeys {
		if val, ok := dictZhHK[key]; !ok || val == "" {
			t.Errorf("dictZhHK is missing round60 player key %q", key)
		}
	}
	if got := T("繁體中文（香港）", "丢帧"); got != "掉幀" {
		t.Errorf("T(zh-HK, 丢帧) = %q, want %q", got, "掉幀")
	}
	if got := T("繁體中文（香港）", "原生引擎初始化失败，已切换兼容模式"); got != "原生引擎初始化失敗，已切換兼容模式" {
		t.Errorf("T(zh-HK, native fallback notice) = %q, want HK wording", got)
	}
	if got := T("繁體中文（香港）", "软解"); got != "軟解" {
		t.Errorf("T(zh-HK, 软解) = %q, want %q", got, "軟解")
	}
}
