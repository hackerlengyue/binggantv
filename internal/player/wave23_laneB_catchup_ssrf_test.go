package player

import (
	"testing"
	"time"

	"binggantv/internal/model"
)

func TestWave23CatchupHostClassification(t *testing.T) {
	if isLocalCatchupHost("2001:db8::1%x.local") {
		t.Error("classified a public IPv6 literal with a zone as local")
	}
	if !isLocalCatchupHost("nas.local") {
		t.Error("classified an mDNS name as public")
	}
}

func TestWave23CatchupBlocksRestrictedTargetsFromZonedIPv6(t *testing.T) {
	const channelURL = "http://[2001:db8::1%25x.local]/live.ts"
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		host    string
		allowed bool
	}{
		{"127.0.0.1", false},
		{"169.254.169.254", false},
		{"192.168.1.1", false},
		{"nas.local", false},
		{"archive.example", true},
	} {
		t.Run(tc.host, func(t *testing.T) {
			target := "http://" + tc.host + "/archive.ts"
			channel := model.Channel{model.KeyURL: channelURL, model.KeyCatchupSource: target}
			want := ""
			if tc.allowed {
				want = target
			}
			if got, ok := BuildCatchupURL(channel, "", "", start, start.Add(time.Hour), false); got != want || ok != tc.allowed {
				t.Fatalf("BuildCatchupURL = %q, %v, want %q, %v", got, ok, want, tc.allowed)
			}
		})
	}
}
