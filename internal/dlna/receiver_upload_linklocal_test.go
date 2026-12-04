package dlna

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

type linkLocalConn struct {
	net.Conn
	localAddr net.Addr
}

func (c *linkLocalConn) LocalAddr() net.Addr {
	return c.localAddr
}

type linkLocalOnceListener struct {
	net.Listener
	fakeIP    net.IP
	rewritten atomic.Bool
}

func (l *linkLocalOnceListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if l.rewritten.CompareAndSwap(false, true) {
		port := l.Listener.Addr().(*net.TCPAddr).Port
		return &linkLocalConn{
			Conn:      conn,
			localAddr: &net.TCPAddr{IP: l.fakeIP, Port: port},
		}, nil
	}
	return conn, nil
}

func TestReceiverLinkLocalUploadUsesLoopbackLocalURLAndKeepsLANResponse(t *testing.T) {
	const (
		linkLocalIP = "169.254.10.20"
		payload     = "link-local-upload-bytes"
	)

	events := make(chan ReceivedMedia, 4)
	var boundPort int
	recv := &Receiver{
		FriendlyName: "LinkLocal Receiver",
		ListenAddr:   "0.0.0.0:0",
		DisableSSDP:  true,
		OnReceive: func(media ReceivedMedia) {
			events <- media
		},
		listen: func(ctx context.Context, addr string) (net.Listener, error) {
			ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
			if err != nil {
				return nil, err
			}
			boundPort = ln.Addr().(*net.TCPAddr).Port
			return &linkLocalOnceListener{
				Listener: ln,
				fakeIP:   net.ParseIP(linkLocalIP),
			}, nil
		},
	}

	if _, err := recv.Start(t.Context()); err != nil {
		t.Fatalf("recv.Start: %v", err)
	}
	t.Cleanup(func() { _ = recv.Stop() })

	portStr := strconv.Itoa(boundPort)
	loopbackAddr := net.JoinHostPort("127.0.0.1", portStr)
	linkLocalAddr := net.JoinHostPort(linkLocalIP, portStr)

	// Upload arrives over the simulated 169.254.10.20 link-local socket.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+loopbackAddr+mediaUploadPath+"?ext=.mp4&title=DirectLink",
		strings.NewReader(payload))
	if err != nil {
		t.Fatalf("new upload request: %v", err)
	}
	req.Host = linkLocalAddr
	req.Header.Set("Content-Type", "application/octet-stream")
	// Disable keep-alive so the playback GET below opens a fresh loopback socket.
	req.Close = true

	httpClient := &http.Client{Timeout: 5 * time.Second}
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("upload POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("upload status = %d, want 201: %s", resp.StatusCode, raw)
	}
	var uploaded mediaUploadResponse
	if err := json.NewDecoder(resp.Body).Decode(&uploaded); err != nil {
		t.Fatalf("decode upload response: %v", err)
	}

	wantPublicPrefix := "http://" + linkLocalAddr + mediaServePrefix
	if !strings.HasPrefix(uploaded.URL, wantPublicPrefix) {
		t.Fatalf("201 response url = %q, want prefix %q", uploaded.URL, wantPublicPrefix)
	}
	token := strings.TrimPrefix(uploaded.URL, wantPublicPrefix)
	if token == "" || strings.Contains(token, "/") {
		t.Fatalf("unexpected upload token %q in %q", token, uploaded.URL)
	}

	var event ReceivedMedia
	select {
	case event = <-events:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for upload OnReceive event")
	}
	wantLocalURL := "http://" + loopbackAddr + mediaServePrefix + token
	if event.Action != "Play" {
		t.Fatalf("event.Action = %q, want Play", event.Action)
	}
	if event.URL != uploaded.URL {
		t.Fatalf("event.URL = %q, want LAN response URL %q", event.URL, uploaded.URL)
	}
	if event.LocalURL != wantLocalURL {
		t.Fatalf("event.LocalURL = %q, want loopback %q", event.LocalURL, wantLocalURL)
	}
	if !recv.OwnsUploadedMediaURL(event.LocalURL) {
		t.Fatalf("OwnsUploadedMediaURL(%q) = false, want true", event.LocalURL)
	}
	if recv.OwnsUploadedMediaURL(event.URL) {
		t.Fatalf("OwnsUploadedMediaURL(%q) = true, want false for non-local URL", event.URL)
	}
	if recv.OwnsUploadedMediaURL("http://169.254.169.254/latest/meta-data/") {
		t.Fatal("OwnsUploadedMediaURL accepted IMDS URL")
	}

	// Verify local playback actually fetches the uploaded media over loopback.
	getResp, err := httpClient.Get(event.LocalURL)
	if err != nil {
		t.Fatalf("GET local upload URL %q: %v", event.LocalURL, err)
	}
	defer getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET %q status = %d, want 200", event.LocalURL, getResp.StatusCode)
	}
	gotBody, err := io.ReadAll(getResp.Body)
	if err != nil {
		t.Fatalf("read local upload body: %v", err)
	}
	if string(gotBody) != payload {
		t.Fatalf("local upload body = %q, want %q", string(gotBody), payload)
	}

	// Verify GetMediaInfo and GetPositionInfo never leak the secret upload token
	// (nor the loopback LocalURL) over unauthenticated SOAP queries.
	client := NewClient(httpClient)
	controlURL := "http://" + loopbackAddr + avTransportPath + "/control"
	mediaInfo, err := client.GetMediaInfo(t.Context(), controlURL)
	if err != nil {
		t.Fatalf("GetMediaInfo: %v", err)
	}
	if mediaInfo.CurrentURI != "" || strings.Contains(mediaInfo.CurrentURI, token) {
		t.Fatalf("GetMediaInfo CurrentURI leaked upload URI/token: %q", mediaInfo.CurrentURI)
	}
	posInfo, err := client.GetPositionInfo(t.Context(), controlURL)
	if err != nil {
		t.Fatalf("GetPositionInfo: %v", err)
	}
	if posInfo.TrackURI != "" || strings.Contains(posInfo.TrackURI, token) {
		t.Fatalf("GetPositionInfo TrackURI leaked upload URI/token: %q", posInfo.TrackURI)
	}

	// Verify a subsequent SetAVTransportURI clears LocalURL so sender URIs never
	// inherit receiver-owned upload status.
	if err := client.SetAVTransportURI(t.Context(), controlURL, "http://192.168.1.50/other.mp4", "Other"); err != nil {
		t.Fatalf("SetAVTransportURI: %v", err)
	}
	select {
	case next := <-events:
		if next.LocalURL != "" {
			t.Fatalf("SetAVTransportURI kept LocalURL=%q, want empty", next.LocalURL)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SetAVTransportURI event")
	}
}

func TestReceiverLocalMediaAddressForBindModes(t *testing.T) {
	cases := []struct {
		name     string
		httpAddr *net.TCPAddr
		wantAddr string
	}{
		{
			name:     "ipv4 wildcard maps to ipv4 loopback",
			httpAddr: &net.TCPAddr{IP: net.IPv4zero, Port: 8080},
			wantAddr: "127.0.0.1:8080",
		},
		{
			name:     "ipv6 wildcard maps to ipv6 loopback",
			httpAddr: &net.TCPAddr{IP: net.IPv6unspecified, Port: 8080},
			wantAddr: "[::1]:8080",
		},
		{
			name:     "ipv4 loopback stays loopback",
			httpAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080},
			wantAddr: "127.0.0.1:8080",
		},
		{
			name:     "ipv6 loopback stays loopback",
			httpAddr: &net.TCPAddr{IP: net.IPv6loopback, Port: 8080},
			wantAddr: "[::1]:8080",
		},
		{
			name:     "specific link-local interface keeps bound address",
			httpAddr: &net.TCPAddr{IP: net.ParseIP("169.254.10.20"), Port: 8080},
			wantAddr: "169.254.10.20:8080",
		},
		{
			name:     "specific LAN interface keeps bound address",
			httpAddr: &net.TCPAddr{IP: net.ParseIP("192.168.1.24"), Port: 8080},
			wantAddr: "192.168.1.24:8080",
		},
		{
			name:     "specific ipv6 link-local with zone escapes percent",
			httpAddr: &net.TCPAddr{IP: net.ParseIP("fe80::1"), Port: 8080, Zone: "en0"},
			wantAddr: "[fe80::1%25en0]:8080",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := &receiverRun{httpAddr: tc.httpAddr}
			if got := run.localMediaAddress(); got != tc.wantAddr {
				t.Fatalf("localMediaAddress() = %q, want %q", got, tc.wantAddr)
			}
			fullURL := run.localMediaURL("deadbeef")
			wantURL := "http://" + tc.wantAddr + mediaServePrefix + "deadbeef"
			if fullURL != wantURL {
				t.Fatalf("localMediaURL() = %q, want %q", fullURL, wantURL)
			}
			if _, err := url.Parse(fullURL); err != nil {
				t.Fatalf("url.Parse(%q): %v", fullURL, err)
			}
			run.pushed = &pushedMedia{token: "deadbeef"}
			recv := &Receiver{run: run}
			if !recv.OwnsUploadedMediaURL(fullURL) {
				t.Fatalf("OwnsUploadedMediaURL(%q) = false, want true", fullURL)
			}
			if recv.OwnsUploadedMediaURL("http://" + tc.wantAddr + mediaServePrefix + "wrongtoken") {
				t.Fatalf("OwnsUploadedMediaURL accepted mismatched token")
			}
			if recv.OwnsUploadedMediaURL("http://169.254.169.254/latest/meta-data/") {
				t.Fatalf("OwnsUploadedMediaURL accepted IMDS URL")
			}
		})
	}
}
