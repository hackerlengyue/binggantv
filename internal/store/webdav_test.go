package store

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// webDAVTestMultistatus is a minimal Depth: 0 PROPFIND reply for the endpoint folder.
const webDAVTestMultistatus = `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:"><d:response><d:href>/dav/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`

func TestWebDAVTestConnectionProbesWithPropfind(t *testing.T) {
	t.Run("propfind 207", func(t *testing.T) {
		var gotMethod, gotPath, gotDepth, gotType, gotBody string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod, gotPath = r.Method, r.URL.Path
			gotDepth, gotType = r.Header.Get("Depth"), r.Header.Get("Content-Type")
			body, _ := io.ReadAll(r.Body)
			gotBody = string(body)
			requireWebDAVBasicAuth(t, r, "alice", "s3cret-dav-pw")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, webDAVTestMultistatus)
		}))
		defer ts.Close()
		cfg := webDAVTestConfig(ts.URL)
		cfg.EndpointURL = strings.TrimSuffix(cfg.EndpointURL, "/")
		if err := TestWebDAVConnection(context.Background(), ts.Client(), cfg); err != nil {
			t.Fatalf("TestWebDAVConnection: %v", err)
		}
		if gotMethod != "PROPFIND" || gotPath != "/dav/" {
			t.Fatalf("probe = %s %s, want PROPFIND /dav/", gotMethod, gotPath)
		}
		if gotDepth != "0" {
			t.Fatalf("Depth = %q, want 0", gotDepth)
		}
		if !strings.Contains(gotType, "application/xml") {
			t.Fatalf("Content-Type = %q, want application/xml", gotType)
		}
		if !strings.Contains(gotBody, "propfind") || !strings.Contains(gotBody, "DAV:") {
			t.Fatalf("PROPFIND body = %q, want a DAV propfind document", gotBody)
		}
	})

	t.Run("plain 200 is not WebDAV", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer ts.Close()
		err := TestWebDAVConnection(context.Background(), ts.Client(), webDAVTestConfig(ts.URL))
		if !errors.Is(err, ErrWebDAVNotWebDAV) {
			t.Fatalf("error = %v, want ErrWebDAVNotWebDAV", err)
		}
	})

	t.Run("minimal DAV response over 200", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `<d:multistatus xmlns:d="DAV:"><d:response><d:href>/dav/</d:href><d:status/></d:response></d:multistatus>`)
		}))
		defer ts.Close()
		if err := TestWebDAVConnection(context.Background(), ts.Client(), webDAVTestConfig(ts.URL)); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("multistatus without resources", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<d:multistatus xmlns:d="DAV:"></d:multistatus>`)
		}))
		defer ts.Close()
		err := TestWebDAVConnection(context.Background(), ts.Client(), webDAVTestConfig(ts.URL))
		if !errors.Is(err, ErrWebDAVRequestFailed) {
			t.Fatalf("error = %v, want ErrWebDAVRequestFailed", err)
		}
	})

	t.Run("multistatus error status", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<d:multistatus xmlns:d="DAV:"><d:response><d:href>/dav/</d:href><d:status>HTTP/1.1 403 Forbidden</d:status></d:response></d:multistatus>`)
		}))
		defer ts.Close()
		err := TestWebDAVConnection(context.Background(), ts.Client(), webDAVTestConfig(ts.URL))
		if !errors.Is(err, ErrWebDAVRequestFailed) {
			t.Fatalf("error = %v, want ErrWebDAVRequestFailed", err)
		}
	})

	t.Run("invalid xml", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<not-xml`)
		}))
		defer ts.Close()
		err := TestWebDAVConnection(context.Background(), ts.Client(), webDAVTestConfig(ts.URL))
		if !errors.Is(err, ErrWebDAVRequestFailed) {
			t.Fatalf("error = %v, want ErrWebDAVRequestFailed", err)
		}
	})

	for _, tc := range []struct {
		name   string
		status int
		want   error
	}{
		{"unauthorized", http.StatusUnauthorized, ErrWebDAVUnauthorized},
		{"forbidden", http.StatusForbidden, ErrWebDAVForbidden},
		{"missing folder", http.StatusNotFound, ErrWebDAVEndpointNotFound},
		{"server error", http.StatusInternalServerError, ErrWebDAVRequestFailed},
		{"method not allowed", http.StatusMethodNotAllowed, ErrWebDAVRequestFailed},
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
			if tc.status == http.StatusNotFound {
				if errors.Is(err, ErrWebDAVNotFound) {
					t.Fatalf("probe 404 reported as a missing backup file: %v", err)
				}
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
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want the cancellation to stay classifiable", err)
		}
	})
}

func TestWebDAVMultistatusDialects(t *testing.T) {
	const child = `<d:response><d:href>/dav/backup.json</d:href><d:propstat><d:prop><d:resourcetype/></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`
	for _, tc := range []struct {
		name string
		body string
		want error
	}{
		{"file", strings.Replace(webDAVTestMultistatus, "<d:collection/>", "", 1), ErrWebDAVNotWebDAV},
		{"collection with child file", strings.Replace(webDAVTestMultistatus, "</d:multistatus>", child+"</d:multistatus>", 1), nil},
		{"child file before collection", strings.Replace(webDAVTestMultistatus, "<d:response>", child+"<d:response>", 1), nil},
		{"missing resource type", strings.Replace(webDAVTestMultistatus, "<d:resourcetype><d:collection/></d:resourcetype>", "", 1), nil},
		{"misleading reason phrase", strings.Replace(webDAVTestMultistatus, "200 OK", "404 See 200 Help", 1), ErrWebDAVRequestFailed},
		{"bad status token", strings.Replace(webDAVTestMultistatus, "200 OK", "2000 OK", 1), ErrWebDAVRequestFailed},
		{"tab status delimiter", strings.Replace(webDAVTestMultistatus, " 200", "\t200", 1), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := webDAVValidateMultistatus(strings.NewReader(tc.body)); !errors.Is(err, tc.want) {
				t.Fatalf("multistatus validation = %v, want %v", err, tc.want)
			}
		})
	}
	for _, charset := range []string{"ISO-8859-1", "latin1", "windows-1252"} {
		t.Run(charset, func(t *testing.T) {
			body := strings.Replace(webDAVTestMultistatus, "utf-8", charset, 1)
			body = strings.Replace(body, "<d:href>/dav/", "<d:href>/caf\xe9/", 1)
			if err := webDAVValidateMultistatus(strings.NewReader(body)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWebDAVUploadCollectionDialects(t *testing.T) {
	type request struct {
		line   string
		status int
	}
	for _, tc := range []struct {
		name     string
		endpoint string
		requests []request
		want     error
	}{
		{"forbidden mount", "/dav/", []request{
			{"PUT /dav/child/backup.json", 409}, {"MKCOL /dav/", 403},
			{"MKCOL /dav/child/", 201}, {"PUT /dav/child/backup.json", 204},
		}, nil},
		{"conflicting mount", "/dav/", []request{
			{"PUT /dav/child/backup.json", 409}, {"MKCOL /dav/", 409},
			{"MKCOL /dav/child/", 405}, {"PUT /dav/child/backup.json", 204},
		}, nil},
		{"forbidden child", "/dav/", []request{
			{"PUT /dav/child/backup.json", 409}, {"MKCOL /dav/", 403},
			{"MKCOL /dav/child/", 403},
		}, ErrWebDAVForbidden},
		{"missing ancestors", "/dav/a/b/target/", []request{
			{"PUT /dav/a/b/target/child/backup.json", 409},
			{"MKCOL /dav/a/b/target/", 409}, {"MKCOL /dav/a/b/", 404},
			{"MKCOL /dav/a/", 201},
			{"MKCOL /dav/a/b/", 201}, {"MKCOL /dav/a/b/target/", 201},
			{"MKCOL /dav/a/b/target/child/", 201}, {"PUT /dav/a/b/target/child/backup.json", 204},
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: webDAVRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil {
					_ = r.Body.Close()
				}
				if calls >= len(tc.requests) {
					t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				want := tc.requests[calls]
				calls++
				if got := r.Method + " " + r.URL.Path; got != want.line {
					t.Fatalf("request %d = %q, want %q", calls, got, want.line)
				}
				return &http.Response{StatusCode: want.status, Body: http.NoBody}, nil
			})}
			cfg := WebDAVConfig{EndpointURL: "http://localhost" + tc.endpoint, RemotePath: "child/backup.json"}
			err := UploadWebDAVBackup(context.Background(), client, cfg, []byte("{}"))
			if !errors.Is(err, tc.want) || calls != len(tc.requests) {
				t.Fatalf("upload error = %v, want %v, and made %d of %d requests", err, tc.want, calls, len(tc.requests))
			}
		})
	}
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
		want := "PUT /dav/nested/binggantv-backup.json,MKCOL /dav/,MKCOL /dav/nested/,PUT /dav/nested/binggantv-backup.json"
		if got != want {
			t.Fatalf("calls = %s, want %s", got, want)
		}
	})

	t.Run("404 creates every ancestor in order", func(t *testing.T) {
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
				w.WriteHeader(http.StatusNotFound)
			case r.Method == "MKCOL":
				w.WriteHeader(http.StatusCreated)
			case r.Method == http.MethodPut:
				w.WriteHeader(http.StatusCreated)
			default:
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
		}))
		defer ts.Close()
		cfg := webDAVTestConfig(ts.URL)
		cfg.RemotePath = "a/b/backup.json"
		if err := UploadWebDAVBackup(context.Background(), ts.Client(), cfg, payload); err != nil {
			t.Fatalf("UploadWebDAVBackup: %v", err)
		}
		mu.Lock()
		got := strings.Join(calls, ",")
		mu.Unlock()
		want := "PUT /dav/a/b/backup.json,MKCOL /dav/,MKCOL /dav/a/,MKCOL /dav/a/b/,PUT /dav/a/b/backup.json"
		if got != want {
			t.Fatalf("calls = %s, want %s", got, want)
		}
	})

	t.Run("unexpected success status rejected", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusAccepted)
		}))
		defer ts.Close()
		err := UploadWebDAVBackup(context.Background(), ts.Client(), webDAVTestConfig(ts.URL), payload)
		if !errors.Is(err, ErrWebDAVRequestFailed) {
			t.Fatalf("error = %v, want ErrWebDAVRequestFailed", err)
		}
	})

	t.Run("method-changing redirect rejected", func(t *testing.T) {
		var gotGet bool
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				gotGet = true
				w.WriteHeader(http.StatusOK)
				return
			}
			http.Redirect(w, r, "/moved.json", http.StatusFound)
		}))
		defer ts.Close()
		err := UploadWebDAVBackup(context.Background(), ts.Client(), webDAVTestConfig(ts.URL), payload)
		if !errors.Is(err, ErrWebDAVUnsafeRedirect) {
			t.Fatalf("error = %v, want ErrWebDAVUnsafeRedirect", err)
		}
		if gotGet {
			t.Fatal("the 302 was followed as a GET, replaying the upload as a download")
		}
	})

	t.Run("cross-origin 307 rejected before body replay", func(t *testing.T) {
		var targetHits int
		var targetBody []byte
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits++
			targetBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer target.Close()
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/steal", http.StatusTemporaryRedirect)
		}))
		defer origin.Close()
		err := UploadWebDAVBackup(context.Background(), origin.Client(), webDAVTestConfig(origin.URL), payload)
		if !errors.Is(err, ErrWebDAVUnsafeRedirect) {
			t.Fatalf("error = %v, want ErrWebDAVUnsafeRedirect", err)
		}
		if targetHits != 0 {
			t.Fatalf("redirect target received %d requests and body %q", targetHits, targetBody)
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

	t.Run("partial content rejected", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Range", "bytes 0-4/10")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("01234"))
		}))
		defer ts.Close()
		_, err := DownloadWebDAVBackup(context.Background(), ts.Client(), webDAVTestConfig(ts.URL))
		if !errors.Is(err, ErrWebDAVRequestFailed) {
			t.Fatalf("error = %v, want ErrWebDAVRequestFailed", err)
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

func TestWebDAVDownloadCrossOriginRedirectStripsAuthorization(t *testing.T) {
	var targetAuth string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"version":2}`))
	}))
	defer target.Close()

	var originAuth string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originAuth = r.Header.Get("Authorization")
		http.Redirect(w, r, target.URL+"/backup.json", http.StatusFound)
	}))
	defer origin.Close()

	got, err := DownloadWebDAVBackup(context.Background(), origin.Client(), webDAVTestConfig(origin.URL))
	if err != nil {
		t.Fatalf("DownloadWebDAVBackup: %v", err)
	}
	if !bytes.Equal(got, []byte(`{"version":2}`)) {
		t.Fatalf("downloaded %q", got)
	}
	if originAuth == "" {
		t.Fatal("initial same-origin request lost Basic auth")
	}
	if targetAuth != "" {
		t.Fatalf("cross-origin redirect forwarded Authorization: %q", targetAuth)
	}
}

func TestWebDAVSameOrigin307KeepsMethodAndAuthorization(t *testing.T) {
	var redirectedMethod, redirectedAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dav/" {
			http.Redirect(w, r, "/moved/", http.StatusTemporaryRedirect)
			return
		}
		redirectedMethod = r.Method
		redirectedAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, webDAVTestMultistatus)
	}))
	defer ts.Close()
	if err := TestWebDAVConnection(context.Background(), ts.Client(), webDAVTestConfig(ts.URL)); err != nil {
		t.Fatalf("TestWebDAVConnection: %v", err)
	}
	if redirectedMethod != "PROPFIND" {
		t.Fatalf("redirected method = %q, want PROPFIND", redirectedMethod)
	}
	if redirectedAuth == "" {
		t.Fatal("same-origin redirect dropped Basic auth")
	}
}

func TestWebDAVRedirectPolicy(t *testing.T) {
	endpoint := mustParseURL(t, "https://dav.example.test/dav/")
	client, cleanup := webDAVHTTPClient(nil, endpoint)
	defer cleanup()
	check := func(method, target string, viaMethod, viaURL string) error {
		t.Helper()
		via := []*http.Request{{Method: viaMethod, URL: mustParseURL(t, viaURL)}}
		req := &http.Request{Method: method, URL: mustParseURL(t, target), Header: make(http.Header)}
		req.Header.Set("Authorization", "Basic abc")
		return client.CheckRedirect(req, via)
	}

	if err := check(http.MethodPut, "https://other.example.test/x", http.MethodPut, "https://dav.example.test/dav/backup.json"); !errors.Is(err, ErrWebDAVUnsafeRedirect) {
		t.Fatalf("cross-origin PUT redirect error = %v, want ErrWebDAVUnsafeRedirect", err)
	}
	if err := check(http.MethodGet, "https://other.example.test/x", http.MethodGet, "https://dav.example.test/dav/backup.json"); err != nil {
		t.Fatalf("cross-origin GET redirect error = %v, want nil", err)
	}
	if err := check(http.MethodGet, "https://dav.example.test/dav/moved.json", http.MethodPut, "https://dav.example.test/dav/backup.json"); !errors.Is(err, ErrWebDAVUnsafeRedirect) {
		t.Fatalf("same-origin method change error = %v, want ErrWebDAVUnsafeRedirect", err)
	}
	if err := check(http.MethodPut, "https://dav.example.test/dav/moved.json", http.MethodPut, "https://dav.example.test/dav/backup.json"); err != nil {
		t.Fatalf("same-origin 307 PUT error = %v, want nil", err)
	}
	if err := check(http.MethodGet, "http://169.254.169.254/latest/meta-data/", http.MethodGet, "https://dav.example.test/dav/backup.json"); !errors.Is(err, ErrWebDAVUnsafeRedirect) {
		t.Fatalf("restricted target error = %v, want ErrWebDAVUnsafeRedirect", err)
	}
	if err := check(http.MethodGet, "https://dav.example.test/dav/moved.json", http.MethodGet, "https://dav.example.test/dav/backup.json"); err != nil {
		t.Fatalf("same-origin GET redirect error = %v, want nil", err)
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}
	return u
}

func TestWebDAVOperationDeadline(t *testing.T) {
	start := time.Now()
	long, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	ctx, cancelOp := webDAVContext(long)
	defer cancelOp()
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("operation context has no deadline")
	}
	if remaining := deadline.Sub(start); remaining > DefaultWebDAVTimeout+time.Second {
		t.Fatalf("long caller deadline was not clamped: %v", remaining)
	}
	if remaining := deadline.Sub(start); remaining < DefaultWebDAVTimeout-time.Second {
		t.Fatalf("operation deadline is shorter than the cap: %v", remaining)
	}

	short, cancelShort := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelShort()
	preserved, cancelPreserved := webDAVContext(short)
	defer cancelPreserved()
	gotDeadline, gotOK := preserved.Deadline()
	wantDeadline, wantOK := short.Deadline()
	if !gotOK || !wantOK || !gotDeadline.Equal(wantDeadline) {
		t.Fatalf("shorter caller deadline changed: got %v (%t), want %v (%t)", gotDeadline, gotOK, wantDeadline, wantOK)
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
	for raw, want := range map[string]string{
		"https://dav.jianguoyun.com/dav/备份/": "https://dav.jianguoyun.com/dav/%E5%A4%87%E4%BB%BD/",
		"https://nas.local:5006/My Backups/": "https://nas.local:5006/My%20Backups/",
		"HTTPS://NAS.LOCAL:5006/DAV/":        "https://nas.local:5006/DAV/",
	} {
		u, err := parseWebDAVEndpoint(raw)
		if err != nil || u.String() != want {
			t.Errorf("parseWebDAVEndpoint(%q) = %v, %v, want %s", raw, u, err, want)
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
		{"https://dav.example.test/dav#", ErrWebDAVInvalidConfig},
		{"https://dav.example.test/dav/../etc", ErrWebDAVInvalidConfig},
		{"https://dav.example.test/dav/team%2Fproject/", ErrWebDAVInvalidConfig},
		{"https://dav.example.test/dav/team%2fproject/", ErrWebDAVInvalidConfig},
		{"https://dav.example.test/My Backups/team%2fproject/", ErrWebDAVInvalidConfig},
		{"https://dav.example.test/dav/team%5Cproject/", ErrWebDAVInvalidConfig},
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
		{"a%2Fb.json", "", true},
		{"a%5cb.json", "", true},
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

	t.Run("redirect location is scrubbed", func(t *testing.T) {
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		defer target.Close()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/steal?token="+pass, http.StatusTemporaryRedirect)
		}))
		defer ts.Close()
		local := cfg
		local.EndpointURL = ts.URL + "/dav/"
		err := UploadWebDAVBackup(context.Background(), ts.Client(), local, []byte(`{"version":2}`))
		assertScrubbed(t, err)
		if msg := err.Error(); strings.Contains(msg, "token=") || strings.Contains(msg, "?") {
			t.Fatalf("redirect error exposed the Location query: %s", msg)
		}
	})
}

func TestWebDAVClientTimeoutIsBounded(t *testing.T) {
	endpoint := mustParseURL(t, "https://dav.example.test/dav/")
	for _, tc := range []struct {
		base *http.Client
		want time.Duration
	}{
		{nil, DefaultWebDAVTimeout},
		{&http.Client{Timeout: 5 * time.Second}, 5 * time.Second},
		{&http.Client{Timeout: time.Hour}, DefaultWebDAVTimeout},
		{&http.Client{}, DefaultWebDAVTimeout},
	} {
		var before time.Duration
		if tc.base != nil {
			before = tc.base.Timeout
		}
		client, cleanup := webDAVHTTPClient(tc.base, endpoint)
		cleanup()
		if client.Timeout != tc.want {
			t.Errorf("timeout = %v, want %v", client.Timeout, tc.want)
		}
		if tc.base != nil && tc.base.Timeout != before {
			t.Error("webDAVHTTPClient mutated the caller's client")
		}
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

func TestWebDAVRedirectRejectsRestrictedPivotAndDowngrade(t *testing.T) {
	for _, tc := range []struct {
		endpoint, target string
		rejected         bool
	}{
		{"http://192.168.1.50/dav/", "http://192.168.1.50/backup.json", false},
		{"http://192.168.1.50/dav/", "http://127.0.0.1/backup.json", true},
		{"http://192.168.1.50/dav/", "http://169.254.169.254/backup.json", true},
		{"https://dav.example.test/dav/", "http://dav.example.test/backup.json", true},
		{"https://dav.example.test/dav/", "http://other.example.test/backup.json", true},
	} {
		origin := mustParseURL(t, tc.endpoint)
		target := mustParseURL(t, tc.target)
		client, cleanup := webDAVHTTPClient(nil, origin)
		req := &http.Request{Method: http.MethodGet, URL: target, Header: make(http.Header)}
		via := []*http.Request{{Method: http.MethodGet, URL: origin}}
		err := client.CheckRedirect(req, via)
		cleanup()
		if tc.rejected && !errors.Is(err, ErrWebDAVUnsafeRedirect) || !tc.rejected && err != nil {
			t.Errorf("redirect %s to %s: %v, want rejected=%t", origin, target, err, tc.rejected)
		}
	}
}

func TestWebDAVEndpointRejectsAmbiguousCollections(t *testing.T) {
	for _, path := range []string{"/dav//backups", "/dav//", "//dav", "/dav/./backups", "/dav/%2e/backups"} {
		if _, err := parseWebDAVEndpoint("https://example.test" + path); !errors.Is(err, ErrWebDAVInvalidConfig) {
			t.Errorf("endpoint path %q returned %v, want invalid configuration", path, err)
		}
	}

	endpoint := &url.URL{Scheme: "https", Host: "example.test", Path: "/dav///"}
	chain := webDAVCollectionChain(endpoint, buildWebDAVFileURL(endpoint, "nested/backup.json"))
	if len(chain) != 2 || chain[0].Path != "/dav/" || chain[1].Path != "/dav/nested/" {
		t.Fatalf("collection chain = %v", chain)
	}
}

func TestWebDAVUploadIntermediateCollectionForbidden(t *testing.T) {
	const collectionMultistatus = `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:"><D:response><D:href>/dav/team/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`
	const fileMultistatus = `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:"><D:response><D:href>/dav/team</D:href><D:propstat><D:prop><D:resourcetype/></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`
	const missingTypeMultistatus = `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:"><D:response><D:href>/dav/team</D:href><D:propstat><D:prop/><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`
	const wrongHrefMultistatus = `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response><D:href>/dav/team/</D:href><D:status>HTTP/1.1 404 Not Found</D:status></D:response>
  <D:response><D:href>/dav/other/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
</D:multistatus>`
	const otherOnlyHrefMultistatus = `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:"><D:response><D:href>/dav/other/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`
	const doubleSlashHrefMultistatus = `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:"><D:response><D:href>/dav//team/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`

	payload := []byte(`{"version":2,"configs":[]}`)

	t.Run("continues past existing intermediate collection confirmed by PROPFIND 207", func(t *testing.T) {
		var mu sync.Mutex
		var calls []string
		var propfindDepth, propfindBody string
		putCount := 0
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requireWebDAVBasicAuth(t, r, "alice", "s3cret-dav-pw")
			mu.Lock()
			calls = append(calls, r.Method+" "+r.URL.Path)
			if r.Method == http.MethodPut {
				putCount++
			}
			count := putCount
			mu.Unlock()
			switch {
			case r.Method == http.MethodPut && r.URL.Path == "/dav/team/backups/backup.json" && count == 1:
				w.WriteHeader(http.StatusConflict)
			case r.Method == "MKCOL" && r.URL.Path == "/dav/":
				w.WriteHeader(http.StatusMethodNotAllowed)
			case r.Method == "MKCOL" && r.URL.Path == "/dav/team/":
				w.WriteHeader(http.StatusForbidden)
			case r.Method == "PROPFIND" && r.URL.Path == "/dav/team/":
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				propfindDepth = r.Header.Get("Depth")
				propfindBody = string(body)
				mu.Unlock()
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, collectionMultistatus)
			case r.Method == "MKCOL" && r.URL.Path == "/dav/team/backups/":
				w.WriteHeader(http.StatusCreated)
			case r.Method == http.MethodPut && r.URL.Path == "/dav/team/backups/backup.json":
				w.WriteHeader(http.StatusNoContent)
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		defer ts.Close()

		cfg := webDAVTestConfig(ts.URL)
		cfg.RemotePath = "team/backups/backup.json"
		if err := UploadWebDAVBackup(context.Background(), ts.Client(), cfg, payload); err != nil {
			t.Fatalf("UploadWebDAVBackup: %v", err)
		}
		mu.Lock()
		gotCalls := strings.Join(calls, ",")
		gotDepth, gotBody := propfindDepth, propfindBody
		mu.Unlock()
		wantCalls := "PUT /dav/team/backups/backup.json,MKCOL /dav/,MKCOL /dav/team/,PROPFIND /dav/team/,MKCOL /dav/team/backups/,PUT /dav/team/backups/backup.json"
		if gotCalls != wantCalls {
			t.Fatalf("calls = %s, want %s", gotCalls, wantCalls)
		}
		if gotDepth != "0" {
			t.Fatalf("PROPFIND Depth = %q, want 0", gotDepth)
		}
		if !strings.Contains(gotBody, "propfind") || !strings.Contains(gotBody, "resourcetype") {
			t.Fatalf("PROPFIND body = %q, want DAV resourcetype request", gotBody)
		}
	})

	t.Run("accepts PROPFIND 200 with DAV collection multistatus", func(t *testing.T) {
		putCount := 0
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPut && putCount == 0:
				putCount++
				w.WriteHeader(http.StatusConflict)
			case r.Method == "MKCOL" && r.URL.Path == "/dav/":
				w.WriteHeader(http.StatusForbidden)
			case r.Method == "MKCOL" && r.URL.Path == "/dav/team/":
				w.WriteHeader(http.StatusForbidden)
			case r.Method == "PROPFIND" && r.URL.Path == "/dav/team/":
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, collectionMultistatus)
			case r.Method == "MKCOL" && r.URL.Path == "/dav/team/backups/":
				w.WriteHeader(http.StatusCreated)
			case r.Method == http.MethodPut:
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		defer ts.Close()

		cfg := webDAVTestConfig(ts.URL)
		cfg.RemotePath = "team/backups/backup.json"
		if err := UploadWebDAVBackup(context.Background(), ts.Client(), cfg, payload); err != nil {
			t.Fatalf("UploadWebDAVBackup: %v", err)
		}
	})

	for _, tc := range []struct {
		name           string
		propfindStatus int
		propfindBody   string
	}{
		{"propfind 404", http.StatusNotFound, ""},
		{"propfind 403", http.StatusForbidden, ""},
		{"propfind non-collection file", http.StatusMultiStatus, fileMultistatus},
		{"propfind missing resourcetype", http.StatusMultiStatus, missingTypeMultistatus},
		{"propfind missing target with other collection href", http.StatusMultiStatus, wrongHrefMultistatus},
		{"propfind mismatched href collection", http.StatusMultiStatus, otherOnlyHrefMultistatus},
		{"propfind duplicate slash href collection", http.StatusMultiStatus, doubleSlashHrefMultistatus},
		{"propfind plain 200", http.StatusOK, "<html>ok</html>"},
	} {
		t.Run("fails cleanly on "+tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				calls = append(calls, r.Method+" "+r.URL.Path)
				mu.Unlock()
				switch {
				case r.Method == http.MethodPut:
					w.WriteHeader(http.StatusConflict)
				case r.Method == "MKCOL" && r.URL.Path == "/dav/":
					w.WriteHeader(http.StatusMethodNotAllowed)
				case r.Method == "MKCOL" && r.URL.Path == "/dav/team/":
					w.WriteHeader(http.StatusForbidden)
				case r.Method == "PROPFIND" && r.URL.Path == "/dav/team/":
					w.WriteHeader(tc.propfindStatus)
					_, _ = io.WriteString(w, tc.propfindBody)
				default:
					t.Errorf("unexpected request after failed PROPFIND: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			defer ts.Close()

			cfg := webDAVTestConfig(ts.URL)
			cfg.RemotePath = "team/backups/backup.json"
			err := UploadWebDAVBackup(context.Background(), ts.Client(), cfg, payload)
			if !errors.Is(err, ErrWebDAVForbidden) {
				t.Fatalf("error = %v, want ErrWebDAVForbidden", err)
			}
			mu.Lock()
			gotCalls := strings.Join(calls, ",")
			mu.Unlock()
			wantCalls := "PUT /dav/team/backups/backup.json,MKCOL /dav/,MKCOL /dav/team/,PROPFIND /dav/team/"
			if gotCalls != wantCalls {
				t.Fatalf("calls = %s, want %s", gotCalls, wantCalls)
			}
		})
	}

	t.Run("refuses cross-origin redirect during intermediate PROPFIND", func(t *testing.T) {
		var targetHits int
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits++
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, collectionMultistatus)
		}))
		defer target.Close()

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPut:
				w.WriteHeader(http.StatusConflict)
			case r.Method == "MKCOL" && r.URL.Path == "/dav/":
				w.WriteHeader(http.StatusMethodNotAllowed)
			case r.Method == "MKCOL" && r.URL.Path == "/dav/team/":
				w.WriteHeader(http.StatusForbidden)
			case r.Method == "PROPFIND" && r.URL.Path == "/dav/team/":
				http.Redirect(w, r, target.URL+"/dav/team/", http.StatusTemporaryRedirect)
			default:
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		defer origin.Close()

		cfg := webDAVTestConfig(origin.URL)
		cfg.RemotePath = "team/backups/backup.json"
		err := UploadWebDAVBackup(context.Background(), origin.Client(), cfg, payload)
		if !errors.Is(err, ErrWebDAVUnsafeRedirect) {
			t.Fatalf("error = %v, want ErrWebDAVUnsafeRedirect", err)
		}
		if targetHits != 0 {
			t.Fatalf("redirect target received %d requests, want 0", targetHits)
		}
	})

	t.Run("root endpoint verifies first intermediate collection via PROPFIND", func(t *testing.T) {
		const rootTeamMultistatus = `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:"><D:response><D:href>/team</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`
		for _, confirm := range []bool{true, false} {
			name := "confirmed"
			if !confirm {
				name = "rejected"
			}
			t.Run(name, func(t *testing.T) {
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
					case r.Method == http.MethodPut && r.URL.Path == "/team/backups/backup.json" && count == 1:
						w.WriteHeader(http.StatusConflict)
					case r.Method == "MKCOL" && r.URL.Path == "/team/":
						w.WriteHeader(http.StatusForbidden)
					case r.Method == "PROPFIND" && r.URL.Path == "/team/":
						if confirm {
							w.WriteHeader(http.StatusMultiStatus)
							_, _ = io.WriteString(w, rootTeamMultistatus)
						} else {
							w.WriteHeader(http.StatusNotFound)
						}
					case r.Method == "MKCOL" && r.URL.Path == "/team/backups/" && confirm:
						w.WriteHeader(http.StatusCreated)
					case r.Method == http.MethodPut && r.URL.Path == "/team/backups/backup.json" && confirm:
						w.WriteHeader(http.StatusNoContent)
					default:
						t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusInternalServerError)
					}
				}))
				defer ts.Close()

				cfg := webDAVTestConfig(ts.URL)
				cfg.EndpointURL = ts.URL + "/"
				cfg.RemotePath = "team/backups/backup.json"
				err := UploadWebDAVBackup(context.Background(), ts.Client(), cfg, payload)
				mu.Lock()
				gotCalls := strings.Join(calls, ",")
				mu.Unlock()
				if confirm {
					if err != nil {
						t.Fatalf("UploadWebDAVBackup: %v", err)
					}
					want := "PUT /team/backups/backup.json,MKCOL /team/,PROPFIND /team/,MKCOL /team/backups/,PUT /team/backups/backup.json"
					if gotCalls != want {
						t.Fatalf("calls = %s, want %s", gotCalls, want)
					}
				} else {
					if !errors.Is(err, ErrWebDAVForbidden) {
						t.Fatalf("error = %v, want ErrWebDAVForbidden", err)
					}
					want := "PUT /team/backups/backup.json,MKCOL /team/,PROPFIND /team/"
					if gotCalls != want {
						t.Fatalf("calls = %s, want %s", gotCalls, want)
					}
				}
			})
		}
	})

	t.Run("accepts matching absolute href and rejects foreign-origin href", func(t *testing.T) {
		for _, foreign := range []bool{false, true} {
			name := "same-origin absolute href"
			if foreign {
				name = "foreign-origin absolute href"
			}
			t.Run(name, func(t *testing.T) {
				putCount := 0
				var tsURL string
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.Method == http.MethodPut && putCount == 0:
						putCount++
						w.WriteHeader(http.StatusConflict)
					case r.Method == "MKCOL" && r.URL.Path == "/dav/":
						w.WriteHeader(http.StatusMethodNotAllowed)
					case r.Method == "MKCOL" && r.URL.Path == "/dav/team/":
						w.WriteHeader(http.StatusForbidden)
					case r.Method == "PROPFIND" && r.URL.Path == "/dav/team/":
						href := tsURL + "/dav/team"
						if foreign {
							href = "http://other.example/dav/team/"
						}
						w.WriteHeader(http.StatusMultiStatus)
						_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>`+href+`</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)
					case r.Method == "MKCOL" && r.URL.Path == "/dav/team/backups/":
						w.WriteHeader(http.StatusCreated)
					case r.Method == http.MethodPut:
						w.WriteHeader(http.StatusNoContent)
					default:
						w.WriteHeader(http.StatusInternalServerError)
					}
				}))
				tsURL = ts.URL
				defer ts.Close()

				cfg := webDAVTestConfig(ts.URL)
				cfg.RemotePath = "team/backups/backup.json"
				err := UploadWebDAVBackup(context.Background(), ts.Client(), cfg, payload)
				if foreign {
					if !errors.Is(err, ErrWebDAVForbidden) {
						t.Fatalf("error = %v, want ErrWebDAVForbidden", err)
					}
				} else if err != nil {
					t.Fatalf("UploadWebDAVBackup: %v", err)
				}
			})
		}
	})

	t.Run("same-origin redirect to different collection does not confirm requested path", func(t *testing.T) {
		var mu sync.Mutex
		var calls []string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls = append(calls, r.Method+" "+r.URL.Path)
			mu.Unlock()
			switch {
			case r.Method == http.MethodPut:
				w.WriteHeader(http.StatusConflict)
			case r.Method == "MKCOL" && r.URL.Path == "/dav/":
				w.WriteHeader(http.StatusMethodNotAllowed)
			case r.Method == "MKCOL" && r.URL.Path == "/dav/team/":
				w.WriteHeader(http.StatusForbidden)
			case r.Method == "PROPFIND" && r.URL.Path == "/dav/team/":
				http.Redirect(w, r, "/dav/other/", http.StatusTemporaryRedirect)
			case r.Method == "PROPFIND" && r.URL.Path == "/dav/other/":
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, otherOnlyHrefMultistatus)
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		defer ts.Close()

		cfg := webDAVTestConfig(ts.URL)
		cfg.RemotePath = "team/backups/backup.json"
		err := UploadWebDAVBackup(context.Background(), ts.Client(), cfg, payload)
		if !errors.Is(err, ErrWebDAVForbidden) {
			t.Fatalf("error = %v, want ErrWebDAVForbidden", err)
		}
		mu.Lock()
		gotCalls := strings.Join(calls, ",")
		mu.Unlock()
		want := "PUT /dav/team/backups/backup.json,MKCOL /dav/,MKCOL /dav/team/,PROPFIND /dav/team/,PROPFIND /dav/other/"
		if gotCalls != want {
			t.Fatalf("calls = %s, want %s", gotCalls, want)
		}
	})
}
