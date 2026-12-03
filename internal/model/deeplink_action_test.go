package model

import (
	"errors"
	"testing"
)

func TestDeepLinkUnknownAction(t *testing.T) {
	for _, raw := range []string{
		"aptv://paly?url=https://example.test/live",
		"kankan:///paly?type=play&url=https://example.test/live",
		"binggantv://misspelt?url=https://example.test/api&username=a&password=b",
	} {
		if got, err := ParseDeepLink(raw); got != nil || !errors.Is(err, ErrUnknownDeepLinkAction) {
			t.Errorf("unknown action parsed as %+v, %v", got, err)
		}
	}
	for _, raw := range []string{"aptv://add?url=https://example.test/list", "kankan:///subscribe?url=https://example.test/list"} {
		if got, err := ParseDeepLink(raw); err != nil || got.Action != "remote" {
			t.Errorf("subscription %q parsed as %+v, %v", raw, got, err)
		}
	}
}

func TestDeepLinkOpaqueActions(t *testing.T) {
	t.Run("play", func(t *testing.T) {
		dl, err := ParseDeepLink("binggantv:play?url=https://example.test/live.m3u8")
		if err != nil {
			t.Fatalf("ParseDeepLink opaque play: %v", err)
		}
		if dl.Action != "play" || dl.URL != "https://example.test/live.m3u8" {
			t.Fatalf("got %+v, want Action=play", dl)
		}
	})
	t.Run("play_uppercase_trailing_slash", func(t *testing.T) {
		dl, err := ParseDeepLink("kankan:PLAY/?url=https://example.test/live.m3u8")
		if err != nil {
			t.Fatalf("ParseDeepLink opaque PLAY/: %v", err)
		}
		if dl.Action != "play" {
			t.Fatalf("got Action=%q, want play", dl.Action)
		}
	})
	t.Run("blank", func(t *testing.T) {
		dl, err := ParseDeepLink("binggantv:blank?title=MyList")
		if err != nil {
			t.Fatalf("ParseDeepLink opaque blank: %v", err)
		}
		if dl.Action != "blank" || dl.Type != ConfigTypeBlank || dl.Title != "MyList" {
			t.Fatalf("got %+v, want blank MyList", dl)
		}
	})
	t.Run("xtream", func(t *testing.T) {
		dl, err := ParseDeepLink("aptv:xtream?url=http://example.test:8080&title=XC")
		if err != nil {
			t.Fatalf("ParseDeepLink opaque xtream: %v", err)
		}
		if dl.Action != "xtream" || dl.Type != ConfigTypeXtream {
			t.Fatalf("got %+v, want xtream", dl)
		}
	})
	t.Run("unknown_rejected", func(t *testing.T) {
		for _, raw := range []string{
			"binggantv:unknown?url=https://example.test/a.m3u",
			"kankan:paly?url=https://example.test/live.m3u8",
			"aptv:play/extra?url=https://example.test/live.m3u8",
		} {
			if got, err := ParseDeepLink(raw); got != nil || !errors.Is(err, ErrUnknownDeepLinkAction) {
				t.Errorf("ParseDeepLink(%q) = %+v, %v; want ErrUnknownDeepLinkAction", raw, got, err)
			}
		}
	})
}
