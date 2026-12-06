package main

import (
	"context"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"

	"binggantv/internal/dlna"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

// TestDLNAReceivedVolumeAndMuteDuringAsyncGuardSetup verifies Round-6 Bug 1:
// while the destination HTTP guard is starting up after SetAVTransportURI,
// incoming SetVolume and SetMute SOAP actions must be carried forward for that
// (receiver, mediaGen) so the very first playback open applies muted=true and
// volume=15, live SetVolume/SetMute after open continue updating playback, and
// stale receiver/media generations cannot clobber a newer cast.
func TestDLNAReceivedVolumeAndMuteDuringAsyncGuardSetup(t *testing.T) {
	t.Run("SetVolume and SetMute before guard completion apply on first open and live updates keep working", func(t *testing.T) {
		a := newApp()
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		type openSnapshot struct {
			volume   float64
			muted    bool
			playing  bool
			mediaGen uint64
		}
		var opensMu sync.Mutex
		var opens []openSnapshot
		a.openPlayerFn = func() {
			opensMu.Lock()
			opens = append(opens, openSnapshot{
				volume:   a.player.volume,
				muted:    a.player.muted,
				playing:  a.player.playing,
				mediaGen: a.player.dlnaMediaGen,
			})
			opensMu.Unlock()
		}

		a.dlnaRecvGen++
		myGen := a.dlnaRecvGen
		recv := &dlna.Receiver{FriendlyName: "Mute Guard Receiver", DisableSSDP: true}
		recv.OnReceive = a.dlnaReceiverOnReceive(myGen)
		a.dlnaRecv = recv
		a.dlnaRecvRunning = true
		a.dlnaPositionMu.Lock()
		a.dlnaRecvActiveGen = myGen
		a.dlnaPositionMu.Unlock()

		addr, err := recv.Start(a.baseContext())
		if err != nil && addr == "" {
			t.Fatalf("recv.Start: %v", err)
		}
		avControlURL := "http://" + addr + "/AVTransport/control"
		rcControlURL := "http://" + addr + "/RenderingControl/control"

		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		unlock := func() { releaseOnce.Do(func() { close(release) }) }
		prevHook := dlnaCastGuardCreateHook
		dlnaCastGuardCreateHook = func(target *app, _ string) {
			if target != a {
				return
			}
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}
		t.Cleanup(func() {
			unlock()
			dlnaCastGuardCreateHook = prevHook
		})

		client := dlna.NewClient(&http.Client{Timeout: 5 * time.Second})
		const castURL = "http://192.168.1.50/muted-cast.mp4"
		if err := client.SetAVTransportURI(t.Context(), avControlURL, castURL, "Muted Cast"); err != nil {
			t.Fatalf("SetAVTransportURI: %v", err)
		}
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for async guard-proxy worker to start")
		}

		if err := client.SetVolume(t.Context(), rcControlURL, 15); err != nil {
			t.Fatalf("SetVolume(15): %v", err)
		}
		if err := client.SetMute(t.Context(), rcControlURL, true); err != nil {
			t.Fatalf("SetMute(true): %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play: %v", err)
		}
		// Ensure all SOAP UI callbacks ran while proxy setup is still held open.
		drain()

		// Release guard creation and wait for the cast to open.
		unlock()
		waitUntilCondition(t, 3*time.Second, func() bool {
			var pending bool
			dlnaCastGuardJobs.Range(func(k, _ any) bool {
				if key, ok := k.(dlnaCastGuardJobKey); ok && key.app == a {
					pending = true
					return false
				}
				return true
			})
			drain()
			return !pending
		}, "async guard setup to finish")

		opensMu.Lock()
		gotOpens := append([]openSnapshot(nil), opens...)
		opensMu.Unlock()
		if len(gotOpens) != 1 {
			t.Fatalf("open count = %d, want 1 (%+v)", len(gotOpens), gotOpens)
		}
		first := gotOpens[0]
		if !first.muted {
			t.Fatalf("first playback open muted = false, want true (snapshot=%+v)", first)
		}
		if math.Abs(first.volume-0.15) > 1e-6 {
			t.Fatalf("first playback open volume = %.4f, want 0.15 (snapshot=%+v)", first.volume, first)
		}
		if !first.playing {
			t.Fatalf("first playback open playing = false, want true (snapshot=%+v)", first)
		}
		if first.mediaGen == 0 {
			t.Fatalf("first playback open mediaGen = 0, want non-zero")
		}

		// Attach a fake native surface and verify SetVolume/SetMute after open
		// continue updating live playback.
		surf := newFakeNativePlayerSurface("test")
		a.dispatchFn(func() {
			a.player.nativeActive = true
			a.player.nativeSurf = surf
			a.player.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 60}
		})
		drain()

		if err := client.SetVolume(t.Context(), rcControlURL, 65); err != nil {
			t.Fatalf("post-open SetVolume(65): %v", err)
		}
		if err := client.SetMute(t.Context(), rcControlURL, false); err != nil {
			t.Fatalf("post-open SetMute(false): %v", err)
		}
		drain()

		var gotVol float64
		var gotMuted bool
		a.dispatchFn(func() {
			gotVol = a.player.volume
			gotMuted = a.player.muted
		})
		drain()
		if math.Abs(gotVol-0.65) > 1e-6 || gotMuted {
			t.Fatalf("post-open audio = (vol=%.4f, muted=%v), want (0.65, false)", gotVol, gotMuted)
		}
		surf.mu.Lock()
		surfVol, surfMuted := surf.volume, surf.muted
		surf.mu.Unlock()
		if math.Abs(surfVol-0.65) > 1e-6 || surfMuted {
			t.Fatalf("native surface audio = (vol=%.4f, muted=%v), want (0.65, false)", surfVol, surfMuted)
		}

		// Stale events from an older receiver generation or older media
		// generation must never clobber the active cast.
		staleRecvCB := a.dlnaReceiverOnReceive(myGen - 1)
		staleRecvCB(dlna.ReceivedMedia{
			Action:            "SetMute",
			Muted:             true,
			Volume:            5,
			HasRenderingState: true,
			MediaGen:          first.mediaGen,
		})
		currentRecvCB := a.dlnaReceiverOnReceive(myGen)
		currentRecvCB(dlna.ReceivedMedia{
			Action:            "SetVolume",
			Volume:            5,
			Muted:             true,
			HasRenderingState: true,
			MediaGen:          first.mediaGen - 1,
		})
		drain()

		a.dispatchFn(func() {
			gotVol = a.player.volume
			gotMuted = a.player.muted
		})
		drain()
		if math.Abs(gotVol-0.65) > 1e-6 || gotMuted {
			t.Fatalf("stale rendering events clobbered active cast: got (vol=%.4f, muted=%v), want (0.65, false)", gotVol, gotMuted)
		}
	})

	t.Run("pending cast B SetVolume/SetMute do not touch active cast A and apply when B opens", func(t *testing.T) {
		a := newApp()
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		a.dlnaRecvGen++
		myGen := a.dlnaRecvGen
		recv := &dlna.Receiver{FriendlyName: "Cast Switch Mute Receiver", DisableSSDP: true}
		recv.OnReceive = a.dlnaReceiverOnReceive(myGen)
		a.dlnaRecv = recv
		a.dlnaRecvRunning = true
		a.dlnaPositionMu.Lock()
		a.dlnaRecvActiveGen = myGen
		a.dlnaPositionMu.Unlock()

		addr, err := recv.Start(a.baseContext())
		if err != nil && addr == "" {
			t.Fatalf("recv.Start: %v", err)
		}
		avControlURL := "http://" + addr + "/AVTransport/control"
		rcControlURL := "http://" + addr + "/RenderingControl/control"
		client := dlna.NewClient(&http.Client{Timeout: 5 * time.Second})

		// Open Cast A first at default volume=100, muted=false.
		const castAURL = "http://192.168.1.50/cast-a.mp4"
		if err := client.SetAVTransportURI(t.Context(), avControlURL, castAURL, "Cast A"); err != nil {
			t.Fatalf("SetAVTransportURI A: %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play A: %v", err)
		}
		waitUntilCondition(t, 3*time.Second, func() bool {
			var active bool
			a.dispatchFn(func() {
				active = a.player.sessionActive && a.player.dlnaMediaGen > 0
			})
			drain()
			return active
		}, "Cast A to open")

		var mediaGenA uint64
		a.dispatchFn(func() {
			mediaGenA = a.player.dlnaMediaGen
		})
		drain()

		// Block guard setup for incoming Cast B.
		enteredB := make(chan struct{}, 1)
		releaseB := make(chan struct{})
		var releaseOnce sync.Once
		unlockB := func() { releaseOnce.Do(func() { close(releaseB) }) }
		prevHook := dlnaCastGuardCreateHook
		const castBURL = "http://192.168.1.51/cast-b.mp4"
		dlnaCastGuardCreateHook = func(target *app, rawURL string) {
			if target != a || rawURL != castBURL {
				return
			}
			select {
			case enteredB <- struct{}{}:
			default:
			}
			<-releaseB
		}
		t.Cleanup(func() {
			unlockB()
			dlnaCastGuardCreateHook = prevHook
		})

		if err := client.SetAVTransportURI(t.Context(), avControlURL, castBURL, "Cast B"); err != nil {
			t.Fatalf("SetAVTransportURI B: %v", err)
		}
		select {
		case <-enteredB:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Cast B guard worker")
		}

		if err := client.SetVolume(t.Context(), rcControlURL, 20); err != nil {
			t.Fatalf("SetVolume(20) for B: %v", err)
		}
		if err := client.SetMute(t.Context(), rcControlURL, true); err != nil {
			t.Fatalf("SetMute(true) for B: %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play B: %v", err)
		}
		drain()

		// While Cast B is still pending, Cast A must remain untouched.
		var volWhileB, mutedWhileB, genWhileB = 0.0, false, uint64(0)
		a.dispatchFn(func() {
			volWhileB = a.player.volume
			mutedWhileB = a.player.muted
			genWhileB = a.player.dlnaMediaGen
		})
		drain()
		if genWhileB != mediaGenA || mutedWhileB || math.Abs(volWhileB-1.0) > 1e-6 {
			t.Fatalf("pending Cast B rendering controls touched Cast A: gen=%d (want %d), vol=%.4f, muted=%v",
				genWhileB, mediaGenA, volWhileB, mutedWhileB)
		}

		// Release Cast B and verify it opens with volume=20% and muted=true.
		unlockB()
		waitUntilCondition(t, 3*time.Second, func() bool {
			var gen uint64
			a.dispatchFn(func() { gen = a.player.dlnaMediaGen })
			drain()
			return gen > mediaGenA
		}, "Cast B to open")

		var gotVol float64
		var gotMuted bool
		var gotPlaying bool
		a.dispatchFn(func() {
			gotVol = a.player.volume
			gotMuted = a.player.muted
			gotPlaying = a.player.playing
		})
		drain()
		if !gotMuted || math.Abs(gotVol-0.20) > 1e-6 || !gotPlaying {
			t.Fatalf("Cast B opened with (vol=%.4f, muted=%v, playing=%v), want (0.20, true, true)",
				gotVol, gotMuted, gotPlaying)
		}
	})
}

// TestDLNAReceiverLinkLocalUploadPlaysWhileSenderLinkLocalRejected verifies Round-6 Bug 2:
// receiver-owned local uploads (even when their advertised/response URL is IPv4 link-local)
// open cleanly in the player via the verified local loopback URL, whereas sender-provided
// link-local media URLs in SetAVTransportURI (and unverified spoofed LocalURLs) remain
// strictly rejected by the destination policy.
func TestDLNAReceiverLinkLocalUploadPlaysWhileSenderLinkLocalRejected(t *testing.T) {
	a := newApp()
	t.Cleanup(func() {
		a.stopDLNAGuardProxy()
		a.stopDLNAReceiver()
		a.shutdown()
	})
	drain := newFIFOTestDispatcher(t, a)

	a.dlnaRecvGen++
	myGen := a.dlnaRecvGen
	recv := &dlna.Receiver{
		FriendlyName: "Upload LinkLocal TV",
		ListenAddr:   "0.0.0.0:0",
		DisableSSDP:  true,
	}
	recv.OnReceive = a.dlnaReceiverOnReceive(myGen)
	a.dlnaRecv = recv
	a.dlnaRecvRunning = true
	a.dlnaPositionMu.Lock()
	a.dlnaRecvActiveGen = myGen
	a.dlnaPositionMu.Unlock()

	addr, err := recv.Start(a.baseContext())
	if err != nil && addr == "" {
		t.Fatalf("recv.Start: %v", err)
	}
	_, port, err := splitHostPortString(addr)
	if err != nil {
		t.Fatalf("split receiver addr %q: %v", addr, err)
	}
	loopbackAddr := "127.0.0.1:" + port

	// 1. Upload a real file to the running receiver.
	const payload = "uploaded-video-payload"
	httpClient := &http.Client{Timeout: 5 * time.Second}
	resp, err := httpClient.Post("http://"+loopbackAddr+"/media/upload?ext=.mp4&title=LinkLocalMovie",
		"application/octet-stream", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("POST /media/upload: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("upload status = %d, want 201: %s", resp.StatusCode, raw)
	}
	var uploaded struct {
		URL   string `json:"url"`
		Title string `json:"title"`
		Bytes int64  `json:"bytes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&uploaded); err != nil {
		t.Fatalf("decode upload response: %v", err)
	}
	parsedResp, err := url.Parse(uploaded.URL)
	if err != nil {
		t.Fatalf("parse uploaded URL %q: %v", uploaded.URL, err)
	}
	drain()

	var openedURL string
	var sessionActive, playing, isCurrentDLNA bool
	a.dispatchFn(func() {
		sessionActive = a.player.sessionActive
		playing = a.player.playing
		openedURL = a.activePlayerURL()
		isCurrentDLNA = a.isCurrentDLNAReceivedOrGuardedMedia()
	})
	drain()
	wantLocalURL := "http://" + loopbackAddr + parsedResp.Path
	if !sessionActive || !playing || openedURL != wantLocalURL || !isCurrentDLNA {
		t.Fatalf("upload playback = (active=%v, playing=%v, url=%q, current=%v), want (true, true, %q, true)",
			sessionActive, playing, openedURL, isCurrentDLNA, wantLocalURL)
	}

	// Verify the opened local URL actually serves the uploaded bytes.
	getResp, err := httpClient.Get(openedURL)
	if err != nil {
		t.Fatalf("GET opened upload URL %q: %v", openedURL, err)
	}
	bodyBytes, _ := io.ReadAll(getResp.Body)
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK || string(bodyBytes) != payload {
		t.Fatalf("GET %q = (%d, %q), want (200, %q)", openedURL, getResp.StatusCode, string(bodyBytes), payload)
	}

	// 2. Simulate the exact link-local upload callback (LAN/link-local URL in
	// media.URL + verified loopback LocalURL owned by recv) after stopping the
	// previous playback session.
	a.dispatchFn(func() {
		a.clearDLNAReceivedMedia()
	})
	drain()

	onRecv := a.dlnaReceiverOnReceive(myGen)
	onRecv(dlna.ReceivedMedia{
		Action:            "Play",
		Title:             "Direct Ethernet Clip",
		URL:               "http://169.254.10.20:" + port + parsedResp.Path,
		LocalURL:          wantLocalURL,
		Volume:            80,
		Muted:             false,
		HasRenderingState: true,
		MediaGen:          10,
	})
	drain()

	a.dispatchFn(func() {
		sessionActive = a.player.sessionActive
		playing = a.player.playing
		openedURL = a.activePlayerURL()
		isCurrentDLNA = a.isCurrentDLNAReceivedOrGuardedMedia()
	})
	drain()
	if !sessionActive || !playing || openedURL != wantLocalURL || !isCurrentDLNA {
		t.Fatalf("link-local upload callback = (active=%v, playing=%v, url=%q, current=%v), want (true, true, %q, true)",
			sessionActive, playing, openedURL, isCurrentDLNA, wantLocalURL)
	}

	// 3. Sender-provided link-local URLs via SetAVTransportURI (including cloud
	// IMDS and even a link-local URL pointing at the receiver's own upload path)
	// MUST STILL be rejected by the destination policy.
	a.dispatchFn(func() {
		a.clearDLNAReceivedMedia()
	})
	drain()

	client := dlna.NewClient(httpClient)
	avControlURL := "http://" + loopbackAddr + "/AVTransport/control"
	for _, blockedURL := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://169.254.10.20:" + port + parsedResp.Path,
	} {
		// Even from a loopback SOAP caller (which skips receiver-side
		// remoteMediaURIAllowed), the app's destination policy MUST reject it.
		if err := client.SetAVTransportURI(t.Context(), avControlURL, blockedURL, "Blocked LinkLocal"); err != nil {
			t.Fatalf("loopback SetAVTransportURI(%q): %v", blockedURL, err)
		}
		_ = client.Play(t.Context(), avControlURL)
		drain()

		a.dispatchFn(func() {
			sessionActive = a.player.sessionActive
			openedURL = a.activePlayerURL()
		})
		drain()
		if sessionActive {
			t.Fatalf("sender-provided link-local URL %q unexpectedly opened player (url=%q)", blockedURL, openedURL)
		}
	}

	// 4. Spoofed LocalURL that is NOT owned by the running receiver MUST fail
	// closed and never open the player.
	onRecv(dlna.ReceivedMedia{
		Action:            "Play",
		Title:             "Spoofed IMDS",
		URL:               "http://169.254.169.254/latest/meta-data/",
		LocalURL:          "http://169.254.169.254/latest/meta-data/",
		Volume:            100,
		HasRenderingState: true,
		MediaGen:          99,
	})
	drain()

	a.dispatchFn(func() {
		sessionActive = a.player.sessionActive
		openedURL = a.activePlayerURL()
	})
	drain()
	if sessionActive {
		t.Fatalf("spoofed LocalURL unexpectedly opened player (url=%q)", openedURL)
	}
}

func splitHostPortString(addr string) (string, string, error) {
	u, err := url.Parse("http://" + addr)
	if err != nil {
		return "", "", err
	}
	return u.Hostname(), u.Port(), nil
}

type fakeLocalAddrConn struct {
	net.Conn
	localAddr net.Addr
}

func (c *fakeLocalAddrConn) LocalAddr() net.Addr {
	return c.localAddr
}

// fakeBoundLinkLocalListener backs a real 127.0.0.1:0 TCP listener while
// reporting a specific IPv4 link-local bind address (e.g. 169.254.10.20:<port>)
// on Addr() and accepted connections' LocalAddr().
type fakeBoundLinkLocalListener struct {
	net.Listener
	fakeIP        net.IP
	reportBoundIP bool
	port          int
}

func (l *fakeBoundLinkLocalListener) Addr() net.Addr {
	if !l.reportBoundIP {
		return l.Listener.Addr()
	}
	return &net.TCPAddr{IP: l.fakeIP, Port: l.port}
}

func (l *fakeBoundLinkLocalListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &fakeLocalAddrConn{
		Conn:      conn,
		localAddr: &net.TCPAddr{IP: l.fakeIP, Port: l.port},
	}, nil
}

// TestDLNAInterfaceBoundLinkLocalUploadPassesReplayGuardWhileSenderLinkLocalFails
// verifies Codex Review #12 Finding 1: an interface-bound link-local receiver
// upload (whose verified LocalURL keeps the bound 169.254.x.x:<port> address)
// passes all the way through dlnaReceiverOnReceive -> applyDLNAReceivedCast ->
// openPlayerChannelBuiltin -> prepareDLNAReplayGuard without error, whereas
// sender-provided link-local URLs still fail prepareDLNAReplayGuard and the
// receiver destination policy.
func TestDLNAInterfaceBoundLinkLocalUploadPassesReplayGuardWhileSenderLinkLocalFails(t *testing.T) {
	const linkLocalIP = "169.254.10.20"

	a := newApp()
	a.disableVideoOpen = true
	t.Cleanup(func() {
		a.stopDLNAGuardProxy()
		a.stopDLNAReceiver()
		a.shutdown()
	})
	drain := newFIFOTestDispatcher(t, a)

	var realPort int
	a.dlnaRecvGen++
	myGen := a.dlnaRecvGen
	recv := &dlna.Receiver{
		FriendlyName: "Interface-Bound LinkLocal TV",
		ListenAddr:   linkLocalIP + ":0",
		DisableSSDP:  true,
		ListenFunc: func(ctx context.Context, _ string) (net.Listener, error) {
			ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
			if err != nil {
				return nil, err
			}
			realPort = ln.Addr().(*net.TCPAddr).Port
			return &fakeBoundLinkLocalListener{
				Listener:      ln,
				fakeIP:        net.ParseIP(linkLocalIP),
				reportBoundIP: true,
				port:          realPort,
			}, nil
		},
	}
	recv.OnReceive = a.dlnaReceiverOnReceive(myGen)
	a.dlnaRecv = recv
	a.dlnaRecvRunning = true
	a.dlnaPositionMu.Lock()
	a.dlnaRecvActiveGen = myGen
	a.dlnaPositionMu.Unlock()

	addr, err := recv.Start(a.baseContext())
	if err != nil && addr == "" {
		t.Fatalf("recv.Start: %v", err)
	}
	portStr := strconv.Itoa(realPort)
	loopbackAddr := net.JoinHostPort("127.0.0.1", portStr)
	boundLinkLocalAddr := net.JoinHostPort(linkLocalIP, portStr)
	if addr != boundLinkLocalAddr {
		t.Fatalf("recv.Start addr = %q, want %q", addr, boundLinkLocalAddr)
	}

	// Upload a file over the simulated interface-bound link-local listener.
	const payload = "interface-bound-linklocal-payload"
	httpClient := &http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+loopbackAddr+"/media/upload?ext=.mp4&title=InterfaceBoundClip",
		strings.NewReader(payload))
	if err != nil {
		t.Fatalf("new upload request: %v", err)
	}
	req.Host = boundLinkLocalAddr
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Close = true

	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("POST /media/upload: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("upload status = %d, want 201: %s", resp.StatusCode, raw)
	}
	var uploaded struct {
		URL   string `json:"url"`
		Title string `json:"title"`
		Bytes int64  `json:"bytes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&uploaded); err != nil {
		t.Fatalf("decode upload response: %v", err)
	}
	if !strings.HasPrefix(uploaded.URL, "http://"+boundLinkLocalAddr+"/media/") {
		t.Fatalf("uploaded URL = %q, want prefix http://%s/media/", uploaded.URL, boundLinkLocalAddr)
	}
	if !recv.OwnsUploadedMediaURL(uploaded.URL) {
		t.Fatalf("OwnsUploadedMediaURL(%q) = false, want true", uploaded.URL)
	}

	// Verify playback opened all the way through openPlayerChannelBuiltin -> prepareDLNAReplayGuard.
	drain()
	var sessionActive, playing, isCurrentDLNA bool
	var loadErr, openedURL string
	a.dispatchFn(func() {
		sessionActive = a.player.sessionActive
		playing = a.player.playing
		loadErr = a.player.loadErr
		openedURL = a.activePlayerURL()
		isCurrentDLNA = a.isCurrentDLNAReceivedOrGuardedMedia()
	})
	drain()
	if !sessionActive || !playing || loadErr != "" || openedURL != uploaded.URL || !isCurrentDLNA {
		t.Fatalf("interface-bound link-local upload playback = (active=%v, playing=%v, loadErr=%q, url=%q, current=%v), want (true, true, \"\", %q, true)",
			sessionActive, playing, loadErr, openedURL, isCurrentDLNA, uploaded.URL)
	}

	// Direct prepareDLNAReplayGuard and guardDLNAHistoryReplayChannel checks.
	castCh := model.Channel{
		model.KeyName:              "InterfaceBoundClip",
		model.KeyURL:               uploaded.URL,
		model.KeyGroupTitle:        dlnaReceivedGroupTitle,
		model.KeySourceDirectProxy: "1",
	}
	if gotURL, guard, ok := a.prepareDLNAReplayGuard(castCh, uploaded.URL); !ok || gotURL != uploaded.URL || guard != nil {
		if guard != nil {
			guard.stop()
		}
		t.Fatalf("prepareDLNAReplayGuard(owned link-local upload) = (%q, %v, %v), want (%q, nil, true)",
			gotURL, guard != nil, ok, uploaded.URL)
	}
	if _, ok := a.guardDLNAHistoryReplayChannel(castCh); !ok {
		t.Fatalf("guardDLNAHistoryReplayChannel(owned link-local upload) = false, want true")
	}

	// Non-owned / sender-provided link-local URLs MUST still fail prepareDLNAReplayGuard
	// and guardDLNAHistoryReplayChannel, and fail closed when opened via openPlayerChannelBuiltin.
	for _, blockedURL := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://" + boundLinkLocalAddr + "/media/wrongtoken",
		"http://[fe80::1]:8080/stream.mp4",
	} {
		blockedCh := model.Channel{
			model.KeyName:              "Blocked LinkLocal",
			model.KeyURL:               blockedURL,
			model.KeyGroupTitle:        dlnaReceivedGroupTitle,
			model.KeySourceDirectProxy: "1",
		}
		if gotURL, guard, ok := a.prepareDLNAReplayGuard(blockedCh, blockedURL); ok {
			if guard != nil {
				guard.stop()
			}
			t.Fatalf("prepareDLNAReplayGuard(%q) = (%q, true), want blocked", blockedURL, gotURL)
		}
		if _, ok := a.guardDLNAHistoryReplayChannel(blockedCh); ok {
			t.Fatalf("guardDLNAHistoryReplayChannel(%q) = true, want false", blockedURL)
		}
		a.dispatchFn(func() {
			a.openPlayerChannelBuiltin("", blockedCh, []model.Channel{blockedCh}, []string{""}, 0, true, nil, false, playerStartPoint{})
			loadErr = a.player.loadErr
		})
		drain()
		if loadErr == "" {
			t.Fatalf("openPlayerChannelBuiltin(%q) succeeded with empty loadErr, want rejection", blockedURL)
		}
	}

	// Sender-provided link-local SetAVTransportURI (even pointing to the receiver's
	// own upload path without LocalURL) MUST still be rejected by dlnaReceiverOnReceive.
	a.dispatchFn(func() {
		a.closePlayerSession()
		a.clearDLNAReceivedMedia()
	})
	drain()
	avControlURL := "http://" + loopbackAddr + "/AVTransport/control"
	for _, blockedURL := range []string{
		"http://169.254.169.254/latest/meta-data/",
		uploaded.URL,
	} {
		// Send SOAP request with Host matching the bound address over loopback.
		soapBody := `<?xml version="1.0" encoding="utf-8"?>` +
			`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">` +
			`<s:Body><u:SetAVTransportURI xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">` +
			`<InstanceID>0</InstanceID><CurrentURI>` + blockedURL + `</CurrentURI><CurrentURIMetaData></CurrentURIMetaData>` +
			`</u:SetAVTransportURI></s:Body></s:Envelope>`
		soapReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, avControlURL, strings.NewReader(soapBody))
		if err != nil {
			t.Fatalf("new SOAP request: %v", err)
		}
		soapReq.Host = boundLinkLocalAddr
		soapReq.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
		soapReq.Header.Set("SOAPACTION", `"urn:schemas-upnp-org:service:AVTransport:1#SetAVTransportURI"`)
		soapResp, err := httpClient.Do(soapReq)
		if err != nil {
			t.Fatalf("SOAP SetAVTransportURI(%q): %v", blockedURL, err)
		}
		_ = soapResp.Body.Close()
		drain()

		a.dispatchFn(func() {
			sessionActive = a.player.sessionActive
			openedURL = a.activePlayerURL()
		})
		drain()
		if sessionActive {
			t.Fatalf("sender-provided link-local SetAVTransportURI(%q) unexpectedly opened player (url=%q)", blockedURL, openedURL)
		}
	}
}

// TestDLNASynchronousNoDispatcherReceiverPath verifies Codex Review #12 Finding 2:
// when started via startDLNAReceiverFromSettings with no dispatcher (synchronous
// startDLNAReceiver fallback), the receiver uses verified LocalURL for uploads,
// enforces the destination guard for sender-provided HTTP(S) URLs, rejects
// disallowed link-local/spoofed URLs, and respects pending SetVolume/SetMute.
func TestDLNASynchronousNoDispatcherReceiverPath(t *testing.T) {
	t.Run("wildcard bind upload, destination guard, pending audio, and link-local rejection", func(t *testing.T) {
		const linkLocalIP = "169.254.10.20"
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		if a.hasDispatcher() {
			t.Fatal("test requires no dispatcher (synchronous receiver path)")
		}

		var realPort int
		var acceptRewrite atomic.Bool
		a.dlnaRecv = &dlna.Receiver{
			FriendlyName: "Sync Fallback TV",
			ListenAddr:   "0.0.0.0:0",
			DisableSSDP:  true,
			ListenFunc: func(ctx context.Context, _ string) (net.Listener, error) {
				ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
				if err != nil {
					return nil, err
				}
				realPort = ln.Addr().(*net.TCPAddr).Port
				// Keep Listener.Addr() as wildcard 0.0.0.0:<port> while letting
				// the upload connection arrive over link-local 169.254.10.20.
				return &wildcardLinkLocalAcceptListener{
					Listener:    ln,
					fakeIP:      net.ParseIP(linkLocalIP),
					port:        realPort,
					rewriteNext: &acceptRewrite,
				}, nil
			},
		}
		a.startDLNAReceiverFromSettings()
		if !a.dlnaRecvRunning || a.dlnaRecvAddr == "" {
			t.Fatalf("startDLNAReceiverFromSettings (sync) failed: running=%v addr=%q err=%q",
				a.dlnaRecvRunning, a.dlnaRecvAddr, a.dlnaRecvErr)
		}

		portStr := strconv.Itoa(realPort)
		loopbackAddr := net.JoinHostPort("127.0.0.1", portStr)
		linkLocalAddr := net.JoinHostPort(linkLocalIP, portStr)
		httpClient := &http.Client{Timeout: 5 * time.Second}
		client := dlna.NewClient(httpClient)
		rcControlURL := "http://" + loopbackAddr + "/RenderingControl/control"
		avControlURL := "http://" + loopbackAddr + "/AVTransport/control"

		// Set pending volume/mute before uploading so the synchronous path must carry them into first open.
		if err := client.SetVolume(t.Context(), rcControlURL, 35); err != nil {
			t.Fatalf("SetVolume(35): %v", err)
		}
		if err := client.SetMute(t.Context(), rcControlURL, true); err != nil {
			t.Fatalf("SetMute(true): %v", err)
		}

		// Upload a file arriving over a fresh simulated link-local socket; LocalURL maps to loopback and opens cleanly.
		uploadClient := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
		acceptRewrite.Store(true)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			"http://"+loopbackAddr+"/media/upload?ext=.mp4&title=SyncUpload",
			strings.NewReader("sync-upload-bytes"))
		if err != nil {
			t.Fatalf("new upload request: %v", err)
		}
		req.Host = linkLocalAddr
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Close = true

		resp, err := uploadClient.Do(req)
		if err != nil {
			t.Fatalf("POST /media/upload: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("upload status = %d, want 201: %s", resp.StatusCode, raw)
		}
		var uploaded struct {
			URL string `json:"url"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&uploaded); err != nil {
			t.Fatalf("decode upload response: %v", err)
		}
		parsedUploaded, err := url.Parse(uploaded.URL)
		if err != nil {
			t.Fatalf("parse uploaded URL %q: %v", uploaded.URL, err)
		}
		wantLoopbackURL := "http://" + loopbackAddr + parsedUploaded.Path
		if !a.player.sessionActive || !a.player.playing || a.player.loadErr != "" || a.activePlayerURL() != wantLoopbackURL {
			t.Fatalf("sync upload playback = (active=%v, playing=%v, loadErr=%q, url=%q), want (true, true, \"\", %q)",
				a.player.sessionActive, a.player.playing, a.player.loadErr, a.activePlayerURL(), wantLoopbackURL)
		}
		if !a.player.muted || math.Abs(a.player.volume-0.35) > 1e-6 {
			t.Fatalf("sync upload audio = (vol=%.4f, muted=%v), want (0.35, true)", a.player.volume, a.player.muted)
		}

		// Sender-provided external HTTP URL MUST go through the app destination guard proxy.
		const lanCastURL = "http://192.168.1.50/sync-lan.mp4"
		if err := client.SetAVTransportURI(t.Context(), avControlURL, lanCastURL, "Sync LAN"); err != nil {
			t.Fatalf("SetAVTransportURI(LAN): %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play(LAN): %v", err)
		}
		if !a.player.sessionActive || a.player.loadErr != "" || a.dlnaLastReceivedURL != lanCastURL || !a.ownsDLNAGuardProxyURL(a.activePlayerURL()) {
			t.Fatalf("sync LAN cast = (active=%v, loadErr=%q, lastURL=%q, activeURL=%q, ownsGuard=%v), want guarded playback of %q",
				a.player.sessionActive, a.player.loadErr, a.dlnaLastReceivedURL, a.activePlayerURL(), a.ownsDLNAGuardProxyURL(a.activePlayerURL()), lanCastURL)
		}

		// Sender-provided link-local URL MUST be rejected on the synchronous path.
		a.clearDLNAReceivedMedia()
		a.stopDLNAGuardProxy()
		for _, blockedURL := range []string{
			"http://169.254.169.254/latest/meta-data/",
			"http://" + linkLocalAddr + parsedUploaded.Path,
		} {
			if err := client.SetAVTransportURI(t.Context(), avControlURL, blockedURL, "Blocked Sync"); err != nil {
				t.Fatalf("SetAVTransportURI(%q): %v", blockedURL, err)
			}
			_ = client.Play(t.Context(), avControlURL)
			if a.player.sessionActive {
				t.Fatalf("sync receiver path unexpectedly opened sender link-local URL %q (active=%q)", blockedURL, a.activePlayerURL())
			}
		}

		// Spoofed LocalURL on synchronous path MUST fail closed.
		a.dlnaRecv.OnReceive(dlna.ReceivedMedia{
			Action:            "Play",
			Title:             "Spoofed Sync IMDS",
			URL:               "http://169.254.169.254/latest/meta-data/",
			LocalURL:          "http://169.254.169.254/latest/meta-data/",
			Volume:            100,
			HasRenderingState: true,
			MediaGen:          999,
		})
		if a.player.sessionActive {
			t.Fatalf("sync receiver path unexpectedly opened spoofed LocalURL (active=%q)", a.activePlayerURL())
		}
	})

	t.Run("interface-bound link-local upload works on synchronous no-dispatcher path", func(t *testing.T) {
		const linkLocalIP = "169.254.10.20"
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		if a.hasDispatcher() {
			t.Fatal("test requires no dispatcher")
		}

		var realPort int
		a.dlnaRecv = &dlna.Receiver{
			FriendlyName: "Sync Interface-Bound TV",
			ListenAddr:   linkLocalIP + ":0",
			DisableSSDP:  true,
			ListenFunc: func(ctx context.Context, _ string) (net.Listener, error) {
				ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
				if err != nil {
					return nil, err
				}
				realPort = ln.Addr().(*net.TCPAddr).Port
				return &fakeBoundLinkLocalListener{
					Listener:      ln,
					fakeIP:        net.ParseIP(linkLocalIP),
					reportBoundIP: true,
					port:          realPort,
				}, nil
			},
		}
		a.startDLNAReceiverFromSettings()
		if !a.dlnaRecvRunning {
			t.Fatalf("startDLNAReceiverFromSettings (sync interface-bound) failed: %q", a.dlnaRecvErr)
		}

		portStr := strconv.Itoa(realPort)
		loopbackAddr := net.JoinHostPort("127.0.0.1", portStr)
		boundAddr := net.JoinHostPort(linkLocalIP, portStr)
		httpClient := &http.Client{Timeout: 5 * time.Second}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			"http://"+loopbackAddr+"/media/upload?ext=.mp4&title=SyncBound",
			strings.NewReader("sync-bound-bytes"))
		if err != nil {
			t.Fatalf("new upload request: %v", err)
		}
		req.Host = boundAddr
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Close = true
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatalf("POST /media/upload: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("upload status = %d, want 201: %s", resp.StatusCode, raw)
		}
		var uploaded struct {
			URL string `json:"url"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&uploaded); err != nil {
			t.Fatalf("decode upload response: %v", err)
		}
		if !a.player.sessionActive || !a.player.playing || a.player.loadErr != "" || a.activePlayerURL() != uploaded.URL {
			t.Fatalf("sync interface-bound upload = (active=%v, playing=%v, loadErr=%q, url=%q), want (true, true, \"\", %q)",
				a.player.sessionActive, a.player.playing, a.player.loadErr, a.activePlayerURL(), uploaded.URL)
		}
	})
}

type wildcardLinkLocalAcceptListener struct {
	net.Listener
	fakeIP      net.IP
	port        int
	rewriteNext *atomic.Bool
}

func (l *wildcardLinkLocalAcceptListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4zero, Port: l.port}
}

func (l *wildcardLinkLocalAcceptListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if l.rewriteNext != nil && l.rewriteNext.CompareAndSwap(true, false) {
		return &fakeLocalAddrConn{
			Conn:      conn,
			localAddr: &net.TCPAddr{IP: l.fakeIP, Port: l.port},
		}, nil
	}
	return conn, nil
}

// TestDLNASupersededAsyncCastDoesNotOpenAndClosesGuard verifies Codex Review #12
// Finding 3: if a Stop or newer SetAVTransportURI arrives AFTER async guard
// completion's initial mediaGen check releases dlnaPositionMu and BEFORE
// applyDLNAReceivedCast runs, the superseded cast must NOT open and its guard
// proxy must be closed immediately.
func TestDLNASupersededAsyncCastDoesNotOpenAndClosesGuard(t *testing.T) {
	t.Run("Stop arriving after guard completion check cancels superseded cast and closes guard", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		var openCount int
		var openMu sync.Mutex
		a.openPlayerFn = func() {
			openMu.Lock()
			openCount++
			openMu.Unlock()
		}

		a.dlnaRecvGen++
		myGen := a.dlnaRecvGen
		recv := &dlna.Receiver{FriendlyName: "Superseded Stop TV", DisableSSDP: true}
		recv.OnReceive = a.dlnaReceiverOnReceive(myGen)
		a.dlnaRecv = recv
		a.dlnaRecvRunning = true
		a.dlnaPositionMu.Lock()
		a.dlnaRecvActiveGen = myGen
		a.dlnaPositionMu.Unlock()

		addr, err := recv.Start(a.baseContext())
		if err != nil && addr == "" {
			t.Fatalf("recv.Start: %v", err)
		}
		avControlURL := "http://" + addr + "/AVTransport/control"
		rcControlURL := "http://" + addr + "/RenderingControl/control"
		client := dlna.NewClient(&http.Client{Timeout: 5 * time.Second})

		const castAURL = "http://192.168.1.60/superseded-stop.mp4"
		releaseCreate := make(chan struct{})
		var releaseOnce sync.Once
		unlockCreate := func() { releaseOnce.Do(func() { close(releaseCreate) }) }
		prevCreateHook := dlnaCastGuardCreateHook
		dlnaCastGuardCreateHook = func(target *app, rawURL string) {
			if target == a && rawURL == castAURL {
				<-releaseCreate
			}
		}
		t.Cleanup(func() {
			unlockCreate()
			dlnaCastGuardCreateHook = prevCreateHook
		})

		var capturedProxy atomic.Pointer[dlnaGuardProxy]
		var hookDone atomic.Bool
		var hookOnce sync.Once
		prevHook := dlnaCastGuardBeforeApplyHook
		dlnaCastGuardBeforeApplyHook = func(target *app, rawURL string, proxy *dlnaGuardProxy) {
			if target != a || rawURL != castAURL {
				return
			}
			hookOnce.Do(func() {
				capturedProxy.Store(proxy)
				// Inject Stop right between guard completion's check and applyDLNAReceivedCast.
				if stopErr := client.Stop(t.Context(), avControlURL); stopErr != nil {
					t.Errorf("Stop during before-apply window: %v", stopErr)
				}
				hookDone.Store(true)
			})
		}
		t.Cleanup(func() {
			dlnaCastGuardBeforeApplyHook = prevHook
		})

		if err := client.SetAVTransportURI(t.Context(), avControlURL, castAURL, "Cast A"); err != nil {
			t.Fatalf("SetAVTransportURI: %v", err)
		}
		if err := client.SetVolume(t.Context(), rcControlURL, 25); err != nil {
			t.Fatalf("SetVolume(25): %v", err)
		}
		if err := client.SetMute(t.Context(), rcControlURL, true); err != nil {
			t.Fatalf("SetMute(true): %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play: %v", err)
		}
		drain()
		unlockCreate()

		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			return hookDone.Load()
		}, "before-apply hook to run")
		drain()

		openMu.Lock()
		gotOpens := openCount
		openMu.Unlock()
		if gotOpens != 0 {
			t.Fatalf("superseded cast opened %d times, want 0", gotOpens)
		}
		var sessionActive bool
		var lastURL string
		a.dispatchFn(func() {
			sessionActive = a.player.sessionActive
			lastURL = a.dlnaLastReceivedURL
		})
		drain()
		if sessionActive || lastURL != "" {
			t.Fatalf("superseded cast mutated state: sessionActive=%v lastURL=%q, want false/empty", sessionActive, lastURL)
		}
		gotCapturedProxy := capturedProxy.Load()
		if gotCapturedProxy == nil {
			t.Fatal("expected guard proxy to be created before Stop")
		}
		if gotCapturedProxy.live() {
			t.Fatal("superseded cast guard proxy stayed live after Stop")
		}
		if v, ok := dlnaGuardProxies.Load(a); ok {
			if p, ok := v.(*dlnaGuardProxy); ok && p != nil && p.live() {
				t.Fatalf("live guard proxy leaked in dlnaGuardProxies: %q", p.localURL)
			}
		}
	})

	t.Run("newer SetAVTransportURI arriving after guard completion check prevents old cast from opening", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		type openRec struct {
			originURL string
			volume    float64
			muted     bool
		}
		var opensMu sync.Mutex
		var opens []openRec
		a.openPlayerFn = func() {
			opensMu.Lock()
			opens = append(opens, openRec{
				originURL: a.dlnaLastReceivedURL,
				volume:    a.player.volume,
				muted:     a.player.muted,
			})
			opensMu.Unlock()
		}

		a.dlnaRecvGen++
		myGen := a.dlnaRecvGen
		recv := &dlna.Receiver{FriendlyName: "Superseded Replace TV", DisableSSDP: true}
		recv.OnReceive = a.dlnaReceiverOnReceive(myGen)
		a.dlnaRecv = recv
		a.dlnaRecvRunning = true
		a.dlnaPositionMu.Lock()
		a.dlnaRecvActiveGen = myGen
		a.dlnaPositionMu.Unlock()

		addr, err := recv.Start(a.baseContext())
		if err != nil && addr == "" {
			t.Fatalf("recv.Start: %v", err)
		}
		avControlURL := "http://" + addr + "/AVTransport/control"
		rcControlURL := "http://" + addr + "/RenderingControl/control"
		client := dlna.NewClient(&http.Client{Timeout: 5 * time.Second})

		const castAURL = "http://192.168.1.61/old-cast-a.mp4"
		const castBURL = "http://192.168.1.62/new-cast-b.mp4"
		releaseCreate := make(chan struct{})
		var releaseOnce sync.Once
		unlockCreate := func() { releaseOnce.Do(func() { close(releaseCreate) }) }
		prevCreateHook := dlnaCastGuardCreateHook
		dlnaCastGuardCreateHook = func(target *app, rawURL string) {
			if target == a && rawURL == castAURL {
				<-releaseCreate
			}
		}
		t.Cleanup(func() {
			unlockCreate()
			dlnaCastGuardCreateHook = prevCreateHook
		})

		var proxyA atomic.Pointer[dlnaGuardProxy]
		var replaced sync.Once
		prevHook := dlnaCastGuardBeforeApplyHook
		dlnaCastGuardBeforeApplyHook = func(target *app, rawURL string, proxy *dlnaGuardProxy) {
			if target != a || rawURL != castAURL {
				return
			}
			replaced.Do(func() {
				proxyA.Store(proxy)
				if err := client.SetAVTransportURI(t.Context(), avControlURL, castBURL, "Cast B"); err != nil {
					t.Errorf("SetAVTransportURI(B): %v", err)
				}
				if err := client.SetVolume(t.Context(), rcControlURL, 80); err != nil {
					t.Errorf("SetVolume(80) for B: %v", err)
				}
				if err := client.SetMute(t.Context(), rcControlURL, false); err != nil {
					t.Errorf("SetMute(false) for B: %v", err)
				}
				if err := client.Play(t.Context(), avControlURL); err != nil {
					t.Errorf("Play(B): %v", err)
				}
			})
		}
		t.Cleanup(func() {
			dlnaCastGuardBeforeApplyHook = prevHook
		})

		if err := client.SetAVTransportURI(t.Context(), avControlURL, castAURL, "Cast A"); err != nil {
			t.Fatalf("SetAVTransportURI(A): %v", err)
		}
		if err := client.SetVolume(t.Context(), rcControlURL, 15); err != nil {
			t.Fatalf("SetVolume(15) for A: %v", err)
		}
		if err := client.SetMute(t.Context(), rcControlURL, true); err != nil {
			t.Fatalf("SetMute(true) for A: %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play(A): %v", err)
		}
		drain()
		unlockCreate()

		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			var done bool
			a.dispatchFn(func() {
				done = a.player.sessionActive && a.dlnaLastReceivedURL == castBURL
			})
			drain()
			return done
		}, "Cast B to open")

		opensMu.Lock()
		gotOpens := append([]openRec(nil), opens...)
		opensMu.Unlock()
		if len(gotOpens) != 1 {
			t.Fatalf("open count = %d, want 1 (only Cast B, never superseded Cast A): %+v", len(gotOpens), gotOpens)
		}
		if gotOpens[0].originURL != castBURL || gotOpens[0].muted || math.Abs(gotOpens[0].volume-0.80) > 1e-6 {
			t.Fatalf("opened cast = %+v, want Cast B (%q, vol=0.80, muted=false)", gotOpens[0], castBURL)
		}
		gotProxyA := proxyA.Load()
		if gotProxyA == nil {
			t.Fatal("expected proxyA to be captured")
		}
		if gotProxyA.live() {
			t.Fatal("superseded Cast A guard proxy stayed live after Cast B replaced it")
		}
		var ownsActiveGuard bool
		a.dispatchFn(func() {
			ownsActiveGuard = a.ownsDLNAGuardProxyURL(a.activePlayerURL())
		})
		drain()
		if !ownsActiveGuard {
			t.Fatal("Cast B did not keep a live guard proxy")
		}
	})

	t.Run("direct applyDLNAReceivedCast rejects superseded mediaGen and closes adopted guard", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		a.dlnaRecvRunning = true
		a.dlnaRecvGen = 11
		a.dlnaPositionMu.Lock()
		a.dlnaRecvActiveGen = 11
		a.dlnaActiveMediaGen = 2
		a.dlnaPositionMu.Unlock()

		const originURL = "http://192.168.1.63/direct-stale.mp4"
		proxiedURL, err := a.ensureDLNAGuardProxyURL(11, originURL)
		if err != nil {
			t.Fatalf("ensureDLNAGuardProxyURL: %v", err)
		}
		a.applyDLNAReceivedCast(11, dlna.ReceivedMedia{
			Action:            "Play",
			Title:             "Stale Direct",
			URL:               originURL,
			Volume:            10,
			Muted:             true,
			HasRenderingState: true,
			MediaGen:          1,
		}, originURL, proxiedURL, "Stale Direct", true)

		if a.player.sessionActive {
			t.Fatal("direct applyDLNAReceivedCast opened superseded mediaGen")
		}
		if a.ownsDLNAGuardProxyURL(proxiedURL) {
			t.Fatal("direct applyDLNAReceivedCast left superseded guard proxy live")
		}
	})

	t.Run("Stop arriving after pre-open lock release and before openPlayerChannel prevents open and closes guard", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		var openCount int
		var openMu sync.Mutex
		a.openPlayerFn = func() {
			openMu.Lock()
			openCount++
			openMu.Unlock()
		}

		a.dlnaRecvGen++
		myGen := a.dlnaRecvGen
		recv := &dlna.Receiver{FriendlyName: "Post-Lock Stop TV", DisableSSDP: true}
		recv.OnReceive = a.dlnaReceiverOnReceive(myGen)
		a.dlnaRecv = recv
		a.dlnaRecvRunning = true
		a.dlnaPositionMu.Lock()
		a.dlnaRecvActiveGen = myGen
		a.dlnaPositionMu.Unlock()

		addr, err := recv.Start(a.baseContext())
		if err != nil && addr == "" {
			t.Fatalf("recv.Start: %v", err)
		}
		avControlURL := "http://" + addr + "/AVTransport/control"
		rcControlURL := "http://" + addr + "/RenderingControl/control"
		client := dlna.NewClient(&http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		})

		const castAURL = "http://192.168.1.70/post-lock-stop.mp4"
		releaseCreate := make(chan struct{})
		var releaseOnce sync.Once
		unlockCreate := func() { releaseOnce.Do(func() { close(releaseCreate) }) }
		prevCreateHook := dlnaCastGuardCreateHook
		dlnaCastGuardCreateHook = func(target *app, rawURL string) {
			if target == a && rawURL == castAURL {
				<-releaseCreate
			}
		}
		t.Cleanup(func() {
			unlockCreate()
			dlnaCastGuardCreateHook = prevCreateHook
		})

		var capturedProxy atomic.Pointer[dlnaGuardProxy]
		var hookCalled atomic.Bool
		prevHook := dlnaCastGuardAfterValidateHook
		dlnaCastGuardAfterValidateHook = func(target *app, rawURL string, proxy *dlnaGuardProxy) {
			if target != a || rawURL != castAURL {
				return
			}
			capturedProxy.Store(proxy)
			if stopErr := client.Stop(t.Context(), avControlURL); stopErr != nil {
				t.Errorf("Stop during post-lock window: %v", stopErr)
			}
			hookCalled.Store(true)
		}
		t.Cleanup(func() {
			dlnaCastGuardAfterValidateHook = prevHook
		})

		if err := client.SetAVTransportURI(t.Context(), avControlURL, castAURL, "Cast A"); err != nil {
			t.Fatalf("SetAVTransportURI: %v", err)
		}
		if err := client.SetVolume(t.Context(), rcControlURL, 25); err != nil {
			t.Fatalf("SetVolume(25): %v", err)
		}
		if err := client.SetMute(t.Context(), rcControlURL, true); err != nil {
			t.Fatalf("SetMute(true): %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play: %v", err)
		}
		drain()
		unlockCreate()

		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			return hookCalled.Load()
		}, "after-validate hook to run")
		drain()

		openMu.Lock()
		gotOpens := openCount
		openMu.Unlock()
		if gotOpens != 0 {
			t.Fatalf("superseded cast opened %d times after post-lock Stop, want 0", gotOpens)
		}
		var sessionActive bool
		var lastURL string
		a.dispatchFn(func() {
			sessionActive = a.player.sessionActive
			lastURL = a.dlnaLastReceivedURL
		})
		drain()
		if sessionActive || lastURL != "" {
			t.Fatalf("superseded cast mutated state: sessionActive=%v lastURL=%q, want false/empty", sessionActive, lastURL)
		}
		gotCapturedProxy := capturedProxy.Load()
		if gotCapturedProxy == nil {
			t.Fatal("expected guard proxy to be created before Stop")
		}
		if gotCapturedProxy.live() {
			t.Fatal("superseded cast guard proxy stayed live after post-lock Stop")
		}
		if v, ok := dlnaGuardProxies.Load(a); ok {
			if p, ok := v.(*dlnaGuardProxy); ok && p != nil && p.live() {
				t.Fatalf("live guard proxy leaked in dlnaGuardProxies: %q", p.localURL)
			}
		}
	})

	t.Run("newer SetAVTransportURI arriving after pre-open lock release prevents old cast from opening", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		type openRec struct {
			originURL string
			volume    float64
			muted     bool
		}
		var opensMu sync.Mutex
		var opens []openRec
		a.openPlayerFn = func() {
			opensMu.Lock()
			opens = append(opens, openRec{
				originURL: a.dlnaLastReceivedURL,
				volume:    a.player.volume,
				muted:     a.player.muted,
			})
			opensMu.Unlock()
		}

		a.dlnaRecvGen++
		myGen := a.dlnaRecvGen
		recv := &dlna.Receiver{FriendlyName: "Post-Lock Replace TV", DisableSSDP: true}
		recv.OnReceive = a.dlnaReceiverOnReceive(myGen)
		a.dlnaRecv = recv
		a.dlnaRecvRunning = true
		a.dlnaPositionMu.Lock()
		a.dlnaRecvActiveGen = myGen
		a.dlnaPositionMu.Unlock()

		addr, err := recv.Start(a.baseContext())
		if err != nil && addr == "" {
			t.Fatalf("recv.Start: %v", err)
		}
		avControlURL := "http://" + addr + "/AVTransport/control"
		rcControlURL := "http://" + addr + "/RenderingControl/control"
		client := dlna.NewClient(&http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		})

		const castAURL = "http://192.168.1.71/post-lock-old.mp4"
		const castBURL = "http://192.168.1.72/post-lock-new.mp4"
		releaseCreate := make(chan struct{})
		var releaseOnce sync.Once
		unlockCreate := func() { releaseOnce.Do(func() { close(releaseCreate) }) }
		prevCreateHook := dlnaCastGuardCreateHook
		dlnaCastGuardCreateHook = func(target *app, rawURL string) {
			if target == a && rawURL == castAURL {
				<-releaseCreate
			}
		}
		t.Cleanup(func() {
			unlockCreate()
			dlnaCastGuardCreateHook = prevCreateHook
		})

		var proxyA atomic.Pointer[dlnaGuardProxy]
		var replaced sync.Once
		prevHook := dlnaCastGuardAfterValidateHook
		dlnaCastGuardAfterValidateHook = func(target *app, rawURL string, proxy *dlnaGuardProxy) {
			if target != a || rawURL != castAURL {
				return
			}
			replaced.Do(func() {
				proxyA.Store(proxy)
				if err := client.SetAVTransportURI(t.Context(), avControlURL, castBURL, "Cast B"); err != nil {
					t.Errorf("SetAVTransportURI(B): %v", err)
				}
				if err := client.SetVolume(t.Context(), rcControlURL, 75); err != nil {
					t.Errorf("SetVolume(75) for B: %v", err)
				}
				if err := client.SetMute(t.Context(), rcControlURL, false); err != nil {
					t.Errorf("SetMute(false) for B: %v", err)
				}
				if err := client.Play(t.Context(), avControlURL); err != nil {
					t.Errorf("Play(B): %v", err)
				}
			})
		}
		t.Cleanup(func() {
			dlnaCastGuardAfterValidateHook = prevHook
		})

		if err := client.SetAVTransportURI(t.Context(), avControlURL, castAURL, "Cast A"); err != nil {
			t.Fatalf("SetAVTransportURI(A): %v", err)
		}
		if err := client.SetVolume(t.Context(), rcControlURL, 15); err != nil {
			t.Fatalf("SetVolume(15) for A: %v", err)
		}
		if err := client.SetMute(t.Context(), rcControlURL, true); err != nil {
			t.Fatalf("SetMute(true) for A: %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play(A): %v", err)
		}
		drain()
		unlockCreate()

		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			var done bool
			a.dispatchFn(func() {
				done = a.player.sessionActive && a.dlnaLastReceivedURL == castBURL
			})
			drain()
			return done
		}, "Cast B to open after post-lock replacement")

		opensMu.Lock()
		gotOpens := append([]openRec(nil), opens...)
		opensMu.Unlock()
		if len(gotOpens) != 1 {
			t.Fatalf("open count = %d, want 1 (only Cast B, never Cast A): %+v", len(gotOpens), gotOpens)
		}
		if gotOpens[0].originURL != castBURL || gotOpens[0].muted || math.Abs(gotOpens[0].volume-0.75) > 1e-6 {
			t.Fatalf("opened cast = %+v, want Cast B (%q, vol=0.75, muted=false)", gotOpens[0], castBURL)
		}
		gotProxyA := proxyA.Load()
		if gotProxyA == nil {
			t.Fatal("expected proxyA to be captured")
		}
		if gotProxyA.live() {
			t.Fatal("superseded Cast A guard proxy stayed live after post-lock Cast B replacement")
		}
		if v, ok := dlnaGuardLastProxy.Load(a); !ok {
			t.Fatal("dlnaGuardLastProxy missing Cast B identity")
		} else if id, ok := v.(dlnaGuardProxyIdentity); !ok || id.originURL != castBURL {
			t.Fatalf("dlnaGuardLastProxy = %+v, want Cast B origin %q", id, castBURL)
		}
	})

	t.Run("concurrent SOAP Stop during openPlayerChannel serializes cleanly without deadlock and stops cast", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		a.dlnaRecvGen++
		myGen := a.dlnaRecvGen
		recv := &dlna.Receiver{FriendlyName: "Serialized Open TV", ListenAddr: "127.0.0.1:0", DisableSSDP: true}
		recv.OnReceive = a.dlnaReceiverOnReceive(myGen)
		a.dlnaRecv = recv
		a.dlnaRecvRunning = true
		a.dlnaPositionMu.Lock()
		a.dlnaRecvActiveGen = myGen
		a.dlnaPositionMu.Unlock()

		addr, err := recv.Start(a.baseContext())
		if err != nil && addr == "" {
			t.Fatalf("recv.Start: %v", err)
		}
		avControlURL := "http://" + addr + "/AVTransport/control"
		client := dlna.NewClient(&http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		})

		const castAURL = "http://192.168.1.73/during-open-serialized.mp4"
		var proxyA *dlnaGuardProxy
		releaseCreate := make(chan struct{})
		var releaseOnce sync.Once
		unlockCreate := func() { releaseOnce.Do(func() { close(releaseCreate) }) }
		prevCreateHook := dlnaCastGuardCreateHook
		dlnaCastGuardCreateHook = func(target *app, rawURL string) {
			if target == a && rawURL == castAURL {
				<-releaseCreate
			}
		}
		prevHook := dlnaCastGuardAfterValidateHook
		dlnaCastGuardAfterValidateHook = func(target *app, rawURL string, proxy *dlnaGuardProxy) {
			if target == a && rawURL == castAURL && proxy != nil {
				proxyA = proxy
			}
		}
		t.Cleanup(func() {
			unlockCreate()
			dlnaCastGuardCreateHook = prevCreateHook
			dlnaCastGuardAfterValidateHook = prevHook
		})

		stopDone := make(chan error, 1)
		stopStarted := make(chan struct{})
		var startedOnce sync.Once
		a.openPlayerFn = func() {
			startedOnce.Do(func() {
				go func() {
					close(stopStarted)
					stopDone <- client.Stop(t.Context(), avControlURL)
				}()
				<-stopStarted
				// Hold openPlayerChannel briefly while the concurrent SOAP Stop
				// hits the receiver; dlnaCastOpenMu must serialize them without
				// allowing Stop to advance dlnaActiveMediaGen before open returns.
				time.Sleep(20 * time.Millisecond)
			})
		}

		if err := client.SetAVTransportURI(t.Context(), avControlURL, castAURL, "Cast A"); err != nil {
			t.Fatalf("SetAVTransportURI(A): %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play(A): %v", err)
		}
		drain()
		unlockCreate()

		var stopErr error
		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			select {
			case stopErr = <-stopDone:
				return true
			default:
				return false
			}
		}, "concurrent Stop during openPlayerChannel to finish")
		if stopErr != nil {
			t.Fatalf("concurrent Stop failed: %v", stopErr)
		}
		drain()

		var sessionActive bool
		var lastURL string
		var hasChannel bool
		a.dispatchFn(func() {
			sessionActive = a.player.sessionActive
			lastURL = a.dlnaLastReceivedURL
			hasChannel = a.player.channel != nil
		})
		drain()
		if sessionActive || hasChannel || lastURL != "" {
			t.Fatalf("cast remained open after serialized Stop: sessionActive=%v hasChannel=%v lastURL=%q",
				sessionActive, hasChannel, lastURL)
		}
		if proxyA == nil {
			t.Fatal("expected proxyA to be captured")
		}
		if proxyA.live() {
			t.Fatal("cast guard proxy stayed live after serialized Stop")
		}
		if v, ok := dlnaGuardProxies.Load(a); ok {
			if p, ok := v.(*dlnaGuardProxy); ok && p != nil && p.live() {
				t.Fatalf("live guard proxy leaked in dlnaGuardProxies: %q", p.localURL)
			}
		}
	})

	t.Run("superseded cast never overwrites newer proxy or dlnaGuardLastProxy identity", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		a.dlnaRecvRunning = true
		a.dlnaRecvGen = 19
		a.dlnaPositionMu.Lock()
		a.dlnaRecvActiveGen = 19
		a.dlnaActiveMediaGen = 2
		a.dlnaPositionMu.Unlock()

		// Seed an older identity first, then install Cast B's live guard proxy
		// (mediaGen=2) as the current active proxy and identity.
		dlnaGuardLastProxy.Store(a, dlnaGuardProxyIdentity{
			localURL:  "http://127.0.0.1:1/p/old.mp4",
			originURL: "http://192.168.1.10/old.mp4",
		})
		const castBURL = "http://192.168.1.74/newer-b.mp4"
		proxyBURL, err := a.ensureDLNAGuardProxyURL(19, castBURL)
		if err != nil {
			t.Fatalf("ensureDLNAGuardProxyURL(B): %v", err)
		}

		// Create a stale pending proxy for superseded Cast A (mediaGen=1).
		const castAURL = "http://192.168.1.75/stale-a.mp4"
		proxyA, err := a.createDLNAGuardProxy(castAURL)
		if err != nil {
			t.Fatalf("createDLNAGuardProxy(A): %v", err)
		}
		opened := a.applyDLNAReceivedCastWithProxy(19, dlna.ReceivedMedia{
			Action:            "Play",
			Title:             "Stale A",
			URL:               castAURL,
			Volume:            20,
			Muted:             true,
			HasRenderingState: true,
			MediaGen:          1,
		}, castAURL, "", proxyA, "Stale A", true, false, 0)

		if opened {
			t.Fatal("stale Cast A unexpectedly opened")
		}
		if proxyA.live() {
			t.Fatal("stale Cast A pending proxy was not closed")
		}
		if !a.ownsDLNAGuardProxyURL(proxyBURL) {
			t.Fatal("newer Cast B live proxy was clobbered by stale Cast A")
		}
		v, ok := dlnaGuardLastProxy.Load(a)
		if !ok {
			t.Fatal("dlnaGuardLastProxy was deleted by stale Cast A")
		}
		gotID, _ := v.(dlnaGuardProxyIdentity)
		if gotID.localURL != proxyBURL || gotID.originURL != castBURL {
			t.Fatalf("dlnaGuardLastProxy = %+v, want Cast B (%q, %q)", gotID, proxyBURL, castBURL)
		}
	})
}

// TestDLNASupersededByNewerLocalPlayback verifies Round-7 Bug 1 (P2):
// when an earlier DLNA cast has an in-flight async guard setup and the user
// starts newer local/non-DLNA playback (or closes the player) before that
// async guard finishes, the stale cast must NOT replace the newer local
// playback, must close its guard proxy, must report STOPPED to the receiver,
// and must still allow subsequent newer DLNA casts to play cleanly.
func TestDLNASupersededByNewerLocalPlayback(t *testing.T) {
	t.Run("newer local channel opened while async guard is in flight is not replaced and subsequent cast still works", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		a.dlnaRecv = &dlna.Receiver{
			FriendlyName: "Local Supersede TV",
			ListenAddr:   "127.0.0.1:0",
			DisableSSDP:  true,
		}
		a.startDLNAReceiver()
		if !a.dlnaRecvRunning || a.dlnaRecvAddr == "" {
			t.Fatalf("startDLNAReceiver failed: err=%q", a.dlnaRecvErr)
		}
		avControlURL := "http://" + a.dlnaRecvAddr + "/AVTransport/control"
		client := dlna.NewClient(&http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		})

		const (
			castAURL  = "http://192.168.1.80/stale-cast-a.mp4"
			castBURL  = "http://192.168.1.81/newer-cast-b.mp4"
			local1URL = "http://example.test/local-channel-1.m3u8"
			local2URL = "http://example.test/local-channel-2.m3u8"
		)

		guardEntered := make(chan struct{})
		releaseGuard := make(chan struct{})
		var enterOnce, releaseOnce sync.Once
		unlockGuard := func() { releaseOnce.Do(func() { close(releaseGuard) }) }
		prevCreateHook := dlnaCastGuardCreateHook
		dlnaCastGuardCreateHook = func(target *app, rawURL string) {
			if target == a && rawURL == castAURL {
				enterOnce.Do(func() { close(guardEntered) })
				<-releaseGuard
			}
		}
		var proxyA atomic.Pointer[dlnaGuardProxy]
		prevCreateFunc := dlnaCastGuardCreateFunc
		dlnaCastGuardCreateFunc = func(target *app, rawURL string) (*dlnaGuardProxy, error) {
			p, err := target.createDLNAGuardProxy(rawURL)
			if target == a && rawURL == castAURL {
				proxyA.Store(p)
			}
			return p, err
		}
		t.Cleanup(func() {
			unlockGuard()
			dlnaCastGuardCreateHook = prevCreateHook
			dlnaCastGuardCreateFunc = prevCreateFunc
		})

		// Start earlier DLNA Cast A; async guard blocks in create hook.
		if err := client.SetAVTransportURI(t.Context(), avControlURL, castAURL, "Stale Cast A"); err != nil {
			t.Fatalf("SetAVTransportURI(A): %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play(A): %v", err)
		}
		drain()

		select {
		case <-guardEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Cast A async guard worker to start")
		}

		// User opens newer local playback (twice, to prove repeated local opens
		// never desync Receiver.mediaSequence and block future casts).
		for _, locURL := range []string{local1URL, local2URL} {
			ch := model.Channel{
				model.KeyName:               "Local Channel",
				model.KeyURL:                locURL,
				model.KeyForceBuiltinPlayer: "1",
			}
			ch.EnsureKey()
			a.dispatchFn(func() {
				a.openPlayerChannel("", ch, []model.Channel{ch}, nil, 0, true, nil)
			})
			drain()
		}

		// Receiver should already have been notified that superseded Cast A is STOPPED.
		trInfo, err := client.GetTransportInfo(t.Context(), avControlURL)
		if err != nil {
			t.Fatalf("GetTransportInfo after local supersede: %v", err)
		}
		if trInfo.CurrentTransportState != "STOPPED" {
			t.Fatalf("transport after local supersede = %q, want STOPPED", trInfo.CurrentTransportState)
		}

		// Now let stale Cast A's async guard finish and dispatch back to the UI thread.
		unlockGuard()
		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			p := proxyA.Load()
			return p != nil && !p.live()
		}, "stale Cast A guard proxy to be created and closed")
		drain()

		var gotURL string
		var isDLNA bool
		var sessionActive bool
		a.dispatchFn(func() {
			if a.player.channel != nil {
				gotURL = a.player.channel.URL()
			}
			isDLNA = a.player.isDLNAReceived
			sessionActive = a.player.sessionActive
		})
		drain()
		if !sessionActive || isDLNA || gotURL != local2URL {
			t.Fatalf("stale Cast A replaced local playback: sessionActive=%v isDLNA=%v url=%q, want local2=%q",
				sessionActive, isDLNA, gotURL, local2URL)
		}

		// Verify a genuinely newer DLNA Cast B arriving AFTER the local channels still works.
		if err := client.SetAVTransportURI(t.Context(), avControlURL, castBURL, "Newer Cast B"); err != nil {
			t.Fatalf("SetAVTransportURI(B): %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play(B): %v", err)
		}
		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			var ok bool
			a.dispatchFn(func() {
				ok = a.player.sessionActive && a.player.isDLNAReceived && a.dlnaLastReceivedURL == castBURL
			})
			drain()
			return ok
		}, "subsequent newer Cast B to open cleanly")
	})

	t.Run("local playback opened right before applyDLNAReceivedCastWithProxy rejects stale cast", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		a.dlnaRecv = &dlna.Receiver{
			FriendlyName: "BeforeApply Local Supersede TV",
			ListenAddr:   "127.0.0.1:0",
			DisableSSDP:  true,
		}
		a.startDLNAReceiver()
		if !a.dlnaRecvRunning || a.dlnaRecvAddr == "" {
			t.Fatalf("startDLNAReceiver failed: err=%q", a.dlnaRecvErr)
		}
		avControlURL := "http://" + a.dlnaRecvAddr + "/AVTransport/control"
		client := dlna.NewClient(&http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		})

		const (
			castAURL = "http://192.168.1.82/before-apply-stale.mp4"
			localURL = "http://example.test/local-wins.m3u8"
		)
		releaseCreate := make(chan struct{})
		var releaseOnce sync.Once
		unlockCreate := func() { releaseOnce.Do(func() { close(releaseCreate) }) }
		prevCreateHook := dlnaCastGuardCreateHook
		dlnaCastGuardCreateHook = func(target *app, rawURL string) {
			if target == a && rawURL == castAURL {
				<-releaseCreate
			}
		}
		t.Cleanup(func() {
			unlockCreate()
			dlnaCastGuardCreateHook = prevCreateHook
		})

		var capturedProxy atomic.Pointer[dlnaGuardProxy]
		var hookCalled atomic.Bool
		prevHook := dlnaCastGuardAfterValidateHook
		dlnaCastGuardAfterValidateHook = func(target *app, rawURL string, proxy *dlnaGuardProxy) {
			if target != a || rawURL != castAURL {
				return
			}
			capturedProxy.Store(proxy)
			localCh := model.Channel{
				model.KeyName:               "Local Wins",
				model.KeyURL:                localURL,
				model.KeyForceBuiltinPlayer: "1",
			}
			localCh.EnsureKey()
			a.openPlayerChannel("", localCh, []model.Channel{localCh}, nil, 0, true, nil)
			hookCalled.Store(true)
		}
		t.Cleanup(func() {
			dlnaCastGuardAfterValidateHook = prevHook
		})

		if err := client.SetAVTransportURI(t.Context(), avControlURL, castAURL, "Stale A"); err != nil {
			t.Fatalf("SetAVTransportURI(A): %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play(A): %v", err)
		}
		drain()
		unlockCreate()
		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			return hookCalled.Load()
		}, "after-validate hook to run")
		drain()

		gotCapturedProxy := capturedProxy.Load()
		if gotCapturedProxy == nil || gotCapturedProxy.live() {
			t.Fatalf("expected superseded guard proxy to be closed, proxy=%v", gotCapturedProxy)
		}
		var gotURL string
		var isDLNA bool
		a.dispatchFn(func() {
			if a.player.channel != nil {
				gotURL = a.player.channel.URL()
			}
			isDLNA = a.player.isDLNAReceived
		})
		drain()
		if isDLNA || gotURL != localURL {
			t.Fatalf("player state = (isDLNA=%v, url=%q), want local %q", isDLNA, gotURL, localURL)
		}
	})

	t.Run("closing player session while async guard is in flight prevents stale cast from reopening player", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		a.dlnaRecv = &dlna.Receiver{
			FriendlyName: "Close Supersede TV",
			ListenAddr:   "127.0.0.1:0",
			DisableSSDP:  true,
		}
		a.startDLNAReceiver()
		if !a.dlnaRecvRunning || a.dlnaRecvAddr == "" {
			t.Fatalf("startDLNAReceiver failed: err=%q", a.dlnaRecvErr)
		}
		avControlURL := "http://" + a.dlnaRecvAddr + "/AVTransport/control"
		client := dlna.NewClient(&http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		})

		const castAURL = "http://192.168.1.83/closed-cast.mp4"
		guardEntered := make(chan struct{})
		releaseGuard := make(chan struct{})
		var enterOnce, releaseOnce sync.Once
		unlockGuard := func() { releaseOnce.Do(func() { close(releaseGuard) }) }
		prevCreateHook := dlnaCastGuardCreateHook
		dlnaCastGuardCreateHook = func(target *app, rawURL string) {
			if target == a && rawURL == castAURL {
				enterOnce.Do(func() { close(guardEntered) })
				<-releaseGuard
			}
		}
		var proxyA atomic.Pointer[dlnaGuardProxy]
		prevCreateFunc := dlnaCastGuardCreateFunc
		dlnaCastGuardCreateFunc = func(target *app, rawURL string) (*dlnaGuardProxy, error) {
			p, err := target.createDLNAGuardProxy(rawURL)
			if target == a && rawURL == castAURL {
				proxyA.Store(p)
			}
			return p, err
		}
		t.Cleanup(func() {
			unlockGuard()
			dlnaCastGuardCreateHook = prevCreateHook
			dlnaCastGuardCreateFunc = prevCreateFunc
		})

		if err := client.SetAVTransportURI(t.Context(), avControlURL, castAURL, "Closed Cast"); err != nil {
			t.Fatalf("SetAVTransportURI: %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play: %v", err)
		}
		drain()

		select {
		case <-guardEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for guard worker")
		}

		a.dispatchFn(func() {
			a.closePlayerSession()
		})
		drain()

		unlockGuard()
		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			p := proxyA.Load()
			return p != nil && !p.live()
		}, "closed-session guard proxy to stop")
		drain()

		var sessionActive bool
		a.dispatchFn(func() {
			sessionActive = a.player.sessionActive
		})
		drain()
		if sessionActive {
			t.Fatal("stale DLNA cast reopened player after closePlayerSession")
		}
	})
}

// TestDLNAUploadResetsPreviousClipPositionAndDuration verifies Round-9 Bug 2 (P2):
// uploading a new local clip must immediately reset the receiver and app cached
// position/duration to zero and reject late position reports from the outgoing
// clip so GetPositionInfo and GetMediaInfo never report the previous clip's
// timing for the new upload.
func TestDLNAUploadResetsPreviousClipPositionAndDuration(t *testing.T) {
	a := newApp()
	a.disableVideoOpen = true
	t.Cleanup(func() {
		a.stopDLNAGuardProxy()
		a.stopDLNAReceiver()
		a.shutdown()
	})
	drain := newFIFOTestDispatcher(t, a)

	a.dlnaRecv = &dlna.Receiver{
		FriendlyName: "Upload Position Reset App TV",
		ListenAddr:   "127.0.0.1:0",
		DisableSSDP:  true,
	}
	a.startDLNAReceiver()
	if !a.dlnaRecvRunning || a.dlnaRecvAddr == "" {
		t.Fatalf("startDLNAReceiver failed: err=%q", a.dlnaRecvErr)
	}

	httpClient := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	client := dlna.NewClient(httpClient)
	avControlURL := "http://" + a.dlnaRecvAddr + "/AVTransport/control"

	postUpload := func(title, body string) {
		t.Helper()
		resp, err := httpClient.Post(
			"http://"+a.dlnaRecvAddr+"/media/upload?ext=.mp4&title="+url.QueryEscape(title),
			"application/octet-stream",
			strings.NewReader(body),
		)
		if err != nil {
			t.Fatalf("POST /media/upload(%s): %v", title, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("upload(%s) status=%d: %s", title, resp.StatusCode, raw)
		}
	}

	// Upload Clip 1, open it on UI thread, and report playback progress 45s / 5m.
	postUpload("ClipOne", "clip-one-bytes")
	drain()

	var clip1Gen uint64
	a.dispatchFn(func() {
		clip1Gen = a.player.dlnaMediaGen
		a.reportDLNAReceivedPosition(45*time.Second, 5*time.Minute)
	})
	drain()
	if clip1Gen == 0 {
		t.Fatal("Clip 1 did not open with a non-zero dlnaMediaGen")
	}

	pos1, err := client.GetPositionInfo(t.Context(), avControlURL)
	if err != nil {
		t.Fatalf("GetPositionInfo(clip1): %v", err)
	}
	if pos1.RelTime != 45*time.Second || pos1.TrackDuration != 5*time.Minute {
		t.Fatalf("Clip 1 position = %+v, want 45s / 5m", pos1)
	}
	media1, err := client.GetMediaInfo(t.Context(), avControlURL)
	if err != nil {
		t.Fatalf("GetMediaInfo(clip1): %v", err)
	}
	if media1.MediaDuration != 5*time.Minute {
		t.Fatalf("Clip 1 MediaDuration = %v, want 5m", media1.MediaDuration)
	}

	// Pause the UI dispatcher before uploading Clip 2 so we deterministically
	// observe the window AFTER Receiver published Clip 2 and BEFORE the UI thread
	// opens Clip 2 (while a.player.dlnaMediaGen still points to Clip 1).
	uiPaused := make(chan struct{})
	releaseUI := make(chan struct{})
	tickDone := make(chan struct{})
	var releaseOnce sync.Once
	unlockUI := func() { releaseOnce.Do(func() { close(releaseUI) }) }
	t.Cleanup(unlockUI)
	a.dispatchFn(func() {
		close(uiPaused)
		<-releaseUI
		// Simulate an outgoing Clip 1 progress tick arriving on the UI thread
		// right before Clip 2's queued open runs: a.player.dlnaMediaGen is still
		// clip1Gen while a.dlnaActiveMediaGen is already clip2's gen.
		a.reportDLNAReceivedPosition(46*time.Second, 5*time.Minute)
		close(tickDone)
	})
	select {
	case <-uiPaused:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for UI dispatcher to pause")
	}

	postUpload("ClipTwo", "clip-two-bytes")

	// Immediate GetPositionInfo and GetMediaInfo must report 0/0, NEVER Clip 1's 45s/5m.
	pos2BeforeOpen, err := client.GetPositionInfo(t.Context(), avControlURL)
	if err != nil {
		t.Fatalf("GetPositionInfo(clip2 before open): %v", err)
	}
	if pos2BeforeOpen.RelTime != 0 || pos2BeforeOpen.TrackDuration != 0 {
		t.Fatalf("Clip 2 leaked Clip 1 timing before open: %+v, want 0/0", pos2BeforeOpen)
	}
	media2BeforeOpen, err := client.GetMediaInfo(t.Context(), avControlURL)
	if err != nil {
		t.Fatalf("GetMediaInfo(clip2 before open): %v", err)
	}
	if media2BeforeOpen.MediaDuration != 0 {
		t.Fatalf("Clip 2 GetMediaInfo leaked Clip 1 duration: %v, want 0", media2BeforeOpen.MediaDuration)
	}

	// Release UI thread so Clip 1's late progress tick runs (must be ignored)
	// and then Clip 2's open runs cleanly.
	unlockUI()
	select {
	case <-tickDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for outgoing Clip 1 tick to run")
	}
	drain()

	// Even after Clip 1's late tick and Clip 2 opening (before Clip 2 reports its
	// own progress), GetPositionInfo and GetMediaInfo must STILL be 0/0.
	pos2AfterOpen, err := client.GetPositionInfo(t.Context(), avControlURL)
	if err != nil {
		t.Fatalf("GetPositionInfo(clip2 after open): %v", err)
	}
	if pos2AfterOpen.RelTime != 0 || pos2AfterOpen.TrackDuration != 0 {
		t.Fatalf("Clip 2 leaked late Clip 1 tick after open: %+v, want 0/0", pos2AfterOpen)
	}

	var clip2Gen uint64
	a.dispatchFn(func() {
		clip2Gen = a.player.dlnaMediaGen
		a.reportDLNAReceivedPosition(10*time.Second, 2*time.Minute)
	})
	drain()
	if clip2Gen <= clip1Gen {
		t.Fatalf("Clip 2 dlnaMediaGen=%d <= Clip 1 dlnaMediaGen=%d", clip2Gen, clip1Gen)
	}

	pos2Live, err := client.GetPositionInfo(t.Context(), avControlURL)
	if err != nil {
		t.Fatalf("GetPositionInfo(clip2 live): %v", err)
	}
	if pos2Live.RelTime != 10*time.Second || pos2Live.TrackDuration != 2*time.Minute {
		t.Fatalf("Clip 2 live position = %+v, want 10s / 2m", pos2Live)
	}
}

// TestDLNAGuardFailureReportsStoppedTransportState verifies Round-10 Bug 3 (P2):
// when async guard setup fails (or a cast destination is rejected) after
// SetAVTransportURI + Play transitioned the receiver to PLAYING, the receiver
// must transition back to STOPPED for that mediaGen — without stopping any
// newer succeeding cast.
func TestDLNAGuardFailureReportsStoppedTransportState(t *testing.T) {
	t.Run("async guard failure after Play resets transport state to STOPPED", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		a.dlnaRecv = &dlna.Receiver{
			FriendlyName: "Guard Failure TV",
			ListenAddr:   "127.0.0.1:0",
			DisableSSDP:  true,
		}
		a.startDLNAReceiver()
		if !a.dlnaRecvRunning || a.dlnaRecvAddr == "" {
			t.Fatalf("startDLNAReceiver failed: err=%q", a.dlnaRecvErr)
		}
		avControlURL := "http://" + a.dlnaRecvAddr + "/AVTransport/control"
		client := dlna.NewClient(&http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		})

		const failingURL = "http://192.168.1.90/guard-fail.mp4"
		guardStarted := make(chan struct{})
		releaseFail := make(chan struct{})
		var startOnce, releaseOnce sync.Once
		unlockFail := func() { releaseOnce.Do(func() { close(releaseFail) }) }

		prevCreateFunc := dlnaCastGuardCreateFunc
		dlnaCastGuardCreateFunc = func(target *app, rawURL string) (*dlnaGuardProxy, error) {
			if target == a && rawURL == failingURL {
				startOnce.Do(func() { close(guardStarted) })
				<-releaseFail
				return nil, errDLNAGuardBlocked
			}
			return target.createDLNAGuardProxy(rawURL)
		}
		t.Cleanup(func() {
			unlockFail()
			dlnaCastGuardCreateFunc = prevCreateFunc
		})

		if err := client.SetAVTransportURI(t.Context(), avControlURL, failingURL, "Failing Cast"); err != nil {
			t.Fatalf("SetAVTransportURI: %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play: %v", err)
		}
		drain()

		select {
		case <-guardStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for async guard worker")
		}

		// While guard is still running, Receiver has transitioned to PLAYING.
		trBefore, err := client.GetTransportInfo(t.Context(), avControlURL)
		if err != nil {
			t.Fatalf("GetTransportInfo(before fail): %v", err)
		}
		if trBefore.CurrentTransportState != "PLAYING" {
			t.Fatalf("transport before failure = %q, want PLAYING", trBefore.CurrentTransportState)
		}

		// Release async guard failure and drain UI thread.
		unlockFail()
		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			tr, trErr := client.GetTransportInfo(t.Context(), avControlURL)
			return trErr == nil && tr.CurrentTransportState == "STOPPED"
		}, "receiver transport state to become STOPPED after async guard failure")

		var sessionActive bool
		a.dispatchFn(func() {
			sessionActive = a.player.sessionActive
		})
		drain()
		if sessionActive {
			t.Fatal("player unexpectedly opened after async guard failure")
		}
	})

	t.Run("blocked destination rejection after Play reports STOPPED", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		a.dlnaRecv = &dlna.Receiver{
			FriendlyName: "Blocked Target TV",
			ListenAddr:   "127.0.0.1:0",
			DisableSSDP:  true,
		}
		a.startDLNAReceiver()
		if !a.dlnaRecvRunning || a.dlnaRecvAddr == "" {
			t.Fatalf("startDLNAReceiver failed: err=%q", a.dlnaRecvErr)
		}
		avControlURL := "http://" + a.dlnaRecvAddr + "/AVTransport/control"
		client := dlna.NewClient(&http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		})

		for _, blockedURL := range []string{
			"http://169.254.169.254/latest/meta-data/",
			"rtsp://example.test/blocked-hostname-stream",
		} {
			if err := client.SetAVTransportURI(t.Context(), avControlURL, blockedURL, "Blocked"); err != nil {
				t.Fatalf("SetAVTransportURI(%q): %v", blockedURL, err)
			}
			if err := client.Play(t.Context(), avControlURL); err != nil {
				t.Fatalf("Play(%q): %v", blockedURL, err)
			}
			drain()

			tr, err := client.GetTransportInfo(t.Context(), avControlURL)
			if err != nil {
				t.Fatalf("GetTransportInfo(%q): %v", blockedURL, err)
			}
			if tr.CurrentTransportState != "STOPPED" {
				t.Fatalf("transport for rejected %q = %q, want STOPPED", blockedURL, tr.CurrentTransportState)
			}
		}
	})

	t.Run("stale failing async guard never stops a newer succeeding cast", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		a.dlnaRecv = &dlna.Receiver{
			FriendlyName: "Stale Failure Isolation TV",
			ListenAddr:   "127.0.0.1:0",
			DisableSSDP:  true,
		}
		a.startDLNAReceiver()
		if !a.dlnaRecvRunning || a.dlnaRecvAddr == "" {
			t.Fatalf("startDLNAReceiver failed: err=%q", a.dlnaRecvErr)
		}
		avControlURL := "http://" + a.dlnaRecvAddr + "/AVTransport/control"
		client := dlna.NewClient(&http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		})

		const (
			staleFailURL = "http://192.168.1.91/stale-fail.mp4"
			goodCastURL  = "http://192.168.1.92/good-cast.mp4"
		)
		staleStarted := make(chan struct{})
		releaseStale := make(chan struct{})
		staleDone := make(chan struct{})
		var startOnce, releaseOnce sync.Once
		unlockStale := func() { releaseOnce.Do(func() { close(releaseStale) }) }

		prevCreateFunc := dlnaCastGuardCreateFunc
		dlnaCastGuardCreateFunc = func(target *app, rawURL string) (*dlnaGuardProxy, error) {
			if target == a && rawURL == staleFailURL {
				startOnce.Do(func() { close(staleStarted) })
				<-releaseStale
				defer close(staleDone)
				return nil, errDLNAGuardBlocked
			}
			return target.createDLNAGuardProxy(rawURL)
		}
		t.Cleanup(func() {
			unlockStale()
			dlnaCastGuardCreateFunc = prevCreateFunc
		})

		// Start Cast A (will fail once released).
		if err := client.SetAVTransportURI(t.Context(), avControlURL, staleFailURL, "Stale Fail"); err != nil {
			t.Fatalf("SetAVTransportURI(stale): %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play(stale): %v", err)
		}
		drain()

		select {
		case <-staleStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for stale async guard worker")
		}

		// Start newer Cast B which succeeds.
		if err := client.SetAVTransportURI(t.Context(), avControlURL, goodCastURL, "Good Cast"); err != nil {
			t.Fatalf("SetAVTransportURI(good): %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play(good): %v", err)
		}
		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			var ok bool
			a.dispatchFn(func() {
				ok = a.player.sessionActive && a.dlnaLastReceivedURL == goodCastURL
			})
			drain()
			return ok
		}, "newer Cast B to open")

		// Release stale Cast A's failure and wait for its UI callback to delete its job entry.
		unlockStale()
		<-staleDone
		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			hasStaleJob := false
			dlnaCastGuardJobs.Range(func(k, _ any) bool {
				if key, ok := k.(dlnaCastGuardJobKey); ok && key.app == a {
					hasStaleJob = true
					return false
				}
				return true
			})
			return !hasStaleJob
		}, "stale async guard failure callback to complete on UI thread")
		drain()

		tr, err := client.GetTransportInfo(t.Context(), avControlURL)
		if err != nil {
			t.Fatalf("GetTransportInfo after stale failure: %v", err)
		}
		if tr.CurrentTransportState != "PLAYING" {
			t.Fatalf("stale guard failure clobbered newer cast transport state: got %q, want PLAYING", tr.CurrentTransportState)
		}
		var activeURL string
		a.dispatchFn(func() {
			activeURL = a.dlnaLastReceivedURL
		})
		drain()
		if activeURL != goodCastURL {
			t.Fatalf("dlnaLastReceivedURL = %q, want %q", activeURL, goodCastURL)
		}
	})
}

// TestDLNADelayedStoppedWritebackDoesNotOverwriteNewerPlayForSameMediaGen
// verifies that a delayed STOPPED writeback from either supersedePendingDLNACast
// or failDLNAReceivedCast cannot overwrite a newer SOAP Play for the SAME
// mediaGen (because the receiver tracks monotonic CommandSeq alongside MediaGen).
func TestDLNADelayedStoppedWritebackDoesNotOverwriteNewerPlayForSameMediaGen(t *testing.T) {
	t.Run("supersedePendingDLNACast racing newer Play for same mediaGen", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		a.dlnaRecv = &dlna.Receiver{
			FriendlyName: "Supersede CmdSeq TV",
			ListenAddr:   "127.0.0.1:0",
			DisableSSDP:  true,
		}
		a.startDLNAReceiver()
		if !a.dlnaRecvRunning || a.dlnaRecvAddr == "" {
			t.Fatalf("startDLNAReceiver failed: err=%q", a.dlnaRecvErr)
		}
		avControlURL := "http://" + a.dlnaRecvAddr + "/AVTransport/control"
		client := dlna.NewClient(&http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		})

		const castURL = "http://192.168.1.93/supersede-race.mp4"
		if err := client.SetAVTransportURI(t.Context(), avControlURL, castURL, "Supersede Race"); err != nil {
			t.Fatalf("SetAVTransportURI: %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play #1: %v", err)
		}
		drain()

		var injected sync.Once
		var injectErr error
		prevHook := dlnaBeforeTransportStateWritebackHook
		dlnaBeforeTransportStateWritebackHook = func(target *app, mediaGen, cmdSeq uint64, state string) {
			if target == a && state == "STOPPED" {
				injected.Do(func() {
					// Inject a fresh SOAP Play for the SAME mediaGen right after
					// supersedePendingDLNACast released app locks and before it
					// sends STOPPED to the receiver.
					injectErr = client.Play(t.Context(), avControlURL)
				})
			}
		}
		t.Cleanup(func() {
			dlnaBeforeTransportStateWritebackHook = prevHook
		})

		a.dispatchFn(func() {
			a.supersedePendingDLNACast()
		})
		drain()

		if injectErr != nil {
			t.Fatalf("injected Play #2 failed: %v", injectErr)
		}
		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			var ok bool
			a.dispatchFn(func() {
				ok = a.player.sessionActive && a.player.isDLNAReceived && a.dlnaLastReceivedURL == castURL
			})
			drain()
			return ok
		}, "injected Play #2 to finish opening")
		tr, err := client.GetTransportInfo(t.Context(), avControlURL)
		if err != nil {
			t.Fatalf("GetTransportInfo: %v", err)
		}
		if tr.CurrentTransportState != "PLAYING" {
			t.Fatalf("delayed supersede STOPPED overwrote newer Play: got %q, want PLAYING", tr.CurrentTransportState)
		}
	})

	t.Run("failDLNAReceivedCast racing newer Play for same mediaGen", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		a.dlnaRecv = &dlna.Receiver{
			FriendlyName: "Fail CmdSeq TV",
			ListenAddr:   "127.0.0.1:0",
			DisableSSDP:  true,
		}
		a.startDLNAReceiver()
		if !a.dlnaRecvRunning || a.dlnaRecvAddr == "" {
			t.Fatalf("startDLNAReceiver failed: err=%q", a.dlnaRecvErr)
		}
		avControlURL := "http://" + a.dlnaRecvAddr + "/AVTransport/control"
		client := dlna.NewClient(&http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		})

		const castURL = "http://192.168.1.94/fail-race.mp4"
		failStarted := make(chan struct{})
		releaseFail := make(chan struct{})
		var startOnce, releaseOnce sync.Once
		unlockFail := func() { releaseOnce.Do(func() { close(releaseFail) }) }

		var attempt atomic.Int32
		prevCreateFunc := dlnaCastGuardCreateFunc
		dlnaCastGuardCreateFunc = func(target *app, rawURL string) (*dlnaGuardProxy, error) {
			if target == a && rawURL == castURL {
				if attempt.Add(1) == 1 {
					startOnce.Do(func() { close(failStarted) })
					<-releaseFail
					return nil, errDLNAGuardBlocked
				}
			}
			return target.createDLNAGuardProxy(rawURL)
		}
		t.Cleanup(func() {
			unlockFail()
			dlnaCastGuardCreateFunc = prevCreateFunc
		})

		var hookRan atomic.Bool
		var injectErr error
		var injectOnce sync.Once
		prevHook := dlnaBeforeTransportStateWritebackHook
		dlnaBeforeTransportStateWritebackHook = func(target *app, mediaGen, cmdSeq uint64, state string) {
			if target == a && state == "STOPPED" {
				injectOnce.Do(func() {
					// Inject a fresh SOAP Play for the SAME mediaGen right before
					// the failing guard writes STOPPED back to the receiver.
					injectErr = client.Play(t.Context(), avControlURL)
					hookRan.Store(true)
				})
			}
		}
		t.Cleanup(func() {
			dlnaBeforeTransportStateWritebackHook = prevHook
		})

		if err := client.SetAVTransportURI(t.Context(), avControlURL, castURL, "Fail Race"); err != nil {
			t.Fatalf("SetAVTransportURI: %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play #1: %v", err)
		}
		drain()

		select {
		case <-failStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for first failing guard worker")
		}

		unlockFail()
		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			return hookRan.Load()
		}, "failDLNAReceivedCast writeback hook to run")
		drain()

		if injectErr != nil {
			t.Fatalf("injected Play #2 failed: %v", injectErr)
		}
		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			var ok bool
			a.dispatchFn(func() {
				ok = a.player.sessionActive && a.player.isDLNAReceived && a.dlnaLastReceivedURL == castURL
			})
			drain()
			return ok
		}, "injected Play #2 after fail hook to finish opening")
		tr, err := client.GetTransportInfo(t.Context(), avControlURL)
		if err != nil {
			t.Fatalf("GetTransportInfo: %v", err)
		}
		if tr.CurrentTransportState != "PLAYING" {
			t.Fatalf("delayed failDLNAReceivedCast STOPPED overwrote newer Play: got %q, want PLAYING", tr.CurrentTransportState)
		}
	})

	t.Run("setReceivedTransportState uses player session CommandSeq and never clobbers newer same-media Play", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		a.dlnaRecv = &dlna.Receiver{
			FriendlyName: "Session CmdSeq TV",
			ListenAddr:   "127.0.0.1:0",
			DisableSSDP:  true,
		}
		a.startDLNAReceiver()
		if !a.dlnaRecvRunning || a.dlnaRecvAddr == "" {
			t.Fatalf("startDLNAReceiver failed: err=%q", a.dlnaRecvErr)
		}
		avControlURL := "http://" + a.dlnaRecvAddr + "/AVTransport/control"
		client := dlna.NewClient(&http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		})

		const castURL = "http://192.168.1.99/session-cmdseq.mp4"
		if err := client.SetAVTransportURI(t.Context(), avControlURL, castURL, "Session CmdSeq"); err != nil {
			t.Fatalf("SetAVTransportURI: %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play #1: %v", err)
		}
		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			var ok bool
			a.dispatchFn(func() {
				ok = a.player.sessionActive && a.player.isDLNAReceived && a.player.dlnaCommandSeq != 0
			})
			drain()
			return ok
		}, "Play #1 to open player session with dlnaCommandSeq")

		// Hold the UI dispatcher occupied (simulating an old session closing on
		// the UI thread) while a fresh same-media SOAP Play #2 arrives on the
		// HTTP goroutine and advances a.dlnaActiveCommandSeq ahead of
		// a.player.dlnaCommandSeq.
		uiEntered := make(chan struct{})
		play2Done := make(chan error, 1)
		var sessionCmdBefore, activeCmdDuring uint64
		a.dispatchFn(func() {
			sessionCmdBefore = a.player.dlnaCommandSeq
			close(uiEntered)
			if err := <-play2Done; err != nil {
				t.Errorf("Play #2 failed: %v", err)
				return
			}
			a.dlnaPositionMu.Lock()
			activeCmdDuring = a.dlnaActiveCommandSeq
			a.dlnaPositionMu.Unlock()
			// Old player session reports STOPPED using its own dlnaCommandSeq;
			// must NOT adopt a.dlnaActiveCommandSeq or overwrite Play #2.
			a.setReceivedTransportState("STOPPED")
		})
		<-uiEntered
		play2Done <- client.Play(t.Context(), avControlURL)
		drain()

		if activeCmdDuring <= sessionCmdBefore {
			t.Fatalf("active command seq (%d) did not advance past session seq (%d)", activeCmdDuring, sessionCmdBefore)
		}
		tr, err := client.GetTransportInfo(t.Context(), avControlURL)
		if err != nil {
			t.Fatalf("GetTransportInfo after stale session STOPPED: %v", err)
		}
		if tr.CurrentTransportState != "PLAYING" {
			t.Fatalf("old session setReceivedTransportState(STOPPED) clobbered newer same-media Play: got %q, want PLAYING", tr.CurrentTransportState)
		}

		// After Play #2's UI callback runs (already drained above), the active
		// session adopts Play #2's CommandSeq, so a legitimate local Pause now succeeds.
		var sessionCmdAfter uint64
		a.dispatchFn(func() {
			sessionCmdAfter = a.player.dlnaCommandSeq
			a.setReceivedTransportState("PAUSED_PLAYBACK")
		})
		drain()
		if sessionCmdAfter != activeCmdDuring {
			t.Fatalf("a.player.dlnaCommandSeq after Play #2 = %d, want %d", sessionCmdAfter, activeCmdDuring)
		}
		tr, err = client.GetTransportInfo(t.Context(), avControlURL)
		if err != nil {
			t.Fatalf("GetTransportInfo after session PAUSED_PLAYBACK: %v", err)
		}
		if tr.CurrentTransportState != "PAUSED_PLAYBACK" {
			t.Fatalf("transport state after updated session PAUSED_PLAYBACK = %q, want PAUSED_PLAYBACK", tr.CurrentTransportState)
		}
	})
}

// TestDLNAFreshPlayAfterLocalSupersedeDoesNotReviveSupersededSeek verifies that
// when a pending HTTP(S) cast had a queued Seek and is superseded by local
// playback, a subsequent fresh SOAP Play for the SAME mediaGen creates a clean
// guard job keyed by the new localSeq and never revives the superseded seek.
func TestDLNAFreshPlayAfterLocalSupersedeDoesNotReviveSupersededSeek(t *testing.T) {
	a := newApp()
	a.disableVideoOpen = true
	t.Cleanup(func() {
		a.stopDLNAGuardProxy()
		a.stopDLNAReceiver()
		a.shutdown()
	})
	drain := newFIFOTestDispatcher(t, a)

	a.dlnaRecv = &dlna.Receiver{
		FriendlyName: "No Seek Revival TV",
		ListenAddr:   "127.0.0.1:0",
		DisableSSDP:  true,
	}
	a.startDLNAReceiver()
	if !a.dlnaRecvRunning || a.dlnaRecvAddr == "" {
		t.Fatalf("startDLNAReceiver failed: err=%q", a.dlnaRecvErr)
	}
	avControlURL := "http://" + a.dlnaRecvAddr + "/AVTransport/control"
	client := dlna.NewClient(&http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	})

	const castURL = "http://192.168.1.95/same-gen-seek.mp4"
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstOnce, releaseOnce sync.Once
	unlockFirst := func() { releaseOnce.Do(func() { close(releaseFirst) }) }

	var calls atomic.Int32
	var staleProxyMu sync.Mutex
	var staleProxy *dlnaGuardProxy
	prevCreateFunc := dlnaCastGuardCreateFunc
	dlnaCastGuardCreateFunc = func(target *app, rawURL string) (*dlnaGuardProxy, error) {
		if target == a && rawURL == castURL {
			n := calls.Add(1)
			if n == 1 {
				firstOnce.Do(func() { close(firstStarted) })
				<-releaseFirst
				p, err := target.createDLNAGuardProxy(rawURL)
				staleProxyMu.Lock()
				staleProxy = p
				staleProxyMu.Unlock()
				return p, err
			}
		}
		return target.createDLNAGuardProxy(rawURL)
	}
	t.Cleanup(func() {
		unlockFirst()
		dlnaCastGuardCreateFunc = prevCreateFunc
	})

	// 1. Start Cast A and wait until its async guard job J1 is in flight.
	if err := client.SetAVTransportURI(t.Context(), avControlURL, castURL, "Seek Revival Clip"); err != nil {
		t.Fatalf("SetAVTransportURI: %v", err)
	}
	drain()
	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first guard worker")
	}

	// 2. Send Seek(45s) while J1 is still pending (records hasSeek=true on J1
	// and sets a.dlnaPendingSeek).
	if err := client.Seek(t.Context(), avControlURL, 45*time.Second); err != nil {
		t.Fatalf("Seek(45s): %v", err)
	}
	drain()

	// 3. User starts local playback, superseding J1 and clearing pending seek.
	localCh := model.Channel{
		model.KeyName: "Local Channel",
		model.KeyURL:  "http://127.0.0.1:9999/local.ts",
	}
	localCh.EnsureKey()
	a.dispatchFn(func() {
		a.openChannelInPlayerWithAutoplay("", localCh, []model.Channel{localCh}, nil, 0, true)
	})
	drain()

	// 4. A fresh SOAP Play arrives for the SAME mediaGen while J1 is STILL blocked.
	if err := client.Play(t.Context(), avControlURL); err != nil {
		t.Fatalf("Play after local supersede: %v", err)
	}
	waitUntilCondition(t, 3*time.Second, func() bool {
		drain()
		var opened bool
		a.dispatchFn(func() {
			opened = a.player.sessionActive && a.player.isDLNAReceived && a.dlnaLastReceivedURL == castURL
		})
		drain()
		return opened
	}, "fresh Play for same mediaGen to create a clean guard job and open")

	if gotCalls := calls.Load(); gotCalls < 2 {
		t.Fatalf("buildDLNAGuardProxy calls = %d, want >= 2 (fresh Play must start a new job for new localSeq)", gotCalls)
	}

	var gotPendingSeek *time.Duration
	var gotPlayerPendingSeek bool
	var gotSeekPos float64
	var gotPlaying bool
	a.dispatchFn(func() {
		gotPendingSeek = a.dlnaPendingSeek
		gotPlayerPendingSeek = a.player.pendingSeek != nil
		gotSeekPos = a.player.seekPos
		gotPlaying = a.player.playing
	})
	drain()
	if gotPendingSeek != nil {
		t.Fatalf("a.dlnaPendingSeek = %v, want nil (revived superseded seek)", *gotPendingSeek)
	}
	if gotPlayerPendingSeek || gotSeekPos != 0 {
		t.Fatalf("player revived superseded seek: pendingSeek=%v seekPos=%v", gotPlayerPendingSeek, gotSeekPos)
	}
	if !gotPlaying {
		t.Fatal("fresh Play did not start playing")
	}

	// 5. Release the superseded J1 worker; its proxy must be stopped and must
	// not disturb the active cast or revive the superseded seek.
	unlockFirst()
	waitUntilCondition(t, 3*time.Second, func() bool {
		drain()
		staleProxyMu.Lock()
		p := staleProxy
		staleProxyMu.Unlock()
		return p != nil && !p.live()
	}, "superseded J1 proxy to stop after completion")

	a.dispatchFn(func() {
		gotPendingSeek = a.dlnaPendingSeek
		gotPlayerPendingSeek = a.player.pendingSeek != nil
	})
	drain()
	if gotPendingSeek != nil || gotPlayerPendingSeek {
		t.Fatalf("superseded J1 completion revived seek: dlnaPendingSeek=%v playerPendingSeek=%v", gotPendingSeek, gotPlayerPendingSeek)
	}
}

// TestDLNAOpenPlayerChannelFailureRollsBackGuardProxyAndRestoresPrevious
// verifies that when openPlayerChannel returns false after pendingProxy was
// swapped into dlnaGuardProxies, the stopped pendingProxy is never left
// registered and any previous live proxy + dlnaGuardLastProxy identity are
// cleanly restored.
func TestDLNAOpenPlayerChannelFailureRollsBackGuardProxyAndRestoresPrevious(t *testing.T) {
	t.Run("restores previous live proxy and last-proxy identity when openPlayerChannel fails", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		a.dlnaRecv = &dlna.Receiver{
			FriendlyName: "Rollback Proxy TV",
			ListenAddr:   "127.0.0.1:0",
			DisableSSDP:  true,
		}
		a.startDLNAReceiver()
		if !a.dlnaRecvRunning || a.dlnaRecvAddr == "" {
			t.Fatalf("startDLNAReceiver failed: err=%q", a.dlnaRecvErr)
		}
		avControlURL := "http://" + a.dlnaRecvAddr + "/AVTransport/control"
		client := dlna.NewClient(&http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		})

		const (
			castAURL = "http://192.168.1.96/cast-a.mp4"
			castBURL = "http://192.168.1.97/cast-b.mp4"
		)

		// Open Cast A normally so prevProxy is active in dlnaGuardProxies and dlnaGuardLastProxy.
		if err := client.SetAVTransportURI(t.Context(), avControlURL, castAURL, "Cast A"); err != nil {
			t.Fatalf("SetAVTransportURI(A): %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play(A): %v", err)
		}
		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			var ok bool
			a.dispatchFn(func() {
				ok = a.player.sessionActive && a.dlnaLastReceivedURL == castAURL
			})
			drain()
			return ok
		}, "Cast A to open")

		vPrev, okPrev := dlnaGuardProxies.Load(a)
		if !okPrev {
			t.Fatal("dlnaGuardProxies missing Cast A proxy")
		}
		prevProxy, _ := vPrev.(*dlnaGuardProxy)
		if prevProxy == nil || !prevProxy.live() {
			t.Fatal("Cast A proxy not live before Cast B attempt")
		}
		prevLast, okPrevLast := dlnaGuardLastProxy.Load(a)
		if !okPrevLast {
			t.Fatal("dlnaGuardLastProxy missing Cast A identity")
		}
		wantPrevLast, _ := prevLast.(dlnaGuardProxyIdentity)

		// Capture Cast B's pendingProxy and force openPlayerChannel to return false for Cast B.
		releaseCreate := make(chan struct{})
		var releaseOnce sync.Once
		unlockCreate := func() { releaseOnce.Do(func() { close(releaseCreate) }) }
		prevCreateHook := dlnaCastGuardCreateHook
		dlnaCastGuardCreateHook = func(target *app, rawURL string) {
			if target == a && rawURL == castBURL {
				<-releaseCreate
			}
		}
		t.Cleanup(func() {
			unlockCreate()
			dlnaCastGuardCreateHook = prevCreateHook
		})

		var proxyBMu sync.Mutex
		var proxyB *dlnaGuardProxy
		prevCreateFunc := dlnaCastGuardCreateFunc
		dlnaCastGuardCreateFunc = func(target *app, rawURL string) (*dlnaGuardProxy, error) {
			p, err := target.createDLNAGuardProxy(rawURL)
			if target == a && rawURL == castBURL {
				proxyBMu.Lock()
				proxyB = p
				proxyBMu.Unlock()
			}
			return p, err
		}
		t.Cleanup(func() {
			dlnaCastGuardCreateFunc = prevCreateFunc
		})

		var rejectedB atomic.Bool
		prevOpenFunc := dlnaCastOpenChannelFunc
		dlnaCastOpenChannelFunc = func(target *app, ch model.Channel, play bool, media *dlna.ReceivedMedia) bool {
			if target == a && media != nil && media.URL == castBURL {
				rejectedB.Store(true)
				return false
			}
			return target.openPlayerChannel("", ch, []model.Channel{ch}, nil, 0, play, media)
		}
		t.Cleanup(func() {
			dlnaCastOpenChannelFunc = prevOpenFunc
		})

		if err := client.SetAVTransportURI(t.Context(), avControlURL, castBURL, "Cast B"); err != nil {
			t.Fatalf("SetAVTransportURI(B): %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play(B): %v", err)
		}
		drain()
		unlockCreate()
		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			return rejectedB.Load()
		}, "openPlayerChannel to reject Cast B")
		drain()

		proxyBMu.Lock()
		gotProxyB := proxyB
		proxyBMu.Unlock()
		if gotProxyB == nil {
			t.Fatal("Cast B guard proxy was never created")
		}
		if gotProxyB.live() {
			t.Fatal("failed Cast B proxy is still live; want stopped")
		}

		// Previous live proxy and identity must be intact and restored.
		curProxyVal, curProxyOK := dlnaGuardProxies.Load(a)
		if !curProxyOK || curProxyVal != prevProxy {
			t.Fatalf("dlnaGuardProxies = (%v, %v), want restored prevProxy %p", curProxyVal, curProxyOK, prevProxy)
		}
		if !prevProxy.live() {
			t.Fatal("restored prevProxy was unexpectedly stopped")
		}
		curLastVal, curLastOK := dlnaGuardLastProxy.Load(a)
		if !curLastOK || curLastVal != wantPrevLast {
			t.Fatalf("dlnaGuardLastProxy = (%+v, %v), want %+v", curLastVal, curLastOK, wantPrevLast)
		}
		var gotURL, gotTitle string
		a.dispatchFn(func() {
			gotURL = a.dlnaLastReceivedURL
			gotTitle = a.dlnaLastReceivedTitle
		})
		drain()
		if gotURL != castAURL || gotTitle != "Cast A" {
			t.Fatalf("dlnaLastReceived = (%q, %q), want (%q, %q)", gotURL, gotTitle, castAURL, "Cast A")
		}
		tr, err := client.GetTransportInfo(t.Context(), avControlURL)
		if err != nil {
			t.Fatalf("GetTransportInfo: %v", err)
		}
		if tr.CurrentTransportState != "STOPPED" {
			t.Fatalf("transport state after openPlayerChannel failure = %q, want STOPPED", tr.CurrentTransportState)
		}
	})

	t.Run("deletes stopped proxy registration when no previous proxy existed", func(t *testing.T) {
		a := newApp()
		a.disableVideoOpen = true
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.stopDLNAReceiver()
			a.shutdown()
		})
		drain := newFIFOTestDispatcher(t, a)

		a.dlnaRecv = &dlna.Receiver{
			FriendlyName: "Rollback Empty Proxy TV",
			ListenAddr:   "127.0.0.1:0",
			DisableSSDP:  true,
		}
		a.startDLNAReceiver()
		if !a.dlnaRecvRunning || a.dlnaRecvAddr == "" {
			t.Fatalf("startDLNAReceiver failed: err=%q", a.dlnaRecvErr)
		}
		avControlURL := "http://" + a.dlnaRecvAddr + "/AVTransport/control"
		client := dlna.NewClient(&http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		})

		const castURL = "http://192.168.1.98/cast-fail-empty.mp4"
		releaseCreate := make(chan struct{})
		var releaseOnce sync.Once
		unlockCreate := func() { releaseOnce.Do(func() { close(releaseCreate) }) }
		prevCreateHook := dlnaCastGuardCreateHook
		dlnaCastGuardCreateHook = func(target *app, rawURL string) {
			if target == a && rawURL == castURL {
				<-releaseCreate
			}
		}
		t.Cleanup(func() {
			unlockCreate()
			dlnaCastGuardCreateHook = prevCreateHook
		})

		var proxyMu sync.Mutex
		var createdProxy *dlnaGuardProxy
		prevCreateFunc := dlnaCastGuardCreateFunc
		dlnaCastGuardCreateFunc = func(target *app, rawURL string) (*dlnaGuardProxy, error) {
			p, err := target.createDLNAGuardProxy(rawURL)
			if target == a && rawURL == castURL {
				proxyMu.Lock()
				createdProxy = p
				proxyMu.Unlock()
			}
			return p, err
		}
		t.Cleanup(func() {
			dlnaCastGuardCreateFunc = prevCreateFunc
		})

		var rejected atomic.Bool
		prevOpenFunc := dlnaCastOpenChannelFunc
		dlnaCastOpenChannelFunc = func(target *app, ch model.Channel, play bool, media *dlna.ReceivedMedia) bool {
			if target == a && media != nil && media.URL == castURL {
				rejected.Store(true)
				return false
			}
			return target.openPlayerChannel("", ch, []model.Channel{ch}, nil, 0, play, media)
		}
		t.Cleanup(func() {
			dlnaCastOpenChannelFunc = prevOpenFunc
		})

		if err := client.SetAVTransportURI(t.Context(), avControlURL, castURL, "Fail Empty"); err != nil {
			t.Fatalf("SetAVTransportURI: %v", err)
		}
		if err := client.Play(t.Context(), avControlURL); err != nil {
			t.Fatalf("Play: %v", err)
		}
		drain()
		unlockCreate()
		waitUntilCondition(t, 3*time.Second, func() bool {
			drain()
			return rejected.Load()
		}, "openPlayerChannel to reject cast")
		drain()

		proxyMu.Lock()
		gotProxy := createdProxy
		proxyMu.Unlock()
		if gotProxy == nil || gotProxy.live() {
			t.Fatalf("failed cast proxy = %v (live=%v), want created and stopped", gotProxy, gotProxy != nil && gotProxy.live())
		}
		if v, ok := dlnaGuardProxies.Load(a); ok {
			t.Fatalf("stopped proxy leaked in dlnaGuardProxies: %v", v)
		}
		if v, ok := dlnaGuardLastProxy.Load(a); ok {
			t.Fatalf("stale identity leaked in dlnaGuardLastProxy: %+v", v)
		}
		tr, err := client.GetTransportInfo(t.Context(), avControlURL)
		if err != nil {
			t.Fatalf("GetTransportInfo: %v", err)
		}
		if tr.CurrentTransportState != "STOPPED" {
			t.Fatalf("transport state after openPlayerChannel failure = %q, want STOPPED", tr.CurrentTransportState)
		}
	})
}
