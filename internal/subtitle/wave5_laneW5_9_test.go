package subtitle

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type w59RoundTripFunc func(*http.Request) (*http.Response, error)

func (f w59RoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestHTTP503RetryAfterCooldownAppliesProviderWide(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		prevClient := translationHTTPClient
		t.Cleanup(func() { translationHTTPClient = prevClient })
		translationHTTPClient = &http.Client{Transport: w59RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				h := make(http.Header)
				h.Set("Retry-After", "5")
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     h,
					Body:       io.NopCloser(strings.NewReader("service overloaded")),
					Request:    req,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"result":"ok"}`)),
				Request:    req,
			}, nil
		})}

		tr := NewTranslator(TranslatorConfig{
			Provider:           ProviderMTranServer,
			MTranCustom:        true,
			MTranServerBaseURL: "https://translate.example.com",
		})

		if _, err := tr.Translate(t.Context(), "caption one", nil, MediaContext{}); err == nil || !strings.Contains(err.Error(), "503") {
			t.Fatalf("first 503 error = %v", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls after first 503 = %d, want 1", got)
		}

		// A distinct caption must respect the provider-wide Retry-After cooldown.
		if _, err := tr.Translate(t.Context(), "caption two", nil, MediaContext{}); !errors.Is(err, ErrTranslationRecentlyFailed) {
			t.Fatalf("distinct caption during 503 Retry-After cooldown = %v, want ErrTranslationRecentlyFailed", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("distinct caption bypassed 503 Retry-After cooldown: calls = %d, want 1", got)
		}

		// Still blocked before the 5s Retry-After window expires.
		time.Sleep(4 * time.Second)
		if _, err := tr.Translate(t.Context(), "caption three", nil, MediaContext{}); !errors.Is(err, ErrTranslationRecentlyFailed) {
			t.Fatalf("caption before cooldown expiry = %v, want ErrTranslationRecentlyFailed", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls before cooldown expiry = %d, want 1", got)
		}

		// After the 5s Retry-After window elapses, distinct captions resume.
		time.Sleep(time.Second)
		got, err := tr.Translate(t.Context(), "caption two", nil, MediaContext{})
		if err != nil || got != "ok" {
			t.Fatalf("after 503 Retry-After expiry = (%q, %v), want (\"ok\", nil)", got, err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("calls after cooldown expiry = %d, want 2", got)
		}
	})
}

func TestHTTP503WithoutRetryAfterDoesNotTripProviderBreaker(t *testing.T) {
	var calls atomic.Int32
	prevClient := translationHTTPClient
	t.Cleanup(func() { translationHTTPClient = prevClient })
	translationHTTPClient = &http.Client{Transport: w59RoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("transient 503")),
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"result":"recovered"}`)),
			Request:    req,
		}, nil
	})}

	tr := NewTranslator(TranslatorConfig{
		Provider:           ProviderMTranServer,
		MTranCustom:        true,
		MTranServerBaseURL: "https://translate.example.com",
	})
	if _, err := tr.Translate(t.Context(), "first line", nil, MediaContext{}); err == nil {
		t.Fatal("expected initial 503 failure")
	}
	got, err := tr.Translate(t.Context(), "second line", nil, MediaContext{})
	if err != nil || got != "recovered" || calls.Load() != 2 {
		t.Fatalf("distinct caption after plain 503 = (%q, %v, calls=%d)", got, err, calls.Load())
	}
}

func TestBreakerDelayBoundsRetryAfter(t *testing.T) {
	err := &TranslationRequestError{
		StatusCode: http.StatusServiceUnavailable,
		RetryAfter: 24 * time.Hour,
	}
	if !breakerTripsOn(err) {
		t.Fatal("503 with positive RetryAfter must trip breaker")
	}
	if got := breakerDelay(err, 1); got != maxRetryAfter {
		t.Fatalf("breakerDelay = %v, want bounded %v", got, maxRetryAfter)
	}
}

func TestParseRetryAfterSaturatesOverflowingDelaySeconds(t *testing.T) {
	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	for _, value := range []string{
		"99999999999999999999999999",
		"99999999999999999999999999999999999999999999999999999999999999999999",
	} {
		if got := parseRetryAfter(value, now); got != maxRetryAfter {
			t.Errorf("parseRetryAfter(%q) = %v, want saturation to %v", value, got, maxRetryAfter)
		}
	}
	if got := parseRetryAfter("5", now); got != 5*time.Second {
		t.Errorf("parseRetryAfter(\"5\") = %v, want 5s", got)
	}
	for _, invalid := range []string{"+5", "-5", "+0", "-0", "+99999999999999999999999999", "99999999999999999999999999x"} {
		if got := parseRetryAfter(invalid, now); got != 0 {
			t.Errorf("parseRetryAfter(%q) = %v, want 0", invalid, got)
		}
	}
}

func TestHTTP503MalformedSignedRetryAfterDoesNotTripProviderBreaker(t *testing.T) {
	for _, header := range []string{"+5", "-5"} {
		t.Run(header, func(t *testing.T) {
			var calls atomic.Int32
			prevClient := translationHTTPClient
			t.Cleanup(func() { translationHTTPClient = prevClient })
			translationHTTPClient = &http.Client{Transport: w59RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					h := make(http.Header)
					h.Set("Retry-After", header)
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Header:     h,
						Body:       io.NopCloser(strings.NewReader("bad retry-after")),
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"result":"ok"}`)),
					Request:    req,
				}, nil
			})}

			tr := NewTranslator(TranslatorConfig{
				Provider:           ProviderMTranServer,
				MTranCustom:        true,
				MTranServerBaseURL: "https://translate.example.com",
			})
			if _, err := tr.Translate(t.Context(), "first line", nil, MediaContext{}); err == nil {
				t.Fatal("expected initial 503 failure")
			}
			got, err := tr.Translate(t.Context(), "second line", nil, MediaContext{})
			if err != nil || got != "ok" || calls.Load() != 2 {
				t.Fatalf("distinct caption after 503 Retry-After %q = (%q, %v, calls=%d), want breaker closed", header, got, err, calls.Load())
			}
		})
	}
}
