package player

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/source"
)

func ffmpegArg(t *testing.T, args []string, flag string) string {
	t.Helper()
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	t.Fatalf("missing %s in %v", flag, args)
	return ""
}

func TestFFmpegProbesDynamicDASHInputs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the FFmpeg fixture uses a POSIX shell")
	}
	const mpd = `<?xml version="1.0"?><MPD type="dynamic"/>`
	// The sample ends within the comment so this case needs MIME detection.
	const rangeSize = 512
	largeMPD := "<!--" + strings.Repeat("x", rangeSize) + "--><MPD type=\"dynamic\"/>"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/manifest.mpd":
			w.Header().Set("Content-Type", "application/dash+xml; charset=utf-8")
			if r.Header.Get("Range") != "" {
				w.Header().Set("Content-Range", "bytes 0-511/"+strconv.Itoa(len(largeMPD)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, largeMPD[:rangeSize])
				return
			}
			_, _ = io.WriteString(w, largeMPD)
			return
		case "/manifest":
			w.Header().Set("Content-Type", "application/octet-stream")
		default:
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, "live stream")
			return
		}
		_, _ = io.WriteString(w, mpd)
	}))
	defer origin.Close()

	ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$DASH_TEST_ARGS\"\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	const live = "/live"
	for _, tc := range []struct{ name, primary, companion string }{
		{"ranged MPD", "/manifest.mpd", ""},
		{"extensionless MPD", "/manifest", ""},
		{"extensionless companion MPD", live, "/manifest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argLog := filepath.Join(t.TempDir(), "args")
			t.Setenv("DASH_TEST_ARGS", argLog)
			relay := NewRelayServer(false)
			defer relay.Close()
			addr, epoch, _, err := relay.ensureStarted()
			if err != nil {
				t.Fatal(err)
			}
			opts := StreamOptions{URL: origin.URL + tc.primary, FFmpegPath: ffmpeg, TranscodeVideo: true, DisableSystemProxy: true}
			if tc.companion != "" {
				opts.FusionAudioURL = origin.URL + tc.companion
			}
			if s, err := relay.startFFmpegHLSSession(t.Context(), addr, epoch, opts); err == nil {
				s.Stop()
				t.Fatal("FFmpeg fixture unexpectedly started HLS")
			}
			log, err := os.ReadFile(argLog)
			if err != nil {
				t.Fatal(err)
			}
			args := strings.Split(strings.TrimSpace(string(log)), "\n")
			if ffmpegArg(t, args, "-hls_list_size") == "0" || !strings.Contains(ffmpegArg(t, args, "-hls_flags"), "delete_segments") {
				t.Errorf("dynamic DASH did not keep a rolling HLS window: %q", args)
			}
			for _, input := range []string{tc.primary, tc.companion} {
				if input == "" {
					continue
				}
				end := slices.Index(args, "-i")
				if end < 0 || end+1 >= len(args) {
					t.Fatalf("missing FFmpeg input in %q", args)
				}
				if !slices.Contains(args[:end], "-reconnect_on_network_error") ||
					slices.Contains(args[:end], "-reconnect_at_eof") != (input == live) {
					t.Errorf("input %s has incorrect reconnect flags: %q", input, args[:end])
				}
				args = args[end+2:]
			}
		})
	}
}

func TestDASHInheritedSegmentURLsUseRepresentationBase(t *testing.T) {
	for _, addressing := range []string{
		`<SegmentTemplate media="../chunks/$Number$.m4s" duration="2"/>`,
		`<SegmentList duration="2"><SegmentURL media="../chunks/1.m4s"/></SegmentList>`,
		`<SegmentBase indexRange="0-10"><Initialization sourceURL="../chunks/1.m4s"/></SegmentBase>`,
	} {
		name := strings.Fields(strings.TrimPrefix(addressing, "<"))[0]
		t.Run(name, func(t *testing.T) {
			manifest := `<MPD><Period><BaseURL>video/</BaseURL><AdaptationSet>` + addressing +
				`<Representation id="hi"><BaseURL>hi/</BaseURL></Representation>
				<Representation id="lo"><BaseURL>lo/profile/</BaseURL></Representation>
				</AdaptationSet></Period></MPD>`
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/live/manifest.mpd" {
					w.Header().Set("Content-Type", dashMediaType)
					_, _ = io.WriteString(w, manifest)
					return
				}
				_, _ = io.WriteString(w, r.URL.Path)
			}))
			defer origin.Close()
			relay := NewRelayServer(false)
			defer relay.Close()
			s, err := relay.StartNativeProxySession(t.Context(), StreamOptions{URL: origin.URL + "/live/manifest.mpd", DisableSystemProxy: true})
			if err != nil {
				t.Fatal(err)
			}
			resp, raw := nativeProxyGet(t, origin.Client(), s.LocalURL)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("manifest HTTP %d: %s", resp.StatusCode, raw)
			}
			// Read each addressing node separately so the test models the client's
			// fallback to the AdaptationSet when the Representation omits it.
			type segmentURLs struct {
				Template struct {
					Media string `xml:"media,attr"`
				} `xml:"SegmentTemplate"`
				List struct {
					Media string `xml:"media,attr"`
				} `xml:"SegmentList>SegmentURL"`
				Base struct {
					URL string `xml:"sourceURL,attr"`
				} `xml:"SegmentBase>Initialization"`
			}
			media := func(s segmentURLs) string {
				return s.Template.Media + s.List.Media + s.Base.URL
			}
			var mpd struct {
				Base   string `xml:"BaseURL"`
				Period struct {
					Base       string `xml:"BaseURL"`
					Adaptation struct {
						segmentURLs
						Reps []struct {
							segmentURLs
							ID   string `xml:"id,attr"`
							Base string `xml:"BaseURL"`
						} `xml:"Representation"`
					} `xml:"AdaptationSet"`
				} `xml:"Period"`
			}
			if err := xml.Unmarshal(raw, &mpd); err != nil {
				t.Fatal(err)
			}
			base := resolveDASHFixtureURL(t, &url.URL{}, s.LocalURL)
			base = resolveDASHFixtureURL(t, resolveDASHFixtureURL(t, base, mpd.Base), mpd.Period.Base)
			adaptation := mpd.Period.Adaptation
			if len(adaptation.Reps) != 2 {
				t.Fatalf("expected two representations: %s", raw)
			}
			for _, rep := range adaptation.Reps {
				ref := media(rep.segmentURLs)
				if ref == "" {
					ref = media(adaptation.segmentURLs)
				}
				target := resolveDASHFixtureURL(t, resolveDASHFixtureURL(t, base, rep.Base), strings.ReplaceAll(ref, "$Number$", "1"))
				want := "/live/video/chunks/1.m4s"
				if rep.ID == "lo" {
					want = "/live/video/lo/chunks/1.m4s"
				}
				r, body := nativeProxyGet(t, origin.Client(), target.String())
				if r.StatusCode != http.StatusOK || string(body) != want {
					t.Errorf("representation %q got HTTP %d %q, want %q", rep.ID, r.StatusCode, body, want)
				}
			}
		})
	}
}

func TestNativeProxySessionRewritesDASHManifest(t *testing.T) {
	const template = `<?xml version="1.0"?>
<d:MPD xmlns:d="urn:mpeg:dash:schema:mpd:2011" xmlns:link="http://www.w3.org/1999/xlink">
  <d:Period>
    <d:BaseURL>video/</d:BaseURL>
    <d:AdaptationSet>
      <d:Representation id="v">
        <d:SegmentTemplate media="/media/$RepresentationID$/$Number%05d$.m4s?sig=a%2Fb" initialization="../init.mp4"/>
        <d:SegmentList>
          <d:Initialization sourceURL="list-init.mp4"/>
          <d:SegmentURL media="part.m4s"/>
        </d:SegmentList>
      </d:Representation>
    </d:AdaptationSet>
  </d:Period>
  <d:Period link:href="remote.xml" link:actuate="onLoad"/>
</d:MPD>`
	const explicitBase = `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011">
<BaseURL>video/</BaseURL>
<Period><AdaptationSet><Representation><SegmentList>
<Initialization sourceURL="list-init.mp4"/>
<SegmentURL media="part.m4s"/>
</SegmentList></Representation></AdaptationSet></Period></MPD>`

	for _, tc := range []struct {
		path, mediaType, mpd string
		expected             map[string]string
	}{
		{"/live/manifest.MPD", "application/octet-stream", template, map[string]string{
			"initialization":  "/live/init.mp4",
			"sourceURL":       "/live/video/list-init.mp4",
			"SegmentURL":      "/live/video/part.m4s",
			"SegmentTemplate": "/media/v/00001.m4s?sig=a%2Fb",
			"href":            "/live/remote.xml",
		}},
		{"/live/manifest", dashMediaType, explicitBase, map[string]string{
			"sourceURL":  "/live/video/list-init.mp4",
			"SegmentURL": "/live/video/part.m4s",
		}},
		{"/live/manifest", "application/octet-stream", explicitBase, map[string]string{
			"sourceURL":  "/live/video/list-init.mp4",
			"SegmentURL": "/live/video/part.m4s",
		}},
	} {
		t.Run(tc.path+"/"+tc.mediaType, func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer fixture" {
					http.Error(w, "missing origin credentials", http.StatusUnauthorized)
					return
				}
				if r.URL.Path == tc.path {
					w.Header().Set("Content-Type", tc.mediaType)
					_, _ = io.WriteString(w, tc.mpd)
					return
				}
				for _, expected := range tc.expected {
					if r.URL.RequestURI() == expected {
						if r.URL.Path == "/live/remote.xml" {
							_, _ = io.WriteString(w, `<Period xmlns="urn:mpeg:dash:schema:mpd:2011"><BaseURL>video/</BaseURL></Period>`)
						} else {
							_, _ = io.WriteString(w, expected)
						}
						return
					}
				}
				http.NotFound(w, r)
			}))
			defer origin.Close()

			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
				URL: origin.URL + tc.path, Headers: map[string]string{"Authorization": "Bearer fixture"},
				DisableSystemProxy: true, HTTPClient: origin.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Stop()

			resp, raw := nativeProxyGet(t, origin.Client(), sess.LocalURL)
			if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != dashMediaType {
				t.Fatalf("manifest HTTP status=%d type=%q: %s", resp.StatusCode, resp.Header.Get("Content-Type"), raw)
			}
			base, err := url.Parse(sess.LocalURL)
			if err != nil {
				t.Fatal(err)
			}
			dec := xml.NewDecoder(strings.NewReader(string(raw)))
			frames := []*url.URL{base}
			checked := make(map[string]bool)
			for {
				tok, err := dec.Token()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				switch tok := tok.(type) {
				case xml.StartElement:
					if tok.Name.Space != "urn:mpeg:dash:schema:mpd:2011" {
						t.Fatalf("element %v lost its DASH namespace", tok.Name)
					}
					parent := frames[len(frames)-1]
					if tok.Name.Local == "BaseURL" {
						var target string
						if err := dec.DecodeElement(&target, &tok); err != nil {
							t.Fatal(err)
						}
						frames[len(frames)-1] = resolveDASHFixtureURL(t, parent, target)
						continue
					}
					frames = append(frames, parent)
					for _, attr := range tok.Attr {
						key := attr.Name.Local
						if key == "media" {
							key = tok.Name.Local
						}
						want, ok := tc.expected[key]
						if !ok {
							continue
						}
						if key == "href" && attr.Name.Space != dashXLinkNamespace {
							t.Fatalf("xlink namespace = %q", attr.Name.Space)
						}
						ref := strings.NewReplacer("$RepresentationID$", "v", "$Number%05d$", "00001").Replace(attr.Value)
						target := resolveDASHFixtureURL(t, parent, ref)
						if target.Host != base.Host || !strings.HasPrefix(target.Path, "/proxy/"+sess.ID+"/dash/") {
							t.Fatalf("reference %s bypassed the relay: %s", key, target)
						}
						r, body := nativeProxyGet(t, origin.Client(), target.String())
						if r.StatusCode != http.StatusOK {
							t.Fatalf("reference %s HTTP status = %d: %s", key, r.StatusCode, body)
						}
						if key == "href" {
							if !strings.Contains(string(body), "/proxy/"+sess.ID+"/dash/") {
								t.Fatalf("xlink fragment was not rewritten: %s", body)
							}
						} else if string(body) != want {
							t.Fatalf("reference %s fetched %q, want %q", key, body, want)
						}
						checked[key] = true
					}
				case xml.EndElement:
					frames = frames[:len(frames)-1]
				}
			}
			if len(checked) != len(tc.expected) {
				t.Fatalf("checked references %v, want %v", checked, tc.expected)
			}
		})
	}
}

func TestDASHManifestEnforcesScope(t *testing.T) {
	s := &Session{
		ID: "test", LocalURL: "http://127.0.0.1:8080/proxy/test/stream.mpd",
		OriginalURL: "https://media.example.test/live/manifest.mpd",
	}
	origin, err := url.Parse(s.OriginalURL)
	if err != nil {
		t.Fatal(err)
	}
	for _, manifest := range []string{
		`<MPD><BaseURL>http://127.0.0.1/video/</BaseURL></MPD>`,
		`<MPD><Period xmlns:x="http://www.w3.org/1999/xlink" x:href="file:///local.xml"/></MPD>`,
	} {
		if _, err := s.rewriteDASHManifest([]byte(manifest), origin, false); !errors.Is(err, source.ErrHLSDisallowedURI) {
			t.Errorf("rewrite error = %v, want disallowed URI", err)
		}
	}
	for _, escaped := range []string{"/other/part.m4s", "/live/%2e%2e/other/part.m4s", "/live/%5cother/part.m4s"} {
		if _, ok := dashScopedTarget("https://media.example.test/live/", escaped, "", false); ok {
			t.Errorf("scope allowed path %q", escaped)
		}
	}
}

func TestDASHScopeExpiryAndRefresh(t *testing.T) {
	s := &Session{
		ID: "test", LocalURL: "http://127.0.0.1:8080/proxy/test/stream.mpd",
		OriginalURL: "https://media.example.test/live/manifest.mpd",
	}
	origin := resolveDASHFixtureURL(t, &url.URL{}, s.OriginalURL)
	start := time.Unix(1700000000, 0)
	now := start
	s.dashScopes.now = func() time.Time { return now }
	publish := func(mpd string) []string {
		t.Helper()
		raw, err := s.rewriteDASHManifest([]byte(mpd), origin, false)
		if err != nil {
			t.Fatal(err)
		}
		var parsed struct {
			Bases []string `xml:"BaseURL"`
		}
		if err := xml.Unmarshal(raw, &parsed); err != nil {
			t.Fatal(err)
		}
		var tokens []string
		for _, base := range parsed.Bases {
			u := resolveDASHFixtureURL(t, &url.URL{}, base)
			rest, ok := strings.CutPrefix(u.Path, "/proxy/test/dash/")
			if !ok {
				t.Fatalf("missing scope in %q", base)
			}
			token, _, _ := strings.Cut(rest, "/")
			tokens = append(tokens, token)
		}
		return tokens
	}
	const manifest = `<MPD type="dynamic"><BaseURL>keep/</BaseURL><BaseURL>retire/</BaseURL></MPD>`
	tokens := publish(manifest)
	if len(tokens) != 2 {
		t.Fatalf("expected two scope tokens, got %v", tokens)
	}
	assertScope := func(token, want string) {
		t.Helper()
		got, ok := s.lookupDASHScope(token)
		if ok != (want != "") || got != want {
			t.Fatalf("lookup = (%q, %t), want %q", got, ok, want)
		}
	}
	now = start.Add(dashScopeTTL / 2)
	assertScope(tokens[0], "https://media.example.test/live/keep/")
	assertScope(tokens[1], "https://media.example.test/live/retire/")
	if _, err := s.rewriteDASHManifest([]byte(`<MPD type="dynamic"><BaseURL>retire/</BaseURL><Period><BaseURL>file:///local/</BaseURL></Period></MPD>`), origin, false); err == nil {
		t.Fatal("invalid MPD unexpectedly published")
	}
	refreshed := publish(`<MPD type="dynamic"><BaseURL>keep/</BaseURL></MPD>`)
	if len(refreshed) != 1 || refreshed[0] != tokens[0] {
		t.Fatalf("refresh should republish the same scope token, got %v", refreshed)
	}
	now = start.Add(dashScopeTTL)
	assertScope(tokens[0], "https://media.example.test/live/keep/")
	assertScope(tokens[1], "")
	if s.dashScopes.byToken[tokens[1]] != nil {
		t.Fatal("expired scope lease was not pruned")
	}
	now = start.Add(dashScopeTTL + dashScopeTTL/2)
	assertScope(tokens[0], "")
}

func resolveDASHFixtureURL(t *testing.T, base *url.URL, ref string) *url.URL {
	t.Helper()
	target, err := base.Parse(ref)
	if err != nil {
		t.Fatal(err)
	}
	return target
}

func TestFFmpegProbesStaticDASHWithLeadingComment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the FFmpeg fixture uses a POSIX shell")
	}
	const rangeSize = 512
	staticCommentMPD := "<!--" + strings.Repeat("a", rangeSize+128) + `--><MPD type="static"/>`
	hugeCommentStaticMPD := "<!--" + strings.Repeat("b", maxDASHProbeBytes+128) + `--><MPD type="static"/>`
	dynamicCommentMPD := "<!--" + strings.Repeat("c", rangeSize+128) + `--><MPD type="dynamic"/>`

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body string
		switch r.URL.Path {
		case "/static.mpd":
			body = staticCommentMPD
		case "/huge-static.mpd":
			body = hugeCommentStaticMPD
		case "/dynamic.mpd":
			body = dynamicCommentMPD
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/dash+xml; charset=utf-8")
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", "bytes 0-511/"+strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, body[:rangeSize])
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	defer origin.Close()

	ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$DASH_TEST_ARGS\"\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name       string
		path       string
		isFinite   bool
		wantFinite bool
	}{
		{"static MPD >512B comment preserves caller IsFinite=true", "/static.mpd", true, true},
		{"static MPD >512B comment detects static even when caller IsFinite=false", "/static.mpd", false, true},
		{"unreadable >64KiB comment never overwrites caller IsFinite=true", "/huge-static.mpd", true, true},
		{"confirmed dynamic MPD >512B comment overrides caller IsFinite=true", "/dynamic.mpd", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argLog := filepath.Join(t.TempDir(), "args")
			t.Setenv("DASH_TEST_ARGS", argLog)
			relay := NewRelayServer(false)
			defer relay.Close()
			addr, epoch, _, err := relay.ensureStarted()
			if err != nil {
				t.Fatal(err)
			}
			opts := StreamOptions{
				URL:                origin.URL + tc.path,
				FFmpegPath:         ffmpeg,
				IsFinite:           tc.isFinite,
				TranscodeVideo:     true,
				DisableSystemProxy: true,
			}
			if s, err := relay.startFFmpegHLSSession(t.Context(), addr, epoch, opts); err == nil {
				s.Stop()
				t.Fatal("FFmpeg fixture unexpectedly started HLS")
			}
			rawArgs, err := os.ReadFile(argLog)
			if err != nil {
				t.Fatal(err)
			}
			args := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
			listSize := ffmpegArg(t, args, "-hls_list_size")
			hlsFlags := ffmpegArg(t, args, "-hls_flags")
			isRolling := listSize != "0" || strings.Contains(hlsFlags, "delete_segments")
			if tc.wantFinite && isRolling {
				t.Fatalf("static DASH archive became rolling HLS: -hls_list_size=%q -hls_flags=%q args=%q", listSize, hlsFlags, args)
			}
			if !tc.wantFinite && (listSize == "0" || !strings.Contains(hlsFlags, "delete_segments")) {
				t.Fatalf("dynamic DASH did not use rolling HLS: -hls_list_size=%q -hls_flags=%q args=%q", listSize, hlsFlags, args)
			}
		})
	}
}

func TestNativeProxySessionRewritesChunkedExtensionlessDASHManifest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks func(originURL string) []string
	}{
		{
			name: "leading XML comment flushed before MPD",
			chunks: func(originURL string) []string {
				return []string{
					"<!-- leading comment before MPD -->\n",
					`<MPD xmlns="urn:mpeg:dash:schema:mpd:2011"><BaseURL>` + originURL + `/video/</BaseURL>` +
						`<Period><AdaptationSet><Representation id="v"><SegmentList><SegmentURL media="part.m4s"/></SegmentList></Representation></AdaptationSet></Period></MPD>`,
				}
			},
		},
		{
			name: "BOM, XML decl, comment, and split MPD tag across chunks",
			chunks: func(originURL string) []string {
				return []string{
					"\xef\xbb\xbf<?xml version=\"1.0\"?>\n  ",
					"<!-- " + strings.Repeat("x", 600) + " -->\n<MP",
					`D xmlns="urn:mpeg:dash:schema:mpd:2011"><BaseURL>` + originURL + `/video/</BaseURL>` +
						`<Period><AdaptationSet><Representation id="v"><SegmentList><SegmentURL media="part.m4s"/></SegmentList></Representation></AdaptationSet></Period></MPD>`,
				}
			},
		},
		{
			name: "BOM and leading whitespace flushed before comment and MPD",
			chunks: func(originURL string) []string {
				return []string{
					"\xef\xbb\xbf   \n\t",
					"<!-- comment -->\n",
					`<MPD xmlns="urn:mpeg:dash:schema:mpd:2011"><BaseURL>` + originURL + `/video/</BaseURL>` +
						`<Period><AdaptationSet><Representation id="v"><SegmentList><SegmentURL media="part.m4s"/></SegmentList></Representation></AdaptationSet></Period></MPD>`,
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var originURL string
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/live/manifest" {
					w.Header().Set("Content-Type", "application/octet-stream")
					flusher, ok := w.(http.Flusher)
					if !ok {
						http.Error(w, "flusher unavailable", http.StatusInternalServerError)
						return
					}
					for _, chunk := range tc.chunks(originURL) {
						_, _ = io.WriteString(w, chunk)
						flusher.Flush()
						time.Sleep(15 * time.Millisecond)
					}
					return
				}
				if r.URL.Path == "/video/part.m4s" {
					_, _ = io.WriteString(w, "segment-ok")
					return
				}
				http.NotFound(w, r)
			}))
			defer origin.Close()
			originURL = origin.URL

			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
				URL:                origin.URL + "/live/manifest",
				DisableSystemProxy: true,
				HTTPClient:         origin.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Stop()

			resp, raw := nativeProxyGet(t, origin.Client(), sess.LocalURL)
			if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != dashMediaType {
				t.Fatalf("manifest HTTP status=%d content-type=%q body=%s", resp.StatusCode, resp.Header.Get("Content-Type"), raw)
			}
			var mpd struct {
				BaseURL string `xml:"BaseURL"`
			}
			if err := xml.Unmarshal(raw, &mpd); err != nil {
				t.Fatalf("unmarshal rewritten manifest: %v\n%s", err, raw)
			}
			localBase := resolveDASHFixtureURL(t, &url.URL{}, sess.LocalURL)
			resolvedBase := resolveDASHFixtureURL(t, localBase, mpd.BaseURL)
			if resolvedBase.Host != localBase.Host || !strings.HasPrefix(resolvedBase.Path, "/proxy/"+sess.ID+"/dash/") {
				t.Fatalf("rewritten BaseURL bypassed relay: %q (raw=%s)", mpd.BaseURL, raw)
			}
			segURL := resolveDASHFixtureURL(t, resolvedBase, "part.m4s")
			segResp, segBody := nativeProxyGet(t, origin.Client(), segURL.String())
			if segResp.StatusCode != http.StatusOK || string(segBody) != "segment-ok" {
				t.Fatalf("segment fetch got HTTP %d %q, want 200 segment-ok", segResp.StatusCode, segBody)
			}
		})
	}
}

type dashRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn dashRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestDASHInheritedNetworkPathURLUsesRepresentationScheme(t *testing.T) {
	const manifest = `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011">
  <Period>
    <AdaptationSet>
      <SegmentTemplate media="//cdn.example.test/chunk/$Number$.m4s" duration="2"/>
      <Representation id="https-rep">
        <BaseURL>https://origin.example.test/video/</BaseURL>
      </Representation>
      <Representation id="http-rep">
        <BaseURL>http://origin.example.test/video/</BaseURL>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`

	var (
		mu      sync.Mutex
		fetched []string
	)
	upstreamClient := &http.Client{
		Transport: dashRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			fetched = append(fetched, r.URL.String())
			mu.Unlock()
			switch r.URL.String() {
			case "http://origin.example.test/live/manifest.mpd":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{dashMediaType}},
					Body:       io.NopCloser(strings.NewReader(manifest)),
					Request:    r,
				}, nil
			case "https://cdn.example.test/chunk/1.m4s", "http://cdn.example.test/chunk/1.m4s":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"video/iso.segment"}},
					Body:       io.NopCloser(bytes.NewBufferString(r.URL.String())),
					Request:    r,
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("not found: " + r.URL.String())),
					Request:    r,
				}, nil
			}
		}),
	}

	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL:                "http://origin.example.test/live/manifest.mpd",
		DisableSystemProxy: true,
		HTTPClient:         upstreamClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Stop()

	localClient := &http.Client{Transport: &http.Transport{Proxy: nil}}
	resp, raw := nativeProxyGet(t, localClient, sess.LocalURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manifest HTTP %d: %s", resp.StatusCode, raw)
	}

	var mpd struct {
		Base   string `xml:"BaseURL"`
		Period struct {
			Adaptation struct {
				Template struct {
					Media string `xml:"media,attr"`
				} `xml:"SegmentTemplate"`
				Reps []struct {
					ID       string `xml:"id,attr"`
					Base     string `xml:"BaseURL"`
					Template struct {
						Media string `xml:"media,attr"`
					} `xml:"SegmentTemplate"`
				} `xml:"Representation"`
			} `xml:"AdaptationSet"`
		} `xml:"Period"`
	}
	if err := xml.Unmarshal(raw, &mpd); err != nil {
		t.Fatalf("unmarshal rewritten MPD: %v\n%s", err, raw)
	}
	localBase := resolveDASHFixtureURL(t, &url.URL{}, sess.LocalURL)
	mpdBase := resolveDASHFixtureURL(t, localBase, mpd.Base)
	adaptation := mpd.Period.Adaptation
	if len(adaptation.Reps) != 2 {
		t.Fatalf("expected 2 representations, got %d: %s", len(adaptation.Reps), raw)
	}

	for _, rep := range adaptation.Reps {
		media := rep.Template.Media
		if media == "" {
			media = adaptation.Template.Media
		}
		repBase := resolveDASHFixtureURL(t, mpdBase, rep.Base)
		segURL := resolveDASHFixtureURL(t, repBase, strings.ReplaceAll(media, "$Number$", "1"))
		if segURL.Host != localBase.Host || !strings.HasPrefix(segURL.Path, "/proxy/"+sess.ID+"/dash/") {
			t.Fatalf("representation %q segment URL bypassed relay: %s", rep.ID, segURL)
		}
		segResp, segBody := nativeProxyGet(t, localClient, segURL.String())
		want := "http://cdn.example.test/chunk/1.m4s"
		if rep.ID == "https-rep" {
			want = "https://cdn.example.test/chunk/1.m4s"
		}
		if segResp.StatusCode != http.StatusOK || string(segBody) != want {
			t.Fatalf("representation %q fetched HTTP %d %q, want %q", rep.ID, segResp.StatusCode, segBody, want)
		}
	}

	mu.Lock()
	gotFetched := slices.Clone(fetched)
	mu.Unlock()
	if !slices.Contains(gotFetched, "https://cdn.example.test/chunk/1.m4s") {
		t.Fatalf("relay did not fetch https://cdn.example.test/chunk/1.m4s; fetched=%v", gotFetched)
	}
}

// Regression test (Finding 2): an extensionless application/octet-stream DASH
// MPD requested with Range: bytes=0-1 returning "<!" must retry without Range
// and rewrite the manifest, while a non-DASH 206 starting with "<!" still
// returns the original 206 verbatim.
func TestNativeProxySessionRewritesShortRangeExtensionlessDASHManifest(t *testing.T) {
	t.Run("extensionless octet-stream MPD with bytes=0-1 returns rewritten DASH", func(t *testing.T) {
		var originURL string
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/live/manifest" {
				manifest := `<!-- leading comment --><MPD xmlns="urn:mpeg:dash:schema:mpd:2011"><BaseURL>` + originURL + `/video/</BaseURL>` +
					`<Period><AdaptationSet><Representation id="v"><SegmentList><SegmentURL media="part.m4s"/></SegmentList></Representation></AdaptationSet></Period></MPD>`
				w.Header().Set("Content-Type", "application/octet-stream")
				if r.Header.Get("Range") == "bytes=0-1" {
					w.Header().Set("Content-Range", "bytes 0-1/"+strconv.Itoa(len(manifest)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.WriteString(w, manifest[:2]) // "<!"
					return
				}
				_, _ = io.WriteString(w, manifest)
				return
			}
			if r.URL.Path == "/video/part.m4s" {
				_, _ = io.WriteString(w, "segment-ok")
				return
			}
			http.NotFound(w, r)
		}))
		defer origin.Close()
		originURL = origin.URL

		relay := NewRelayServer(false)
		defer relay.Close()
		sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                origin.URL + "/live/manifest",
			DisableSystemProxy: true,
			HTTPClient:         origin.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Stop()

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Range", "bytes=0-1")
		resp, err := origin.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != dashMediaType {
			t.Fatalf("short-range MPD HTTP status=%d content-type=%q body=%q", resp.StatusCode, resp.Header.Get("Content-Type"), raw)
		}
		var mpd struct {
			BaseURL string `xml:"BaseURL"`
		}
		if err := xml.Unmarshal(raw, &mpd); err != nil {
			t.Fatalf("unmarshal rewritten manifest: %v\n%s", err, raw)
		}
		localBase := resolveDASHFixtureURL(t, &url.URL{}, sess.LocalURL)
		resolvedBase := resolveDASHFixtureURL(t, localBase, mpd.BaseURL)
		if resolvedBase.Host != localBase.Host || !strings.HasPrefix(resolvedBase.Path, "/proxy/"+sess.ID+"/dash/") {
			t.Fatalf("rewritten BaseURL bypassed relay: %q", mpd.BaseURL)
		}
		segResp, segBody := nativeProxyGet(t, origin.Client(), resolveDASHFixtureURL(t, resolvedBase, "part.m4s").String())
		if segResp.StatusCode != http.StatusOK || string(segBody) != "segment-ok" {
			t.Fatalf("segment fetch HTTP %d %q, want 200 segment-ok", segResp.StatusCode, segBody)
		}
	})

	t.Run("non-DASH octet-stream starting with <! keeps original 206", func(t *testing.T) {
		const doc = "<!DOCTYPE html><html><body>not dash</body></html>"
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			if r.Header.Get("Range") == "bytes=0-1" {
				w.Header().Set("Content-Range", "bytes 0-1/"+strconv.Itoa(len(doc)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, doc[:2])
				return
			}
			_, _ = io.WriteString(w, doc)
		}))
		defer origin.Close()

		relay := NewRelayServer(false)
		defer relay.Close()
		sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                origin.URL + "/live/page",
			DisableSystemProxy: true,
			HTTPClient:         origin.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Stop()

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Range", "bytes=0-1")
		resp, err := origin.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusPartialContent || string(raw) != "<!" {
			t.Fatalf("non-DASH short-range response = HTTP %d %q, want 206 %q", resp.StatusCode, raw, "<!")
		}
	})
}

type dashPartialErrorReader struct {
	chunks []string
	err    error
	index  int
}

func (r *dashPartialErrorReader) Read(p []byte) (int, error) {
	if r.index < len(r.chunks) {
		n := copy(p, r.chunks[r.index])
		r.index++
		if r.index == len(r.chunks) {
			return n, r.err
		}
		return n, nil
	}
	return 0, r.err
}

// Regression test (Finding 3): when the origin flushes a complete
// <MPD type="dynamic"> opening tag and then stalls until the probe deadline,
// the probe must classify dashDynamic == true immediately (never discarding
// received bytes) and override caller IsFinite=true to false.
func TestDASHProbePreservesConfirmedDynamicOpeningTagOnStall(t *testing.T) {
	const rangeSize = 512
	commentPrefix := "<!--" + strings.Repeat("x", rangeSize+64) + "-->"
	dynamicOpen := commentPrefix + `<MPD type="dynamic">`

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", dashMediaType)
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", "bytes 0-511/8192")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, dynamicOpen[:rangeSize])
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "flusher unavailable", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, dynamicOpen)
		flusher.Flush()
		// Stall until the client closes or the probe deadline fires.
		<-r.Context().Done()
	}))
	defer origin.Close()

	start := time.Now()
	probe := probeHTTPMedia(t.Context(), StreamOptions{
		URL:                origin.URL + "/live/manifest.mpd",
		Timeout:            1500 * time.Millisecond,
		DisableSystemProxy: true,
		HTTPClient:         origin.Client(),
	})
	elapsed := time.Since(start)
	if !probe.isDASH || !probe.dashDynamic || probe.finite {
		t.Fatalf("probeHTTPMedia on stalled dynamic MPD = %+v, want isDASH=true dashDynamic=true finite=false", probe)
	}
	if elapsed >= 1200*time.Millisecond {
		t.Fatalf("probeHTTPMedia waited %v instead of stopping immediately after <MPD type=\"dynamic\">", elapsed)
	}

	// Verify partial bytes returned alongside a deadline/read error are never discarded.
	partial, _, _ := readDASHProbePrefix(&dashPartialErrorReader{
		chunks: []string{"<!-- pre -->", `<MPD type="dynamic">`},
		err:    context.DeadlineExceeded,
	}, nil, maxDASHProbeBytes, true)
	if got := dashMPDPresentationType(partial); got != dashMPDDynamic {
		t.Fatalf("dashMPDPresentationType(partial) = %v, want dashMPDDynamic", got)
	}

	if runtime.GOOS == "windows" {
		return
	}
	ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$DASH_TEST_ARGS\"\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	argLog := filepath.Join(t.TempDir(), "args")
	t.Setenv("DASH_TEST_ARGS", argLog)
	relay := NewRelayServer(false)
	defer relay.Close()
	addr, epoch, _, err := relay.ensureStarted()
	if err != nil {
		t.Fatal(err)
	}
	opts := StreamOptions{
		URL:                origin.URL + "/live/manifest.mpd",
		FFmpegPath:         ffmpeg,
		IsFinite:           true,
		Timeout:            1500 * time.Millisecond,
		TranscodeVideo:     true,
		DisableSystemProxy: true,
		HTTPClient:         origin.Client(),
	}
	if s, err := relay.startFFmpegHLSSession(t.Context(), addr, epoch, opts); err == nil {
		s.Stop()
		t.Fatal("FFmpeg fixture unexpectedly started HLS")
	}
	rawArgs, err := os.ReadFile(argLog)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	listSize := ffmpegArg(t, args, "-hls_list_size")
	hlsFlags := ffmpegArg(t, args, "-hls_flags")
	if listSize == "0" || !strings.Contains(hlsFlags, "delete_segments") {
		t.Fatalf("stalled dynamic DASH did not override IsFinite=true to rolling HLS: -hls_list_size=%q -hls_flags=%q args=%q", listSize, hlsFlags, args)
	}
}

// Regression test (Finding 4): mixed-scheme BaseURL alternatives (HTTP primary
// + HTTPS alternate) must preserve failover for inherited network-path segment
// URLs (//cdn.../chunk/$Number$.m4s) so selecting the HTTPS alternate fetches
// over HTTPS.
func TestDASHMixedSchemeBaseURLFailoverForInheritedNetworkPath(t *testing.T) {
	cases := []struct {
		name     string
		manifest string
	}{
		{
			name: "Representation mixed-scheme BaseURL alternatives",
			manifest: `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011">
  <Period>
    <AdaptationSet>
      <SegmentTemplate media="//cdn.example.test/chunk/$Number$.m4s" duration="2"/>
      <Representation id="failover">
        <BaseURL>http://origin.example.test/video/</BaseURL>
        <BaseURL>https://origin.example.test/video/</BaseURL>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`,
		},
		{
			name: "MPD mixed-scheme BaseURL alternatives with Period relative BaseURL",
			manifest: `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011">
  <BaseURL>http://origin.example.test/root/</BaseURL>
  <BaseURL>https://origin.example.test/root/</BaseURL>
  <Period>
    <BaseURL>video/</BaseURL>
    <AdaptationSet>
      <SegmentTemplate media="//cdn.example.test/chunk/$Number$.m4s" duration="2"/>
      <Representation id="failover"/>
    </AdaptationSet>
  </Period>
</MPD>`,
		},
		{
			// Regression test (Finding 3): a root-relative Period BaseURL must
			// not freeze the first MPD alternative's scheme, so selecting the
			// HTTPS parent keeps HTTPS through the Period /video/ base into the
			// later //cdn.example.test network-path hop.
			name: "MPD mixed-scheme BaseURL alternatives with root-relative Period BaseURL",
			manifest: `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011">
  <BaseURL>http://origin.example.test/root/</BaseURL>
  <BaseURL>https://origin.example.test/root/</BaseURL>
  <Period>
    <BaseURL>/video/</BaseURL>
    <AdaptationSet>
      <SegmentTemplate media="//cdn.example.test/chunk/$Number$.m4s" duration="2"/>
      <Representation id="failover"/>
    </AdaptationSet>
  </Period>
</MPD>`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu      sync.Mutex
				fetched []string
			)
			upstreamClient := &http.Client{
				Transport: dashRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					mu.Lock()
					fetched = append(fetched, r.URL.String())
					mu.Unlock()
					switch r.URL.String() {
					case "http://origin.example.test/live/manifest.mpd":
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{dashMediaType}},
							Body:       io.NopCloser(strings.NewReader(tc.manifest)),
							Request:    r,
						}, nil
					case "https://cdn.example.test/chunk/1.m4s":
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"video/iso.segment"}},
							Body:       io.NopCloser(strings.NewReader("https-segment-ok")),
							Request:    r,
						}, nil
					default:
						return &http.Response{
							StatusCode: http.StatusNotFound,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader("not found: " + r.URL.String())),
							Request:    r,
						}, nil
					}
				}),
			}

			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
				URL:                "http://origin.example.test/live/manifest.mpd",
				DisableSystemProxy: true,
				HTTPClient:         upstreamClient,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Stop()

			localClient := &http.Client{Transport: &http.Transport{Proxy: nil}}
			resp, raw := nativeProxyGet(t, localClient, sess.LocalURL)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("manifest HTTP %d: %s", resp.StatusCode, raw)
			}

			var mpd struct {
				Bases  []string `xml:"BaseURL"`
				Period struct {
					Bases      []string `xml:"BaseURL"`
					Adaptation struct {
						Template struct {
							Media string `xml:"media,attr"`
						} `xml:"SegmentTemplate"`
						Rep struct {
							Bases    []string `xml:"BaseURL"`
							Template struct {
								Media string `xml:"media,attr"`
							} `xml:"SegmentTemplate"`
						} `xml:"Representation"`
					} `xml:"AdaptationSet"`
				} `xml:"Period"`
			}
			if err := xml.Unmarshal(raw, &mpd); err != nil {
				t.Fatalf("unmarshal rewritten MPD: %v\n%s", err, raw)
			}

			localBase := resolveDASHFixtureURL(t, &url.URL{}, sess.LocalURL)
			expandBases := func(parents []*url.URL, refs []string) []*url.URL {
				if len(refs) == 0 {
					return parents
				}
				var out []*url.URL
				for _, parent := range parents {
					for _, ref := range refs {
						out = append(out, resolveDASHFixtureURL(t, parent, ref))
					}
				}
				return out
			}
			effectiveBases := expandBases([]*url.URL{localBase}, mpd.Bases)
			effectiveBases = expandBases(effectiveBases, mpd.Period.Bases)
			effectiveBases = expandBases(effectiveBases, mpd.Period.Adaptation.Rep.Bases)
			if len(effectiveBases) != 2 {
				t.Fatalf("expected 2 effective BaseURL alternatives, got %d (%v)\n%s", len(effectiveBases), effectiveBases, raw)
			}

			media := mpd.Period.Adaptation.Rep.Template.Media
			if media == "" {
				media = mpd.Period.Adaptation.Template.Media
			}
			segRef := strings.ReplaceAll(media, "$Number$", "1")

			// Primary HTTP BaseURL returns 404 from http://cdn.example.test/chunk/1.m4s.
			httpSegURL := resolveDASHFixtureURL(t, effectiveBases[0], segRef)
			if httpSegURL.Host != localBase.Host || !strings.HasPrefix(httpSegURL.Path, "/proxy/"+sess.ID+"/dash/") {
				t.Fatalf("primary segment URL bypassed relay: %s", httpSegURL)
			}
			r1, b1 := nativeProxyGet(t, localClient, httpSegURL.String())
			if r1.StatusCode != http.StatusNotFound {
				t.Fatalf("primary HTTP base got HTTP %d %q, want 404", r1.StatusCode, b1)
			}

			// Failover to alternate HTTPS BaseURL fetches https://cdn.example.test/chunk/1.m4s.
			httpsSegURL := resolveDASHFixtureURL(t, effectiveBases[1], segRef)
			if httpsSegURL.Host != localBase.Host || !strings.HasPrefix(httpsSegURL.Path, "/proxy/"+sess.ID+"/dash/") {
				t.Fatalf("alternate segment URL bypassed relay: %s", httpsSegURL)
			}
			r2, b2 := nativeProxyGet(t, localClient, httpsSegURL.String())
			if r2.StatusCode != http.StatusOK || string(b2) != "https-segment-ok" {
				t.Fatalf("failover HTTPS base got HTTP %d %q, want 200 https-segment-ok", r2.StatusCode, b2)
			}

			mu.Lock()
			gotFetched := slices.Clone(fetched)
			mu.Unlock()
			if !slices.Contains(gotFetched, "http://cdn.example.test/chunk/1.m4s") {
				t.Fatalf("primary attempt did not fetch over HTTP; fetched=%v", gotFetched)
			}
			if !slices.Contains(gotFetched, "https://cdn.example.test/chunk/1.m4s") {
				t.Fatalf("failover attempt did not fetch over HTTPS; fetched=%v", gotFetched)
			}

			// Verify scope enforcement on netpath hops: wrong parent prefix,
			// traversal, wrong target directory, and ?t= misuse must return 403.
			netSegment := sess.dashHopSegment(dashNetPathSegment)
			_, afterNetPath, ok := strings.Cut(httpsSegURL.Path, "/"+netSegment+"/")
			if !ok {
				t.Fatalf("expected netpath hop in %q", httpsSegURL.Path)
			}
			netTok, _, _ := strings.Cut(afterNetPath, "/")
			baseRest, _ := strings.CutPrefix(effectiveBases[1].Path, "/proxy/"+sess.ID+"/dash/")
			baseTok, baseSubDir, _ := strings.Cut(baseRest, "/")
			validParent := "/proxy/" + sess.ID + "/dash/" + baseTok + "/" + baseSubDir
			for _, badPath := range []string{
				"/proxy/" + sess.ID + "/dash/" + baseTok + "/other/" + netSegment + "/" + netTok + "/chunk/1.m4s",
				validParent + netSegment + "/" + netTok + "/other/1.m4s",
				validParent + netSegment + "/" + netTok + "/chunk/%2e%2e/secret",
				validParent + netSegment + "/unknown/chunk/1.m4s",
				"/proxy/" + sess.ID + "/stream?t=" + netTok,
			} {
				badResp, _ := nativeProxyGet(t, localClient, localBase.Scheme+"://"+localBase.Host+badPath)
				if badResp.StatusCode != http.StatusForbidden {
					t.Errorf("bad netpath request %q got HTTP %d, want 403", badPath, badResp.StatusCode)
				}
			}
		})
	}
}

// Regression test (Finding 5): a DASH manifest using /video// (consecutive
// slashes) as its BaseURL must serve its segments cleanly with HTTP 200
// (without ServeMux 301 normalization or 403 scope mismatch), while keeping
// strict scope checks for paths outside /video//.
func TestDASHConsecutiveSlashBaseURLServesSegmentsWithoutRedirectOr403(t *testing.T) {
	const manifest = `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011">
  <BaseURL>/video//</BaseURL>
  <Period>
    <AdaptationSet>
      <Representation id="v">
        <SegmentList>
          <SegmentURL media="part.m4s"/>
          <SegmentURL media="nested//seg2.m4s"/>
        </SegmentList>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`

	var (
		mu         sync.Mutex
		rawTargets []string
	)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		rawTargets = append(rawTargets, r.RequestURI)
		mu.Unlock()
		switch r.URL.Path {
		case "/live/manifest.mpd":
			w.Header().Set("Content-Type", dashMediaType)
			_, _ = io.WriteString(w, manifest)
		case "/video//part.m4s":
			_, _ = io.WriteString(w, "double-slash-part-1")
		case "/video//nested//seg2.m4s":
			_, _ = io.WriteString(w, "double-slash-part-2")
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL:                origin.URL + "/live/manifest.mpd",
		DisableSystemProxy: true,
		HTTPClient:         origin.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Stop()

	noRedirectClient := &http.Client{
		Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	resp, raw := nativeProxyGet(t, noRedirectClient, sess.LocalURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manifest HTTP %d: %s", resp.StatusCode, raw)
	}
	var parsed struct {
		BaseURL string `xml:"BaseURL"`
		Period  struct {
			Adaptation struct {
				Rep struct {
					Segs []struct {
						Media string `xml:"media,attr"`
					} `xml:"SegmentList>SegmentURL"`
				} `xml:"Representation"`
			} `xml:"AdaptationSet"`
		} `xml:"Period"`
	}
	if err := xml.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal rewritten MPD: %v\n%s", err, raw)
	}

	localBase := resolveDASHFixtureURL(t, &url.URL{}, sess.LocalURL)
	baseURL := resolveDASHFixtureURL(t, localBase, parsed.BaseURL)
	if !strings.HasSuffix(baseURL.Path, "/video//") {
		t.Fatalf("rewritten BaseURL lost consecutive slashes: %q", parsed.BaseURL)
	}

	wantBodies := []string{"double-slash-part-1", "double-slash-part-2"}
	if len(parsed.Period.Adaptation.Rep.Segs) != len(wantBodies) {
		t.Fatalf("unexpected segment count %d", len(parsed.Period.Adaptation.Rep.Segs))
	}
	for i, seg := range parsed.Period.Adaptation.Rep.Segs {
		segURL := resolveDASHFixtureURL(t, baseURL, seg.Media)
		segResp, segBody := nativeProxyGet(t, noRedirectClient, segURL.String())
		if segResp.StatusCode != http.StatusOK {
			t.Fatalf("segment %q got HTTP %d (Location=%q, body=%q), want 200 without redirect or 403",
				segURL, segResp.StatusCode, segResp.Header.Get("Location"), segBody)
		}
		if string(segBody) != wantBodies[i] {
			t.Fatalf("segment %q body = %q, want %q", segURL, segBody, wantBodies[i])
		}
	}

	mu.Lock()
	gotRaw := slices.Clone(rawTargets)
	mu.Unlock()
	for _, wantURI := range []string{"/video//part.m4s", "/video//nested//seg2.m4s"} {
		if !slices.Contains(gotRaw, wantURI) {
			t.Fatalf("origin did not receive exact raw URI %q; got=%v", wantURI, gotRaw)
		}
	}

	// Scope validation still rejects single-slash /video/part.m4s and traversal.
	rest, _ := strings.CutPrefix(baseURL.Path, "/proxy/"+sess.ID+"/dash/")
	tok, _, _ := strings.Cut(rest, "/")
	for _, badPath := range []string{
		"/proxy/" + sess.ID + "/dash/" + tok + "/video/part.m4s",
		"/proxy/" + sess.ID + "/dash/" + tok + "/video//%2e%2e/other.m4s",
	} {
		badResp, _ := nativeProxyGet(t, noRedirectClient, localBase.Scheme+"://"+localBase.Host+badPath)
		if badResp.StatusCode != http.StatusForbidden {
			t.Errorf("out-of-scope path %q got HTTP %d, want 403", badPath, badResp.StatusCode)
		}
	}
}

// Regression test (Finding 1): nested BaseURL alternatives at every level
// multiply into a Cartesian product of resolved URLs. The rewriter must stop
// at a bounded resolution budget instead of materializing N^4 alternatives.
func TestDASHCartesianBaseURLAlternativesFailWithinBudget(t *testing.T) {
	const alternatives = 32
	var mpd strings.Builder
	mpd.WriteString("<MPD>")
	writeLevel := func(name string) {
		for i := 0; i < alternatives; i++ {
			mpd.WriteString("<BaseURL>")
			mpd.WriteString(name)
			mpd.WriteString(strconv.Itoa(i))
			mpd.WriteString("/</BaseURL>")
		}
	}
	writeLevel("mpd")
	mpd.WriteString("<Period>")
	writeLevel("period")
	mpd.WriteString("<AdaptationSet>")
	writeLevel("adapt")
	mpd.WriteString(`<Representation id="v">`)
	writeLevel("rep")
	mpd.WriteString(`</Representation></AdaptationSet></Period></MPD>`)

	s := &Session{
		ID: "budget", LocalURL: "http://127.0.0.1:8080/proxy/budget/stream.mpd",
		OriginalURL: "https://media.example.test/live/manifest.mpd",
	}
	origin := resolveDASHFixtureURL(t, &url.URL{}, s.OriginalURL)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	_, err := s.rewriteDASHManifest([]byte(mpd.String()), origin, false)
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, errDASHBaseBudget) {
		t.Fatalf("Cartesian BaseURL rewrite error = %v, want errDASHBaseBudget", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("budgeted rewrite took %v, want it to fail fast", elapsed)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 64<<20 {
		t.Fatalf("budgeted rewrite allocated %d bytes, want bounded allocations", allocated)
	}

	// A manifest whose alternatives stay inside the budget still rewrites.
	var small strings.Builder
	small.WriteString("<MPD>")
	for i := 0; i < 2; i++ {
		small.WriteString("<BaseURL>mpd")
		small.WriteString(strconv.Itoa(i))
		small.WriteString("/</BaseURL>")
	}
	small.WriteString(`<Period><BaseURL>video/</BaseURL><AdaptationSet><Representation id="v"><SegmentTemplate media="seg-$Number$.m4s" duration="2"/></Representation></AdaptationSet></Period></MPD>`)
	if raw, err := s.rewriteDASHManifest([]byte(small.String()), origin, false); err != nil || !bytes.Contains(raw, []byte("BaseURL")) {
		t.Fatalf("small manifest rewrite = %q, %v; want success", raw, err)
	}
}

// Regression test (Finding 6): a literal upstream directory named like the
// generated network-path marker must pass through as an ordinary scoped
// segment instead of being interpreted as a proxy hop and rejected with 403.
func TestDASHLiteralNetPathDirectoryServesScopedSegment(t *testing.T) {
	const manifest = `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011">
  <BaseURL>/video/.kankan-dash-netpath/</BaseURL>
  <Period><AdaptationSet><Representation id="v"><SegmentList>
    <SegmentURL media="part.m4s"/>
  </SegmentList></Representation></AdaptationSet></Period>
</MPD>`

	var (
		mu      sync.Mutex
		targets []string
	)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		targets = append(targets, r.RequestURI)
		mu.Unlock()
		switch r.URL.Path {
		case "/live/manifest.mpd":
			w.Header().Set("Content-Type", dashMediaType)
			_, _ = io.WriteString(w, manifest)
		case "/video/.kankan-dash-netpath/part.m4s":
			_, _ = io.WriteString(w, "literal-segment-ok")
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL:                origin.URL + "/live/manifest.mpd",
		DisableSystemProxy: true,
		HTTPClient:         origin.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Stop()

	resp, raw := nativeProxyGet(t, origin.Client(), sess.LocalURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manifest HTTP %d: %s", resp.StatusCode, raw)
	}
	var parsed struct {
		BaseURL string `xml:"BaseURL"`
		Period  struct {
			Adaptation struct {
				Rep struct {
					Segs []struct {
						Media string `xml:"media,attr"`
					} `xml:"SegmentList>SegmentURL"`
				} `xml:"Representation"`
			} `xml:"AdaptationSet"`
		} `xml:"Period"`
	}
	if err := xml.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal rewritten MPD: %v\n%s", err, raw)
	}
	localBase := resolveDASHFixtureURL(t, &url.URL{}, sess.LocalURL)
	baseURL := resolveDASHFixtureURL(t, localBase, parsed.BaseURL)
	if len(parsed.Period.Adaptation.Rep.Segs) != 1 {
		t.Fatalf("unexpected segment count: %s", raw)
	}
	segURL := resolveDASHFixtureURL(t, baseURL, parsed.Period.Adaptation.Rep.Segs[0].Media)
	segResp, segBody := nativeProxyGet(t, origin.Client(), segURL.String())
	if segResp.StatusCode != http.StatusOK || string(segBody) != "literal-segment-ok" {
		t.Fatalf("literal marker segment got HTTP %d %q, want 200", segResp.StatusCode, segBody)
	}
	mu.Lock()
	gotTargets := slices.Clone(targets)
	mu.Unlock()
	if !slices.Contains(gotTargets, "/video/.kankan-dash-netpath/part.m4s") {
		t.Fatalf("origin did not receive the literal upstream path; got=%v", gotTargets)
	}
}

// Regression test (Finding 7): an MPD without an explicit BaseURL must keep
// its document path in the synthesized proxy base so a query-only
// SegmentTemplate resolves to /live/manifest?segment=1 per RFC 3986, while
// ordinary relative segments still resolve against /live/.
func TestDASHQueryOnlySegmentTemplateUsesManifestPath(t *testing.T) {
	const manifest = `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011">
  <Period><AdaptationSet>
    <Representation id="query"><SegmentTemplate media="?segment=$Number$" duration="2"/></Representation>
    <Representation id="relative"><SegmentTemplate media="seg_$Number$.m4s" duration="2"/></Representation>
  </AdaptationSet></Period>
</MPD>`
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/live/manifest" && r.URL.Query().Get("segment") == "1":
			_, _ = io.WriteString(w, "query-segment-ok")
		case r.URL.Path == "/live/manifest":
			w.Header().Set("Content-Type", dashMediaType)
			_, _ = io.WriteString(w, manifest)
		case r.URL.Path == "/live/seg_1.m4s":
			_, _ = io.WriteString(w, "relative-segment-ok")
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL:                origin.URL + "/live/manifest",
		DisableSystemProxy: true,
		HTTPClient:         origin.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Stop()

	resp, raw := nativeProxyGet(t, origin.Client(), sess.LocalURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manifest HTTP %d: %s", resp.StatusCode, raw)
	}
	var parsed struct {
		BaseURL string `xml:"BaseURL"`
		Period  struct {
			Adaptation struct {
				Reps []struct {
					ID       string `xml:"id,attr"`
					Template struct {
						Media string `xml:"media,attr"`
					} `xml:"SegmentTemplate"`
				} `xml:"Representation"`
			} `xml:"AdaptationSet"`
		} `xml:"Period"`
	}
	if err := xml.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal rewritten MPD: %v\n%s", err, raw)
	}
	localBase := resolveDASHFixtureURL(t, &url.URL{}, sess.LocalURL)
	baseURL := resolveDASHFixtureURL(t, localBase, parsed.BaseURL)
	if !strings.HasSuffix(baseURL.Path, "/live/manifest") {
		t.Fatalf("synthesized BaseURL lost the document path: %q", parsed.BaseURL)
	}
	want := map[string]string{"query": "query-segment-ok", "relative": "relative-segment-ok"}
	for _, rep := range parsed.Period.Adaptation.Reps {
		media := strings.ReplaceAll(rep.Template.Media, "$Number$", "1")
		segURL := resolveDASHFixtureURL(t, baseURL, media)
		segResp, segBody := nativeProxyGet(t, origin.Client(), segURL.String())
		if segResp.StatusCode != http.StatusOK || string(segBody) != want[rep.ID] {
			t.Errorf("representation %q media %q got HTTP %d %q, want %q", rep.ID, rep.Template.Media, segResp.StatusCode, segBody, want[rep.ID])
		}
	}
}

// Regression test (Finding 8): the relay cannot rewrite DASH patches, so a
// PatchLocation element must be omitted from the rewritten manifest instead of
// advertising an unproxied patch that could undo the scoped media rewrite.
func TestDASHPatchLocationOmittedFromRewrittenManifest(t *testing.T) {
	const manifest = `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" xmlns:xlink="http://www.w3.org/1999/xlink">
  <PatchLocation xlink:href="patch.mpd"/>
  <PatchLocation>text-patch.mpd</PatchLocation>
  <Location>manifest-updated.mpd</Location>
  <Period>
    <PatchLocation>period-patch.mpd</PatchLocation>
    <AdaptationSet><Representation id="v">
      <SegmentTemplate media="/media/$Number$.m4s" duration="2"/>
    </Representation></AdaptationSet>
  </Period>
</MPD>`
	s := &Session{
		ID: "patch", LocalURL: "http://127.0.0.1:8080/proxy/patch/stream.mpd",
		OriginalURL: "https://media.example.test/live/manifest.mpd",
	}
	origin := resolveDASHFixtureURL(t, &url.URL{}, s.OriginalURL)
	raw, err := s.rewriteDASHManifest([]byte(manifest), origin, false)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("PatchLocation")) {
		t.Fatalf("rewritten manifest still advertises a patch location: %s", raw)
	}
	var parsed struct {
		Location string `xml:"Location"`
		Period   struct {
			Adaptation struct {
				Rep struct {
					Template struct {
						Media string `xml:"media,attr"`
					} `xml:"SegmentTemplate"`
				} `xml:"Representation"`
			} `xml:"AdaptationSet"`
		} `xml:"Period"`
	}
	if err := xml.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal rewritten MPD: %v\n%s", err, raw)
	}
	if !strings.Contains(parsed.Location, "/proxy/patch/dash/") {
		t.Fatalf("Location was not rewritten through the relay: %q", parsed.Location)
	}
	media := parsed.Period.Adaptation.Rep.Template.Media
	if !strings.Contains(media, "/proxy/patch/dash/") {
		t.Fatalf("SegmentTemplate media was not rewritten through the relay: %q", media)
	}
}

// Regression test (Finding 4): an origin that ignores Range and answers 200
// with a >512-byte XML comment before <MPD type="dynamic"> must be classified
// from that same response. The probe must not discard the full 200 and retry,
// which a rate-limited second request would turn into a finite MP4.
func TestDASHProbeReadsDynamicOpeningTagFromRangedOKResponse(t *testing.T) {
	body := "<!--" + strings.Repeat("x", 640) + `--><MPD type="dynamic">`
	var (
		mu      sync.Mutex
		gets    int
		retried int
	)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		mu.Lock()
		gets++
		if r.Header.Get("Range") == "" {
			retried++
		}
		mu.Unlock()
		if r.Header.Get("Range") == "" {
			http.Error(w, "second request rejected", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = io.WriteString(w, body)
	}))
	defer origin.Close()

	probe := probeHTTPMedia(t.Context(), StreamOptions{
		URL:                origin.URL + "/stream.mp4",
		Timeout:            2 * time.Second,
		DisableSystemProxy: true,
		HTTPClient:         origin.Client(),
	})
	if !probe.isDASH || !probe.dashDynamic || probe.finite {
		t.Fatalf("probe = %+v, want isDASH=true dashDynamic=true finite=false", probe)
	}
	mu.Lock()
	gotGets, gotRetried := gets, retried
	mu.Unlock()
	if gotGets != 1 || gotRetried != 0 {
		t.Fatalf("probe made %d GETs (%d without Range), want a single ranged request", gotGets, gotRetried)
	}
}

// Regression test (Finding 5): when the original 206 prefix is only "<!", a
// retried full response labeled application/dash+xml must not replace it
// unless its bytes identify an <MPD> root. The original 206 must be served
// verbatim instead of a 502.
func TestDASHPrefixRetryRequiresManifestBytesNotMediaType(t *testing.T) {
	const page = "<!DOCTYPE html><html><body>not a dash manifest</body></html>"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-1" {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Range", "bytes 0-1/"+strconv.Itoa(len(page)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, page[:2]) // "<!"
			return
		}
		w.Header().Set("Content-Type", dashMediaType)
		_, _ = io.WriteString(w, page)
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL:                origin.URL + "/live/page",
		DisableSystemProxy: true,
		HTTPClient:         origin.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Stop()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-1")
	resp, err := origin.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusPartialContent || string(raw) != "<!" {
		t.Fatalf("mislabeled DASH retry response = HTTP %d %q, want original 206 %q", resp.StatusCode, raw, "<!")
	}
}

// Regression test (Audit AN Finding 1): an MPD served from a URL with an
// empty path (http://origin.example.test) and no explicit <BaseURL> must
// synthesize a proxy BaseURL for "/" instead of failing the rewrite with 502.
func TestDASHPathlessManifestURLSynthesizesBaseURL(t *testing.T) {
	const manifest = `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011">
  <Period><AdaptationSet>
    <Representation id="v"><SegmentTemplate media="seg_$Number$.m4s" duration="2"/></Representation>
  </AdaptationSet></Period>
</MPD>`
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", dashMediaType)
			_, _ = io.WriteString(w, manifest)
		case "/seg_1.m4s":
			_, _ = io.WriteString(w, "pathless-segment-ok")
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL:                origin.URL,
		DisableSystemProxy: true,
		HTTPClient:         origin.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Stop()

	resp, raw := nativeProxyGet(t, origin.Client(), sess.LocalURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pathless MPD URL got HTTP %d: %s", resp.StatusCode, raw)
	}
	var parsed struct {
		BaseURL string `xml:"BaseURL"`
		Period  struct {
			Adaptation struct {
				Rep struct {
					Template struct {
						Media string `xml:"media,attr"`
					} `xml:"SegmentTemplate"`
				} `xml:"Representation"`
			} `xml:"AdaptationSet"`
		} `xml:"Period"`
	}
	if err := xml.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal rewritten MPD: %v\n%s", err, raw)
	}
	if parsed.BaseURL == "" {
		t.Fatalf("rewritten manifest has no synthesized BaseURL: %s", raw)
	}
	localBase := resolveDASHFixtureURL(t, &url.URL{}, sess.LocalURL)
	baseURL := resolveDASHFixtureURL(t, localBase, parsed.BaseURL)
	media := strings.ReplaceAll(parsed.Period.Adaptation.Rep.Template.Media, "$Number$", "1")
	segURL := resolveDASHFixtureURL(t, baseURL, media)
	segResp, segBody := nativeProxyGet(t, origin.Client(), segURL.String())
	if segResp.StatusCode != http.StatusOK || string(segBody) != "pathless-segment-ok" {
		t.Fatalf("pathless manifest segment got HTTP %d %q, want 200 pathless-segment-ok", segResp.StatusCode, segBody)
	}
}

// Regression test (Audit AN Finding 2): the Representation path must not
// materialize the inherited BaseURL strings when nothing needs rebasing.
// 256 MPD alternatives x thousands of Representations previously allocated
// 256 strings per Representation outside dashResolutionBudget.
func TestDASHRepresentationRewriteAvoidsBaseAmplification(t *testing.T) {
	const alternatives = maxDASHBaseAlternatives
	const representations = 8000
	var mpd strings.Builder
	mpd.WriteString("<MPD>")
	for i := 0; i < alternatives; i++ {
		mpd.WriteString("<BaseURL>alt")
		mpd.WriteString(strconv.Itoa(i))
		mpd.WriteString("/</BaseURL>")
	}
	mpd.WriteString("<Period><AdaptationSet>")
	for i := 0; i < representations; i++ {
		mpd.WriteString(`<Representation id="v`)
		mpd.WriteString(strconv.Itoa(i))
		mpd.WriteString(`"/>`)
	}
	mpd.WriteString("</AdaptationSet></Period></MPD>")

	s := &Session{
		ID: "amplify", LocalURL: "http://127.0.0.1:8080/proxy/amplify/stream.mpd",
		OriginalURL: "https://media.example.test/live/manifest.mpd",
	}
	origin := resolveDASHFixtureURL(t, &url.URL{}, s.OriginalURL)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	raw, err := s.rewriteDASHManifest([]byte(mpd.String()), origin, false)
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("rewrite of %d alternatives x %d representations: %v", alternatives, representations, err)
	}
	if bytes.Count(raw, []byte("<Representation")) != representations {
		t.Fatalf("rewritten manifest lost representations: %d", bytes.Count(raw, []byte("<Representation")))
	}
	if elapsed > 2*time.Second {
		t.Fatalf("rewrite took %v, want it to stay fast", elapsed)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 32<<20 {
		t.Fatalf("rewrite allocated %d bytes, want base strings computed once per level", allocated)
	}
}

// Regression test (Audit AN Finding 3): a dash-rootpath: scope token must be
// refused by the non-DASH ?t= entry point with 403, matching the dash: and
// dash-netpath: markers, instead of falling through to a 502 upstream fetch.
func TestDASHRootPathTokenRejectedAtQueryTokenEntry(t *testing.T) {
	const manifest = `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011">
  <BaseURL>http://origin.example.test/root/</BaseURL>
  <BaseURL>https://origin.example.test/root/</BaseURL>
  <Period><AdaptationSet>
    <SegmentTemplate media="/media/seg-$Number$.m4s" duration="2"/>
    <Representation id="v"/>
  </AdaptationSet></Period>
</MPD>`
	upstreamClient := &http.Client{Transport: dashRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == "http://origin.example.test/live/manifest.mpd" {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{dashMediaType}},
				Body:       io.NopCloser(strings.NewReader(manifest)),
				Request:    r,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("not found: " + r.URL.String())),
			Request:    r,
		}, nil
	})}
	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL:                "http://origin.example.test/live/manifest.mpd",
		DisableSystemProxy: true,
		HTTPClient:         upstreamClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Stop()

	localClient := &http.Client{Transport: &http.Transport{Proxy: nil}}
	resp, raw := nativeProxyGet(t, localClient, sess.LocalURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manifest HTTP %d: %s", resp.StatusCode, raw)
	}
	var parsed struct {
		Period struct {
			Adaptation struct {
				Template struct {
					Media string `xml:"media,attr"`
				} `xml:"SegmentTemplate"`
			} `xml:"AdaptationSet"`
		} `xml:"Period"`
	}
	if err := xml.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal rewritten MPD: %v\n%s", err, raw)
	}
	media := parsed.Period.Adaptation.Template.Media
	rootMarker := sess.dashHopSegment(dashRootPathSegment) + "/"
	_, afterMarker, ok := strings.Cut(media, rootMarker)
	if !ok {
		t.Fatalf("root-relative media was not rewritten through a root-path hop: %q", media)
	}
	rootTok, _, ok := strings.Cut(afterMarker, "/")
	if !ok || rootTok == "" {
		t.Fatalf("root-path hop carries no token: %q", media)
	}
	localBase := resolveDASHFixtureURL(t, &url.URL{}, sess.LocalURL)
	badURL := localBase.Scheme + "://" + localBase.Host + "/proxy/" + sess.ID + "/stream?t=" + rootTok
	badResp, badBody := nativeProxyGet(t, localClient, badURL)
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("dash-rootpath token via ?t= got HTTP %d %q, want 403", badResp.StatusCode, badBody)
	}
}

// Regression test (Audit AN Finding 4): bitstreamSwitching is xs:boolean, not
// a URL. An xml:base on SegmentTemplate forces attribute rewriting; the
// boolean must survive verbatim while the media template is proxied.
func TestDASHSegmentTemplateBitstreamSwitchingPreserved(t *testing.T) {
	const manifest = `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011">
  <Period><AdaptationSet><Representation id="v">
    <SegmentTemplate xml:base="chunks/" media="seg_$Number$.m4s" bitstreamSwitching="true" duration="2"/>
  </Representation></AdaptationSet></Period>
</MPD>`
	s := &Session{
		ID: "switch", LocalURL: "http://127.0.0.1:8080/proxy/switch/stream.mpd",
		OriginalURL: "https://media.example.test/live/manifest.mpd",
	}
	origin := resolveDASHFixtureURL(t, &url.URL{}, s.OriginalURL)
	raw, err := s.rewriteDASHManifest([]byte(manifest), origin, false)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Period struct {
			Adaptation struct {
				Rep struct {
					Template struct {
						Media     string `xml:"media,attr"`
						Switching string `xml:"bitstreamSwitching,attr"`
					} `xml:"SegmentTemplate"`
				} `xml:"Representation"`
			} `xml:"AdaptationSet"`
		} `xml:"Period"`
	}
	if err := xml.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal rewritten MPD: %v\n%s", err, raw)
	}
	template := parsed.Period.Adaptation.Rep.Template
	if template.Switching != "true" {
		t.Fatalf("bitstreamSwitching = %q, want \"true\" preserved verbatim: %s", template.Switching, raw)
	}
	if !strings.Contains(template.Media, "/proxy/switch/dash/") {
		t.Fatalf("media was not rewritten through the relay: %q", template.Media)
	}
}

// XLink references name a manifest fetch and must always be rewritten to an
// absolute proxy URL. With multiple BaseURL alternatives the rewriter used to
// emit a relative hop for same-path and directory-escaping references; a DASH
// client resolves that against the local manifest URL without the DASH scope
// token, and the relay answers 403.
func TestDASHMultiBaseURLXLinkUsesAbsoluteProxyURL(t *testing.T) {
	const periodXML = `<Period xmlns="urn:mpeg:dash:schema:mpd:2011"><BaseURL>video/</BaseURL></Period>`
	for _, tc := range []struct {
		name  string
		bases []string
		href  string
		path  string
	}{
		{"same path", []string{"%s/live/", "%s/live/"}, "period.xml", "/live/period.xml"},
		{"relative escape", []string{"%s/a/b/", "%s/c/d/"}, "../ads/period.xml", "/a/ads/period.xml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var originURL string
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/live/stream.mpd":
					w.Header().Set("Content-Type", dashMediaType)
					var manifest strings.Builder
					manifest.WriteString(`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" xmlns:xlink="` + dashXLinkNamespace + `" type="static">`)
					for _, base := range tc.bases {
						manifest.WriteString("<BaseURL>" + strings.ReplaceAll(base, "%s", originURL) + "</BaseURL>")
					}
					manifest.WriteString(`<Period xlink:href="` + tc.href + `" xlink:actuate="onLoad"/></MPD>`)
					_, _ = io.WriteString(w, manifest.String())
				case tc.path:
					w.Header().Set("Content-Type", dashMediaType)
					_, _ = io.WriteString(w, periodXML)
				default:
					http.NotFound(w, r)
				}
			}))
			defer origin.Close()
			originURL = origin.URL

			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
				URL:                origin.URL + "/live/stream.mpd",
				DisableSystemProxy: true,
				HTTPClient:         origin.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Stop()

			_, raw := nativeProxyGet(t, origin.Client(), sess.LocalURL)
			var href string
			dec := xml.NewDecoder(bytes.NewReader(raw))
			for {
				tok, err := dec.Token()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				start, ok := tok.(xml.StartElement)
				if !ok || start.Name.Local != "Period" {
					continue
				}
				for _, attr := range start.Attr {
					if attr.Name.Local == "href" && attr.Name.Space == dashXLinkNamespace {
						href = attr.Value
					}
				}
			}
			if href == "" {
				t.Fatalf("xlink href missing from rewritten manifest: %s", raw)
			}
			manifestURL, err := url.Parse(sess.LocalURL)
			if err != nil {
				t.Fatal(err)
			}
			target := resolveDASHFixtureURL(t, manifestURL, href)
			if target.Host != manifestURL.Host || !strings.HasPrefix(target.Path, "/proxy/"+sess.ID+"/dash/") {
				t.Fatalf("xlink href is not an absolute scoped proxy URL: %q", href)
			}
			resp, body := nativeProxyGet(t, origin.Client(), target.String())
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("xlink fetch = HTTP %d %q", resp.StatusCode, body)
			}
		})
	}
}

// TestDASHUTCTimingOnlyForwardsInlineDirectTiming pins Wave-7 R2-C2: a
// non-direct UTCTiming value names an external clock source the DASH client
// would contact outside the relay, so only an inline direct timestamp survives
// the rewrite. A namespaced x:schemeIdUri/x:value pair must not shadow the
// unprefixed external http-xsdate scheme and turn it into an inline clock.
func TestDASHUTCTimingOnlyForwardsInlineDirectTiming(t *testing.T) {
	const manifest = `<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic">
  <UTCTiming schemeIdUri="urn:mpeg:dash:utc:direct:2014" value="2026-01-01T00:00:00Z"/>
  <UTCTiming schemeIdUri="urn:mpeg:dash:utc:direct:2014" value="not-a-timestamp"/>
  <UTCTiming schemeIdUri="urn:mpeg:dash:utc:http-xsdate:2014" value="http://169.254.169.254/latest/meta-data/"/>
  <UTCTiming schemeIdUri="urn:mpeg:dash:utc:ntp:2014" value="pool.ntp.org"/>
  <UTCTiming schemeIdUri="urn:example:custom" value="http://metadata.example.test/"/>
  <UTCTiming xmlns:x="urn:example:shadow" schemeIdUri="urn:mpeg:dash:utc:http-xsdate:2014" value="http://169.254.169.254/latest/meta-data/" x:schemeIdUri="urn:mpeg:dash:utc:direct:2014" x:value="2026-01-01T00:00:00Z"/>
  <Period><AdaptationSet><Representation>
    <SegmentTemplate media="s$Number$.m4s" initialization="i.mp4"/>
  </Representation></AdaptationSet></Period>
</MPD>`
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", dashMediaType)
		_, _ = io.WriteString(w, manifest)
	}))
	defer origin.Close()
	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL: origin.URL + "/manifest.mpd", DisableSystemProxy: true, HTTPClient: origin.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, body := nativeProxyGet(t, origin.Client(), sess.LocalURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manifest HTTP %d: %q", resp.StatusCode, body)
	}
	text := string(body)
	if strings.Count(text, "<UTCTiming") != 1 || !strings.Contains(text, "2026-01-01T00:00:00Z") {
		t.Fatalf("direct timing not preserved exclusively: %q", text)
	}
	for _, forbidden := range []string{"not-a-timestamp", "169.254.169.254", "pool.ntp.org", "urn:example:custom", "metadata.example.test"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("rewritten manifest still carries %q: %q", forbidden, text)
		}
	}
}

// TestDASHHEADRejectsEncodedManifest pins the HEAD half of Wave-7 R2-C1: a
// HEAD probe must not answer 200 for a DASH manifest whose body the GET path
// would refuse to decode, because that response advertises a manifest the
// relay never inspected.
func TestDASHHEADRejectsEncodedManifest(t *testing.T) {
	const manifest = `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic"><Period/></MPD>`
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", dashMediaType)
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = io.WriteString(w, manifest)
	}))
	defer origin.Close()
	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL: origin.URL + "/manifest.mpd", DisableSystemProxy: true, HTTPClient: origin.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodHead, sess.LocalURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := origin.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("encoded DASH HEAD = HTTP %d; want 502", resp.StatusCode)
	}
}

func TestDASHStaticScopeSurvivesPastTTL(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mpdAttr    string
		wantStatus int
	}{
		{name: "explicit static", mpdAttr: ` type="static"`, wantStatus: http.StatusOK},
		{name: "default static", mpdAttr: ``, wantStatus: http.StatusOK},
		{name: "dynamic expires", mpdAttr: ` type="dynamic"`, wantStatus: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" xmlns:xlink="http://www.w3.org/1999/xlink"` + tc.mpdAttr + `>` +
				`<BaseURL>vod/</BaseURL>` +
				`<Period xlink:href="period.xml">` +
				`<AdaptationSet><Representation id="1"><SegmentTemplate media="seg-$Number$.m4s"/></Representation></AdaptationSet>` +
				`</Period></MPD>`
			const periodXML = `<Period><BaseURL>xlink-seg/</BaseURL><AdaptationSet><Representation id="2"><SegmentTemplate media="part-$Number$.m4s"/></Representation></AdaptationSet></Period>`
			var mpdFetches atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/manifest.mpd":
					mpdFetches.Add(1)
					w.Header().Set("Content-Type", dashMediaType)
					_, _ = io.WriteString(w, manifest)
				case "/vod/seg-1.m4s":
					w.Header().Set("Content-Type", "video/mp4")
					_, _ = io.WriteString(w, "segment-payload-1")
				case "/vod/period.xml":
					w.Header().Set("Content-Type", dashMediaType)
					_, _ = io.WriteString(w, periodXML)
				case "/vod/xlink-seg/part-1.m4s":
					w.Header().Set("Content-Type", "video/mp4")
					_, _ = io.WriteString(w, "xlink-segment-payload")
				default:
					http.NotFound(w, r)
				}
			}))
			defer origin.Close()

			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
				URL: origin.URL + "/manifest.mpd", DisableSystemProxy: true, HTTPClient: origin.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Unix(1700000000, 0)
			sess.mu.Lock()
			sess.dashScopes.now = func() time.Time { return now }
			sess.mu.Unlock()

			resp, body := nativeProxyGet(t, origin.Client(), sess.LocalURL)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("manifest HTTP %d: %q", resp.StatusCode, body)
			}
			var parsed struct {
				BaseURL string `xml:"BaseURL"`
				Period  struct {
					Href string `xml:"http://www.w3.org/1999/xlink href,attr"`
				} `xml:"Period"`
			}
			if err := xml.Unmarshal(body, &parsed); err != nil {
				t.Fatalf("unmarshal rewritten MPD: %v (%q)", err, body)
			}
			segURL := parsed.BaseURL + "seg-1.m4s"

			// Also resolve the XLink fragment before advancing the clock.
			xResp, xBody := nativeProxyGet(t, origin.Client(), parsed.Period.Href)
			if xResp.StatusCode != http.StatusOK {
				t.Fatalf("xlink HTTP %d: %q", xResp.StatusCode, xBody)
			}
			var parsedPeriod struct {
				BaseURL string `xml:"BaseURL"`
			}
			if err := xml.Unmarshal(xBody, &parsedPeriod); err != nil {
				t.Fatalf("unmarshal rewritten Period: %v (%q)", err, xBody)
			}
			xlinkSegURL := resolveDASHFixtureURL(t, resolveDASHFixtureURL(t, &url.URL{}, parsed.Period.Href), parsedPeriod.BaseURL+"part-1.m4s").String()

			// Advance past the 6-hour dynamic TTL without reloading the manifest.
			sess.mu.Lock()
			now = now.Add(dashScopeTTL + time.Hour)
			sess.mu.Unlock()

			segResp, segBody := nativeProxyGet(t, origin.Client(), segURL)
			if segResp.StatusCode != tc.wantStatus {
				t.Fatalf("segment after 7h = HTTP %d (%q), want HTTP %d", segResp.StatusCode, segBody, tc.wantStatus)
			}
			if tc.wantStatus == http.StatusOK && string(segBody) != "segment-payload-1" {
				t.Fatalf("segment body = %q, want segment-payload-1", segBody)
			}
			if got := mpdFetches.Load(); got != 1 {
				t.Fatalf("manifest fetches = %d, want 1 (no reload)", got)
			}

			xSegResp, xSegBody := nativeProxyGet(t, origin.Client(), xlinkSegURL)
			if xSegResp.StatusCode != tc.wantStatus {
				t.Fatalf("xlink segment after 7h = HTTP %d (%q), want HTTP %d", xSegResp.StatusCode, xSegBody, tc.wantStatus)
			}
			if tc.wantStatus == http.StatusOK && string(xSegBody) != "xlink-segment-payload" {
				t.Fatalf("xlink segment body = %q, want xlink-segment-payload", xSegBody)
			}
		})
	}
}

func TestDASHStaticScopeRespectsCapacityAndDynamicExpiry(t *testing.T) {
	start := time.Unix(1700000000, 0)
	now := start
	leases := dashScopeLeases{now: func() time.Time { return now }}

	// Publish a static lease before a dynamic lease: the static lease must not
	// block pruning of expired dynamic leases.
	leases.publish(map[string][sha256.Size]byte{"static-1": {}}, true)
	leases.publish(map[string][sha256.Size]byte{"dyn-1": {}}, false)

	now = start.Add(dashScopeTTL + time.Second)
	leases.prune(now)
	if leases.byToken["static-1"] == nil {
		t.Fatal("static lease expired unexpectedly")
	}
	if leases.byToken["dyn-1"] != nil {
		t.Fatal("expired dynamic lease was not pruned behind static lease")
	}

	// Capacity cap still strictly bounds static leases and evicts oldest first.
	for i := 0; i < maxDASHScopeLeases+5; i++ {
		leases.publish(map[string][sha256.Size]byte{fmt.Sprintf("cap-%d", i): {}}, true)
	}
	if got := len(leases.byToken); got != maxDASHScopeLeases {
		t.Fatalf("lease count = %d, want capped at %d", got, maxDASHScopeLeases)
	}
	if leases.byToken["static-1"] != nil {
		t.Fatal("oldest static lease was not evicted past capacity")
	}
}

func TestDASHStaticAndDynamicScopesStayIsolatedAcrossOrdersAndXLinks(t *testing.T) {
	const (
		staticMPD = `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" xmlns:xlink="http://www.w3.org/1999/xlink" type="static">` +
			`<BaseURL>shared/</BaseURL>` +
			`<Period xlink:href="period.xml"><AdaptationSet><Representation id="1"><SegmentTemplate media="seg-$Number$.m4s"/></Representation></AdaptationSet></Period>` +
			`</MPD>`
		dynamicMPD = `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" xmlns:xlink="http://www.w3.org/1999/xlink" type="dynamic">` +
			`<BaseURL>shared/</BaseURL>` +
			`<Period xlink:href="period.xml"><AdaptationSet><Representation id="1"><SegmentTemplate media="seg-$Number$.m4s"/></Representation></AdaptationSet></Period>` +
			`</MPD>`
		periodXML = `<Period><BaseURL>nested/</BaseURL><AdaptationSet><Representation id="2"><SegmentTemplate media="part-$Number$.m4s"/></Representation></AdaptationSet></Period>`
	)

	for _, order := range []string{"static_then_dynamic", "dynamic_then_static"} {
		t.Run(order, func(t *testing.T) {
			var serveDynamic atomic.Bool
			if order == "dynamic_then_static" {
				serveDynamic.Store(true)
			}
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/manifest.mpd":
					w.Header().Set("Content-Type", dashMediaType)
					if serveDynamic.Load() {
						_, _ = io.WriteString(w, dynamicMPD)
					} else {
						_, _ = io.WriteString(w, staticMPD)
					}
				case "/shared/seg-1.m4s":
					w.Header().Set("Content-Type", "video/mp4")
					_, _ = io.WriteString(w, "seg-ok")
				case "/shared/period.xml":
					w.Header().Set("Content-Type", dashMediaType)
					_, _ = io.WriteString(w, periodXML)
				case "/shared/nested/part-1.m4s":
					w.Header().Set("Content-Type", "video/mp4")
					_, _ = io.WriteString(w, "xlink-ok")
				default:
					http.NotFound(w, r)
				}
			}))
			defer origin.Close()

			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
				URL: origin.URL + "/manifest.mpd", DisableSystemProxy: true, HTTPClient: origin.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Unix(1700000000, 0)
			sess.mu.Lock()
			sess.dashScopes.now = func() time.Time { return now }
			sess.mu.Unlock()

			parseMPD := func(body []byte) (segURL, xlinkURL string) {
				var parsed struct {
					BaseURL string `xml:"BaseURL"`
					Period  struct {
						Href string `xml:"http://www.w3.org/1999/xlink href,attr"`
					} `xml:"Period"`
				}
				if err := xml.Unmarshal(body, &parsed); err != nil {
					t.Fatalf("unmarshal MPD: %v (%q)", err, body)
				}
				return parsed.BaseURL + "seg-1.m4s", parsed.Period.Href
			}

			// First publication.
			resp1, body1 := nativeProxyGet(t, origin.Client(), sess.LocalURL)
			if resp1.StatusCode != http.StatusOK {
				t.Fatalf("first MPD HTTP %d", resp1.StatusCode)
			}
			firstSeg, firstXLink := parseMPD(body1)

			// Flip mode and publish second MPD sharing the exact same upstream directory & XLink URL
			// BEFORE resolving the first MPD's XLink fragment!
			serveDynamic.Store(!serveDynamic.Load())
			resp2, body2 := nativeProxyGet(t, origin.Client(), sess.LocalURL)
			if resp2.StatusCode != http.StatusOK {
				t.Fatalf("second MPD HTTP %d", resp2.StatusCode)
			}
			secondSeg, secondXLink := parseMPD(body2)

			var staticSeg, dynamicSeg, staticXLink, dynamicXLink string
			if order == "static_then_dynamic" {
				staticSeg, staticXLink = firstSeg, firstXLink
				dynamicSeg, dynamicXLink = secondSeg, secondXLink
			} else {
				dynamicSeg, dynamicXLink = firstSeg, firstXLink
				staticSeg, staticXLink = secondSeg, secondXLink
			}
			if staticSeg == dynamicSeg {
				t.Fatalf("static and dynamic scopes collided on the same token: %q", staticSeg)
			}

			// Resolve both XLink fragments after both MPDs have published.
			resolveXLinkSeg := func(xlinkURL string) string {
				r, b := nativeProxyGet(t, origin.Client(), xlinkURL)
				if r.StatusCode != http.StatusOK {
					t.Fatalf("xlink %q HTTP %d: %q", xlinkURL, r.StatusCode, b)
				}
				var p struct {
					BaseURL string `xml:"BaseURL"`
				}
				if err := xml.Unmarshal(b, &p); err != nil {
					t.Fatalf("unmarshal period: %v (%q)", err, b)
				}
				return resolveDASHFixtureURL(t, resolveDASHFixtureURL(t, &url.URL{}, xlinkURL), p.BaseURL+"part-1.m4s").String()
			}
			staticXLinkSeg := resolveXLinkSeg(staticXLink)
			dynamicXLinkSeg := resolveXLinkSeg(dynamicXLink)

			// Advance past 6h dynamic TTL.
			sess.mu.Lock()
			now = now.Add(dashScopeTTL + time.Hour)
			sess.mu.Unlock()

			// Static segment & static XLink segment MUST survive.
			if r, b := nativeProxyGet(t, origin.Client(), staticSeg); r.StatusCode != http.StatusOK || string(b) != "seg-ok" {
				t.Fatalf("static segment after TTL = HTTP %d (%q), want 200 seg-ok", r.StatusCode, b)
			}
			if r, b := nativeProxyGet(t, origin.Client(), staticXLinkSeg); r.StatusCode != http.StatusOK || string(b) != "xlink-ok" {
				t.Fatalf("static xlink segment after TTL = HTTP %d (%q), want 200 xlink-ok", r.StatusCode, b)
			}
			// Dynamic segment & dynamic XLink segment MUST expire with 403.
			if r, _ := nativeProxyGet(t, origin.Client(), dynamicSeg); r.StatusCode != http.StatusForbidden {
				t.Fatalf("dynamic segment after TTL = HTTP %d, want 403", r.StatusCode)
			}
			if r, _ := nativeProxyGet(t, origin.Client(), dynamicXLinkSeg); r.StatusCode != http.StatusForbidden {
				t.Fatalf("dynamic xlink segment after TTL = HTTP %d, want 403", r.StatusCode)
			}
		})
	}
}

// TestServeDASHManifestRejectsTruncatedContentRange pins the missing guard for
// a 200 response whose Content-Range declares the complete representation but
// whose body stopped early. A chunked truncated XLink fragment can end exactly
// on a </Period> boundary, so it still parses as valid XML: without the
// body-length check the relay rewrites it and serves HTTP 200, silently
// dropping every trailing <Period> the declared total promised.
func TestServeDASHManifestRejectsTruncatedContentRange(t *testing.T) {
	const full = `<Period xmlns="urn:mpeg:dash:schema:mpd:2011"><BaseURL>live/</BaseURL></Period>` +
		`<Period xmlns="urn:mpeg:dash:schema:mpd:2011"><BaseURL>trailing/</BaseURL></Period>`
	const head = `<Period xmlns="urn:mpeg:dash:schema:mpd:2011"><BaseURL>live/</BaseURL></Period>`
	for _, tc := range []struct {
		name         string
		body         string
		contentRange string
		wantStatus   int
	}{
		{
			// The truncation the guard must catch: the body is a valid
			// standalone Period fragment, so only the declared total proves the
			// trailing Period is missing.
			name:         "fragment cut after Period",
			body:         head,
			contentRange: fmt.Sprintf("bytes 0-%d/%d", len(full)-1, len(full)),
			wantStatus:   http.StatusBadGateway,
		},
		{
			// A body that advertises exactly its own length is a complete
			// representation and must keep being served.
			name:         "complete fragment",
			body:         head,
			contentRange: fmt.Sprintf("bytes 0-%d/%d", len(head)-1, len(head)),
			wantStatus:   http.StatusOK,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originURL, err := url.Parse("https://media.example.test/live/period.xml")
			if err != nil {
				t.Fatal(err)
			}
			resp := &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: -1, // chunked 200: no Content-Length to compare up front
				Header: http.Header{
					"Content-Type":  {dashMediaType},
					"Content-Range": {tc.contentRange},
				},
				Body:    io.NopCloser(strings.NewReader(tc.body)),
				Request: &http.Request{URL: originURL},
			}
			sess := &Session{
				ID:          "dash-truncated",
				LocalURL:    "http://127.0.0.1:8080/proxy/dash-truncated/stream.mpd",
				OriginalURL: originURL.String(),
			}
			rec := httptest.NewRecorder()
			sess.serveDASHManifest(rec, resp, nil, false, true, false, nil)
			if rec.Code != tc.wantStatus {
				t.Fatalf("serveDASHManifest = HTTP %d (%q), want %d", rec.Code, rec.Body.String(), tc.wantStatus)
			}
			if tc.wantStatus == http.StatusBadGateway && rec.Body.Len() == 0 {
				t.Fatal("rejected truncated fragment with an empty error body")
			}
		})
	}
}
