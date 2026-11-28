package epg

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRound56CodexSameOriginCookieRedirectWithNilJar(t *testing.T) {
	var crossCookie string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crossCookie = r.Header.Get("Cookie")
		_, _ = io.WriteString(w, `{"channel_name":"C1","epg_data":[{"start":"08:00","end":"09:00","title":"Cross"}]}`)
	}))
	defer other.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/step1":
			http.SetCookie(w, &http.Cookie{Name: "epg_sid", Value: "tok123", Path: "/"})
			http.Redirect(w, r, "/step2", http.StatusFound)
		case "/step2":
			c, err := r.Cookie("epg_sid")
			if err != nil || c.Value != "tok123" {
				http.Error(w, "missing session cookie", http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"channel_name":"C1","epg_data":[{"start":"08:00","end":"09:00","title":"OK"}]}`)
		case "/to-other":
			http.SetCookie(w, &http.Cookie{Name: "epg_sid", Value: "tok123", Path: "/"})
			http.Redirect(w, r, other.URL+"/epg", http.StatusFound)
		}
	}))
	defer srv.Close()

	// Production HTTP clients have Jar == nil; same-origin cookie redirect must still succeed.
	prodClient := &http.Client{Transport: srv.Client().Transport}
	u, _ := parseEndpoint(srv.URL + "/step1")
	body, err := fetchJSON(context.Background(), prodClient, u, nil)
	if err != nil || !strings.Contains(string(body), `"OK"`) {
		t.Fatalf("same-origin cookie redirect with nil jar failed: body=%q err=%v", string(body), err)
	}

	// Cross-origin redirect must NOT forward the cookie.
	u2, _ := parseEndpoint(srv.URL + "/to-other")
	if _, err := fetchJSON(context.Background(), prodClient, u2, nil); err != nil {
		t.Fatalf("cross-origin fetchJSON: %v", err)
	}
	if crossCookie != "" {
		t.Fatalf("cross-origin redirect leaked cookie: %q", crossCookie)
	}
}

func TestRound56CodexXMLTVProgrammeCountLimit(t *testing.T) {
	b := newXMLTVBuilder()
	b.programmeCount = maxParsedProgrammes
	if err := b.addProgramme("20261128080000 +0000", "20261128090000 +0000", "ch1", "Overflow", ""); !errors.Is(err, errTooManyProgrammes) {
		t.Fatalf("addProgramme at cap = %v, want errTooManyProgrammes", err)
	}

	// Hybrid scanner and strict XMLTV both enforce the limit via xmltvBuilder.
	var sb strings.Builder
	sb.WriteString("<tv><channel id=\"c1\"><display-name>C1</display-name></channel>")
	const item = `<programme channel="c1" start="20261128080000 +0000" stop="20261128080100 +0000"><title>T</title></programme>`
	sb.Grow(len(item)*(maxParsedProgrammes+2) + 128)
	for i := 0; i <= maxParsedProgrammes; i++ {
		sb.WriteString(item)
	}
	sb.WriteString("</tv>")

	if _, err := ParseXMLTV(strings.NewReader(sb.String())); !errors.Is(err, errTooManyProgrammes) {
		t.Fatalf("ParseXMLTV overflow err = %v, want errTooManyProgrammes", err)
	}
	// Trigger HybridScanner directly with an unclosed root tag.
	broken := strings.TrimSuffix(sb.String(), "</tv>")
	if _, err := (HybridScanner{}).Parse(strings.NewReader(broken)); !errors.Is(err, errTooManyProgrammes) {
		t.Fatalf("HybridScanner.Parse overflow err = %v, want errTooManyProgrammes", err)
	}
}

func TestRound56CodexCalendarProcessReportsExitFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh false command")
	}
	if err := startCalendarProcess("/bin/sh", "-c", "exit 3"); err == nil {
		t.Fatal("startCalendarProcess succeeded on immediate exit 3, want error")
	}
	if err := startCalendarProcess("/bin/sh", "-c", "exit 0"); err != nil {
		t.Fatalf("startCalendarProcess exit 0 failed: %v", err)
	}
}

func TestRound56CodexRedactURLAndCacheSidecar(t *testing.T) {
	raw := "https://alice:s3cr3t@epg.example.test/xmltv.xml?ch=CCTV1&token=tok999&api_key=k123"
	got := RedactURL(raw)
	for _, secret := range []string{"alice", "s3cr3t", "tok999", "k123"} {
		if strings.Contains(got, secret) {
			t.Fatalf("RedactURL leaked %q in %q", secret, got)
		}
	}
	if !strings.Contains(got, "ch=CCTV1") || !strings.Contains(got, "token=***") {
		t.Fatalf("RedactURL = %q, want safe query preserved and token masked", got)
	}

	dir := t.TempDir()
	mgr := NewManager(dir, 0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `<tv><channel id="c1"><display-name>C1</display-name></channel><programme channel="c1" start="20261128080000 +0000" stop="20261128090000 +0000"><title>News</title></programme></tv>`)
	}))
	defer srv.Close()

	secretURL := strings.Replace(srv.URL, "http://", "http://bob:hunter2@", 1) + "/epg.xml?token=secret-epg-tok"
	spec := SourceSpec{URL: secretURL, Client: srv.Client()}
	if _, _, err := mgr.loadGuide(context.Background(), srv.Client(), spec); err != nil {
		t.Fatalf("loadGuide: %v", err)
	}
	entries := mgr.ListCacheEntries()
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	for _, secret := range []string{"bob", "hunter2", "secret-epg-tok"} {
		if strings.Contains(entries[0].SourceURL, secret) {
			t.Fatalf("ListCacheEntries leaked %q in %q", secret, entries[0].SourceURL)
		}
	}
	urlFile, err := os.ReadFile(filepath.Join(dir, entries[0].Key+urlSuffix))
	if err != nil {
		t.Fatalf("read .url sidecar: %v", err)
	}
	for _, secret := range []string{"bob", "hunter2", "secret-epg-tok"} {
		if strings.Contains(string(urlFile), secret) {
			t.Fatalf(".url sidecar on disk leaked %q: %q", secret, string(urlFile))
		}
	}
}

func TestRound56CodexRedactURLSplitsSemicolonAndMasksUnsafeSafeKeyValues(t *testing.T) {
	cases := []struct {
		raw       string
		forbidden []string
	}{
		{
			raw:       "https://epg.example.test/api?ch=CCTV1;token=semi-secret-123&date=2026-11-28",
			forbidden: []string{"semi-secret-123"},
		},
		{
			raw:       "https://epg.example.test/api?ch=CCTV1%3Btoken%3Dencoded-secret",
			forbidden: []string{"encoded-secret"},
		},
		{
			raw:       "https://epg.example.test/api?ch=" + strings.Repeat("a", 80),
			forbidden: []string{strings.Repeat("a", 80)},
		},
	}
	for _, tc := range cases {
		got := RedactURL(tc.raw)
		for _, bad := range tc.forbidden {
			if strings.Contains(got, bad) {
				t.Fatalf("RedactURL(%q) = %q leaked %q", tc.raw, got, bad)
			}
		}
	}
	if got := RedactURL("https://epg.example.test/api?ch=CCTV1;token=semi-secret-123"); !strings.Contains(got, "ch=CCTV1") || !strings.Contains(got, "token=***") {
		t.Fatalf("RedactURL semicolon query = %q, want ch=CCTV1 and token=***", got)
	}
}
