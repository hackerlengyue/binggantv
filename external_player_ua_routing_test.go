package main

import (
	"testing"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

func TestDefaultIINARoutingRespectsGlobalCustomUserAgent(t *testing.T) {
	ch := model.Channel{
		model.KeyName: "UA Gated Channel",
		model.KeyURL:  "https://stream.example.test/live.m3u8",
	}

	t.Run("custom_global_ua_falls_back_to_builtin_player", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		a.dispatchFn = func(fn func()) { fn() }
		a.settings.defaultPlayer = "IINA"
		a.settings.customUserAgent = "CookieCustomUA/2.0"

		externalCalls := 0
		a.testLaunchExternalPlayer = func(_ player.ExternalPlayerKind, _ string) error {
			externalCalls++
			return nil
		}

		if ok := a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0); !ok {
			t.Fatal("openChannelInPlayerFromConfig returned false, want true")
		}
		if externalCalls != 0 {
			t.Fatalf("external player was launched %d times despite custom global UA", externalCalls)
		}
		if a.player.channel == nil || a.player.channel.URL() != ch.URL() {
			t.Fatalf("expected built-in player fallback for %q, got ch=%+v", ch.URL(), a.player.channel)
		}
		ua, _, _ := a.resolveChannelHeaders(nil, a.player.channel)
		if ua != "CookieCustomUA/2.0" {
			t.Fatalf("built-in resolved User-Agent = %q, want CookieCustomUA/2.0", ua)
		}
		wantNotice := i18n.T(a.settings.language, "该频道已配置自定义请求头，外部播放器无法携带，请使用内置播放器")
		if len(a.pendingToasts) == 0 || a.pendingToasts[len(a.pendingToasts)-1].Title != wantNotice || a.pendingToasts[len(a.pendingToasts)-1].Type != "error" {
			t.Fatalf("pendingToasts = %+v, want error toast %q", a.pendingToasts, wantNotice)
		}
	})

	t.Run("default_or_unset_global_ua_still_routes_to_iina", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			ua   string
		}{
			{name: "unset_empty", ua: ""},
			{name: "platform_default", ua: defaultPlatformUserAgent()},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a := newApp()
				a.disableVideoOpen = true
				a.dispatchFn = func(fn func()) { fn() }
				a.settings.defaultPlayer = "IINA"
				a.settings.customUserAgent = tc.ua

				var launchedKind player.ExternalPlayerKind
				var launchedTarget string
				a.testLaunchExternalPlayer = func(kind player.ExternalPlayerKind, target string) error {
					launchedKind = kind
					launchedTarget = target
					return nil
				}

				if ok := a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0); !ok {
					t.Fatal("openChannelInPlayerFromConfig returned false, want true")
				}
				if launchedKind != player.ExternalIINA || launchedTarget != ch.URL() {
					t.Fatalf("external launch = (%q, %q), want (IINA, %q)", launchedKind, launchedTarget, ch.URL())
				}
				if a.player.channel != nil {
					t.Fatalf("built-in player unexpectedly opened when default IINA should take over: %+v", a.player.channel)
				}
			})
		}
	})

	t.Run("manual_external_launch_surfaces_limitation_hint_with_custom_global_ua", func(t *testing.T) {
		for _, kind := range []player.ExternalPlayerKind{player.ExternalIINA, player.ExternalVLC} {
			t.Run(string(kind), func(t *testing.T) {
				a := newApp()
				a.disableVideoOpen = true
				a.settings.customUserAgent = "CookieCustomUA/2.0"

				externalCalls := 0
				a.testLaunchExternalPlayer = func(_ player.ExternalPlayerKind, _ string) error {
					externalCalls++
					return nil
				}

				a.launchChannelInExternal("", ch, kind)
				if externalCalls != 0 {
					t.Fatalf("manual %s launch ran %d times despite custom global UA", kind, externalCalls)
				}
				wantNotice := i18n.T(a.settings.language, "该频道已配置自定义请求头，外部播放器无法携带，请使用内置播放器")
				if len(a.pendingToasts) == 0 || a.pendingToasts[len(a.pendingToasts)-1].Title != wantNotice || a.pendingToasts[len(a.pendingToasts)-1].Type != "error" {
					t.Fatalf("manual %s pendingToasts = %+v, want error toast %q", kind, a.pendingToasts, wantNotice)
				}
			})
		}
	})

	t.Run("explicit_ua_clear_blocks_external_and_skip_global_headers_allows_external", func(t *testing.T) {
		a := newApp()
		a.settings.customUserAgent = "CookieCustomUA/2.0"

		cleared := ch.Clone()
		cleared[model.KeyHTTPHeader] = "User-Agent:"
		if err := a.externalLaunchHeaderError(nil, cleared); err == nil {
			t.Fatal("expected explicit User-Agent clear to block external launch")
		}

		skipGlobal := ch.Clone()
		skipGlobal[model.KeySkipGlobalHeaders] = "1"
		if err := a.externalLaunchHeaderError(nil, skipGlobal); err != nil {
			t.Fatalf("expected skip-global-headers channel to ignore global custom UA, got %v", err)
		}
	})
}
