package dlna

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/ipv4"
)

func TestReview8AutoIPOnInterfaceWithPrivateAddress(t *testing.T) {
	device := net.Interface{Index: 7, Name: "lan0", Flags: net.FlagUp | net.FlagMulticast}
	interfaces := selectSSDPInterfaces([]ssdpInterfaceCandidate{{
		device: device,
		addrs: []net.Addr{
			&net.IPNet{IP: net.IPv4(169, 254, 21, 10), Mask: net.CIDRMask(16, 32)},
			&net.IPNet{IP: net.IPv4(192, 168, 1, 10), Mask: net.CIDRMask(24, 32)},
			&net.IPNet{IP: net.IPv4(169, 254, 20, 10), Mask: net.CIDRMask(24, 32)},
		},
	}})
	if len(interfaces) != 1 || interfaces[0].ip != [4]byte{192, 168, 1, 10} {
		t.Fatalf("expected the private address to stay preferred, got %+v", interfaces)
	}
	peer := net.IPv4(169, 254, 20, 20)
	scope := discoveryScopeForIngress(&ipv4.ControlMessage{IfIndex: device.Index}, discoveryScope{}, interfaces)
	if !scope.peerAllowed(peer, false) {
		t.Error("Auto-IP peer rejected on its ingress interface")
	}
	link := peerLinkFor(peer, scope)
	if !link.AutoIPScoped() || link.InterfaceIndex != device.Index || link.Interface != device.Name ||
		link.LocalAddr != netip.MustParseAddr("169.254.20.10") {
		t.Errorf("link = %+v, want the most specific Auto-IP source on %s", link, device.Name)
	}
}

func TestReview8PinnedZeroValueClientUsesDefaultTransportOptions(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)

	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	defaultTransport := &http.Transport{
		ForceAttemptHTTP2:     true,
		TLSClientConfig:       &tls.Config{RootCAs: roots},
		ResponseHeaderTimeout: 3 * time.Second,
		Proxy: func(*http.Request) (*url.URL, error) {
			t.Error("pinned request called the default transport proxy")
			return nil, nil
		},
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			t.Error("pinned request called the default transport dialer")
			return nil, net.ErrClosed
		},
	}
	original := http.DefaultTransport
	http.DefaultTransport = defaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })

	ctx := withPeerLink(t.Context(), PeerLink{Addr: netip.MustParseAddr("127.0.0.1")})
	client := enforcePeerPinnedClient(ctx, &http.Client{})
	exchange := client.Transport.(*exchangePinnedTransport)
	single, ok := exchange.inner.(*singleUsePinnedTransport)
	if !ok || single.transport.ResponseHeaderTimeout != 3*time.Second {
		t.Errorf("pinned transport did not preserve the default response header timeout")
	}
	resp, err := client.Get(server.URL)
	if err != nil {
		t.Fatalf("pinned GET with zero-value client: %v", err)
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Errorf("HTTP version = %q, want HTTP/2", resp.Proto)
	}
}

func TestReview8PinnedTLSAdvertisesOnlyEnabledHTTPProtocols(t *testing.T) {
	link := PeerLink{Addr: netip.MustParseAddr("127.0.0.1")}
	advertised := []string{"private-proto", "http/1.1", "h2", "other-proto"}
	for _, tc := range []struct {
		name  string
		http1 bool
		http2 bool
		want  []string
	}{
		{"HTTP/1.1 and HTTP/2 in caller order", true, true, []string{"http/1.1", "h2"}},
		{"HTTP/2 only", false, true, []string{"h2"}},
		{"HTTP/1.1 only", true, false, []string{"http/1.1"}},
		{"no TLS HTTP protocols", false, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var protocols http.Protocols
			protocols.SetHTTP1(tc.http1)
			protocols.SetHTTP2(tc.http2)
			tr := &http.Transport{
				Protocols:       &protocols,
				TLSClientConfig: &tls.Config{NextProtos: slices.Clone(advertised)},
			}
			pinned := newPinnedTransportFrom(link, tr)
			if got := pinned.TLSClientConfig.NextProtos; !slices.Equal(got, tc.want) {
				t.Errorf("pinned ALPN = %v, want %v", got, tc.want)
			}
			if !slices.Equal(tr.TLSClientConfig.NextProtos, advertised) {
				t.Errorf("caller ALPN changed to %v", tr.TLSClientConfig.NextProtos)
			}
		})
	}
}

func TestReview8SOAPRejectsProcessingInstructions(t *testing.T) {
	const envelope = `<Envelope><Header>%s</Header><Body><Get>%s</Get></Body></Envelope>`
	for name, body := range map[string]string{
		"prolog": `<?example test?>` + fmt.Sprintf(envelope, "", ""),
		"header": fmt.Sprintf(envelope, `<?example test?>`, ""),
		"action": fmt.Sprintf(envelope, "", `<?example test?>`),
		"epilog": fmt.Sprintf(envelope, "", "") + `<?example test?>`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeSOAP([]byte(body)); err == nil {
				t.Fatal("SOAP accepted a processing instruction")
			}
		})
	}
	if _, err := decodeSOAP([]byte(`<?xml version="1.0"?>` + fmt.Sprintf(envelope, "", ""))); err != nil {
		t.Fatalf("SOAP rejected the initial XML declaration: %v", err)
	}
}

func TestReview8DIDLRequiresInScopeNamespacePrefixes(t *testing.T) {
	for _, tc := range []struct {
		name, metadata string
		valid          bool
	}{
		{"undeclared root prefix", `<p:DIDL-Lite><item><title>Example</title></item></p:DIDL-Lite>`, false},
		{"undeclared title prefix", `<DIDL-Lite><item><dc:title>Example</dc:title></item></DIDL-Lite>`, false},
		{"undeclared attribute prefix", `<DIDL-Lite><item dc:id="1"><title>Example</title></item></DIDL-Lite>`, false},
		{"undeclared prefix equals a declared URI", `<DIDL-Lite xmlns:x="dc"><item><dc:title>Example</dc:title></item></DIDL-Lite>`, false},
		{"declaration ended at sibling", `<DIDL-Lite><item xmlns:dc="urn:dc"/><item><dc:title>Example</dc:title></item></DIDL-Lite>`, false},
		{"empty prefixed binding", `<DIDL-Lite><item xmlns:dc=""><dc:title>Example</dc:title></item></DIDL-Lite>`, false},
		{"inherited and built-in prefixes", `<DIDL-Lite xmlns:dc="urn:dc"><item xml:lang="en"><dc:title>Example</dc:title></item></DIDL-Lite>`, true},
		{"same-element declaration", `<DIDL-Lite><item><dc:title xmlns:dc="urn:dc">Example</dc:title></item></DIDL-Lite>`, true},
		{"shadow and restore", `<DIDL-Lite xmlns:dc="urn:dc"><item><unused xmlns:dc="urn:other" dc:id="1"/><dc:title>Example</dc:title></item></DIDL-Lite>`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &receiverRun{}
			_, _, fault := run.applyAction("SetAVTransportURI", map[string]string{
				"CurrentURI":         "http://192.168.1.20/test.mp4",
				"CurrentURIMetaData": tc.metadata,
			})
			if fault != nil {
				t.Fatalf("SetAVTransportURI fault: %+v", fault)
			}
			if tc.valid {
				if run.uriMetaData != tc.metadata || run.media.Title != "Example" {
					t.Errorf("valid DIDL stored as %q with title %q", run.uriMetaData, run.media.Title)
				}
			} else if run.uriMetaData != "" || run.media.Title != "" {
				t.Errorf("malformed DIDL stored as %q with title %q", run.uriMetaData, run.media.Title)
			}
		})
	}
}

// TestReview8EnforcePeerPinnedClientConcurrentFirstUseRace proves that sharing
// a fresh *http.Client/*http.Transport across an unpinned request and a pinned
// enforcePeerPinnedClient call does not race with net/http.Transport's lazy
// onceSetNextProtoDefaults / configureHTTP2 initialization.
func TestReview8EnforcePeerPinnedClientConcurrentFirstUseRace(t *testing.T) {
	tlsServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	tlsServer.EnableHTTP2 = true
	tlsServer.StartTLS()
	t.Cleanup(tlsServer.Close)

	certPool := x509.NewCertPool()
	certPool.AddCert(tlsServer.Certificate())

	plainServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(plainServer.Close)

	ctx := withPeerLink(t.Context(), PeerLink{Addr: netip.MustParseAddr("127.0.0.1")})

	t.Run("fresh TLS transport with ForceAttemptHTTP2 true", func(t *testing.T) {
		for i := range 32 {
			tr := &http.Transport{
				TLSClientConfig:   &tls.Config{RootCAs: certPool},
				ForceAttemptHTTP2: true,
			}
			client := &http.Client{Transport: tr}

			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)

			var getErr error
			go func() {
				defer wg.Done()
				<-start
				resp, err := client.Get(tlsServer.URL)
				if err != nil {
					getErr = err
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}()

			var pinned *http.Client
			go func() {
				defer wg.Done()
				<-start
				pinned = enforcePeerPinnedClient(ctx, client)
			}()

			close(start)
			wg.Wait()
			tr.CloseIdleConnections()

			if getErr != nil {
				t.Fatalf("iteration %d: unpinned Get failed: %v", i, getErr)
			}
			if pinned == nil {
				t.Fatalf("iteration %d: enforcePeerPinnedClient returned nil", i)
			}
		}
	})

	t.Run("fresh plain transport with ForceAttemptHTTP2 false", func(t *testing.T) {
		for i := range 32 {
			tr := &http.Transport{
				ResponseHeaderTimeout: 5 * time.Second,
			}
			client := &http.Client{Transport: tr}

			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)

			var getErr error
			go func() {
				defer wg.Done()
				<-start
				resp, err := client.Get(plainServer.URL)
				if err != nil {
					getErr = err
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}()

			var pinned *http.Client
			go func() {
				defer wg.Done()
				<-start
				pinned = enforcePeerPinnedClient(ctx, client)
			}()

			close(start)
			wg.Wait()
			tr.CloseIdleConnections()

			if getErr != nil {
				t.Fatalf("iteration %d: unpinned Get failed: %v", i, getErr)
			}
			if pinned == nil {
				t.Fatalf("iteration %d: enforcePeerPinnedClient returned nil", i)
			}
		}
	})
}

// TestReview8EnforcePeerPinnedClientHTTP2AndNilTransportSemantics proves
// synchronizing tr via Clone before inspecting it preserves HTTP/2 and HTTP/1.1
// semantics for both ForceAttemptHTTP2 true and false (including nil
// TLSClientConfig with custom timeouts) and handles a typed nil *http.Transport.
func TestReview8EnforcePeerPinnedClientHTTP2AndNilTransportSemantics(t *testing.T) {
	tlsServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	tlsServer.EnableHTTP2 = true
	tlsServer.StartTLS()
	t.Cleanup(tlsServer.Close)

	certPool := x509.NewCertPool()
	certPool.AddCert(tlsServer.Certificate())

	ctx := withPeerLink(t.Context(), PeerLink{Addr: netip.MustParseAddr("127.0.0.1")})

	t.Run("nil TLSClientConfig with ResponseHeaderTimeout and ForceAttemptHTTP2 false keeps HTTP/2 enabled", func(t *testing.T) {
		tr := &http.Transport{
			ResponseHeaderTimeout: 2 * time.Second,
			ForceAttemptHTTP2:     false,
		}
		client := &http.Client{Transport: tr}
		pinnedClient := enforcePeerPinnedClient(ctx, client)

		ex, ok := pinnedClient.Transport.(*exchangePinnedTransport)
		if !ok {
			t.Fatalf("Transport = %T, want *exchangePinnedTransport", pinnedClient.Transport)
		}
		single, ok := ex.inner.(*singleUsePinnedTransport)
		if !ok {
			t.Fatalf("inner = %T, want *singleUsePinnedTransport", ex.inner)
		}
		if single.transport.ResponseHeaderTimeout != 2*time.Second {
			t.Fatalf("ResponseHeaderTimeout = %v, want 2s", single.transport.ResponseHeaderTimeout)
		}
		if !single.transport.ForceAttemptHTTP2 {
			t.Fatalf("ForceAttemptHTTP2 = false, want true (default nil-TLSClientConfig transport enables HTTP/2)")
		}
	})

	t.Run("custom TLSClientConfig with ForceAttemptHTTP2 false stays HTTP/1.1", func(t *testing.T) {
		tr := &http.Transport{
			TLSClientConfig:   &tls.Config{RootCAs: certPool},
			ForceAttemptHTTP2: false,
		}
		client := &http.Client{Transport: tr}
		pinnedClient := enforcePeerPinnedClient(ctx, client)

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, tlsServer.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := pinnedClient.Do(req)
		if err != nil {
			t.Fatalf("pinned HTTP/1.1 request failed: %v", err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		if resp.ProtoMajor != 1 {
			t.Fatalf("ProtoMajor = %d, want 1", resp.ProtoMajor)
		}
	})

	t.Run("custom TLSClientConfig with ForceAttemptHTTP2 true negotiates HTTP/2", func(t *testing.T) {
		tr := &http.Transport{
			TLSClientConfig:   &tls.Config{RootCAs: certPool},
			ForceAttemptHTTP2: true,
		}
		client := &http.Client{Transport: tr}
		pinnedClient := enforcePeerPinnedClient(ctx, client)

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, tlsServer.URL, nil)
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
			t.Fatalf("ProtoMajor = %d, want 2", resp.ProtoMajor)
		}
	})

	t.Run("typed nil *http.Transport does not panic", func(t *testing.T) {
		var nilTr *http.Transport
		client := &http.Client{Transport: nilTr}
		pinnedClient := enforcePeerPinnedClient(ctx, client)
		ex, ok := pinnedClient.Transport.(*exchangePinnedTransport)
		if !ok {
			t.Fatalf("Transport = %T, want *exchangePinnedTransport", pinnedClient.Transport)
		}
		if _, ok := ex.inner.(*pinnedPeerTransport); !ok {
			t.Fatalf("inner = %T, want *pinnedPeerTransport", ex.inner)
		}
	})
}

// TestReview8AnnouncementMulticastAllBeforeBindAndJoin proves IP_MULTICAST_ALL
// is cleared both inside ListenConfig.Control before bind() returns and again
// before ingress metadata / multicast group join in listenAnnouncementMulticastSocket.
func TestReview8AnnouncementMulticastAllBeforeBindAndJoin(t *testing.T) {
	t.Run("real bind clears multicast-all before bind and join", func(t *testing.T) {
		origBind := announcementSocketBind
		origDisable := announcementSocketDisableMulticastAll
		origConfigure := announcementSocketConfigure
		origReader := newSSDPDatagramReader
		origJoin := announcementSocketJoin
		t.Cleanup(func() {
			announcementSocketBind = origBind
			announcementSocketDisableMulticastAll = origDisable
			announcementSocketConfigure = origConfigure
			newSSDPDatagramReader = origReader
			announcementSocketJoin = origJoin
		})

		var order []string
		announcementSocketDisableMulticastAll = func(fd uintptr) error {
			order = append(order, "pre-bind-multicast-all")
			return origDisable(fd)
		}
		announcementSocketBind = func(group *net.UDPAddr) (*net.UDPConn, error) {
			conn, err := origBind(group)
			if err == nil {
				order = append(order, "bind-returned")
			}
			return conn, err
		}
		announcementSocketConfigure = func(c *net.UDPConn) error {
			order = append(order, "configure-multicast-all")
			return origConfigure(c)
		}
		newSSDPDatagramReader = func(c *net.UDPConn) ssdpDatagramReader {
			order = append(order, "ingress-metadata")
			return origReader(c)
		}
		announcementSocketJoin = func(c *net.UDPConn, iface *net.Interface, group net.IP) error {
			order = append(order, "join-group")
			return origJoin(c, iface, group)
		}

		group := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 0}
		conn, err := listenAnnouncementMulticastSocket(nil, group)
		if err != nil {
			t.Fatalf("listenAnnouncementMulticastSocket(nil, %v) failed: %v", group, err)
		}
		t.Cleanup(func() { _ = conn.Close() })

		want := []string{
			"pre-bind-multicast-all",
			"bind-returned",
			"configure-multicast-all",
			"ingress-metadata",
			"join-group",
		}
		if !slices.Equal(order, want) {
			t.Fatalf("setup order = %v, want %v", order, want)
		}
	})

	t.Run("stubbed bind still configures multicast-all before join", func(t *testing.T) {
		origBind := announcementSocketBind
		origConfigure := announcementSocketConfigure
		origReader := newSSDPDatagramReader
		origJoin := announcementSocketJoin
		t.Cleanup(func() {
			announcementSocketBind = origBind
			announcementSocketConfigure = origConfigure
			newSSDPDatagramReader = origReader
			announcementSocketJoin = origJoin
		})

		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatalf("listen loopback socket: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })

		var order []string
		announcementSocketBind = func(*net.UDPAddr) (*net.UDPConn, error) {
			order = append(order, "bind")
			return conn, nil
		}
		announcementSocketConfigure = func(c *net.UDPConn) error {
			order = append(order, "configure-multicast-all")
			return origConfigure(c)
		}
		newSSDPDatagramReader = func(c *net.UDPConn) ssdpDatagramReader {
			order = append(order, "ingress-metadata")
			return udpDatagramReader{conn: c}
		}
		announcementSocketJoin = func(*net.UDPConn, *net.Interface, net.IP) error {
			order = append(order, "join-group")
			return nil
		}

		group := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 1900}
		joined, err := listenAnnouncementMulticastSocket(nil, group)
		if err != nil {
			t.Fatalf("listenAnnouncementMulticastSocket failed: %v", err)
		}
		if joined != conn {
			t.Fatalf("returned socket = %p, want %p", joined, conn)
		}

		want := []string{"bind", "configure-multicast-all", "ingress-metadata", "join-group"}
		if !slices.Equal(order, want) {
			t.Fatalf("setup order = %v, want %v", order, want)
		}
	})
}

func TestReview8AnnouncementMulticastAllErrorsPropagate(t *testing.T) {
	group := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250)}
	optionErr := errors.New("cannot clear multicast-all")
	t.Run("pre-bind failure", func(t *testing.T) {
		disable := announcementSocketDisableMulticastAll
		t.Cleanup(func() { announcementSocketDisableMulticastAll = disable })
		announcementSocketDisableMulticastAll = func(uintptr) error { return optionErr }

		conn, err := announcementSocketBind(group)
		if conn != nil {
			_ = conn.Close()
		}
		if conn != nil || !errors.Is(err, optionErr) {
			t.Fatalf("bind = (%v, %v), want the multicast option error", conn, err)
		}
	})
	t.Run("pre-join failure closes socket", func(t *testing.T) {
		bind, configure, reader, join := announcementSocketBind, announcementSocketConfigure, newSSDPDatagramReader, announcementSocketJoin
		t.Cleanup(func() {
			announcementSocketBind, announcementSocketConfigure = bind, configure
			newSSDPDatagramReader, announcementSocketJoin = reader, join
		})
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		announcementSocketBind = func(*net.UDPAddr) (*net.UDPConn, error) { return conn, nil }
		announcementSocketConfigure = func(*net.UDPConn) error { return optionErr }
		newSSDPDatagramReader = func(c *net.UDPConn) ssdpDatagramReader {
			t.Error("ingress metadata enabled after the option failed")
			return udpDatagramReader{conn: c}
		}
		announcementSocketJoin = func(*net.UDPConn, *net.Interface, net.IP) error {
			t.Error("joined multicast group after the option failed")
			return nil
		}
		if got, err := listenAnnouncementMulticastSocket(nil, group); got != nil || !errors.Is(err, optionErr) {
			t.Fatalf("listen = (%v, %v), want the multicast option error", got, err)
		}
		if err := conn.SetReadDeadline(time.Now()); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("socket was left open, SetReadDeadline returned %v", err)
		}
	})
}

func TestReview8LocalAutoIPScopeMixedPrivateAndAutoIPInterface(t *testing.T) {
	origList := listNetworkInterfaces
	origAddrs := interfaceAddresses
	origRoute := localAutoIPRouteAddr
	t.Cleanup(func() {
		listNetworkInterfaces = origList
		interfaceAddresses = origAddrs
		localAutoIPRouteAddr = origRoute
	})

	mixedDevice := net.Interface{Index: 7, Name: "lan0", Flags: net.FlagUp | net.FlagMulticast}
	listNetworkInterfaces = func() ([]net.Interface, error) {
		return []net.Interface{mixedDevice}, nil
	}
	interfaceAddresses = func(iface net.Interface) ([]net.Addr, error) {
		if iface.Index != mixedDevice.Index {
			return nil, nil
		}
		return []net.Addr{
			&net.IPNet{IP: net.IPv4(192, 168, 1, 10), Mask: net.CIDRMask(24, 32)},
			&net.IPNet{IP: net.IPv4(169, 254, 20, 10), Mask: net.CIDRMask(16, 32)},
		}, nil
	}
	localAutoIPRouteAddr = func(peer netip.Addr) (netip.Addr, bool) {
		if peer == netip.MustParseAddr("169.254.20.20") {
			return netip.MustParseAddr("169.254.20.10"), true
		}
		return netip.Addr{}, false
	}

	ifaces := ssdpInterfaces()
	if len(ifaces) != 1 || ifaces[0].ip != [4]byte{192, 168, 1, 10} {
		t.Fatalf("expected private address to remain preferred on mixed NIC, got %+v", ifaces)
	}

	peerAddr := netip.MustParseAddr("169.254.20.20")
	localAddr := netip.MustParseAddr("169.254.20.10")

	scope, ok := localAutoIPScope(peerAddr)
	if !ok {
		t.Fatalf("localAutoIPScope(%v) returned ok=false on mixed private+Auto-IP NIC", peerAddr)
	}
	if scope.Interface != mixedDevice.Name || scope.InterfaceIndex != mixedDevice.Index || scope.LocalAddr != localAddr {
		t.Fatalf("localAutoIPScope = %+v, want interface %q index %d local %v", scope, mixedDevice.Name, mixedDevice.Index, localAddr)
	}

	peerIP := net.IPv4(169, 254, 20, 20)
	link := legacyPeerLink(peerIP)
	if !link.AutoIPScoped() || link.Interface != mixedDevice.Name || link.InterfaceIndex != mixedDevice.Index || link.LocalAddr != localAddr {
		t.Fatalf("legacyPeerLink = %+v, want verified Auto-IP scope on %s", link, mixedDevice.Name)
	}

	const descriptionLocation = "http://169.254.20.20:1234/description.xml"
	client := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(round61DescriptionXML("uuid:review8-mixed-autoip"))),
			Request:    req,
		}, nil
	})}

	devForPeer, err := fetchDescriptionForPeer(t.Context(), client, descriptionLocation, peerIP)
	if err != nil {
		t.Fatalf("fetchDescriptionForPeer on mixed private+Auto-IP NIC failed: %v", err)
	}
	if !devForPeer.Peer.AutoIPScoped() || devForPeer.Peer.Interface != mixedDevice.Name ||
		devForPeer.Peer.InterfaceIndex != mixedDevice.Index || devForPeer.Peer.LocalAddr != localAddr {
		t.Fatalf("fetchDescriptionForPeer Peer = %+v, want verified Auto-IP scope on %s", devForPeer.Peer, mixedDevice.Name)
	}

	devDiscovered, err := fetchDiscoveredDescription(t.Context(), client, descriptionLocation, peerIP, false)
	if err != nil {
		t.Fatalf("fetchDiscoveredDescription on mixed private+Auto-IP NIC failed: %v", err)
	}
	if !devDiscovered.Peer.AutoIPScoped() || devDiscovered.Peer.LocalAddr != localAddr {
		t.Fatalf("fetchDiscoveredDescription Peer = %+v, want verified Auto-IP scope on %s", devDiscovered.Peer, mixedDevice.Name)
	}

	t.Run("rejects unmatched local address and reserved peers", func(t *testing.T) {
		localAutoIPRouteAddr = func(peer netip.Addr) (netip.Addr, bool) {
			switch peer {
			case netip.MustParseAddr("169.254.20.21"):
				return netip.MustParseAddr("169.254.99.10"), true // not on lan0
			case netip.MustParseAddr("169.254.20.22"):
				return netip.MustParseAddr("192.168.1.10"), true // non-Auto-IP local addr
			default:
				return localAddr, true
			}
		}
		if got, ok := localAutoIPScope(netip.MustParseAddr("169.254.20.21")); ok {
			t.Errorf("unmatched local Auto-IP address accepted: %+v", got)
		}
		if got, ok := localAutoIPScope(netip.MustParseAddr("169.254.20.22")); ok {
			t.Errorf("non-Auto-IP local address accepted: %+v", got)
		}
		if got, ok := localAutoIPScope(netip.MustParseAddr("169.254.169.254")); ok {
			t.Errorf("cloud metadata peer accepted: %+v", got)
		}
		if got, ok := localAutoIPScope(netip.MustParseAddr("169.254.0.5")); ok {
			t.Errorf("reserved Auto-IP peer accepted: %+v", got)
		}
	})

	t.Run("matches preferred ip without locals and prefers longest matching prefix", func(t *testing.T) {
		ipOnly := ssdpInterface{
			device: net.Interface{Index: 9, Name: "auto0", Flags: net.FlagUp | net.FlagMulticast},
			ip:     [4]byte{169, 254, 20, 10},
		}
		got, ok := matchLocalAutoIPScope(peerAddr, localAddr, []ssdpInterface{ipOnly})
		if !ok || got.Interface != "auto0" || got.InterfaceIndex != 9 || got.LocalAddr != localAddr {
			t.Fatalf("matchLocalAutoIPScope(ip-only) = (%+v, %v), want auto0", got, ok)
		}

		broader := ssdpInterface{
			device: net.Interface{Index: 10, Name: "lan1", Flags: net.FlagUp | net.FlagMulticast},
			ip:     [4]byte{192, 168, 2, 10},
			locals: []netip.Prefix{
				netip.MustParsePrefix("192.168.2.10/24"),
				netip.MustParsePrefix("169.254.20.10/16"),
			},
		}
		narrower := ssdpInterface{
			device: net.Interface{Index: 11, Name: "lan2", Flags: net.FlagUp | net.FlagMulticast},
			ip:     [4]byte{192, 168, 3, 10},
			locals: []netip.Prefix{
				netip.MustParsePrefix("192.168.3.10/24"),
				netip.MustParsePrefix("169.254.20.10/24"),
			},
		}
		got, ok = matchLocalAutoIPScope(peerAddr, localAddr, []ssdpInterface{broader, narrower})
		if !ok || got.Interface != "lan2" || got.InterfaceIndex != 11 || got.LocalAddr != localAddr {
			t.Fatalf("matchLocalAutoIPScope(longest prefix) = (%+v, %v), want lan2", got, ok)
		}
	})
}

func TestReview8DIDLRejectsMalformedColonsAndReservedNamespaces(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata string
		valid    bool
	}{
		{
			name:     "leading colon element",
			metadata: `<DIDL-Lite><:item><title>Example</title></:item></DIDL-Lite>`,
			valid:    false,
		},
		{
			name:     "trailing colon element",
			metadata: `<DIDL-Lite><item:><title>Example</title></item:></DIDL-Lite>`,
			valid:    false,
		},
		{
			name:     "multiple colons element with declared prefix",
			metadata: `<DIDL-Lite xmlns:a="urn:a"><a:b:c><title>Example</title></a:b:c></DIDL-Lite>`,
			valid:    false,
		},
		{
			name:     "trailing colon xmlns attribute",
			metadata: `<DIDL-Lite xmlns:="urn:x"><item><title>Example</title></item></DIDL-Lite>`,
			valid:    false,
		},
		{
			name:     "leading colon attribute",
			metadata: `<DIDL-Lite :a="1"><item><title>Example</title></item></DIDL-Lite>`,
			valid:    false,
		},
		{
			name:     "trailing colon attribute",
			metadata: `<DIDL-Lite a:="1"><item><title>Example</title></item></DIDL-Lite>`,
			valid:    false,
		},
		{
			name:     "multiple colons attribute with declared prefix",
			metadata: `<DIDL-Lite xmlns:a="urn:a" a:b:c="1"><item><title>Example</title></item></DIDL-Lite>`,
			valid:    false,
		},
		{
			name:     "multiple colons xmlns declaration",
			metadata: `<DIDL-Lite xmlns:a:b="urn:x"><item><title>Example</title></item></DIDL-Lite>`,
			valid:    false,
		},
		{
			name:     "default xmlns bound to xml namespace URI",
			metadata: `<DIDL-Lite xmlns="http://www.w3.org/XML/1998/namespace"><item><title>Example</title></item></DIDL-Lite>`,
			valid:    false,
		},
		{
			name:     "default xmlns bound to xmlns namespace URI",
			metadata: `<DIDL-Lite xmlns="http://www.w3.org/2000/xmlns/"><item><title>Example</title></item></DIDL-Lite>`,
			valid:    false,
		},
		{
			name:     "non-xml prefix bound to xml namespace URI",
			metadata: `<DIDL-Lite xmlns:x="http://www.w3.org/XML/1998/namespace"><item><title>Example</title></item></DIDL-Lite>`,
			valid:    false,
		},
		{
			name:     "prefix bound to xmlns namespace URI",
			metadata: `<DIDL-Lite xmlns:x="http://www.w3.org/2000/xmlns/"><item><title>Example</title></item></DIDL-Lite>`,
			valid:    false,
		},
		{
			name:     "xml prefix bound to xmlns namespace URI",
			metadata: `<DIDL-Lite xmlns:xml="http://www.w3.org/2000/xmlns/"><item><title>Example</title></item></DIDL-Lite>`,
			valid:    false,
		},
		{
			name:     "xml prefix bound to unrelated URI",
			metadata: `<DIDL-Lite xmlns:xml="urn:not-xml"><item><title>Example</title></item></DIDL-Lite>`,
			valid:    false,
		},
		{
			name:     "xmlns prefix declared to xmlns namespace URI",
			metadata: `<DIDL-Lite xmlns:xmlns="http://www.w3.org/2000/xmlns/"><item><title>Example</title></item></DIDL-Lite>`,
			valid:    false,
		},
		{
			name:     "valid explicit xml declaration and empty default xmlns reset",
			metadata: `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:xml="http://www.w3.org/XML/1998/namespace"><item xmlns="" xml:lang="en"><title>Example</title></item></DIDL-Lite>`,
			valid:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sanitized := sanitizeCurrentURIMetaData(tc.metadata)
			if tc.valid {
				if sanitized != tc.metadata {
					t.Fatalf("sanitizeCurrentURIMetaData = %q, want valid metadata preserved", sanitized)
				}
			} else if sanitized != "" {
				t.Fatalf("sanitizeCurrentURIMetaData accepted malformed metadata: %q", sanitized)
			}

			run := &receiverRun{}
			_, _, fault := run.applyAction("SetAVTransportURI", map[string]string{
				"CurrentURI":         "http://192.168.1.20/test.mp4",
				"CurrentURIMetaData": tc.metadata,
			})
			if fault != nil {
				t.Fatalf("SetAVTransportURI fault: %+v", fault)
			}
			if tc.valid {
				if run.uriMetaData != tc.metadata || run.media.Title != "Example" {
					t.Errorf("valid DIDL stored as %q with title %q", run.uriMetaData, run.media.Title)
				}
			} else if run.uriMetaData != "" || run.media.Title != "" {
				t.Errorf("malformed DIDL stored as %q with title %q", run.uriMetaData, run.media.Title)
			}
		})
	}
}
