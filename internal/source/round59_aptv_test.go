package source

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"kankan/internal/model"
)

// r59RoundTripFunc adapts a function to http.RoundTripper for retry tests.
type r59RoundTripFunc func(*http.Request) (*http.Response, error)

func (f r59RoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func r59OKResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// r59NoSleep makes retry tests deterministic and fast while still honoring cancellation.
func r59NoSleep(ctx context.Context, _ time.Duration) error { return ctx.Err() }

func TestRound59RetryingRoundTripperRetriesTransientGet(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"eof", io.EOF},
		{"unexpected eof", io.ErrUnexpectedEOF},
		{"connection reset errno", fmt.Errorf("read: %w", syscall.ECONNRESET)},
		{"connection reset text", errors.New("read tcp: connection reset by peer")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			rt := &retryingRoundTripper{
				base: r59RoundTripFunc(func(*http.Request) (*http.Response, error) {
					if attempts.Add(1) == 1 {
						return nil, tc.err
					}
					return r59OKResponse("ok"), nil
				}),
				backoff: []time.Duration{0},
				sleep:   r59NoSleep,
			}
			client := &http.Client{Transport: rt}
			resp, err := client.Get("http://retry.example/list.m3u")
			if err != nil {
				t.Fatalf("GET failed after retry: %v", err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if string(body) != "ok" || attempts.Load() != 2 {
				t.Fatalf("body=%q attempts=%d, want 2 attempts", body, attempts.Load())
			}
		})
	}
}

func TestRound59RetryingRoundTripperNeverRetriesNonIdempotentOrPermanentFailures(t *testing.T) {
	t.Run("post", func(t *testing.T) {
		var attempts atomic.Int32
		rt := &retryingRoundTripper{
			base: r59RoundTripFunc(func(*http.Request) (*http.Response, error) {
				attempts.Add(1)
				return nil, io.EOF
			}),
			backoff: []time.Duration{0, 0},
			sleep:   r59NoSleep,
		}
		if _, err := (&http.Client{Transport: rt}).Post("http://retry.example/upload", "text/plain", nil); err == nil {
			t.Fatal("POST unexpectedly succeeded")
		}
		if attempts.Load() != 1 {
			t.Fatalf("POST attempts = %d, want 1", attempts.Load())
		}
	})

	t.Run("context canceled", func(t *testing.T) {
		var attempts atomic.Int32
		rt := &retryingRoundTripper{
			base: r59RoundTripFunc(func(*http.Request) (*http.Response, error) {
				attempts.Add(1)
				return nil, context.Canceled
			}),
			backoff: []time.Duration{0, 0},
			sleep:   r59NoSleep,
		}
		_, err := (&http.Client{Transport: rt}).Get("http://retry.example/list.m3u")
		if !errors.Is(err, context.Canceled) || attempts.Load() != 1 {
			t.Fatalf("err=%v attempts=%d, want canceled after 1 attempt", err, attempts.Load())
		}
	})

	t.Run("http error response", func(t *testing.T) {
		var attempts atomic.Int32
		rt := &retryingRoundTripper{
			base: r59RoundTripFunc(func(*http.Request) (*http.Response, error) {
				attempts.Add(1)
				return &http.Response{StatusCode: http.StatusBadGateway, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("bad"))}, nil
			}),
			backoff: []time.Duration{0, 0},
			sleep:   r59NoSleep,
		}
		resp, err := (&http.Client{Transport: rt}).Get("http://retry.example/list.m3u")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway || attempts.Load() != 1 {
			t.Fatalf("status=%d attempts=%d, want a single 502 attempt", resp.StatusCode, attempts.Load())
		}
	})

	t.Run("tls certificate failure", func(t *testing.T) {
		var attempts atomic.Int32
		rt := &retryingRoundTripper{
			base: r59RoundTripFunc(func(*http.Request) (*http.Response, error) {
				attempts.Add(1)
				return nil, &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
			}),
			backoff: []time.Duration{0, 0},
			sleep:   r59NoSleep,
		}
		if _, err := (&http.Client{Transport: rt}).Get("https://retry.example/list.m3u"); err == nil {
			t.Fatal("certificate failure unexpectedly succeeded")
		}
		if attempts.Load() != 1 {
			t.Fatalf("certificate failure attempts = %d, want 1", attempts.Load())
		}
	})

	t.Run("already canceled request context", func(t *testing.T) {
		var attempts atomic.Int32
		rt := &retryingRoundTripper{
			base: r59RoundTripFunc(func(*http.Request) (*http.Response, error) {
				attempts.Add(1)
				return nil, io.EOF
			}),
			backoff: []time.Duration{0, 0},
			sleep:   r59NoSleep,
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://retry.example/list.m3u", nil)
		if _, err := rt.RoundTrip(req); err == nil {
			t.Fatal("canceled request unexpectedly succeeded")
		}
		if attempts.Load() != 1 {
			t.Fatalf("canceled request attempts = %d, want 1", attempts.Load())
		}
	})

	t.Run("retry budget exhausted", func(t *testing.T) {
		var attempts atomic.Int32
		rt := &retryingRoundTripper{
			base: r59RoundTripFunc(func(*http.Request) (*http.Response, error) {
				attempts.Add(1)
				return nil, io.EOF
			}),
			backoff: []time.Duration{0, 0},
			sleep:   r59NoSleep,
		}
		if _, err := (&http.Client{Transport: rt}).Get("http://retry.example/list.m3u"); !errors.Is(err, io.EOF) {
			t.Fatalf("err = %v, want io.EOF after budget", err)
		}
		if attempts.Load() != 3 {
			t.Fatalf("attempts = %d, want 3 (initial + 2 retries)", attempts.Load())
		}
	})
}

func TestRound59NewHTTPClientInstallsRetryingTransport(t *testing.T) {
	client, err := NewHTTPClient(time.Second, ProxyConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := client.Transport.(*retryingRoundTripper); !ok {
		t.Fatalf("Transport = %T, want *retryingRoundTripper", client.Transport)
	}
	if BaseHTTPTransport(client.Transport) == nil {
		t.Fatal("BaseHTTPTransport did not unwrap the pooled transport")
	}
	other, err := NewHTTPClient(9*time.Second, ProxyConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if client.Transport != other.Transport {
		t.Fatal("clients sharing a proxy policy did not share the retrying transport")
	}
}

// syscallECONNRESET is defined inline by tests that need the platform errno.

func TestRound59XtreamEPGKeysAndOutputFormat(t *testing.T) {
	newPanel := func(t *testing.T, formats string) *httptest.Server {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("action") {
			case "":
				fmt.Fprintf(w, `{"user_info":{"auth":1,"status":"Active","allowed_output_formats":%s}}`, formats)
			case "get_live_categories":
				_, _ = io.WriteString(w, `[{"category_id":"1","category_name":"央视"}]`)
			case "get_live_streams":
				_, _ = io.WriteString(w, `[{"stream_id":"7","name":"CCTV-1","category_id":"1","epg_channel_id":"cctv1.example"}]`)
			default:
				_, _ = io.WriteString(w, `[]`)
			}
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	t.Run("both formats default to ts and ids stay out of tvg-name", func(t *testing.T) {
		srv := newPanel(t, `["m3u8","ts"]`)
		x := &XtreamClient{ServerURL: srv.URL, Username: "u", Password: "p", Client: srv.Client()}
		res, err := x.FetchLive(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ch := res.Channels[0]
		if ch.URL() != srv.URL+"/live/u/p/7.ts" {
			t.Fatalf("URL = %q, want default .ts", ch.URL())
		}
		if ch[model.KeyTvgID] != "cctv1.example" || ch[model.KeyTvgName] != "CCTV-1" {
			t.Fatalf("EPG keys = id %q / name %q, want id only plus display name", ch[model.KeyTvgID], ch[model.KeyTvgName])
		}
	})

	t.Run("m3u8-only panel stays m3u8", func(t *testing.T) {
		srv := newPanel(t, `["m3u8"]`)
		x := &XtreamClient{ServerURL: srv.URL, Username: "u", Password: "p", Client: srv.Client()}
		res, err := x.FetchLive(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if got := res.Channels[0].URL(); got != srv.URL+"/live/u/p/7.m3u8" {
			t.Fatalf("URL = %q, want .m3u8 when ts is not allowed", got)
		}
	})

	t.Run("outputFormat metadata override", func(t *testing.T) {
		srv := newPanel(t, `["m3u8","ts"]`)
		x := &XtreamClient{ServerURL: srv.URL, Username: "u", Password: "p", Client: srv.Client(), OutputFormat: "m3u8"}
		res, err := x.FetchLive(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if got := res.Channels[0].URL(); got != srv.URL+"/live/u/p/7.m3u8" {
			t.Fatalf("URL = %q, want the m3u8 override", got)
		}
	})

	t.Run("refresh honors and preserves the override", func(t *testing.T) {
		srv := newPanel(t, `["m3u8","ts"]`)
		cfg := &model.Config{
			Type: model.ConfigTypeXtream, RemoteURL: srv.URL, Username: "u", Password: "p",
			MetaData: map[string]string{XtreamOutputFormatMetaKey: "m3u8"},
		}
		if err := RefreshConfig(t.Context(), srv.Client(), cfg, nil); err != nil {
			t.Fatal(err)
		}
		if got := cfg.Channels[0].URL(); got != srv.URL+"/live/u/p/7.m3u8" {
			t.Fatalf("URL = %q, want the metadata override to apply", got)
		}
		if cfg.MetaData[XtreamOutputFormatMetaKey] != "m3u8" {
			t.Fatal("outputFormat metadata was dropped by refresh")
		}
	})
}

func TestRound59XtreamErrorReasons(t *testing.T) {
	panel := func(t *testing.T, handler http.HandlerFunc) *httptest.Server {
		t.Helper()
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		return srv
	}
	account := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("action") == "" {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, body)
				return
			}
			_, _ = io.WriteString(w, `[]`)
		}
	}

	for _, tc := range []struct {
		name       string
		handler    http.HandlerFunc
		serverURL  string
		username   string
		password   string
		wantReason XtreamReason
		wantKind   model.ErrorKind
		wantStage  string
	}{
		{
			name: "invalid url", handler: account(http.StatusOK, `{}`), serverURL: "http://%zz",
			username: "u", password: "p", wantReason: XtreamReasonInvalidURL, wantKind: model.ErrKindValidation, wantStage: "account",
		},
		{
			name: "empty credentials", handler: account(http.StatusOK, `{}`),
			username: "", password: "", wantReason: XtreamReasonInvalidCredentials, wantKind: model.ErrKindValidation, wantStage: "account",
		},
		{
			name: "non-object account", handler: account(http.StatusOK, `[]`),
			username: "u", password: "p", wantReason: XtreamReasonInvalidJSON, wantKind: model.ErrKindInvalidContent, wantStage: "account",
		},
		{
			name: "missing user_info", handler: account(http.StatusOK, `{}`),
			username: "u", password: "p", wantReason: XtreamReasonAuthFailed, wantKind: model.ErrKindAuth, wantStage: "account",
		},
		{
			name: "rejected credentials", handler: account(http.StatusOK, `{"user_info":{"auth":0}}`),
			username: "u", password: "p", wantReason: XtreamReasonInvalidCredentials, wantKind: model.ErrKindAuth, wantStage: "account",
		},
		{
			name: "expired", handler: account(http.StatusOK, `{"user_info":{"auth":1,"status":"Expired"}}`),
			username: "u", password: "p", wantReason: XtreamReasonAccountExpired, wantKind: model.ErrKindExpired, wantStage: "account",
		},
		{
			name: "disabled", handler: account(http.StatusOK, `{"user_info":{"auth":1,"status":"Banned"}}`),
			username: "u", password: "p", wantReason: XtreamReasonAccountDisabled, wantKind: model.ErrKindDisabled, wantStage: "account",
		},
		{
			name: "empty response", handler: account(http.StatusOK, ``),
			username: "u", password: "p", wantReason: XtreamReasonEmptyResponse, wantKind: model.ErrKindInvalidContent, wantStage: "account",
		},
		{
			name: "unauthorized", handler: account(http.StatusUnauthorized, `no`),
			username: "u", password: "p", wantReason: XtreamReasonAuthFailed, wantKind: model.ErrKindAuth, wantStage: "account",
		},
		{
			name: "http status", handler: account(http.StatusInternalServerError, `no`),
			username: "u", password: "p", wantReason: XtreamReasonHTTPStatus, wantKind: model.ErrKindHTTPStatus, wantStage: "account",
		},
		{
			name: "incompatible channels", handler: func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Query().Get("action") {
				case "":
					_, _ = io.WriteString(w, `{"user_info":{"auth":1,"status":"Active"}}`)
				case "get_live_categories":
					_, _ = io.WriteString(w, `[]`)
				default:
					_, _ = io.WriteString(w, `{}`)
				}
			},
			username: "u", password: "p", wantReason: XtreamReasonIncompatibleData, wantKind: model.ErrKindInvalidContent, wantStage: "channels",
		},
		{
			name: "no live channels", handler: func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Query().Get("action") {
				case "":
					_, _ = io.WriteString(w, `{"user_info":{"auth":1,"status":"Active"}}`)
				case "get_live_categories":
					_, _ = io.WriteString(w, `[]`)
				default:
					_, _ = io.WriteString(w, `[]`)
				}
			},
			username: "u", password: "p", wantReason: XtreamReasonNoLiveChannels, wantKind: model.ErrKindZeroChannels, wantStage: "channels",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serverURL := tc.serverURL
			if serverURL == "" {
				serverURL = panel(t, tc.handler).URL
			}
			x := &XtreamClient{ServerURL: serverURL, Username: tc.username, Password: tc.password}
			_, err := x.FetchLive(t.Context())
			if err == nil {
				t.Fatal("FetchLive unexpectedly succeeded")
			}
			var xe *XtreamError
			if !errors.As(err, &xe) {
				t.Fatalf("error %T (%v) does not carry an XtreamReason", err, err)
			}
			if xe.Reason != tc.wantReason {
				t.Fatalf("Reason = %q, want %q", xe.Reason, tc.wantReason)
			}
			// Legacy SourceError discovery and fields stay intact.
			var se *model.SourceError
			if !errors.As(err, &se) || se.Kind != tc.wantKind || se.Stage != tc.wantStage {
				t.Fatalf("legacy SourceError = %+v, want kind %q stage %q", se, tc.wantKind, tc.wantStage)
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("error %v must not look canceled", err)
			}
		})
	}
}

func TestRound59XtreamConnectionRefusedReason(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()

	x := &XtreamClient{ServerURL: "http://" + addr, Username: "u", Password: "p", Client: &http.Client{Timeout: 3 * time.Second}}
	_, err = x.FetchLive(t.Context())
	var xe *XtreamError
	if !errors.As(err, &xe) {
		t.Fatalf("error %T (%v) does not carry an XtreamReason", err, err)
	}
	if xe.Reason != XtreamReasonOffline {
		t.Fatalf("Reason = %q, want %q", xe.Reason, XtreamReasonOffline)
	}
	var se *model.SourceError
	if !errors.As(err, &se) || se.Kind != model.ErrKindNetwork {
		t.Fatalf("legacy kind = %+v, want network", se)
	}
}

func TestRound59StalkerProfileSendsVideoOut(t *testing.T) {
	var profileQuery atomic.Value
	var handshakes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch q.Get("action") {
		case "handshake":
			handshakes.Add(1)
			_, _ = io.WriteString(w, `{"js":{"token":"tok-legacy"}}`)
		case "get_profile":
			profileQuery.Store(map[string][]string(q))
			_, _ = io.WriteString(w, `{"js":{"token":"tok-legacy"}}`)
		case "get_main_info":
			_, _ = io.WriteString(w, `{"js":{"phone":"2027-12-31"}}`)
		case "get_genres":
			_, _ = io.WriteString(w, `{"js":[]}`)
		case "get_all_channels":
			_, _ = io.WriteString(w, `{"js":{"data":[{"id":"9","name":"HBO","cmd":"ffmpeg http://cdn.local/9.ts"}]}}`)
		default:
			_, _ = io.WriteString(w, `{"js":{}}`)
		}
	}))
	t.Cleanup(srv.Close)

	sc := &StalkerClient{PortalURL: srv.URL + "/portal.php", MAC: "00:1A:79:00:00:59", Client: srv.Client()}
	res, err := sc.FetchLive(t.Context())
	if err != nil {
		t.Fatalf("FetchLive: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("channels = %d, want 1", len(res.Channels))
	}
	q, _ := profileQuery.Load().(map[string][]string)
	if got := q["video_out"]; len(got) != 1 || got[0] != "hdmi" {
		t.Fatalf("get_profile video_out = %v, want hdmi", got)
	}
	for key, want := range map[string]string{"hd": "1", "num_banks": "2", "auth_second_step": "1", "type": "stb"} {
		if got := q[key]; len(got) == 0 || got[0] != want {
			t.Fatalf("get_profile %s = %v, want %q", key, got, want)
		}
	}
	if handshakes.Load() != 1 {
		t.Fatalf("handshakes = %d, want the legacy handshake->profile order to remain single-shot", handshakes.Load())
	}
}

func TestRound59StalkerProfileFirstHandshakeCarriesToken(t *testing.T) {
	var mu sync.Mutex
	var handshakeTokens []string
	var tokenOnChannels string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch q.Get("action") {
		case "handshake":
			mu.Lock()
			handshakeTokens = append(handshakeTokens, q.Get("token"))
			first := len(handshakeTokens) == 1
			mu.Unlock()
			if first {
				_, _ = io.WriteString(w, `{"js":{"token":""}}`)
				return
			}
			_, _ = io.WriteString(w, `{"js":{"token":"final-tok"}}`)
		case "get_profile":
			_, _ = io.WriteString(w, `{"js":{"token":"prof-tok"}}`)
		case "get_main_info":
			_, _ = io.WriteString(w, `{"js":{"phone":"2027-12-31"}}`)
		case "get_genres":
			_, _ = io.WriteString(w, `{"js":[]}`)
		case "get_all_channels":
			tokenOnChannels = q.Get("token")
			_, _ = io.WriteString(w, `{"js":{"data":[{"id":"9","name":"HBO","cmd":"ffmpeg http://cdn.local/9.ts"}]}}`)
		default:
			_, _ = io.WriteString(w, `{"js":{}}`)
		}
	}))
	t.Cleanup(srv.Close)

	sc := &StalkerClient{PortalURL: srv.URL + "/portal.php", MAC: "00:1A:79:00:00:60", Client: srv.Client()}
	if _, err := sc.FetchLive(t.Context()); err != nil {
		t.Fatalf("FetchLive: %v", err)
	}
	mu.Lock()
	tokens := append([]string(nil), handshakeTokens...)
	mu.Unlock()
	if len(tokens) != 2 {
		t.Fatalf("handshakes = %v, want the profile token to trigger one follow-up handshake", tokens)
	}
	if tokens[0] == "prof-tok" {
		t.Fatalf("first handshake unexpectedly carried the profile token: %v", tokens)
	}
	if tokens[1] != "prof-tok" {
		t.Fatalf("follow-up handshake token = %q, want prof-tok", tokens[1])
	}
	if tokenOnChannels != "final-tok" {
		t.Fatalf("channel request token = %q, want final-tok from the follow-up handshake", tokenOnChannels)
	}
}
