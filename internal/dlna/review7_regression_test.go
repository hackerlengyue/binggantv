package dlna

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/ipv4"
)

// TestReview7AnnouncementNilInterfaceJoin proves the kernel-selected fallback
// announcement listener (iface == nil) succeeds against the real OS socket
// stack (including Darwin, where ipv4.PacketConn.JoinGroup(nil, group) returns
// EADDRNOTAVAIL) while still enabling ingress metadata before joining.
func TestReview7AnnouncementNilInterfaceJoin(t *testing.T) {
	originalReader, originalJoin := newSSDPDatagramReader, announcementSocketJoin
	t.Cleanup(func() {
		newSSDPDatagramReader, announcementSocketJoin = originalReader, originalJoin
	})

	var order []string
	newSSDPDatagramReader = func(c *net.UDPConn) ssdpDatagramReader {
		order = append(order, "ingress-metadata")
		return originalReader(c)
	}
	announcementSocketJoin = func(c *net.UDPConn, iface *net.Interface, group net.IP) error {
		order = append(order, "join-group")
		return originalJoin(c, iface, group)
	}

	group := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 0}
	conn, err := listenAnnouncementMulticastSocket(nil, group)
	if err != nil {
		t.Fatalf("listenAnnouncementMulticastSocket(nil, %v) failed: %v", group, err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	want := []string{"ingress-metadata", "join-group"}
	if !slices.Equal(order, want) {
		t.Fatalf("setup order = %v, want %v", order, want)
	}
}

// TestReview7LocalAddrLongestPrefixAndNoPrefixFallback proves localAddrForPeer
// picks the most specific matching prefix (longest Bits()) regardless of slice
// order, and leaves LocalAddr unset whenever no matching prefix can be
// established so the kernel chooses the source while Control pins the egress
// interface.
func TestReview7LocalAddrLongestPrefixAndNoPrefixFallback(t *testing.T) {
	t.Run("longest prefix wins", func(t *testing.T) {
		const ingress = 7
		interfaces := selectSSDPInterfaces([]ssdpInterfaceCandidate{{
			device: net.Interface{Index: ingress, Name: "en0", Flags: net.FlagUp | net.FlagMulticast},
			addrs: []net.Addr{
				&net.IPNet{IP: net.IPv4(10, 1, 0, 10), Mask: net.CIDRMask(16, 32)},
				&net.IPNet{IP: net.IPv4(10, 1, 2, 10), Mask: net.CIDRMask(24, 32)},
			},
		}})
		if len(interfaces) != 1 {
			t.Fatalf("selected interfaces = %+v, want one", interfaces)
		}
		scope := discoveryScopeForIngress(&ipv4.ControlMessage{IfIndex: ingress}, discoveryScope{}, interfaces)

		link := peerLinkFor(net.IPv4(10, 1, 2, 20), scope)
		if want := netip.MustParseAddr("10.1.2.10"); link.LocalAddr != want {
			t.Fatalf("LocalAddr for 10.1.2.20 = %v, want longest-prefix match %v", link.LocalAddr, want)
		}

		broader := peerLinkFor(net.IPv4(10, 1, 9, 20), scope)
		if want := netip.MustParseAddr("10.1.0.10"); broader.LocalAddr != want {
			t.Fatalf("LocalAddr for 10.1.9.20 = %v, want /16 match %v", broader.LocalAddr, want)
		}
	})

	t.Run("no prefix info leaves LocalAddr unset", func(t *testing.T) {
		const ingress = 9
		interfaces := selectSSDPInterfaces([]ssdpInterfaceCandidate{{
			device: net.Interface{Index: ingress, Name: "en1", Flags: net.FlagUp | net.FlagMulticast},
			addrs: []net.Addr{
				&net.IPAddr{IP: net.IPv4(192, 168, 1, 10)},
			},
		}})
		if len(interfaces) != 1 {
			t.Fatalf("selected interfaces = %+v, want one", interfaces)
		}
		scope := discoveryScopeForIngress(&ipv4.ControlMessage{IfIndex: ingress}, discoveryScope{}, interfaces)

		for _, peer := range []net.IP{net.IPv4(10, 50, 0, 50), net.IPv4(192, 168, 1, 50)} {
			link := peerLinkFor(peer, scope)
			if link.Interface != "en1" || link.InterfaceIndex != ingress {
				t.Fatalf("peer %v link = %+v, want ingress interface en1/%d", peer, link, ingress)
			}
			if link.LocalAddr.IsValid() {
				t.Fatalf("peer %v without prefix info set LocalAddr = %v, want unset", peer, link.LocalAddr)
			}
			dialer := peerDialerForLink(&net.Dialer{}, link)
			if dialer.LocalAddr != nil || dialer.Control == nil {
				t.Fatalf("peer %v dialer LocalAddr=%v Control=%t, want unset source with pinned egress",
					peer, dialer.LocalAddr, dialer.Control != nil)
			}
		}
	})

	t.Run("prefixes without locals uses longest prefix", func(t *testing.T) {
		iface := ssdpInterface{
			device: net.Interface{Index: 11, Name: "en2"},
			ip:     [4]byte{10, 1, 0, 10},
			prefixes: []netip.Prefix{
				netip.MustParsePrefix("10.1.0.0/16"),
				netip.MustParsePrefix("10.1.2.0/24"),
			},
		}
		if addr, ok := iface.localAddrForPeer(netip.MustParseAddr("10.1.2.20")); ok || addr.IsValid() {
			t.Fatalf("localAddrForPeer(10.1.2.20) = (%v, %t), want unset because preferred 10.1.0.10 is outside /24", addr, ok)
		}
		if addr, ok := iface.localAddrForPeer(netip.MustParseAddr("10.1.9.20")); !ok || addr != netip.MustParseAddr("10.1.0.10") {
			t.Fatalf("localAddrForPeer(10.1.9.20) = (%v, %t), want (10.1.0.10, true)", addr, ok)
		}
	})
}

// TestReview7MDNSSocketBindsPeerLocalAddr proves mDNS queries for a scoped peer
// bind the peer-specific LocalAddr (10.1.2.10) instead of the interface's
// preferred address (192.168.1.10), while preserving interface selection and
// ingress checks.
func TestReview7MDNSSocketBindsPeerLocalAddr(t *testing.T) {
	const ingress = 7
	interfaces := selectSSDPInterfaces([]ssdpInterfaceCandidate{{
		device: net.Interface{Index: ingress, Name: "en0", Flags: net.FlagUp | net.FlagMulticast},
		addrs: []net.Addr{
			&net.IPNet{IP: net.IPv4(192, 168, 1, 10), Mask: net.CIDRMask(24, 32)},
			&net.IPNet{IP: net.IPv4(10, 1, 2, 10), Mask: net.CIDRMask(24, 32)},
		},
	}})
	if len(interfaces) != 1 {
		t.Fatalf("selected interfaces = %+v, want one", interfaces)
	}
	if interfaces[0].ip != [4]byte{192, 168, 1, 10} {
		t.Fatalf("preferred ip = %v, want 192.168.1.10", net.IP(interfaces[0].ip[:]))
	}

	link := PeerLink{
		Addr:           netip.MustParseAddr("10.1.2.20"),
		Interface:      "en0",
		InterfaceIndex: ingress,
		LocalAddr:      netip.MustParseAddr("10.1.2.10"),
	}

	scoped := mdnsInterfacesForLink(link, interfaces)
	if len(scoped) != 1 {
		t.Fatalf("mdnsInterfacesForLink returned %d interfaces, want 1", len(scoped))
	}
	if scoped[0].device.Index != ingress || scoped[0].device.Name != "en0" {
		t.Fatalf("scoped interface = %+v, want en0 index %d", scoped[0].device, ingress)
	}
	if scoped[0].ip != [4]byte{10, 1, 2, 10} {
		t.Fatalf("scoped mDNS bind IP = %v, want 10.1.2.10 (not preferred 192.168.1.10)", net.IP(scoped[0].ip[:]))
	}
	if len(scoped[0].prefixes) != 2 {
		t.Fatalf("scoped prefixes = %v, want both interface subnets preserved", scoped[0].prefixes)
	}

	// Also verify the real mdnsQueryDial binds the UDP socket to 10.1.2.10 (not
	// preferred 192.168.1.10) when invoked with the scoped interface.
	origListen, origMulticast := mdnsListenUDP, configureMDNSMulticast
	t.Cleanup(func() {
		mdnsListenUDP, configureMDNSMulticast = origListen, origMulticast
	})
	var boundAddr *net.UDPAddr
	var multicastIface ssdpInterface
	mdnsListenUDP = func(network string, laddr *net.UDPAddr) (*net.UDPConn, error) {
		if laddr != nil {
			cp := *laddr
			boundAddr = &cp
		}
		return net.ListenUDP(network, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	}
	configureMDNSMulticast = func(_ *net.UDPConn, iface ssdpInterface) error {
		multicastIface = iface
		return nil
	}
	conn, _, err := mdnsQueryDial(scoped[0])
	if err != nil {
		t.Fatalf("real mdnsQueryDial failed: %v", err)
	}
	_ = conn.Close()
	if boundAddr == nil || !boundAddr.IP.Equal(net.IPv4(10, 1, 2, 10)) {
		t.Fatalf("real mdnsQueryDial bound UDP local addr %v, want 10.1.2.10", boundAddr)
	}
	if multicastIface.device.Index != ingress {
		t.Fatalf("real mdnsQueryDial multicast interface index = %d, want %d", multicastIface.device.Index, ingress)
	}

	// Also verify mdnsLookupPeer directly binds 10.1.2.10 even if handed the
	// un-narrowed interface entry from ssdpInterfaces().
	origDial, origReader := mdnsQueryDial, openMDNSIngressReader
	t.Cleanup(func() {
		mdnsQueryDial, openMDNSIngressReader = origDial, origReader
	})
	var dialedIP [4]byte
	var dialedIndex int
	mdnsQueryDial = func(iface ssdpInterface) (net.PacketConn, net.Addr, error) {
		dialedIP = iface.ip
		dialedIndex = iface.device.Index
		return nil, nil, errors.New("stop after capturing bind address")
	}
	_, _ = mdnsLookupPeer(t.Context(), "renderer.local", link, interfaces)
	if dialedIndex != ingress {
		t.Fatalf("mdnsLookupPeer dialed interface index %d, want %d", dialedIndex, ingress)
	}
	if dialedIP != [4]byte{10, 1, 2, 10} {
		t.Fatalf("mdnsLookupPeer dialed IP %v, want 10.1.2.10", net.IP(dialedIP[:]))
	}

	// A stale LocalAddr that does not belong to the interface must not be bound
	// when the interface's local addresses are known.
	staleLink := link
	staleLink.LocalAddr = netip.MustParseAddr("10.99.99.99")
	staleScoped := mdnsInterfacesForLink(staleLink, interfaces)
	if len(staleScoped) != 1 || staleScoped[0].ip != [4]byte{10, 1, 2, 10} {
		t.Fatalf("stale LocalAddr fell back to %v, want peer-matched 10.1.2.10", staleScoped)
	}
}

// TestReview7PinnedSOAPTransportHTTP2AndHTTP1 proves enforcePeerPinnedClient
// keeps HTTP/2 and TLS ALPN consistent on its package-owned pinned transport:
// an HTTP/2-enabled supplied transport negotiates HTTP/2 cleanly, and an
// HTTP/1.1-only supplied transport (even carrying an ALPN list that still
// mentions "h2") negotiates HTTP/1.1 cleanly instead of failing the handshake.
func TestReview7PinnedSOAPTransportHTTP2AndHTTP1(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Proto-Major", string(rune('0'+r.ProtoMajor)))
		_, _ = io.WriteString(w, "ok")
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)

	// Warm the server's client once so its TLSClientConfig.NextProtos carries
	// "h2", mirroring a real caller transport that has configured HTTP/2.
	if resp, err := server.Client().Get(server.URL); err != nil {
		t.Fatalf("warmup request failed: %v", err)
	} else {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}

	ctx := withPeerLink(t.Context(), PeerLink{Addr: netip.MustParseAddr("127.0.0.1")})

	t.Run("HTTP/2 enabled transport", func(t *testing.T) {
		pinnedClient := enforcePeerPinnedClient(ctx, server.Client())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := pinnedClient.Do(req)
		if err != nil {
			t.Fatalf("pinned HTTP/2 request failed: %v", err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		if resp.ProtoMajor != 2 {
			t.Fatalf("pinned HTTP/2 response ProtoMajor = %d, want 2", resp.ProtoMajor)
		}
	})

	t.Run("HTTP/1.1-only transport with TLSNextProto disabled", func(t *testing.T) {
		tr := server.Client().Transport.(*http.Transport).Clone()
		tr.ForceAttemptHTTP2 = false
		tr.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
		if tr.TLSClientConfig != nil && !slices.Contains(tr.TLSClientConfig.NextProtos, "h2") {
			tr.TLSClientConfig.NextProtos = append([]string{"h2", "http/1.1"}, tr.TLSClientConfig.NextProtos...)
		}
		client := &http.Client{Transport: tr}
		pinnedClient := enforcePeerPinnedClient(ctx, client)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := pinnedClient.Do(req)
		if err != nil {
			t.Fatalf("pinned HTTP/1.1-only request failed: %v", err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		if resp.ProtoMajor != 1 {
			t.Fatalf("pinned HTTP/1.1-only response ProtoMajor = %d, want 1", resp.ProtoMajor)
		}
	})

	t.Run("HTTP/1.1-only transport with Protocols", func(t *testing.T) {
		tr := server.Client().Transport.(*http.Transport).Clone()
		protocols := new(http.Protocols)
		protocols.SetHTTP1(true)
		tr.Protocols = protocols
		if tr.TLSClientConfig != nil && !slices.Contains(tr.TLSClientConfig.NextProtos, "h2") {
			tr.TLSClientConfig.NextProtos = append([]string{"h2", "http/1.1"}, tr.TLSClientConfig.NextProtos...)
		}
		client := &http.Client{Transport: tr}
		pinnedClient := enforcePeerPinnedClient(ctx, client)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := pinnedClient.Do(req)
		if err != nil {
			t.Fatalf("pinned HTTP/1.1 Protocols request failed: %v", err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		if resp.ProtoMajor != 1 {
			t.Fatalf("pinned HTTP/1.1 Protocols response ProtoMajor = %d, want 1", resp.ProtoMajor)
		}
	})
}

// TestReview7PinnedSOAPTransportPreservesTimeoutsWithoutTLS proves safe
// transport options such as ResponseHeaderTimeout are preserved on the pinned
// transport even when TLSClientConfig is nil (plain HTTP).
func TestReview7PinnedSOAPTransportPreservesTimeoutsWithoutTLS(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(150 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "late")
	}))
	t.Cleanup(server.Close)

	client := &http.Client{
		Transport: &http.Transport{
			ResponseHeaderTimeout: 15 * time.Millisecond,
		},
	}
	ctx := withPeerLink(t.Context(), PeerLink{Addr: netip.MustParseAddr("127.0.0.1")})
	pinnedClient := enforcePeerPinnedClient(ctx, client)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := pinnedClient.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err == nil {
		t.Fatal("pinned plain-HTTP request succeeded despite ResponseHeaderTimeout=15ms and 150ms server delay")
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("pinned plain-HTTP error = %v, want timeout error", err)
	}

	// Verify other safe transport options are also copied independently of TLSClientConfig.
	supplied := &http.Transport{
		TLSHandshakeTimeout:    3 * time.Second,
		ResponseHeaderTimeout:  2 * time.Second,
		ExpectContinueTimeout:  500 * time.Millisecond,
		IdleConnTimeout:        45 * time.Second,
		MaxIdleConns:           12,
		MaxIdleConnsPerHost:    6,
		MaxConnsPerHost:        8,
		MaxResponseHeaderBytes: 4096,
		DisableKeepAlives:      true,
		DisableCompression:     true,
	}
	built := newPinnedTransportFrom(PeerLink{Addr: netip.MustParseAddr("127.0.0.1")}, supplied)
	if built.TLSHandshakeTimeout != supplied.TLSHandshakeTimeout ||
		built.ResponseHeaderTimeout != supplied.ResponseHeaderTimeout ||
		built.ExpectContinueTimeout != supplied.ExpectContinueTimeout ||
		built.IdleConnTimeout != supplied.IdleConnTimeout ||
		built.MaxIdleConns != supplied.MaxIdleConns ||
		built.MaxIdleConnsPerHost != supplied.MaxIdleConnsPerHost ||
		built.MaxConnsPerHost != supplied.MaxConnsPerHost ||
		built.MaxResponseHeaderBytes != supplied.MaxResponseHeaderBytes ||
		!built.DisableKeepAlives || !built.DisableCompression {
		t.Fatalf("newPinnedTransportFrom dropped safe transport options: got %+v", built)
	}
	if built.DialContext == nil || built.Proxy != nil {
		t.Fatalf("newPinnedTransportFrom lost package-owned pinned dialer or adopted proxy")
	}
}

// TestReview7SOAPRejectsDirectiveInSkippedHeader proves decodeSOAP rejects
// xml.Directive tokens (such as <!DOCTYPE ...>) anywhere in the SOAP document,
// including inside skipped <Header> or sibling elements (SOAP 1.1 §3).
func TestReview7SOAPRejectsDirectiveInSkippedHeader(t *testing.T) {
	const envelope = "http://schemas.xmlsoap.org/soap/envelope/"
	const action = "urn:schemas-upnp-org:service:AVTransport:1"
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "DOCTYPE inside Header",
			body: `<s:Envelope xmlns:s="` + envelope + `"><s:Header><!DOCTYPE foo><h:Auth xmlns:h="urn:test">ok</h:Auth></s:Header>` +
				`<s:Body><u:Play xmlns:u="` + action + `"/></s:Body></s:Envelope>`,
		},
		{
			name: "DOCTYPE inside action",
			body: `<s:Envelope xmlns:s="` + envelope + `"><s:Body><u:Play xmlns:u="` + action + `"><!DOCTYPE foo><InstanceID>0</InstanceID></u:Play></s:Body></s:Envelope>`,
		},
		{
			name: "DOCTYPE inside skipped sibling",
			body: `<s:Envelope><Body><Get/></Body><Extra><!DOCTYPE foo></Extra></s:Envelope>`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeSOAP([]byte(tc.body)); err == nil {
				t.Fatal("SOAP envelope containing xml.Directive was accepted")
			}
		})
	}
}

// TestReview7DIDLSanitizerRejectsDuplicateAttributes proves malformed DIDL-Lite
// documents with duplicate attributes (XML 1.0 §3.1 / Namespaces §6.3) are
// rejected before storing metadata or extracting a title.
func TestReview7DIDLSanitizerRejectsDuplicateAttributes(t *testing.T) {
	const stream = "http://192.168.1.20:8080/live"
	const leaked = "Duplicate Attr Title"
	for _, tc := range []struct {
		name     string
		metadata string
	}{
		{
			name:     "duplicate attr on item",
			metadata: `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><item id="1" id="2"><title>` + leaked + `</title></item></DIDL-Lite>`,
		},
		{
			name:     "duplicate attr on root",
			metadata: `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" id="1" id="2"><item><title>` + leaked + `</title></item></DIDL-Lite>`,
		},
		{
			name:     "duplicate namespace-aliased attr",
			metadata: `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:a="urn:x" xmlns:b="urn:x"><item a:k="1" b:k="2"><title>` + leaked + `</title></item></DIDL-Lite>`,
		},
		{
			name:     "duplicate xmlns declaration",
			metadata: `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><item xmlns:a="urn:x" xmlns:a="urn:y"><title>` + leaked + `</title></item></DIDL-Lite>`,
		},
		{
			name:     "duplicate unbound prefixed attr",
			metadata: `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><item a:k="1" a:k="2"><title>` + leaked + `</title></item></DIDL-Lite>`,
		},
		{
			name:     "duplicate xml namespace alias attr",
			metadata: `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:x="http://www.w3.org/XML/1998/namespace"><item xml:lang="en" x:lang="fr"><title>` + leaked + `</title></item></DIDL-Lite>`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeCurrentURIMetaData(tc.metadata); got != "" {
				t.Fatalf("sanitizeCurrentURIMetaData accepted malformed DIDL: %q", got)
			}
			run := &receiverRun{}
			if _, _, fault := run.applyAction("SetAVTransportURI", map[string]string{
				"CurrentURI":         stream,
				"CurrentURIMetaData": tc.metadata,
			}); fault != nil {
				t.Fatalf("SetAVTransportURI faulted: %+v", fault)
			}
			if run.media.Title != "" {
				t.Fatalf("rejected DIDL supplied title %q", run.media.Title)
			}
			if run.uriMetaData != "" {
				t.Fatalf("rejected DIDL was stored: %q", run.uriMetaData)
			}
			if didl := run.currentMetaDataLocked(); strings.Contains(didl, leaked) {
				t.Fatalf("regenerated DIDL carries rejected title: %s", didl)
			}
		})
	}

	const validDistinctNS = `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/"><item id="1" dc:id="2"><title>Valid NS</title></item></DIDL-Lite>`
	if got := sanitizeCurrentURIMetaData(validDistinctNS); got == "" {
		t.Fatal("valid DIDL with distinct attribute namespaces was rejected")
	}
}

// TestReview7MDNSNAPTRFlagsAndMutualExclusion proves NAPTR validation enforces
// RFC 3403 §4.1: flags must be ASCII alphanumeric [0-9A-Za-z], and non-empty
// regexp and non-root replacement are mutually exclusive.
func TestReview7MDNSNAPTRFlagsAndMutualExclusion(t *testing.T) {
	const (
		host = "renderer.local"
		id   = 0x4567
	)
	query, err := buildMDNSQueryWithID(host, id)
	if err != nil {
		t.Fatal(err)
	}
	valid := buildWave5Review2MDNSResponse(query, netip.MustParseAddr("192.168.1.50"))

	makeNAPTR := func(flags, services, regexp string, replacement []byte) []byte {
		var rdata []byte
		rdata = append(rdata, 0, 10, 0, 20)
		rdata = append(rdata, byte(len(flags)))
		rdata = append(rdata, flags...)
		rdata = append(rdata, byte(len(services)))
		rdata = append(rdata, services...)
		rdata = append(rdata, byte(len(regexp)))
		rdata = append(rdata, regexp...)
		rdata = append(rdata, replacement...)
		return rdata
	}

	for _, tc := range []struct {
		name  string
		rdata []byte
		ok    bool
	}{
		{
			name:  "invalid flag punctuation ?",
			rdata: makeNAPTR("?", "SIP+D2U", "", []byte{0}),
			ok:    false,
		},
		{
			name:  "invalid flag non-ASCII",
			rdata: makeNAPTR("s\x80", "SIP+D2U", "", []byte{0}),
			ok:    false,
		},
		{
			name:  "non-empty regexp and non-root literal replacement",
			rdata: makeNAPTR("u", "E2U+sip", "!^.*$!sip:a@b!", []byte{1, 'x', 0}),
			ok:    false,
		},
		{
			name:  "non-empty regexp and non-root compressed replacement",
			rdata: makeNAPTR("u", "E2U+sip", "!^.*$!sip:a@b!", []byte{0xc0, 12}),
			ok:    false,
		},
		{
			name:  "valid regexp with root replacement",
			rdata: makeNAPTR("U9", "E2U+sip", "!^.*$!sip:a@b!", []byte{0}),
			ok:    true,
		},
		{
			name:  "valid empty regexp with non-root literal replacement",
			rdata: makeNAPTR("s", "SIP+D2U", "", []byte{1, 'x', 0}),
			ok:    true,
		},
		{
			name:  "invalid compressed replacement even with empty regexp",
			rdata: makeNAPTR("aZ09", "SIP+D2U", "", []byte{0xc0, 12}),
			ok:    false,
		},
		{
			name:  "invalid replacement with a literal label followed by a pointer",
			rdata: makeNAPTR("s", "SIP+D2U", "", []byte{1, 'x', 0xc0, 12}),
			ok:    false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, section := range []struct {
				name  string
				count int
			}{{"answer", 6}, {"authority", 8}, {"additional", 10}} {
				packet := append([]byte(nil), valid...)
				packet[section.count+1]++
				packet = appendReview4MDNSRecord(packet, 12, 35, tc.rdata)
				if _, ok := parseMDNSAResponseStrict(packet, host, id); ok != tc.ok {
					t.Fatalf("%s section: packet valid = %t, want %t", section.name, ok, tc.ok)
				}
			}
		})
	}
}

func TestReview8MDNSLiteralNAPTRReplacementRegistersSuffixes(t *testing.T) {
	const host, id = "renderer.local", 0x4567
	query, err := buildMDNSQueryWithID(host, id)
	if err != nil {
		t.Fatal(err)
	}
	packet := buildWave5Review2MDNSResponse(query, netip.MustParseAddr("192.168.1.50"))
	packet[11] += 2                        // Additional records.
	rdata := []byte{0, 10, 0, 20, 0, 0, 0} // Order, preference and three empty strings.
	const rrHeaderLen = 12                 // Includes the two-byte compressed owner name.
	replacement := len(packet) + rrHeaderLen + len(rdata)
	rdata = append(rdata, 1, 'x', 5, 'l', 'o', 'c', 'a', 'l', 0)
	packet = appendReview4MDNSRecord(packet, 12, 35, rdata)
	// Another record can compress a name to a literal boundary inside the replacement.
	packet = appendReview4MDNSRecord(packet, replacement+2, 1, []byte{192, 168, 1, 51})
	if _, ok := parseMDNSAResponseStrict(packet, host, id); !ok {
		t.Fatal("literal NAPTR replacement suffix was unavailable to a later compression pointer")
	}
}
