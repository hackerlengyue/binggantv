package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"binggantv/internal/player"
)

func TestWindowsSplitMpvProxy(t *testing.T) {
	a := splitNativeTestApp(t)
	const auth = "Bearer tile"
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != auth {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = io.WriteString(w, "tile bytes")
	}))
	defer origin.Close()
	opts := player.StreamOptions{URL: origin.URL + "/stream.ts", Headers: map[string]string{"Authorization": auth}, UserAgent: "origin-agent", Referer: "https://origin.example/", HTTPClient: origin.Client(), HLSPreselect: true, AudioDelayMs: 500, AutoDeinterlace: true}
	s := a.splitState()
	ch := splitNativeTestChannel("proxied tile", 1)
	s.slots[0].channel = &ch
	fake := newFakeNativePlayerSurface(backendKindLibmpv)
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })
	fetch := func(url string, want int) {
		t.Helper()
		resp, err := http.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want || want == 200 && string(b) != "tile bytes" {
			t.Fatalf("response %d %q %v, want %d", resp.StatusCode, b, err, want)
		}
	}
	open := func() string {
		t.Helper()
		if !a.openSplitNativeSlot(s, 0, opts.URL, opts, true) {
			t.Fatal("slot did not open native proxy")
		}
		req := splitNativeFakeOpen(fake)
		sess := s.slots[0].relaySess
		if sess == nil || sess.RelayMode != "native-proxy" || req.URL != sess.LocalURL || req.URL == opts.URL || req.UserAgent != "" || req.Referer != "" || len(req.Headers) != 0 {
			t.Fatalf("unexpected proxy open %+v", req)
		}
		fetch(req.URL, http.StatusOK)
		return req.URL
	}
	first := open()
	detachSplitSlotPlayback(&s.slots[0])
	fetch(first, http.StatusNotFound)
	second := open()
	a.stopSplitSlotResources(0)
	fetch(second, http.StatusNotFound)
	third := open()
	a.closeSplitRuntime()
	fetch(third, http.StatusNotFound)

	s = a.splitState()
	s.slots[0].channel = &ch
	fake.openErr = errors.New("decoder failed")
	if a.openSplitNativeSlot(s, 0, opts.URL, opts, true) || s.slots[0].relaySess != nil {
		t.Fatal("failed open retained its session")
	}
	fetch(splitNativeFakeOpen(fake).URL, http.StatusNotFound)
}
