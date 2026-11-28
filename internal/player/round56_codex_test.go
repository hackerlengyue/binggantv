package player

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"kankan/internal/parser/m3u"
	"kankan/internal/source"
)

func TestRound56CodexRelayCrossOriginRedirectStripsAPIKey(t *testing.T) {
	var leakedAPIKey, keptAcceptLang string
	originB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedAPIKey = r.Header.Get("X-API-Key")
		keptAcceptLang = r.Header.Get("Accept-Language")
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = io.WriteString(w, "ts-bytes")
	}))
	defer originB.Close()

	originA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "stream-secret-key" {
			http.Error(w, "missing key", http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, originB.URL+"/seg.ts", http.StatusFound)
	}))
	defer originA.Close()

	c := wrapSameOriginClient(originA.Client())
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, originA.URL+"/live.ts", nil)
	req.Header.Set("X-API-Key", "stream-secret-key")
	req.Header.Set("Accept-Language", "en-US")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	_ = resp.Body.Close()
	if leakedAPIKey != "" {
		t.Fatalf("relay redirect leaked X-API-Key = %q", leakedAPIKey)
	}
	if keptAcceptLang != "en-US" {
		t.Fatalf("Accept-Language = %q, want en-US", keptAcceptLang)
	}
}

func TestRound56CodexParseMasterRejectsDefineExpansionBomb(t *testing.T) {
	chunk := strings.Repeat("x", 65536)
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	b.WriteString(`#EXT-X-DEFINE:NAME="v",VALUE="` + chunk + "\"\n")
	// 300 references * 64 KiB = ~19 MiB > 16 MiB budget while raw input is ~70 KiB.
	for i := 0; i < 30; i++ {
		b.WriteString("#EXT-X-STREAM-INF:BANDWIDTH=1000000\n")
		b.WriteString("https://example.test/")
		for j := 0; j < 10; j++ {
			b.WriteString("{$v}")
		}
		b.WriteString(".m3u8\n")
	}
	if _, err := ParseMasterPlaylist(b.String()); !errors.Is(err, source.ErrHLSPlaylistTooLarge) {
		t.Fatalf("ParseMasterPlaylist err = %v, want ErrHLSPlaylistTooLarge", err)
	}
}

func TestRound56CodexRTSPSCapabilityAligned(t *testing.T) {
	const u = "rtsps://camera.example.test:322/live"
	if !m3u.IsSupportedStreamURL(u) {
		t.Fatalf("m3u.IsSupportedStreamURL(%q) = false, want true", u)
	}
	if err := validateRelayInput(u, "", false); err != nil {
		t.Fatalf("validateRelayInput(%q) = %v, want nil", u, err)
	}
	if !NeedsFFmpegTransmux(StreamOptions{URL: u}) {
		t.Fatalf("NeedsFFmpegTransmux(%q) = false, want true", u)
	}
	args := BuildFFmpegHLSArgs(StreamOptions{URL: u, RTSPOverTCP: true}, u, "seg_%d.ts", "index.m3u8", false)
	foundTCP := false
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-rtsp_transport" && args[i+1] == "tcp" {
			foundTCP = true
			break
		}
	}
	if !foundTCP {
		t.Fatalf("BuildFFmpegHLSArgs(%q, RTSPOverTCP=true) missing -rtsp_transport tcp: %v", u, args)
	}
}

func TestRound56CodexBuildMiniMasterBoundedAndRelayZoneCase(t *testing.T) {
	longBase := "https://cdn.example.test/" + strings.Repeat("p", 4096) + "/master.m3u8"
	var pl strings.Builder
	pl.WriteString("#EXTM3U\n")
	for i := 0; i < 20; i++ {
		pl.WriteString(`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="g",NAME="a",URI="aud.m3u8"` + "\n")
	}
	pl.WriteString("#EXT-X-STREAM-INF:BANDWIDTH=1000000,AUDIO=\"g\"\nvar.m3u8\n")
	master, err := ParseMasterPlaylist(pl.String())
	if err != nil {
		t.Fatalf("ParseMasterPlaylist: %v", err)
	}
	baseURL, _ := url.Parse(longBase)
	if _, err := BuildMiniMasterBounded(master, master.Variants[0], baseURL, 16<<10); !errors.Is(err, source.ErrHLSPlaylistTooLarge) {
		t.Fatalf("BuildMiniMasterBounded err = %v, want ErrHLSPlaylistTooLarge", err)
	}

	o1 := canonicalOrigin("http://[fe80::1%25en0]/seg.ts")
	o2 := canonicalOrigin("http://[fe80::1%25EN0]/seg.ts")
	if o1 == "" || o2 == "" || o1 == o2 {
		t.Fatalf("relay canonicalOrigin collapsed IPv6 zone case: %q vs %q", o1, o2)
	}
}
