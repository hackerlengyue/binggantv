package source

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// review6Proxy starts the same-origin proxy for an upstream handler and returns
// the loopback URL the player would use.
func review6Proxy(t *testing.T, upstream http.HandlerFunc, target string) string {
	t.Helper()
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), target, SameOriginProxyOptions{
		ProxyURL: srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return local
}

func review6Get(t *testing.T, local, rng string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, local, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

// TestSameOriginProxySniffsPastLongPlaylistPrelude is the regression for a
// sniff sample that fills before classification: leading whitespace or a
// partial "#EXTM3U" token at the 512-byte boundary used to leave the prefix
// inconclusive, so the body fell through to the streaming path and a manifest
// after the prelude skipped rewriting and URI validation.
func TestSameOriginProxySniffsPastLongPlaylistPrelude(t *testing.T) {
	prelude := strings.Repeat(" ", 600)

	t.Run("rewrites playlist after prelude", func(t *testing.T) {
		body := prelude + "#EXTM3U\n#EXTINF:4,\nsegment.ts\n"
		local := review6Proxy(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, body)
		}, "http://203.0.113.10/live")
		resp, got := review6Get(t, local, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("proxy response = HTTP %d %q, want the rewritten playlist", resp.StatusCode, got)
		}
		if !bytes.Contains(got, []byte("/p/")) || bytes.Contains(got, []byte("segment.ts")) {
			t.Fatalf("playlist after the prelude was not rewritten: %q", got)
		}
	})

	t.Run("rejects private uri after prelude", func(t *testing.T) {
		body := prelude + "#EXTM3U\n#EXTINF:4,\nhttp://127.0.0.1/secret.ts\n"
		local := review6Proxy(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, body)
		}, "http://203.0.113.10/live")
		resp, got := review6Get(t, local, "")
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("proxy response = HTTP %d %q, want 502 for the disallowed URI", resp.StatusCode, got)
		}
		for _, leaked := range []string{"#EXTM3U", "127.0.0.1"} {
			if bytes.Contains(got, []byte(leaked)) {
				t.Fatalf("502 body leaked %q: %q", leaked, got)
			}
		}
	})

	t.Run("binary transport stream streams unchanged", func(t *testing.T) {
		media := make([]byte, 188*4)
		for i := 0; i < len(media); i += 188 {
			media[i] = 0x47
		}
		local := review6Proxy(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(media)
		}, "http://203.0.113.10/live")
		resp, got := review6Get(t, local, "")
		if resp.StatusCode != http.StatusOK || !bytes.Equal(got, media) {
			t.Fatalf("binary media response = HTTP %d with %d bytes, want 200 and the exact body", resp.StatusCode, len(got))
		}
	})
}

// TestSameOriginProxyRejectsSignatureAcrossSniffBoundary pins both sides of the
// strict signature line across the initial sample boundary: a partial "#EXTM3U"
// that continues into junk must fail closed before streaming, while trailing
// horizontal whitespace before the terminator stays a valid manifest line.
func TestSameOriginProxyRejectsSignatureAcrossSniffBoundary(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       string
		wantStatus int
		rewritten  bool
	}{
		{
			name:       "partial token completed to junk",
			body:       strings.Repeat(" ", 510) + "#EXTM3Ujunk\n",
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "prelude then junk token",
			body:       strings.Repeat(" ", 600) + "#EXTM3Ujunk\n",
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "junk later on signature line",
			body:       "#EXTM3U junk\n#EXTINF:4,\nsegment.ts\n",
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "tab junk on signature line",
			body:       "#EXTM3U\tfoo\r\n#EXTINF:4,\nsegment.ts\n",
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "trailing whitespace before terminator",
			body:       "#EXTM3U   \r\n#EXTINF:4,\nsegment.ts\n",
			wantStatus: http.StatusOK,
			rewritten:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := review6Proxy(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = io.WriteString(w, tc.body)
			}, "http://203.0.113.10/live")
			resp, got := review6Get(t, local, "")
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("proxy response = HTTP %d %q, want %d", resp.StatusCode, got, tc.wantStatus)
			}
			if tc.rewritten {
				if !bytes.Contains(got, []byte("/p/")) || bytes.Contains(got, []byte("segment.ts")) {
					t.Fatalf("valid playlist was not rewritten: %q", got)
				}
				return
			}
			for _, leaked := range []string{"#EXTM3U", "segment.ts"} {
				if bytes.Contains(got, []byte(leaked)) {
					t.Fatalf("rejected body leaked %q: %q", leaked, got)
				}
			}
		})
	}
}

// TestSameOriginProxyFailsClosedOnOverlongPlaylistPrelude is the regression for
// leading whitespace that never resolves into a decisive byte: the sniff budget
// is bounded, and exhausting it must fail closed instead of streaming the
// prelude past a manifest signature.
func TestSameOriginProxyFailsClosedOnOverlongPlaylistPrelude(t *testing.T) {
	whitespace := strings.Repeat(" ", maxProxyPlaylistBytes+1)
	local := review6Proxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = io.WriteString(w, whitespace)
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:4,\nsegment.ts\n")
	}, "http://203.0.113.10/live")
	resp, got := review6Get(t, local, "")
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("proxy response = HTTP %d, want 502 once the sniff budget is exhausted", resp.StatusCode)
	}
	for _, leaked := range []string{"#EXTM3U", "segment.ts"} {
		if bytes.Contains(got, []byte(leaked)) {
			t.Fatalf("502 body leaked %q after %d bytes", leaked, len(got))
		}
	}
}

// TestSameOriginProxySniffsPlaylistUnderAnyContentRange is the regression for
// the upstream Content-Range shortcut: a syntactically valid non-zero start
// skipped the sniff entirely, so an extensionless 206 could smuggle a manifest
// past URI validation. Every forwardable body is now sniffed; only a genuine
// mid-stream slice that starts with a manifest signature fails closed.
func TestSameOriginProxySniffsPlaylistUnderAnyContentRange(t *testing.T) {
	const playlist = "#EXTM3U\n#EXTINF:4,\nsegment.ts\n"
	const privatePlaylist = "#EXTM3U\n#EXTINF:4,\nhttp://169.254.169.254/latest/meta-data/\n"

	t.Run("no client range with non-zero content range", func(t *testing.T) {
		local := review6Proxy(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Content-Range", "bytes 10-80/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, privatePlaylist)
		}, "http://203.0.113.10/live")
		resp, got := review6Get(t, local, "")
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("proxy response = HTTP %d %q, want 502 for an unsolicited ranged playlist", resp.StatusCode, got)
		}
		for _, leaked := range []string{"#EXTM3U", "169.254.169.254"} {
			if bytes.Contains(got, []byte(leaked)) {
				t.Fatalf("502 body leaked %q: %q", leaked, got)
			}
		}
	})

	t.Run("byte-zero range with non-zero content range retries", func(t *testing.T) {
		local := review6Proxy(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Range") != "" {
				w.Header().Set("Content-Type", "video/mp2t")
				w.Header().Set("Content-Range", "bytes 10-80/100")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, playlist)
				return
			}
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = io.WriteString(w, playlist)
		}, "http://203.0.113.10/live")
		resp, got := review6Get(t, local, "bytes=0-100")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("proxy response = HTTP %d %q, want the verified retry's rewritten playlist", resp.StatusCode, got)
		}
		if !bytes.Contains(got, []byte("/p/")) || bytes.Contains(got, []byte("segment.ts")) {
			t.Fatalf("retried playlist was not rewritten: %q", got)
		}
	})

	t.Run("mid-stream range with playlist body fails closed", func(t *testing.T) {
		local := review6Proxy(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Content-Range", "bytes 100-200/500")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, privatePlaylist)
		}, "http://203.0.113.10/live")
		resp, got := review6Get(t, local, "bytes=100-200")
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("proxy response = HTTP %d %q, want 502 for a mid-stream manifest", resp.StatusCode, got)
		}
		for _, leaked := range []string{"#EXTM3U", "169.254.169.254"} {
			if bytes.Contains(got, []byte(leaked)) {
				t.Fatalf("502 body leaked %q: %q", leaked, got)
			}
		}
	})

	t.Run("mid-stream binary still streams", func(t *testing.T) {
		media := make([]byte, 100)
		media[0], media[1], media[2], media[3] = 0x00, 0x00, 0x01, 0xba
		for i := 4; i < len(media); i++ {
			media[i] = byte(i)
		}
		local := review6Proxy(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Content-Range", "bytes 100-199/500")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(media)
		}, "http://203.0.113.10/live")
		resp, got := review6Get(t, local, "bytes=100-199")
		if resp.StatusCode != http.StatusPartialContent {
			t.Fatalf("proxy response = HTTP %d %q, want the streamed 206", resp.StatusCode, got)
		}
		if !bytes.Equal(got, media) {
			t.Fatalf("mid-stream body = %q, want %q", got, media)
		}
		if value := resp.Header.Get("Content-Range"); value != "bytes 100-199/500" {
			t.Fatalf("Content-Range = %q, want it preserved", value)
		}
	})
}

// TestSameOriginProxyRetryRejectsJunkOnSignatureLine pins the full-body retry
// validation to the same strict signature line as the initial sniff: a retried
// body may not return 200 for "#EXTM3U junk", while trailing horizontal
// whitespace before the terminator is still a valid manifest.
func TestSameOriginProxyRetryRejectsJunkOnSignatureLine(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       string
		wantStatus int
		rewritten  bool
	}{
		{
			name:       "junk after signature",
			body:       "#EXTM3U junk\n#EXTINF:4,\nsegment.ts\n",
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "tab junk after signature",
			body:       "#EXTM3U\tfoo\r\n#EXTINF:4,\nsegment.ts\n",
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "trailing whitespace before terminator",
			body:       "#EXTM3U   \r\n#EXTINF:4,\nsegment.ts\n",
			wantStatus: http.StatusOK,
			rewritten:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := review6Proxy(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "" {
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("Content-Range", "bytes 0-6/100")
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.WriteString(w, "#EXTM3U")
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = io.WriteString(w, tc.body)
			}, "http://203.0.113.10/live")
			resp, got := review6Get(t, local, "bytes=0-6")
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("proxy response = HTTP %d %q, want %d", resp.StatusCode, got, tc.wantStatus)
			}
			if tc.rewritten {
				if !bytes.Contains(got, []byte("/p/")) || bytes.Contains(got, []byte("segment.ts")) {
					t.Fatalf("valid retried playlist was not rewritten: %q", got)
				}
				return
			}
			for _, leaked := range []string{"#EXTM3U", "segment.ts"} {
				if bytes.Contains(got, []byte(leaked)) {
					t.Fatalf("rejected retry leaked %q: %q", leaked, got)
				}
			}
		})
	}
}
