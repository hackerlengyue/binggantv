package player

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/source"
	"binggantv/internal/testmedia"
)

// SecFix-10 player-side regression coverage: the FFmpeg argv allowlist and
// hop-by-hop header filtering, and the relay server's session-ID entropy and
// LAN-safe error bodies.

// argPair returns the value following flag in args.
func argPair(args []string, flag string) (string, bool) {
	idx := slices.Index(args, flag)
	if idx < 0 || idx+1 >= len(args) {
		return "", false
	}
	return args[idx+1], true
}

func TestSecFix10HLSArgsCarryRemoteProtocolWhitelist(t *testing.T) {
	opts := StreamOptions{URL: "https://xtream.example/live/index.m3u8"}
	args := BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", false)

	whitelist, ok := argPair(args, "-protocol_whitelist")
	if !ok {
		t.Fatalf("remote HLS args carry no -protocol_whitelist: %v", args)
	}
	for _, forbidden := range []string{"file", "concat", "subfile", "data", "pipe", "fd", "lavfi", "cache"} {
		if slices.Contains(strings.Split(whitelist, ","), forbidden) {
			t.Errorf("remote protocol whitelist grants %q: %q", forbidden, whitelist)
		}
	}
	for _, required := range []string{"http", "https", "tls", "tcp", "crypto", "rtsp", "rtmp", "udp", "rtp"} {
		if !slices.Contains(strings.Split(whitelist, ","), required) {
			t.Errorf("remote protocol whitelist is missing %q: %q", required, whitelist)
		}
	}

	// The allowlist must precede -i: FFmpeg applies -protocol_whitelist to the
	// input that follows it.
	whitelistIdx := slices.Index(args, "-protocol_whitelist")
	inputIdx := slices.Index(args, "-i")
	if whitelistIdx < 0 || inputIdx < 0 || whitelistIdx > inputIdx {
		t.Fatalf("-protocol_whitelist is not before -i: %v", args)
	}
}

func TestSecFix10HLSArgsLocalInputGetsFileOnlyWhitelist(t *testing.T) {
	opts := StreamOptions{URL: filepath.Join(t.TempDir(), "movie.mp4"), AllowLocalFile: true, cacheHTTPInput: true}
	args := BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", false)
	whitelist, ok := argPair(args, "-protocol_whitelist")
	if !ok || whitelist != "file,pipe" {
		t.Fatalf("local input whitelist = %q (present %t), want \"file,pipe\"", whitelist, ok)
	}
	if input, _ := argPair(args, "-i"); input != opts.URL {
		t.Fatalf("local input was changed to %q", input)
	}
}

func TestSecFix10FusionAudioGetsIndependentProtocolWhitelist(t *testing.T) {
	opts := StreamOptions{URL: "https://origin.example/video", FusionAudioURL: "https://origin.example/audio", cacheHTTPInput: true}
	args := BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", false)
	audioIndex := slices.Index(args, opts.FusionAudioURL)
	if audioIndex < 3 || !slices.Equal(args[audioIndex-3:audioIndex], []string{"-protocol_whitelist", ffmpegRemoteProtocols, "-i"}) {
		t.Fatalf("Fusion audio input missing its own remote allowlist: %q", args)
	}
}

func TestSecFix10HLSArgsCacheWrapperKeepsNetworkList(t *testing.T) {
	// The relay only wraps a remote URL in FFmpeg's cache: protocol for a
	// tail-moov MP4. cache is then ours, and the wrapped URL stays remote.
	opts := StreamOptions{URL: "https://origin.example/movie.mp4", cacheHTTPInput: true}
	args := BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", false)
	whitelist, ok := argPair(args, "-protocol_whitelist")
	if !ok {
		t.Fatal("cache: input lost its -protocol_whitelist")
	}
	if !slices.Contains(strings.Split(whitelist, ","), "cache") {
		t.Fatalf("cache: input cannot reopen its wrapper: %q", whitelist)
	}
	for _, forbidden := range []string{"file", "concat", "subfile", "data", "pipe", "fd", "lavfi"} {
		if slices.Contains(strings.Split(whitelist, ","), forbidden) {
			t.Errorf("cache: whitelist grants %q: %q", forbidden, whitelist)
		}
	}
}

func TestSecFix10EncryptedHTTPSHLSWithRealMediaTools(t *testing.T) {
	ffmpeg := FindFFmpeg("")
	ffprobe := FindFFprobe("")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("FFmpeg and FFprobe are required")
	}
	stream := testmedia.MakeSegment(t, ffmpeg, "mpegts")
	key := []byte("sample-test-key!")
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	pad := aes.BlockSize - len(stream)%aes.BlockSize
	encrypted := append(stream, bytes.Repeat([]byte{byte(pad)}, pad)...)
	cipher.NewCBCEncrypter(block, make([]byte, aes.BlockSize)).CryptBlocks(encrypted, encrypted)
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/stream.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:3\n"+
				"#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\n#EXTINF:3.0,\nsegment.ts\n#EXT-X-ENDLIST\n")
		case "/key.bin":
			_, _ = w.Write(key)
		case "/segment.ts":
			_, _ = w.Write(encrypted)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(origin.Close)

	dir := t.TempDir()
	caFile := filepath.Join(dir, "test-ca.pem")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw})
	if err := os.WriteFile(caFile, cert, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", caFile)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	target := origin.URL + "/stream.m3u8"
	metrics, err := ProbeStreamInfoWithProxyOpts(ctx, ffprobe, target, "", nil, "", true, false)
	if err != nil || metrics.Width != testmedia.Width || metrics.Height != testmedia.Height {
		t.Fatalf("probe encrypted HTTPS HLS: metrics=%+v err=%v", metrics, err)
	}
	output := filepath.Join(dir, "out.m3u8")
	opts := StreamOptions{URL: target, IsFinite: true}
	args := BuildFFmpegHLSArgs(opts, target, filepath.Join(dir, "seg_%05d.ts"), output, false)
	if out, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("transmux encrypted HTTPS HLS: %v\n%s", err, out)
	}
	metrics, err = ProbeStreamInfoWithProxyOpts(ctx, ffprobe, output, "", nil, "", true, false)
	if err != nil || metrics.Width != testmedia.Width || metrics.Height != testmedia.Height {
		t.Fatalf("probe transmuxed HLS: metrics=%+v err=%v", metrics, err)
	}
}

func TestSecFix10HeaderBlockDropsHopByHopHeaders(t *testing.T) {
	var b strings.Builder
	writeFFmpegHeaderBlock(&b, "", map[string]string{
		"Transfer-Encoding":   "chunked",
		"Content-Length":      "1024",
		"Proxy-Authorization": "Basic ZXNjYXBlZA==",
		"Proxy-Connection":    "keep-alive",
		"Connection":          "Upgrade",
		"Keep-Alive":          "timeout=5",
		"TE":                  "trailers",
		"Trailer":             "X-Checksum",
		"Upgrade":             "websocket",
		"Host":                "internal.example",
		"X-Scoped":            "kept",
	}, false)

	block := b.String()
	for _, leaked := range []string{"Transfer-Encoding", "Content-Length", "Proxy-Authorization",
		"Proxy-Connection", "Connection:", "Keep-Alive", "TE:", "Trailer", "Upgrade", "Host:"} {
		if strings.Contains(block, leaked) {
			t.Errorf("header block kept hop-by-hop header %q:\n%s", leaked, block)
		}
	}
	if !strings.Contains(block, "X-Scoped: kept\r\n") {
		t.Errorf("header block dropped an ordinary header:\n%s", block)
	}
}

func TestSecFix10HeaderBlockStillDropsControlBytes(t *testing.T) {
	var b strings.Builder
	writeFFmpegHeaderBlock(&b, "", map[string]string{
		"X-Good":    "ok",
		"X-Inject":  "value\r\nX-Smuggled: 1",
		"X-Control": "value\x01",
		"X-Edge":    "value\r\n",
		"\nX-Name":  "value",
		"Bad Name":  "v",
	}, false)
	if block := b.String(); block != "X-Good: ok\r\n" {
		t.Fatalf("unexpected header block: %q", block)
	}
}

func TestSecFix10ProxyUpstreamKeepsCredentialsOutOfArgv(t *testing.T) {
	opts := StreamOptions{
		URL: "https://xtream.example/live/alice/secret/1.ts",
		Headers: map[string]string{
			"Authorization": "Bearer super-secret-token",
			"Cookie":        "sid=super-secret-cookie",
			"X-Api-Key":     "super-secret-key",
		},
		Referer: "https://xtream.example/portal",
	}
	args := BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", true)
	joined := strings.Join(args, "\x00")
	for _, secret := range []string{"super-secret-token", "super-secret-cookie", "super-secret-key"} {
		if strings.Contains(joined, secret) {
			t.Errorf("credential reached FFmpeg argv with useProxyUpstream: %q", secret)
		}
	}
	if slices.Contains(args, "-headers") {
		t.Errorf("useProxyUpstream session still passes -headers: %v", args)
	}
}

func TestSecFix10CredentialHeadersForceProxyUpstream(t *testing.T) {
	// The relay decides useProxyUpstream from the same predicate the FFprobe
	// path uses; every credential-bearing header must set it so nothing leaks
	// into argv or is replayed across a cross-origin redirect.
	for _, headers := range []map[string]string{
		{"Authorization": "Bearer t"},
		{"Cookie": "sid=1"},
		{"X-Api-Key": "k"},
		{"X-Token": "t"},
		{"Proxy-Authorization": "Basic eA=="},
		{"Referer": "https://example.test/"},
	} {
		if !hasCredentialHeaders(headers) {
			t.Errorf("hasCredentialHeaders(%v) = false, want true", headers)
		}
		if !source.HasCredentialHeaders(headers) {
			t.Errorf("source.HasCredentialHeaders(%v) = false, want true", headers)
		}
	}
	for _, headers := range []map[string]string{
		nil,
		{"Accept": "*/*", "User-Agent": "UA", "Range": "bytes=0-", "Accept-Language": "en"},
	} {
		if hasCredentialHeaders(headers) {
			t.Errorf("hasCredentialHeaders(%v) = true, want false", headers)
		}
	}
}

func TestSecFix10SessionIDIs128Bit(t *testing.T) {
	seen := make(map[string]struct{}, 64)
	for range 64 {
		id := newSessionID()
		if len(id) != 32 {
			t.Fatalf("newSessionID() = %q (%d chars), want 32 hex chars (128 bits)", id, len(id))
		}
		for _, r := range id {
			if !strings.ContainsRune("0123456789abcdef", r) {
				t.Fatalf("newSessionID() = %q, not lowercase hex", id)
			}
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("newSessionID() repeated %q within 64 draws", id)
		}
		seen[id] = struct{}{}
	}
}

func TestSecFix10RelayErrorBodyHidesUpstreamAddress(t *testing.T) {
	transportErr := &url.Error{
		Op:  "Get",
		URL: "http://10.0.0.5:8080/live/alice/pass/1.ts",
		Err: errors.New("dial tcp 10.0.0.5:8080: connect: connection refused"),
	}
	got := sanitizedRelayError(transportErr)
	if strings.Contains(got, "10.0.0.5") || strings.Contains(got, "8080") {
		t.Fatalf("sanitizedRelayError leaked an internal address: %q", got)
	}
	if strings.Contains(got, "alice") || strings.Contains(got, "pass") {
		t.Fatalf("sanitizedRelayError leaked credentials: %q", got)
	}
	if got != relayUpstreamFailure {
		t.Fatalf("sanitizedRelayError = %q, want %q", got, relayUpstreamFailure)
	}

	// A plain dial error names the resolved address too, so it is masked.
	dialErr := errors.New(`dial tcp 10.0.0.5:8080: i/o timeout`)
	if got := sanitizedRelayError(dialErr); strings.Contains(got, "10.0.0.5") {
		t.Fatalf("sanitizedRelayError leaked an internal address: %q", got)
	}

	// Transport sentinels that cannot name a host stay legible, because they
	// tell the user the stream ended rather than that the origin refused it.
	for _, benign := range []error{io.ErrUnexpectedEOF, io.EOF} {
		if got := sanitizedRelayError(benign); got != benign.Error() {
			t.Errorf("sanitizedRelayError(%v) = %q, want %q", benign, got, benign.Error())
		}
	}
}

func TestSecFix10RelayServerTimeoutsAndLANBound(t *testing.T) {
	relay := NewRelayServer(true)
	t.Cleanup(func() { _ = relay.Close() })
	if _, _, _, err := relay.ensureStarted(); err != nil {
		t.Fatal(err)
	}
	relay.mu.RLock()
	srv := relay.srv
	relay.mu.RUnlock()
	if srv == nil {
		t.Fatal("relay server was not created")
	}
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.IdleTimeout <= 0 {
		t.Errorf("relay server timeouts = header %v, read %v, idle %v; want all set",
			srv.ReadHeaderTimeout, srv.ReadTimeout, srv.IdleTimeout)
	}
	if srv.MaxHeaderBytes != 16<<10 {
		t.Errorf("relay MaxHeaderBytes = %d, want %d", srv.MaxHeaderBytes, 16<<10)
	}
}

func TestSecFix10BoundedListenerNeverBlocksLocalPeers(t *testing.T) {
	lan := func(port int) *secHardeningTrackedConn {
		return newSecHardeningTrackedConn(&net.TCPAddr{IP: net.IPv4(192, 168, 1, 20), Port: port})
	}
	first, excess, next := lan(4444), lan(4445), lan(4446)
	loop := newSecHardeningTrackedConn(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5555})
	inner := &secHardeningFakeListener{conns: make(chan net.Conn, 4)}
	for _, conn := range []*secHardeningTrackedConn{first, excess, loop, next} {
		inner.conns <- conn
		t.Cleanup(func() { _ = conn.Close() })
	}
	close(inner.conns)
	ln, ok := newBoundedListener(inner, 1).(*boundedListener)
	if !ok {
		t.Fatal("newBoundedListener returned the unwrapped listener")
	}
	type acceptResult struct {
		conn net.Conn
		err  error
	}
	accept := func() net.Conn {
		t.Helper()
		result := make(chan acceptResult, 1)
		go func() {
			conn, err := ln.Accept()
			result <- acceptResult{conn, err}
		}()
		select {
		case r := <-result:
			if r.err != nil {
				t.Fatal(r.err)
			}
			return r.conn
		case <-time.After(5 * time.Second):
			t.Fatal("Accept blocked behind the LAN pool")
			return nil
		}
	}
	accepted := accept()
	if c, ok := accepted.(*boundedConn); !ok || c.Conn != first || len(ln.slots) != 1 {
		t.Fatal("first network peer did not occupy the single slot")
	}
	if got := accept(); got != loop {
		t.Fatal("Accept did not return the loopback connection untouched")
	}
	select {
	case <-excess.closed:
	default:
		t.Fatal("excess network peer was not closed")
	}
	_ = loop.Close()
	if len(ln.slots) != 1 {
		t.Fatal("loopback connection affected the network slot")
	}
	_ = accepted.Close()
	replacement := accept()
	if c, ok := replacement.(*boundedConn); !ok || c.Conn != next {
		t.Fatal("closing the first network peer did not free its slot")
	}
	_ = accepted.Close()
	if len(ln.slots) != 1 {
		t.Fatal("repeated Close released the replacement peer's slot")
	}
	_ = replacement.Close()
	if len(ln.slots) != 0 {
		t.Fatal("network slot was not released")
	}
}

// RedTeam-08 SecFix-11 player-side regression coverage: a public-origin stream
// may not be pivoted into the local network by a playlist URI or a redirect, and
// the LAN connection cap must never be able to starve local playback.

// secHardeningPublicSession builds a relay session whose stream started at a
// public URL, so segment fetches and redirects are held to public destinations.
func secHardeningPublicSession(t *testing.T, id string, client *http.Client) *Session {
	t.Helper()
	sess := &Session{ID: id, OriginalURL: "https://origin.example/live/index.m3u8", client: client,
		originHeaders: relayHeaderTemplate(nil, "sec-hardening"), jar: newOriginScopedCookieJar()}
	sess.crossHeaders = sess.originHeaders
	return sess
}

func TestSecFix11PublicPlaylistCannotReferenceInternalSegments(t *testing.T) {
	// A public manifest that names a metadata endpoint or a loopback service must
	// be refused as a whole, and the disallowed URI must never be registered as a
	// fetchable relay target.
	for _, blocked := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://127.0.0.1:8080/secret",
		"https://localhost/admin",
		"http://[::1]/internal",
		"http://10.0.0.1/private",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://2130706433/secret",
	} {
		t.Run(blocked, func(t *testing.T) {
			var fetched []string
			client := &http.Client{Transport: round28ProbeTransport(func(req *http.Request) (*http.Response, error) {
				fetched = append(fetched, req.URL.String())
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{
					"Content-Type": {"application/vnd.apple.mpegurl"}}, Request: req,
					Body: &round28ProbeBody{Reader: strings.NewReader("#EXTM3U\n#EXTINF:2,\n" + blocked + "\n#EXT-X-ENDLIST\n")}}, nil
			})}
			relay := NewRelayServer(false)
			sess := secHardeningPublicSession(t, "demo-pub", client)
			relay.sessions[sess.ID] = sess
			upstream := "https://origin.example/live/index.m3u8"
			token := sess.registerAllowedURL(upstream)
			w := httptest.NewRecorder()
			relay.handleProxy(w, httptest.NewRequest(http.MethodGet, "/proxy/demo-pub/stream.m3u8?t="+token, nil))
			if w.Code != http.StatusBadGateway {
				t.Fatalf("public playlist referencing %q returned HTTP %d, want 502\n%s", blocked, w.Code, w.Body)
			}
			if !slices.Equal(fetched, []string{"https://origin.example/live/index.m3u8"}) {
				t.Fatalf("relay fetched the disallowed segment %q", blocked)
			}
			// The batch aborted, so no token may resolve to the internal URI, and
			// the disallowed location must not appear anywhere in the response.
			if strings.Contains(w.Body.String(), blocked) {
				t.Fatalf("response echoes the disallowed location %q:\n%s", blocked, w.Body)
			}
			if strings.Contains(w.Header().Get("Location"), "169.254") {
				t.Fatalf("relay published a redirect to %q", w.Header().Get("Location"))
			}
		})
	}
}

func TestSecFix11LocalPlaylistStillReferencesInternalSegments(t *testing.T) {
	// The guard must not touch a stream whose own origin is internal: a LAN or
	// loopback source legitimately serves segments from the same internal host.
	client := &http.Client{Transport: round28ProbeTransport(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{
			"Content-Type": {"application/vnd.apple.mpegurl"}}, Request: req,
			Body: &round28ProbeBody{Reader: strings.NewReader("#EXTM3U\n#EXTINF:2,\nhttp://192.168.1.20/seg/1.ts\n#EXT-X-ENDLIST\n")}}, nil
	})}
	for _, initial := range []string{"http://127.0.0.1:8080/live.m3u8", "http://192.168.1.20:8080/live.m3u8"} {
		relay := NewRelayServer(false)
		upstream := "https://cdn.example/selected-variant.m3u8"
		sess := &Session{ID: "demo-lan", initialURL: initial, OriginalURL: upstream, client: client,
			originHeaders: relayHeaderTemplate(nil, "sec-hardening"), jar: newOriginScopedCookieJar()}
		sess.crossHeaders = sess.originHeaders
		relay.sessions[sess.ID] = sess
		token := sess.registerAllowedURL(upstream)
		w := httptest.NewRecorder()
		relay.handleProxy(w, httptest.NewRequest(http.MethodGet, "/proxy/demo-lan/stream.m3u8?t="+token, nil))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "/proxy/demo-lan/seg.ts?t=") {
			t.Fatalf("%s playlist returned HTTP %d\n%s", initial, w.Code, w.Body)
		}
	}
}

func TestSecFix23RelayDoesNotEchoRestrictedRedirect(t *testing.T) {
	const location = "http://127.0.0.1/internal"
	for _, upstreamStatus := range []int{http.StatusFound, http.StatusMultipleChoices} {
		for _, initial := range []string{"https://origin.example/index.m3u8", "http://192.168.1.20/index.m3u8"} {
			t.Run(initial+"/"+http.StatusText(upstreamStatus), func(t *testing.T) {
				client := &http.Client{Transport: round28ProbeTransport(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() == location {
						return &http.Response{StatusCode: http.StatusOK, Request: req,
							Body: io.NopCloser(strings.NewReader("segment"))}, nil
					}
					return &http.Response{StatusCode: upstreamStatus, Request: req,
						Header: http.Header{"Location": {location}},
						Body:   io.NopCloser(strings.NewReader(location))}, nil
				})}
				relay := NewRelayServer(false)
				sess := secHardeningPublicSession(t, "demo-redirect", client)
				sess.initialURL = initial
				relay.sessions[sess.ID] = sess
				token := sess.registerAllowedURL("https://cdn.example/seg.ts")
				w := httptest.NewRecorder()
				relay.handleProxy(w, httptest.NewRequest(http.MethodGet, "/proxy/"+sess.ID+"/seg.ts?t="+token, nil))
				if strings.Contains(initial, "origin.example") {
					if w.Code != http.StatusBadGateway || w.Header().Get("Location") != "" || strings.Contains(w.Body.String(), location) {
						t.Fatalf("public redirect returned HTTP %d, Location %q, body %q", w.Code, w.Header().Get("Location"), w.Body.String())
					}
				} else {
					want := upstreamStatus
					if want == http.StatusFound {
						want = http.StatusOK
					}
					if w.Code != want {
						t.Fatalf("LAN initial origin returned HTTP %d, want %d", w.Code, want)
					}
				}
			})
		}
	}
}

func TestSecFix11PublicOriginRedirectToLoopbackRejected(t *testing.T) {
	var hits, redirects atomic.Int32
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer internal.Close()

	// A real origin at a loopback address that plays the part of a public one:
	// both the entry URL and the redirect target are this host, and only the
	// explicit classification says the start is public and the target internal.
	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		redirects.Add(1)
		http.Redirect(w, req, internal.URL+"/secret", http.StatusFound)
	}))
	defer public.Close()

	// A public origin may not redirect the relay to a loopback service.
	allowRestricted := isRelayRestrictedHost(relayURLHostname("https://origin.example/live.m3u8"))
	if allowRestricted {
		t.Fatal("a public origin was classified as internal")
	}
	c := wrapRelayScopedClient(public.Client(), newOriginScopedCookieJar(), "https://origin.example/live.m3u8", allowRestricted)
	req, _ := http.NewRequest(http.MethodGet, public.URL+"/live.m3u8", nil)
	resp, err := c.Do(req)
	if err == nil || !errors.Is(err, errRelayRestrictedTarget) {
		t.Fatalf("public-origin redirect to loopback: err = %v, want errRelayRestrictedTarget", err)
	}
	if resp != nil {
		_ = resp.Body.Close()
	}
	if hits.Load() != 0 {
		t.Fatalf("relay followed a public-origin redirect into loopback (%d hits)", hits.Load())
	}

	// The session path uses the same rule: a public session's segment fetch may
	// not be redirected to an internal address either.
	sess := secHardeningPublicSession(t, "demo-pub", public.Client())
	redirectClient := wrapRelayScopedClient(sess.client, sess.jar, public.URL+"/seg.ts", !sess.isPublicOrigin())
	req2, _ := http.NewRequest(http.MethodGet, public.URL+"/seg.ts", nil)
	resp2, err := redirectClient.Do(req2)
	if err == nil || !errors.Is(err, errRelayRestrictedTarget) {
		t.Fatalf("public session segment redirect: err = %v, want errRelayRestrictedTarget", err)
	}
	if resp2 != nil {
		_ = resp2.Body.Close()
	}
	if hits.Load() != 0 {
		t.Fatalf("public session followed a redirect to an internal address (%d hits)", hits.Load())
	}

	// A local/LAN origin keeps the old behaviour: its redirects may stay internal,
	// so the internal endpoint is reached.
	before := redirects.Load()
	local := wrapRelayScopedClient(public.Client(), nil, "http://127.0.0.1:8080/live.m3u8", true)
	req3, _ := http.NewRequest(http.MethodGet, public.URL+"/live.m3u8", nil)
	resp3, err := local.Do(req3)
	if err != nil {
		t.Fatalf("local-origin redirect failed: %v", err)
	}
	_ = resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK || redirects.Load() != before+1 || hits.Load() != 1 {
		t.Fatalf("local-origin redirect status=%d, origin hits=%d, target hits=%d", resp3.StatusCode, redirects.Load(), hits.Load())
	}
}

// secHardeningTrackedConn reports a scripted remote address and records Close.
type secHardeningTrackedConn struct {
	net.Conn
	remote net.Addr
	closed chan struct{}
	once   sync.Once
}

func newSecHardeningTrackedConn(remote net.Addr) *secHardeningTrackedConn {
	return &secHardeningTrackedConn{remote: remote, closed: make(chan struct{})}
}

func (c *secHardeningTrackedConn) RemoteAddr() net.Addr { return c.remote }

func (c *secHardeningTrackedConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

// secHardeningFakeListener hands out scripted connections so a test can choose
// each peer's remote address.
type secHardeningFakeListener struct {
	conns chan net.Conn
}

func (l *secHardeningFakeListener) Accept() (net.Conn, error) {
	conn, ok := <-l.conns
	if !ok {
		return nil, net.ErrClosed
	}
	return conn, nil
}

func (l *secHardeningFakeListener) Close() error   { return nil }
func (l *secHardeningFakeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

func TestSecFix11RestrictedHostClassification(t *testing.T) {
	for _, restricted := range []string{
		"127.0.0.1", "127.1", "2130706433", "0x7f000001", "0177.0.0.1", "localhost", "a.localhost",
		"::1", "[::1]", "10.0.0.1", "172.16.5.4", "192.168.0.1", "100.64.0.1", "169.254.169.254",
		"fe80::1", "fc00::1", "fd00::1", "0.0.0.0", "::", "224.0.0.1", "ff02::1", "255.255.255.255",
		"metadata.google.internal", "METADATA.GOOG.", "metadata.azure.internal", "instance-data",
		"instance-data.ec2.internal", "::ffff:127.0.0.1", "64:ff9b::7f00:1", "64:ff9b:1:ffff:ffff:ffff:ffff:ffff",
		"64:ff9b:1:abcd::0808:0808", "2002:7f00:1::", "2001:0:4136:e378:8000:63bf:f5ff:fffe", "::7f00:1",
		"64:ff9b:1:abcd::1%en0",
	} {
		if !isRelayRestrictedHost(restricted) {
			t.Errorf("isRelayRestrictedHost(%q) = false, want true", restricted)
		}
	}
	for _, public := range []string{"origin.example", "8.8.8.8", "2606:4700::1111", "cdn.example.test", ""} {
		if isRelayRestrictedHost(public) {
			t.Errorf("isRelayRestrictedHost(%q) = true, want false", public)
		}
	}
}

func TestSecFix23DialGuardPinsValidatedResolution(t *testing.T) {
	var dialed []string
	var answers []netip.Addr
	var lookupErr error
	dialErr := errors.New("dial reached")
	guard := relayRestrictedDialGuard(func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		return nil, dialErr
	}, func(_ context.Context, _, host string) ([]netip.Addr, error) {
		if host != "cdn.example." {
			t.Fatalf("lookup host = %q, want cdn.example.", host)
		}
		return answers, lookupErr
	})
	for _, blocked := range []string{"169.254.169.254:80", "127.0.0.1:8080", "[::1]:9000", "10.1.2.3:443", "localhost:8080"} {
		if _, err := guard(t.Context(), "tcp", blocked); !errors.Is(err, errRelayRestrictedTarget) {
			t.Errorf("dial guard allowed %q: %v", blocked, err)
		}
	}
	answers = []netip.Addr{netip.MustParseAddr("203.0.113.7"), netip.MustParseAddr("127.0.0.1")}
	if _, err := guard(t.Context(), "tcp", "cdn.example.:443"); !errors.Is(err, errRelayRestrictedTarget) {
		t.Fatalf("mixed DNS answer returned %v", err)
	}
	lookupErr = errors.New("lookup failed")
	if _, err := guard(t.Context(), "tcp", "cdn.example.:443"); !errors.Is(err, lookupErr) {
		t.Fatalf("failed DNS lookup returned %v", err)
	}
	if len(dialed) != 0 {
		t.Fatalf("unverified targets reached the dialer: %v", dialed)
	}
	lookupErr = nil
	answers[1] = netip.MustParseAddr("2001:db8::1")
	if _, err := guard(t.Context(), "tcp", "cdn.example.:443"); !errors.Is(err, dialErr) {
		t.Fatalf("verified addresses returned %v", err)
	}
	if want := []string{"203.0.113.7:443", "[2001:db8::1]:443"}; !slices.Equal(dialed, want) {
		t.Fatalf("dialed %v, want %v", dialed, want)
	}
}

func TestSecFix23RelayDialGuardFollowsProxyDecision(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Hostname() != "cdn.example" {
			t.Error("proxy got unexpected target", req.URL)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	var decisions atomic.Int32
	var tlsDials atomic.Int32
	client, err := buildStreamHTTPClient(StreamOptions{
		URL: "https://origin.example/live.m3u8",
		HTTPClient: &http.Client{Transport: &http.Transport{
			Proxy: func(req *http.Request) (*url.URL, error) {
				decisions.Add(1)
				if req.URL.Hostname() == "cdn.example" {
					return proxyURL, nil
				}
				return nil, nil
			},
			DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
				tlsDials.Add(1)
				return nil, errors.New("unguarded TLS dial")
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	resp, err := client.Get("http://cdn.example/seg.ts")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || decisions.Load() != 1 {
		t.Fatalf("proxied response status=%d, proxy decisions=%d", resp.StatusCode, decisions.Load())
	}

	// Inspect the selected direct transport so the URL-level guard cannot hide a
	// gap in the HTTP or TLS connection setup.
	direct := baseHTTPTransport(client.Transport)
	for _, scheme := range []string{"http", "https"} {
		req := httptest.NewRequest(http.MethodGet, scheme+"://127.0.0.1:1/seg.ts", nil)
		if _, err := direct.RoundTrip(req); !errors.Is(err, errRelayRestrictedTarget) {
			t.Errorf("direct %s connection returned %v", scheme, err)
		}
	}
	if tlsDials.Load() != 0 {
		t.Fatalf("direct HTTPS request reached the unguarded TLS hook %d times", tlsDials.Load())
	}
}

// RedTeam-16 SecFix-24: a file:// URL naming a routable share host must not
// reach an external player. Handing `file://attacker.example/share/x.mp4` to
// VLC/mpv/IINA makes the player open an SMB share, and on Windows that offers
// the signed-in user's NTLM hash to whoever answers for the name.
//
// Single-label share names stay allowed on purpose: `file://nas/share/x.mp4`
// is this app's own file-URL round trip (see TestRound54ExternalWindows…) and
// has always been supported, so only dotted and IP-literal hosts are refused.
func TestSecFix24ExternalTargetRejectsRemoteShareHosts(t *testing.T) {
	for _, goos := range []string{"darwin", "linux", "windows"} {
		for _, raw := range []string{
			"file://attacker.example/share/x.mp4",
			"file://evil.test/share/x.mp4",
			"file://sub.attacker.example/share/x.mp4",
			"file://192.168.1.9/share/x.mp4",
			"file://10.0.0.5/share/x.mp4",
			"file://[::1]/share/x.mp4",
			"file://2130706433/share/x.mp4",
			"file://0x7f000001/share/x.mp4",
			"file://017700000001/share/x.mp4",
		} {
			target, isLocal, err := prepareExternalTarget(raw, goos)
			if err == nil {
				t.Errorf("%s %q: accepted as %q (local=%t)", goos, raw, target, isLocal)
				continue
			}
			// The address can carry credentials, so the reason must not echo it.
			for _, leak := range []string{"attacker", "evil", "192.168", "10.0.0"} {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("%s %q: error echoes the address: %v", goos, raw, err)
				}
			}
			if isLocal || target != "" {
				t.Errorf("%s %q: rejection returned (%q, local=%t)", goos, raw, target, isLocal)
			}
		}
	}
}

// The shapes that must keep working: local paths, localhost, Windows drives,
// and single-label LAN shares.
func TestSecFix24ExternalTargetKeepsLocalAndLANShareShapes(t *testing.T) {
	cases := []struct {
		goos, in, want string
	}{
		{"darwin", "file:///tmp/a%20b.mp4", "/tmp/a b.mp4"},
		{"linux", "file:///tmp/a%20b.mp4", "/tmp/a b.mp4"},
		{"windows", "file:///C:/v/a%20b.mp4", `C:\v\a b.mp4`},
		{"darwin", "file://localhost/tmp/demo.mp4", "/tmp/demo.mp4"},
		{"windows", "file://localhost/C:/demo.mp4", `C:\demo.mp4`},
		{"windows", "file://nas/share/movie.mp4", `\\nas\share\movie.mp4`},
		{"linux", "file://nas/share/movie.mp4", "//nas/share/movie.mp4"},
		{"windows", "file://nas01/share/movie.ts", `\\nas01\share\movie.ts`},
		{"windows", "file://host/share/movie.mp4", `\\host\share\movie.mp4`},
	}
	for _, c := range cases {
		target, isLocal, err := prepareExternalTarget(c.in, c.goos)
		if err != nil || target != c.want || !isLocal {
			t.Errorf("%s %q: got (%q, local=%t, %v), want (%q, local=true)", c.goos, c.in, target, isLocal, err, c.want)
		}
	}
}

// The LAN case is a documented, deliberate allowance rather than an oversight:
// pin the decision here so narrowing it later is a conscious choice.
func TestSecFix24ShareHostPredicateBoundary(t *testing.T) {
	for _, host := range []string{
		"attacker.example", "evil.test", "192.168.1.9", "10.0.0.5", "::1", "[::1]", "fd00::1",
		"2130706433", "0x7f000001", "0X7F000001", "017700000001", "127.1",
	} {
		if !fileURLRemoteShareHostRejected(host) {
			t.Errorf("fileURLRemoteShareHostRejected(%q) = false, want true", host)
		}
	}
	for _, host := range []string{"", "localhost", "LOCALHOST", "nas", "nas01", "host", "media-server"} {
		if fileURLRemoteShareHostRejected(host) {
			t.Errorf("fileURLRemoteShareHostRejected(%q) = true, want false", host)
		}
	}
	// Windows drive and extended-drive file URLs are local, not shares.
	for _, local := range []string{`C:\v\a.mp4`, "/tmp/a.mp4", `\\?\C:\v\a.mp4`, `\\?\UNC\nas\share\a.mp4`, `\\nas\share\a.mp4`} {
		want := ""
		if local == `\\nas\share\a.mp4` || strings.HasSuffix(local, `UNC\nas\share\a.mp4`) {
			want = "nas"
		}
		if got := uncHostOfLocalPath(local); got != want {
			t.Errorf("uncHostOfLocalPath(%q) = %q, want %q", local, got, want)
		}
	}
}

// Negative audio delay must advance audio relative to its own clock. An
// atrim=start/asetpts=PTS-STARTPTS pair trims nothing on a live stream with a
// large non-zero PTS and then rebases audio to zero while stream-copy video
// keeps the original clock, desynchronising (or stalling) playback.
func TestSecFixW6NegativeAudioDelayKeepsStreamClock(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts StreamOptions
		want string
	}{
		{
			"negative delay",
			StreamOptions{URL: "https://origin.example/live", AudioDelayMs: -200},
			"asetpts=PTS-0.200/TB,atrim=start=0",
		},
		{
			"negative delay with forced sync",
			StreamOptions{URL: "https://origin.example/live", AudioDelayMs: -200, ForceAVSync: true},
			"asetpts=PTS-0.200/TB,atrim=start=0,aresample=async=1",
		},
		{
			"forced sync only",
			StreamOptions{URL: "https://origin.example/live", ForceAVSync: true},
			"aresample=async=1",
		},
		{
			"positive delay",
			StreamOptions{URL: "https://origin.example/live", AudioDelayMs: 200},
			"adelay=200:all=1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := BuildFFmpegHLSArgs(tc.opts, tc.opts.URL, "seg_%05d.ts", "index.m3u8", false)
			audioFilter, ok := argPair(args, "-af")
			if !ok || audioFilter != tc.want {
				t.Fatalf("-af = %q (present %t), want %q", audioFilter, ok, tc.want)
			}
			for _, forbidden := range []string{"PTS-STARTPTS", "first_pts=0"} {
				if strings.Contains(audioFilter, forbidden) {
					t.Fatalf("audio filter %q rebases timestamps via %q", audioFilter, forbidden)
				}
			}
		})
	}
}

// Probe requests must follow the relay's header precedence: a per-channel
// User-Agent header wins over the fallback field, and an invalid Referer must
// be dropped instead of making net/http reject the whole probe request.
func TestSecFixW6ProbeHeadersMatchRelayPrecedence(t *testing.T) {
	opts := StreamOptions{
		Headers:   map[string]string{"User-Agent": "channel-agent", "Referer": "https://channel.example/"},
		UserAgent: "fallback-agent",
		Referer:   "https://override.example/",
	}
	req := httptest.NewRequest(http.MethodGet, "https://origin.example/live", nil)
	applyRelayProbeHeaders(req, opts, nil)
	if got := req.Header.Get("User-Agent"); got != "channel-agent" {
		t.Fatalf("probe User-Agent = %q, want the per-channel %q", got, "channel-agent")
	}
	if got := req.Header.Get("Referer"); got != "https://override.example/" {
		t.Fatalf("probe Referer = %q, want the dedicated override", got)
	}

	invalid := StreamOptions{UserAgent: "fallback-agent", Referer: "https://origin.example/\x01bad"}
	req = httptest.NewRequest(http.MethodGet, "https://origin.example/live", nil)
	applyRelayProbeHeaders(req, invalid, nil)
	if got := req.Header.Get("Referer"); got != "" {
		t.Fatalf("invalid Referer reached the probe request: %q", got)
	}
	if got := req.Header.Get("User-Agent"); got != "fallback-agent" {
		t.Fatalf("fallback User-Agent = %q", got)
	}
}

// ProbeStreamInfoWithProxyOpts must enforce the same input allowlist as
// StartSession: unvalidated FFmpeg protocols bypass the HTTP SSRF guard, and a
// bare "-" names FFmpeg's stdin.
func TestSecFixW6ProbeRejectsUnvalidatedInput(t *testing.T) {
	ffprobe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		target string
		want   string
	}{
		{"tcp://127.0.0.1:6379", "不支持的流媒体协议或地址格式"},
		{"tls://origin.example.test:443", "不支持的流媒体协议或地址格式"},
		{"httpproxy://origin.example.test/stream", "不支持的流媒体协议或地址格式"},
		{"crypto+http://origin.example.test/stream", "不支持的流媒体协议或地址格式"},
		{"-", "不支持的探测地址"},
		{"", "不支持的探测地址"},
		{"   ", "不支持的探测地址"},
		{"pipe:0", "不支持的探测地址"},
		{"PIPE:0", "不支持的探测地址"},
		{"fd:3", "不支持的探测地址"},
		{"concat:/tmp/a.ts|/tmp/b.ts", "不支持的探测地址"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			if _, err := ProbeStreamInfoWithProxyOpts(t.Context(), ffprobe, tc.target, "", nil, "", true, false); err == nil || err.Error() != tc.want {
				t.Fatalf("probe error = %v, want %q (ffprobe must not be started)", err, tc.want)
			}
		})
	}
	// A literal local path that merely contains a protocol name is not a
	// pseudo-protocol and stays probeable.
	for _, literal := range []string{"/tmp/pipe:0.ts", "/media/fd:3", "C:\\media\\concat:1.ts", "clip.mp4"} {
		if isProbePseudoProtocol(literal) {
			t.Errorf("isProbePseudoProtocol(%q) = true, want a literal path", literal)
		}
	}
}

// The entire preselection tag rewrite must stay allocation-bounded when
// hundreds of thousands of unrelated attributes precede the actual URI.
func TestHLSPreselectAttributeScanIsAllocationBounded(t *testing.T) {
	const padding = `X="a",`
	const absolute = "https://origin.example/live/audio.m3u8"
	prefix := "#EXT-X-MEDIA:" + strings.Repeat(padding, (1<<20)/len(padding)) + `URI="`
	line, want := prefix+`audio.m3u8"`, prefix+absolute+`"`
	base, err := url.Parse("https://origin.example/live/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	var got string
	allocs := testing.AllocsPerRun(3, func() {
		got, err = resolveHLSPreselectTag(line, base, source.MaxExpandedHLSPlaylistBytes, false, false)
	})
	if err != nil || got != want {
		t.Fatalf("preselection attribute rewrite returned %d bytes, %v; want %d bytes with the URI resolved", len(got), err, len(want))
	}
	if allocs > 64 {
		t.Fatalf("preselection attribute rewrite allocated %.0f times for %d bytes; want at most 64 allocations", allocs, len(line))
	}

	// A URI hidden after the padding is still found, and the grammar matches
	// only what the attribute anchor allows: a second URI glued directly to a
	// closing quote is not a new attribute because the name cannot start there.
	hidden := strings.Repeat(padding, 1024) + `URI="file:///etc/passwd"`
	var found []string
	if err := forEachHLSPreselectURI(hidden, func(value string) error {
		found = append(found, value)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0] != "file:///etc/passwd" {
		t.Fatalf("hidden URI scan = %q, want the trailing URI", found)
	}

	for _, tc := range []struct {
		attrs string
		want  string
	}{
		{`URI="a"`, "a"},
		{`URI = "a"`, "a"},
		{`=URI="a"`, "a"},
		{`METHOD=AES-128,URI="key.bin"`, "key.bin"},
		{`METHOD=AES-128 URI="file:///etc/passwd"`, "file:///etc/passwd"},
		{`X="a",SERVER-URI="https://origin.example/key"`, "https://origin.example/key"},
		{`URI="a"URI="b"`, "a"},
	} {
		found = found[:0]
		if err := forEachHLSPreselectURI(tc.attrs, func(value string) error {
			found = append(found, value)
			return nil
		}); err != nil {
			t.Fatalf("scan %q: %v", tc.attrs, err)
		}
		if len(found) != 1 || found[0] != tc.want {
			t.Fatalf("scan %q = %q, want only %q", tc.attrs, found, tc.want)
		}
	}
}

// The probe and the standalone relay session must normalize the dedicated
// Referer identically: an unusable dedicated value must not drop the valid
// Referer entry from one request while the other keeps it.
func TestRelayRefererNormalizationMatchesProbeAndPlayback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		key       string
		mapRef    string
		dedicated string
		nominated map[string]struct{}
		want      string
	}{
		{
			name: "invalid dedicated keeps the map value", key: "Referer",
			mapRef: "https://good.example/", dedicated: "\x01bad", want: "https://good.example/",
		},
		{
			name: "valid dedicated overrides the map value", key: "Referer",
			mapRef: "https://map.example/", dedicated: " https://dedicated.example/ ", want: "https://dedicated.example/",
		},
		{
			name: "differently spelled map entry is replaced", key: "referer",
			mapRef: "https://map.example/", dedicated: "https://dedicated.example/", want: "https://dedicated.example/",
		},
		{
			name: "invalid dedicated and map value", key: "Referer",
			mapRef: "\x01bad", dedicated: "\x01other", want: "",
		},
		{
			name: "nominated referer is hop-by-hop", key: "Referer",
			mapRef: "https://map.example/", dedicated: "https://dedicated.example/",
			nominated: map[string]struct{}{"referer": {}}, want: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := StreamOptions{Referer: tc.dedicated, Headers: map[string]string{}}
			if tc.mapRef != "" {
				opts.Headers[tc.key] = tc.mapRef
			}
			probe := httptest.NewRequest(http.MethodGet, "https://origin.example/live", nil)
			applyRelayProbeHeaders(probe, opts, tc.nominated)

			hdrs := make(map[string]string, len(opts.Headers))
			for name, value := range opts.Headers {
				hdrs[name] = value
			}
			foldRelayReferer(hdrs, opts.Referer, tc.nominated)
			playback := relayHeaderTemplateNominated(hdrs, "", tc.nominated)

			probeRef, playbackRef := probe.Header.Get("Referer"), playback.header.Get("Referer")
			if probeRef != playbackRef {
				t.Fatalf("probe Referer %q != playback Referer %q", probeRef, playbackRef)
			}
			if probeRef != tc.want {
				t.Fatalf("effective Referer = %q, want %q", probeRef, tc.want)
			}
		})
	}
}

// TestSecFFmpegExplicitEmptyUserAgentSuppressesDefault pins the W6-6 P2-8
// companion: RFC 9110 "User-Agent:" with no value is header merging's explicit
// clear, so FFmpeg must not receive the default application agent through
// -user_agent. A dedicated non-empty UserAgent still wins, as before.
func TestSecFFmpegExplicitEmptyUserAgentSuppressesDefault(t *testing.T) {
	build := func(headers map[string]string, ua string) []string {
		t.Helper()
		opts := StreamOptions{URL: "https://origin.example/live", Headers: headers, UserAgent: ua}
		return BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", false)
	}
	for _, headers := range []map[string]string{
		{"User-Agent": ""},
		{"user-agent": "  "},
	} {
		if got, ok := argPair(build(headers, ""), "-user_agent"); ok {
			t.Fatalf("explicit clear %v still injected -user_agent %q", headers, got)
		}
	}
	if got, ok := argPair(build(nil, ""), "-user_agent"); !ok || got != source.DefaultUserAgent() {
		t.Fatalf("default agent = %q (present %t)", got, ok)
	}
	if got, ok := argPair(build(map[string]string{"User-Agent": ""}, "Agent/1.0"), "-user_agent"); !ok || got != "Agent/1.0" {
		t.Fatalf("dedicated UserAgent = %q (present %t)", got, ok)
	}
}
