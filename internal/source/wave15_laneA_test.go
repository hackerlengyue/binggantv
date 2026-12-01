package source

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestXtreamDirectSourceKeepsRestrictedPlaybackOnPortalHost(t *testing.T) {
	const lanPortal = "http://192.168.1.50:8080"
	for _, tc := range []struct {
		name, portal, direct string
		blocked              bool
	}{
		{"loopback", lanPortal, "http://127.0.0.1:9000/stream.ts", true},
		{"metadata", lanPortal, "http://169.254.169.254/latest/meta-data/", true},
		{"other LAN host", lanPortal, "http://192.168.1.51:8080/stream.ts", true},
		{"other local name", lanPortal, "http://edge.local/stream.ts", true},
		{"same LAN IP", lanPortal, "http://192.168.1.50:9000/stream.ts", false},
		{"public edge", lanPortal, "https://edge.example/stream.ts", false},
		{"public portal to LAN", "https://portal.example", "http://192.168.1.50/stream.ts", true},
		{"same normalized local name", "http://PANEL.LOCAL.:8080", "http://panel。local/stream.ts", false},
		{"same scoped link-local IP", "http://[fe80::1%25en0]:8080", "http://[fe80::1%25en1]/stream.ts", false},
		{"different scoped link-local IP", "http://[fe80::1%25en0]:8080", "http://[fe80::2%25en0]/stream.ts", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := &XtreamClient{Username: "user", Password: "pass"}
			body := fmt.Sprintf(`[{"stream_id":42,"name":"channel","direct_source":%q}]`, tc.direct)
			channels, _, err := x.decodeLiveStreams(strings.NewReader(body), tc.portal, "ts", nil, 0, 0)
			if err != nil || len(channels) != 1 {
				t.Fatalf("decodeLiveStreams returned %d channels and error %v", len(channels), err)
			}
			want := tc.direct
			if tc.blocked {
				want = tc.portal + "/live/user/pass/42.ts"
			}
			if got := channels[0].URL(); got != want {
				t.Errorf("channel URL = %q, want %q", got, want)
			}
		})
	}
}

type heldLANForm struct {
	io.Reader
	started chan<- struct{}
	resume  <-chan struct{}
}

func (b *heldLANForm) Read(p []byte) (int, error) {
	if b.started != nil {
		b.started <- struct{}{}
		b.started = nil
		<-b.resume
	}
	return b.Reader.Read(p)
}

func TestLANUploadBoundsConcurrentPreAuthForms(t *testing.T) {
	srv, err := StartLANUploadServer("127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	serveForm := func(body io.Reader, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/upload", body)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Upload-Token", token)
		w := httptest.NewRecorder()
		srv.server.Handler.ServeHTTP(w, req)
		return w
	}

	const form = "content=playlist"
	started := make(chan struct{}, maxConcurrentLANPreAuthForms)
	done := make(chan int, maxConcurrentLANPreAuthForms)
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	for range maxConcurrentLANPreAuthForms {
		req := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Body = io.NopCloser(&heldLANForm{Reader: req.Body, started: started, resume: resume})
		go func() {
			w := httptest.NewRecorder()
			srv.server.Handler.ServeHTTP(w, req)
			done <- w.Code
		}()
	}
	for range maxConcurrentLANPreAuthForms {
		select {
		case <-started:
		case code := <-done:
			t.Fatalf("upload finished with status %d before reading its form", code)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for upload handlers to start reading")
		}
	}

	excess := strings.NewReader(form)
	w := serveForm(excess, "")
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Connection") != "close" || excess.Len() != len(form) {
		t.Errorf("excess request status = %d, Connection = %q, unread bytes = %d", w.Code, w.Header().Get("Connection"), excess.Len())
	}
	if w := serveForm(strings.NewReader(form), srv.Token()); w.Code != http.StatusOK {
		t.Errorf("authenticated upload during saturation got status %d, want 200", w.Code)
	}

	release()
	for range maxConcurrentLANPreAuthForms {
		select {
		case code := <-done:
			if code != http.StatusForbidden {
				t.Errorf("unauthenticated upload got status %d, want 403", code)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for released upload handlers")
		}
	}
	body := strings.NewReader(form + "&token=" + url.QueryEscape(srv.Token()))
	if w := serveForm(body, ""); w.Code != http.StatusOK {
		t.Errorf("form-token upload after saturation got status %d, want 200", w.Code)
	}
}
