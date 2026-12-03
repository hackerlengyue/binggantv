package dlna

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// SecFix-03c hardening coverage: SSDP peer pinning and cache bounds, the SOAP
// CSRF gate and its loopback exemption, the metadata title cap, and the media
// download concurrency cap.

func secStartReceiver(t *testing.T, receiver *Receiver) string {
	t.Helper()
	if receiver.ListenAddr == "" {
		receiver.ListenAddr = "127.0.0.1:0"
	}
	receiver.DisableSSDP = true
	addr, err := receiver.Start(t.Context())
	if err != nil {
		t.Fatalf("Receiver.Start: %v", err)
	}
	t.Cleanup(func() {
		if err := receiver.Stop(); err != nil {
			t.Errorf("Receiver.Stop: %v", err)
		}
	})
	return addr
}

func secLoopbackUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func secDescriptionResponse(t *testing.T, req *http.Request, udn string) *http.Response {
	t.Helper()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/xml; charset=utf-8"}},
		Body:       io.NopCloser(strings.NewReader(round61DescriptionXML(udn))),
		Request:    req,
	}
}

// TestSecHardeningMSEARCHReplyPinnedToPeer proves an M-SEARCH reply whose
// LOCATION names a host other than the UDP sender is dropped before it reaches
// the description fetcher. Without the pin, a relaying sender could point this
// host at any other private address on the LAN.
func TestSecHardeningMSEARCHReplyPinnedToPeer(t *testing.T) {
	discovery := secLoopbackUDP(t)
	sender := secLoopbackUDP(t)

	restore := listenDiscoverySocket
	t.Cleanup(func() { listenDiscoverySocket = restore })
	listenDiscoverySocket = func() (*net.UDPConn, error) { return discovery, nil }

	var requested atomic.Int32
	client := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		requested.Add(1)
		return secDescriptionResponse(t, req, "uuid:sec-onpeer"), nil
	})}

	send := func(location string) {
		reply := "HTTP/1.1 200 OK\r\n" +
			"CACHE-CONTROL: max-age=1800\r\n" +
			"ST: " + mediaRendererType + "\r\n" +
			"USN: uuid:sec-onpeer::" + mediaRendererType + "\r\n" +
			"LOCATION: " + location + "\r\n" +
			"SERVER: test/1.0 UPnP/1.0\r\n\r\n"
		if _, err := sender.WriteToUDP([]byte(reply), discovery.LocalAddr().(*net.UDPAddr)); err != nil {
			t.Fatalf("send M-SEARCH reply: %v", err)
		}
	}
	// Off-peer first: the LOCATION names another loopback host, so the sender
	// is on the LAN but never the announced device.
	send("http://127.0.0.3:12345/description.xml")
	send("http://127.0.0.1:12345/description.xml")

	devices, err := discoverScan(t.Context(), client, 700*time.Millisecond, discovery.LocalAddr().String(), nil, false)
	if err != nil {
		t.Fatalf("discoverScan: %v", err)
	}
	if len(devices) != 1 || devices[0].ID != "uuid:sec-onpeer" {
		t.Fatalf("devices = %+v, want only the on-peer renderer", devices)
	}
	if got := requested.Load(); got != 1 {
		t.Fatalf("description fetches = %d, want 1 (the off-peer reply must not be fetched)", got)
	}
}

// TestSecHardeningOffPeerControlURLRejected proves a description served by the
// announcing peer may not publish a controlURL pointing at a different host.
func TestSecHardeningOffPeerControlURLRejected(t *testing.T) {
	peer := net.IPv4(192, 168, 1, 50)
	body := strings.Replace(round61DescriptionXML("uuid:sec-ctl"), "/control", "http://192.168.1.99:1234/control", 1)
	client := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}
	if _, err := fetchDiscoveredDescription(t.Context(), client, "http://192.168.1.50:1234/description.xml", peer, false); err == nil {
		t.Fatal("an off-peer controlURL was accepted")
	}

	// The same description with an on-peer controlURL resolves, so the
	// rejection above is the peer pin and not a broken fixture.
	onPeer := strings.Replace(round61DescriptionXML("uuid:sec-ctl"), "/control", "http://192.168.1.50:1234/control", 1)
	client = &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(onPeer)), Request: req}, nil
	})}
	device, err := fetchDiscoveredDescription(t.Context(), client, "http://192.168.1.50:1234/description.xml", peer, false)
	if err != nil || device.AVTransportURL != "http://192.168.1.50:1234/control" {
		t.Fatalf("on-peer controlURL: device=%+v err=%v", device, err)
	}
}

// TestSecHardeningMulticastHostsRejected proves a LOCATION or controlURL naming
// a multicast address never counts as a usable endpoint: a multicast address
// cannot name a single service.
func TestSecHardeningMulticastHostsRejected(t *testing.T) {
	// url.Hostname() strips the brackets, so the check receives bare addresses.
	for _, host := range []string{"224.0.0.1", "239.255.255.250", "ff02::c", "ff02::c%en0", "::ffff:224.0.0.1"} {
		if dlnaHostAllowed(host, false) {
			t.Fatalf("dlnaHostAllowed(%q) = true, want a multicast rejection", host)
		}
		if ip := net.ParseIP(host); ip != nil && isLANPeerHost(ip) {
			t.Fatalf("isLANPeerHost(%q) = true, want a multicast rejection", host)
		}
	}
	peer := net.IPv4(192, 168, 1, 50)
	if isLANPeerLocation("http://239.255.255.250:1900/description.xml", peer) {
		t.Fatal("a multicast LOCATION passed the peer check")
	}
	media := strings.Replace(round61DescriptionXML("uuid:sec-mc"), "/control", "http://224.0.0.1/control", 1)
	client := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(media)), Request: req}, nil
	})}
	if _, err := fetchDiscoveredDescription(t.Context(), client, "http://192.168.1.50:1234/description.xml", peer, false); err == nil {
		t.Fatal("a multicast controlURL was accepted")
	}
}

func TestSecHardeningPeerAddressPolicy(t *testing.T) {
	for _, host := range []string{"::%en0", "::1%en0", "fe80::1%en0"} {
		if dlnaHostAllowed(host, false) {
			t.Errorf("dlnaHostAllowed(%q) = true, want false", host)
		}
	}
	peer := net.IPv4(192, 168, 1, 20)
	for _, tc := range []struct {
		host string
		want bool
	}{
		{"192.168.1.20", true},
		{"[::ffff:192.168.1.20]", true},
		{"[::ffff:192.168.1.20%25en0]", false},
		{"peer.example.test", false},
	} {
		t.Run(tc.host, func(t *testing.T) {
			if got := isLANPeerLocation("http://"+tc.host+"/description.xml", peer); got != tc.want {
				t.Fatalf("peer pin = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestSecHardeningURLBasePinned(t *testing.T) {
	const host = "192.168.1.20"
	for _, tc := range []struct {
		name    string
		base    string
		control string
		want    string
	}{
		{"same_peer", "http://" + host + ":8080/base", "avt", "http://" + host + ":8080/base/avt"},
		{"off_peer", "http://192.168.1.21/base", "http://" + host + "/avt", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
				body := strings.Replace(round61DescriptionXML("uuid:base"), "<device>", "<URLBase>"+tc.base+"</URLBase><device>", 1)
				body = strings.Replace(body, "/control", tc.control, 1)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}
			device, err := fetchDescriptionForPeer(t.Context(), client, "http://"+host+"/description.xml", net.ParseIP(host))
			if tc.want == "" {
				if err == nil {
					t.Fatal("description accepted an off-peer URLBase")
				}
				return
			}
			if err != nil || device.AVTransportURL != tc.want {
				t.Fatalf("device = %+v, error = %v, want control URL %q", device, err, tc.want)
			}
		})
	}
}

func TestSecHardeningRedirectHostPolicy(t *testing.T) {
	client := withDLNARedirectCheck(&http.Client{}, func(target *url.URL) bool {
		return isHTTPURL(target) && dlnaHostAllowed(target.Hostname(), false)
	})
	original := httptest.NewRequest(http.MethodPost, "http://192.168.1.20/control", nil)
	for _, tc := range []struct {
		host string
		want bool
	}{
		{"192.168.1.20:8080", true},
		{"[::ffff:192.168.1.20]", true},
		{"192.168.1.21", false},
		{"peer.example.test", false},
	} {
		t.Run(tc.host, func(t *testing.T) {
			redirect := httptest.NewRequest(http.MethodPost, "http://"+tc.host+"/control", nil)
			if err := client.CheckRedirect(redirect, []*http.Request{original}); (err == nil) != tc.want {
				t.Fatalf("redirect policy error = %v, want allowed = %t", err, tc.want)
			}
		})
	}
}

// secPort returns the port of an addr host:port pair.
func secPort(t *testing.T, addr string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("split %q: %v", addr, err)
	}
	return port
}

// secSOAPPost sends one raw SOAP request with the given headers.
func secSOAPPost(t *testing.T, addr, action string, setHeaders func(*http.Request)) *http.Response {
	t.Helper()
	body := string(BuildSOAPEnvelope(avTransportType, action, instanceZero))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+addr+avTransportPath+"/control", strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "text/xml")
	req.Header.Set("SOAPAction", `"`+avTransportType+"#"+action+`"`)
	if setHeaders != nil {
		setHeaders(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", action, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp
}

// TestSecHardeningSOAPCSRFRejection checks media type precedence and browser
// header rejection for requests sent to a valid receiver address.
func TestSecHardeningSOAPCSRFRejection(t *testing.T) {
	addr := secStartReceiver(t, &Receiver{FriendlyName: "CSRF TV"})

	cases := []struct {
		name    string
		headers func(*http.Request)
		want    int
	}{
		{"text_plain", func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, http.StatusUnsupportedMediaType},
		{"form_urlencoded", func(r *http.Request) {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}, http.StatusUnsupportedMediaType},
		{"multipart", func(r *http.Request) {
			r.Header.Set("Content-Type", "multipart/form-data; boundary=xyz")
		}, http.StatusUnsupportedMediaType},
		{"text_plain_with_origin", func(r *http.Request) {
			r.Header.Set("Content-Type", "TEXT/PLAIN; charset=UTF-8")
			r.Header.Set("Origin", "http://evil.test")
		}, http.StatusUnsupportedMediaType},
		{"uppercase_urlencoded", func(r *http.Request) {
			r.Header.Set("Content-Type", "APPLICATION/X-WWW-FORM-URLENCODED; charset=utf-8")
		}, http.StatusUnsupportedMediaType},
		{"uppercase_multipart", func(r *http.Request) {
			r.Header.Set("Content-Type", "MULTIPART/FORM-DATA; boundary=xyz; charset=utf-8")
		}, http.StatusUnsupportedMediaType},
		{"missing_content_type", func(r *http.Request) { r.Header.Del("Content-Type") }, http.StatusUnsupportedMediaType},
		{"empty_content_type", func(r *http.Request) { r.Header.Set("Content-Type", "") }, http.StatusUnsupportedMediaType},
		{"malformed_content_type", func(r *http.Request) { r.Header.Set("Content-Type", "text/xml; charset") }, http.StatusUnsupportedMediaType},
		{"duplicate_content_type", func(r *http.Request) { r.Header.Add("Content-Type", "text/xml") }, http.StatusUnsupportedMediaType},
		{"sec_fetch_cross_site", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }, http.StatusForbidden},
		{"sec_fetch_same_site", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") }, http.StatusForbidden},
		{"foreign_origin", func(r *http.Request) { r.Header.Set("Origin", "http://evil.test") }, http.StatusForbidden},
		{"origin_null", func(r *http.Request) { r.Header.Set("Origin", "null") }, http.StatusForbidden},
		{"empty_origin", func(r *http.Request) { r.Header.Set("Origin", "") }, http.StatusForbidden},
		{"empty_fetch_extension", func(r *http.Request) { r.Header.Set("sEC-fETCH-extension", "") }, http.StatusForbidden},
		{"malformed_origin", func(r *http.Request) { r.Header.Set("Origin", "http://"+addr+"/") }, http.StatusForbidden},
		{"duplicate_origin", func(r *http.Request) {
			r.Header.Add("Origin", "http://"+addr)
			r.Header.Add("Origin", "http://"+addr)
		}, http.StatusForbidden},
		{"origin_scheme_mismatch", func(r *http.Request) { r.Header.Set("Origin", "https://"+addr) }, http.StatusForbidden},
		{"origin_host_mismatch", func(r *http.Request) { r.Header.Set("Origin", "http://evil.test:"+secPort(t, addr)) }, http.StatusForbidden},
		// A same-origin Origin is still a browser header, and no native
		// control point sends one, so it is rejected by presence.
		{"same_origin_rejected", func(r *http.Request) { r.Header.Set("Origin", "http://"+addr) }, http.StatusForbidden},
		{"browser_safe_headers", func(r *http.Request) {
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			r.Header.Set("Sec-Fetch-Mode", "cors")
		}, http.StatusForbidden},
		{"soap_xml", func(r *http.Request) { r.Header.Set("Content-Type", "APPLICATION/SOAP+XML; charset=UTF-8") }, http.StatusOK},
		{"no_browser_headers", nil, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := secSOAPPost(t, addr, "GetTransportInfo", tc.headers)
			if resp.StatusCode != tc.want {
				t.Fatalf("%s: status = %d, want %d", tc.name, resp.StatusCode, tc.want)
			}
			if tc.want == http.StatusForbidden && !resp.Close {
				t.Fatal("forbidden SOAP request did not close the connection")
			}
			// Every rejection still carries the receiver's security header.
			if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Fatalf("%s: X-Content-Type-Options = %q, want nosniff", tc.name, got)
			}
		})
	}
}

func TestSecHardeningLoopbackSOAPCaller(t *testing.T) {
	for _, tc := range []struct {
		name, remote, host, header string
		want                       bool
	}{
		{"ipv4", "127.0.0.1:12345", "127.0.0.1:8080", "", true},
		{"ipv6", "[::1]:12345", "[::1]:8080", "", true},
		{"localhost", "127.0.0.1:12345", "localhost:8080", "", true},
		{"remote_peer", "192.168.1.20:12345", "localhost:8080", "", false},
		{"foreign_host", "127.0.0.1:12345", "peer.example.test:8080", "", false},
		{"empty_origin", "127.0.0.1:12345", "localhost:8080", "Origin", false},
		{"empty_fetch_site", "127.0.0.1:12345", "localhost:8080", "Sec-Fetch-Site", false},
		{"empty_fetch_mode", "127.0.0.1:12345", "localhost:8080", "Sec-Fetch-Mode", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", nil)
			req.RemoteAddr, req.Host = tc.remote, tc.host
			if tc.header != "" {
				req.Header.Set(tc.header, "")
			}
			if got := localLoopbackSOAPCaller(req); got != tc.want {
				t.Fatalf("local caller = %t, want %t", got, tc.want)
			}
		})
	}
}

// TestSecHardeningLoopbackOriginCannotReachLinkLocal proves the SetAVTransportURI
// loopback exemption requires a genuinely local caller. A request from loopback
// that carries a browser Origin or Sec-Fetch-Site must not cast a
// 169.254.169.254 cloud-metadata URI, and neither may a loopback peer that
// arrived under a LAN Host header.
func TestSecHardeningLoopbackOriginCannotReachLinkLocal(t *testing.T) {
	runs := []struct {
		name   string
		header map[string]string
		host   string
	}{
		{"origin", map[string]string{"Origin": "http://127.0.0.1:8080"}, "127.0.0.1:8080"},
		{"sec_fetch_site", map[string]string{"Sec-Fetch-Site": "same-origin"}, "127.0.0.1:8080"},
		{"lan_host", nil, "192.168.1.20:8080"},
	}
	for _, tc := range runs {
		t.Run(tc.name, func(t *testing.T) {
			run := &receiverRun{}
			body := string(BuildSOAPEnvelope(avTransportType, "SetAVTransportURI",
				instanceZero+soapArgument("CurrentURI", "http://169.254.169.254/latest/meta-data/")))
			req := httptest.NewRequest(http.MethodPost, "http://"+tc.host+avTransportPath+"/control", strings.NewReader(body))
			req.RemoteAddr = "127.0.0.1:5678"
			req.Host = tc.host
			localIP := net.IPv4(127, 0, 0, 1)
			if tc.name == "lan_host" {
				localIP = net.IPv4(192, 168, 1, 20)
			}
			req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: localIP, Port: 8080}))
			req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
			for name, value := range tc.header {
				req.Header.Set(name, value)
			}
			rec := httptest.NewRecorder()
			run.ServeHTTP(rec, req)
			if rec.Code == http.StatusOK {
				t.Fatalf("%s: link-local URI cast from a browser-shaped loopback request", tc.name)
			}
		})
	}

	// A clean local integration from loopback is still exempt: the URI is
	// stored verbatim and no fault is raised.
	run := &receiverRun{}
	body := string(BuildSOAPEnvelope(avTransportType, "SetAVTransportURI",
		instanceZero+soapArgument("CurrentURI", "http://127.0.0.1:9000/local.ts")))
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080"+avTransportPath+"/control", strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:5678"
	req.Host = "127.0.0.1:8080"
	req = secWithLoopbackSocket(req)
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	rec := httptest.NewRecorder()
	run.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("clean loopback cast = HTTP %d, want 200", rec.Code)
	}
}

// TestSecHardeningMetadataTitleTruncated proves a 900 KB DIDL-Lite title is
// capped at maxMetadataTitleRunes runes instead of being stored and re-emitted
// in full.
func TestSecHardeningMetadataTitleTruncated(t *testing.T) {
	huge := strings.Repeat("A", 900<<10)
	metadata := `<DIDL-Lite xmlns:dc="http://purl.org/dc/elements/1.1/"><item><dc:title>` + huge + `</dc:title></item></DIDL-Lite>`
	title := metadataTitle(metadata)
	if got := utf8.RuneCountInString(title); got != maxMetadataTitleRunes {
		t.Fatalf("metadataTitle runes = %d, want %d", got, maxMetadataTitleRunes)
	}

	// Multi-byte runes must be cut on a rune boundary, never mid-rune.
	wide := metadataTitle(`<DIDL-Lite><item><title>` + strings.Repeat("看", maxMetadataTitleRunes+1) + `</title></item></DIDL-Lite>`)
	if !utf8.ValidString(wide) || utf8.RuneCountInString(wide) != maxMetadataTitleRunes {
		t.Fatalf("wide title invalid or over cap: valid=%t runes=%d", utf8.ValidString(wide), utf8.RuneCountInString(wide))
	}

	// Short titles are untouched.
	if got := metadataTitle(`<DIDL-Lite><item><title>Short &amp; Sweet</title></item></DIDL-Lite>`); got != "Short & Sweet" {
		t.Fatalf("short title = %q", got)
	}
	if got := metadataTitle(`<DIDL-Lite><item><title>Short</title></item>` + strings.Repeat(" ", maxXMLSize) + `</DIDL-Lite>`); got != "" {
		t.Fatalf("metadata over the XML size limit yielded a title of %d bytes", len(got))
	}
}

type heldDownloadWriter struct {
	http.ResponseWriter
	started chan<- struct{}
	release <-chan struct{}
}

func (w heldDownloadWriter) Write(p []byte) (int, error) {
	w.started <- struct{}{}
	<-w.release
	return w.ResponseWriter.Write(p)
}

// TestSecHardeningDownloadConcurrencyCap proves the /media/<token> handler is
// bounded: once maxConcurrentDownloads readers hold a slot, another request is
// answered 503 instead of pinning another file descriptor, and the same URL
// serves normally again once the readers release their slots.
func TestSecHardeningDownloadConcurrencyCap(t *testing.T) {
	received := make(chan ReceivedMedia, 1)
	receiver := &Receiver{FriendlyName: "Download Cap TV", OnReceive: func(m ReceivedMedia) { received <- m }}
	addr := secStartReceiver(t, receiver)

	const payload = "test media"
	resp, err := http.Post("http://"+addr+mediaUploadPath+"?ext=.mp4&title=cap", "application/octet-stream", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("upload status = %d: %s", resp.StatusCode, raw)
	}
	var uploaded mediaUploadResponse
	if err := json.NewDecoder(resp.Body).Decode(&uploaded); err != nil {
		t.Fatalf("decode upload response: %v", err)
	}
	mediaURL, err := url.Parse(uploaded.URL)
	if err != nil {
		t.Fatalf("parse media URL %q: %v", uploaded.URL, err)
	}
	endpoint := "http://" + addr + mediaURL.Path
	run := round58aRun(t, receiver)

	// Block each response at its first body write, independent of the host's
	// TCP buffers. All handlers hold a real open media file at this point.
	started, release := make(chan struct{}, maxConcurrentDownloads), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var workers sync.WaitGroup
	defer func() { unblock(); workers.Wait() }()
	for range maxConcurrentDownloads {
		workers.Go(func() {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, endpoint, nil)
			run.ServeHTTP(heldDownloadWriter{rec, started, release}, req)
			if rec.Code != http.StatusOK || rec.Body.String() != payload {
				t.Errorf("held download = %d, %q", rec.Code, rec.Body.String())
			}
		})
	}
	for range maxConcurrentDownloads {
		receive(t, started)
	}
	saturated, err := http.Get(endpoint)
	if err != nil {
		t.Fatalf("GET while saturated: %v", err)
	}
	_, _ = io.Copy(io.Discard, saturated.Body)
	saturated.Body.Close()
	if saturated.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("saturated download status = %d, want %d", saturated.StatusCode, http.StatusServiceUnavailable)
	}

	unblock()
	workers.Wait()
	ok, err := http.Get(endpoint)
	if err != nil {
		t.Fatalf("GET after release: %v", err)
	}
	body, _ := io.ReadAll(ok.Body)
	ok.Body.Close()
	if ok.StatusCode != http.StatusOK || string(body) != payload {
		t.Fatalf("download after release = %d (%d bytes), want 200 (%d bytes)", ok.StatusCode, len(body), len(payload))
	}
}

type secPanicResponseWriter struct{ http.ResponseWriter }

func (secPanicResponseWriter) WriteHeader(int) { panic("test response writer") }

func TestSecHardeningDownloadSlotReleasedOnErrorAndPanic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "media.mp4")
	run := &receiverRun{
		downloadSem: make(chan struct{}, maxConcurrentDownloads),
		pushed:      &pushedMedia{token: "test", path: path, ext: ".mp4"},
	}
	req := httptest.NewRequest(http.MethodGet, mediaServePrefix+"test", nil)
	req.Host = "127.0.0.1:8080"
	req = secWithLoopbackSocket(req)
	rec := httptest.NewRecorder()
	run.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || len(run.downloadSem) != 0 {
		t.Fatalf("missing file status = %d, slots held = %d", rec.Code, len(run.downloadSem))
	}
	if err := os.WriteFile(path, []byte("media"), 0600); err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if got := recover(); got != "test response writer" {
				t.Fatalf("response writer panic = %v", got)
			}
		}()
		run.ServeHTTP(secPanicResponseWriter{httptest.NewRecorder()}, req)
	}()
	if got := len(run.downloadSem); got != 0 {
		t.Fatalf("%d download slots held after response writer panic", got)
	}
}

// TestSecHardeningDeviceCacheBounded proves a flood of invented UDNs cannot
// grow the announcement cache past maxCachedDevices entries.
func TestSecHardeningDeviceCacheBounded(t *testing.T) {
	cache := NewDeviceCache()
	for i := range maxCachedDevices * 4 {
		announcement := SSDPAnnouncement{
			Kind:     SSDPAlive,
			UDN:      fmt.Sprintf("uuid:sec-flood-%d", i),
			USN:      fmt.Sprintf("uuid:sec-flood-%d::%s", i, mediaRendererType),
			Location: fmt.Sprintf("http://192.168.1.20/%d/description.xml", i),
			MaxAge:   time.Hour,
		}
		if !cache.ApplyAnnouncement(announcement) {
			t.Fatalf("ApplyAnnouncement(%d) = false", i)
		}
	}
	if got := cache.Len(); got > maxCachedDevices {
		t.Fatalf("cache length = %d, want <= %d", got, maxCachedDevices)
	}
	if got := len(cache.Devices()); got > maxCachedDevices {
		t.Fatalf("cache devices = %d, want <= %d", got, maxCachedDevices)
	}
	// Forged max-age is clamped, so one packet cannot pin an entry forever.
	pinned := NewDeviceCache()
	pinned.ApplyAnnouncement(SSDPAnnouncement{Kind: SSDPAlive, UDN: "uuid:sec-pin", MaxAge: 100 * 365 * 24 * time.Hour})
	entry := pinned.devices["uuid:sec-pin"]
	if entry.expires.After(time.Now().Add(defaultSSDPMaxAge + time.Second)) {
		t.Fatalf("forged max-age kept the entry until %v, want <= %v", entry.expires, time.Now().Add(defaultSSDPMaxAge))
	}
}

func TestSecHardeningSSDPMaxAgeCappedBeforeConversion(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"90", 90 * time.Second},
		{"7200", defaultSSDPMaxAge},
		{"9223372036854775807", defaultSSDPMaxAge},
		{"18446744073709551616", defaultSSDPMaxAge},
		{"18446744073709551616x", 0},
		{"invalid", 0},
	} {
		t.Run(tc.value, func(t *testing.T) {
			if got := parseSSDPMaxAge("max-age=" + tc.value); got != tc.want {
				t.Fatalf("parsed max-age = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestSecHardeningMediaUploadCSRFRejection checks that the upload endpoint
// refuses Origin and Fetch Metadata headers and accepts native uploads.
func TestSecHardeningMediaUploadCSRFRejection(t *testing.T) {
	var received atomic.Int64
	receiver := &Receiver{
		FriendlyName: "Upload CSRF TV",
		OnReceive:    func(ReceivedMedia) { received.Add(1) },
	}
	addr := secStartReceiver(t, receiver)

	secUpload := func(t *testing.T, setHeaders func(*http.Request)) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			"http://"+addr+mediaUploadPath+"?ext=.mp4&title=csrf", strings.NewReader("fake-media"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Content-Type", "text/plain")
		if setHeaders != nil {
			setHeaders(req)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /media/upload: %v", err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp
	}

	for _, tc := range []struct {
		name    string
		headers func(*http.Request)
	}{
		{"cross_site", func(r *http.Request) {
			r.Header.Set("Origin", "http://evil.example")
			r.Header.Set("Sec-Fetch-Site", "cross-site")
		}},
		{"origin_only", func(r *http.Request) { r.Header.Set("Origin", "http://evil.example") }},
		{"origin_empty", func(r *http.Request) { r.Header.Set("Origin", "") }},
		{"origin_null", func(r *http.Request) { r.Header.Set("Origin", "null") }},
		{"origin_duplicate", func(r *http.Request) {
			r.Header.Add("Origin", "")
			r.Header.Add("Origin", "http://"+addr)
		}},
		{"origin_same_origin_still_browser", func(r *http.Request) {
			r.Header.Set("Origin", "http://"+addr)
		}},
		{"fetch_site_only", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-origin") }},
		{"fetch_site_cross", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }},
		{"fetch_site_same_site", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") }},
		{"fetch_site_none", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "none") }},
		{"fetch_site_empty", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "") }},
		{"fetch_site_duplicate", func(r *http.Request) {
			r.Header.Add("Sec-Fetch-Site", "")
			r.Header.Add("Sec-Fetch-Site", "none")
		}},
		{"fetch_mode_only", func(r *http.Request) { r.Header.Set("Sec-Fetch-Mode", "navigate") }},
		{"fetch_dest_only", func(r *http.Request) { r.Header.Set("Sec-Fetch-Dest", "document") }},
		{"fetch_user_only", func(r *http.Request) { r.Header.Set("Sec-Fetch-User", "?1") }},
		{"multipart_origin_with_referer", func(r *http.Request) {
			r.Header.Set("Content-Type", "multipart/form-data; boundary=test")
			r.Header.Set("Origin", "http://"+addr)
			r.Header.Set("Referer", "http://"+addr+"/")
		}},
		{"form_fetch_site_with_referer", func(r *http.Request) {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			r.Header.Set("Referer", "http://"+addr+"/")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := secUpload(t, tc.headers)
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s: upload status = %d, want 403", tc.name, resp.StatusCode)
			}
			if !resp.Close {
				t.Fatal("forbidden upload did not close the connection")
			}
			if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Fatalf("%s: X-Content-Type-Options = %q, want nosniff", tc.name, got)
			}
		})
	}
	if got := received.Load(); got != 0 {
		t.Fatalf("rejected cross-site uploads fired OnReceive %d times, want 0", got)
	}

	// A UPnP sender or kankan's own upload client sends no browser metadata.
	resp := secUpload(t, nil)
	if resp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("non-browser upload status = %d, want 201: %s", resp.StatusCode, raw)
	}

	// Also prove the gate holds without a CORS simple content type.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+addr+mediaUploadPath+"?ext=.mp4&title=csrf", strings.NewReader("fake-media"))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Origin", "http://evil.example")
	denied, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /media/upload: %v", err)
	}
	defer denied.Body.Close()
	_, _ = io.Copy(io.Discard, denied.Body)
	if denied.StatusCode != http.StatusForbidden {
		t.Fatalf("octet-stream cross-origin upload status = %d, want 403", denied.StatusCode)
	}
	if got := received.Load(); got != 1 {
		t.Fatalf("OnReceive calls = %d, want only the accepted upload", got)
	}
	if pushed := round58aRun(t, receiver).pushed; pushed == nil {
		t.Fatal("accepted upload recorded no pushed media")
	}
}

type secUnreadUploadBody struct{ t *testing.T }

func (body secUnreadUploadBody) Read([]byte) (int, error) {
	body.t.Fatal("rejected upload read the request body")
	return 0, io.EOF
}

func TestSecHardeningMediaUploadRejectsBeforeSlotAndBody(t *testing.T) {
	for _, tc := range []struct {
		name     string
		occupied bool
	}{{"slot_available", false}, {"slot_occupied", true}} {
		t.Run(tc.name, func(t *testing.T) {
			run := &receiverRun{
				mediaDir:  t.TempDir(),
				uploadSem: make(chan struct{}, 1),
				onReceive: func(ReceivedMedia) { t.Fatal("rejected upload called OnReceive") },
			}
			if tc.occupied {
				run.uploadSem <- struct{}{}
			}
			req := httptest.NewRequest(http.MethodPost, mediaUploadPath, secUnreadUploadBody{t})
			req.Host = "127.0.0.1:8080"
			req = secWithLoopbackSocket(req)
			req.Header.Set("Origin", "")
			res := httptest.NewRecorder()
			run.ServeHTTP(res, req)
			if res.Code != http.StatusForbidden {
				t.Fatalf("upload status = %d, want 403", res.Code)
			}
		})
	}
}

func secWithLoopbackSocket(req *http.Request) *http.Request {
	local := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}
	return req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, local))
}

func TestSecHardeningMediaUploadTitleUsesMetadataFilter(t *testing.T) {
	received := make(chan ReceivedMedia, 1)
	addr := secStartReceiver(t, &Receiver{OnReceive: func(media ReceivedMedia) { received <- media }})
	want := strings.Repeat("看", maxUploadTitleRunes)
	controls := "\x00\x1f\x7f\u009b\u061c\u200e\u200f\u202e\u2066\u206f"
	title := controls + strings.Repeat("\u206f", maxUploadTitleRunes) + want + "trimmed"
	endpoint := "http://" + addr + mediaUploadPath + "?title=" + url.QueryEscape(title)
	resp, err := http.Post(endpoint, "application/octet-stream", strings.NewReader("media"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload status = %d, want 201", resp.StatusCode)
	}
	var uploaded mediaUploadResponse
	if err := json.NewDecoder(resp.Body).Decode(&uploaded); err != nil {
		t.Fatal(err)
	}
	if uploaded.Title != want {
		t.Fatalf("response title = %q, want %q", uploaded.Title, want)
	}
	select {
	case media := <-received:
		if media.Title != want {
			t.Fatalf("OnReceive title = %q, want %q", media.Title, want)
		}
	default:
		t.Fatal("upload did not call OnReceive")
	}
}

// TestSecHardeningMetadataTitleStripsControlRunes proves XML numeric entities cannot
// smuggle C0, C1, DEL or bidi-override runes into the stored now-playing title.
func TestSecHardeningMetadataTitleStripsControlRunes(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"c1_and_rlo", `x&#x9B;&#x202E;evil`, "xevil"},
		// NUL is not a legal XML character at all, so it is exercised through
		// the characters XML does allow: tab, CR and DEL.
		{"control_and_del", `a&#x9;&#xD;&#x7F;b`, "ab"},
		{"bidi_isolates", `&#x2066;l&#x2069;ove`, "love"},
		{"lrm_rlm_alm", `&#x200E;&#x200F;&#x061C;ok`, "ok"},
		{"only_controls", `&#x9B;&#x202E;`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := metadataTitle(`<DIDL-Lite><item><title>` + tc.body + `</title></item></DIDL-Lite>`)
			if got != tc.want {
				t.Fatalf("metadataTitle = %q, want %q", got, tc.want)
			}
			for _, r := range got {
				if isMetadataControlRune(r) {
					t.Fatalf("metadataTitle kept control rune %U in %q", r, got)
				}
			}
		})
	}

	// Stripping happens before the cap, so a title whose first 512 runes are
	// controls still yields the visible remainder instead of nothing.
	flood := strings.Repeat("&#x9B;", maxMetadataTitleRunes) + "visible"
	if got := metadataTitle(`<DIDL-Lite><item><title>` + flood + `</title></item></DIDL-Lite>`); got != "visible" {
		t.Fatalf("control flood title = %q, want %q", got, "visible")
	}

	// Ordinary text, including legitimate non-ASCII, survives untouched.
	if got := metadataTitle(`<DIDL-Lite><item><title>看 &amp; listen</title></item></DIDL-Lite>`); got != "看 & listen" {
		t.Fatalf("plain title = %q", got)
	}
}

func TestEnforcePeerPinnedClientPreservesCustomizedDefaultTransportTLS(t *testing.T) {
	original := http.DefaultTransport
	http.DefaultTransport = &http.Transport{
		TLSClientConfig:   &tls.Config{ServerName: "peer.example.test", MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2: true,
	}
	t.Cleanup(func() { http.DefaultTransport = original })

	link := PeerLink{Addr: netip.MustParseAddr("192.0.2.44")}
	client := enforcePeerPinnedClient(withPeerLink(t.Context(), link), &http.Client{})
	exchange, ok := client.Transport.(*exchangePinnedTransport)
	if !ok {
		t.Fatalf("transport = %T, want *exchangePinnedTransport", client.Transport)
	}
	single, ok := exchange.inner.(*singleUsePinnedTransport)
	if !ok {
		t.Fatalf("inner transport = %T, want *singleUsePinnedTransport preserving TLS settings", exchange.inner)
	}
	if got := single.transport.TLSClientConfig; got == nil || got.ServerName != "peer.example.test" || got.MinVersion != tls.VersionTLS12 {
		t.Fatalf("pinned transport TLS config = %#v, want the caller's TLS settings", got)
	}
	if !single.transport.ForceAttemptHTTP2 {
		t.Fatal("pinned transport dropped ForceAttemptHTTP2")
	}
}

func TestEnforcePeerPinnedClientPreservesInPlaceDefaultTransportChanges(t *testing.T) {
	original := http.DefaultTransport
	http.DefaultTransport = stockDefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	_ = stockDefaultTransport.Clone()

	link := PeerLink{Addr: netip.MustParseAddr("192.0.2.44")}
	ctx := withPeerLink(t.Context(), link)
	t.Run("TLS", func(t *testing.T) {
		tlsConfig := stockDefaultTransport.TLSClientConfig
		t.Cleanup(func() { stockDefaultTransport.TLSClientConfig = tlsConfig })
		stockDefaultTransport.TLSClientConfig = &tls.Config{ServerName: "peer.example.test", MinVersion: tls.VersionTLS13}
		exchange := enforcePeerPinnedClient(ctx, &http.Client{}).Transport.(*exchangePinnedTransport)
		single, ok := exchange.inner.(*singleUsePinnedTransport)
		if !ok {
			t.Fatalf("inner transport = %T, want a pinned transport with the stock transport's TLS changes", exchange.inner)
		}
		got := single.transport.TLSClientConfig
		if got == nil || got.ServerName != "peer.example.test" || got.MinVersion != tls.VersionTLS13 {
			t.Fatalf("pinned transport TLS config = %#v", got)
		}
	})
	t.Run("protocols", func(t *testing.T) {
		protocols := stockDefaultTransport.Protocols
		t.Cleanup(func() { stockDefaultTransport.Protocols = protocols })
		stockDefaultTransport.Protocols = &http.Protocols{}
		stockDefaultTransport.Protocols.SetHTTP1(true)
		exchange := enforcePeerPinnedClient(ctx, &http.Client{}).Transport.(*exchangePinnedTransport)
		single, ok := exchange.inner.(*singleUsePinnedTransport)
		if !ok {
			t.Fatalf("inner transport = %T, want a pinned transport with the stock transport's protocol changes", exchange.inner)
		}
		if got := single.transport.Protocols; got == nil || !got.HTTP1() || got.HTTP2() {
			t.Fatalf("pinned protocols = %v, want HTTP/1 only", got)
		}
	})
}

func TestEnforcePeerPinnedClientPreservesDefaultForceAttemptHTTP2(t *testing.T) {
	original := http.DefaultTransport
	http.DefaultTransport = &http.Transport{ForceAttemptHTTP2: true}
	t.Cleanup(func() { http.DefaultTransport = original })

	link := PeerLink{Addr: netip.MustParseAddr("192.0.2.44")}
	exchange := enforcePeerPinnedClient(withPeerLink(t.Context(), link), &http.Client{}).Transport.(*exchangePinnedTransport)
	single, ok := exchange.inner.(*singleUsePinnedTransport)
	if !ok || !transportEnablesHTTP2(single.transport) {
		t.Fatalf("inner transport = %T, want a pinned transport with HTTP/2 enabled", exchange.inner)
	}
}

func TestEnforcePeerPinnedClientPoolsDefaultTransport(t *testing.T) {
	link := PeerLink{Addr: netip.MustParseAddr("192.0.2.44")}
	client := enforcePeerPinnedClient(withPeerLink(t.Context(), link), &http.Client{})
	exchange, ok := client.Transport.(*exchangePinnedTransport)
	if !ok {
		t.Fatalf("transport = %T, want *exchangePinnedTransport", client.Transport)
	}
	if _, ok := exchange.inner.(*pinnedPeerTransport); !ok {
		t.Fatalf("inner transport = %T, want the shared per-peer pool", exchange.inner)
	}
}

// TestRemoteMediaURIRejectsHostnameNonHTTPTargets pins Wave-7 R2-C4: only the
// HTTP(S) path can pin a hostname to the address validated at SOAP time. mpv
// and FFmpeg resolve an RTSP/RTMP/RTP/UDP hostname again when they connect, so
// a rebinding answer could reach a private destination; those schemes accept
// only policy-approved IP literals from remote SOAP callers.
func TestRemoteMediaURIRejectsHostnameNonHTTPTargets(t *testing.T) {
	for _, tc := range []struct {
		uri  string
		want bool
	}{
		{"rtsp://203.0.113.10:554/live", true},
		{"rtsps://[2001:db8::1]:554/live", true},
		{"rtmp://203.0.113.10/live", true},
		{"udp://@198.51.100.7:5004", true},
		{"http://203.0.113.10/live.m3u8", true},
		{"https://[2001:db8::1]/live.m3u8", true},
		{"rtsp://media.example.test/live", false},
		{"rtsps://media.example.test/live", false},
		{"rtmp://media.example.test/live", false},
		{"rtmps://media.example.test/live", false},
		{"rtp://media.example.test:5004", false},
		{"udp://@media.example.test:5004", false},
	} {
		t.Run(tc.uri, func(t *testing.T) {
			if got := remoteMediaURIAllowed(t.Context(), tc.uri); got != tc.want {
				t.Fatalf("remoteMediaURIAllowed(%q) = %t, want %t", tc.uri, got, tc.want)
			}
		})
	}
}
