package epg

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type trackingReadCloser struct {
	io.Reader
	closed atomic.Int32
}

func (t *trackingReadCloser) Close() error {
	t.closed.Add(1)
	return nil
}

type repeatingPatternReader struct {
	pattern []byte
	offset  int
}

func (r *repeatingPatternReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.pattern[r.offset]
		r.offset = (r.offset + 1) % len(r.pattern)
	}
	return len(p), nil
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func zlibBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatalf("zlib write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zlib close: %v", err)
	}
	return buf.Bytes()
}

func rawFlateBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	fw, err := flate.NewWriter(&buf, flate.DefaultCompression)
	if err != nil {
		t.Fatalf("flate new writer: %v", err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatalf("flate write: %v", err)
	}
	if err := fw.Close(); err != nil {
		t.Fatalf("flate close: %v", err)
	}
	return buf.Bytes()
}

func TestRound56HTTPParseEndpoint(t *testing.T) {
	valid := []struct {
		raw      string
		wantHost string
		wantFrag string
	}{
		{"http://example.com/epg", "example.com", ""},
		{"  HTTPS://example.com:8443/epg?a=1#secret-frag  ", "example.com:8443", ""},
		{"http://[::1]:8080/epg", "[::1]:8080", ""},
		{"http://example.com:1/epg", "example.com:1", ""},
		{"https://example.com:65535/epg", "example.com:65535", ""},
	}
	for _, tc := range valid {
		u, err := parseEndpoint(tc.raw)
		if err != nil {
			t.Fatalf("parseEndpoint(%q) unexpected error: %v", tc.raw, err)
		}
		if u.Host != tc.wantHost {
			t.Fatalf("parseEndpoint(%q) host = %q, want %q", tc.raw, u.Host, tc.wantHost)
		}
		if u.Fragment != tc.wantFrag || u.RawFragment != "" {
			t.Fatalf("parseEndpoint(%q) fragment not cleared: %q / %q", tc.raw, u.Fragment, u.RawFragment)
		}
	}

	invalid := []string{
		"",
		"   ",
		"ftp://example.com/epg",
		"file:///etc/passwd",
		"file:/etc/passwd",
		"javascript:alert(1)",
		"http://",
		"https:///path",
		"http://:8080/epg",
		"http://example.com:/epg",
		"http://[::1]:/epg",
		"http://example.com:0/epg",
		"http://example.com:65536/epg",
		"http://example.com:99999/epg",
		"http://example.com:abc/epg",
		"http://example.com/\r\nX-Injected: 1",
	}
	for _, raw := range invalid {
		if u, err := parseEndpoint(raw); err == nil {
			t.Fatalf("parseEndpoint(%q) = %v, want error", raw, u)
		}
	}
}

func TestRound56HTTPOpenResponseEncodings(t *testing.T) {
	payload := []byte(`{"date":"2026-03-01","epg_data":[{"start":"08:00","end":"09:00","title":"Encoded"}]}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/zlib":
			w.Header().Set("Content-Encoding", "deflate")
			_, _ = w.Write(zlibBytes(t, payload))
		case "/raw-flate":
			w.Header().Set("Content-Encoding", "x-deflate")
			_, _ = w.Write(rawFlateBytes(t, payload))
		case "/gzip-header":
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gzipBytes(t, payload))
		case "/xgzip-header":
			w.Header().Set("Content-Encoding", "x-gzip")
			_, _ = w.Write(gzipBytes(t, payload))
		case "/raw-gzip-body":
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(gzipBytes(t, payload))
		case "/corrupt-gzip":
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write([]byte("not-a-gzip-stream"))
		case "/empty-deflate":
			w.Header().Set("Content-Encoding", "deflate")
		case "/corrupt-deflate":
			w.Header().Set("Content-Encoding", "deflate")
			_, _ = w.Write([]byte{0x01, 0x02, 0x03, 0x04})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Disable automatic Transport gzip decoding so openResponse's own gzip/deflate paths run.
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.DisableCompression = true
	client := &http.Client{Transport: tr}

	for _, path := range []string{"/zlib", "/raw-flate", "/gzip-header", "/xgzip-header", "/raw-gzip-body"} {
		t.Run("ok"+path, func(t *testing.T) {
			u, err := parseEndpoint(srv.URL + path)
			if err != nil {
				t.Fatalf("parseEndpoint: %v", err)
			}
			got, err := fetchJSON(context.Background(), client, u, nil)
			if err != nil {
				t.Fatalf("fetchJSON(%s) error: %v", path, err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("fetchJSON(%s) = %q, want %q", path, got, payload)
			}
		})
	}

	for _, path := range []string{"/corrupt-gzip", "/empty-deflate", "/corrupt-deflate"} {
		t.Run("err"+path, func(t *testing.T) {
			u, err := parseEndpoint(srv.URL + path)
			if err != nil {
				t.Fatalf("parseEndpoint: %v", err)
			}
			if _, err := fetchJSON(context.Background(), client, u, nil); err == nil {
				t.Fatalf("fetchJSON(%s) succeeded, want error", path)
			}
		})
	}
}

func TestRound56HTTPDecompressionBombsAndSizeCaps(t *testing.T) {
	// 18 MiB of zeros compresses to ~18 KiB in gzip/zlib/flate, well above maxJSONBytes (16 MiB).
	bombRaw := bytes.Repeat([]byte("A"), maxJSONBytes+2<<20)
	bombGzip := gzipBytes(t, bombRaw)
	bombZlib := zlibBytes(t, bombRaw)
	bombFlate := rawFlateBytes(t, bombRaw)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/plain-over":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(bytes.Repeat([]byte(" "), maxJSONBytes+1))
		case "/gzip-bomb":
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(bombGzip)
		case "/raw-gzip-bomb":
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(bombGzip)
		case "/zlib-bomb":
			w.Header().Set("Content-Encoding", "deflate")
			_, _ = w.Write(bombZlib)
		case "/flate-bomb":
			w.Header().Set("Content-Encoding", "deflate")
			_, _ = w.Write(bombFlate)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	trNoAuto := srv.Client().Transport.(*http.Transport).Clone()
	trNoAuto.DisableCompression = true
	clients := map[string]*http.Client{
		"default":             srv.Client(),
		"disable-compression": {Transport: trNoAuto},
	}

	for cname, client := range clients {
		for _, path := range []string{"/plain-over", "/gzip-bomb", "/raw-gzip-bomb", "/zlib-bomb", "/flate-bomb"} {
			t.Run(cname+path, func(t *testing.T) {
				u, _ := parseEndpoint(srv.URL + path)
				_, err := fetchJSON(context.Background(), client, u, nil)
				if !errors.Is(err, errJSONResponseTooLarge) {
					t.Fatalf("fetchJSON(%s, %s) err = %v, want errJSONResponseTooLarge", cname, path, err)
				}
			})
		}
	}

	t.Run("declared Content-Length over cap closes body immediately", func(t *testing.T) {
		body := &trackingReadCloser{Reader: strings.NewReader("{}")}
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        make(http.Header),
					ContentLength: maxJSONBytes + maxCompressedOverheadBytes + 1,
					Body:          body,
				}, nil
			}),
		}
		u, _ := parseEndpoint("http://epg.invalid/api")
		_, err := fetchJSON(context.Background(), client, u, nil)
		if !errors.Is(err, errJSONResponseTooLarge) {
			t.Fatalf("err = %v, want errJSONResponseTooLarge", err)
		}
		if body.closed.Load() != 1 {
			t.Fatalf("body close count = %d, want 1", body.closed.Load())
		}
	})

	t.Run("compressed stream exceeding raw cap aborts and closes body", func(t *testing.T) {
		// Repeat RFC 1951 non-final empty stored deflate blocks (0x00, 0x00, 0x00, 0xff, 0xff):
		// produces 0 decompressed bytes while consuming unlimited compressed input.
		body := &trackingReadCloser{Reader: &repeatingPatternReader{pattern: []byte{0x00, 0x00, 0x00, 0xff, 0xff}}}
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{"Content-Encoding": []string{"deflate"}},
					ContentLength: -1,
					Body:          body,
				}, nil
			}),
		}
		u, _ := parseEndpoint("http://epg.invalid/bomb")
		rc, err := openResponseWithLimits(context.Background(), client, u, nil, 64, 64, errJSONResponseTooLarge)
		if err == nil {
			_, err = io.ReadAll(rc)
			_ = rc.Close()
		}
		if !errors.Is(err, errJSONResponseTooLarge) {
			t.Fatalf("err = %v, want errJSONResponseTooLarge", err)
		}
		if body.closed.Load() == 0 {
			t.Fatalf("body was not closed on compressed cap abort")
		}
	})

	t.Run("cappedReader exact boundary succeeds and +1 fails", func(t *testing.T) {
		sentinel := errors.New("limit exceeded")
		exact := &cappedReader{r: strings.NewReader("12345"), remaining: 5, err: sentinel}
		got, err := io.ReadAll(exact)
		if err != nil || string(got) != "12345" {
			t.Fatalf("exact read = (%q, %v), want (%q, nil)", got, err, "12345")
		}
		over := &cappedReader{r: strings.NewReader("123456"), remaining: 5, err: sentinel}
		if _, err := io.ReadAll(over); !errors.Is(err, sentinel) {
			t.Fatalf("over read err = %v, want sentinel", err)
		}
	})
}

func TestRound56HTTPCrossOriginRedirectStripsCredentials(t *testing.T) {
	var (
		mu          sync.Mutex
		seenB       http.Header
		seenABounce http.Header
		seenSame    http.Header
	)

	var srvA *httptest.Server
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenB = r.Header.Clone()
		mu.Unlock()
		switch r.URL.Path {
		case "/final":
			_, _ = w.Write([]byte(`{"date":"2026-03-01","epg_data":[]}`))
		case "/bounce":
			http.Redirect(w, r, srvA.URL+"/after-bounce", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srvB.Close()

	srvA = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-b":
			http.Redirect(w, r, srvB.URL+"/final", http.StatusFound)
		case "/to-b-bounce":
			http.Redirect(w, r, srvB.URL+"/bounce", http.StatusFound)
		case "/after-bounce":
			mu.Lock()
			seenABounce = r.Header.Clone()
			mu.Unlock()
			_, _ = w.Write([]byte(`{"date":"2026-03-01","epg_data":[]}`))
		case "/same-1":
			http.Redirect(w, r, "/same-2", http.StatusFound)
		case "/same-2":
			mu.Lock()
			seenSame = r.Header.Clone()
			mu.Unlock()
			_, _ = w.Write([]byte(`{"date":"2026-03-01","epg_data":[]}`))
		case "/to-file":
			w.Header().Set("Location", "file:///etc/passwd")
			w.WriteHeader(http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srvA.Close()

	headers := map[string]string{
		"Authorization":       "Bearer top-secret",
		"Proxy-Authorization": "Basic cHJveHk6c2VjcmV0",
		"Cookie":              "session=abc123",
		"Cookie2":             "$Version=1",
		"Referer":             srvA.URL + "/private?token=xyz",
		"X-API-Key":           "secret-api-key",
		"Accept-Language":     "en-US",
	}

	assertStripped := func(t *testing.T, label string, h http.Header) {
		t.Helper()
		for _, k := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Cookie2", "Referer", "X-API-Key"} {
			if got := h.Get(k); got != "" {
				t.Fatalf("%s leaked header %s = %q", label, k, got)
			}
		}
		if got := h.Get("Accept-Language"); got != "en-US" {
			t.Fatalf("%s Accept-Language = %q, want en-US", label, got)
		}
	}

	// 1. Direct cross-origin redirect A -> B
	u, _ := parseEndpoint(srvA.URL + "/to-b")
	if _, err := fetchJSON(context.Background(), srvA.Client(), u, headers); err != nil {
		t.Fatalf("cross-origin fetchJSON: %v", err)
	}
	mu.Lock()
	hB := seenB
	mu.Unlock()
	assertStripped(t, "A->B", hB)

	// 2. Bounce redirect A -> B -> A must still strip credentials on return to A
	u, _ = parseEndpoint(srvA.URL + "/to-b-bounce")
	if _, err := fetchJSON(context.Background(), srvA.Client(), u, headers); err != nil {
		t.Fatalf("bounce fetchJSON: %v", err)
	}
	mu.Lock()
	hBounce := seenABounce
	mu.Unlock()
	assertStripped(t, "A->B->A", hBounce)

	// 3. Same-origin redirect A/same-1 -> A/same-2 preserves credentials
	u, _ = parseEndpoint(srvA.URL + "/same-1")
	if _, err := fetchJSON(context.Background(), srvA.Client(), u, headers); err != nil {
		t.Fatalf("same-origin fetchJSON: %v", err)
	}
	mu.Lock()
	hSame := seenSame
	mu.Unlock()
	if hSame.Get("Authorization") != "Bearer top-secret" || hSame.Get("Cookie") != "session=abc123" {
		t.Fatalf("same-origin redirect unexpectedly stripped credentials: %v", hSame)
	}

	// 4. Non-HTTP(S) redirect scheme rejected
	u, _ = parseEndpoint(srvA.URL + "/to-file")
	if _, err := fetchJSON(context.Background(), srvA.Client(), u, headers); err == nil {
		t.Fatalf("expected error for redirect to file:// scheme")
	}

	// 5. stripCredentialHeaders removes all origin-scoped headers without mutating input
	stripped := stripCredentialHeaders(headers)
	if len(stripped) != 1 || stripped["Accept-Language"] != "en-US" {
		t.Fatalf("stripCredentialHeaders = %v, want only Accept-Language", stripped)
	}
	if headers["Authorization"] != "Bearer top-secret" {
		t.Fatalf("stripCredentialHeaders mutated input map")
	}
	if got := stripCredentialHeaders(map[string]string{"Authorization": "x", "Referer": "y"}); got != nil {
		t.Fatalf("stripCredentialHeaders all-cred = %v, want nil", got)
	}
}

func TestRound56HTTPErrorScrubbingAndBodyClose(t *testing.T) {
	t.Run("nil endpoint", func(t *testing.T) {
		if _, err := openResponse(context.Background(), nil, nil, nil); err == nil {
			t.Fatalf("expected error for nil endpoint")
		}
	})

	t.Run("non-2xx closes body and hides credentials", func(t *testing.T) {
		body := &trackingReadCloser{Reader: strings.NewReader("unauthorized")}
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     make(http.Header),
					Body:       body,
				}, nil
			}),
		}
		u, _ := parseEndpoint("https://alice:s3cr3t@iptv.invalid/player_api.php?username=alice&password=s3cr3t&token=tok999")
		_, err := openResponse(context.Background(), client, u, nil)
		if err == nil || !strings.Contains(err.Error(), "HTTP 401") {
			t.Fatalf("err = %v, want HTTP 401", err)
		}
		if body.closed.Load() != 1 {
			t.Fatalf("body close count = %d, want 1", body.closed.Load())
		}
		for _, secret := range []string{"alice", "s3cr3t", "tok999", "password="} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked secret %q: %v", secret, err)
			}
		}
	})

	t.Run("nested url.Error and embedded URL secrets are scrubbed", func(t *testing.T) {
		sentinel := errors.New("proxy dial failed")
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				inner := fmt.Errorf("upstream https://alice:s3cr3t@iptv.invalid/player_api.php?username=alice&password=s3cr3t&token=tok999 and bad https://u:p@ss@bad.invalid/?k=secretval: %w", sentinel)
				return nil, &url.Error{
					Op:  "Get",
					URL: r.URL.String(),
					Err: &url.Error{
						Op:  "Dial",
						URL: r.URL.String(),
						Err: inner,
					},
				}
			}),
		}
		u, _ := parseEndpoint("https://alice:s3cr3t@iptv.invalid/player_api.php?username=alice&password=s3cr3t&token=tok999")
		_, err := openResponse(context.Background(), client, u, nil)
		if err == nil {
			t.Fatalf("expected error")
		}
		if !errors.Is(err, sentinel) {
			t.Fatalf("expected errors.Is(err, sentinel) == true, got %v", err)
		}
		for _, secret := range []string{"alice", "s3cr3t", "tok999", "password=", "p@ss", "secretval"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked secret %q: %v", secret, err)
			}
		}
	})

	t.Run("redirect error closes body and scrubs URL", func(t *testing.T) {
		body := &trackingReadCloser{Reader: strings.NewReader("redirecting")}
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"file:///etc/passwd"}},
					Body:       body,
				}, nil
			}),
		}
		u, _ := parseEndpoint("https://alice:s3cr3t@iptv.invalid/player_api.php?username=alice&password=s3cr3t")
		_, err := openResponse(context.Background(), client, u, nil)
		if err == nil {
			t.Fatalf("expected error for disallowed redirect scheme")
		}
		if body.closed.Load() == 0 {
			t.Fatalf("body was not closed on redirect error")
		}
		for _, secret := range []string{"alice", "s3cr3t", "password="} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("redirect error leaked secret %q: %v", secret, err)
			}
		}
	})

	t.Run("context cancellation preserved without leaking URL", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return nil, &url.Error{Op: "Get", URL: r.URL.String(), Err: r.Context().Err()}
			}),
		}
		u, _ := parseEndpoint("https://iptv.invalid/player_api.php?username=bob&password=topsecret")
		_, err := openResponse(ctx, client, u, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if strings.Contains(err.Error(), "topsecret") || strings.Contains(err.Error(), "bob") {
			t.Fatalf("canceled error leaked secret: %v", err)
		}
	})

	t.Run("corrupt gzip closes body", func(t *testing.T) {
		body := &trackingReadCloser{Reader: strings.NewReader("not-gzip")}
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Encoding": []string{"gzip"}},
					Body:       body,
				}, nil
			}),
		}
		u, _ := parseEndpoint("http://epg.invalid/gz")
		if _, err := openResponse(context.Background(), client, u, nil); err == nil {
			t.Fatalf("expected error for corrupt gzip")
		}
		if body.closed.Load() != 1 {
			t.Fatalf("body close count = %d, want 1", body.closed.Load())
		}
	})
}

func TestRound56DIYPSizeLimitAndMalformedPayloads(t *testing.T) {
	// Oversized JSON rejected directly in ParseDIYP.
	oversized := bytes.Repeat([]byte(" "), maxJSONBytes+1)
	if _, err := ParseDIYP(oversized, "2026-03-01"); err == nil || !strings.Contains(err.Error(), "16 MiB") {
		t.Fatalf("oversized ParseDIYP err = %v, want 16 MiB error", err)
	}

	// Oversized XMLTV still triggers errXMLTVResponse (for XMLTV fallback).
	oversizedXML := append([]byte("\ufeff  <tv>"), bytes.Repeat([]byte(" "), maxJSONBytes)...)
	if _, err := ParseDIYP(oversizedXML, "2026-03-01"); !errors.Is(err, errXMLTVResponse) {
		t.Fatalf("oversized XML ParseDIYP err = %v, want errXMLTVResponse", err)
	}

	badPayloads := []string{
		"",
		"   ",
		"{not-json",
		"null",
		"[]",
		`"hello"`,
		"123",
		"true",
		`{}`,
		`{"epg_data":null}`,
		`{"epg_data":{}}`,
		`{"epg_data":"oops"}`,
	}
	for _, raw := range badPayloads {
		if _, err := ParseDIYP([]byte(raw), "2026-03-01"); err == nil {
			t.Fatalf("ParseDIYP(%q) succeeded, want error", raw)
		}
	}

	// Rows with no usable date anywhere fail cleanly.
	if _, err := ParseDIYP([]byte(`{"epg_data":[{"start":"08:00","end":"09:00","title":"NoDate"}]}`), ""); err == nil {
		t.Fatalf("expected error when no usable date exists")
	}

	// All non-object rows with valid top-level date yield empty slice without false date error.
	progs, err := ParseDIYP([]byte(`{"date":"2026-03-01","epg_data":[null,123,"bad",[]]}`), "")
	if err != nil {
		t.Fatalf("ParseDIYP non-object rows err = %v, want nil", err)
	}
	if len(progs) != 0 {
		t.Fatalf("ParseDIYP non-object rows len = %d, want 0", len(progs))
	}

	// Mixed valid/null/non-string fields never leak raw JSON objects/arrays/bools into strings.
	mixed := `{
		"channel_name": {"nested":"bad"},
		"date": "2026-03-01",
		"epg_data": [
			null,
			42,
			{"start":"08:00","end":"09:00","title":null,"desc":{"raw":1}},
			{"start":"09:00","end":"10:00","title":"   ","desc":[1,2,3]},
			{"start":"10:00","end":"11:00","title":2026,"desc":true}
		]
	}`
	progs, err = ParseDIYP([]byte(mixed), "")
	if err != nil {
		t.Fatalf("ParseDIYP mixed err = %v", err)
	}
	if len(progs) != 3 {
		t.Fatalf("ParseDIYP mixed len = %d, want 3", len(progs))
	}
	if progs[0].ChannelName != "" || progs[0].Title != "" || progs[0].Desc != "" {
		t.Fatalf("progs[0] leaked non-string JSON: %+v", progs[0])
	}
	if progs[1].Title != "" || progs[1].Desc != "" {
		t.Fatalf("progs[1] leaked non-string JSON: %+v", progs[1])
	}
	if progs[2].Title != "2026" || progs[2].Desc != "" {
		t.Fatalf("progs[2] = %+v, want Title=2026 Desc=''", progs[2])
	}
}

func TestRound56DIYPDateTimezoneAndClockEdgeCases(t *testing.T) {
	// Nil zone defaults safely without panic.
	progs, err := parseDIYP([]byte(`{"date":"2026-03-01","epg_data":[{"start":"08:00","end":"09:00","title":"A"}]}`), "", nil)
	if err != nil || len(progs) != 1 || progs[0].Start.Location() != time.Local {
		t.Fatalf("nil zone parseDIYP = (%+v, %v)", progs, err)
	}

	tz := time.FixedZone("UTC+9", 9*3600)
	payload := `{
		"channel_name": "NHK",
		"date": "bad-top-date",
		"epg_data": [
			{"start": "23:30", "end": "00:15", "title": "Midnight Rollover"},
			{"start": "8:05", "end": "9:30:45", "title": "Single Digit Hour"},
			{"start": "00:00", "end": "24:00", "title": "Full Day"},
			{"start": "24:00", "end": "00:30", "title": "After Midnight"},
			{"date": "2026-03-05", "start": "12:00", "end": "13:00", "title": "Row Date Override"},
			{"date": "invalid-row-date", "start": "14:00", "end": "15:00", "title": "Fallback To Hint"},
			{"start": "25:99", "end": "26:00", "title": "Invalid1"},
			{"start": "24:01", "end": "24:30", "title": "Invalid2"},
			{"start": "12:60", "end": "13:00", "title": "Invalid3"},
			{"start": "-01:00", "end": "02:00", "title": "Invalid4"},
			{"start": "+08:00", "end": "09:00", "title": "Invalid5"},
			{"start": "08:5", "end": "09:00", "title": "Invalid6"},
			{"start": "008:00", "end": "09:00", "title": "Invalid7"},
			{"start": "08:00:60", "end": "09:00", "title": "Invalid8"},
			{"start": "08:00:00:00", "end": "09:00", "title": "Invalid9"},
			{"start": "", "end": "09:00", "title": "Invalid10"}
		]
	}`
	progs, err = parseDIYP([]byte(payload), "2026-03-01", tz)
	if err != nil {
		t.Fatalf("parseDIYP err = %v", err)
	}
	if len(progs) != 6 {
		t.Fatalf("parseDIYP len = %d, want 6; progs = %+v", len(progs), progs)
	}

	byTitle := make(map[string]Programme, len(progs))
	for _, p := range progs {
		if p.Start.Location() != tz || p.Stop.Location() != tz {
			t.Fatalf("programme %q lost timezone: %v / %v", p.Title, p.Start.Location(), p.Stop.Location())
		}
		byTitle[p.Title] = p
	}

	mr := byTitle["Midnight Rollover"]
	if !mr.Start.Equal(time.Date(2026, 3, 1, 23, 30, 0, 0, tz)) || !mr.Stop.Equal(time.Date(2026, 3, 2, 0, 15, 0, 0, tz)) {
		t.Fatalf("Midnight Rollover = %v -> %v", mr.Start, mr.Stop)
	}
	sd := byTitle["Single Digit Hour"]
	if !sd.Start.Equal(time.Date(2026, 3, 1, 8, 5, 0, 0, tz)) || !sd.Stop.Equal(time.Date(2026, 3, 1, 9, 30, 45, 0, tz)) {
		t.Fatalf("Single Digit Hour = %v -> %v", sd.Start, sd.Stop)
	}
	fd := byTitle["Full Day"]
	if !fd.Start.Equal(time.Date(2026, 3, 1, 0, 0, 0, 0, tz)) || !fd.Stop.Equal(time.Date(2026, 3, 2, 0, 0, 0, 0, tz)) {
		t.Fatalf("Full Day = %v -> %v", fd.Start, fd.Stop)
	}
	am := byTitle["After Midnight"]
	if !am.Start.Equal(time.Date(2026, 3, 2, 0, 0, 0, 0, tz)) || !am.Stop.Equal(time.Date(2026, 3, 2, 0, 30, 0, 0, tz)) {
		t.Fatalf("After Midnight = %v -> %v", am.Start, am.Stop)
	}
	ro := byTitle["Row Date Override"]
	if !ro.Start.Equal(time.Date(2026, 3, 5, 12, 0, 0, 0, tz)) {
		t.Fatalf("Row Date Override start = %v", ro.Start)
	}
	fb := byTitle["Fallback To Hint"]
	if !fb.Start.Equal(time.Date(2026, 3, 1, 14, 0, 0, 0, tz)) {
		t.Fatalf("Fallback To Hint start = %v", fb.Start)
	}
}

func TestRound56FetchDIYPEscapingAndErrors(t *testing.T) {
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		if r.URL.Path == "/fail" {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Encoding", "deflate")
		payload := []byte("\ufeff" + `{"epg_data":[{"start":"23:45","end":"00:15","title":"Late Show"}]}`)
		_, _ = w.Write(zlibBytes(t, payload))
	}))
	defer srv.Close()

	tz := time.FixedZone("UTC+8", 8*3600)
	day := time.Date(2026, 3, 15, 10, 0, 0, 0, tz)
	chName := "CCTV-5+ & 体育=1#live"
	progs, err := FetchDIYP(context.Background(), srv.Client(), srv.URL+"/api?token=sec123#frag", chName, day, nil)
	if err != nil {
		t.Fatalf("FetchDIYP error: %v", err)
	}
	if gotQuery.Get("ch") != chName {
		t.Fatalf("query ch = %q, want %q", gotQuery.Get("ch"), chName)
	}
	if gotQuery.Get("date") != "2026-03-15" {
		t.Fatalf("query date = %q, want 2026-03-15", gotQuery.Get("date"))
	}
	if gotQuery.Get("token") != "sec123" {
		t.Fatalf("query token = %q, want sec123", gotQuery.Get("token"))
	}
	if len(progs) != 1 || progs[0].ChannelName != chName || progs[0].Title != "Late Show" {
		t.Fatalf("FetchDIYP progs = %+v", progs)
	}

	// Non-2xx error must not leak token query param.
	_, err = FetchDIYP(context.Background(), srv.Client(), srv.URL+"/fail?token=supersecret", chName, day, nil)
	if err == nil || !strings.Contains(err.Error(), "HTTP 502") || strings.Contains(err.Error(), "supersecret") {
		t.Fatalf("FetchDIYP fail err = %v", err)
	}
}

func TestRound56XtreamSizeLimitAndMalformedPayloads(t *testing.T) {
	if _, err := ParseXtreamEPG(bytes.Repeat([]byte(" "), maxJSONBytes+1)); err == nil || !strings.Contains(err.Error(), "16 MiB") {
		t.Fatalf("oversized ParseXtreamEPG err = %v, want 16 MiB error", err)
	}

	badPayloads := []string{
		"",
		"{broken",
		"null",
		"[]",
		`"text"`,
		`{"user_info":{"auth":0}}`,
		`{"epg_listings":null}`,
		`{"epg_listings":{}}`,
		`{"epg_listings":"bad"}`,
	}
	for _, raw := range badPayloads {
		if _, err := ParseXtreamEPG([]byte(raw)); err == nil {
			t.Fatalf("ParseXtreamEPG(%q) succeeded, want error", raw)
		}
	}

	// Mixed non-object rows and non-string/null fields.
	mixed := `{
		"epg_listings": [
			null,
			123,
			"bad",
			[],
			{
				"start_timestamp": 1700000000,
				"stop_timestamp": 1700003600,
				"channel_id": null,
				"stream_id": 9988,
				"channel_name": {"bad": 1},
				"title": {"nested": true},
				"description": [1, 2]
			}
		]
	}`
	progs, err := ParseXtreamEPG([]byte(mixed))
	if err != nil {
		t.Fatalf("ParseXtreamEPG mixed err = %v", err)
	}
	if len(progs) != 1 {
		t.Fatalf("len = %d, want 1", len(progs))
	}
	if progs[0].ChannelID != "9988" || progs[0].ChannelName != "" || progs[0].Title != "" || progs[0].Desc != "" {
		t.Fatalf("progs[0] = %+v", progs[0])
	}
	if progs[0].StartRaw != "1700000000" || progs[0].StopRaw != "1700003600" {
		t.Fatalf("StartRaw/StopRaw = %q / %q", progs[0].StartRaw, progs[0].StopRaw)
	}
}

func TestRound56XtreamBase64UTF8AndTimestamps(t *testing.T) {
	cnTitle := base64.StdEncoding.EncodeToString([]byte("新闻联播"))
	rawUnpadded := base64.RawStdEncoding.EncodeToString([]byte("Evening News"))
	invalidUTF8B64 := base64.StdEncoding.EncodeToString([]byte{0xff, 0xfe, 0xfd})
	controlB64 := base64.StdEncoding.EncodeToString([]byte("bad\x00title"))

	if got := decodeXtreamText("  " + cnTitle + "  "); got != "新闻联播" {
		t.Fatalf("decodeXtreamText(cn) = %q", got)
	}
	if got := decodeXtreamText(rawUnpadded); got != "Evening News" {
		t.Fatalf("decodeXtreamText(raw) = %q", got)
	}
	if got := decodeXtreamText(invalidUTF8B64); got != invalidUTF8B64 {
		t.Fatalf("decodeXtreamText(invalidUTF8B64) = %q, want fallback", got)
	}
	if got := decodeXtreamText(controlB64); got != controlB64 {
		t.Fatalf("decodeXtreamText(controlB64) = %q, want fallback", got)
	}
	if got := decodeXtreamText("   "); got != "" {
		t.Fatalf("decodeXtreamText(spaces) = %q, want empty", got)
	}
	if got := decodeXtreamText("plain\xffbad"); !utf8.ValidString(got) || !strings.Contains(got, "\uFFFD") {
		t.Fatalf("decodeXtreamText(invalid utf8 plain) = %q", got)
	}

	payload := fmt.Sprintf(`{
		"epg_listings": [
			{
				"start_timestamp": "1700000000.5",
				"stop_timestamp": "1700003600.5",
				"channel_id": "ch1",
				"title": %q,
				"description": %q
			},
			{
				"start_timestamp": "0",
				"stop_timestamp": "1700003600",
				"title": "ZeroTS"
			},
			{
				"start_timestamp": "-500",
				"stop_timestamp": "1700003600",
				"title": "NegTS"
			},
			{
				"start_timestamp": "NaN",
				"stop_timestamp": "+Inf",
				"title": "NaNInf"
			},
			{
				"start_timestamp": "1700000000000",
				"stop_timestamp": "1700003600000",
				"title": "MillisOutOfRange"
			},
			{
				"start_timestamp": "0x1p30",
				"stop_timestamp": "0x1p31",
				"title": "HexFloatRejected"
			},
			{
				"start_timestamp": "1_700_000_000",
				"stop_timestamp": "1_700_003_600",
				"title": "UnderscoreRejected"
			},
			{
				"start_timestamp": "1700003600",
				"stop_timestamp": "1700000000",
				"title": "ReversedInterval"
			},
			{
				"start_timestamp": "99999999999999",
				"stop_timestamp": "99999999999999",
				"start": "2026-03-01 08:00:00",
				"end": "2026-03-01 09:00:00",
				"title": "ClockFallback"
			}
		]
	}`, cnTitle, rawUnpadded)

	progs, err := ParseXtreamEPG([]byte(payload))
	if err != nil {
		t.Fatalf("ParseXtreamEPG err = %v", err)
	}
	if len(progs) != 2 {
		t.Fatalf("ParseXtreamEPG len = %d, want 2; progs = %+v", len(progs), progs)
	}
	if progs[0].Title != "新闻联播" || progs[0].Desc != "Evening News" || progs[0].Start.UnixNano() != 1700000000500000000 {
		t.Fatalf("progs[0] = %+v", progs[0])
	}
	if progs[1].Title != "ClockFallback" {
		t.Fatalf("progs[1] = %+v, want ClockFallback", progs[1])
	}
}

func TestRound56FetchXtreamURLNormalizationAndCredScrubbing(t *testing.T) {
	if _, err := FetchXtreamEPG(context.Background(), nil, "http://host", "u", "p", "   ", nil); err == nil {
		t.Fatalf("expected error for missing stream ID")
	}
	for _, badURL := range []string{"", "ftp://host", "file:/etc/passwd", "http://host:99999"} {
		if _, err := FetchXtreamEPG(context.Background(), nil, badURL, "u", "p", "12", nil); err == nil {
			t.Fatalf("FetchXtreamEPG(%q) succeeded, want error", badURL)
		}
	}

	var (
		mu       sync.Mutex
		gotPath  string
		gotRaw   string
		gotQuery url.Values
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPath = r.URL.Path
		gotRaw = r.URL.EscapedPath()
		gotQuery = r.URL.Query()
		mu.Unlock()
		switch {
		case strings.Contains(r.URL.Path, "http500"):
			http.Error(w, "boom", http.StatusInternalServerError)
		case strings.Contains(r.URL.Path, "badjson"):
			_, _ = w.Write([]byte("<html>502</html>"))
		default:
			w.Header().Set("Content-Encoding", "deflate")
			_, _ = w.Write(rawFlateBytes(t, []byte(`{"epg_listings":[{"start_timestamp":1700000000,"stop_timestamp":1700003600,"title":"U2hvdw=="}]}`)))
		}
	}))
	defer srv.Close()

	// 1. Bare host:port without scheme + special-char credentials.
	bareHost := strings.TrimPrefix(srv.URL, "http://")
	user := "alice&role=admin"
	pass := "p@ss+word#123&x=y"
	progs, err := FetchXtreamEPG(context.Background(), srv.Client(), bareHost+"/my%20tv/", user, pass, "77", nil)
	if err != nil {
		t.Fatalf("FetchXtreamEPG bare host err: %v", err)
	}
	if len(progs) != 1 || progs[0].ChannelID != "77" || progs[0].Title != "Show" {
		t.Fatalf("progs = %+v", progs)
	}
	mu.Lock()
	if gotPath != "/my tv/player_api.php" || gotRaw != "/my%20tv/player_api.php" {
		t.Fatalf("path = %q (raw %q)", gotPath, gotRaw)
	}
	if gotQuery.Get("username") != user || gotQuery.Get("password") != pass || gotQuery.Get("action") != "get_simple_data_table" || gotQuery.Get("stream_id") != "77" {
		t.Fatalf("query = %v", gotQuery)
	}
	mu.Unlock()

	// 2. Existing /PLAYER_API.PHP/ suffix not duplicated; existing query credentials preserved when args empty.
	_, err = FetchXtreamEPG(context.Background(), srv.Client(), srv.URL+"/sub/PLAYER_API.PHP/?username=fromurl&password=urlpass", "", "", "88", nil)
	if err != nil {
		t.Fatalf("FetchXtreamEPG existing player_api.php err: %v", err)
	}
	mu.Lock()
	if gotPath != "/sub/PLAYER_API.PHP" || gotQuery.Get("username") != "fromurl" || gotQuery.Get("password") != "urlpass" {
		t.Fatalf("existing path/query = %q / %v", gotPath, gotQuery)
	}
	mu.Unlock()

	// 2b. Bare IPv6 literals (plain, with path, and with RFC 6874 zone ID) are bracketed cleanly.
	for _, tc := range []struct {
		name     string
		server   string
		wantHost string
		wantPath string
	}{
		{"bare ipv6", "2001:db8::1", "[2001:db8::1]", "/player_api.php"},
		{"bare ipv6 with path", "2001:db8::1/iptv/", "[2001:db8::1]", "/iptv/player_api.php"},
		{"bare ipv6 with zone", "fe80::1%en0", "[fe80::1%en0]", "/player_api.php"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotHost, gotReqPath string
			client := &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					gotHost = r.URL.Host
					gotReqPath = r.URL.Path
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"epg_listings":[{"start_timestamp":1700000000,"stop_timestamp":1700003600,"title":"SXB2Ng=="}]}`)),
					}, nil
				}),
			}
			progs, err := FetchXtreamEPG(context.Background(), client, tc.server, "u", "p", "9", nil)
			if err != nil {
				t.Fatalf("FetchXtreamEPG(%q) err = %v", tc.server, err)
			}
			if len(progs) != 1 || progs[0].Title != "Ipv6" {
				t.Fatalf("FetchXtreamEPG(%q) progs = %+v", tc.server, progs)
			}
			if gotHost != tc.wantHost || gotReqPath != tc.wantPath {
				t.Fatalf("FetchXtreamEPG(%q) request = host %q path %q, want %q %q", tc.server, gotHost, gotReqPath, tc.wantHost, tc.wantPath)
			}
		})
	}

	// 3. Non-2xx, malformed JSON, and transport errors never leak credentials.
	for _, tc := range []struct {
		name   string
		url    string
		client *http.Client
	}{
		{"http500", srv.URL + "/http500", srv.Client()},
		{"badjson", srv.URL + "/badjson", srv.Client()},
		{"transport", "http://iptv.invalid/api", &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return nil, &url.Error{Op: "Get", URL: r.URL.String(), Err: errors.New("connection reset")}
			}),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := FetchXtreamEPG(context.Background(), tc.client, tc.url, "secretUser", "secretPass!", "1", nil)
			if err == nil {
				t.Fatalf("expected error")
			}
			if strings.Contains(err.Error(), "secretUser") || strings.Contains(err.Error(), "secretPass") {
				t.Fatalf("error leaked credentials: %v", err)
			}
		})
	}
}

func TestRound56HybridScannerSecurityAndEdgeCases(t *testing.T) {
	t.Run("nil reader", func(t *testing.T) {
		if _, err := (HybridScanner{}).Parse(nil); err == nil {
			t.Fatalf("expected error for nil reader")
		}
	})

	t.Run("rejects plain and gzipped JSON payloads even with XML snippets inside strings", func(t *testing.T) {
		jsonWithXML := []byte(`{"date":"2026-03-01","epg_data":[{"start":"08:00","end":"09:00","title":"<channel id=\"c1\"><display-name>Fake</display-name></channel><programme start=\"20260301080000 +0000\" stop=\"20260301090000 +0000\" channel=\"c1\"><title>Fake</title></programme>"}]}`)
		if _, err := (HybridScanner{}).Parse(bytes.NewReader(jsonWithXML)); err == nil {
			t.Fatalf("expected HybridScanner.Parse to reject plain JSON payload")
		}
		if _, err := (HybridScanner{}).Parse(bytes.NewReader(gzipBytes(t, jsonWithXML))); err == nil {
			t.Fatalf("expected HybridScanner.Parse to reject gzipped JSON payload")
		}
	})

	t.Run("recovers damaged plain and gzipped XMLTV with directives, CDATA, entities, and invalid UTF-8", func(t *testing.T) {
		damaged := `<?xml version="1.0"?>
<!DOCTYPE tv [ <!ELEMENT tv ANY> ]>
<!-- ignored <programme start="20260301010000 +0000" stop="20260301020000 +0000" channel="bad"><title>Comment</title></programme> -->
<tv>
  <channel id=c1><display-name>CCTV &amp; 1</display-name></channel>
  <programme channel='c1' start="20260301080000 +0000" stop="20260301090000 +0000">
    <title><![CDATA[News <Live>]]>` + "\xff" + `</title>
    <desc>A < B &amp; C</desc>
  <programme channel="c1" start="20260301090000 +0000" stop="20260301100000 +0000">
    <title/>
    <title>Next Show</title>
  </programme>
  <unclosed-garbage`

		for _, tc := range []struct {
			name string
			data []byte
		}{
			{"plain", []byte(damaged)},
			{"gzip", gzipBytes(t, []byte(damaged))},
		} {
			t.Run(tc.name, func(t *testing.T) {
				guide, err := (HybridScanner{}).Parse(bytes.NewReader(tc.data))
				if err != nil {
					t.Fatalf("HybridScanner.Parse(%s) err = %v", tc.name, err)
				}
				if len(guide.Channels) != 1 || guide.Channels[0].ID != "c1" || guide.Channels[0].Names[0] != "CCTV & 1" {
					t.Fatalf("channels = %+v", guide.Channels)
				}
				progs := guide.ProgramsByChannel["c1"]
				if len(progs) != 2 {
					t.Fatalf("progs len = %d, want 2: %+v", len(progs), progs)
				}
				if !utf8.ValidString(progs[0].Title) || !strings.HasPrefix(progs[0].Title, "News <Live>") {
					t.Fatalf("progs[0].Title = %q", progs[0].Title)
				}
				if progs[0].Desc != "A < B & C" {
					t.Fatalf("progs[0].Desc = %q, want %q", progs[0].Desc, "A < B & C")
				}
				if progs[1].Title != "Next Show" {
					t.Fatalf("progs[1].Title = %q, want Next Show", progs[1].Title)
				}
			})
		}
	})

	t.Run("corrupt gzip stream returns error cleanly", func(t *testing.T) {
		corrupt := []byte{0x1f, 0x8b, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0xff, 0xff}
		if _, err := (HybridScanner{}).Parse(bytes.NewReader(corrupt)); err == nil {
			t.Fatalf("expected error for corrupt gzip")
		}
	})
}

func TestRound56ConcurrentFetchersRace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/diyp"):
			w.Header().Set("Content-Encoding", "deflate")
			_, _ = w.Write(zlibBytes(t, []byte(`{"date":"2026-03-01","epg_data":[{"start":"08:00","end":"09:00","title":"Morning"}]}`)))
		case strings.HasSuffix(r.URL.Path, "/player_api.php"):
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gzipBytes(t, []byte(`{"epg_listings":[{"start_timestamp":1700000000,"stop_timestamp":1700003600,"title":"TGl2ZQ=="}]}`)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	xmlBody := []byte(`<tv><channel id="c1"><display-name>C1</display-name></channel><programme channel="c1" start="20260301080000 +0000" stop="20260301090000 +0000"><title>Show</title></programme></tv>`)

	var wg sync.WaitGroup
	errCh := make(chan error, 30)
	for i := 0; i < 10; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			progs, err := FetchDIYP(context.Background(), srv.Client(), srv.URL+"/diyp", "CCTV 1", day, map[string]string{"Authorization": "Bearer x"})
			if err != nil || len(progs) != 1 {
				errCh <- fmt.Errorf("FetchDIYP: progs=%d err=%v", len(progs), err)
			}
		}()
		go func() {
			defer wg.Done()
			progs, err := FetchXtreamEPG(context.Background(), srv.Client(), srv.URL, "user", "pass", "101", nil)
			if err != nil || len(progs) != 1 || progs[0].Title != "Live" {
				errCh <- fmt.Errorf("FetchXtreamEPG: progs=%+v err=%v", progs, err)
			}
		}()
		go func() {
			defer wg.Done()
			guide, err := (HybridScanner{}).Parse(bytes.NewReader(xmlBody))
			if err != nil || len(guide.Channels) != 1 {
				errCh <- fmt.Errorf("HybridScanner: err=%v", err)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestRound56Review12UnicodeURLScrubbing(t *testing.T) {
	// Turkish 'İ' (U+0130, 2 UTF-8 bytes) lowercases to "i\u0307" (3 UTF-8 bytes),
	// which previously desynced byte offsets in redactURLsInText.
	inputs := []string{
		"İ https://alice:s3cr3t@iptv.invalid/epg?password=pw#frag",
		"İİİİİ HTTPS://bob:pass@host.invalid/p?token=tok123 İİİ http://u:p@other.invalid/?key=k9",
		"prefix İİİ without any url İİİ",
		"İİİ https://u:p@ss@bad.invalid/?secret=xyz.",
	}
	for _, in := range inputs {
		got := redactURLsInText(in)
		for _, leaked := range []string{"alice", "s3cr3t", "password=", "bob", "tok123", "key=k9", "p@ss", "secret=xyz"} {
			if strings.Contains(got, leaked) {
				t.Fatalf("redactURLsInText(%q) = %q, leaked %q", in, got, leaked)
			}
		}
		if !strings.Contains(got, "İ") {
			t.Fatalf("redactURLsInText(%q) = %q, lost Unicode content", in, got)
		}
	}
}

func TestRound56Review12ErrorScrubbingRelativeRedirectAndJoinedErrors(t *testing.T) {
	t.Run("relative redirect with query and bad percent escape is scrubbed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "/next?password=secret#%zz")
			w.WriteHeader(http.StatusFound)
		}))
		defer srv.Close()

		u, err := parseEndpoint(srv.URL + "/start?token=origtok")
		if err != nil {
			t.Fatalf("parseEndpoint: %v", err)
		}
		_, err = openResponse(context.Background(), srv.Client(), u, nil)
		if err == nil {
			t.Fatalf("expected redirect parse error")
		}
		for _, secret := range []string{"password=", "secret", "origtok"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked %q: %v", secret, err)
			}
		}
	})

	t.Run("relative path, userinfo punctuation, and isolated key-value secrets scrubbed", func(t *testing.T) {
		endpoint, _ := parseEndpoint("https://alice:p%40ss:1!@iptv.invalid/api?username=alice&password=p%40ss:1!")
		rawErr := errors.New(`redirect parse "/next?password=secret#%zz" and next?sid=s99#frag and alice:p@ss:1!@iptv.invalid/epg with token=tok777 pass=pw888`)
		scrubbed := scrubEPGError(rawErr, endpoint)
		for _, secret := range []string{"password=", "secret", "sid=s99", "frag", "p@ss:1!", "alice", "tok777", "pw888", "token=", "pass="} {
			if strings.Contains(scrubbed.Error(), secret) {
				t.Fatalf("scrubEPGError leaked %q: %v", secret, scrubbed)
			}
		}
	})

	t.Run("joined errors preserve sibling causes for errors.Is and errors.As", func(t *testing.T) {
		errPrimary := errors.New("primary transport failure")
		errSibling := errors.New("sibling diagnostic cause")
		urlErr := &url.Error{
			Op:  "Get",
			URL: "https://alice:topsecret@iptv.invalid/player_api.php?password=topsecret",
			Err: errPrimary,
		}
		joined := errors.Join(urlErr, errSibling)
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return nil, joined
			}),
		}
		u, _ := parseEndpoint("https://alice:topsecret@iptv.invalid/player_api.php?password=topsecret")
		_, err := openResponse(context.Background(), client, u, nil)
		if err == nil {
			t.Fatalf("expected error")
		}
		if !errors.Is(err, errPrimary) {
			t.Fatalf("lost primary cause in joined error: %v", err)
		}
		if !errors.Is(err, errSibling) {
			t.Fatalf("lost sibling cause in joined error: %v", err)
		}
		var gotURLErr *url.Error
		if !errors.As(err, &gotURLErr) {
			t.Fatalf("expected errors.As(*url.Error) to succeed")
		}
		for _, secret := range []string{"alice", "topsecret", "password="} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("joined error leaked %q: %v", secret, err)
			}
		}
	})
}

func TestRound56Review12DefaultTransportEmptyGzipBombCapped(t *testing.T) {
	emptyGzipMember := gzipBytes(t, nil)
	var sawAcceptEncoding atomic.Value
	var bytesWritten atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAcceptEncoding.Store(r.Header.Get("Accept-Encoding"))
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for i := 0; i < 4000; i++ {
			n, err := w.Write(emptyGzipMember)
			bytesWritten.Add(int64(n))
			if err != nil {
				return
			}
			if flusher != nil && i%16 == 0 {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	// Use default http.Transport (DisableCompression == false).
	u, err := parseEndpoint(srv.URL + "/empty-gzip-bomb")
	if err != nil {
		t.Fatalf("parseEndpoint: %v", err)
	}
	rc, err := openResponseWithLimits(context.Background(), srv.Client(), u, nil, 1024, 1024, errJSONResponseTooLarge)
	if err == nil {
		_, err = io.ReadAll(rc)
		_ = rc.Close()
	}
	if !errors.Is(err, errJSONResponseTooLarge) {
		t.Fatalf("err = %v, want errJSONResponseTooLarge", err)
	}
	ae, _ := sawAcceptEncoding.Load().(string)
	if !strings.Contains(ae, "gzip") || !strings.Contains(ae, "deflate") {
		t.Fatalf("Accept-Encoding = %q, want gzip and deflate", ae)
	}
}

func TestRound56Review12RedirectCookieJarAndURLUserIsolation(t *testing.T) {
	var (
		mu          sync.Mutex
		seenSame    http.Header
		seenB       http.Header
		seenABounce http.Header
	)

	var srvA *httptest.Server
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenB = r.Header.Clone()
		mu.Unlock()
		http.SetCookie(w, &http.Cookie{Name: "evil", Value: "from-b", Path: "/"})
		switch r.URL.Path {
		case "/final":
			_, _ = w.Write([]byte(`{"date":"2026-03-01","epg_data":[]}`))
		case "/bounce":
			// Redirect back to A with embedded URL.User to verify neither Basic auth nor cookies return.
			uA, _ := url.Parse(srvA.URL + "/after-bounce")
			uA.User = url.UserPassword("alice", "topsecret")
			http.Redirect(w, r, uA.String(), http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srvB.Close()

	srvA = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same-1":
			http.Redirect(w, r, "/same-2", http.StatusFound)
		case "/same-2":
			mu.Lock()
			seenSame = r.Header.Clone()
			mu.Unlock()
			_, _ = w.Write([]byte(`{"date":"2026-03-01","epg_data":[]}`))
		case "/to-b":
			uB, _ := url.Parse(srvB.URL + "/final")
			uB.User = url.UserPassword("alice", "topsecret")
			http.Redirect(w, r, uB.String(), http.StatusFound)
		case "/to-b-bounce":
			http.Redirect(w, r, srvB.URL+"/bounce", http.StatusFound)
		case "/after-bounce":
			mu.Lock()
			seenABounce = r.Header.Clone()
			mu.Unlock()
			_, _ = w.Write([]byte(`{"date":"2026-03-01","epg_data":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srvA.Close()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar.New: %v", err)
	}
	uASeed, _ := url.Parse(srvA.URL)
	jar.SetCookies(uASeed, []*http.Cookie{{Name: "session", Value: "jar-secret", Path: "/"}})

	client := srvA.Client()
	client.Jar = jar

	withCreds := func(raw string) *url.URL {
		u, err := parseEndpoint(raw)
		if err != nil {
			t.Fatalf("parseEndpoint(%q): %v", raw, err)
		}
		u.User = url.UserPassword("alice", "topsecret")
		return u
	}

	// Same-origin preserves jar cookie and Basic auth from URL.User.
	if _, err := fetchJSON(context.Background(), client, withCreds(srvA.URL+"/same-1"), nil); err != nil {
		t.Fatalf("same-origin fetchJSON: %v", err)
	}
	mu.Lock()
	if !strings.Contains(seenSame.Get("Cookie"), "session=jar-secret") || !strings.HasPrefix(seenSame.Get("Authorization"), "Basic ") {
		t.Fatalf("same-origin lost credentials: Cookie=%q Auth=%q", seenSame.Get("Cookie"), seenSame.Get("Authorization"))
	}
	mu.Unlock()

	// Cross-port redirect A -> B on same 127.0.0.1 host must NOT leak jar cookie or URL.User Basic auth.
	if _, err := fetchJSON(context.Background(), client, withCreds(srvA.URL+"/to-b"), nil); err != nil {
		t.Fatalf("cross-port A->B fetchJSON: %v", err)
	}
	mu.Lock()
	if seenB.Get("Cookie") != "" || seenB.Get("Authorization") != "" {
		t.Fatalf("A->B leaked credentials: Cookie=%q Auth=%q", seenB.Get("Cookie"), seenB.Get("Authorization"))
	}
	mu.Unlock()

	// Bounce A -> B -> A must NOT reattach jar cookie or URL.User Basic auth, and must ignore Set-Cookie from B.
	if _, err := fetchJSON(context.Background(), client, withCreds(srvA.URL+"/to-b-bounce"), nil); err != nil {
		t.Fatalf("bounce A->B->A fetchJSON: %v", err)
	}
	mu.Lock()
	if seenABounce.Get("Cookie") != "" || seenABounce.Get("Authorization") != "" {
		t.Fatalf("A->B->A reattached credentials: Cookie=%q Auth=%q", seenABounce.Get("Cookie"), seenABounce.Get("Authorization"))
	}
	mu.Unlock()

	for _, c := range jar.Cookies(uASeed) {
		if c.Name == "evil" {
			t.Fatalf("cross-origin Set-Cookie polluted jar: %+v", c)
		}
	}
}

func TestRound56Review12LargePrimitiveJSONArrayLowMemoryAndCap(t *testing.T) {
	// Near-16 MiB array of primitive numbers (~7.8M elements) must not allocate >1 GiB.
	const count = 7_500_000
	var diypBuf bytes.Buffer
	diypBuf.Grow(count*2 + 64)
	diypBuf.WriteString(`{"date":"2026-03-01","epg_data":[`)
	for i := 0; i < count; i++ {
		if i > 0 {
			diypBuf.WriteByte(',')
		}
		diypBuf.WriteByte('1')
	}
	diypBuf.WriteString(`]}`)

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	progs, err := ParseDIYP(diypBuf.Bytes(), "")
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("ParseDIYP large primitive array err = %v", err)
	}
	if len(progs) != 0 {
		t.Fatalf("ParseDIYP len = %d, want 0", len(progs))
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 64<<20 {
		t.Fatalf("ParseDIYP allocated %d bytes for primitive array, want <= 64 MiB", delta)
	}

	var xtreamBuf bytes.Buffer
	xtreamBuf.Grow(count*2 + 64)
	xtreamBuf.WriteString(`{"epg_listings":[`)
	for i := 0; i < count; i++ {
		if i > 0 {
			xtreamBuf.WriteByte(',')
		}
		xtreamBuf.WriteByte('1')
	}
	xtreamBuf.WriteString(`]}`)

	runtime.GC()
	runtime.ReadMemStats(&before)
	progs, err = ParseXtreamEPG(xtreamBuf.Bytes())
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("ParseXtreamEPG large primitive array err = %v", err)
	}
	if len(progs) != 0 {
		t.Fatalf("ParseXtreamEPG len = %d, want 0", len(progs))
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 64<<20 {
		t.Fatalf("ParseXtreamEPG allocated %d bytes for primitive array, want <= 64 MiB", delta)
	}

	// Exceeding maxParsedProgrammes returns errTooManyProgrammes cleanly in both parsers.
	var diypCap bytes.Buffer
	diypCap.WriteString(`{"date":"2026-03-01","epg_data":[`)
	for i := 0; i <= maxParsedProgrammes; i++ {
		if i > 0 {
			diypCap.WriteByte(',')
		}
		diypCap.WriteString(`{"start":"00:00","end":"00:01"}`)
	}
	diypCap.WriteString(`]}`)
	if _, err := ParseDIYP(diypCap.Bytes(), ""); !errors.Is(err, errTooManyProgrammes) {
		t.Fatalf("ParseDIYP over cap err = %v, want errTooManyProgrammes", err)
	}

	var xtreamCap bytes.Buffer
	xtreamCap.WriteString(`{"epg_listings":[`)
	for i := 0; i <= maxParsedProgrammes; i++ {
		if i > 0 {
			xtreamCap.WriteByte(',')
		}
		xtreamCap.WriteString(`{"start_timestamp":1,"stop_timestamp":2}`)
	}
	xtreamCap.WriteString(`]}`)
	if _, err := ParseXtreamEPG(xtreamCap.Bytes()); !errors.Is(err, errTooManyProgrammes) {
		t.Fatalf("ParseXtreamEPG over cap err = %v, want errTooManyProgrammes", err)
	}
}

func TestRound56Review12RedirectHopLimitAndSingleBodyClose(t *testing.T) {
	t.Run("permissive custom CheckRedirect cannot bypass 10-redirect cap", func(t *testing.T) {
		var hops atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hops.Add(1)
			http.Redirect(w, r, fmt.Sprintf("/hop/%d", n), http.StatusFound)
		}))
		defer srv.Close()

		client := srv.Client()
		client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return nil
		}
		u, _ := parseEndpoint(srv.URL + "/hop/0")
		_, err := openResponse(context.Background(), client, u, nil)
		if err == nil || !strings.Contains(err.Error(), "10 redirects") {
			t.Fatalf("err = %v, want stopped after 10 redirects", err)
		}
		if got := hops.Load(); got != 10 {
			t.Fatalf("server saw %d hops, want 10", got)
		}
	})

	t.Run("rejected redirect closes body exactly once", func(t *testing.T) {
		body := &trackingReadCloser{Reader: strings.NewReader("redirect")}
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"file:///etc/passwd"}},
					Body:       body,
				}, nil
			}),
		}
		u, _ := parseEndpoint("https://iptv.invalid/start")
		if _, err := openResponse(context.Background(), client, u, nil); err == nil {
			t.Fatalf("expected redirect error")
		}
		if got := body.closed.Load(); got != 1 {
			t.Fatalf("redirect body close count = %d, want 1", got)
		}
	})

	t.Run("custom RoundTripper returning non-nil resp and err closes body exactly once", func(t *testing.T) {
		body := &trackingReadCloser{Reader: strings.NewReader("partial")}
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       body,
				}, errors.New("transport failed")
			}),
		}
		u, _ := parseEndpoint("https://iptv.invalid/start")
		if _, err := openResponse(context.Background(), client, u, nil); err == nil {
			t.Fatalf("expected transport error")
		}
		if got := body.closed.Load(); got != 1 {
			t.Fatalf("transport error body close count = %d, want 1", got)
		}
	})
}

func TestRound56Review12CanonicalOriginIPv6ZoneAndPorts(t *testing.T) {
	equalPairs := [][2]string{
		{"http://[2001:0db8::1]/a", "http://[2001:DB8:0:0::1]/b"},
		{"http://[2001:0db8::1]:080/a", "http://[2001:db8::1]/b"},
		{"http://[FE80::0001%25en0]/a", "http://[fe80::1%25en0]:80/b"},
		{"http://EXAMPLE.COM:080/a", "http://example.com/b"},
		{"https://example.com:0443/a", "https://example.com/b"},
		{"http://example.com:08080/a", "http://example.com:8080/b"},
	}
	for _, pair := range equalPairs {
		a, b := canonicalOrigin(pair[0]), canonicalOrigin(pair[1])
		if a == "" || a != b {
			t.Fatalf("canonicalOrigin(%q)=%q != canonicalOrigin(%q)=%q", pair[0], a, pair[1], b)
		}
	}

	// RFC 6874 zone ID case is significant and must remain distinct.
	zLower := canonicalOrigin("http://[fe80::1%25en0]/a")
	zUpper := canonicalOrigin("http://[fe80::1%25EN0]/a")
	if zLower == "" || zUpper == "" || zLower == zUpper {
		t.Fatalf("expected distinct zone origins, got %q vs %q", zLower, zUpper)
	}

	for _, bad := range []string{"http://example.com:/a", "http://example.com:0/a", "http://example.com:70000/a", "http://example.com:abc/a"} {
		if got := canonicalOrigin(bad); got != "" {
			t.Fatalf("canonicalOrigin(%q) = %q, want empty", bad, got)
		}
	}
}

func TestRound56Review12MultiContentEncodingAndIdentityCap(t *testing.T) {
	payload := []byte(`{"date":"2026-03-01","epg_data":[{"start":"08:00","end":"09:00","title":"Layered"}]}`)
	layered := gzipBytes(t, rawFlateBytes(t, payload))

	t.Run("multi-header and comma-separated encodings decode in reverse order", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/multi-header":
				w.Header().Add("Content-Encoding", "deflate")
				w.Header().Add("Content-Encoding", "gzip")
				_, _ = w.Write(layered)
			case "/comma":
				w.Header().Set("Content-Encoding", "identity, deflate, gzip, identity")
				_, _ = w.Write(layered)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		for _, path := range []string{"/multi-header", "/comma"} {
			u, _ := parseEndpoint(srv.URL + path)
			got, err := fetchJSON(context.Background(), srv.Client(), u, nil)
			if err != nil {
				t.Fatalf("fetchJSON(%s) err = %v", path, err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("fetchJSON(%s) = %q, want %q", path, got, payload)
			}
		}
	})

	t.Run("unsupported and excessive encodings rejected and close body once", func(t *testing.T) {
		for _, headers := range [][]string{
			{"br"},
			{"gzip, br"},
			{"gzip", "gzip", "gzip", "gzip"},
		} {
			body := &trackingReadCloser{Reader: strings.NewReader("data")}
			client := &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Encoding": headers},
						Body:       body,
					}, nil
				}),
			}
			u, _ := parseEndpoint("http://epg.invalid/enc")
			if _, err := openResponse(context.Background(), client, u, nil); err == nil {
				t.Fatalf("expected error for Content-Encoding %v", headers)
			}
			if got := body.closed.Load(); got != 1 {
				t.Fatalf("body close count for %v = %d, want 1", headers, got)
			}
		}
	})

	t.Run("identity encoding enforces maxDecompressed cap", func(t *testing.T) {
		for _, enc := range []string{"", "identity"} {
			client := &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					h := make(http.Header)
					if enc != "" {
						h.Set("Content-Encoding", enc)
					}
					return &http.Response{
						StatusCode:    http.StatusOK,
						Header:        h,
						ContentLength: -1,
						Body:          io.NopCloser(strings.NewReader("0123456789abcdefX")),
					}, nil
				}),
			}
			u, _ := parseEndpoint("http://epg.invalid/identity")
			rc, err := openResponseWithLimits(context.Background(), client, u, nil, 1024, 16, errJSONResponseTooLarge)
			if err == nil {
				_, err = io.ReadAll(rc)
				_ = rc.Close()
			}
			if !errors.Is(err, errJSONResponseTooLarge) {
				t.Fatalf("identity(%q) err = %v, want errJSONResponseTooLarge", enc, err)
			}
		}
	})
}

func TestRound56Review12RawDeflateZlibLookalikeHeader(t *testing.T) {
	// Construct a valid RFC 1951 raw deflate stream whose first two bytes are 0x08 0x1d:
	// - (0x08*256 + 0x1d) % 31 == 0 and cmf&0x0f == 8, so zlib.NewReader accepts the header
	//   and only fails during Read.
	// - In raw deflate, 0x08 has BFINAL=0, BTYPE=00 (stored block; upper 5 bits ignored),
	//   LEN=0x001d (29 bytes), NLEN=0xffe2, followed by 29 literal bytes + a final stored block.
	part1 := []byte(`{"date":"2026-03-01","epg_dat`)
	if len(part1) != 0x1d {
		t.Fatalf("part1 len = %d, want 29", len(part1))
	}
	part2 := []byte(`a":[{"start":"08:00","end":"09:00","title":"RawFlate"}]}`)
	var raw bytes.Buffer
	// Non-final stored block with 0x08 header and LEN=0x001d (29).
	raw.Write([]byte{0x08, 0x1d, 0x00, 0xe2, 0xff})
	raw.Write(part1)
	// Final stored block with LEN=len(part2).
	n2 := uint16(len(part2))
	nlen2 := ^n2
	raw.Write([]byte{0x01, byte(n2), byte(n2 >> 8), byte(nlen2), byte(nlen2 >> 8)})
	raw.Write(part2)
	stream := raw.Bytes()

	// Sanity check: confirm zlib.NewReader actually succeeds on open and fails on Read.
	zr, err := zlib.NewReader(bytes.NewReader(stream))
	if err != nil {
		t.Fatalf("expected zlib.NewReader to accept lookalike header 0x08 0x1d, got err: %v", err)
	}
	if _, err := io.ReadAll(zr); err == nil {
		t.Fatalf("expected zlib ReadAll to fail on raw deflate payload")
	}
	_ = zr.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "deflate")
		_, _ = w.Write(stream)
	}))
	defer srv.Close()

	u, _ := parseEndpoint(srv.URL + "/raw-lookalike")
	got, err := fetchJSON(context.Background(), srv.Client(), u, nil)
	if err != nil {
		t.Fatalf("fetchJSON raw deflate lookalike err = %v", err)
	}
	want := append(append([]byte(nil), part1...), part2...)
	if !bytes.Equal(got, want) {
		t.Fatalf("fetchJSON = %q, want %q", got, want)
	}
}

func TestRound56Review12DIYPDSTMidnightShift(t *testing.T) {
	loc, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Skipf("America/Santiago tzdata unavailable: %v", err)
	}
	// Verify this date actually exhibits Go's midnight DST rollback when parsed at 00:00.
	if midnight := time.Date(2026, 9, 6, 0, 0, 0, 0, loc); midnight.Day() != 5 {
		t.Skipf("America/Santiago 2026-09-06 did not shift midnight on this tzdata (%v)", midnight)
	}

	payload := `{
		"channel_name": "TVN",
		"date": "2026-09-06",
		"epg_data": [
			{"start": "08:00", "end": "09:00", "title": "Morning"},
			{"start": "23:30", "end": "00:30", "title": "Late"}
		]
	}`
	progs, err := parseDIYP([]byte(payload), "", loc)
	if err != nil {
		t.Fatalf("parseDIYP DST err = %v", err)
	}
	if len(progs) != 2 {
		t.Fatalf("len = %d, want 2", len(progs))
	}
	if !progs[0].Start.Equal(time.Date(2026, 9, 6, 8, 0, 0, 0, loc)) || !progs[0].Stop.Equal(time.Date(2026, 9, 6, 9, 0, 0, 0, loc)) {
		t.Fatalf("Morning = %v -> %v, want 2026-09-06 08:00..09:00", progs[0].Start, progs[0].Stop)
	}
	if !progs[1].Start.Equal(time.Date(2026, 9, 6, 23, 30, 0, 0, loc)) || !progs[1].Stop.Equal(time.Date(2026, 9, 7, 0, 30, 0, 0, loc)) {
		t.Fatalf("Late = %v -> %v, want 2026-09-06 23:30..2026-09-07 00:30", progs[1].Start, progs[1].Stop)
	}
}

func TestRound56Review12XtreamSchemeInQueryAndEscapedPlayerAPI(t *testing.T) {
	cases := []struct {
		name        string
		serverURL   string
		wantHost    string
		wantRawPath string
		wantNext    string
	}{
		{
			name:        "bare ipv6 with scheme in query",
			serverURL:   "2001:db8::1/?next=http://foo",
			wantHost:    "[2001:db8::1]",
			wantRawPath: "/player_api.php",
			wantNext:    "http://foo",
		},
		{
			name:        "bare host with scheme in query",
			serverURL:   "iptv.invalid/sub?next=https://bar/x",
			wantHost:    "iptv.invalid",
			wantRawPath: "/sub/player_api.php",
			wantNext:    "https://bar/x",
		},
		{
			name:        "escaped player_api.php preserved without duplication",
			serverURL:   "http://iptv.invalid/sub/player_api%2Ephp",
			wantHost:    "iptv.invalid",
			wantRawPath: "/sub/player_api%2Ephp",
		},
		{
			name:        "escaped player_api.php with trailing slash preserved",
			serverURL:   "http://iptv.invalid/PLAYER_API%2ephp/",
			wantHost:    "iptv.invalid",
			wantRawPath: "/PLAYER_API%2ephp",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotHost, gotRawPath, gotNext string
			client := &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					gotHost = r.URL.Host
					gotRawPath = r.URL.EscapedPath()
					gotNext = r.URL.Query().Get("next")
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"epg_listings":[{"start_timestamp":1700000000,"stop_timestamp":1700003600,"title":"T0s="}]}`)),
					}, nil
				}),
			}
			progs, err := FetchXtreamEPG(context.Background(), client, tc.serverURL, "u", "p", "12", nil)
			if err != nil {
				t.Fatalf("FetchXtreamEPG(%q) err = %v", tc.serverURL, err)
			}
			if len(progs) != 1 || progs[0].Title != "OK" {
				t.Fatalf("progs = %+v", progs)
			}
			if gotHost != tc.wantHost || gotRawPath != tc.wantRawPath || gotNext != tc.wantNext {
				t.Fatalf("got host=%q rawPath=%q next=%q; want %q %q %q", gotHost, gotRawPath, gotNext, tc.wantHost, tc.wantRawPath, tc.wantNext)
			}
		})
	}
}

func TestRound56Review12XMLTVAndCacheRejectJSONAfterLargeWhitespace(t *testing.T) {
	pad := strings.Repeat(" \t\r\n", 256) // 1024 bytes of leading whitespace (>512 bytes)
	jsonWithXML := []byte(pad + "\ufeff" + pad + `{"date":"2026-03-01","epg_data":[{"start":"08:00","end":"09:00","title":"<channel id=\"c1\"><display-name>Fake</display-name></channel><programme start=\"20260301080000 +0000\" stop=\"20260301090000 +0000\" channel=\"c1\"><title>Fake</title></programme>"}]}`)

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"plain", jsonWithXML},
		{"gzip", gzipBytes(t, jsonWithXML)},
	} {
		t.Run("reject-"+tc.name, func(t *testing.T) {
			if _, err := ParseXMLTV(bytes.NewReader(tc.data)); !errors.Is(err, errDIYPResponse) {
				t.Fatalf("ParseXMLTV(%s) err = %v, want errDIYPResponse", tc.name, err)
			}
			if _, err := (HybridScanner{}).Parse(bytes.NewReader(tc.data)); err == nil {
				t.Fatalf("HybridScanner.Parse(%s) succeeded, want error", tc.name)
			}
			if _, err := readGuideResponse(bytes.NewReader(tc.data), time.Now()); !errors.Is(err, errDIYPResponse) {
				t.Fatalf("readGuideResponse(%s) err = %v, want errDIYPResponse", tc.name, err)
			}
		})
	}

	// Legitimate XMLTV with BOM + >512B whitespace + XML decl + comment + DOCTYPE works everywhere.
	validXML := []byte("\ufeff" + pad + `<?xml version="1.0" encoding="UTF-8"?>
<!-- header comment -->
<!DOCTYPE tv SYSTEM "xmltv.dtd">
<tv>
  <channel id="c1"><display-name>Channel 1</display-name></channel>
  <programme channel="c1" start="20260301080000 +0000" stop="20260301090000 +0000"><title>Valid Show</title></programme>
</tv>`)

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"plain", validXML},
		{"gzip", gzipBytes(t, validXML)},
	} {
		t.Run("accept-"+tc.name, func(t *testing.T) {
			if g, err := ParseXMLTV(bytes.NewReader(tc.data)); err != nil || len(g.ProgramsByChannel["c1"]) != 1 {
				t.Fatalf("ParseXMLTV(%s) = (%+v, %v)", tc.name, g, err)
			}
			if g, err := (HybridScanner{}).Parse(bytes.NewReader(tc.data)); err != nil || len(g.ProgramsByChannel["c1"]) != 1 {
				t.Fatalf("HybridScanner.Parse(%s) = (%+v, %v)", tc.name, g, err)
			}
			if g, err := readGuideResponse(bytes.NewReader(tc.data), time.Now()); err != nil || len(g.ProgramsByChannel["c1"]) != 1 {
				t.Fatalf("readGuideResponse(%s) = (%+v, %v)", tc.name, g, err)
			}
		})
	}
}

func TestRound56Review12HybridScannerDOCTYPECommentAndPI(t *testing.T) {
	feed := `<?xml version="1.0"?>
<!DOCTYPE tv [
  <!-- [ unmatched bracket and " quote inside comment -->
  <?pi [ unmatched bracket inside PI ?>
  <!ENTITY sample "[">
]>
<tv>
  <channel id="c1"><display-name>CCTV 1</display-name></channel>
  <programme channel="c1" start="20260301080000 +0000" stop="20260301090000 +0000">
    <title>Visible After DOCTYPE</title>
  </programme>
  <unclosed-trailing`

	g, err := (HybridScanner{}).Parse(strings.NewReader(feed))
	if err != nil {
		t.Fatalf("HybridScanner.Parse err = %v", err)
	}
	if len(g.Channels) != 1 || g.Channels[0].ID != "c1" {
		t.Fatalf("channels = %+v", g.Channels)
	}
	progs := g.ProgramsByChannel["c1"]
	if len(progs) != 1 || progs[0].Title != "Visible After DOCTYPE" {
		t.Fatalf("progs = %+v", progs)
	}

	g2, err := ParseXMLTV(strings.NewReader(feed))
	if err != nil {
		t.Fatalf("ParseXMLTV fallback err = %v", err)
	}
	if len(g2.ProgramsByChannel["c1"]) != 1 || g2.ProgramsByChannel["c1"][0].Title != "Visible After DOCTYPE" {
		t.Fatalf("ParseXMLTV progs = %+v", g2.ProgramsByChannel["c1"])
	}
}
