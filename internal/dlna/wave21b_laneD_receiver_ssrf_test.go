package dlna

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReceiverMediaURIValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		uri  string
		want bool
	}{
		{"ambiguous authority", `http://192.0.2.10\@192.0.2.20/live.mp4`, false},
		{"backslash in path", `http://192.0.2.20/media\live.mp4`, false},
		{"backslash in query", `https://192.0.2.20/live.m3u8?name=folder\stream`, false},
		{"LAN HTTP", "http://192.168.1.5:8080/live.mp4", true},
		{"public HTTP", "http://93.184.216.34/live.mp4", true},
		{"public HLS", "https://93.184.216.34/live.m3u8?token=a%2Fb", true},
		{"LAN RTSP", "rtsp://192.168.1.5:554/live", true},
		{"public RTSP", "rtsp://[2606:2800:220:1:248:1893:25c8:1946]/live", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := canReceiveURI(tc.uri); got != tc.want {
				t.Errorf("canReceiveURI(%q) = %v, want %v", tc.uri, got, tc.want)
			}
			if got := remoteMediaURIAllowed(t.Context(), tc.uri); got != tc.want {
				t.Errorf("remoteMediaURIAllowed(%q) = %v, want %v", tc.uri, got, tc.want)
			}
		})
	}
}

func TestReceiverSOAPRejectsRawBackslashes(t *testing.T) {
	const action = "SetAVTransportURI"
	const validURI = "http://192.168.1.5/live.mp4"
	for _, peer := range []struct {
		name   string
		local  string
		remote string
	}{
		{"LAN", "192.168.1.20", "192.168.1.21"},
		{"loopback", "127.0.0.1", "127.0.0.1"},
	} {
		t.Run(peer.name, func(t *testing.T) {
			run := &receiverRun{}
			setURI := func(uri string) *httptest.ResponseRecorder {
				body := BuildSOAPEnvelope(avTransportType, action, instanceZero+soapArgument("CurrentURI", uri))
				ctx := context.WithValue(t.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP(peer.local), Port: 8080})
				req := httptest.NewRequestWithContext(ctx, http.MethodPost,
					"http://"+net.JoinHostPort(peer.local, "8080")+avTransportPath+"/control", strings.NewReader(string(body)))
				req.RemoteAddr = net.JoinHostPort(peer.remote, "5678")
				req.Header.Set("Content-Type", "text/xml")
				rec := httptest.NewRecorder()
				run.ServeHTTP(rec, req)
				return rec
			}
			if rec := setURI(validURI); rec.Code != http.StatusOK || run.media.URL != validURI {
				t.Fatalf("valid URI returned HTTP %d and stored %q", rec.Code, run.media.URL)
			}
			for _, uri := range []string{`http://192.0.2.10\@192.0.2.20/live.mp4`, `http://192.0.2.20/media\live.mp4`} {
				if rec := setURI(uri); rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "<errorCode>714</errorCode>") {
					t.Errorf("invalid URI %q returned HTTP %d: %s", uri, rec.Code, rec.Body)
				}
				if run.media.URL != validURI {
					t.Errorf("invalid URI %q changed stored URI to %q", uri, run.media.URL)
				}
			}
		})
	}
}
