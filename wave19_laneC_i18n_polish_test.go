package main

import (
	"context"
	"errors"
	"slices"
	"testing"

	"binggantv/internal/dlna"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/scan"

	"github.com/egoist/mygo/ui"
)

func TestWave19LaneCClosingQuote(t *testing.T) {
	for _, tc := range []struct {
		opening string
		want    string
	}{
		{"„", "“"},
		{"« ", " »"},
		{"«", "»"},
		{"“", "”"},
		{"\"", "\""},
		{"「", "」"},
		{"", ""},
	} {
		if got := playerClosingQuote("Prefix " + tc.opening); got != tc.want {
			t.Errorf("closing quote for %q = %q, want %q", tc.opening, got, tc.want)
		}
	}
	for _, key := range []string{"已添加到配置「", "已添加单频道配置「"} {
		prefix := i18n.TForLang(i18n.LangDe, key)
		if got := playerClosingQuote(prefix); got != "“" {
			t.Errorf("closing quote for German prefix %q = %q, want “", prefix, got)
		}
	}
}

func TestWave19LaneCLocaleColon(t *testing.T) {
	for _, lang := range []string{"zh-Hans", "zh-Hant", "zh-HK", "ja", "日本語", "繁體中文（香港）"} {
		if got := localeColon(lang); got != "：" {
			t.Errorf("localeColon(%q) = %q, want ：", lang, got)
		}
	}
	for _, lang := range []string{"en", "de", "es", "fr", "pt", "ru", "ar", "th", "tr", "vi", "ko", "Deutsch", "ko-KR", "fr-FR"} {
		if got := localeColon(lang); got != ": " {
			t.Errorf("localeColon(%q) = %q, want %q", lang, got, ": ")
		}
	}
}

func TestWave19LaneCColonInPlayerQuickPlayAndScan(t *testing.T) {
	for _, lang := range []string{"en", "de"} {
		t.Run(lang, func(t *testing.T) {
			a := newApp()
			t.Cleanup(a.shutdown)
			a.settings.language = lang
			tr := i18n.Translator(lang)

			a.quickPlayURL = "file:///tmp/example.mp4"
			a.submitQuickPlayNetwork()
			wantQuickPlay := tr("不支持的播放地址协议") + ": " + tr("请输入以 http、rtp、rtsp、rtmp 等开头的有效直播流地址")
			if got := a.quickPlayError; got != wantQuickPlay {
				t.Errorf("Quick Play error = %q, want %q", got, wantQuickPlay)
			}

			scanPrefix := tr("备扫链接格式有误") + ": "
			inputErr := errors.New("test scan error")
			if got, want := scanTemplateErrorText(lang, inputErr), scanPrefix+inputErr.Error(); got != want {
				t.Errorf("scan error = %q, want %q", got, want)
			}
			rangeErr := &scan.ExpansionError{Kind: scan.ExpansionDescendingRange}
			if got, want := scanTemplateErrorText(lang, rangeErr), scanPrefix+tr("扫描区间的起止顺序有误"); got != want {
				t.Errorf("scan range error = %q, want %q", got, want)
			}

			a.settings.enableSubTranslation = false
			view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
			if err := view.Click(tr("字幕设置")); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{
				tr("翻译模式") + ": " + tr("关闭"),
				tr("目标语言") + ": " + tr(a.settings.subTargetLang),
				tr("翻译服务商") + ": " + tr(a.settings.subProvider),
				tr("识别模型") + ": " + tr(a.playerASRModelLabel()),
			} {
				if menu := view.Menu(); !slices.Contains(menu, want) {
					t.Errorf("subtitle menu %v does not contain %q", menu, want)
				}
			}
			view.Key(0, ui.KeyEscape)
			if err := view.Click(tr("播放设置")); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{
				tr("画面显示") + ": " + playerAspectLabel(lang, aspectLabels[a.player.aspectIdx]),
				tr("音频") + ": " + tr("默认音轨"),
				tr("播放速度") + ": " + rateLabels[a.player.rateIdx],
			} {
				if menu := view.Menu(); !slices.Contains(menu, want) {
					t.Errorf("playback menu %v does not contain %q", menu, want)
				}
			}
		})
	}
}

func TestWave19LaneCPlayerErrors(t *testing.T) {
	for _, opt := range i18n.SupportedLanguages() {
		t.Run(string(opt.Code), func(t *testing.T) {
			a := &app{}
			a.settings.language = opt.SettingValue
			a.player.playlist = []model.Channel{{model.KeyName: "Missing URL"}}
			proxied := model.Channel{model.KeyHTTPProxy: "http://127.0.0.1:8080"}
			withHeader := model.Channel{model.KeyHTTPHeader: "X-Example: value"}
			_, missingNext := a.resolveDLNANextPreload(1)
			_, missingURL := a.resolveDLNANextPreload(0)
			relay := dlnaRelayFunc(nil, player.StreamOptions{}, false, opt.Code)
			_, _, missingRelay := relay(t.Context(), "", nil)

			for _, tc := range []struct {
				name string
				err  error
				key  string
			}{
				{"proxy with no channel", a.canLaunchExternalWithProxy(nil, nil), "缺少频道信息"},
				{"header with no channel", a.externalLaunchHeaderError(nil, nil), "缺少频道信息"},
				{"proxy required", a.canLaunchExternalWithProxy(nil, proxied), "该频道已配置专用代理，外部播放器无法强制经代理访问，请使用内置播放器"},
				{"header required", a.externalLaunchHeaderError(nil, withHeader), "当前频道需要特定的 header 才可以播放"},
				{"missing next channel", missingNext, "播放列表中没有可预载的下一频道"},
				{"missing next URL", missingURL, "下一频道没有可用的播放地址"},
				{"missing relay", missingRelay, "增强投屏中继未启动"},
			} {
				want := i18n.TForLang(opt.Code, tc.key)
				if tc.err == nil || tc.err.Error() != want {
					t.Errorf("%s error = %v, want %q", tc.name, tc.err, want)
				}
			}
		})
	}

	relay := dlnaRelayFunc(nil, player.StreamOptions{}, true, i18n.LangEn)
	if _, _, err := relay(context.Background(), "", nil); !errors.Is(err, dlna.ErrRelayRequired) {
		t.Errorf("required relay error = %v, want %v", err, dlna.ErrRelayRequired)
	}
}
