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
