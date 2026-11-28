package scan

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestRound12ScanCredentialScoping(t *testing.T) {
	var mu sync.Mutex
	var targetBHeaders []http.Header
	targetB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		targetBHeaders = append(targetBHeaders, r.Header.Clone())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:2,\nseg.ts\n")
	}))
	defer targetB.Close()

	originA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetB.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	defer originA.Close()

	creds := map[string]string{
		"Authorization":       "Bearer scan-secret",
		"Proxy-Authorization": "Basic c2Nhbg==",
		"Cookie":              "sid=scan-cookie",
	}

	// 1. HTTPProbe strips credentials on cross-port redirect.
	if _, err := HTTPProbe(context.Background(), originA.Client(), originA.URL+"/stream", "ScanUA", creds); err != nil {
		t.Fatalf("HTTPProbe failed: %v", err)
	}
	mu.Lock()
	if len(targetBHeaders) == 0 {
		mu.Unlock()
		t.Fatal("targetB received 0 requests from HTTPProbe")
	}
	for _, h := range targetBHeaders {
		for _, k := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
			if got := h.Get(k); got != "" {
				mu.Unlock()
				t.Fatalf("HTTPProbe leaked %s=%q across cross-port redirect", k, got)
			}
		}
	}
	targetBHeaders = nil
	mu.Unlock()

	// 2. MediaProbe (ffprobe) strips credentials on cross-port redirect.
	if _, err := locateFFprobe(""); err == nil {
		_, _ = MediaProbe(context.Background(), "", originA.URL+"/stream", "ScanUA", creds, false)
		mu.Lock()
		if len(targetBHeaders) == 0 {
			mu.Unlock()
			t.Fatal("targetB received 0 requests from MediaProbe")
		}
		for _, h := range targetBHeaders {
			for _, k := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
				if got := h.Get(k); got != "" {
					mu.Unlock()
					t.Fatalf("MediaProbe leaked %s=%q across cross-port redirect", k, got)
				}
			}
		}
		mu.Unlock()
	}
}

func TestRound12HTTPProbeRejectsSingleByteGAndFLVErrorText(t *testing.T) {
	cases := []struct {
		name    string
		body    []byte
		wantErr bool
	}{
		{
			name:    "single_byte_G",
			body:    []byte("G"),
			wantErr: true,
		},
		{
			name:    "flv_error_text",
			body:    []byte("FLV is disabled on this server"),
			wantErr: true,
		},
		{
			name:    "valid_flv_header",
			body:    []byte{'F', 'L', 'V', 0x01, 0x05, 0x00, 0x00, 0x00, 0x09},
			wantErr: false,
		},
		{
			name: "valid_mpegts_two_packets",
			body: func() []byte {
				b := make([]byte, 376)
				b[0] = 0x47
				b[3] = 0x10
				b[188] = 0x47
				b[191] = 0x10
				return b
			}(),
			wantErr: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write(tc.body)
			}))
			defer srv.Close()

			_, err := HTTPProbe(context.Background(), srv.Client(), srv.URL+"/test", "", nil)
			if tc.wantErr && err == nil {
				t.Fatalf("%s: expected HTTPProbe to reject non-media payload", tc.name)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("%s: expected HTTPProbe to accept valid media payload, got %v", tc.name, err)
			}
		})
	}
}
