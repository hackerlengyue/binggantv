package store

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"binggantv/internal/model"
)

// webDAVRoundTripFunc adapts a function into an http.RoundTripper for responses that
// must not allocate a real oversized body.
type webDAVRoundTripFunc func(*http.Request) (*http.Response, error)

func (f webDAVRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func webDAVTestConfig(serverURL string) WebDAVConfig {
	return WebDAVConfig{
		EndpointURL: serverURL + "/dav/",
		Username:    "alice",
		Password:    "s3cret-dav-pw",
		RemotePath:  DefaultWebDAVRemotePath,
	}
}

func requireWebDAVBasicAuth(t *testing.T, r *http.Request, wantUser, wantPass string) {
	t.Helper()
	user, pass, ok := r.BasicAuth()
	if !ok || user != wantUser || pass != wantPass {
		t.Fatalf("Basic auth = (%q, %q, %t), want (%q, %q)", user, pass, ok, wantUser, wantPass)
	}
}

func TestWebDAVTestConnectionMethodsAndFallback(t *testing.T) {
	t.Run("options 200", func(t *testing.T) {
		var gotMethod, gotPath string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod, gotPath = r.Method, r.URL.Path
			requireWebDAVBasicAuth(t, r, "alice", "s3cret-dav-pw")
			w.WriteHeader(http.StatusOK)
		}))
		defer ts.Close()
		if err := TestWebDAVConnection(context.Background(), ts.Client(), webDAVTestConfig(ts.URL)); err != nil {
			t.Fatalf("TestWebDAVConnection: %v", err)
		}
		if gotMethod != http.MethodOptions || gotPath != "/dav/" {
			t.Fatalf("probe = %s %s, want OPTIONS /dav/", gotMethod, gotPath)
		}
	})

	t.Run("options 207", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusMultiStatus)
		}))
		defer ts.Close()
		if err := TestWebDAVConnection(context.Background(), ts.Client(), webDAVTestConfig(ts.URL)); err != nil {
			t.Fatalf("TestWebDAVConnection: %v", err)
		}
	})

	t.Run("propfind fallback", func(t *testing.T) {
		var methods []string
		var depth string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			methods = append(methods, r.Method)
			requireWebDAVBasicAuth(t, r, "alice", "s3cret-dav-pw")
			if r.Method == "PROPFIND" {
				depth = r.Header.Get("Depth")
				w.WriteHeader(http.StatusMultiStatus)
				return
			}
			w.WriteHeader(http.StatusMethodNotAllowed)
		}))
		defer ts.Close()
		if err := TestWebDAVConnection(context.Background(), ts.Client(), webDAVTestConfig(ts.URL)); err != nil {
			t.Fatalf("TestWebDAVConnection: %v", err)
		}
		want := []string{http.MethodOptions, "PROPFIND"}
		if len(methods) != 2 || methods[0] != want[0] || methods[1] != want[1] || depth != "0" {
			t.Fatalf("methods=%v depth=%q, want %v Depth 0", methods, depth, want)
		}
	})

	for _, tc := range []struct {
		name   string
		status int
		want   error
	}{
		{"unauthorized", http.StatusUnauthorized, ErrWebDAVUnauthorized},
		{"forbidden", http.StatusForbidden, ErrWebDAVForbidden},
		{"not found", http.StatusNotFound, ErrWebDAVNotFound},
		{"server error", http.StatusInternalServerError, ErrWebDAVRequestFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
			}))
			defer ts.Close()
			err := TestWebDAVConnection(context.Background(), ts.Client(), webDAVTestConfig(ts.URL))
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want errors.Is %v", err, tc.want)
			}
		})
	}

	t.Run("network error", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		serverURL := ts.URL
		ts.Close()
		err := TestWebDAVConnection(context.Background(), nil, webDAVTestConfig(serverURL))
		if !errors.Is(err, ErrWebDAVNetwork) {
			t.Fatalf("error = %v, want ErrWebDAVNetwork", err)
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer ts.Close()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := TestWebDAVConnection(ctx, ts.Client(), webDAVTestConfig(ts.URL))
		if !errors.Is(err, ErrWebDAVNetwork) {
			t.Fatalf("error = %v, want ErrWebDAVNetwork", err)
		}
	})
}

func TestWebDAVUploadBackup(t *testing.T) {
	payload := []byte(`{"version":2,"configs":[]}`)

	t.Run("put success", func(t *testing.T) {
		var gotMethod, gotPath, gotType string
		var gotBody []byte
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod, gotPath, gotType = r.Method, r.URL.Path, r.Header.Get("Content-Type")
			gotBody, _ = io.ReadAll(r.Body)
			requireWebDAVBasicAuth(t, r, "alice", "s3cret-dav-pw")
			w.WriteHeader(http.StatusCreated)
		}))
		defer ts.Close()
		if err := UploadWebDAVBackup(context.Background(), ts.Client(), webDAVTestConfig(ts.URL), payload); err != nil {
			t.Fatalf("UploadWebDAVBackup: %v", err)
		}
		if gotMethod != http.MethodPut || gotPath != "/dav/binggantv-backup.json" {
			t.Fatalf("request = %s %s", gotMethod, gotPath)
		}
		if gotType != "application/json; charset=utf-8" {
			t.Fatalf("Content-Type = %q", gotType)
		}
		if !bytes.Equal(gotBody, payload) {
			t.Fatalf("body = %q, want %q", gotBody, payload)
		}
	})

	for _, status := range []int{http.StatusOK, http.StatusNoContent} {
		t.Run("accepts "+strconv.Itoa(status), func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
			}))
			defer ts.Close()
			if err := UploadWebDAVBackup(context.Background(), ts.Client(), webDAVTestConfig(ts.URL), payload); err != nil {
				t.Fatalf("UploadWebDAVBackup(%d): %v", status, err)
			}
		})
	}

	t.Run("mkcol parent on conflict", func(t *testing.T) {
		var mu sync.Mutex
		var calls []string
		putCount := 0
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls = append(calls, r.Method+" "+r.URL.Path)
			if r.Method == http.MethodPut {
				putCount++
			}
			count := putCount
			mu.Unlock()
			switch {
			case r.Method == http.MethodPut && count == 1:
				w.WriteHeader(http.StatusConflict)
			case r.Method == "MKCOL":
				w.WriteHeader(http.StatusCreated)
			case r.Method == http.MethodPut:
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
		}))
		defer ts.Close()
		cfg := webDAVTestConfig(ts.URL)
		cfg.RemotePath = "nested/binggantv-backup.json"
		if err := UploadWebDAVBackup(context.Background(), ts.Client(), cfg, payload); err != nil {
			t.Fatalf("UploadWebDAVBackup: %v", err)
		}
		mu.Lock()
		got := strings.Join(calls, ",")
		mu.Unlock()
		want := "PUT /dav/nested/binggantv-backup.json,MKCOL /dav/nested/,PUT /dav/nested/binggantv-backup.json"
		if got != want {
			t.Fatalf("calls = %s, want %s", got, want)
		}
	})

	t.Run("conflict without creatable parent", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusConflict)
		}))
		defer ts.Close()
		err := UploadWebDAVBackup(context.Background(), ts.Client(), webDAVTestConfig(ts.URL), payload)
		if !errors.Is(err, ErrWebDAVRequestFailed) {
			t.Fatalf("error = %v, want ErrWebDAVRequestFailed", err)
		}
	})

	t.Run("unauthorized", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer ts.Close()
		err := UploadWebDAVBackup(context.Background(), ts.Client(), webDAVTestConfig(ts.URL), payload)
		if !errors.Is(err, ErrWebDAVUnauthorized) {
			t.Fatalf("error = %v, want ErrWebDAVUnauthorized", err)
		}
	})
}

func TestWebDAVDownloadBackup(t *testing.T) {
	payload := []byte("{\n  \"version\": 2\n}\n")

	t.Run("get success", func(t *testing.T) {
		var gotMethod, gotPath, gotAccept string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod, gotPath, gotAccept = r.Method, r.URL.Path, r.Header.Get("Accept")
			requireWebDAVBasicAuth(t, r, "alice", "s3cret-dav-pw")
			_, _ = w.Write(payload)
		}))
		defer ts.Close()
		got, err := DownloadWebDAVBackup(context.Background(), ts.Client(), webDAVTestConfig(ts.URL))
		if err != nil {
			t.Fatalf("DownloadWebDAVBackup: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("downloaded %q, want %q", got, payload)
		}
		if gotMethod != http.MethodGet || gotPath != "/dav/binggantv-backup.json" || gotAccept != "application/json" {
			t.Fatalf("request = %s %s accept=%q", gotMethod, gotPath, gotAccept)
		}
	})

	t.Run("not found", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer ts.Close()
		_, err := DownloadWebDAVBackup(context.Background(), ts.Client(), webDAVTestConfig(ts.URL))
		if !errors.Is(err, ErrWebDAVNotFound) {
			t.Fatalf("error = %v, want ErrWebDAVNotFound", err)
		}
	})

	t.Run("declared content length over cap", func(t *testing.T) {
		client := &http.Client{Transport: webDAVRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				Header:        make(http.Header),
				Body:          io.NopCloser(strings.NewReader("{}")),
				ContentLength: MaxBackupBytes + 1,
				Request:       r,
			}, nil
		})}
		_, err := DownloadWebDAVBackup(context.Background(), client, WebDAVConfig{
			EndpointURL: "https://dav.example.test/dav/",
			RemotePath:  DefaultWebDAVRemotePath,
		})
		if !errors.Is(err, ErrWebDAVTooLarge) {
			t.Fatalf("error = %v, want ErrWebDAVTooLarge", err)
		}
	})

	t.Run("streamed body over cap", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("0123456789"))
		}))
		defer ts.Close()
		cfg := webDAVTestConfig(ts.URL)
		_, err := downloadWebDAVBackup(context.Background(), ts.Client(), cfg, 4)
		if !errors.Is(err, ErrWebDAVTooLarge) {
			t.Fatalf("error = %v, want ErrWebDAVTooLarge", err)
		}
	})
}

func TestWebDAVRedirectStripsAuthorization(t *testing.T) {
	var targetAuth string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	var originAuth string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originAuth = r.Header.Get("Authorization")
		http.Redirect(w, r, target.URL+"/dav/", http.StatusFound)
	}))
	defer origin.Close()

	if err := TestWebDAVConnection(context.Background(), origin.Client(), webDAVTestConfig(origin.URL)); err != nil {
		t.Fatalf("TestWebDAVConnection: %v", err)
	}
	if originAuth == "" {
		t.Fatal("initial same-origin request lost Basic auth")
	}
	if targetAuth != "" {
		t.Fatalf("cross-origin redirect forwarded Authorization: %q", targetAuth)
	}
}

func TestWebDAVSameOriginRedirectKeepsAuthorization(t *testing.T) {
	var redirectedAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dav/" {
			http.Redirect(w, r, "/moved/", http.StatusFound)
			return
		}
		redirectedAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	if err := TestWebDAVConnection(context.Background(), ts.Client(), webDAVTestConfig(ts.URL)); err != nil {
		t.Fatalf("TestWebDAVConnection: %v", err)
	}
	if redirectedAuth == "" {
		t.Fatal("same-origin redirect dropped Basic auth")
	}
}

func TestWebDAVConfigValidation(t *testing.T) {
	validEndpoints := []string{
		"https://dav.jianguoyun.com/dav/CookieTV/",
		"http://192.168.1.20:5005/dav/",
		"http://127.0.0.1:8080",
		"http://localhost:8080/dav",
		"https://nas.example.test",
	}
	for _, raw := range validEndpoints {
		if _, err := parseWebDAVEndpoint(raw); err != nil {
			t.Errorf("parseWebDAVEndpoint(%q): %v", raw, err)
		}
	}

	invalidEndpoints := []struct {
		raw  string
		want error
	}{
		{"", ErrWebDAVInvalidConfig},
		{"   ", ErrWebDAVInvalidConfig},
		{"dav.example.test/dav", ErrWebDAVInvalidConfig},
		{"ftp://dav.example.test/dav", ErrWebDAVInvalidConfig},
		{"javascript:alert(1)", ErrWebDAVInvalidConfig},
		{"https://user:pass@dav.example.test/dav", ErrWebDAVInvalidConfig},
		{"https://dav.example.test/a\\b", ErrWebDAVInvalidConfig},
		{"https://dav.example.test/dav?token=1", ErrWebDAVInvalidConfig},
		{"https://dav.example.test/dav#frag", ErrWebDAVInvalidConfig},
		{"https://dav.example.test/dav/../etc", ErrWebDAVInvalidConfig},
		{"https://dav.example.test:99999/dav", ErrWebDAVInvalidConfig},
		{"https://dav.example.test:/dav", ErrWebDAVInvalidConfig},
		{"https://dav.example.test/dav\n", ErrWebDAVInvalidConfig},
	}
	for _, tc := range invalidEndpoints {
		_, err := parseWebDAVEndpoint(tc.raw)
		if !errors.Is(err, tc.want) {
			t.Errorf("parseWebDAVEndpoint(%q) error = %v, want ErrWebDAVInvalidConfig", tc.raw, err)
		}
	}

	remoteCases := []struct {
		raw     string
		want    string
		wantErr bool
	}{
		{"", DefaultWebDAVRemotePath, false},
		{"   ", DefaultWebDAVRemotePath, false},
		{"/backup.json", "backup.json", false},
		{"sub/backup.json", "sub/backup.json", false},
		{"binggantv-backup.json", "binggantv-backup.json", false},
		{"../backup.json", "", true},
		{"a/../../b.json", "", true},
		{"a\\b.json", "", true},
		{"a\x00b.json", "", true},
		{"a//b.json", "", true},
		{"a/./b.json", "", true},
		{"/", "", true},
		{"a?b.json", "", true},
		{"a#b.json", "", true},
	}
	for _, tc := range remoteCases {
		got, err := normalizeWebDAVRemotePath(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Errorf("normalizeWebDAVRemotePath(%q) = %q, want error", tc.raw, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("normalizeWebDAVRemotePath(%q) = (%q, %v), want %q", tc.raw, got, err, tc.want)
		}
	}

	for _, tc := range []struct {
		user, pass string
		wantErr    bool
	}{
		{"alice", "secret", false},
		{"", "secret", false},
		{"alice:admin", "secret", true},
		{"ali\nce", "secret", true},
		{"alice", "sec\x00ret", true},
	} {
		err := validateWebDAVCredentials(tc.user, tc.pass)
		if (err != nil) != tc.wantErr {
			t.Errorf("validateWebDAVCredentials(%q, %q) error = %v, wantErr %t", tc.user, tc.pass, err, tc.wantErr)
		}
	}
}

func TestWebDAVErrorsNeverLeakCredentials(t *testing.T) {
	const user = "webdav-user"
	const pass = "Sup3r-Secret-Passw0rd"
	encoded := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
	cfg := WebDAVConfig{
		EndpointURL: "https://dav.example.test/dav/",
		Username:    user,
		Password:    pass,
		RemotePath:  DefaultWebDAVRemotePath,
	}
	assertScrubbed := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("expected an error")
		}
		msg := err.Error()
		for _, secret := range []string{pass, encoded, "Basic " + encoded, "Authorization"} {
			if strings.Contains(msg, secret) {
				t.Fatalf("error leaked %q: %s", secret, msg)
			}
		}
	}

	t.Run("basic auth failure", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "password "+pass+" rejected")
		}))
		defer ts.Close()
		local := cfg
		local.EndpointURL = ts.URL + "/dav/"
		assertScrubbed(t, TestWebDAVConnection(context.Background(), ts.Client(), local))
	})

	t.Run("transport failure", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		serverURL := ts.URL
		ts.Close()
		local := cfg
		local.EndpointURL = serverURL + "/dav/"
		assertScrubbed(t, TestWebDAVConnection(context.Background(), nil, local))
	})

	t.Run("embedded endpoint credentials", func(t *testing.T) {
		_, err := parseWebDAVEndpoint("https://user:" + pass + "@dav.example.test/dav/")
		assertScrubbed(t, err)
	})

	t.Run("server error body", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, pass)
		}))
		defer ts.Close()
		local := cfg
		local.EndpointURL = ts.URL + "/dav/"
		_, err := DownloadWebDAVBackup(context.Background(), ts.Client(), local)
		assertScrubbed(t, err)
	})
}

func TestWebDAVClientTimeoutIsBounded(t *testing.T) {
	if got := webDAVHTTPClient(nil).Timeout; got != DefaultWebDAVTimeout {
		t.Fatalf("nil base timeout = %v, want %v", got, DefaultWebDAVTimeout)
	}
	if got := webDAVHTTPClient(&http.Client{Timeout: 5 * time.Second}).Timeout; got != 5*time.Second {
		t.Fatalf("short base timeout = %v, want 5s preserved", got)
	}
	if got := webDAVHTTPClient(&http.Client{Timeout: time.Hour}).Timeout; got != DefaultWebDAVTimeout {
		t.Fatalf("long base timeout = %v, want clamp to %v", got, DefaultWebDAVTimeout)
	}
	base := &http.Client{}
	_ = webDAVHTTPClient(base)
	if base.Timeout != 0 {
		t.Fatalf("webDAVHTTPClient mutated the caller's client: timeout=%v", base.Timeout)
	}
}

func TestWebDAVBackupUploadDownloadImportMerge(t *testing.T) {
	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	cfgRecord := &model.Config{
		ID:    "webdav-cloud",
		Title: "Cloud Config",
		Type:  model.ConfigTypeBlank,
		Channels: []model.Channel{
			{model.KeyName: "News", model.KeyURL: "https://example.test/news"},
			{model.KeyName: "Sports", model.KeyURL: "https://example.test/sports"},
		},
	}
	if err := src.SaveConfig(cfgRecord); err != nil {
		t.Fatal(err)
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var stored []byte
	var storedPath string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			mu.Lock()
			storedPath = r.URL.Path
			stored, _ = io.ReadAll(r.Body)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			mu.Lock()
			data := append([]byte(nil), stored...)
			mu.Unlock()
			_, _ = w.Write(data)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer ts.Close()

	cfg := WebDAVConfig{
		EndpointURL: ts.URL + "/dav/",
		Username:    "alice",
		Password:    "s3cret-dav-pw",
		// Empty RemotePath must fall back to the documented default.
	}
	if err := UploadWebDAVBackup(context.Background(), ts.Client(), cfg, raw); err != nil {
		t.Fatalf("UploadWebDAVBackup: %v", err)
	}
	if storedPath != "/dav/"+DefaultWebDAVRemotePath {
		t.Fatalf("uploaded to %q, want /dav/%s", storedPath, DefaultWebDAVRemotePath)
	}
	downloaded, err := DownloadWebDAVBackup(context.Background(), ts.Client(), cfg)
	if err != nil {
		t.Fatalf("DownloadWebDAVBackup: %v", err)
	}
	if !bytes.Equal(downloaded, raw) {
		t.Fatalf("downloaded backup differs from the exported payload")
	}

	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if err := dst.SaveConfig(&model.Config{ID: "local-only", Title: "Local", Type: model.ConfigTypeBlank}); err != nil {
		t.Fatal(err)
	}
	summary, err := dst.ImportBackup(downloaded, BackupRestoreMerge)
	if err != nil {
		t.Fatalf("ImportBackup(merge): %v", err)
	}
	if summary.Configs != 1 {
		t.Fatalf("restored %d configs, want 1", summary.Configs)
	}
	for _, id := range []string{"webdav-cloud", "local-only"} {
		if got, err := dst.GetConfig(id); err != nil || got == nil {
			t.Fatalf("config %q after merge = %+v, err=%v", id, got, err)
		}
	}
	got, err := dst.GetConfig("webdav-cloud")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Channels) != 2 || got.Channels[0][model.KeyName] != "News" {
		t.Fatalf("restored channels = %+v", got.Channels)
	}
	if !strings.Contains(string(downloaded), `"version"`) {
		t.Fatalf("downloaded payload is not backup JSON: %s", downloaded)
	}
}
