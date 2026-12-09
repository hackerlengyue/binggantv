package player

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/source"
)

func zapArgPair(args []string, flag string) (string, bool) {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1], true
		}
	}
	return "", false
}

func TestRelayTransportPoolReuseCookieIsolationAndClose(t *testing.T) {
	var newConns atomic.Int32
	var closedConns atomic.Int32
	var mu sync.Mutex
	seenCookies := make(map[string][]string)

	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenCookies[r.URL.Path] = append(seenCookies[r.URL.Path], r.Header.Get("Cookie"))
		mu.Unlock()
		switch r.URL.Path {
		case "/chA/index.m3u8":
			http.SetCookie(w, &http.Cookie{Name: "sess_token", Value: "secretA", Path: "/"})
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nsegA.ts\n")
		case "/chA/segA.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = io.WriteString(w, "payloadA")
		case "/chB/index.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nsegB.ts\n")
		case "/chB/segB.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = io.WriteString(w, "payloadB")
		default:
			http.NotFound(w, r)
		}
	}))
	origin.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			newConns.Add(1)
		case http.StateClosed:
			closedConns.Add(1)
		}
	}
	origin.Start()
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	// 1) Probe channel A on the relay's shared pool.
	_ = probeHTTPMediaWithPool(t.Context(), StreamOptions{
		URL:                origin.URL + "/chA/index.m3u8",
		DisableSystemProxy: true,
		Timeout:            5 * time.Second,
	}, relay.transportPool)

	// 2) Start Session A, fetch playlist + segment (sets sess_token=secretA), then stop Session A.
	sessA, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{
		URL:                origin.URL + "/chA/index.m3u8",
		DisableSystemProxy: true,
		Timeout:            5 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartHTTPProxySession A: %v", err)
	}
	resp, err := http.Get(sessA.LocalURL)
	if err != nil {
		t.Fatalf("GET session A playlist: %v", err)
	}
	bodyA, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(bodyA), "/proxy/") {
		t.Fatalf("unexpected rewritten playlist A: %q", string(bodyA))
	}
	sessA.Stop()

	// 3) Start Session B on the same origin: must reuse the warm TCP connection
	//    AND must NOT inherit Session A's sess_token cookie!
	sessB, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{
		URL:                origin.URL + "/chB/index.m3u8",
		DisableSystemProxy: true,
		Timeout:            5 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartHTTPProxySession B: %v", err)
	}
	respB, err := http.Get(sessB.LocalURL)
	if err != nil {
		t.Fatalf("GET session B playlist: %v", err)
	}
	_, _ = io.ReadAll(respB.Body)
	_ = respB.Body.Close()
	sessB.Stop()

	if got := newConns.Load(); got != 1 {
		t.Fatalf("expected 1 warm reused TCP connection across probe + Session A + Session B, got %d new connections", got)
	}

	mu.Lock()
	cookiesB := append([]string(nil), seenCookies["/chB/index.m3u8"]...)
	mu.Unlock()
	for _, c := range cookiesB {
		if strings.Contains(c, "secretA") {
			t.Fatalf("Session A cookie leaked into Session B: %q", c)
		}
	}

	// 4) Policy isolation: different proxy / dial-guard / custom HTTPClient must not share transports.
	c1, p1, r1, err := buildStreamHTTPClientPooled(StreamOptions{URL: "http://127.0.0.1/a", DisableSystemProxy: true}, relay.transportPool)
	if err != nil || !p1 {
		t.Fatalf("c1 pooled=(%v, %v), want (true, nil)", p1, err)
	}
	defer r1()
	c2, p2, r2, err := buildStreamHTTPClientPooled(StreamOptions{URL: "http://example.com/a", DisableSystemProxy: true}, relay.transportPool)
	if err != nil || !p2 {
		t.Fatalf("c2 pooled=(%v, %v), want (true, nil)", p2, err)
	}
	defer r2()
	if c1.Transport == c2.Transport {
		t.Fatal("public dial-guarded transport must never be shared with local/restricted transport")
	}
	custom := &http.Client{Transport: &http.Transport{}}
	c3, p3, r3, err := buildStreamHTTPClientPooled(StreamOptions{URL: "http://127.0.0.1/a", HTTPClient: custom}, relay.transportPool)
	if err != nil || p3 {
		t.Fatalf("custom HTTPClient must not be pooled: pooled=%v err=%v", p3, err)
	}
	r3()
	_ = c3

	// 5) Closing RelayServer closes idle connections on pooled transports.
	if err := relay.Close(); err != nil {
		t.Fatalf("relay.Close: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for closedConns.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if closedConns.Load() == 0 {
		t.Fatal("expected RelayServer.Close to close idle pooled connections")
	}
}

func TestRelayTransportPoolEvictionBoundsEntries(t *testing.T) {
	pool := newRelayTransportPool()
	defer pool.Close()

	var closed atomic.Int32
	for i := 0; i < relayTransportPoolMaxEntries+4; i++ {
		key := relayTransportKey{timeout: time.Duration(i+1) * time.Second}
		_, pooled, release, err := pool.getOrCreate(key, func() (http.RoundTripper, error) {
			return &countingIdleCloserRT{closed: &closed}, nil
		})
		if err != nil || !pooled {
			t.Fatalf("getOrCreate(%d) = (%v, %v), want (true, nil)", i, pooled, err)
		}
		release()
	}
	pool.mu.Lock()
	gotLen := len(pool.entries)
	pool.mu.Unlock()
	if gotLen != relayTransportPoolMaxEntries {
		t.Fatalf("pool size = %d, want %d", gotLen, relayTransportPoolMaxEntries)
	}
	if closed.Load() != 4 {
		t.Fatalf("evicted CloseIdleConnections count = %d, want 4", closed.Load())
	}
}

type countingIdleCloserRT struct {
	closed *atomic.Int32
}

func (c *countingIdleCloserRT) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, context.Canceled
}

func (c *countingIdleCloserRT) CloseIdleConnections() {
	c.closed.Add(1)
}

func TestProbeHTTPMediaSkipsHEAD(t *testing.T) {
	var headCount atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			headCount.Add(1)
			// Simulate an IPTV panel that hangs HEAD indefinitely.
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg0.ts\n")
	}))
	defer origin.Close()

	start := time.Now()
	probe := probeHTTPMedia(t.Context(), StreamOptions{
		URL:                origin.URL + "/live/channel.m3u8",
		Timeout:            3 * time.Second,
		DisableSystemProxy: true,
	})
	elapsed := time.Since(start)
	if !probe.isPlaylist {
		t.Fatalf("expected isPlaylist=true, got %+v", probe)
	}
	if headCount.Load() != 0 {
		t.Fatalf("expected 0 HEAD requests, got %d", headCount.Load())
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("probe took %v, should not stall on HEAD", elapsed)
	}
}

func buildSyntheticMPEGTS(streams []struct {
	streamType byte
	pid        uint16
}) []byte {
	const packetSize = 188
	var out bytes.Buffer

	// 1) PAT packet (PID 0x0000) mapping program 1 -> PMT PID 0x1000.
	pat := make([]byte, packetSize)
	for i := range pat {
		pat[i] = 0xFF
	}
	pat[0] = 0x47
	pat[1] = 0x40 // PUSI=1, PID=0x0000
	pat[2] = 0x00
	pat[3] = 0x10 // payload only
	pat[4] = 0x00 // pointer_field
	// PAT section: table_id=0x00, section_length=13 (9 header+CRC + 4 program entry)
	pat[5] = 0x00
	pat[6] = 0xB0
	pat[7] = 13
	pat[8], pat[9] = 0x00, 0x01 // transport_stream_id
	pat[10] = 0xC1              // version 0, current_next=1
	pat[11] = 0x00              // section_number
	pat[12] = 0x00              // last_section_number
	pat[13], pat[14] = 0x00, 0x01
	pat[15], pat[16] = 0xF0, 0x00 // PMT PID 0x1000
	// 4-byte MPEG-2 CRC-32 (bytes 17..20)
	patCRC := mpeg2CRC32(pat[5:17])
	pat[17] = byte(patCRC >> 24)
	pat[18] = byte(patCRC >> 16)
	pat[19] = byte(patCRC >> 8)
	pat[20] = byte(patCRC)
	out.Write(pat)

	// 2) PMT packet (PID 0x1000).
	pmt := make([]byte, packetSize)
	for i := range pmt {
		pmt[i] = 0xFF
	}
	pmt[0] = 0x47
	pmt[1] = 0x50 // PUSI=1, PID=0x1000
	pmt[2] = 0x00
	pmt[3] = 0x10
	pmt[4] = 0x00 // pointer_field
	secLen := 9 + len(streams)*5 + 4
	pmt[5] = 0x02
	pmt[6] = 0xB0 | byte((secLen>>8)&0x0F)
	pmt[7] = byte(secLen & 0xFF)
	pmt[8], pmt[9] = 0x00, 0x01   // program_number
	pmt[10] = 0xC1                // current_next=1
	pmt[11], pmt[12] = 0x00, 0x00 // section numbers
	pmt[13], pmt[14] = 0xE1, 0x00 // PCR_PID
	pmt[15], pmt[16] = 0xF0, 0x00 // program_info_length = 0
	pos := 17
	for _, st := range streams {
		pmt[pos] = st.streamType
		pmt[pos+1] = 0xE0 | byte((st.pid>>8)&0x1F)
		pmt[pos+2] = byte(st.pid & 0xFF)
		pmt[pos+3] = 0xF0
		pmt[pos+4] = 0x00 // ES_info_length = 0
		pos += 5
	}
	pmtCRC := mpeg2CRC32(pmt[5:pos])
	pmt[pos] = byte(pmtCRC >> 24)
	pmt[pos+1] = byte(pmtCRC >> 16)
	pmt[pos+2] = byte(pmtCRC >> 8)
	pmt[pos+3] = byte(pmtCRC)
	out.Write(pmt)

	// 3) One payload packet for each elementary stream PID.
	for _, st := range streams {
		pkt := make([]byte, packetSize)
		pkt[0] = 0x47
		pkt[1] = 0x40 | byte((st.pid>>8)&0x1F)
		pkt[2] = byte(st.pid & 0xFF)
		pkt[3] = 0x10
		out.Write(pkt)
	}
	return out.Bytes()
}

func TestFirstHLSSegmentAudioOnlyPureGoTS(t *testing.T) {
	ff := FindFFmpeg("")
	fp := FindFFprobe("")
	if ff == "" || fp == "" {
		t.Skip("ffmpeg/ffprobe not installed")
	}
	dir := t.TempDir()

	// 1) Generate a real video+audio MPEG-TS segment.
	vaPath := filepath.Join(dir, "va.ts")
	cmdVA := exec.CommandContext(t.Context(), ff,
		"-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=25:duration=0.5",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.5",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-f", "mpegts", vaPath,
	)
	if out, err := cmdVA.CombinedOutput(); err != nil {
		t.Fatalf("generate video+audio ts: %v (%s)", err, string(out))
	}

	// 2) Generate a real audio-only MPEG-TS segment.
	aoPath := filepath.Join(dir, "audio_only.ts")
	cmdAO := exec.CommandContext(t.Context(), ff,
		"-y", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.5",
		"-c:a", "aac", "-f", "mpegts", aoPath,
	)
	if out, err := cmdAO.CombinedOutput(); err != nil {
		t.Fatalf("generate audio-only ts: %v (%s)", err, string(out))
	}

	// 3) Generate a real SMPTE 302M (0x06 private data) audio-only MPEG-TS segment.
	s302Path := filepath.Join(dir, "s302m.ts")
	cmdS302 := exec.CommandContext(t.Context(), ff,
		"-y", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=0.5",
		"-ac", "2", "-c:a", "s302m", "-strict", "-2", "-f", "mpegts", s302Path,
	)
	if out, err := cmdS302.CombinedOutput(); err != nil {
		t.Fatalf("generate s302m audio-only ts: %v (%s)", err, string(out))
	}

	// 4) Build synthetic JPEG 2000 (0x21) + AAC (0x0F) MPEG-TS segment.
	j2kBytes := buildSyntheticMPEGTS([]struct {
		streamType byte
		pid        uint16
	}{
		{streamType: 0x21, pid: 0x0100}, // JPEG 2000 video
		{streamType: 0x0F, pid: 0x0101}, // AAC audio
	})
	if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(j2kBytes)); ok || audioOnly {
		t.Fatalf("JPEG 2000 + AAC must bail out conservatively (ok=false), got audioOnly=%v ok=%v", audioOnly, ok)
	}
	if err := os.WriteFile(filepath.Join(dir, "j2k_aac.ts"), j2kBytes, 0600); err != nil {
		t.Fatal(err)
	}
	s302File, err := os.Open(s302Path)
	if err != nil {
		t.Fatal(err)
	}
	s302AudioOnly, s302OK := inspectMPEGTSAudioOnly(s302File)
	_ = s302File.Close()
	if s302OK || s302AudioOnly {
		t.Fatalf("SMPTE 302M (0x06) must bail out conservatively (ok=false), got audioOnly=%v ok=%v", s302AudioOnly, s302OK)
	}

	// Use a real spy ffprobe executable script (not a nonexistent path that
	// FindFFprobe would skip) to prove ffprobe is NOT invoked on standard
	// H.264/AAC TS and IS invoked on JPEG 2000 + AAC and SMPTE 302M TS.
	if runtime.GOOS != "windows" {
		markerPath := filepath.Join(dir, "ffprobe.invoked")
		spyPath := filepath.Join(dir, "spy-ffprobe")
		script := "#!/bin/sh\n" +
			"printf '1' >> " + strconv.Quote(markerPath) + "\n" +
			"exec " + strconv.Quote(fp) + " \"$@\"\n"
		if err := os.WriteFile(spyPath, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}

		if firstHLSSegmentAudioOnly(t.Context(), spyPath, dir, "va.ts", false) {
			t.Fatal("video+audio TS misclassified as audio-only")
		}
		if !firstHLSSegmentAudioOnly(t.Context(), spyPath, dir, "audio_only.ts", false) {
			t.Fatal("audio-only TS not detected as audio-only")
		}
		if _, err := os.Stat(markerPath); err == nil {
			t.Fatal("spy ffprobe was unexpectedly invoked on standard H.264/AAC MPEG-TS")
		}

		// SMPTE 302M audio-only must fall back to ffprobe and return true.
		if !firstHLSSegmentAudioOnly(t.Context(), spyPath, dir, "s302m.ts", false) {
			t.Fatal("SMPTE 302M audio-only TS not detected via ffprobe fallback")
		}
		if _, err := os.Stat(markerPath); err != nil {
			t.Fatalf("expected spy ffprobe to be invoked for SMPTE 302M TS: %v", err)
		}

		// JPEG 2000 + AAC must fall back to ffprobe (use a stub spy returning video+audio).
		_ = os.Remove(markerPath)
		j2kSpyPath := filepath.Join(dir, "spy-ffprobe-j2k")
		j2kScript := "#!/bin/sh\n" +
			"printf '1' >> " + strconv.Quote(markerPath) + "\n" +
			"printf '{\"streams\":[{\"codec_type\":\"video\",\"nb_read_packets\":\"1\"},{\"codec_type\":\"audio\",\"nb_read_packets\":\"1\"}]}\\n'\n"
		if err := os.WriteFile(j2kSpyPath, []byte(j2kScript), 0700); err != nil {
			t.Fatal(err)
		}
		if firstHLSSegmentAudioOnly(t.Context(), j2kSpyPath, dir, "j2k_aac.ts", false) {
			t.Fatal("JPEG 2000 + AAC misclassified as audio-only")
		}
		if _, err := os.Stat(markerPath); err != nil {
			t.Fatalf("expected spy ffprobe to be invoked for JPEG 2000 + AAC TS: %v", err)
		}
	}

	// Verify pure-Go parser rejects malformed PMT with a trailing unconsumed byte
	// before CRC32 (must return ok=false and fall back to ffprobe).
	malformedPMT := buildSyntheticMPEGTS([]struct {
		streamType byte
		pid        uint16
	}{
		{streamType: 0x0F, pid: 0x0101}, // AAC audio
	})
	// Increment PMT section_length (bytes [188+6..188+7]) by 1 to leave 1 trailing byte before CRC32,
	// and recompute a valid CRC-32 so this specifically tests trailing-byte rejection.
	pmtSecLen := (int(malformedPMT[188+6]&0x0F) << 8) | int(malformedPMT[188+7])
	pmtSecLen++
	malformedPMT[188+6] = (malformedPMT[188+6] & 0xF0) | byte((pmtSecLen>>8)&0x0F)
	malformedPMT[188+7] = byte(pmtSecLen & 0xFF)
	pmtCRCOff := 188 + 5 + 3 + pmtSecLen - 4
	pmtCRC := mpeg2CRC32(malformedPMT[188+5 : pmtCRCOff])
	malformedPMT[pmtCRCOff] = byte(pmtCRC >> 24)
	malformedPMT[pmtCRCOff+1] = byte(pmtCRC >> 16)
	malformedPMT[pmtCRCOff+2] = byte(pmtCRC >> 8)
	malformedPMT[pmtCRCOff+3] = byte(pmtCRC)
	if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(malformedPMT)); ok || audioOnly {
		t.Fatalf("malformed PMT with trailing byte before CRC32 must bail out (ok=false), got audioOnly=%v ok=%v", audioOnly, ok)
	}
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(filepath.Join(dir, "malformed_pmt.ts"), malformedPMT, 0600); err != nil {
			t.Fatal(err)
		}
		markerPath := filepath.Join(dir, "ffprobe-malformed.invoked")
		stubSpy := filepath.Join(dir, "spy-ffprobe-malformed")
		stubScript := "#!/bin/sh\n" +
			"printf '1' >> " + strconv.Quote(markerPath) + "\n" +
			"printf '{\"streams\":[{\"codec_type\":\"audio\",\"nb_read_packets\":\"1\"}]}\\n'\n"
		if err := os.WriteFile(stubSpy, []byte(stubScript), 0700); err != nil {
			t.Fatal(err)
		}
		if !firstHLSSegmentAudioOnly(t.Context(), stubSpy, dir, "malformed_pmt.ts", false) {
			t.Fatal("malformed PMT fallback spy did not report audio-only")
		}
		if _, err := os.Stat(markerPath); err != nil {
			t.Fatalf("expected spy ffprobe to be invoked for malformed PMT: %v", err)
		}
	}

	// Verify real FFmpeg H.264+AAC and AAC-only segments pass CRC-32 and full-scan,
	// and that 1-bit PAT/PMT CRC flips and post-video corruptions all defer to ffprobe.
	vaBytes, err := os.ReadFile(vaPath)
	if err != nil {
		t.Fatal(err)
	}
	aoBytes, err := os.ReadFile(aoPath)
	if err != nil {
		t.Fatal(err)
	}
	if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(vaBytes)); audioOnly || !ok {
		t.Fatalf("real FFmpeg va.ts: got (audioOnly=%v, ok=%v), want (false, true)", audioOnly, ok)
	}
	if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(aoBytes)); !audioOnly || !ok {
		t.Fatalf("real FFmpeg audio_only.ts: got (audioOnly=%v, ok=%v), want (true, true)", audioOnly, ok)
	}

	locatePSICRC := func(ts []byte) (patCRCOff, pmtCRCOff int, pmtPID uint16) {
		t.Helper()
		patCRCOff, pmtCRCOff = -1, -1
		for off := 0; off+188 <= len(ts); off += 188 {
			pkt := ts[off : off+188]
			pid := (uint16(pkt[1]&0x1F) << 8) | uint16(pkt[2])
			pusi := (pkt[1] & 0x40) != 0
			if !pusi {
				continue
			}
			afc := (pkt[3] >> 4) & 0x03
			payloadStart := 4
			if afc == 3 {
				payloadStart = 5 + int(pkt[4])
			}
			pos := payloadStart + 1 + int(pkt[payloadStart])
			secLen := (int(pkt[pos+1]&0x0F) << 8) | int(pkt[pos+2])
			if pid == 0x0000 && patCRCOff < 0 {
				patCRCOff = off + pos + 3 + secLen - 4
				secEnd := pos + 3 + secLen - 4
				for i := pos + 8; i < secEnd; i += 4 {
					progNum := (uint16(pkt[i]) << 8) | uint16(pkt[i+1])
					if progNum != 0 {
						pmtPID = (uint16(pkt[i+2]&0x1F) << 8) | uint16(pkt[i+3])
						break
					}
				}
			} else if pmtPID != 0 && pid == pmtPID && pmtCRCOff < 0 {
				pmtCRCOff = off + pos + 3 + secLen - 4
				break
			}
		}
		if patCRCOff < 0 || pmtCRCOff < 0 || pmtPID == 0 {
			t.Fatalf("failed to locate PAT/PMT CRC offsets (pat=%d pmt=%d pid=0x%x)", patCRCOff, pmtCRCOff, pmtPID)
		}
		return patCRCOff, pmtCRCOff, pmtPID
	}

	aoPatCRC, aoPmtCRC, _ := locatePSICRC(aoBytes)
	vaPatCRC, vaPmtCRC, vaPMTPID := locatePSICRC(vaBytes)

	// Build a later malformed PMT packet targeting va.ts's actual PMT PID.
	makeLaterPMTPacket := func(pid uint16, streamType byte, trailingByte bool, badCRC bool) []byte {
		pkt := make([]byte, 188)
		for i := range pkt {
			pkt[i] = 0xFF
		}
		pkt[0] = 0x47
		pkt[1] = 0x40 | byte((pid>>8)&0x1F)
		pkt[2] = byte(pid & 0xFF)
		pkt[3] = 0x10
		pkt[4] = 0x00
		secLen := 9 + 5 + 4
		if trailingByte {
			secLen++
		}
		pkt[5] = 0x02
		pkt[6] = 0xB0 | byte((secLen>>8)&0x0F)
		pkt[7] = byte(secLen & 0xFF)
		pkt[8], pkt[9] = 0x00, 0x01
		pkt[10] = 0xC1
		pkt[11], pkt[12] = 0x00, 0x00
		pkt[13], pkt[14] = 0xE1, 0x00
		pkt[15], pkt[16] = 0xF0, 0x00
		pkt[17] = streamType
		pkt[18], pkt[19] = 0xE1, 0x01
		pkt[20], pkt[21] = 0xF0, 0x00
		crcOff := 5 + 3 + secLen - 4
		crc := mpeg2CRC32(pkt[5:crcOff])
		if badCRC {
			crc ^= 1
		}
		pkt[crcOff] = byte(crc >> 24)
		pkt[crcOff+1] = byte(crc >> 16)
		pkt[crcOff+2] = byte(crc >> 8)
		pkt[crcOff+3] = byte(crc)
		return pkt
	}

	makeLaterBadPAT := func() []byte {
		pkt := slices.Clone(vaBytes[:188])
		// Copy the first PAT packet from va.ts (flipping 1 bit in its CRC).
		patOff := (vaPatCRC / 188) * 188
		copy(pkt, vaBytes[patOff:patOff+188])
		pkt[vaPatCRC-patOff] ^= 0x01
		return pkt
	}

	scrambledPkt := make([]byte, 188)
	scrambledPkt[0] = 0x47
	scrambledPkt[1] = 0x01
	scrambledPkt[2] = 0x02
	scrambledPkt[3] = 0x10 | 0x80 // scrambling control = 10

	teiPkt := make([]byte, 188)
	teiPkt[0] = 0x47
	teiPkt[1] = 0x81 // transport_error_indicator = 1
	teiPkt[2] = 0x02
	teiPkt[3] = 0x10

	type corruptCase struct {
		name      string
		data      []byte
		wantAudio bool
	}
	aoBadPat := slices.Clone(aoBytes)
	aoBadPat[aoPatCRC+3] ^= 0x01
	aoBadPmt := slices.Clone(aoBytes)
	aoBadPmt[aoPmtCRC+3] ^= 0x01
	vaBadPat := slices.Clone(vaBytes)
	vaBadPat[vaPatCRC+3] ^= 0x01
	vaBadPmt := slices.Clone(vaBytes)
	vaBadPmt[vaPmtCRC+3] ^= 0x01

	cases := []corruptCase{
		{name: "ao_bad_pat_crc.ts", data: aoBadPat, wantAudio: true},
		{name: "ao_bad_pmt_crc.ts", data: aoBadPmt, wantAudio: true},
		{name: "va_bad_pat_crc.ts", data: vaBadPat, wantAudio: false},
		{name: "va_bad_pmt_crc.ts", data: vaBadPmt, wantAudio: false},
		{name: "va_later_bad_pat.ts", data: append(slices.Clone(vaBytes), makeLaterBadPAT()...), wantAudio: false},
		{name: "va_later_bad_pmt_crc.ts", data: append(slices.Clone(vaBytes), makeLaterPMTPacket(vaPMTPID, 0x0F, false, true)...), wantAudio: false},
		{name: "va_later_bad_pmt_trailing.ts", data: append(slices.Clone(vaBytes), makeLaterPMTPacket(vaPMTPID, 0x0F, true, false)...), wantAudio: false},
		{name: "va_later_unknown_stream.ts", data: append(slices.Clone(vaBytes), makeLaterPMTPacket(vaPMTPID, 0x06, false, false)...), wantAudio: false},
		{name: "va_later_scrambled.ts", data: append(slices.Clone(vaBytes), scrambledPkt...), wantAudio: false},
		{name: "va_later_tei.ts", data: append(slices.Clone(vaBytes), teiPkt...), wantAudio: false},
		{name: "va_truncated_tail.ts", data: slices.Clone(vaBytes[:len(vaBytes)-10]), wantAudio: false},
	}

	for _, tc := range cases {
		if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(tc.data)); ok || audioOnly {
			t.Fatalf("%s: expected inspectMPEGTSAudioOnly=(false, false), got (%v, %v)", tc.name, audioOnly, ok)
		}
		if runtime.GOOS != "windows" {
			if err := os.WriteFile(filepath.Join(dir, tc.name), tc.data, 0600); err != nil {
				t.Fatal(err)
			}
			markerPath := filepath.Join(dir, tc.name+".invoked")
			spyPath := filepath.Join(dir, "spy-"+tc.name)
			script := "#!/bin/sh\n" +
				"printf '1' >> " + strconv.Quote(markerPath) + "\n" +
				"exec " + strconv.Quote(fp) + " \"$@\"\n"
			if err := os.WriteFile(spyPath, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			gotAudio := firstHLSSegmentAudioOnly(t.Context(), spyPath, dir, tc.name, false)
			if _, err := os.Stat(markerPath); err != nil {
				t.Fatalf("%s: expected spy ffprobe to be invoked: %v", tc.name, err)
			}
			if gotAudio != tc.wantAudio {
				t.Fatalf("%s: firstHLSSegmentAudioOnly via ffprobe = %v, want %v", tc.name, gotAudio, tc.wantAudio)
			}
		}
	}

	// Verify pure-Go parser rejects non-TS bytes (signaling ffprobe fallback).
	if err := os.WriteFile(filepath.Join(dir, "not_ts.bin"), []byte("ftypisom\x00\x00\x02\x00"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(dir, "not_ts.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, ok := inspectMPEGTSAudioOnly(f); ok {
		t.Fatal("expected inspectMPEGTSAudioOnly ok=false for non-TS fMP4 bytes")
	}
}

func TestInspectMPEGTSAudioOnlyStrictCRCAndFullScan(t *testing.T) {
	// Standard ISO/IEC 13818-1 Annex A MPEG-2 CRC-32 check value for "123456789".
	if got := mpeg2CRC32([]byte("123456789")); got != 0x0376E6E7 {
		t.Fatalf("mpeg2CRC32(\"123456789\") = 0x%08X, want 0x0376E6E7", got)
	}

	vaStreams := []struct {
		streamType byte
		pid        uint16
	}{
		{streamType: 0x1B, pid: 0x0100}, // H.264
		{streamType: 0x0F, pid: 0x0101}, // AAC
	}
	aoStreams := []struct {
		streamType byte
		pid        uint16
	}{
		{streamType: 0x0F, pid: 0x0101}, // AAC
	}

	validVA := buildSyntheticMPEGTS(vaStreams)
	validAO := buildSyntheticMPEGTS(aoStreams)

	if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(validVA)); audioOnly || !ok {
		t.Fatalf("valid synthetic H.264+AAC: got (%v, %v), want (false, true)", audioOnly, ok)
	}
	if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(validAO)); !audioOnly || !ok {
		t.Fatalf("valid synthetic AAC-only: got (%v, %v), want (true, true)", audioOnly, ok)
	}

	// 1-bit flip in PAT CRC and PMT CRC for both AAC-only and H.264+AAC.
	for _, tc := range []struct {
		name string
		base []byte
		off  int
	}{
		{"ao_pat_crc_flip", validAO, 20},
		{"ao_pmt_crc_flip", validAO, 188 + 25},
		{"va_pat_crc_flip", validVA, 20},
		{"va_pmt_crc_flip", validVA, 188 + 30},
	} {
		corrupt := slices.Clone(tc.base)
		corrupt[tc.off] ^= 0x01
		if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(corrupt)); ok || audioOnly {
			t.Fatalf("%s: expected (false, false), got (%v, %v)", tc.name, audioOnly, ok)
		}
	}

	// section_syntax_indicator == 0 on PAT or PMT (even with recomputed valid CRC).
	for _, tc := range []struct {
		name      string
		pktOffset int
		secEnd    int
	}{
		{"pat_ssi_zero", 0, 17},
		{"pmt_ssi_zero", 188, 22},
	} {
		corrupt := slices.Clone(validAO)
		corrupt[tc.pktOffset+6] &^= 0x80
		crc := mpeg2CRC32(corrupt[tc.pktOffset+5 : tc.pktOffset+tc.secEnd])
		corrupt[tc.pktOffset+tc.secEnd] = byte(crc >> 24)
		corrupt[tc.pktOffset+tc.secEnd+1] = byte(crc >> 16)
		corrupt[tc.pktOffset+tc.secEnd+2] = byte(crc >> 8)
		corrupt[tc.pktOffset+tc.secEnd+3] = byte(crc)
		if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(corrupt)); ok || audioOnly {
			t.Fatalf("%s: expected (false, false), got (%v, %v)", tc.name, audioOnly, ok)
		}
	}

	// Helper to append a single 188-byte packet after a valid H.264+AAC segment
	// (after the video PID packet has already been observed) to verify full-scan.
	makePkt := func(b1, b2, b3, b4 byte) []byte {
		p := make([]byte, 188)
		p[0] = 0x47
		p[1] = b1
		p[2] = b2
		p[3] = b3
		p[4] = b4
		return p
	}

	// Malformed later PAT (bad CRC) and PMT (bad CRC, trailing byte, unknown stream type).
	laterBadPAT := slices.Clone(validVA[:188])
	laterBadPAT[20] ^= 0x80

	laterBadPMTCrc := slices.Clone(validVA[188 : 2*188])
	laterBadPMTCrc[30] ^= 0x80

	laterTrailingPMT := slices.Clone(validAO[188 : 2*188])
	tSecLen := (int(laterTrailingPMT[6]&0x0F) << 8) | int(laterTrailingPMT[7])
	tSecLen++
	laterTrailingPMT[6] = (laterTrailingPMT[6] & 0xF0) | byte((tSecLen>>8)&0x0F)
	laterTrailingPMT[7] = byte(tSecLen & 0xFF)
	tCRCOff := 5 + 3 + tSecLen - 4
	tCRC := mpeg2CRC32(laterTrailingPMT[5:tCRCOff])
	laterTrailingPMT[tCRCOff] = byte(tCRC >> 24)
	laterTrailingPMT[tCRCOff+1] = byte(tCRC >> 16)
	laterTrailingPMT[tCRCOff+2] = byte(tCRC >> 8)
	laterTrailingPMT[tCRCOff+3] = byte(tCRC)

	laterUnknownPMT := buildSyntheticMPEGTS([]struct {
		streamType byte
		pid        uint16
	}{
		{streamType: 0x06, pid: 0x0102},
	})[188 : 2*188]

	postVideoCases := []struct {
		name string
		data []byte
	}{
		{"later_pat_continuation_no_pusi", append(slices.Clone(validVA), makePkt(0x00, 0x00, 0x10, 0x00)...)},
		{"later_pmt_continuation_no_pusi", append(slices.Clone(validVA), makePkt(0x10, 0x00, 0x10, 0x00)...)},
		{"later_pat_nonzero_pointer_field", append(slices.Clone(validVA), makePkt(0x40, 0x00, 0x10, 0x01)...)},
		{"later_pmt_nonzero_pointer_field", append(slices.Clone(validVA), makePkt(0x50, 0x00, 0x10, 0x01)...)},
		{"later_reserved_afc_0", append(slices.Clone(validVA), makePkt(0x01, 0x01, 0x00, 0x00)...)},
		{"later_invalid_afc3_overflow", append(slices.Clone(validVA), makePkt(0x01, 0x01, 0x30, 183)...)},
		{"later_bad_pat_crc", append(slices.Clone(validVA), laterBadPAT...)},
		{"later_bad_pmt_crc", append(slices.Clone(validVA), laterBadPMTCrc...)},
		{"later_pmt_trailing_byte", append(slices.Clone(validVA), laterTrailingPMT...)},
		{"later_pmt_unknown_stream", append(slices.Clone(validVA), laterUnknownPMT...)},
		{"later_scrambled_packet", append(slices.Clone(validVA), makePkt(0x01, 0x01, 0x90, 0x00)...)},
		{"later_tei_packet", append(slices.Clone(validVA), makePkt(0x81, 0x01, 0x10, 0x00)...)},
		{"partial_final_trailing_packet", slices.Clone(validVA[:len(validVA)-7])},
	}

	for _, tc := range postVideoCases {
		if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(tc.data)); ok || audioOnly {
			t.Fatalf("%s: expected (false, false), got (%v, %v)", tc.name, audioOnly, ok)
		}
	}
}

func TestInspectMPEGTSAudioOnlyR4CompliancePureGo(t *testing.T) {
	aoStreams := []struct {
		streamType byte
		pid        uint16
	}{
		{streamType: 0x0F, pid: 0x0101}, // AAC
	}
	validAO := buildSyntheticMPEGTS(aoStreams)
	if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(validAO)); !audioOnly || !ok {
		t.Fatalf("valid synthetic AAC-only: got (%v, %v), want (true, true)", audioOnly, ok)
	}

	// Helper to build a valid single-packet PAT advertising the given (progNum, pmtPID) pairs.
	makePAT := func(entries []struct {
		progNum uint16
		pmtPID  uint16
	}) []byte {
		pkt := make([]byte, 188)
		for i := range pkt {
			pkt[i] = 0xFF
		}
		pkt[0] = 0x47
		pkt[1] = 0x40
		pkt[2] = 0x00
		pkt[3] = 0x10
		pkt[4] = 0x00 // pointer_field
		secLen := 5 + len(entries)*4 + 4
		pkt[5] = 0x00 // table_id = PAT
		pkt[6] = 0xB0 | byte((secLen>>8)&0x0F)
		pkt[7] = byte(secLen & 0xFF)
		pkt[8], pkt[9] = 0x00, 0x01 // transport_stream_id
		pkt[10] = 0xC1              // current_next_indicator=1
		pkt[11], pkt[12] = 0x00, 0x00
		off := 13
		for _, e := range entries {
			pkt[off] = byte(e.progNum >> 8)
			pkt[off+1] = byte(e.progNum)
			pkt[off+2] = 0xE0 | byte((e.pmtPID>>8)&0x1F)
			pkt[off+3] = byte(e.pmtPID)
			off += 4
		}
		crc := mpeg2CRC32(pkt[5:off])
		pkt[off] = byte(crc >> 24)
		pkt[off+1] = byte(crc >> 16)
		pkt[off+2] = byte(crc >> 8)
		pkt[off+3] = byte(crc)
		return pkt
	}

	// 1a) PAT with 0 non-zero programs (NIT-only entry program_number=0) must be rejected.
	nitOnlyTS := append(makePAT([]struct {
		progNum uint16
		pmtPID  uint16
	}{{progNum: 0, pmtPID: 0x0010}}), validAO[188:]...)
	if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(nitOnlyTS)); ok || audioOnly {
		t.Fatalf("PAT with 0 non-zero programs: got (%v, %v), want (false, false)", audioOnly, ok)
	}

	// 1b) Two-program PAT (prog 1 -> 0x1000, prog 2 -> 0x1001) where only prog 2's PMT (0x1001)
	// is present and prog 1's PMT (0x1000) is missing must be rejected.
	twoProgPAT := makePAT([]struct {
		progNum uint16
		pmtPID  uint16
	}{
		{progNum: 1, pmtPID: 0x1000},
		{progNum: 2, pmtPID: 0x1001},
	})
	pmtProg2 := slices.Clone(validAO[188 : 2*188])
	pmtProg2[1] = 0x40 | 0x10
	pmtProg2[2] = 0x01 // PID 0x1001
	pmtProg2[8], pmtProg2[9] = 0x00, 0x02
	pmtProg2SecLen := (int(pmtProg2[6]&0x0F) << 8) | int(pmtProg2[7])
	pmtProg2CRCOff := 5 + 3 + pmtProg2SecLen - 4
	pmtProg2CRC := mpeg2CRC32(pmtProg2[5:pmtProg2CRCOff])
	pmtProg2[pmtProg2CRCOff] = byte(pmtProg2CRC >> 24)
	pmtProg2[pmtProg2CRCOff+1] = byte(pmtProg2CRC >> 16)
	pmtProg2[pmtProg2CRCOff+2] = byte(pmtProg2CRC >> 8)
	pmtProg2[pmtProg2CRCOff+3] = byte(pmtProg2CRC)

	missingProg1PMT := append(slices.Clone(twoProgPAT), pmtProg2...)
	missingProg1PMT = append(missingProg1PMT, validAO[2*188:]...)
	if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(missingProg1PMT)); ok || audioOnly {
		t.Fatalf("2-program TS with missing prog 1 PMT: got (%v, %v), want (false, false)", audioOnly, ok)
	}

	// 2) AAC-only TS whose PMT program_number is changed from 1 to 2 (CRC recomputed)
	// while PAT still advertises program 1 must be rejected.
	mismatchedProgPMT := slices.Clone(validAO)
	mismatchedProgPMT[188+8] = 0x00
	mismatchedProgPMT[188+9] = 0x02
	mSecLen := (int(mismatchedProgPMT[188+6]&0x0F) << 8) | int(mismatchedProgPMT[188+7])
	mCRCOff := 188 + 5 + 3 + mSecLen - 4
	mCRC := mpeg2CRC32(mismatchedProgPMT[188+5 : mCRCOff])
	mismatchedProgPMT[mCRCOff] = byte(mCRC >> 24)
	mismatchedProgPMT[mCRCOff+1] = byte(mCRC >> 16)
	mismatchedProgPMT[mCRCOff+2] = byte(mCRC >> 8)
	mismatchedProgPMT[mCRCOff+3] = byte(mCRC)
	if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(mismatchedProgPMT)); ok || audioOnly {
		t.Fatalf("PMT program_number mismatch (2 vs PAT 1): got (%v, %v), want (false, false)", audioOnly, ok)
	}

	// 3) Stacked second PAT section or stacked second PMT section after first CRC
	// (both with valid CRC and with bit 0 flipped in copy's CRC) must be rejected.
	stackSection := func(base []byte, pktOff int, flipCopyCRC bool) []byte {
		out := slices.Clone(base)
		secLen := (int(out[pktOff+6]&0x0F) << 8) | int(out[pktOff+7])
		secTotal := 3 + secLen
		first := out[pktOff+5 : pktOff+5+secTotal]
		dstOff := pktOff + 5 + secTotal
		copy(out[dstOff:dstOff+secTotal], first)
		if flipCopyCRC {
			out[dstOff+secTotal-1] ^= 0x01
		}
		return out
	}
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"stacked_pat_valid_crc", stackSection(validAO, 0, false)},
		{"stacked_pat_bad_crc", stackSection(validAO, 0, true)},
		{"stacked_pmt_valid_crc", stackSection(validAO, 188, false)},
		{"stacked_pmt_bad_crc", stackSection(validAO, 188, true)},
	} {
		if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(tc.data)); ok || audioOnly {
			t.Fatalf("%s: got (%v, %v), want (false, false)", tc.name, audioOnly, ok)
		}
	}

	// 4) Adaptation-only packet (afc == 2): pkt[4] == 183 is valid; 182, 184, 255 must be rejected.
	makeAFC2 := func(afl byte) []byte {
		p := make([]byte, 188)
		for i := range p {
			p[i] = 0xFF
		}
		p[0] = 0x47
		p[1] = 0x01
		p[2] = 0x01
		p[3] = 0x20 // afc = 2 (adaptation field only, no payload)
		p[4] = afl
		return p
	}
	withValidAFC2 := append(slices.Clone(validAO), makeAFC2(183)...)
	if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(withValidAFC2)); !audioOnly || !ok {
		t.Fatalf("valid afc=2 (afl=183): got (%v, %v), want (true, true)", audioOnly, ok)
	}
	for _, badAFL := range []byte{182, 184, 255} {
		withBadAFC2 := append(slices.Clone(validAO), makeAFC2(badAFL)...)
		if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(withBadAFC2)); ok || audioOnly {
			t.Fatalf("invalid afc=2 (afl=%d): got (%v, %v), want (false, false)", badAFL, audioOnly, ok)
		}
	}
}

func TestInspectMPEGTSAudioOnlyR4ComplianceFFmpegAndSpyFFprobe(t *testing.T) {
	ff := FindFFmpeg("")
	fp := FindFFprobe("")
	if ff == "" || fp == "" {
		t.Skip("ffmpeg/ffprobe not installed")
	}
	dir := t.TempDir()

	// 1) Two-program FFmpeg TS: program 1 = H.264+AAC (PMT 0x1000), program 2 = AAC (PMT 0x1001).
	twoProgPath := filepath.Join(dir, "two_prog.ts")
	cmdTwo := exec.CommandContext(t.Context(), ff,
		"-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=10:duration=0.5",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.5",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=0.5",
		"-map", "0:v", "-map", "1:a", "-map", "2:a",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a", "aac",
		"-program", "program_num=1:st=0:st=1",
		"-program", "program_num=2:st=2",
		"-f", "mpegts", twoProgPath,
	)
	if out, err := cmdTwo.CombinedOutput(); err != nil {
		t.Fatalf("generate two-program ts: %v (%s)", err, string(out))
	}
	twoProgBytes, err := os.ReadFile(twoProgPath)
	if err != nil {
		t.Fatal(err)
	}
	// Strip all PID 0x1000 (program 1 PMT) packets while leaving PAT, program 2 PMT (0x1001),
	// and all elementary stream packets intact.
	strippedTwoProg := make([]byte, 0, len(twoProgBytes))
	strippedCount := 0
	for off := 0; off+188 <= len(twoProgBytes); off += 188 {
		pkt := twoProgBytes[off : off+188]
		pid := (uint16(pkt[1]&0x1F) << 8) | uint16(pkt[2])
		if pid == 0x1000 {
			strippedCount++
			continue
		}
		strippedTwoProg = append(strippedTwoProg, pkt...)
	}
	if strippedCount == 0 {
		t.Fatal("expected at least one PID 0x1000 packet in two-program FFmpeg TS")
	}

	// 2) AAC-only FFmpeg TS for program_number mismatch, stacked PSI sections, and afc=2 tests.
	aoPath := filepath.Join(dir, "ao.ts")
	cmdAO := exec.CommandContext(t.Context(), ff,
		"-y", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.5",
		"-c:a", "aac", "-f", "mpegts", aoPath,
	)
	if out, err := cmdAO.CombinedOutput(); err != nil {
		t.Fatalf("generate audio-only ts: %v (%s)", err, string(out))
	}
	aoBytes, err := os.ReadFile(aoPath)
	if err != nil {
		t.Fatal(err)
	}

	// Locate first PAT and PMT packet offsets & section positions in aoBytes.
	patPktOff, pmtPktOff := -1, -1
	patPos, pmtPos := -1, -1
	var pmtPID uint16
	for off := 0; off+188 <= len(aoBytes); off += 188 {
		pkt := aoBytes[off : off+188]
		pid := (uint16(pkt[1]&0x1F) << 8) | uint16(pkt[2])
		if (pkt[1] & 0x40) == 0 {
			continue
		}
		afc := (pkt[3] >> 4) & 0x03
		payloadStart := 4
		if afc == 3 {
			payloadStart = 5 + int(pkt[4])
		}
		pos := payloadStart + 1 + int(pkt[payloadStart])
		secLen := (int(pkt[pos+1]&0x0F) << 8) | int(pkt[pos+2])
		if pid == 0x0000 && patPktOff < 0 {
			patPktOff, patPos = off, pos
			secEnd := pos + 3 + secLen - 4
			for i := pos + 8; i < secEnd; i += 4 {
				progNum := (uint16(pkt[i]) << 8) | uint16(pkt[i+1])
				if progNum != 0 {
					pmtPID = (uint16(pkt[i+2]&0x1F) << 8) | uint16(pkt[i+3])
					break
				}
			}
		} else if pmtPID != 0 && pid == pmtPID && pmtPktOff < 0 {
			pmtPktOff, pmtPos = off, pos
			break
		}
	}
	if patPktOff < 0 || pmtPktOff < 0 {
		t.Fatalf("failed to locate PAT/PMT in ao.ts (pat=%d pmt=%d)", patPktOff, pmtPktOff)
	}

	// Mutate PMT program_number from 1 to 2 (recomputing CRC).
	aoProgMismatch := slices.Clone(aoBytes)
	{
		pkt := aoProgMismatch[pmtPktOff : pmtPktOff+188]
		secLen := (int(pkt[pmtPos+1]&0x0F) << 8) | int(pkt[pmtPos+2])
		pkt[pmtPos+3] = 0x00
		pkt[pmtPos+4] = 0x02
		crcOff := pmtPos + 3 + secLen - 4
		crc := mpeg2CRC32(pkt[pmtPos:crcOff])
		pkt[crcOff] = byte(crc >> 24)
		pkt[crcOff+1] = byte(crc >> 16)
		pkt[crcOff+2] = byte(crc >> 8)
		pkt[crcOff+3] = byte(crc)
	}

	// Helper to stack a copy of the PSI section immediately after its CRC.
	stackPSISection := func(base []byte, pktOff, pos int, flipCopyCRC bool) []byte {
		out := slices.Clone(base)
		pkt := out[pktOff : pktOff+188]
		secLen := (int(pkt[pos+1]&0x0F) << 8) | int(pkt[pos+2])
		secTotal := 3 + secLen
		dst := pos + secTotal
		copy(pkt[dst:dst+secTotal], pkt[pos:pos+secTotal])
		if flipCopyCRC {
			pkt[dst+secTotal-1] ^= 0x01
		}
		return out
	}

	makeAFC2 := func(afl byte) []byte {
		p := make([]byte, 188)
		for i := range p {
			p[i] = 0xFF
		}
		p[0] = 0x47
		p[1] = 0x01
		p[2] = 0x00
		p[3] = 0x20 // afc = 2
		p[4] = afl
		return p
	}

	// Valid afc == 2 with pkt[4] == 183 must still be accepted on the fast path (no ffprobe).
	aoValidAFC2 := append(slices.Clone(aoBytes), makeAFC2(183)...)
	if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(aoValidAFC2)); !audioOnly || !ok {
		t.Fatalf("real FFmpeg ao.ts + valid afc=2 (183): got (%v, %v), want (true, true)", audioOnly, ok)
	}
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(filepath.Join(dir, "ao_valid_afc2.ts"), aoValidAFC2, 0600); err != nil {
			t.Fatal(err)
		}
		markerPath := filepath.Join(dir, "ao_valid_afc2.invoked")
		spyPath := filepath.Join(dir, "spy-valid-afc2")
		script := "#!/bin/sh\n" +
			"printf '1' >> " + strconv.Quote(markerPath) + "\n" +
			"exec " + strconv.Quote(fp) + " \"$@\"\n"
		if err := os.WriteFile(spyPath, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		if !firstHLSSegmentAudioOnly(t.Context(), spyPath, dir, "ao_valid_afc2.ts", false) {
			t.Fatal("ao_valid_afc2.ts: expected audio-only=true")
		}
		if _, err := os.Stat(markerPath); err == nil {
			t.Fatal("ao_valid_afc2.ts: spy ffprobe was unexpectedly invoked for valid afc=2 (183)")
		}
	}

	cases := []struct {
		name      string
		data      []byte
		wantAudio bool
	}{
		{name: "two_prog_stripped_pmt_0x1000.ts", data: strippedTwoProg, wantAudio: false},
		{name: "ao_pmt_prognum_mismatch.ts", data: aoProgMismatch, wantAudio: true},
		{name: "ao_stacked_pat_valid_crc.ts", data: stackPSISection(aoBytes, patPktOff, patPos, false), wantAudio: true},
		{name: "ao_stacked_pat_bad_crc.ts", data: stackPSISection(aoBytes, patPktOff, patPos, true), wantAudio: true},
		{name: "ao_stacked_pmt_valid_crc.ts", data: stackPSISection(aoBytes, pmtPktOff, pmtPos, false), wantAudio: true},
		{name: "ao_stacked_pmt_bad_crc.ts", data: stackPSISection(aoBytes, pmtPktOff, pmtPos, true), wantAudio: true},
		{name: "ao_afc2_afl_182.ts", data: append(slices.Clone(aoBytes), makeAFC2(182)...), wantAudio: true},
		{name: "ao_afc2_afl_184.ts", data: append(slices.Clone(aoBytes), makeAFC2(184)...), wantAudio: true},
		{name: "ao_afc2_afl_255.ts", data: append(slices.Clone(aoBytes), makeAFC2(255)...), wantAudio: true},
	}

	for _, tc := range cases {
		if audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(tc.data)); ok || audioOnly {
			t.Fatalf("%s: expected inspectMPEGTSAudioOnly=(false, false), got (%v, %v)", tc.name, audioOnly, ok)
		}
		if runtime.GOOS != "windows" {
			if err := os.WriteFile(filepath.Join(dir, tc.name), tc.data, 0600); err != nil {
				t.Fatal(err)
			}
			markerPath := filepath.Join(dir, tc.name+".invoked")
			spyPath := filepath.Join(dir, "spy-"+tc.name)
			script := "#!/bin/sh\n" +
				"printf '1' >> " + strconv.Quote(markerPath) + "\n" +
				"exec " + strconv.Quote(fp) + " \"$@\"\n"
			if err := os.WriteFile(spyPath, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			gotAudio := firstHLSSegmentAudioOnly(t.Context(), spyPath, dir, tc.name, false)
			if _, err := os.Stat(markerPath); err != nil {
				t.Fatalf("%s: expected spy ffprobe to be invoked: %v", tc.name, err)
			}
			if gotAudio != tc.wantAudio {
				t.Fatalf("%s: firstHLSSegmentAudioOnly via ffprobe = %v, want %v", tc.name, gotAudio, tc.wantAudio)
			}
		}
	}
}

func TestBuildFFmpegHLSArgsNetworkTimeoutsInitTimeAndFrameInterp(t *testing.T) {
	// 1) Live direct HTTP + SecondOpen: -rw_timeout 15000000, -reconnect_streamed 1,
	//    -reconnect_on_http_error 5xx, -hls_init_time 0.6.
	liveArgs := BuildFFmpegHLSArgs(StreamOptions{
		URL:        "http://iptv.example/live/1.ts",
		SecondOpen: true,
	}, "http://iptv.example/live/1.ts", "seg_%05d.ts", "index.m3u8", false)

	if v, ok := zapArgPair(liveArgs, "-rw_timeout"); !ok || v != "15000000" {
		t.Fatalf("live HTTP -rw_timeout = (%q, %v), want (15000000, true)", v, ok)
	}
	if v, ok := zapArgPair(liveArgs, "-reconnect_on_http_error"); !ok || v != "5xx" {
		t.Fatalf("live HTTP -reconnect_on_http_error = (%q, %v), want (5xx, true)", v, ok)
	}
	if v, ok := zapArgPair(liveArgs, "-reconnect_streamed"); !ok || v != "1" {
		t.Fatalf("live HTTP -reconnect_streamed = (%q, %v), want (1, true)", v, ok)
	}
	if v, ok := zapArgPair(liveArgs, "-hls_init_time"); !ok || v != "0.6" {
		t.Fatalf("live SecondOpen -hls_init_time = (%q, %v), want (0.6, true)", v, ok)
	}

	// 2) Finite direct HTTP: -rw_timeout 15000000, -reconnect_on_http_error 5xx,
	//    NO -reconnect_streamed (preserves byte-range resume).
	finiteArgs := BuildFFmpegHLSArgs(StreamOptions{
		URL:      "http://vod.example/movie.mp4",
		IsFinite: true,
	}, "http://vod.example/movie.mp4", "seg_%05d.ts", "index.m3u8", false)

	if v, ok := zapArgPair(finiteArgs, "-rw_timeout"); !ok || v != "15000000" {
		t.Fatalf("finite HTTP -rw_timeout = (%q, %v), want (15000000, true)", v, ok)
	}
	if v, ok := zapArgPair(finiteArgs, "-reconnect_on_http_error"); !ok || v != "5xx" {
		t.Fatalf("finite HTTP -reconnect_on_http_error = (%q, %v), want (5xx, true)", v, ok)
	}
	if slices.Contains(finiteArgs, "-reconnect_streamed") {
		t.Fatalf("finite HTTP must omit -reconnect_streamed, got %v", finiteArgs)
	}

	// 3) Proxied loopback HTTP: omits -rw_timeout (proxy owns upstream timeouts).
	proxiedArgs := BuildFFmpegHLSArgs(StreamOptions{
		URL: "http://iptv.example/live/1.ts",
	}, "http://127.0.0.1:9999/proxy/abc/stream.ts", "seg_%05d.ts", "index.m3u8", true)
	if slices.Contains(proxiedArgs, "-rw_timeout") {
		t.Fatalf("proxied loopback HTTP should not set -rw_timeout, got %v", proxiedArgs)
	}

	// 4) RTSP primary + RTSP fusion audio: -timeout 15000000.
	rtspArgs := BuildFFmpegHLSArgs(StreamOptions{
		URL:            "rtsp://cam.example/live",
		RTSPOverTCP:    true,
		FusionAudioURL: "rtsps://audio.example/feed",
	}, "rtsp://cam.example/live", "seg_%05d.ts", "index.m3u8", false)
	timeoutHits := 0
	for i := 0; i+1 < len(rtspArgs); i++ {
		if rtspArgs[i] == "-timeout" && rtspArgs[i+1] == "15000000" {
			timeoutHits++
		}
	}
	if timeoutHits != 2 {
		t.Fatalf("expected 2 RTSP -timeout 15000000 flags (primary + fusion), got %d in %v", timeoutHits, rtspArgs)
	}

	// 5) FrameInterp filter chain: yadif + framerate=fps=60.
	interpArgs := BuildFFmpegHLSArgs(StreamOptions{
		URL:         "http://iptv.example/live/1.ts",
		FrameInterp: true,
	}, "http://iptv.example/live/1.ts", "seg_%05d.ts", "index.m3u8", false)
	vf, ok := zapArgPair(interpArgs, "-vf")
	if !ok || vf != "yadif=mode=send_field:deint=interlaced,framerate=fps=60" {
		t.Fatalf("FrameInterp -vf = (%q, %v), want yadif=mode=send_field:deint=interlaced,framerate=fps=60", vf, ok)
	}
}

func TestFFmpegFrameInterpDoublesProgressiveFramerate(t *testing.T) {
	ff := FindFFmpeg("")
	fp := FindFFprobe("")
	if ff == "" || fp == "" {
		t.Skip("ffmpeg/ffprobe not installed")
	}
	dir := t.TempDir()
	inPath := filepath.Join(dir, "prog25.mp4")
	outPath := filepath.Join(dir, "interp60.mp4")

	// Generate 1s of 25fps progressive video (25 frames).
	gen := exec.CommandContext(t.Context(), ff,
		"-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=25:duration=1",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", inPath,
	)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate progressive input: %v (%s)", err, string(out))
	}

	// Run exact FrameInterp -vf chain from BuildFFmpegHLSArgs.
	args := BuildFFmpegHLSArgs(StreamOptions{
		URL:         inPath,
		FrameInterp: true,
	}, inPath, "seg_%05d.ts", "index.m3u8", false)
	vf, ok := zapArgPair(args, "-vf")
	if !ok {
		t.Fatal("missing -vf in BuildFFmpegHLSArgs")
	}
	run := exec.CommandContext(t.Context(), ff,
		"-y", "-v", "error",
		"-i", inPath,
		"-vf", vf,
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", outPath,
	)
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("run FrameInterp filter: %v (%s)", err, string(out))
	}

	probe := exec.CommandContext(t.Context(), fp,
		"-v", "error",
		"-select_streams", "v:0",
		"-count_frames",
		"-show_entries", "stream=nb_read_frames",
		"-of", "default=noprint_wrappers=1:nokey=1",
		outPath,
	)
	out, err := probe.CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe frame count: %v (%s)", err, string(out))
	}
	frames, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("parse frame count %q: %v", string(out), err)
	}
	if frames < 50 || frames > 65 {
		t.Fatalf("FrameInterp progressive 25fps -> %d frames/sec, want ~60 (>=50 and <=65)", frames)
	}
}

func TestCatchupXtreamRetentionDaysCutoff(t *testing.T) {
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	ch := model.Channel{
		model.KeyURL:          "http://xtream.example:8080/live/user/pass/101.ts",
		model.KeyCatchup:      "xc",
		model.KeyStreamID:     "101",
		source.KeyCatchupDays: "3",
	}

	// Within 3-day window (2 days ago): playable.
	if got, ok := buildCatchupURLAt(ch, "", "", now.Add(-48*time.Hour), now.Add(-47*time.Hour), now, false); !ok || got == "" {
		t.Fatalf("2-day-old programme should be playable within 3-day retention, got (%q, %v)", got, ok)
	}
	// Exact cutoff boundary (72h ago): playable.
	if got, ok := buildCatchupURLAt(ch, "", "", now.Add(-72*time.Hour), now.Add(-71*time.Hour), now, false); !ok || got == "" {
		t.Fatalf("exact 3-day cutoff programme should be playable, got (%q, %v)", got, ok)
	}
	// Past 3-day window (72h + 1m ago): rejected.
	if got, ok := buildCatchupURLAt(ch, "", "", now.Add(-72*time.Hour-time.Minute), now.Add(-71*time.Hour), now, false); ok || got != "" {
		t.Fatalf("expired programme (3d+1m ago) must be rejected, got (%q, %v)", got, ok)
	}

	// Unset / zero / invalid catchup-days preserves existing behavior (no cutoff).
	for _, rawDays := range []string{"", "0", "-2", "invalid"} {
		chNoLimit := model.Channel{
			model.KeyURL:          ch[model.KeyURL],
			model.KeyCatchup:      "xc",
			model.KeyStreamID:     "101",
			source.KeyCatchupDays: rawDays,
		}
		if got, ok := buildCatchupURLAt(chNoLimit, "", "", now.Add(-14*24*time.Hour), now.Add(-14*24*time.Hour+time.Hour), now, false); !ok || got == "" {
			t.Fatalf("catchup-days=%q should not reject older programme, got (%q, %v)", rawDays, got, ok)
		}
	}
}

func TestFFmpegSecondOpen400msKeyframeTargetDurationNeverZero(t *testing.T) {
	// 1) Defense-in-depth playlist clamp unit check.
	clamped := annotateLocalHLSPlaylist("#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:0\n#EXTINF:0.4,\nseg_00000.ts\n", false)
	if strings.Contains(clamped, "#EXT-X-TARGETDURATION:0") {
		t.Fatalf("annotateLocalHLSPlaylist failed to clamp TARGETDURATION:0:\n%s", clamped)
	}
	if !strings.Contains(clamped, "#EXT-X-TARGETDURATION:1\n") {
		t.Fatalf("annotateLocalHLSPlaylist missing clamped TARGETDURATION:1:\n%s", clamped)
	}
	// Already-annotated CRLF playlist must still be clamped.
	alreadyAnnotated := "#EXTM3U\r\n" + localHLSAppMarker + "\r\n" + localHLSTypeMarker + " live\r\n#EXT-X-TARGETDURATION:0\r\n"
	clampedCRLF := annotateLocalHLSPlaylist(alreadyAnnotated, false)
	if !strings.Contains(clampedCRLF, "#EXT-X-TARGETDURATION:1\r\n") {
		t.Fatalf("annotateLocalHLSPlaylist failed to clamp CRLF TARGETDURATION:0:\n%q", clampedCRLF)
	}

	// 2) End-to-end FFmpeg 9.1 stream-copy live SecondOpen on 400ms-keyframe TS.
	ff := FindFFmpeg("")
	if ff == "" {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	srcTS := filepath.Join(dir, "live_400ms_kf.ts")
	gen := exec.CommandContext(t.Context(), ff,
		"-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=25:duration=3",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=3",
		"-c:v", "libx264", "-preset", "ultrafast",
		"-g", "10", "-keyint_min", "10", "-sc_threshold", "0",
		"-pix_fmt", "yuv420p", "-c:a", "aac", "-f", "mpegts", srcTS,
	)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate 400ms-keyframe TS: %v (%s)", err, string(out))
	}
	rawTS, err := os.ReadFile(srcTS)
	if err != nil {
		t.Fatal(err)
	}

	// Serve as a chunked live TS stream (no Content-Length) so StartSession
	// classifies it as live and uses SecondOpen -hls_init_time 0.6.
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		flusher, _ := w.(http.Flusher)
		const chunk = 188 * 128
		for off := 0; off < len(rawTS); off += chunk {
			end := min(off+chunk, len(rawTS))
			if _, err := w.Write(rawTS[off:end]); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		// Keep the live response open briefly so FFmpeg stays in live mode.
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartSession(t.Context(), StreamOptions{
		URL:                origin.URL + "/live/stream.ts",
		SecondOpen:         true,
		DisableSystemProxy: true,
		Timeout:            10 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartSession(SecondOpen live 400ms-kf): %v", err)
	}
	defer sess.Stop()

	resp, err := http.Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("GET local HLS playlist: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	playlist := string(body)
	if strings.Contains(playlist, "#EXT-X-TARGETDURATION:0") {
		t.Fatalf("served playlist contains forbidden #EXT-X-TARGETDURATION:0:\n%s", playlist)
	}
	foundValidTarget := false
	for _, line := range strings.Split(playlist, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "#EXT-X-TARGETDURATION:"); ok {
			dur, convErr := strconv.Atoi(strings.TrimSpace(rest))
			if convErr != nil || dur < 1 {
				t.Fatalf("invalid #EXT-X-TARGETDURATION line %q in playlist:\n%s", line, playlist)
			}
			foundValidTarget = true
		}
	}
	if !foundValidTarget {
		t.Fatalf("missing #EXT-X-TARGETDURATION in served playlist:\n%s", playlist)
	}
}

func TestStartSessionFiniteFusionAudioRetries503ThroughProxy(t *testing.T) {
	ff := FindFFmpeg("")
	if ff == "" {
		t.Skip("ffmpeg not installed")
	}
	// Unit-check BuildFFmpegHLSArgs emits 5xx reconnect on proxied finite Fusion audio.
	fusionArgs := BuildFFmpegHLSArgs(StreamOptions{
		URL:                "http://vod.example/video.mp4",
		IsFinite:           true,
		FusionAudioURL:     "http://127.0.0.1:9999/proxy/audio/track.m4a",
		fusionAudioProxied: true,
		fusionAudioFinite:  true,
	}, "http://vod.example/video.mp4", "seg_%05d.ts", "index.m3u8", false)
	audioIdx := slices.Index(fusionArgs, "http://127.0.0.1:9999/proxy/audio/track.m4a")
	if audioIdx < 0 {
		t.Fatalf("missing fusion audio URL in args: %v", fusionArgs)
	}
	audioSection := fusionArgs[slices.Index(fusionArgs, "http://vod.example/video.mp4"):audioIdx]
	if v, ok := zapArgPair(audioSection, "-reconnect_on_http_error"); !ok || v != "5xx" {
		t.Fatalf("proxied finite fusion audio missing -reconnect_on_http_error 5xx in %v", audioSection)
	}
	if slices.Contains(audioSection, "-reconnect_streamed") {
		t.Fatalf("proxied finite fusion audio must omit -reconnect_streamed in %v", audioSection)
	}

	dir := t.TempDir()
	videoPath := filepath.Join(dir, "video.mp4")
	audioPath := filepath.Join(dir, "audio.aac")
	if out, err := exec.CommandContext(t.Context(), ff,
		"-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=25:duration=1",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-movflags", "+faststart", videoPath,
	).CombinedOutput(); err != nil {
		t.Fatalf("generate video.mp4: %v (%s)", err, string(out))
	}
	if out, err := exec.CommandContext(t.Context(), ff,
		"-y", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-c:a", "aac", "-f", "adts", audioPath,
	).CombinedOutput(); err != nil {
		t.Fatalf("generate audio.aac: %v (%s)", err, string(out))
	}
	videoBytes, err := os.ReadFile(videoPath)
	if err != nil {
		t.Fatal(err)
	}
	audioBytes, err := os.ReadFile(audioPath)
	if err != nil {
		t.Fatal(err)
	}

	var audioProxyHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/video.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "video.mp4", time.Time{}, bytes.NewReader(videoBytes))
		case "/audio.aac":
			// Let probeHTTPMedia's initial ranged probe (Range: bytes=0-511) pass,
			// then return 503 ONCE on FFmpeg's proxied GET to verify 5xx reconnect.
			if r.Header.Get("Range") == "bytes=0-511" {
				w.Header().Set("Content-Type", "audio/aac")
				http.ServeContent(w, r, "audio.aac", time.Time{}, bytes.NewReader(audioBytes))
				return
			}
			if audioProxyHits.Add(1) == 1 {
				http.Error(w, "transient upstream 503", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "audio/aac")
			http.ServeContent(w, r, "audio.aac", time.Time{}, bytes.NewReader(audioBytes))
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartSession(t.Context(), StreamOptions{
		URL:                origin.URL + "/video.mp4",
		FusionAudioURL:     origin.URL + "/audio.aac",
		IsFinite:           true,
		DisableSystemProxy: true,
		Timeout:            10 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartSession with transient 503 on finite Fusion audio failed: %v", err)
	}
	defer sess.Stop()

	if got := audioProxyHits.Load(); got < 2 {
		t.Fatalf("expected >=2 proxied audio fetches (initial 503 + retry 200), got %d", got)
	}
}

func TestProbeHTTPMediaExtensionlessPlaylistRetriesOnRangeErrors(t *testing.T) {
	for _, rejectStatus := range []int{
		http.StatusBadRequest,
		http.StatusMethodNotAllowed,
		http.StatusRequestedRangeNotSatisfiable,
		http.StatusNotImplemented,
	} {
		t.Run(strconv.Itoa(rejectStatus), func(t *testing.T) {
			var rangedHits atomic.Int32
			var plainHits atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "" {
					rangedHits.Add(1)
					http.Error(w, "range not supported", rejectStatus)
					return
				}
				plainHits.Add(1)
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg0.ts\n#EXT-X-ENDLIST\n")
			}))
			defer origin.Close()

			probe := probeHTTPMedia(t.Context(), StreamOptions{
				URL:                origin.URL + "/vod/stream",
				Timeout:            3 * time.Second,
				DisableSystemProxy: true,
			})
			if !probe.rejectedRange {
				t.Fatalf("status %d: expected probe.rejectedRange=true, got %+v", rejectStatus, probe)
			}
			if !probe.isPlaylist || !probe.finite {
				t.Fatalf("status %d: expected isPlaylist=true finite=true, got %+v", rejectStatus, probe)
			}
			if rangedHits.Load() != 1 || plainHits.Load() != 1 {
				t.Fatalf("status %d: rangedHits=%d plainHits=%d, want 1 and 1", rejectStatus, rangedHits.Load(), plainHits.Load())
			}
		})
	}
}

func TestRelayTransportPoolEvictedSessionClosesIdleSockets(t *testing.T) {
	var newConns atomic.Int32
	var closedConns atomic.Int32

	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg0.ts\n")
	}))
	origin.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			newConns.Add(1)
		case http.StateClosed:
			closedConns.Add(1)
		}
	}
	origin.Start()
	defer origin.Close()

	relay := NewRelayServer(false)

	// 1) Start a live session on origin (acquires pooled transport entry #1).
	sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{
		URL:                origin.URL + "/live/index.m3u8",
		DisableSystemProxy: true,
		Timeout:            25 * time.Second, // >=20s so single shared transport
	})
	if err != nil {
		t.Fatalf("StartHTTPProxySession: %v", err)
	}

	// 2) Evict entry #1 from relay.transportPool while sess is still active.
	for i := 0; i < relayTransportPoolMaxEntries+2; i++ {
		key := relayTransportKey{timeout: time.Duration(30+i) * time.Second}
		_, pooled, release, err := relay.transportPool.getOrCreate(key, func() (http.RoundTripper, error) {
			return &http.Transport{}, nil
		})
		if err != nil || !pooled {
			t.Fatalf("fill pool(%d): pooled=%v err=%v", i, pooled, err)
		}
		release()
	}

	// 3) Now issue a request through the evicted session so its evicted transport
	//    opens a fresh keep-alive TCP socket to origin AFTER eviction.
	resp, err := http.Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("GET evicted session playlist: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if newConns.Load() == 0 {
		t.Fatal("expected at least 1 TCP connection to origin on evicted transport")
	}

	// 4) Stop the session and close RelayServer; ZERO idle sockets may remain open.
	sess.Stop()
	if err := relay.Close(); err != nil {
		t.Fatalf("relay.Close: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for closedConns.Load() < newConns.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if closedConns.Load() < newConns.Load() {
		t.Fatalf("leaked idle sockets on evicted transport: newConns=%d closedConns=%d", newConns.Load(), closedConns.Load())
	}
}
