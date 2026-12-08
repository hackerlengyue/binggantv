package player

import (
	"bytes"
	"compress/gzip"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// gzipMembers encodes each payload as its own gzip member and concatenates the
// members, exactly as a multi-member gzip representation is laid out on the
// wire. A decoder that stops after the first member still sees a complete
// payload; only the coded byte count proves the rest is missing.
func gzipMembers(t *testing.T, payloads ...string) []byte {
	t.Helper()
	var wire bytes.Buffer
	for _, payload := range payloads {
		gz := gzip.NewWriter(&wire)
		if _, err := io.WriteString(gz, payload); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return wire.Bytes()
}

// writeChunkedGzip sends body as a 200 chunked gzip response, flushing halfway
// so the server cannot fall back to an implicit Content-Length. The declared
// Content-Range covers total coded bytes, which may exceed len(body) to model a
// wire that stopped at a member boundary.
func writeChunkedGzip(t *testing.T, w http.ResponseWriter, body []byte, total int) {
	t.Helper()
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", total-1, total))
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "flusher unavailable", http.StatusInternalServerError)
		return
	}
	half := len(body) / 2
	if _, err := w.Write(body[:half]); err != nil {
		return
	}
	flusher.Flush()
	if _, err := w.Write(body[half:]); err != nil {
		return
	}
}

// opaqueUpstreamClient hides origin's *http.Transport behind a RoundTripper that
// neither is an *http.Transport nor implements Unwrap. The relay can therefore
// not inspect the transport, and must set Accept-Encoding itself to keep the
// inner transport from transparently decoding the body.
func opaqueUpstreamClient(origin *httptest.Server) *http.Client {
	return &http.Client{Transport: dashRoundTripFunc(origin.Client().Transport.RoundTrip)}
}

// dashXLinkHref extracts the relay-rewritten xlink:href from raw.
func dashXLinkHref(t *testing.T, raw []byte) string {
	t.Helper()
	var href string
	dec := xml.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return href
		}
		if err != nil {
			t.Fatal(err)
		}
		start, ok := tok.(xml.StartElement)
		if !ok || start.Name.Local != "Period" {
			continue
		}
		for _, attr := range start.Attr {
			if attr.Name.Local == "href" && attr.Name.Space == dashXLinkNamespace {
				href = attr.Value
			}
		}
	}
}

// TestRequestExplicitGzip pins the header contract: a full-body request gets an
// explicit gzip coding even when an opaque RoundTripper hides the transport,
// while a caller-chosen encoding, a Connection nomination, and a visible
// transport that disables compression keep it off the wire.
func TestRequestExplicitGzip(t *testing.T) {
	opaque := dashRoundTripFunc(func(*http.Request) (*http.Response, error) { return nil, nil })
	disabled := &http.Transport{DisableCompression: true}
	enabled := &http.Transport{}
	for _, tc := range []struct {
		name      string
		header    http.Header
		transport http.RoundTripper
		nominated map[string]struct{}
		want      string
	}{
		{name: "opaque transport", transport: opaque, want: "gzip"},
		{name: "visible transport", transport: enabled, want: "gzip"},
		{name: "nil transport", want: "gzip"},
		{name: "caller identity", header: http.Header{"Accept-Encoding": {"identity"}}, transport: opaque, want: "identity"},
		{name: "visible disabled compression", transport: disabled, want: ""},
		{name: "nominated accept-encoding", transport: opaque, nominated: map[string]struct{}{"accept-encoding": {}}, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &http.Request{Header: http.Header{}}
			for k, v := range tc.header {
				req.Header[k] = v
			}
			requestExplicitGzip(req, tc.transport, tc.nominated)
			if got := req.Header.Get("Accept-Encoding"); got != tc.want {
				t.Fatalf("Accept-Encoding = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestDASHXLinkGzipContentRangeWithOpaqueTransport serves a complete
// single-member gzip XLink fragment as a chunked 200 whose Content-Range total
// counts the coded wire bytes. Through an opaque RoundTripper the relay must
// request gzip explicitly; its own decoder then counts exactly the declared
// total, so the fragment is served instead of being mistaken for a truncation.
func TestDASHXLinkGzipContentRangeWithOpaqueTransport(t *testing.T) {
	const manifest = `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" xmlns:xlink="` + dashXLinkNamespace + `" type="static">` +
		`<Period xlink:href="period.xml" xlink:actuate="onLoad"/></MPD>`
	const periodXML = `<Period xmlns="urn:mpeg:dash:schema:mpd:2011"><BaseURL>video/</BaseURL></Period>`

	wire := gzipMembers(t, periodXML)
	var fragmentFetches atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/stream.mpd":
			w.Header().Set("Content-Type", dashMediaType)
			_, _ = io.WriteString(w, manifest)
		case "/live/period.xml":
			fragmentFetches.Add(1)
			w.Header().Set("Content-Type", dashMediaType)
			writeChunkedGzip(t, w, wire, len(wire))
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL:                origin.URL + "/live/stream.mpd",
		DisableSystemProxy: true,
		HTTPClient:         opaqueUpstreamClient(origin),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Stop()

	resp, raw := nativeProxyGet(t, origin.Client(), sess.LocalURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manifest HTTP %d: %s", resp.StatusCode, raw)
	}
	href := dashXLinkHref(t, raw)
	if href == "" {
		t.Fatalf("xlink href missing from rewritten manifest: %s", raw)
	}
	manifestURL, err := url.Parse(sess.LocalURL)
	if err != nil {
		t.Fatal(err)
	}
	target := resolveDASHFixtureURL(t, manifestURL, href)
	fragResp, fragBody := nativeProxyGet(t, origin.Client(), target.String())
	if fragResp.StatusCode != http.StatusOK {
		t.Fatalf("xlink fetch = HTTP %d %q, want 200", fragResp.StatusCode, fragBody)
	}
	var parsed struct {
		BaseURL string `xml:"BaseURL"`
	}
	if err := xml.Unmarshal(fragBody, &parsed); err != nil {
		t.Fatalf("unmarshal rewritten Period: %v (%q)", err, fragBody)
	}
	if !strings.Contains(parsed.BaseURL, "/proxy/"+sess.ID+"/dash/") {
		t.Fatalf("rewritten fragment BaseURL bypassed relay: %q (%s)", parsed.BaseURL, fragBody)
	}
	if got := fragmentFetches.Load(); got != 1 {
		t.Fatalf("origin fragment fetches = %d, want 1", got)
	}
}

// TestHLSPlaylistRejectsTruncatedMultiMemberGzipWithOpaqueTransport serves two
// concatenated gzip members but declares the coded total of both while sending
// only the first. The first member ends on a valid playlist, so only the coded
// byte count exposes the missing tail: through an opaque RoundTripper the relay
// must decode the wire itself and reject the short representation with 502.
func TestHLSPlaylistRejectsTruncatedMultiMemberGzipWithOpaqueTransport(t *testing.T) {
	const firstMember = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n" +
		"#EXTINF:6,\nsegment-1.ts\n#EXT-X-ENDLIST\n"
	const secondMember = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n" +
		"#EXTINF:6,\nsegment-2.ts\n#EXT-X-ENDLIST\n"

	complete := gzipMembers(t, firstMember, secondMember)
	first := gzipMembers(t, firstMember)
	// A truncation at the member boundary is only visible in the coded length:
	// first is a complete, valid gzip stream on its own.
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/live/stream.m3u8" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		writeChunkedGzip(t, w, first, len(complete))
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL:                origin.URL + "/live/stream.m3u8",
		DisableSystemProxy: true,
		HTTPClient:         opaqueUpstreamClient(origin),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Stop()

	resp, body := nativeProxyGet(t, origin.Client(), sess.LocalURL)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("truncated multi-member playlist = HTTP %d %q, want 502", resp.StatusCode, body)
	}
	if !bytes.Contains(body, []byte("partial HLS playlist")) {
		t.Fatalf("rejection does not name the partial playlist: %q", body)
	}
}

// TestDASHXLinkRejectsTruncatedMultiMemberGzipWithOpaqueTransport is the DASH
// twin: the first member is a complete, parseable Period, so XML parsing cannot
// detect the missing member. The relay's own decoded wire count falls short of
// the declared Content-Range total and the XLink fetch must be rejected.
func TestDASHXLinkRejectsTruncatedMultiMemberGzipWithOpaqueTransport(t *testing.T) {
	const manifest = `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" xmlns:xlink="` + dashXLinkNamespace + `" type="static">` +
		`<Period xlink:href="period.xml" xlink:actuate="onLoad"/></MPD>`
	const firstPeriod = `<Period xmlns="urn:mpeg:dash:schema:mpd:2011"><BaseURL>live/</BaseURL></Period>`
	const secondPeriod = `<Period xmlns="urn:mpeg:dash:schema:mpd:2011"><BaseURL>trailing/</BaseURL></Period>`

	complete := gzipMembers(t, firstPeriod, secondPeriod)
	first := gzipMembers(t, firstPeriod)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/stream.mpd":
			w.Header().Set("Content-Type", dashMediaType)
			_, _ = io.WriteString(w, manifest)
		case "/live/period.xml":
			w.Header().Set("Content-Type", dashMediaType)
			writeChunkedGzip(t, w, first, len(complete))
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL:                origin.URL + "/live/stream.mpd",
		DisableSystemProxy: true,
		HTTPClient:         opaqueUpstreamClient(origin),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Stop()

	resp, raw := nativeProxyGet(t, origin.Client(), sess.LocalURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manifest HTTP %d: %s", resp.StatusCode, raw)
	}
	href := dashXLinkHref(t, raw)
	if href == "" {
		t.Fatalf("xlink href missing from rewritten manifest: %s", raw)
	}
	manifestURL, err := url.Parse(sess.LocalURL)
	if err != nil {
		t.Fatal(err)
	}
	target := resolveDASHFixtureURL(t, manifestURL, href)
	fragResp, fragBody := nativeProxyGet(t, origin.Client(), target.String())
	if fragResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("truncated multi-member xlink = HTTP %d %q, want 502", fragResp.StatusCode, fragBody)
	}
	if !bytes.Contains(fragBody, []byte("partial DASH manifest")) {
		t.Fatalf("rejection does not name the partial DASH manifest: %q", fragBody)
	}
}

// TestGzipRedirectsKeepExplicitAcceptEncodingWithOpaqueTransport covers both a
// redirecting DASH manifest and a redirecting XLink through an opaque
// RoundTripper. Go copies the initial request's headers to every redirect hop,
// so the explicit Accept-Encoding reaches the final origin and the inner
// transport hands the relay the raw gzip stream instead of decoding it itself.
// Both complete representations must be served.
func TestGzipRedirectsKeepExplicitAcceptEncodingWithOpaqueTransport(t *testing.T) {
	const manifest = `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" xmlns:xlink="` + dashXLinkNamespace + `" type="static">` +
		`<Period xlink:href="period-start.xml" xlink:actuate="onLoad"/></MPD>`
	const periodXML = `<Period xmlns="urn:mpeg:dash:schema:mpd:2011"><BaseURL>video/</BaseURL></Period>`

	manifestWire := gzipMembers(t, manifest)
	periodWire := gzipMembers(t, periodXML)
	var manifestAccept, xlinkAccept atomic.Value
	manifestAccept.Store("")
	xlinkAccept.Store("")
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/start.mpd":
			http.Redirect(w, r, "/live/stream.mpd", http.StatusFound)
		case "/live/stream.mpd":
			manifestAccept.Store(r.Header.Get("Accept-Encoding"))
			w.Header().Set("Content-Type", dashMediaType)
			writeChunkedGzip(t, w, manifestWire, len(manifestWire))
		case "/live/period-start.xml":
			http.Redirect(w, r, "/live/period.xml", http.StatusFound)
		case "/live/period.xml":
			xlinkAccept.Store(r.Header.Get("Accept-Encoding"))
			w.Header().Set("Content-Type", dashMediaType)
			writeChunkedGzip(t, w, periodWire, len(periodWire))
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL:                origin.URL + "/live/start.mpd",
		DisableSystemProxy: true,
		HTTPClient:         opaqueUpstreamClient(origin),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Stop()

	resp, raw := nativeProxyGet(t, origin.Client(), sess.LocalURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("redirected gzip manifest = HTTP %d %q, want 200", resp.StatusCode, raw)
	}
	if got, _ := manifestAccept.Load().(string); !strings.Contains(got, "gzip") {
		t.Fatalf("redirected manifest hop saw Accept-Encoding %q, want gzip", got)
	}
	href := dashXLinkHref(t, raw)
	if href == "" {
		t.Fatalf("xlink href missing from redirected manifest: %s", raw)
	}
	manifestURL, err := url.Parse(sess.LocalURL)
	if err != nil {
		t.Fatal(err)
	}
	target := resolveDASHFixtureURL(t, manifestURL, href)
	fragResp, fragBody := nativeProxyGet(t, origin.Client(), target.String())
	if fragResp.StatusCode != http.StatusOK {
		t.Fatalf("redirected gzip xlink = HTTP %d %q, want 200", fragResp.StatusCode, fragBody)
	}
	if got, _ := xlinkAccept.Load().(string); !strings.Contains(got, "gzip") {
		t.Fatalf("redirected xlink hop saw Accept-Encoding %q, want gzip", got)
	}
	var parsed struct {
		BaseURL string `xml:"BaseURL"`
	}
	if err := xml.Unmarshal(fragBody, &parsed); err != nil {
		t.Fatalf("unmarshal rewritten redirected Period: %v (%q)", err, fragBody)
	}
	if !strings.Contains(parsed.BaseURL, "/proxy/"+sess.ID+"/dash/") {
		t.Fatalf("rewritten redirected fragment BaseURL bypassed relay: %q (%s)", parsed.BaseURL, fragBody)
	}
}
