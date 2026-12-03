package source

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/model"
)

func TestSecStalkerResolveStalkerLinkRejectsRestrictedHosts(t *testing.T) {
	const endpoint = "http://portal.example:8080/portal.php"

	rejected := []struct {
		name string
		link string
	}{
		{"loopback", "//127.0.0.1/sample.ts"},
		{"private IP", "//192.168.1.1/sample.ts"},
		{"link local", "//169.254.0.1/sample.ts"},
		{"metadata service", "//169.254.169.254/sample.ts"},
		{"unspecified", "//0.0.0.0/sample.ts"},
		{"multicast", "//224.0.0.1/sample.ts"},
		{"ULA", "//[fd00::1]/sample.ts"},
		{"backslash-prefixed host", `/\cdn.example/sample.ts`},
		{"NAT64 of loopback", "//[64:ff9b::7f00:1]/x"},
		{"NAT64 of metadata", "//[64:ff9b::a9fe:a9fe]/x"},
		{"6to4 of loopback", "//[2002:7f00:1::]/x"},
		{"6to4 of metadata", "//[2002:a9fe:a9fe::]/x"},
		{"Teredo of loopback", "//[2001:0:0:0:0:0:80ff:fffe]/x"},
		{"local NAT64 with private suffix", "//[64:ff9b:1::a00:1]/x"},
		{"local NAT64 with public suffix", "//[64:ff9b:1::808:808]/x"},
		{"IPv4-compatible loopback", "//[::127.0.0.1]/x"},
		{"IPv4-compatible loopback with zone", "//[::127.0.0.1%25en0]/x"},
		{"cloud metadata hostname", "//metadata.google.internal/x"},
		{"cloud metadata hostname with root dot", "//metadata.google.internal./x"},
		{"instance data hostname", "//instance-data/x"},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveStalkerLink(tc.link, endpoint); got != "" {
				t.Fatalf("resolveStalkerLink(%q) = %q, want \"\"", tc.link, got)
			}
		})
	}
}

func TestSecStalkerResolveStalkerLinkKeepsPortalPaths(t *testing.T) {
	tests := []struct {
		name     string
		link     string
		endpoint string
		want     string
	}{
		{
			name:     "root-relative stream path",
			link:     "/live/1.ts",
			endpoint: "http://portal.example:8080/portal.php",
			want:     "http://portal.example:8080/live/1.ts",
		},
		{
			name:     "root-relative stream path with query",
			link:     "/live/1.ts?token=abc",
			endpoint: "http://portal.example:8080/portal.php",
			want:     "http://portal.example:8080/live/1.ts?token=abc",
		},
		{
			name:     "public scheme-relative CDN",
			link:     "//cdn.example/live/1.ts",
			endpoint: "http://portal.example:8080/portal.php",
			want:     "http://cdn.example/live/1.ts",
		},
		{
			name:     "scheme-relative stream on private portal host",
			link:     "//192.168.1.1/live/1.ts",
			endpoint: "http://192.168.1.1:8080/portal.php",
			want:     "http://192.168.1.1/live/1.ts",
		},
		{
			name:     "absolute URL passes through untouched",
			link:     "http://cdn.example/live/1.ts",
			endpoint: "http://portal.example:8080/portal.php",
			want:     "http://cdn.example/live/1.ts",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveStalkerLink(tc.link, tc.endpoint); got != tc.want {
				t.Fatalf("resolveStalkerLink(%q) = %q, want %q", tc.link, got, tc.want)
			}
		})
	}
}

// TestSecStalkerResolveStalkerLinkStillRejectsSystemDirs guards the earlier rule
// the new origin checks sit next to: local file-system paths from MAG commands
// stay out of the portal's HTTP URL space.
func TestSecStalkerResolveStalkerLinkStillRejectsSystemDirs(t *testing.T) {
	const endpoint = "http://portal.example:8080/portal.php"
	for _, dir := range []string{"/dev", "/etc", "/proc", "/sys", "/tmp", "/var/tmp", "/private/tmp"} {
		for _, link := range []string{dir, dir + "/sample.ts", dir + "/sub/file.list"} {
			if got := resolveStalkerLink(link, endpoint); got != "" {
				t.Fatalf("resolveStalkerLink(%q) = %q, want \"\"", link, got)
			}
		}
	}
}

// TestStalkerProfileAuthFailureSurfacesAuthError is the CD-6 regression: a
// portal that issues a handshake token but rejects the blocked MAC on
// get_profile must fail the session with ErrKindAuth instead of pretending the
// portal has no channels.
func TestStalkerProfileAuthFailureSurfacesAuthError(t *testing.T) {
	var catalogueRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		switch {
		case query.Get("action") == "handshake":
			_, _ = io.WriteString(w, `{"js":{"token":"handshake-token"}}`)
		case query.Get("metrics") != "":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			catalogueRequests.Add(1)
			http.Error(w, "catalogue must not be fetched", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	client := &StalkerClient{PortalURL: srv.URL + "/portal.php", MAC: "00:1A:79:11:22:33", Client: srv.Client()}
	_, err := client.FetchLive(context.Background())
	var sourceErr *model.SourceError
	if !errors.As(err, &sourceErr) || sourceErr.Kind != model.ErrKindAuth {
		t.Fatalf("FetchLive error = %v, want ErrKindAuth", err)
	}
	if got := catalogueRequests.Load(); got != 0 {
		t.Fatalf("catalogue requests after a rejected profile = %d, want 0", got)
	}
}

// TestStalkerProfileAuthBodyRejectsSession is the P2-4 regression: a portal
// that answers get_profile with HTTP 200 and an authorization failure body
// must not produce a usable session from the handshake token.
func TestStalkerProfileAuthBodyRejectsSession(t *testing.T) {
	bodies := map[string]string{
		"js error object": `{"js":{"error":"Authorization failed."}}`,
		"bare token text": `"Invalid token"`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("action") == "handshake" {
					_, _ = io.WriteString(w, `{"js":{"token":"handshake-token"}}`)
					return
				}
				_, _ = io.WriteString(w, body)
			}))
			defer srv.Close()

			client := &StalkerClient{PortalURL: srv.URL, MAC: "00:1A:79:11:22:33", Client: srv.Client()}
			_, err := client.ensureSession(context.Background())
			var sourceErr *model.SourceError
			if !errors.As(err, &sourceErr) || sourceErr.Kind != model.ErrKindAuth {
				t.Fatalf("ensureSession error = %v, want ErrKindAuth", err)
			}
			if client.token != "" || client.resolvedEndpoint != "" {
				t.Fatalf("accepted a rejected profile session: token=%q endpoint=%q", client.token, client.resolvedEndpoint)
			}
		})
	}
}

// TestStalkerControlContextLeavesPerRequestTimeouts is the P2-5 regression:
// endpoint candidates must each get the per-request default timeout instead of
// sharing one overall deadline, while a caller deadline still applies.
func TestStalkerControlContextLeavesPerRequestTimeouts(t *testing.T) {
	client := &StalkerClient{}
	ctx, cancel := client.controlContext(context.Background())
	defer cancel()
	if deadline, ok := ctx.Deadline(); ok {
		t.Fatalf("control context installed a shared deadline %v", deadline)
	}

	parent, parentCancel := context.WithTimeout(context.Background(), time.Minute)
	defer parentCancel()
	want, _ := parent.Deadline()
	ctx, cancel = client.controlContext(parent)
	defer cancel()
	got, ok := ctx.Deadline()
	if !ok || !got.Equal(want) {
		t.Fatalf("caller deadline = %v (present=%t), want %v", got, ok, want)
	}
}
