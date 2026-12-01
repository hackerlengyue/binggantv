package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/ojson"

	"binggantv/internal/model"
)

func TestXtreamCatchupZoneFixedOffsetsAndClockJitter(t *testing.T) {
	t.Run("fixed and named zones", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			want string
		}{
			{"UTC+8", "|+08:00"},
			{"UTC+08:00", "|+08:00"},
			{"GMT+08:00", "|+08:00"},
			{"GMT-5", "|-05:00"},
			{"+08:00", "|+08:00"},
			{"-0500", "|-05:00"},
			{"gmt+5:45", "|+05:45"},
			{"UTC", "|+00:00"},
			{"GMT", "|+00:00"},
			{"+14:00", "|+14:00"},
			{"UTC-14", "|-14:00"},
			{"+14:01", ""},
			{"GMT-15", ""},
			{"UTC+08:60", ""},
			{"UTC+08:7", ""},
			{"-0060", ""},
			{"UTC++8", ""},
			{"America/New_York", "|-04:00"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				info := ojson.Parse(fmt.Sprintf(`{"timezone":%q,"timestamp_now":1719792000}`, tc.name))
				if got := xtreamCatchupZone(info); got != tc.want {
					t.Fatalf("zone suffix = %q, want %q", got, tc.want)
				}
			})
		}
	})
	t.Run("timestamp inference", func(t *testing.T) {
		for _, tc := range []struct {
			offset int
			want   string
		}{
			{28800, "|+08:00"},
			{28801, "|+08:00"},
			{28799, "|+08:00"},
			{28805, "|+08:00"},
			{28795, "|+08:00"},
			{28806, ""},
			{28794, ""},
			{-18005, "|-05:00"},
			{-17995, "|-05:00"},
			{-18006, ""},
			{-17994, ""},
			{5, ":utc"},
			{-5, ":utc"},
			{6, ""},
			{-6, ""},
		} {
			t.Run(fmt.Sprint(tc.offset), func(t *testing.T) {
				const timestamp = 1719792000
				info := ojson.Parse(fmt.Sprintf(`{"timezone":"Unknown","timestamp_now":%d,"time_now":%d}`, timestamp, timestamp+tc.offset))
				if got := xtreamCatchupZone(info); got != tc.want {
					t.Fatalf("zone suffix = %q, want %q", got, tc.want)
				}
			})
		}
		info := ojson.Parse(`{"timezone":"Unknown","timestamp_now":1719792000,"time_now":"2024-07-01 07:59:59"}`)
		if got := xtreamCatchupZone(info); got != "|+08:00" {
			t.Errorf("zone suffix from formatted wall time = %q, want +08:00", got)
		}
	})
}

type wave6RoundTripFunc func(*http.Request) (*http.Response, error)

func (f wave6RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type wave6DownloadBody struct {
	read func([]byte) (int, error)
}

func (b wave6DownloadBody) Read(p []byte) (int, error) { return b.read(p) }
func (wave6DownloadBody) Close() error                 { return nil }

func TestDoWithBodyIdleTimeoutAndClose(t *testing.T) {
	for _, idle := range []time.Duration{0, -time.Second} {
		t.Run(idle.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com/playlist", nil)
				if err != nil {
					t.Fatal(err)
				}
				client := &http.Client{Transport: wave6RoundTripFunc(func(*http.Request) (*http.Response, error) {
					time.Sleep(time.Second)
					return &http.Response{Body: io.NopCloser(strings.NewReader("ok"))}, nil
				})}
				resp, err := DoWithBodyIdle(client, req, idle)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				got, err := io.ReadAll(resp.Body)
				if err != nil || string(got) != "ok" {
					t.Fatalf("body = %q, %v, want ok", got, err)
				}
			})
		})
	}

	for _, tc := range []struct {
		name         string
		readErr      error
		parentCancel bool
		want         error
	}{
		{"EOF at idle deadline", io.EOF, false, io.EOF},
		{"wrapped EOF at idle deadline", fmt.Errorf("read: %w", io.EOF), false, io.EOF},
		{"idle interruption", context.Canceled, false, context.DeadlineExceeded},
		{"parent cancellation at EOF", io.EOF, true, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.com/playlist", nil)
				if err != nil {
					t.Fatal(err)
				}
				client := &http.Client{Transport: wave6RoundTripFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{Body: wave6DownloadBody{read: func(p []byte) (int, error) {
						if tc.parentCancel {
							cancel()
						}
						<-r.Context().Done()
						return copy(p, "end"), tc.readErr
					}}}, nil
				})}
				resp, err := DoWithBodyIdle(client, req, time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				buf := make([]byte, 8)
				n, err := resp.Body.Read(buf)
				if err != tc.want || string(buf[:n]) != "end" {
					t.Fatalf("read = (%q, %v), want (end, %v)", buf[:n], err, tc.want)
				}
			})
		})
	}

	t.Run("close stops timer while read is pending", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com/playlist", nil)
			if err != nil {
				t.Fatal(err)
			}
			release := make(chan struct{})
			client := &http.Client{Transport: wave6RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{Body: wave6DownloadBody{read: func([]byte) (int, error) {
					<-release
					return 0, r.Context().Err()
				}}}, nil
			})}
			resp, err := DoWithBodyIdle(client, req, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := resp.Body.Read(make([]byte, 1))
				done <- err
			}()
			synctest.Wait()
			if err := resp.Body.Close(); err != nil {
				t.Error(err)
			}
			if resp.Body.(*idleResponseBody).timer.Stop() {
				t.Error("idle timer was still running after Close")
			}
			close(release)
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("pending read error = %v, want cancellation", err)
			}
		})
	})
}

func TestRefreshConfigInvalidOnlyOnNonCancellation(t *testing.T) {
	failure := errors.New("network failure")
	custom := errors.New("refresh superseded")
	for _, tc := range []struct {
		name        string
		cancelCause error
		transport   error
		invalid     bool
		wantInvalid bool
	}{
		{name: "wrapped cancellation", transport: fmt.Errorf("interrupted: %w", context.Canceled)},
		{name: "parent canceled with cause", cancelCause: custom, transport: failure},
		{name: "previously invalid", transport: context.Canceled, invalid: true, wantInvalid: true},
		{name: "network failure", transport: failure, wantInvalid: true},
		{name: "parse failure", wantInvalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			client := &http.Client{Transport: wave6RoundTripFunc(func(*http.Request) (*http.Response, error) {
				if tc.cancelCause != nil {
					cancel(tc.cancelCause)
				}
				if tc.transport != nil {
					return nil, tc.transport
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("<html>error</html>"))}, nil
			})}
			cfg := &model.Config{Type: model.ConfigTypeRemote, RemoteURL: "https://example.com/playlist", Invalid: tc.invalid}
			err := RefreshConfig(ctx, client, cfg, nil)
			wantErr := tc.transport
			if tc.cancelCause != nil {
				wantErr = tc.cancelCause
			}
			if err == nil || wantErr != nil && !errors.Is(err, wantErr) {
				t.Fatalf("refresh error = %v, want %v or parse failure", err, wantErr)
			}
			if cfg.Invalid != tc.wantInvalid {
				t.Errorf("Invalid = %v, want %v", cfg.Invalid, tc.wantInvalid)
			}
		})
	}
}
