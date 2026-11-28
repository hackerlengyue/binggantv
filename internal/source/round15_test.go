package source

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRound15SameOriginProxyRejectsArbitraryUpstreamAndPreservesSameOriginCookies(t *testing.T) {
	var secretHits atomic.Int32
	var segCookie atomic.Value

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/secret":
			secretHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "TOP_SECRET")
		case "/start.m3u8":
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "same-origin-cookie", Path: "/"})
			http.Redirect(w, r, srv.URL+"/playlist.m3u8", http.StatusFound)
		case "/playlist.m3u8":
			if r.Header.Get("Cookie") == "" {
				http.Error(w, "missing cookie on playlist", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:1,\n/seg0.ts\n")
		case "/seg0.ts":
			segCookie.Store(r.Header.Get("Cookie"))
			_, _ = io.WriteString(w, "SEGMENT_OK")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	localURL, stopProxy, err := StartSameOriginHTTPProxyWithOptions(context.Background(), srv.URL+"/start.m3u8", SameOriginProxyOptions{
		UserAgent: "TestUA",
		Headers:   map[string]string{"Authorization": "Bearer secret"},
	})
	if err != nil {
		t.Fatalf("StartSameOriginHTTPProxyWithOptions: %v", err)
	}
	defer stopProxy()

	lu, _ := url.Parse(localURL)
	baseProxy := "http://" + lu.Host

	// 1. Caller-selected / forged targets must be rejected with 403 and never touch upstream.
	for _, forged := range []string{
		baseProxy + "/p/forged.ts",
		baseProxy + "/p.ts?u=aHR0cDovL2V4YW1wbGUuY29t",
		baseProxy + "/secret",
	} {
		resp, err := http.Get(forged)
		if err != nil {
			t.Fatalf("GET %s: %v", forged, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for forged target %s, got %d", forged, resp.StatusCode)
		}
	}
	if secretHits.Load() != 0 {
		t.Fatalf("expected 0 hits on /secret, got %d", secretHits.Load())
	}

	// 2. Legitimate playlist fetch stores same-origin session cookie and rewrites /seg0.ts to an opaque token.
	resp, err := http.Get(localURL)
	if err != nil {
		t.Fatalf("GET localURL: %v", err)
	}
	plBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for playlist, got %d: %s", resp.StatusCode, string(plBytes))
	}
	var segPath string
	for _, line := range strings.Split(string(plBytes), "\n") {
		if strings.HasPrefix(line, "/p/") {
			segPath = strings.TrimSpace(line)
			break
		}
	}
	if segPath == "" {
		t.Fatalf("expected opaque /p/<tok> segment path in playlist:\n%s", string(plBytes))
	}
	segResp, err := http.Get(baseProxy + segPath)
	if err != nil {
		t.Fatalf("GET rewritten segment: %v", err)
	}
	segBody, _ := io.ReadAll(segResp.Body)
	_ = segResp.Body.Close()
	if segResp.StatusCode != http.StatusOK || string(segBody) != "SEGMENT_OK" {
		t.Fatalf("unexpected segment response: %d %q", segResp.StatusCode, string(segBody))
	}
	if got, _ := segCookie.Load().(string); !strings.Contains(got, "sid=same-origin-cookie") {
		t.Fatalf("expected same-origin session cookie on segment request, got %q", got)
	}
}

func TestRound15SameOriginProxyHonorsDisableSystemProxy(t *testing.T) {
	var proxyHits, originHits atomic.Int32
	canaryProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		http.Error(w, "canary proxy should not be called", http.StatusTeapot)
	}))
	defer canaryProxy.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		_, _ = io.WriteString(w, "DIRECT_OK")
	}))
	defer origin.Close()

	t.Setenv("HTTP_PROXY", canaryProxy.URL)
	t.Setenv("http_proxy", canaryProxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	localURL, stopProxy, err := StartSameOriginHTTPProxyWithOptions(context.Background(), origin.URL+"/live.ts", SameOriginProxyOptions{
		Headers:            map[string]string{"Authorization": "Bearer secret"},
		DisableSystemProxy: true,
	})
	if err != nil {
		t.Fatalf("StartSameOriginHTTPProxyWithOptions: %v", err)
	}
	defer stopProxy()

	resp, err := http.Get(localURL)
	if err != nil {
		t.Fatalf("GET localURL: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "DIRECT_OK" {
		t.Fatalf("expected direct response when DisableSystemProxy=true, got %d %q", resp.StatusCode, string(body))
	}
	if proxyHits.Load() != 0 || originHits.Load() != 1 {
		t.Fatalf("expected proxyHits=0 originHits=1, got proxy=%d origin=%d", proxyHits.Load(), originHits.Load())
	}
}

func TestRound15StalkerCreateLinkRejectsLocalPaths(t *testing.T) {
	for _, badCmd := range []string{"/etc/passwd", "file:///etc/passwd", "ffmpeg /tmp/secret.mp4", "concat:/etc/passwd"} {
		t.Run(badCmd, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, `{"js":{"cmd":"`+badCmd+`"}}`)
			}))
			defer srv.Close()

			sc := &StalkerClient{
				PortalURL: srv.URL + "/portal.php",
				MAC:       "00:1A:79:11:22:33",
				Client:    srv.Client(),
			}
			sc.SeedSession(srv.URL+"/portal.php", "tok-1")
			if got, err := sc.CreateLink(context.Background(), "ffrt http://portal/ch1"); err == nil {
				t.Fatalf("expected CreateLink to reject non-network target %q, got %q", badCmd, got)
			}
		})
	}
}

func TestRound15LANUploadRequiresSessionToken(t *testing.T) {
	var uploads atomic.Int32
	srv, err := StartLANUploadServer("127.0.0.1:0", func(title string, raw []byte) error {
		uploads.Add(1)
		return nil
	})
	if err != nil {
		t.Fatalf("StartLANUploadServer: %v", err)
	}
	defer srv.Close()

	base := "http://" + srv.listener.Addr().String()

	// Unauthenticated GET / must be rejected.
	getResp, err := http.Get(base + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for unauthenticated GET /, got %d", getResp.StatusCode)
	}

	// Unauthenticated POST /upload must be rejected and never call onUpload.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("title", "恶意源")
	_ = mw.WriteField("content", "#EXTM3U\n#EXTINF:-1,Bad\nhttp://evil.example/1.m3u8\n")
	_ = mw.Close()

	postResp, err := http.Post(base+"/upload", mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatalf("POST /upload without token: %v", err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for unauthenticated POST /upload, got %d", postResp.StatusCode)
	}
	if uploads.Load() != 0 {
		t.Fatalf("expected 0 uploads for unauthenticated POST, got %d", uploads.Load())
	}

	// Authenticated POST /upload using form-field token succeeds.
	var okBody bytes.Buffer
	mw2 := multipart.NewWriter(&okBody)
	_ = mw2.WriteField("token", srv.Token())
	_ = mw2.WriteField("title", "授权源")
	_ = mw2.WriteField("content", "#EXTM3U\n#EXTINF:-1,Good\nhttp://good.example/1.m3u8\n")
	_ = mw2.Close()

	okResp, err := http.Post(base+"/upload", mw2.FormDataContentType(), &okBody)
	if err != nil {
		t.Fatalf("POST /upload with token: %v", err)
	}
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK || uploads.Load() != 1 {
		t.Fatalf("expected 200 and 1 upload with valid token, got status=%d uploads=%d", okResp.StatusCode, uploads.Load())
	}
}
