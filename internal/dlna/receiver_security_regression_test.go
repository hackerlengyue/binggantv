package dlna

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

func soapPostAsPeer(t *testing.T, run *receiverRun, remoteAddr, host, action, bodyArgs string) (int, string) {
	t.Helper()
	payload := BuildSOAPEnvelope(avTransportType, action, instanceZero+bodyArgs)
	req := httptest.NewRequest(http.MethodPost, "http://"+host+avTransportPath+"/control", bytes.NewReader(payload))
	req.RemoteAddr = remoteAddr
	req.Host = host
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", `"`+avTransportType+"#"+action+`"`)
	rec := httptest.NewRecorder()
	run.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestReceiverDoesNotLeakUploadTokenInSOAPQueries(t *testing.T) {
	const payload = "private-uploaded-video-bytes"

	events := make(chan ReceivedMedia, 4)
	recv := &Receiver{
		FriendlyName: "Upload Privacy TV",
		ListenAddr:   "127.0.0.1:0",
		DisableSSDP:  true,
		OnReceive: func(media ReceivedMedia) {
			events <- media
		},
	}
	addr, err := recv.Start(t.Context())
	if err != nil {
		t.Fatalf("recv.Start: %v", err)
	}
	t.Cleanup(func() { _ = recv.Stop() })

	httpClient := &http.Client{Timeout: 5 * time.Second}
	resp, err := httpClient.Post(
		"http://"+addr+mediaUploadPath+"?ext=.mp4&title=PrivateHomeVideo",
		"application/octet-stream",
		strings.NewReader(payload),
	)
	if err != nil {
		t.Fatalf("POST /media/upload: %v", err)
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
	parsedUpload, err := url.Parse(uploaded.URL)
	if err != nil {
		t.Fatalf("parse uploaded URL %q: %v", uploaded.URL, err)
	}
	token := strings.TrimPrefix(parsedUpload.Path, mediaServePrefix)
	if token == "" || strings.Contains(token, "/") {
		t.Fatalf("unexpected upload token %q in %q", token, uploaded.URL)
	}

	ev := receive(t, events)
	if ev.LocalURL == "" || !strings.HasSuffix(ev.LocalURL, mediaServePrefix+token) {
		t.Fatalf("OnReceive LocalURL = %q, want suffix %q", ev.LocalURL, mediaServePrefix+token)
	}

	// Local playback via the receiver-owned LocalURL still works.
	localResp, err := httpClient.Get(ev.LocalURL)
	if err != nil {
		t.Fatalf("GET LocalURL: %v", err)
	}
	gotBody, err := io.ReadAll(localResp.Body)
	_ = localResp.Body.Close()
	if err != nil || localResp.StatusCode != http.StatusOK || string(gotBody) != payload {
		t.Fatalf("GET LocalURL status=%d body=%q err=%v", localResp.StatusCode, string(gotBody), err)
	}

	// Same-host SOAP GetMediaInfo and GetPositionInfo must NEVER expose the upload token.
	client := NewClient(httpClient)
	controlURL := "http://" + addr + avTransportPath + "/control"
	mediaInfo, err := client.GetMediaInfo(t.Context(), controlURL)
	if err != nil {
		t.Fatalf("GetMediaInfo (same peer): %v", err)
	}
	if mediaInfo.CurrentURI != "" || strings.Contains(mediaInfo.CurrentURI, token) {
		t.Fatalf("GetMediaInfo leaked upload URI/token: %q", mediaInfo.CurrentURI)
	}
	posInfo, err := client.GetPositionInfo(t.Context(), controlURL)
	if err != nil {
		t.Fatalf("GetPositionInfo (same peer): %v", err)
	}
	if posInfo.TrackURI != "" || strings.Contains(posInfo.TrackURI, token) {
		t.Fatalf("GetPositionInfo leaked upload URI/token: %q", posInfo.TrackURI)
	}

	// Raw SOAP responses for BOTH same peer and unrelated LAN peer must never
	// contain the token, /media/<token>, or uploaded title in URI or DIDL-Lite metadata.
	recv.mu.Lock()
	run := recv.run
	recv.mu.Unlock()
	for _, tc := range []struct {
		name       string
		remoteAddr string
	}{
		{name: "same_peer", remoteAddr: "127.0.0.1:54321"},
		{name: "unrelated_lan_peer", remoteAddr: "192.168.1.99:54321"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, action := range []string{"GetMediaInfo", "GetPositionInfo"} {
				code, body := soapPostAsPeer(t, run, tc.remoteAddr, addr, action, "")
				if code != http.StatusOK {
					t.Fatalf("%s status = %d, body = %s", action, code, body)
				}
				if strings.Contains(body, token) || strings.Contains(body, mediaServePrefix+token) {
					t.Fatalf("%s leaked upload token %q in response: %s", action, token, body)
				}
				if strings.Contains(body, "PrivateHomeVideo") {
					t.Fatalf("%s leaked uploaded title over unauthenticated SOAP: %s", action, body)
				}
			}
		})
	}
}

func TestReceiverRedactsCastCredentialsAndWithholdsFromUnrelatedPeers(t *testing.T) {
	events := make(chan ReceivedMedia, 8)
	recv := &Receiver{
		FriendlyName: "Cast Privacy TV",
		ListenAddr:   "127.0.0.1:0",
		DisableSSDP:  true,
		OnReceive: func(media ReceivedMedia) {
			events <- media
		},
	}
	addr, err := recv.Start(t.Context())
	if err != nil {
		t.Fatalf("recv.Start: %v", err)
	}
	t.Cleanup(func() { _ = recv.Stop() })

	recv.mu.Lock()
	run := recv.run
	recv.mu.Unlock()

	const (
		ownerPeer     = "192.168.1.10:50001"
		ownerPeer2    = "192.168.1.10:50002"
		unrelatedPeer = "192.168.1.20:51001"
		rawCastURL    = "https://alice:hunter2@198.51.100.5/live/xtreamuser/xtreampass/123.m3u8?token=s3cr3tTok&sig=deadbeef&channel=7&custom_opaque=opaqueSecret42&x-amz-signature=awsSig99#access_token=fragTok"
		rawCastTitle  = "Secret Channel https://titleuser:titlepass@198.51.100.5/t?tk=titleTok"
	)
	didl := `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" ` +
		`xmlns:dc="http://purl.org/dc/elements/1.1/" ` +
		`xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/" ` +
		`xmlns:leak="http://nsuser:nspass@198.51.100.5/ns?nskey=nsval">` +
		`<item id="f-0" parentID="0" restricted="0">` +
		`<dc:title>` + escapeXML(rawCastTitle) + `</dc:title>` +
		`<upnp:albumArtURI>https://198.51.100.5/art.jpg?auth=artSecret&amp;size=large</upnp:albumArtURI>` +
		`<!-- http://commentuser:commentpass@198.51.100.5/hidden -->` +
		`<res protocolInfo="http-get:*:video/*:*" importUri="/rel/imp?k=impVal">` +
		escapeXML(rawCastURL) +
		`</res>` +
		`<res protocolInfo="http-get:*:video/*:*">/private/rel/secret?opaque=relVal99</res>` +
		`</item></DIDL-Lite>`

	code, body := soapPostAsPeer(t, run, ownerPeer, addr, "SetAVTransportURI",
		soapArgument("CurrentURI", rawCastURL)+soapArgument("CurrentURIMetaData", didl))
	if code != http.StatusOK {
		t.Fatalf("SetAVTransportURI status = %d, body = %s", code, body)
	}

	// Internal playback still receives the exact unmodified URL and title for local UI display.
	ev := receive(t, events)
	if ev.URL != rawCastURL {
		t.Fatalf("OnReceive URL = %q, want full internal URL %q", ev.URL, rawCastURL)
	}
	if ev.Title != rawCastTitle {
		t.Fatalf("OnReceive Title = %q, want %q", ev.Title, rawCastTitle)
	}

	allSensitive := []string{
		"alice", "hunter2", "s3cr3tTok", "deadbeef", "awsSig99", "fragTok",
		"custom_opaque", "opaqueSecret42", "channel=7",
		"xtreamuser", "xtreampass", "123.m3u8", "198.51.100.5",
		"Secret Channel", "titleuser", "titlepass", "titleTok",
		"art.jpg", "artSecret", "size=large",
		"commentuser", "commentpass",
		"nsuser", "nspass", "nskey", "nsval", "xmlns:leak",
		"/rel/imp", "impVal", "/private/rel/secret", "relVal99",
	}

	// Both unrelated peers AND controllers sharing the sender's source IP
	// (same-host / NAT / proxy) must receive empty URI and empty metadata in
	// unauthenticated SOAP replies, while still observing accurate track/medium
	// state (NrTracks, MediaDuration, PlayMedium, Track, TrackDuration, RelTime).
	for _, peerCase := range []struct {
		name string
		peer string
	}{
		{name: "unrelated_peer", peer: unrelatedPeer},
		{name: "same_ip_peer", peer: ownerPeer2},
	} {
		for _, action := range []string{"GetMediaInfo", "GetPositionInfo"} {
			code, respBody := soapPostAsPeer(t, run, peerCase.peer, addr, action, "")
			if code != http.StatusOK {
				t.Fatalf("%s %s status = %d, body = %s", peerCase.name, action, code, respBody)
			}
			for _, secret := range allSensitive {
				if strings.Contains(respBody, secret) {
					t.Fatalf("%s %s leaked %q in response: %s", peerCase.name, action, secret, respBody)
				}
			}
			msg, err := decodeSOAP([]byte(respBody))
			if err != nil {
				t.Fatalf("decodeSOAP(%s %s): %v", peerCase.name, action, err)
			}
			if action == "GetMediaInfo" {
				if got := msg.childText("CurrentURI"); got != "" {
					t.Fatalf("%s CurrentURI = %q, want empty", peerCase.name, got)
				}
				if got := msg.childText("CurrentURIMetaData"); got != "" {
					t.Fatalf("%s CurrentURIMetaData = %q, want empty", peerCase.name, got)
				}
				if got := msg.childText("NrTracks"); got != "1" {
					t.Fatalf("%s NrTracks = %q, want 1", peerCase.name, got)
				}
				if got := msg.childText("PlayMedium"); got != "NETWORK" {
					t.Fatalf("%s PlayMedium = %q, want NETWORK", peerCase.name, got)
				}
			} else {
				if got := msg.childText("TrackURI"); got != "" {
					t.Fatalf("%s TrackURI = %q, want empty", peerCase.name, got)
				}
				if got := msg.childText("TrackMetaData"); got != "" {
					t.Fatalf("%s TrackMetaData = %q, want empty", peerCase.name, got)
				}
				if got := msg.childText("Track"); got != "1" {
					t.Fatalf("%s Track = %q, want 1", peerCase.name, got)
				}
			}
		}
	}

	// RTSP credentials and URLs are never disclosed to any SOAP caller either.
	const rtspSecret = "rtsp://admin:camPass99@198.51.100.6:554/stream1?opaque=rtspVal"
	code, body = soapPostAsPeer(t, run, ownerPeer, addr, "SetAVTransportURI",
		soapArgument("CurrentURI", rtspSecret)+soapArgument("CurrentURIMetaData", ""))
	if code != http.StatusOK {
		t.Fatalf("SetAVTransportURI(RTSP) status = %d, body = %s", code, body)
	}
	ev = receive(t, events)
	if ev.URL != rtspSecret {
		t.Fatalf("OnReceive RTSP URL = %q, want %q", ev.URL, rtspSecret)
	}
	for _, tc := range []struct {
		name string
		peer string
	}{
		{name: "owner", peer: ownerPeer},
		{name: "unrelated", peer: unrelatedPeer},
	} {
		code, resp := soapPostAsPeer(t, run, tc.peer, addr, "GetPositionInfo", "")
		if code != http.StatusOK {
			t.Fatalf("%s RTSP GetPositionInfo status = %d: %s", tc.name, code, resp)
		}
		for _, secret := range []string{"camPass99", "admin", "198.51.100.6", "stream1", "rtspVal"} {
			if strings.Contains(resp, secret) {
				t.Fatalf("%s RTSP GetPositionInfo leaked %q: %s", tc.name, secret, resp)
			}
		}
		msg, err := decodeSOAP([]byte(resp))
		if err != nil || msg.childText("TrackURI") != "" {
			t.Fatalf("%s RTSP TrackURI = %q, err=%v (want empty)", tc.name, msg.childText("TrackURI"), err)
		}
	}
}

func TestReceiverSetTransportStateForCommandRejectsStaleSequence(t *testing.T) {
	events := make(chan ReceivedMedia, 8)
	recv := &Receiver{
		FriendlyName: "CmdSeq Guard TV",
		ListenAddr:   "127.0.0.1:0",
		DisableSSDP:  true,
		OnReceive: func(media ReceivedMedia) {
			events <- media
		},
	}
	addr, err := recv.Start(t.Context())
	if err != nil {
		t.Fatalf("recv.Start: %v", err)
	}
	t.Cleanup(func() { _ = recv.Stop() })

	client := NewClient(&http.Client{Timeout: 5 * time.Second})
	controlURL := "http://" + addr + avTransportPath + "/control"

	if err := client.SetAVTransportURI(t.Context(), controlURL, "http://198.51.100.10/video.mp4", "Clip"); err != nil {
		t.Fatalf("SetAVTransportURI: %v", err)
	}
	evSet := receive(t, events)
	if evSet.MediaGen == 0 || evSet.CommandSeq == 0 {
		t.Fatalf("SetAVTransportURI event = %+v, want non-zero MediaGen and CommandSeq", evSet)
	}

	if err := client.Play(t.Context(), controlURL); err != nil {
		t.Fatalf("Play #1: %v", err)
	}
	evPlay1 := receive(t, events)
	if evPlay1.MediaGen != evSet.MediaGen {
		t.Fatalf("Play #1 MediaGen = %d, want %d", evPlay1.MediaGen, evSet.MediaGen)
	}
	if evPlay1.CommandSeq <= evSet.CommandSeq {
		t.Fatalf("Play #1 CommandSeq = %d, want > %d", evPlay1.CommandSeq, evSet.CommandSeq)
	}

	// Stale writeback referencing SetAVTransportURI's CommandSeq must NOT overwrite Play #1.
	recv.SetTransportStateForCommand(evSet.MediaGen, evSet.CommandSeq, "STOPPED")
	tr, err := client.GetTransportInfo(t.Context(), controlURL)
	if err != nil || tr.CurrentTransportState != "PLAYING" {
		t.Fatalf("after stale writeback (SetAVTransportURI seq): transport=%+v err=%v, want PLAYING", tr, err)
	}

	// Matching (MediaGen, CommandSeq) writeback transitions to STOPPED.
	recv.SetTransportStateForCommand(evPlay1.MediaGen, evPlay1.CommandSeq, "STOPPED")
	tr, err = client.GetTransportInfo(t.Context(), controlURL)
	if err != nil || tr.CurrentTransportState != "STOPPED" {
		t.Fatalf("after matching writeback: transport=%+v err=%v, want STOPPED", tr, err)
	}

	// A fresh Play for the SAME mediaGen advances CommandSeq; a delayed STOPPED
	// from Play #1 must NOT overwrite Play #2.
	if err := client.Play(t.Context(), controlURL); err != nil {
		t.Fatalf("Play #2: %v", err)
	}
	evPlay2 := receive(t, events)
	if evPlay2.MediaGen != evPlay1.MediaGen || evPlay2.CommandSeq <= evPlay1.CommandSeq {
		t.Fatalf("Play #2 = %+v, want same MediaGen=%d and CommandSeq > %d", evPlay2, evPlay1.MediaGen, evPlay1.CommandSeq)
	}
	recv.SetTransportStateForCommand(evPlay1.MediaGen, evPlay1.CommandSeq, "STOPPED")
	tr, err = client.GetTransportInfo(t.Context(), controlURL)
	if err != nil || tr.CurrentTransportState != "PLAYING" {
		t.Fatalf("after stale Play #1 writeback: transport=%+v err=%v, want PLAYING", tr, err)
	}

	// Pause also advances CommandSeq; stale Play #2 writeback must NOT overwrite Pause.
	if err := client.Pause(t.Context(), controlURL); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	evPause := receive(t, events)
	if evPause.MediaGen != evPlay2.MediaGen || evPause.CommandSeq <= evPlay2.CommandSeq {
		t.Fatalf("Pause = %+v, want same MediaGen=%d and CommandSeq > %d", evPause, evPlay2.MediaGen, evPlay2.CommandSeq)
	}
	recv.SetTransportStateForCommand(evPlay2.MediaGen, evPlay2.CommandSeq, "STOPPED")
	tr, err = client.GetTransportInfo(t.Context(), controlURL)
	if err != nil || tr.CurrentTransportState != "PAUSED_PLAYBACK" {
		t.Fatalf("after stale Play #2 writeback over Pause: transport=%+v err=%v, want PAUSED_PLAYBACK", tr, err)
	}
}

func TestReceiverNewUploadResetsPositionAndGatesStaleProvider(t *testing.T) {
	var stateMu sync.Mutex
	providerGen := uint64(0)
	providerPos := time.Duration(0)
	providerDur := time.Duration(0)

	events := make(chan ReceivedMedia, 8)
	recv := &Receiver{
		FriendlyName: "Upload Position Reset TV",
		ListenAddr:   "127.0.0.1:0",
		DisableSSDP:  true,
		OnReceive: func(media ReceivedMedia) {
			events <- media
		},
		MediaPositionProvider: func(mediaGen uint64) (time.Duration, time.Duration) {
			stateMu.Lock()
			defer stateMu.Unlock()
			if mediaGen != providerGen {
				return -1, 0
			}
			return providerPos, providerDur
		},
		MediaDurationProvider: func(mediaGen uint64) time.Duration {
			stateMu.Lock()
			defer stateMu.Unlock()
			if mediaGen != providerGen {
				return 0
			}
			return providerDur
		},
	}
	addr, err := recv.Start(t.Context())
	if err != nil {
		t.Fatalf("recv.Start: %v", err)
	}
	t.Cleanup(func() { _ = recv.Stop() })

	httpClient := &http.Client{Timeout: 5 * time.Second}
	client := NewClient(httpClient)
	controlURL := "http://" + addr + avTransportPath + "/control"

	uploadClip := func(title, body string) ReceivedMedia {
		t.Helper()
		resp, err := httpClient.Post(
			"http://"+addr+mediaUploadPath+"?ext=.mp4&title="+url.QueryEscape(title),
			"application/octet-stream",
			strings.NewReader(body),
		)
		if err != nil {
			t.Fatalf("POST /media/upload(%s): %v", title, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("upload(%s) status = %d: %s", title, resp.StatusCode, raw)
		}
		return receive(t, events)
	}

	// Upload Clip 1 and simulate playback advancing to 01:23 / 10:00.
	clip1 := uploadClip("Clip1", "clip-one-payload")
	stateMu.Lock()
	providerGen = clip1.MediaGen
	providerPos = 83 * time.Second
	providerDur = 10 * time.Minute
	stateMu.Unlock()

	pos1, err := client.GetPositionInfo(context.Background(), controlURL)
	if err != nil {
		t.Fatalf("GetPositionInfo(clip1): %v", err)
	}
	if pos1.RelTime != 83*time.Second || pos1.TrackDuration != 10*time.Minute {
		t.Fatalf("clip1 position = %+v, want RelTime=1m23s TrackDuration=10m", pos1)
	}

	// Upload Clip 2 BEFORE the player has updated providerGen (provider still holds Clip 1).
	clip2 := uploadClip("Clip2", "clip-two-payload")
	if clip2.MediaGen <= clip1.MediaGen {
		t.Fatalf("clip2 MediaGen=%d <= clip1 MediaGen=%d", clip2.MediaGen, clip1.MediaGen)
	}

	// Immediate GetPositionInfo and GetMediaInfo must report 0/0, NEVER Clip 1's 1m23s / 10m.
	pos2, err := client.GetPositionInfo(context.Background(), controlURL)
	if err != nil {
		t.Fatalf("GetPositionInfo(clip2): %v", err)
	}
	if pos2.RelTime != 0 || pos2.TrackDuration != 0 {
		t.Fatalf("clip2 leaked clip1 position/duration: %+v, want 0/0", pos2)
	}
	media2, err := client.GetMediaInfo(context.Background(), controlURL)
	if err != nil {
		t.Fatalf("GetMediaInfo(clip2): %v", err)
	}
	if media2.MediaDuration != 0 {
		t.Fatalf("clip2 GetMediaInfo leaked clip1 duration: %v, want 0", media2.MediaDuration)
	}

	// Stale SetPositionForMedia for Clip 1 must be rejected.
	if recv.SetPositionForMediaWithHook(clip1.MediaGen, 2*time.Minute, nil) {
		t.Fatal("stale SetPositionForMedia for clip1 succeeded after clip2 uploaded")
	}
	pos2AfterStale, err := client.GetPositionInfo(context.Background(), controlURL)
	if err != nil || pos2AfterStale.RelTime != 0 || pos2AfterStale.TrackDuration != 0 {
		t.Fatalf("after stale SetPositionForMedia: %+v, %v", pos2AfterStale, err)
	}

	// Once Clip 2 reports its own playback position/duration, Receiver reports Clip 2's values.
	stateMu.Lock()
	providerGen = clip2.MediaGen
	providerPos = 5 * time.Second
	providerDur = 3 * time.Minute
	stateMu.Unlock()

	pos2Live, err := client.GetPositionInfo(context.Background(), controlURL)
	if err != nil {
		t.Fatalf("GetPositionInfo(clip2 live): %v", err)
	}
	if pos2Live.RelTime != 5*time.Second || pos2Live.TrackDuration != 3*time.Minute {
		t.Fatalf("clip2 live position = %+v, want 5s / 3m", pos2Live)
	}
}
