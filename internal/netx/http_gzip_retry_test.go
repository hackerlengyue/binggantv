package netx

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type netxRecordingBody struct {
	io.Reader
	closed *bool
}

func (b *netxRecordingBody) Close() error {
	*b.closed = true
	return nil
}

func netxResponse(status int, body io.Reader, closed *bool) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       &netxRecordingBody{Reader: body, closed: closed},
	}
}

// TestFetchFullGzipHLSOrBodylessReturnsBodylessResponses pins the retry
// contract used by the proxy handler: a supported bodyless status must reach
// the caller with its body untouched instead of being closed and dropped, so
// the handler can mirror the status without forwarding content.
func TestFetchFullGzipHLSOrBodylessReturnsBodylessResponses(t *testing.T) {
	for _, status := range []int{
		http.StatusNoContent,
		http.StatusResetContent,
		http.StatusNotModified,
	} {
		closed := false
		resp := FetchFullGzipHLSOrBodyless(func() (*http.Response, error) {
			return netxResponse(status, strings.NewReader("body"), &closed), nil
		})
		if resp == nil {
			t.Fatalf("status %d: bodyless retry was dropped", status)
		}
		if resp.StatusCode != status {
			t.Fatalf("status = %d, want %d", resp.StatusCode, status)
		}
		if closed {
			t.Fatalf("status %d: bodyless retry was closed before the caller could mirror it", status)
		}
		_ = resp.Body.Close()
		if !closed {
			t.Fatalf("status %d: caller close did not reach the response body", status)
		}
	}
}

// TestFetchFullGzipHLSOrBodylessRejectsInformationalResponses is the regression
// for mirroring a 1xx as a plain bodyless response: a 101 Switching Protocols
// (and every other interim status) was handed to the caller, which emitted the
// status downstream without forwarding its Upgrade headers or switching the
// protocol. Informational responses are now closed and dropped so the handler
// fails closed.
func TestFetchFullGzipHLSOrBodylessRejectsInformationalResponses(t *testing.T) {
	for _, status := range []int{
		http.StatusContinue,
		http.StatusSwitchingProtocols,
		http.StatusEarlyHints,
	} {
		closed := false
		resp := FetchFullGzipHLSOrBodyless(func() (*http.Response, error) {
			return netxResponse(status, strings.NewReader("upgrade"), &closed), nil
		})
		if resp != nil {
			t.Fatalf("status %d: informational retry was returned (%+v), want nil", status, resp)
		}
		if !closed {
			t.Fatalf("status %d: rejected informational retry body was not closed", status)
		}
	}
	if !IsInformationalStatus(http.StatusSwitchingProtocols) ||
		IsInformationalStatus(http.StatusNoContent) || IsInformationalStatus(http.StatusOK) {
		t.Fatal("IsInformationalStatus does not match the 1xx range")
	}
}

// TestFetchFullGzipHLSDiscardsBodylessResponses keeps the older contract for
// callers that expect a manifest or nothing: a bodyless retry stays nil and its
// body is closed.
func TestFetchFullGzipHLSDiscardsBodylessResponses(t *testing.T) {
	closed := false
	resp := FetchFullGzipHLS(func() (*http.Response, error) {
		return netxResponse(http.StatusResetContent, strings.NewReader("body"), &closed), nil
	})
	if resp != nil {
		t.Fatalf("FetchFullGzipHLS returned a %d response, want nil", resp.StatusCode)
	}
	if !closed {
		t.Fatal("discarded bodyless retry was not closed")
	}
}

// TestIsInitialPartialResponseRejectsAmbiguousContentRange is the regression
// for duplicate Content-Range fields and non-HTTP whitespace: only a single,
// strictly valid field value starting at byte zero may select the compressed
// range inspection.
func TestIsInitialPartialResponseRejectsAmbiguousContentRange(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []string
		want   bool
	}{
		{"zero start", []string{"bytes 0-511/1024"}, true},
		{"ows padded zero start", []string{" bytes 0-511/1024\t"}, true},
		{"missing", nil, false},
		{"non-zero start", []string{"bytes 1-511/1024"}, false},
		{"unsatisfied", []string{"bytes */1024"}, false},
		{"duplicate non-zero first", []string{"bytes 1-31/64", "bytes 0-30/64"}, false},
		{"duplicate zero first", []string{"bytes 0-30/64", "bytes 1-31/64"}, false},
		{"trailing NBSP", []string{"bytes 0-511/1024 "}, false},
		{"leading NBSP", []string{" bytes 0-511/1024"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: http.StatusPartialContent, Header: make(http.Header)}
			for _, value := range tc.values {
				resp.Header.Add("Content-Range", value)
			}
			if got := isInitialPartialResponse(resp); got != tc.want {
				t.Fatalf("isInitialPartialResponse(%q) = %v, want %v", tc.values, got, tc.want)
			}
		})
	}
	if isInitialPartialResponse(&http.Response{StatusCode: http.StatusOK, Header: make(http.Header)}) {
		t.Fatal("a 200 response was treated as an initial partial response")
	}
}
