package player

import (
	"testing"
	"time"

	"binggantv/internal/model"
)

func TestWave19bExternalShareHostNormalization(t *testing.T) {
	for _, host := range []string{"share。example", "１９２。０。２。１", "３２２１２２５９８５", "bad\ufffdhost", "\u00ad", "nas\x7f01", "nas\x0001", `nas\other`} {
		if !fileURLRemoteShareHostRejected(host) {
			t.Errorf("share host %q was allowed", host)
		}
	}
	for _, host := range []string{"", " localhost ", "nas", "mediaserver", "ｍｅｄｉａｓｅｒｖｅｒ"} {
		if fileURLRemoteShareHostRejected(host) {
			t.Errorf("share host %q was rejected", host)
		}
	}
}

func TestWave19bCatchupURLHostValidation(t *testing.T) {
	const public = "https://tv.example/live"
	const local = "http://tv。local/live"
	start := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	for _, tc := range []struct {
		name, base, template string
		rewrite, allowed     bool
	}{
		{name: "backslash before path rewrite", base: public, template: "https://archive.example/PLTV/part\\clip", rewrite: true},
		{name: "invalid IDNA target", base: local, template: "https://bad\ufffdhost/archive"},
		{name: "public to internationalized mDNS", base: public, template: "//archive。LOCAL./stream"},
		{name: "invalid IDNA base", base: "http://bad\ufffdhost/live", template: "http://archive.local/stream"},
		{name: "malformed base", base: "http://[", template: "http://archive.local/stream"},
		{name: "local to local", base: local, template: "http://archive.local/stream", allowed: true},
		{name: "public to public", base: public, template: "https://archive.example/stream", allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := ""
			if tc.allowed {
				want = tc.template
			}
			got, ok := buildCatchupURLAt(model.Channel{model.KeyURL: tc.base}, "default", tc.template, start, end, end, tc.rewrite)
			if got != want || ok != tc.allowed {
				t.Fatalf("catchup = (%q, %t), want (%q, %t)", got, ok, want, tc.allowed)
			}
		})
	}
}
