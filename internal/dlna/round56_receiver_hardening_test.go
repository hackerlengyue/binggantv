package dlna

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func round56StartHardeningReceiver(t *testing.T, r *Receiver) (string, *Receiver) {
	t.Helper()
	if r.ListenAddr == "" {
		r.ListenAddr = "127.0.0.1:0"
	}
	r.DisableSSDP = true
	addr, err := r.Start(context.Background())
	if err != nil {
		t.Fatalf("Receiver.Start: %v", err)
	}
	t.Cleanup(func() {
		if err := r.Stop(); err != nil {
			t.Errorf("Receiver.Stop: %v", err)
		}
	})
	return addr, r
}

func round56RawSOAP(t *testing.T, endpoint, serviceType, action, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", `"`+serviceType+"#"+action+`"`)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", action, err)
	}
	return resp
}

func round56AssertSOAPFault(t *testing.T, resp *http.Response, wantStatus int, wantCodes ...int) {
	t.Helper()
	defer resp.Body.Close()
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("HTTP status = %d, want %d", resp.StatusCode, wantStatus)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read fault body: %v", err)
	}
	msg, err := decodeSOAP(raw)
	if err != nil || msg.XMLName.Local != "Fault" {
		t.Fatalf("expected SOAP Fault XML, got err=%v local=%q body=%q", err, msg.XMLName.Local, string(raw))
	}
	faultErr := decodeSOAPFault("test", msg)
	var fault *SOAPFault
	if !errors.As(faultErr, &fault) {
		t.Fatalf("decodeSOAPFault returned %v, want *SOAPFault", faultErr)
	}
	if len(wantCodes) > 0 {
		matched := false
		for _, c := range wantCodes {
			if fault.Code == c {
				matched = true
				break
			}
		}
		if !matched {
			t.Fatalf("UPnP fault code = %d (%s), want one of %v", fault.Code, fault.Description, wantCodes)
		}
	}
}

func TestRound56ReceiverRejectsDangerousAndControlURIs(t *testing.T) {
	ctx := t.Context()
	var callbacks atomic.Int32
	addr, _ := round56StartHardeningReceiver(t, &Receiver{
		FriendlyName: "Hardened TV",
		OnReceive:    func(ReceivedMedia) { callbacks.Add(1) },
	})
	endpoint := "http://" + addr + avTransportPath + "/control"
	client := NewClient(nil)

	const (
		goodURI   = "http://192.0.2.10/good.m3u8"
		goodTitle = "Good Stream"
		goodPos   = 25 * time.Second
	)
	if err := client.SetAVTransportURI(ctx, endpoint, goodURI, goodTitle); err != nil {
		t.Fatalf("seed SetAVTransportURI: %v", err)
	}
	if err := client.Seek(ctx, endpoint, goodPos); err != nil {
		t.Fatalf("seed Seek: %v", err)
	}
	if err := client.Play(ctx, endpoint); err != nil {
		t.Fatalf("seed Play: %v", err)
	}
	baselineCallbacks := callbacks.Load()

	assertStateUnchanged := func(t *testing.T, label string) {
		t.Helper()
		if got := callbacks.Load(); got != baselineCallbacks {
			t.Fatalf("%s: callback count = %d, want %d", label, got, baselineCallbacks)
		}
		ti, err := client.GetTransportInfo(ctx, endpoint)
		if err != nil || ti.CurrentTransportState != "PLAYING" {
			t.Fatalf("%s: transport = %+v, err=%v; want PLAYING", label, ti, err)
		}
		pi, err := client.GetPositionInfo(ctx, endpoint)
		if err != nil || pi.TrackURI != goodURI || pi.RelTime != goodPos {
			t.Fatalf("%s: position = %+v, err=%v; want %s @ %v", label, pi, err, goodURI, goodPos)
		}
	}

	rejectedURIs := []struct {
		name       string
		uri        string
		xmlIllegal bool
	}{
		{"file_scheme", "file:///etc/passwd", false},
		{"file_host", "file://localhost/etc/passwd", false},
		{"file_upper", "FILE:///etc/passwd", false},
		{"smb_scheme", "smb://host/share/a.mp4", false},
		{"cifs_scheme", "cifs://host/share/a.mp4", false},
		{"avdevice_scheme", "avdevice://avfoundation:0", false},
		{"javascript_scheme", "javascript:alert(1)", false},
		{"data_scheme", "data:text/html,<script>alert(1)</script>", false},
		{"ftp_scheme", "ftp://example.test/video.mp4", false},
		{"concat_scheme", "concat:http://192.0.2.10/1.ts|http://192.0.2.10/2.ts", false},
		{"opaque_http", "http:example.test/opaque", false},
		{"empty_host", "http:///etc/passwd", false},
		{"port_out_of_range", "http://example.test:99999/badport", false},
		{"port_zero", "http://example.test:0/zeroport", false},
		{"crlf_mid", "http://example.test/a\r\nX-Injected: 1", false},
		{"crlf_trailing", "http://example.test/a\r\n", false},
		{"crlf_leading", "\r\nhttp://example.test/a", false},
		{"crlf_only", "\r\n", false},
		{"lf_mid", "http://example.test/a\nb", false},
		{"tab_mid", "http://example.test/a\tb", false},
		{"nul_mid", "http://example.test/a\x00b", true},
		{"c0_unit_sep", "http://example.test/a\x1fb", true},
		{"del_char", "http://example.test/a\x7fb", false},
		{"c1_nel", "http://example.test/a\u0085b", false},
		{"oversized_uri", "http://example.test/" + strings.Repeat("a", maxURILength), false},
		{"oversized_padded_uri", strings.Repeat(" ", maxURILength) + "http://example.test/padded", false},
		{"oversized_whitespace_only", strings.Repeat(" ", maxURILength+1), false},
	}

	for _, tc := range rejectedURIs {
		t.Run("SetAVTransportURI/"+tc.name, func(t *testing.T) {
			if canReceiveURI(tc.uri) {
				t.Fatalf("canReceiveURI(%q) = true, want false", tc.uri)
			}
			// Raw SOAP POST with explicit XML escaping for non-NUL control bytes so
			// CR/LF/TAB/C1 arrive decoded into CurrentURI verbatim.
			encodedURI := strings.NewReplacer(
				"&", "&amp;",
				"<", "&lt;",
				">", "&gt;",
				"\r", "&#x0d;",
				"\n", "&#x0a;",
				"\t", "&#x09;",
			).Replace(tc.uri)
			envelope := string(BuildSOAPEnvelope(avTransportType, "SetAVTransportURI",
				instanceZero+"<CurrentURI>"+encodedURI+"</CurrentURI><CurrentURIMetaData></CurrentURIMetaData>"))
			resp := round56RawSOAP(t, endpoint, avTransportType, "SetAVTransportURI", envelope)
			// XML 1.0 illegal bytes (NUL, 0x1F) fail XML decode (402); every valid-XML rejected URI must return exactly 714.
			wantFault := 714
			if tc.xmlIllegal {
				wantFault = 402
			}
			round56AssertSOAPFault(t, resp, http.StatusInternalServerError, wantFault)
			assertStateUnchanged(t, "SetAVTransportURI/"+tc.name)
		})

		t.Run("SetNextAVTransportURI/"+tc.name, func(t *testing.T) {
			encodedURI := strings.NewReplacer(
				"&", "&amp;",
				"<", "&lt;",
				">", "&gt;",
				"\r", "&#x0d;",
				"\n", "&#x0a;",
				"\t", "&#x09;",
			).Replace(tc.uri)
			envelope := string(BuildSOAPEnvelope(avTransportType, "SetNextAVTransportURI",
				instanceZero+"<NextURI>"+encodedURI+"</NextURI><NextURIMetaData></NextURIMetaData>"))
			resp := round56RawSOAP(t, endpoint, avTransportType, "SetNextAVTransportURI", envelope)
			// Unsupported action returns exactly 401 Invalid Action; raw XML-illegal bytes return 402.
			wantFault := 401
			if tc.xmlIllegal {
				wantFault = 402
			}
			round56AssertSOAPFault(t, resp, http.StatusInternalServerError, wantFault)
			assertStateUnchanged(t, "SetNextAVTransportURI/"+tc.name)
		})
	}

	// Also verify via typed Client.SetNextAVTransportURI.
	err := client.SetNextAVTransportURI(ctx, endpoint, "file:///etc/passwd", "evil")
	var fault *SOAPFault
	if !errors.As(err, &fault) || fault.Code != 401 {
		t.Fatalf("Client.SetNextAVTransportURI(file://) = %v, want SOAP fault 401", err)
	}
	assertStateUnchanged(t, "Client.SetNextAVTransportURI")
}

func TestRound56ReceiverAllowsValidNetworkSchemesAndEmptyClear(t *testing.T) {
	ctx := t.Context()
	var (
		mu       sync.Mutex
		received []ReceivedMedia
	)
	addr, _ := round56StartHardeningReceiver(t, &Receiver{
		OnReceive: func(m ReceivedMedia) {
			mu.Lock()
			received = append(received, m)
			mu.Unlock()
		},
	})
	endpoint := "http://" + addr + avTransportPath + "/control"
	client := NewClient(nil)

	validURIs := []struct {
		raw  string
		want string
	}{
		{"http://192.0.2.10/live.m3u8", "http://192.0.2.10/live.m3u8"},
		{"https://192.0.2.10:8443/live.m3u8?k=v", "https://192.0.2.10:8443/live.m3u8?k=v"},
		{"HTTP://192.0.2.10/upper.mp4", "HTTP://192.0.2.10/upper.mp4"},
		{"rtsp://192.0.2.10:554/stream", "rtsp://192.0.2.10:554/stream"},
		{"rtsps://192.0.2.10:322/stream", "rtsps://192.0.2.10:322/stream"},
		{"rtmp://192.0.2.10/live/key", "rtmp://192.0.2.10/live/key"},
		{"rtmps://192.0.2.10/live/key", "rtmps://192.0.2.10/live/key"},
		{"rtp://239.10.0.1:1234", "rtp://239.10.0.1:1234"},
		{"udp://239.10.0.1:1234", "udp://239.10.0.1:1234"},
		{"http://[::1]:8080/ipv6.ts", "http://[::1]:8080/ipv6.ts"},
		{"  http://192.0.2.10/padded.m3u8  ", "http://192.0.2.10/padded.m3u8"},
	}
	for _, tc := range validURIs {
		if err := client.SetAVTransportURI(ctx, endpoint, tc.raw, "Valid"); err != nil {
			t.Fatalf("SetAVTransportURI(%q) failed: %v", tc.raw, err)
		}
		ti, err := client.GetTransportInfo(ctx, endpoint)
		if err != nil || ti.CurrentTransportState != "STOPPED" {
			t.Fatalf("after %q: transport=%+v err=%v", tc.raw, ti, err)
		}
		pi, err := client.GetPositionInfo(ctx, endpoint)
		if err != nil || pi.TrackURI != tc.want {
			t.Fatalf("after %q: TrackURI=%q want %q (err=%v)", tc.raw, pi.TrackURI, tc.want, err)
		}
	}

	// Empty URI clear semantics preserved (both "" and plain spaces "   ").
	for _, empty := range []string{"", "   "} {
		if err := client.SetAVTransportURI(ctx, endpoint, "http://192.0.2.10/before-clear.mp4", "Before"); err != nil {
			t.Fatal(err)
		}
		if err := client.SetAVTransportURI(ctx, endpoint, empty, ""); err != nil {
			t.Fatalf("SetAVTransportURI(%q) clear failed: %v", empty, err)
		}
		ti, err := client.GetTransportInfo(ctx, endpoint)
		if err != nil || ti.CurrentTransportState != "NO_MEDIA_PRESENT" {
			t.Fatalf("after clear %q: transport=%+v err=%v", empty, ti, err)
		}
		pi, err := client.GetPositionInfo(ctx, endpoint)
		if err != nil || pi.TrackURI != "" {
			t.Fatalf("after clear %q: TrackURI=%q err=%v", empty, pi.TrackURI, err)
		}
	}

	mu.Lock()
	gotCount := len(received)
	mu.Unlock()
	wantCount := len(validURIs) + 4
	if gotCount != wantCount {
		t.Fatalf("OnReceive count = %d, want %d", gotCount, wantCount)
	}
}

// round56ZeroReader produces a fixed-length zero-filled body, so streaming an
// oversized chunked upload never allocates it in memory.
type round56ZeroReader struct {
	remaining int64
}

func (c *round56ZeroReader) Read(p []byte) (int, error) {
	if c.remaining <= 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > c.remaining {
		n = c.remaining
	}
	for i := int64(0); i < n; i++ {
		p[i] = 'A'
	}
	c.remaining -= n
	return int(n), nil
}

// round56ReadCountingListener counts the bytes the server reads from accepted
// connections. A client-side count includes bytes still sitting in socket
// buffers that the server never consumed, which made oversized-body assertions
// flaky; measuring at the server removes that ambiguity.
type round56ReadCountingListener struct {
	net.Listener
	bytes *atomic.Int64
}

func (l round56ReadCountingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return round56ReadCountingConn{Conn: conn, bytes: l.bytes}, nil
}

type round56ReadCountingConn struct {
	net.Conn
	bytes *atomic.Int64
}

func (c round56ReadCountingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.bytes.Add(int64(n))
	}
	return n, err
}

// CloseWrite preserves the *net.TCPConn half-close the HTTP server relies on
// when it rejects a request before draining the body.
func (c round56ReadCountingConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

func TestRound56ReceiverRejectsOversizedSOAPBody(t *testing.T) {
	ctx := t.Context()
	var callbacks atomic.Int32
	var serverRead atomic.Int64
	receiver := &Receiver{
		ListenAddr:  "127.0.0.1:0",
		DisableSSDP: true,
		OnReceive:   func(ReceivedMedia) { callbacks.Add(1) },
		listen: func(ctx context.Context, addr string) (net.Listener, error) {
			listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
			if err != nil {
				return nil, err
			}
			return round56ReadCountingListener{Listener: listener, bytes: &serverRead}, nil
		},
	}
	addr, err := receiver.Start(ctx)
	if err != nil {
		t.Fatalf("Receiver.Start: %v", err)
	}
	t.Cleanup(func() {
		if err := receiver.Stop(); err != nil {
			t.Errorf("Receiver.Stop: %v", err)
		}
	})
	endpoint := "http://" + addr + avTransportPath + "/control"

	// A dedicated client without keep-alive reuse keeps each oversized request
	// on its own connection, so the server-side counter attributes reads
	// unambiguously. ExpectContinueTimeout lets the client honor the server's
	// early 413 instead of racing a doomed body write against the close.
	httpClient := &http.Client{Transport: &http.Transport{
		DisableKeepAlives:     true,
		ExpectContinueTimeout: time.Second,
	}}

	// 1. Known Content-Length > 1 MiB. The 100-continue handshake means the
	// server rejects from the headers alone and the body is never sent.
	oversized := bytes.Repeat([]byte("A"), maxXMLSize+4096)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(oversized))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", `"`+avTransportType+`#SetAVTransportURI"`)
	req.Header.Set("Expect", "100-continue")
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("oversized fixed-length POST: %v", err)
	}
	round56AssertSOAPFault(t, resp, http.StatusRequestEntityTooLarge, 402)

	// 2. Chunked (unknown Content-Length) 16 MiB stream bounded by http.MaxBytesReader.
	serverRead.Store(0)
	stream := &round56ZeroReader{remaining: 16 << 20}
	chunkedReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, stream)
	if err != nil {
		t.Fatal(err)
	}
	chunkedReq.ContentLength = -1
	chunkedReq.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	chunkedReq.Header.Set("SOAPAction", `"`+avTransportType+`#SetAVTransportURI"`)
	chunkedResp, err := httpClient.Do(chunkedReq)
	if err != nil {
		t.Fatalf("oversized chunked POST: %v", err)
	}
	round56AssertSOAPFault(t, chunkedResp, http.StatusRequestEntityTooLarge, 402)

	// Verify the server read roughly the SOAP body cap and stopped there. The
	// count includes request headers, chunk framing, one bufio readahead and
	// net/http's bounded post-handler drain, so allow generous slack while
	// staying far below the 16 MiB the client was willing to send.
	read := serverRead.Load()
	if read < int64(maxXMLSize) {
		t.Fatalf("server read %d bytes, want at least the %d-byte body cap before rejecting", read, maxXMLSize)
	}
	if read > int64(maxXMLSize)+(512<<10) {
		t.Fatalf("server drained %d bytes of the 16 MiB chunked stream, want the %d-byte body cap", read, maxXMLSize)
	}
	if callbacks.Load() != 0 {
		t.Fatalf("OnReceive called %d times on oversized requests", callbacks.Load())
	}

	// 3. Server remains healthy after rejecting oversized requests.
	client := NewClient(nil)
	if err := client.SetAVTransportURI(ctx, endpoint, "http://192.0.2.10/healthy.m3u8", "Healthy"); err != nil {
		t.Fatalf("healthy request after oversized rejection failed: %v", err)
	}
	if callbacks.Load() != 1 {
		t.Fatalf("callbacks = %d, want 1", callbacks.Load())
	}
}

func TestRound56ReceiverHTTPTimeoutsSlowlorisAndSecurityHeaders(t *testing.T) {
	ctx := t.Context()
	addr, receiver := round56StartHardeningReceiver(t, &Receiver{FriendlyName: "Timeout TV"})

	// Verify http.Server hardening parameters.
	receiver.mu.Lock()
	srv := receiver.run.server
	receiver.mu.Unlock()
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.WriteTimeout <= 0 ||
		srv.IdleTimeout <= 0 || srv.MaxHeaderBytes <= 0 || srv.MaxHeaderBytes > 64<<10 {
		t.Fatalf("unexpected server limits: ReadHeader=%v Read=%v Write=%v Idle=%v MaxHeader=%d",
			srv.ReadHeaderTimeout, srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout, srv.MaxHeaderBytes)
	}

	// Verify X-Content-Type-Options: nosniff on every response class.
	checkNoSniff := func(name, method, path, body, soapAction string, wantStatus int) {
		t.Helper()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, "http://"+addr+path, r)
		if err != nil {
			t.Fatal(err)
		}
		if soapAction != "" {
			req.Header.Set("SOAPAction", soapAction)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		if resp.StatusCode != wantStatus {
			t.Fatalf("%s: status = %d, want %d", name, resp.StatusCode, wantStatus)
		}
		if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("%s: X-Content-Type-Options = %q, want nosniff", name, got)
		}
	}
	checkNoSniff("description", http.MethodGet, descriptionPath, "", "", http.StatusOK)
	checkNoSniff("avtransport_scpd", http.MethodGet, avTransportPath+"/scpd.xml", "", "", http.StatusOK)
	checkNoSniff("rendering_scpd", http.MethodGet, renderingControlPath+"/scpd.xml", "", "", http.StatusOK)
	checkNoSniff("connmgr_scpd", http.MethodGet, connectionManagerPath+"/scpd.xml", "", "", http.StatusOK)
	checkNoSniff("method_not_allowed", http.MethodDelete, descriptionPath, "", "", http.StatusMethodNotAllowed)
	checkNoSniff("not_found", http.MethodGet, "/unknown/path", "", "", http.StatusNotFound)
	checkNoSniff("soap_200", http.MethodPost, avTransportPath+"/control",
		string(BuildSOAPEnvelope(avTransportType, "GetTransportInfo", instanceZero)),
		`"`+avTransportType+`#GetTransportInfo"`, http.StatusOK)
	checkNoSniff("soap_500_fault", http.MethodPost, avTransportPath+"/control",
		string(BuildSOAPEnvelope(avTransportType, "UnknownAction", instanceZero)),
		`"`+avTransportType+`#UnknownAction"`, http.StatusInternalServerError)

	// Open a slowloris connection that sends incomplete headers and stalls.
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial slowloris: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("POST /AVTransport/control HTTP/1.1\r\nHost: " + addr + "\r\nX-Slow: ")); err != nil {
		t.Fatalf("write partial headers: %v", err)
	}

	// Healthy SOAP request must still succeed while slowloris is parked.
	if ti, err := NewClient(nil).GetTransportInfo(ctx, "http://"+addr+avTransportPath+"/control"); err != nil || ti.CurrentTransportState != "NO_MEDIA_PRESENT" {
		t.Fatalf("healthy request blocked by slowloris: %+v, err=%v", ti, err)
	}

	// Stop() must tear down promptly without waiting for ReadHeaderTimeout (5s).
	start := time.Now()
	if err := receiver.Stop(); err != nil {
		t.Fatalf("Stop during slowloris: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Stop() took %v with active slowloris connection, want < 2s", elapsed)
	}
}

func TestRound56ReceiverXMLEscapingNoInjection(t *testing.T) {
	ctx := t.Context()
	hostileName := `Living <script>alert(1)</script> & "TV" 'Box' ]]> <!-- evil -->`
	addr, _ := round56StartHardeningReceiver(t, &Receiver{FriendlyName: hostileName})

	// 1. Device description XML escaping.
	descURL := "http://" + addr + descriptionPath
	resp, err := http.Get(descURL)
	if err != nil {
		t.Fatal(err)
	}
	rawDesc, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawDesc), "<script>") || strings.Contains(string(rawDesc), "<!-- evil -->") {
		t.Fatalf("unescaped XML found in description.xml: %s", string(rawDesc))
	}
	dev, err := ParseDeviceDescription(descURL, rawDesc)
	if err != nil {
		t.Fatalf("ParseDeviceDescription failed on escaped name: %v", err)
	}
	if dev.FriendlyName != hostileName {
		t.Fatalf("FriendlyName = %q, want %q", dev.FriendlyName, hostileName)
	}

	// 2. All SCPD descriptions parse as valid XML.
	for _, svc := range rendererServices {
		scpdResp, err := http.Get("http://" + addr + svc.path + "/scpd.xml")
		if err != nil {
			t.Fatal(err)
		}
		scpdBody, err := io.ReadAll(scpdResp.Body)
		scpdResp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			XMLName xml.Name `xml:"scpd"`
		}
		if err := xml.Unmarshal(scpdBody, &doc); err != nil {
			t.Fatalf("SCPD %s invalid XML: %v", svc.path, err)
		}
	}

	// 3. CurrentURI and CurrentURIMetaData XML escaping in GetPositionInfo.
	endpoint := "http://" + addr + avTransportPath + "/control"
	client := NewClient(nil)
	hostileURI := `http://192.0.2.20:8080/live.m3u8?a=1&b=<tag>&c="q"&d='s'`
	hostileTitle := `Show <injected/> & "Quotes" 'Single' ]]> <!-- c -->`
	if err := client.SetAVTransportURI(ctx, endpoint, hostileURI, hostileTitle); err != nil {
		t.Fatalf("SetAVTransportURI hostile chars: %v", err)
	}

	rawPosResp := round56RawSOAP(t, endpoint, avTransportType, "GetPositionInfo",
		string(BuildSOAPEnvelope(avTransportType, "GetPositionInfo", instanceZero)))
	rawPosBody, err := io.ReadAll(rawPosResp.Body)
	rawPosResp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if rawPosResp.StatusCode != http.StatusOK {
		t.Fatalf("GetPositionInfo status = %d", rawPosResp.StatusCode)
	}
	if strings.Contains(string(rawPosBody), "<tag>") || strings.Contains(string(rawPosBody), "<injected/>") || strings.Contains(string(rawPosBody), "<!-- c -->") {
		t.Fatalf("unescaped injection payload in GetPositionInfo XML: %s", string(rawPosBody))
	}

	msg, err := decodeSOAP(rawPosBody)
	if err != nil {
		t.Fatalf("decode GetPositionInfo SOAP: %v", err)
	}
	args, err := decodeArguments(msg.Inner)
	if err != nil {
		t.Fatalf("decodeArguments GetPositionInfo: %v", err)
	}
	if args["TrackURI"] != hostileURI {
		t.Fatalf("TrackURI = %q, want %q", args["TrackURI"], hostileURI)
	}
	var didl struct {
		Title string `xml:"item>title"`
		Res   string `xml:"item>res"`
	}
	if err := xml.Unmarshal([]byte(args["TrackMetaData"]), &didl); err != nil {
		t.Fatalf("unmarshal TrackMetaData DIDL-Lite: %v\nraw: %s", err, args["TrackMetaData"])
	}
	if didl.Title != hostileTitle || didl.Res != hostileURI {
		t.Fatalf("DIDL-Lite round-trip mismatch: title=%q res=%q", didl.Title, didl.Res)
	}

	// 4. Malformed injection metadata string in CurrentURIMetaData.
	malformedMeta := `"><injected attr="1"/><!-- broken`
	rawSet := round56RawSOAP(t, endpoint, avTransportType, "SetAVTransportURI",
		string(BuildSOAPEnvelope(avTransportType, "SetAVTransportURI",
			instanceZero+soapArgument("CurrentURI", "http://192.0.2.20/clean.mp4")+soapArgument("CurrentURIMetaData", malformedMeta))))
	rawSet.Body.Close()
	if rawSet.StatusCode != http.StatusOK {
		t.Fatalf("SetAVTransportURI malformed metadata status = %d, want 200", rawSet.StatusCode)
	}
	posInfo, err := client.GetPositionInfo(ctx, endpoint)
	if err != nil || posInfo.TrackURI != "http://192.0.2.20/clean.mp4" {
		t.Fatalf("GetPositionInfo after malformed metadata = %+v, err=%v", posInfo, err)
	}
}

type blockingResponseWriter struct {
	header  http.Header
	status  int
	buf     bytes.Buffer
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *blockingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *blockingResponseWriter) WriteHeader(code int) {
	w.status = code
}

func (w *blockingResponseWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		close(w.entered)
		<-w.release
	})
	return w.buf.Write(p)
}

func TestRound56ReceiverCommandLockSerializationAndAtomicPosition(t *testing.T) {
	ctx := t.Context()
	var (
		receiver       *Receiver
		posProvEntered = make(chan struct{}, 1)
		posProvRelease = make(chan struct{})
		holdPosProv    atomic.Bool

		onRecvEntered = make(chan struct{}, 1)
		onRecvRelease = make(chan struct{})
		holdOnRecv    atomic.Bool

		lockErrMu sync.Mutex
		lockErr   string
		orderMu   sync.Mutex
		order     []string
		trackPos  atomic.Int64
		trackDur  atomic.Int64
	)
	recordErr := func(msg string) {
		lockErrMu.Lock()
		if lockErr == "" {
			lockErr = msg
		}
		lockErrMu.Unlock()
	}
	assertLocked := func(who string) {
		if receiver.run.commands.TryLock() {
			receiver.run.commands.Unlock()
			recordErr(who + " ran without holding command lock")
		}
	}

	const (
		trackAURI = "http://192.0.2.30/track-a.m3u8"
		trackBURI = "http://192.0.2.30/track-b.m3u8"
	)
	trackPos.Store(int64(10 * time.Second))
	trackDur.Store(int64(2 * time.Minute))

	receiver = &Receiver{
		OnReceive: func(media ReceivedMedia) {
			assertLocked("OnReceive(" + media.Action + ")")
			if media.Action == "SetVolume" && holdOnRecv.CompareAndSwap(true, false) {
				orderMu.Lock()
				order = append(order, "soap-volume-enter")
				orderMu.Unlock()
				pos := onRecvEntered
				select {
				case pos <- struct{}{}:
				default:
				}
				<-onRecvRelease
				orderMu.Lock()
				order = append(order, "soap-volume-exit")
				orderMu.Unlock()
			}
			if media.Action == "SetAVTransportURI" && media.URL == trackBURI {
				trackPos.Store(int64(55 * time.Second))
				trackDur.Store(int64(9 * time.Minute))
			}
		},
		PositionProvider: func() (time.Duration, time.Duration) {
			assertLocked("PositionProvider")
			if holdPosProv.CompareAndSwap(true, false) {
				posProvEntered <- struct{}{}
				<-posProvRelease
			}
			return time.Duration(trackPos.Load()), time.Duration(trackDur.Load())
		},
		MediaDurationProvider: func(uint64) time.Duration {
			assertLocked("MediaDurationProvider")
			return time.Duration(trackDur.Load())
		},
	}

	addr, _ := round56StartHardeningReceiver(t, receiver)
	avEndpoint := "http://" + addr + avTransportPath + "/control"
	rcEndpoint := "http://" + addr + renderingControlPath + "/control"
	client := NewClient(nil)

	if err := client.SetAVTransportURI(ctx, avEndpoint, trackAURI, "Track A"); err != nil {
		t.Fatal(err)
	}
	if err := client.Play(ctx, avEndpoint); err != nil {
		t.Fatal(err)
	}

	// 1. Local rendering hook MUST serialize strictly behind SOAP SetVolume + OnReceive.
	holdOnRecv.Store(true)
	soapVolDone := make(chan error, 1)
	go func() {
		soapVolDone <- client.SetVolume(ctx, rcEndpoint, 33)
	}()
	select {
	case <-onRecvEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SetVolume OnReceive")
	}

	localApplied := make(chan struct{})
	vol := 77
	go func() {
		ok := receiver.UpdateRenderingForMedia(1, &vol, nil, func() {
			orderMu.Lock()
			order = append(order, "local-volume")
			orderMu.Unlock()
		})
		if !ok {
			recordErr("UpdateRenderingForMedia returned false")
		}
		close(localApplied)
	}()

	select {
	case <-localApplied:
		close(onRecvRelease)
		t.Fatal("local UpdateRenderingForMedia ran while SOAP OnReceive held command lock")
	case <-time.After(40 * time.Millisecond):
	}
	close(onRecvRelease)

	if err := <-soapVolDone; err != nil {
		t.Fatalf("SetVolume failed: %v", err)
	}
	select {
	case <-localApplied:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for local UpdateRenderingForMedia")
	}
	orderMu.Lock()
	gotOrder := strings.Join(order, ",")
	orderMu.Unlock()
	if gotOrder != "soap-volume-enter,soap-volume-exit,local-volume" {
		t.Fatalf("serialization order = %q, want soap-volume-enter,soap-volume-exit,local-volume", gotOrder)
	}

	// 2. GetPositionInfo must stay atomic with respect to concurrent track switch (no track mixing).
	holdPosProv.Store(true)
	posDone := make(chan PositionInfo, 1)
	posErr := make(chan error, 1)
	go func() {
		pi, err := client.GetPositionInfo(ctx, avEndpoint)
		if err != nil {
			posErr <- err
			return
		}
		posDone <- pi
	}()
	select {
	case <-posProvEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for PositionProvider")
	}

	switchDone := make(chan error, 1)
	go func() {
		switchDone <- client.SetAVTransportURI(ctx, avEndpoint, trackBURI, "Track B")
	}()
	select {
	case err := <-switchDone:
		close(posProvRelease)
		t.Fatalf("SetAVTransportURI completed while GetPositionInfo held command lock: err=%v", err)
	case <-time.After(40 * time.Millisecond):
	}
	close(posProvRelease)

	select {
	case err := <-posErr:
		t.Fatalf("GetPositionInfo failed: %v", err)
	case pi := <-posDone:
		if pi.TrackURI != trackAURI || pi.RelTime != 10*time.Second || pi.TrackDuration != 2*time.Minute {
			t.Fatalf("GetPositionInfo mixed track state: got %+v, want Track A @ 10s/2m", pi)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for GetPositionInfo")
	}
	if err := <-switchDone; err != nil {
		t.Fatalf("SetAVTransportURI(Track B) failed: %v", err)
	}
	if err := client.Stop(ctx, avEndpoint); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}

	lockErrMu.Lock()
	errMsg := lockErr
	lockErrMu.Unlock()
	if errMsg != "" {
		t.Fatal(errMsg)
	}
}

func TestRound56ReceiverCanceledSOAPAndSlowHTTPDoNotHoldLock(t *testing.T) {
	ctx := t.Context()
	var (
		holdPosProv    atomic.Bool
		posProvEntered = make(chan struct{}, 1)
		posProvRelease = make(chan struct{})
		durProvCalls   atomic.Int32
		posProvCalls   atomic.Int32
		onRecvCalls    atomic.Int32
	)
	receiver := &Receiver{
		OnReceive: func(ReceivedMedia) {
			onRecvCalls.Add(1)
		},
		PositionProvider: func() (time.Duration, time.Duration) {
			posProvCalls.Add(1)
			if holdPosProv.CompareAndSwap(true, false) {
				posProvEntered <- struct{}{}
				<-posProvRelease
			}
			return 15 * time.Second, time.Minute
		},
		MediaDurationProvider: func(uint64) time.Duration {
			durProvCalls.Add(1)
			return time.Minute
		},
	}
	addr, _ := round56StartHardeningReceiver(t, receiver)
	avEndpoint := "http://" + addr + avTransportPath + "/control"
	rcEndpoint := "http://" + addr + renderingControlPath + "/control"
	client := NewClient(nil)

	if err := client.SetAVTransportURI(ctx, avEndpoint, "http://192.0.2.35/live.m3u8", "Cancel Test"); err != nil {
		t.Fatal(err)
	}
	if err := client.Play(ctx, avEndpoint); err != nil {
		t.Fatal(err)
	}

	// 1. Already-canceled context must never acquire lock or invoke providers/mutations
	// even when both ctx.Done() and cmdLock are ready simultaneously.
	receiver.mu.Lock()
	run := receiver.run
	receiver.mu.Unlock()

	canceledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	baseDurCalls := durProvCalls.Load()
	basePosCalls := posProvCalls.Load()
	baseRecvCalls := onRecvCalls.Load()
	for range 64 {
		if _, fault, aborted := run.executeSOAPAction(canceledCtx, "Stop", map[string]string{"InstanceID": "0"}); !aborted || fault != nil {
			t.Fatalf("already-canceled Stop: fault=%v aborted=%v, want aborted=true", fault, aborted)
		}
		if _, fault, aborted := run.executeSOAPAction(canceledCtx, "GetPositionInfo", map[string]string{"InstanceID": "0"}); !aborted || fault != nil {
			t.Fatalf("already-canceled GetPositionInfo: fault=%v aborted=%v, want aborted=true", fault, aborted)
		}
	}
	if durProvCalls.Load() != baseDurCalls || posProvCalls.Load() != basePosCalls || onRecvCalls.Load() != baseRecvCalls {
		t.Fatalf("already-canceled SOAP invoked callbacks: dur=%d->%d pos=%d->%d recv=%d->%d",
			baseDurCalls, durProvCalls.Load(), basePosCalls, posProvCalls.Load(), baseRecvCalls, onRecvCalls.Load())
	}

	// 2. Waiting SOAP Stop whose context cancels while another command holds the lock
	// must abort promptly without mutating state or calling MediaDurationProvider.
	holdPosProv.Store(true)
	holderDone := make(chan error, 1)
	go func() {
		_, err := client.GetPositionInfo(ctx, avEndpoint)
		holderDone <- err
	}()
	select {
	case <-posProvEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for lock holder")
	}

	durBeforeWait := durProvCalls.Load()
	recvBeforeWait := onRecvCalls.Load()
	waitCtx, cancelWait := context.WithCancel(ctx)
	type stopExecResult struct {
		fault   *SOAPFault
		aborted bool
	}
	stopEntered := make(chan struct{})
	stopResult := make(chan stopExecResult, 1)
	go func() {
		close(stopEntered)
		_, fault, aborted := run.executeSOAPAction(waitCtx, "Stop", map[string]string{"InstanceID": "0"})
		stopResult <- stopExecResult{fault: fault, aborted: aborted}
	}()
	<-stopEntered
	// Ensure executeSOAPAction is genuinely blocked on the held command lock before canceling.
	select {
	case res := <-stopResult:
		close(posProvRelease)
		t.Fatalf("waiting Stop returned early while lock was held: %+v", res)
	case <-time.After(30 * time.Millisecond):
	}
	cancelWait()

	// Assert server-side executeSOAPAction returns aborted=true BEFORE releasing the lock holder.
	select {
	case res := <-stopResult:
		if !res.aborted || res.fault != nil {
			close(posProvRelease)
			t.Fatalf("canceled waiting Stop returned %+v, want aborted=true fault=nil", res)
		}
	case <-time.After(2 * time.Second):
		close(posProvRelease)
		t.Fatal("server-side waiting Stop did not abort promptly while lock was held")
	}
	close(posProvRelease)
	if err := <-holderDone; err != nil {
		t.Fatalf("holder GetPositionInfo failed: %v", err)
	}
	if durProvCalls.Load() != durBeforeWait || onRecvCalls.Load() != recvBeforeWait {
		t.Fatalf("canceled waiting Stop ran after abort: dur=%d->%d recv=%d->%d",
			durBeforeWait, durProvCalls.Load(), recvBeforeWait, onRecvCalls.Load())
	}
	ti, err := client.GetTransportInfo(ctx, avEndpoint)
	if err != nil || ti.CurrentTransportState != "PLAYING" {
		t.Fatalf("transport state after canceled Stop = %+v (err=%v), want PLAYING", ti, err)
	}

	// 3. Slow HTTP request body read must NOT hold the command lock.
	pr, pw := io.Pipe()
	slowReq, err := http.NewRequestWithContext(ctx, http.MethodPost, avEndpoint, pr)
	if err != nil {
		t.Fatal(err)
	}
	slowReq.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	slowReq.Header.Set("SOAPAction", `"`+avTransportType+`#GetTransportInfo"`)
	slowDone := make(chan error, 1)
	go func() {
		resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(slowReq)
		if err != nil {
			slowDone <- err
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		slowDone <- nil
	}()
	// Write a partial XML prefix so the server enters readXMLBody and stalls.
	if _, err := pw.Write([]byte(`<?xml version="1.0"?><s:Envelope`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(25 * time.Millisecond)

	// Healthy SOAP request and local hook must complete immediately while slow body is stalled.
	if err := client.SetVolume(ctx, rcEndpoint, 64); err != nil {
		_ = pw.Close()
		t.Fatalf("SetVolume blocked by slow HTTP body read: %v", err)
	}
	vol := 65
	if !receiver.UpdateRenderingForMedia(1, &vol, nil, nil) {
		_ = pw.Close()
		t.Fatal("UpdateRenderingForMedia failed while slow HTTP body was stalled")
	}
	_ = pw.Close()
	<-slowDone

	// 4. Slow HTTP response write must NOT hold the command lock.
	bw := &blockingResponseWriter{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	body := BuildSOAPEnvelope(avTransportType, "GetTransportInfo", instanceZero)
	writeReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+avTransportPath+"/control", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	writeReq.Header.Set("SOAPAction", `"`+avTransportType+`#GetTransportInfo"`)
	serveDone := make(chan struct{})
	go func() {
		run.ServeHTTP(bw, writeReq)
		close(serveDone)
	}()
	select {
	case <-bw.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for response Write")
	}
	if err := client.SetVolume(ctx, rcEndpoint, 42); err != nil {
		close(bw.release)
		t.Fatalf("SetVolume blocked by slow HTTP response write: %v", err)
	}
	close(bw.release)
	select {
	case <-serveDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ServeHTTP after releasing Write")
	}
	if bw.status != http.StatusOK {
		t.Fatalf("slow write status = %d, want 200", bw.status)
	}
}

func TestRound56ReceiverConcurrentSOAPAndLifecycleRace(t *testing.T) {
	ctx := t.Context()

	// 1. Stop before Start is idempotent.
	receiver := &Receiver{
		ListenAddr:  "127.0.0.1:0",
		DisableSSDP: true,
		PositionProvider: func() (time.Duration, time.Duration) {
			return 15 * time.Second, time.Minute
		},
		MediaDurationProvider: func(uint64) time.Duration {
			return time.Minute
		},
		OnReceive: func(ReceivedMedia) {},
	}
	if err := receiver.Stop(); err != nil {
		t.Fatalf("Stop before Start: %v", err)
	}

	addr, err := receiver.Start(ctx)
	if err != nil {
		t.Fatalf("first Start: %v", err)
	}
	t.Cleanup(func() { _ = receiver.Stop() })

	// 2. Duplicate Start fails cleanly without disturbing active server.
	if _, err := receiver.Start(ctx); err == nil {
		t.Fatal("second Start succeeded while already running")
	}

	avURL := "http://" + addr + avTransportPath + "/control"
	rcURL := "http://" + addr + renderingControlPath + "/control"
	client := NewClient(&http.Client{Timeout: 3 * time.Second})

	if err := client.SetAVTransportURI(ctx, avURL, "http://192.0.2.40/race.m3u8", "Race"); err != nil {
		t.Fatal(err)
	}

	// 3. Hammer all SOAP actions + local setters concurrently under -race.
	var wg sync.WaitGroup
	for i := range 8 {
		workerID := i
		wg.Go(func() {
			for j := range 12 {
				switch (workerID + j) % 10 {
				case 0:
					_ = client.SetAVTransportURI(ctx, avURL, "http://192.0.2.40/race.m3u8", "Race")
				case 1:
					_ = client.SetAVTransportURI(ctx, avURL, "file:///etc/passwd", "Evil")
				case 2:
					_ = client.SetNextAVTransportURI(ctx, avURL, "smb://evil/share/a.mp4", "Next")
				case 3:
					_ = client.Play(ctx, avURL)
				case 4:
					_ = client.Pause(ctx, avURL)
				case 5:
					_ = client.Stop(ctx, avURL)
				case 6:
					_ = client.Seek(ctx, avURL, time.Duration(j)*time.Second)
				case 7:
					_, _ = client.GetPositionInfo(ctx, avURL)
					_, _ = client.GetTransportInfo(ctx, avURL)
				case 8:
					_ = client.SetVolume(ctx, rcURL, (workerID*10+j)%101)
					_, _ = client.call(ctx, rcURL, renderingControlType, "GetVolume", instanceZero+"<Channel>Master</Channel>")
				case 9:
					_ = client.SetMute(ctx, rcURL, j%2 == 0)
					_, _ = client.call(ctx, rcURL, renderingControlType, "GetMute", instanceZero+"<Channel>Master</Channel>")
				}
			}
		})
	}
	wg.Go(func() {
		for j := range 30 {
			receiver.SetTransportState("PLAYING")
			receiver.SetPosition(time.Duration(j) * time.Second)
			receiver.SetVolumeForMedia(uint64(j%4)+1, 50)
			receiver.SetMuteForMedia(uint64(j%4)+1, j%2 == 0)
		}
	})
	wg.Wait()

	firstDesc, err := fetchDescription(ctx, http.DefaultClient, "http://"+addr+descriptionPath)
	if err != nil {
		t.Fatalf("fetchDescription after stress: %v", err)
	}

	// 4. Concurrent Stop calls are idempotent and race-free.
	var stopWG sync.WaitGroup
	for range 4 {
		stopWG.Go(func() {
			if err := receiver.Stop(); err != nil {
				t.Errorf("concurrent Stop: %v", err)
			}
		})
	}
	stopWG.Wait()
	if err := receiver.Stop(); err != nil {
		t.Fatalf("repeated Stop: %v", err)
	}

	// 5. Restart preserves UDN and serves cleanly, then stops mid-load without races.
	addr2, err := receiver.Start(ctx)
	if err != nil {
		t.Fatalf("restart Start: %v", err)
	}
	secondDesc, err := fetchDescription(ctx, http.DefaultClient, "http://"+addr2+descriptionPath)
	if err != nil {
		t.Fatalf("fetchDescription after restart: %v", err)
	}
	if secondDesc.ID != firstDesc.ID {
		t.Fatalf("restarted UDN = %q, want %q", secondDesc.ID, firstDesc.ID)
	}

	// Fire requests concurrently while stopping.
	avURL2 := "http://" + addr2 + avTransportPath + "/control"
	var midLoadWG sync.WaitGroup
	for range 4 {
		midLoadWG.Go(func() {
			for range 10 {
				_ = client.SetAVTransportURI(ctx, avURL2, "http://192.0.2.40/midstop.m3u8", "MidStop")
				_, _ = client.GetTransportInfo(ctx, avURL2)
			}
		})
	}
	time.Sleep(5 * time.Millisecond)
	if err := receiver.Stop(); err != nil {
		t.Fatalf("Stop mid-load: %v", err)
	}
	midLoadWG.Wait()
}
