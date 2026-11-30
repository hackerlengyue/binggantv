package dlna

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDiscoveryRejectsLocalHTTPAndControlTargets(t *testing.T) {
	const location = "http://192.168.1.20/desc.xml"
	for _, host := range []string{"127.0.0.1", "localhost.", "0.0.0.0", "[::]", "169.254.20.5", "[fe80::1]", "[::ffff:127.0.0.1]"} {
		t.Run(host, func(t *testing.T) {
			control := "http://" + host + "/control"
			calls := 0
			client := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.String() != location {
					t.Errorf("unexpected request to %s", req.URL)
					return nil, errors.New("unexpected request")
				}
				return &http.Response{
					StatusCode: http.StatusTemporaryRedirect,
					Header:     http.Header{"Location": []string{control}},
					Body:       http.NoBody,
					Request:    req,
				}, nil
			})}
			if _, err := fetchDiscoveredDescription(t.Context(), client, control, nil, false); err == nil || calls != 0 {
				t.Fatalf("restricted LOCATION yielded err=%v, calls=%d", err, calls)
			}
			if _, err := fetchDiscoveredDescription(t.Context(), client, location, nil, false); err == nil || calls != 1 {
				t.Fatalf("restricted discovery redirect yielded err=%v, calls=%d", err, calls)
			}
			if err := NewClient(client).Play(t.Context(), location); err == nil || calls != 2 {
				t.Fatalf("restricted SOAP redirect yielded err=%v, calls=%d", err, calls)
			}
			client.Transport = round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
				body := strings.Replace(round61DescriptionXML("uuid:remote"), "/control", control, 1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    req,
				}, nil
			})
			if _, err := fetchDiscoveredDescription(t.Context(), client, location, nil, false); err == nil {
				t.Fatal("restricted control URL was accepted")
			}
		})
	}
}

func TestResolveCastURLRejectsLocalRelayAndCleansUp(t *testing.T) {
	for _, addr := range []string{"http://127.0.0.1/relay", "http://0.0.0.0/relay", "http://[::]/relay"} {
		t.Run(addr, func(t *testing.T) {
			cleanup := 0
			got, stop, _, err := ResolveCastURL(t.Context(), "http://192.168.1.20/live", nil, true,
				func(context.Context, string, map[string]string) (string, func(), error) {
					return addr, func() { cleanup++ }, nil
				})
			if got != "" || stop != nil || err == nil || cleanup != 1 {
				t.Fatalf("resolved address=%q, active=%v, err=%v, cleanup=%d", got, stop != nil, err, cleanup)
			}
		})
	}
}

func TestReceiverAdvertisesTheRequestAndInterfaceAddresses(t *testing.T) {
	run := &receiverRun{httpAddr: &net.TCPAddr{IP: net.IPv4zero, Port: 8080}, udn: "uuid:receiver"}
	for _, local := range []string{"192.168.1.24", "192.168.2.24"} {
		addr := &net.TCPAddr{IP: net.ParseIP(local), Port: 8080}
		ctx := context.WithValue(t.Context(), http.LocalAddrContextKey, addr)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://example.test/media/upload", nil)
		if got := run.uploadAddress(req); got != addr.String() {
			t.Fatalf("upload address = %q, want %s", got, addr)
		}
		for _, packet := range run.notifyPackets(addr.IP, false) {
			announcement, ok := ParseSSDPNotify(packet)
			if want := "http://" + addr.String() + descriptionPath; !ok || announcement.Location != want {
				t.Fatalf("NOTIFY location = %q, want %q", announcement.Location, want)
			}
		}
	}
}

func TestReceiverRejectsLocalMediaURIsFromRemoteSOAPPeers(t *testing.T) {
	const action = "SetAVTransportURI"
	for _, uri := range []string{"http://127.0.0.1/stream", "http://localhost./stream", "http://0.0.0.0/stream", "http://169.254.10.20/stream"} {
		body := string(BuildSOAPEnvelope(avTransportType, action, instanceZero+soapArgument("CurrentURI", uri)))
		// The loopback exemption needs a genuinely local caller: a loopback peer
		// and a loopback Host header. A separate receiverRun per case keeps the
		// SOAP state independent.
		for _, peer := range []struct {
			addr string
			host string
			want int
		}{
			{"192.168.1.20:5678", "192.168.1.20:5678", http.StatusInternalServerError},
			{"127.0.0.1:5678", "127.0.0.1:5678", http.StatusOK},
			// A loopback peer that reached the receiver under a LAN Host header
			// is not a local integration.
			{"127.0.0.1:5678", "192.168.1.20:5678", http.StatusInternalServerError},
		} {
			run := &receiverRun{}
			req := httptest.NewRequest(http.MethodPost, "http://"+peer.host+avTransportPath+"/control", strings.NewReader(body))
			req.RemoteAddr = peer.addr
			req.Host = peer.host
			req.Header.Set("Content-Type", "text/xml")
			rec := httptest.NewRecorder()
			run.ServeHTTP(rec, req)
			if rec.Code != peer.want {
				t.Fatalf("URI %q from %s (Host %s) = HTTP %d, want %d", uri, peer.addr, peer.host, rec.Code, peer.want)
			}
		}
	}
}

func TestDiscoveryAnnouncementListenerEndsAtSearchDeadline(t *testing.T) {
	announcement, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = announcement.Close() })
	previous := listenAnnouncementSocket
	listenAnnouncementSocket = func() (*net.UDPConn, error) { return announcement, nil }
	t.Cleanup(func() { listenAnnouncementSocket = previous })
	target, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = target.Close() })
	start := time.Now()
	if _, err := discoverScan(t.Context(), nil, time.Second, target.LocalAddr().String(), nil, true); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed >= 950*time.Millisecond {
		t.Fatalf("idle discovery waited %v for announcements after the search window closed", elapsed)
	}
}
