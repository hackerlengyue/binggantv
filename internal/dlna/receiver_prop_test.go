package dlna

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func propSOAPElementValue(t *testing.T, body, localName string) (string, bool) {
	t.Helper()
	dec := xml.NewDecoder(strings.NewReader(body))
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return "", false
		}
		if err != nil {
			t.Fatalf("decode SOAP XML failed: %v\nbody:\n%s", err, body)
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != localName {
			continue
		}
		var text string
		if err := dec.DecodeElement(&text, &se); err != nil {
			t.Fatalf("DecodeElement(%q): %v", localName, err)
		}
		return text, true
	}
}

func propRandToken(rng *rand.Rand, n int) string {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	var b strings.Builder
	b.Grow(n)
	for range n {
		b.WriteByte(chars[rng.IntN(len(chars))])
	}
	return b.String()
}

func TestPropUnauthenticatedSOAPRedaction(t *testing.T) {
	const iterations = 500
	rng := rand.New(rand.NewPCG(0x10203040, 0x50607080))

	recv := &Receiver{
		FriendlyName: "Prop Redaction TV",
		ListenAddr:   "127.0.0.1:0",
		DisableSSDP:  true,
		OnReceive:    func(ReceivedMedia) {},
	}
	addr, err := recv.Start(t.Context())
	if err != nil {
		t.Fatalf("recv.Start: %v", err)
	}
	t.Cleanup(func() { _ = recv.Stop() })

	recv.mu.Lock()
	run := recv.run
	recv.mu.Unlock()

	schemes := []string{"http", "https", "rtsp", "rtmp"}

	for iter := range iterations {
		user := "usr" + propRandToken(rng, 8)
		pass := "pwd" + propRandToken(rng, 10)
		token := "tok" + propRandToken(rng, 14)
		titleSecret := "SecretTitle_" + propRandToken(rng, 10)
		scheme := schemes[rng.IntN(len(schemes))]
		uri := fmt.Sprintf("%s://%s:%s@198.51.100.%d:8443/live/%s.m3u8?auth=%s&sig=%s",
			scheme, user, pass, 1+rng.IntN(250), propRandToken(rng, 6), token, propRandToken(rng, 8))

		var meta string
		switch rng.IntN(3) {
		case 0:
			meta = fmt.Sprintf(`<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/"><item id="1" parentID="0" restricted="1"><dc:title>%s</dc:title><res>%s</res></item></DIDL-Lite>`,
				titleSecret, escapeXML(uri))
		case 1:
			meta = fmt.Sprintf(`<DIDL-Lite><container><title>%s</title></container></DIDL-Lite>`, titleSecret)
		default:
			meta = "not-xml-" + titleSecret + "-" + token
		}

		ownerPeer := fmt.Sprintf("192.168.1.%d:%d", 10+rng.IntN(50), 40000+rng.IntN(10000))
		otherPeer := fmt.Sprintf("192.168.1.%d:%d", 100+rng.IntN(50), 40000+rng.IntN(10000))

		args := soapArgument("CurrentURI", uri) + soapArgument("CurrentURIMetaData", meta)
		code, body := soapPostAsPeer(t, run, ownerPeer, addr, "SetAVTransportURI", args)
		if code != http.StatusOK {
			t.Fatalf("iter %d: SetAVTransportURI status=%d body=%s", iter, code, body)
		}
		if rng.IntN(2) == 0 {
			_, _ = soapPostAsPeer(t, run, ownerPeer, addr, "Play", soapArgument("Speed", "1"))
		}

		peer := ownerPeer
		if iter%2 == 1 {
			peer = otherPeer
		}

		// GetMediaInfo must ALWAYS return empty CurrentURI and CurrentURIMetaData.
		mCode, mBody := soapPostAsPeer(t, run, peer, addr, "GetMediaInfo", "")
		if mCode != http.StatusOK {
			t.Fatalf("iter %d: GetMediaInfo status=%d body=%s", iter, mCode, mBody)
		}
		curURI, okURI := propSOAPElementValue(t, mBody, "CurrentURI")
		curMeta, okMeta := propSOAPElementValue(t, mBody, "CurrentURIMetaData")
		if !okURI || !okMeta || curURI != "" || curMeta != "" {
			t.Fatalf("iter %d: GetMediaInfo non-empty redaction fields: okURI=%v CurrentURI=%q okMeta=%v CurrentURIMetaData=%q",
				iter, okURI, curURI, okMeta, curMeta)
		}
		for _, secret := range []string{user, pass, token, titleSecret} {
			if strings.Contains(mBody, secret) {
				t.Fatalf("iter %d: GetMediaInfo leaked %q in %s", iter, secret, mBody)
			}
		}

		// GetPositionInfo must ALWAYS return empty TrackURI and TrackMetaData.
		pCode, pBody := soapPostAsPeer(t, run, peer, addr, "GetPositionInfo", "")
		if pCode != http.StatusOK {
			t.Fatalf("iter %d: GetPositionInfo status=%d body=%s", iter, pCode, pBody)
		}
		trackURI, okTURI := propSOAPElementValue(t, pBody, "TrackURI")
		trackMeta, okTMeta := propSOAPElementValue(t, pBody, "TrackMetaData")
		if !okTURI || !okTMeta || trackURI != "" || trackMeta != "" {
			t.Fatalf("iter %d: GetPositionInfo non-empty redaction fields: okTURI=%v TrackURI=%q okTMeta=%v TrackMetaData=%q",
				iter, okTURI, trackURI, okTMeta, trackMeta)
		}
		for _, secret := range []string{user, pass, token, titleSecret} {
			if strings.Contains(pBody, secret) {
				t.Fatalf("iter %d: GetPositionInfo leaked %q in %s", iter, secret, pBody)
			}
		}
	}
}

func TestPropMetadataAndUploadTitleSanitization(t *testing.T) {
	const iterations = 500
	rng := rand.New(rand.NewPCG(0xabcdef01, 0x23456789))

	controlAndBidiRunes := []rune{
		0x00, 0x01, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x1b, 0x1f,
		0x7f, 0x80, 0x85, 0x9b, 0x9f,
		0x061c, 0x200e, 0x200f,
		0x202a, 0x202b, 0x202c, 0x202d, 0x202e,
		0x2066, 0x2067, 0x2068, 0x2069, 0x206f,
	}
	normalRunes := []rune("abcXYZ0123 -_[]()看剧🎬中文")

	randAdversarialTitle := func(maxLen int) string {
		n := rng.IntN(maxLen)
		var b strings.Builder
		for range n {
			if rng.IntN(3) == 0 {
				b.WriteRune(controlAndBidiRunes[rng.IntN(len(controlAndBidiRunes))])
			} else {
				b.WriteRune(normalRunes[rng.IntN(len(normalRunes))])
			}
		}
		return b.String()
	}

	assertNoControlRunes := func(iter int, label, s string) {
		for _, r := range s {
			if isMetadataControlRune(r) {
				t.Fatalf("iter %d: %s retained forbidden control/bidi rune U+%04X in %q", iter, label, r, s)
			}
		}
	}

	for iter := range iterations {
		// 1. Upload title sanitization.
		rawUpload := randAdversarialTitle(maxUploadTitleRunes*2 + 50)
		gotUpload := sanitizeMediaUploadTitle(rawUpload)
		assertNoControlRunes(iter, "sanitizeMediaUploadTitle", gotUpload)
		if n := utf8.RuneCountInString(gotUpload); n == 0 || n > maxUploadTitleRunes {
			t.Fatalf("iter %d: sanitizeMediaUploadTitle rune count = %d, want 1..%d", iter, n, maxUploadTitleRunes)
		}
		if again := sanitizeMediaUploadTitle(gotUpload); again != gotUpload {
			t.Fatalf("iter %d: sanitizeMediaUploadTitle not idempotent: %q != %q", iter, again, gotUpload)
		}

		// 2. clampMetadataTitle directly on oversized adversarial strings.
		rawMeta := randAdversarialTitle(maxMetadataTitleRunes*2 + 80)
		gotClamped := clampMetadataTitle(rawMeta)
		assertNoControlRunes(iter, "clampMetadataTitle", gotClamped)
		if n := utf8.RuneCountInString(gotClamped); n > maxMetadataTitleRunes {
			t.Fatalf("iter %d: clampMetadataTitle rune count = %d > %d", iter, n, maxMetadataTitleRunes)
		}
		if again := clampMetadataTitle(gotClamped); again != gotClamped {
			t.Fatalf("iter %d: clampMetadataTitle not idempotent: %q != %q", iter, again, gotClamped)
		}

		// 3. DIDL-Lite XML title extraction with raw and numeric-entity controls.
		// Build a valid XML body with random safe runes + optional XML char refs for C1/bidi controls.
		var titleXML strings.Builder
		hasEntityForbidden := false
		bodyRunes := 1 + rng.IntN(maxMetadataTitleRunes+120)
		for range bodyRunes {
			if rng.IntN(12) == 0 {
				r := controlAndBidiRunes[rng.IntN(len(controlAndBidiRunes))]
				if r >= 0x7f { // valid XML 1.0 char ref (C1 or bidi)
					fmt.Fprintf(&titleXML, "&#x%X;", r)
					hasEntityForbidden = true
					continue
				}
			}
			r := normalRunes[rng.IntN(len(normalRunes))]
			titleXML.WriteRune(r)
		}
		doc := fmt.Sprintf(`<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/"><item id="1" parentID="0" restricted="1"><dc:title>%s</dc:title></item></DIDL-Lite>`, titleXML.String())

		sanitized := sanitizeCurrentURIMetaData(doc)
		if hasEntityForbidden && sanitized != "" {
			t.Fatalf("iter %d: sanitizeCurrentURIMetaData accepted forbidden entity-encoded control/bidi rune", iter)
		}
		for _, candidate := range []string{sanitized, doc} {
			if candidate == "" {
				continue
			}
			extracted := metadataTitle(candidate)
			assertNoControlRunes(iter, "metadataTitle", extracted)
			if n := utf8.RuneCountInString(extracted); n > maxMetadataTitleRunes {
				t.Fatalf("iter %d: metadataTitle rune count = %d > %d", iter, n, maxMetadataTitleRunes)
			}
		}
	}
}

func TestPropMonotonicCommandSeqWritebackGuard(t *testing.T) {
	const iterations = 500
	rng := rand.New(rand.NewPCG(0xfeedface, 0x13579bdf))

	var (
		evMu       sync.Mutex
		lastEvent  ReceivedMedia
		eventCount int
	)
	recv := &Receiver{
		FriendlyName: "Prop Seq TV",
		ListenAddr:   "127.0.0.1:0",
		DisableSSDP:  true,
		OnReceive: func(ev ReceivedMedia) {
			evMu.Lock()
			lastEvent = ev
			eventCount++
			evMu.Unlock()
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

	type rev struct {
		gen uint64
		seq uint64
	}
	var history []rev
	validStates := []string{"PLAYING", "PAUSED_PLAYBACK", "STOPPED", "NO_MEDIA_PRESENT"}
	invalidStates := []string{"", "TRANSITIONING", "BOGUS"}

	var prevGen, prevSeq uint64

	readSnapshot := func() (gen, seq uint64, hasMedia bool, transport string) {
		run.lockCommands()
		defer run.unlockCommands()
		return run.mediaGen, run.transportCmdSeq, run.media.URL != "", run.transport
	}

	for step := range iterations {
		beforeGen, beforeSeq, beforeHasMedia, beforeTransport := readSnapshot()
		if beforeGen < prevGen || beforeSeq < prevSeq {
			t.Fatalf("step %d: non-monotonic revision before=(%d,%d) prev=(%d,%d)",
				step, beforeGen, beforeSeq, prevGen, prevSeq)
		}
		prevGen, prevSeq = beforeGen, beforeSeq

		actionRoll := rng.IntN(10)
		switch {
		case actionRoll <= 1: // SetAVTransportURI (non-empty or empty)
			uri := fmt.Sprintf("https://stream.example.test/ch%d.m3u8", step)
			if rng.IntN(5) == 0 {
				uri = ""
			}
			evMu.Lock()
			beforeEvents := eventCount
			evMu.Unlock()
			_, fault, aborted := run.executeSOAPAction(t.Context(), "SetAVTransportURI", map[string]string{
				"InstanceID":         "0",
				"CurrentURI":         uri,
				"CurrentURIMetaData": "",
			})
			if aborted || fault != nil {
				t.Fatalf("step %d: SetAVTransportURI failed fault=%+v aborted=%v", step, fault, aborted)
			}
			afterGen, afterSeq, _, _ := readSnapshot()
			if afterGen <= beforeGen || afterSeq <= beforeSeq {
				t.Fatalf("step %d: SetAVTransportURI must advance both gen and seq: before=(%d,%d) after=(%d,%d)",
					step, beforeGen, beforeSeq, afterGen, afterSeq)
			}
			evMu.Lock()
			gotEv, gotCount := lastEvent, eventCount
			evMu.Unlock()
			if gotCount != beforeEvents+1 || gotEv.MediaGen != afterGen || gotEv.CommandSeq != afterSeq {
				t.Fatalf("step %d: SetAVTransportURI event mismatch: ev=(%d,%d) state=(%d,%d)",
					step, gotEv.MediaGen, gotEv.CommandSeq, afterGen, afterSeq)
			}
			history = append(history, rev{gen: afterGen, seq: afterSeq})

		case actionRoll == 2: // Play
			_, fault, aborted := run.executeSOAPAction(t.Context(), "Play", map[string]string{
				"InstanceID": "0",
				"Speed":      "1",
			})
			if aborted {
				t.Fatalf("step %d: Play aborted", step)
			}
			afterGen, afterSeq, _, afterTransport := readSnapshot()
			if beforeHasMedia {
				if fault != nil || afterGen != beforeGen || afterSeq <= beforeSeq || afterTransport != "PLAYING" {
					t.Fatalf("step %d: Play with media failed: fault=%+v gen=%d->%d seq=%d->%d transport=%q",
						step, fault, beforeGen, afterGen, beforeSeq, afterSeq, afterTransport)
				}
				history = append(history, rev{gen: afterGen, seq: afterSeq})
			} else if fault == nil || afterSeq != beforeSeq {
				t.Fatalf("step %d: Play without media must fault and keep seq: fault=%+v seq=%d->%d",
					step, fault, beforeSeq, afterSeq)
			}

		case actionRoll == 3: // Pause
			_, fault, aborted := run.executeSOAPAction(t.Context(), "Pause", map[string]string{"InstanceID": "0"})
			if aborted {
				t.Fatalf("step %d: Pause aborted", step)
			}
			afterGen, afterSeq, _, afterTransport := readSnapshot()
			canPause := beforeHasMedia && beforeTransport != "STOPPED" && beforeTransport != "NO_MEDIA_PRESENT"
			if canPause {
				if fault != nil || afterGen != beforeGen || afterSeq <= beforeSeq || afterTransport != "PAUSED_PLAYBACK" {
					t.Fatalf("step %d: Pause failed: fault=%+v gen=%d->%d seq=%d->%d transport=%q",
						step, fault, beforeGen, afterGen, beforeSeq, afterSeq, afterTransport)
				}
				history = append(history, rev{gen: afterGen, seq: afterSeq})
			} else if fault == nil || afterSeq != beforeSeq {
				t.Fatalf("step %d: Pause invalid transition must fault: fault=%+v seq=%d->%d",
					step, fault, beforeSeq, afterSeq)
			}

		case actionRoll == 4: // Stop
			_, fault, aborted := run.executeSOAPAction(t.Context(), "Stop", map[string]string{"InstanceID": "0"})
			if aborted || fault != nil {
				t.Fatalf("step %d: Stop failed: fault=%+v aborted=%v", step, fault, aborted)
			}
			afterGen, afterSeq, _, _ := readSnapshot()
			if afterGen <= beforeGen || afterSeq <= beforeSeq {
				t.Fatalf("step %d: Stop must advance gen and seq: before=(%d,%d) after=(%d,%d)",
					step, beforeGen, beforeSeq, afterGen, afterSeq)
			}
			history = append(history, rev{gen: afterGen, seq: afterSeq})

		case actionRoll == 5: // Pushed upload via HTTP /media/upload
			req := httptest.NewRequest(http.MethodPost,
				"http://"+addr+mediaUploadPath+"?ext=.mp4&title="+url.QueryEscape(fmt.Sprintf("Clip_%d", step)),
				bytes.NewReader([]byte("tiny-mp4-bytes")))
			req.RemoteAddr = "127.0.0.1:51234"
			req.Host = addr
			rec := httptest.NewRecorder()
			run.ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated {
				t.Fatalf("step %d: upload status=%d body=%s", step, rec.Code, rec.Body.String())
			}
			afterGen, afterSeq, afterHasMedia, afterTransport := readSnapshot()
			if afterGen <= beforeGen || afterSeq <= beforeSeq || !afterHasMedia || afterTransport != "PLAYING" {
				t.Fatalf("step %d: upload post-state mismatch: gen=%d->%d seq=%d->%d hasMedia=%v transport=%q",
					step, beforeGen, afterGen, beforeSeq, afterSeq, afterHasMedia, afterTransport)
			}
			history = append(history, rev{gen: afterGen, seq: afterSeq})

		default: // SetTransportStateForCommand with exact, stale, future, historical, or zero (g, s)
			var g, s uint64
			switch rng.IntN(7) {
			case 0: // exact match
				g, s = beforeGen, beforeSeq
			case 1: // stale seq for current gen
				g = beforeGen
				if beforeSeq > 0 {
					s = beforeSeq - 1
				}
			case 2: // stale gen for current seq
				if beforeGen > 0 {
					g = beforeGen - 1
				}
				s = beforeSeq
			case 3: // future seq
				g, s = beforeGen, beforeSeq+1+uint64(rng.IntN(5))
			case 4: // future gen
				g, s = beforeGen+1+uint64(rng.IntN(5)), beforeSeq
			case 5: // random historical (g, s)
				if len(history) > 0 {
					h := history[rng.IntN(len(history))]
					g, s = h.gen, h.seq
				}
			default: // zero
				g, s = 0, 0
			}

			validState := rng.IntN(5) != 0
			var targetState string
			if validState {
				// Pick a state different from beforeTransport when possible so mutations are observable.
				targetState = validStates[rng.IntN(len(validStates))]
				if targetState == beforeTransport {
					targetState = validStates[(rng.IntN(len(validStates)-1)+1)%len(validStates)]
					for _, st := range validStates {
						if st != beforeTransport {
							targetState = st
							break
						}
					}
				}
			} else {
				targetState = invalidStates[rng.IntN(len(invalidStates))]
			}

			recv.SetTransportStateForCommand(g, s, targetState)
			_, _, _, afterTransport := readSnapshot()

			shouldMutate := validState && g == beforeGen && s == beforeSeq && beforeHasMedia
			if shouldMutate {
				if afterTransport != targetState {
					t.Fatalf("step %d: exact match SetTransportStateForCommand(%d,%d,%q) did not mutate: got %q (before=%q)",
						step, g, s, targetState, afterTransport, beforeTransport)
				}
			} else {
				if afterTransport != beforeTransport {
					t.Fatalf("step %d: guarded SetTransportStateForCommand(%d,%d,%q) mutated transport %q -> %q (cur=(%d,%d) hasMedia=%v validState=%v)",
						step, g, s, targetState, beforeTransport, afterTransport, beforeGen, beforeSeq, beforeHasMedia, validState)
				}
			}
		}
	}
}

func TestPropNormalizeMediaURI(t *testing.T) {
	const iterations = 500
	rng := rand.New(rand.NewPCG(0x31415926, 0x53589793))

	randomizeCase := func(s string) string {
		var b strings.Builder
		b.Grow(len(s))
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c >= 'a' && c <= 'z' && rng.IntN(2) == 0 {
				c -= 'a' - 'A'
			}
			b.WriteByte(c)
		}
		return b.String()
	}

	reservedEscapes := []string{"%2f", "%3f", "%23", "%26", "%3d", "%2b", "%25", "%20", "%3a"}
	unreservedPairs := [][2]string{
		{"%41", "A"}, {"%61", "a"}, {"%7a", "z"}, {"%30", "0"},
		{"%2d", "-"}, {"%2e", "."}, {"%5f", "_"}, {"%7e", "~"},
	}

	for iter := range iterations {
		isHTTPS := rng.IntN(2) == 0
		baseScheme := "http"
		defPort := "80"
		nonDefPort := "8443"
		if isHTTPS {
			baseScheme = "https"
			defPort = "443"
			nonDefPort = "8080"
		}

		var hostLower string
		switch rng.IntN(4) {
		case 0:
			hostLower = fmt.Sprintf("cdn-%d.example.test", rng.IntN(100))
		case 1:
			hostLower = fmt.Sprintf("192.0.2.%d", 1+rng.IntN(250))
		case 2:
			hostLower = "[2001:db8::1]"
		default:
			hostLower = fmt.Sprintf("sub.media%d.lan", rng.IntN(50))
		}
		hostMixed := randomizeCase(hostLower)

		resEsc := reservedEscapes[rng.IntN(len(reservedEscapes))]
		unres := unreservedPairs[rng.IntN(len(unreservedPairs))]
		seg := "seg" + propRandToken(rng, 4)

		pathWithLowerEsc := fmt.Sprintf("/live/%s%s%s", seg, resEsc, unres[0])
		pathWithUpperEsc := fmt.Sprintf("/live/%s%s%s", seg, strings.ToUpper(resEsc), unres[1])
		queryLower := fmt.Sprintf("k=%s%s&x=%s", seg, resEsc, unres[0])
		queryUpper := fmt.Sprintf("k=%s%s&x=%s", seg, strings.ToUpper(resEsc), unres[1])

		// Variant A: mixed-case scheme & host + default port + lowercase escapes + unreserved escapes.
		varA := fmt.Sprintf("  %s://%s:%s%s?%s  ", randomizeCase(baseScheme), hostMixed, defPort, pathWithLowerEsc, queryLower)
		// Variant B: canonical scheme & host + no default port + uppercase reserved escapes + decoded unreserved.
		varB := fmt.Sprintf("%s://%s%s?%s", baseScheme, hostLower, pathWithUpperEsc, queryUpper)

		normA := NormalizeMediaURI(varA)
		normB := NormalizeMediaURI(varB)

		// 1. Idempotence on both variants.
		if again := NormalizeMediaURI(normA); again != normA {
			t.Fatalf("iter %d: not idempotent: Normalize(Normalize(%q)) = %q != %q", iter, varA, again, normA)
		}
		if again := NormalizeMediaURI(normB); again != normB {
			t.Fatalf("iter %d: not idempotent: Normalize(Normalize(%q)) = %q != %q", iter, varB, again, normB)
		}

		// 2. Case-insensitive scheme/host + default port stripping + unreserved decoding + reserved hex uppercasing equivalence.
		if normA != normB || !SameMediaURI(varA, varB) {
			t.Fatalf("iter %d: equivalent URIs diverged:\nA=%q -> %q\nB=%q -> %q", iter, varA, normA, varB, normB)
		}

		// 3. Reserved percent-escape MUST stay percent-encoded in uppercase hex (never decoded).
		if !strings.Contains(normA, strings.ToUpper(resEsc)) {
			t.Fatalf("iter %d: reserved escape %q was not preserved as uppercase %q in %q", iter, resEsc, strings.ToUpper(resEsc), normA)
		}

		// 4. Non-default port MUST be preserved and compare distinct from default port.
		varNonDef := fmt.Sprintf("%s://%s:%s%s?%s", baseScheme, hostLower, nonDefPort, pathWithUpperEsc, queryUpper)
		normNonDef := NormalizeMediaURI(varNonDef)
		if normNonDef == normB {
			t.Fatalf("iter %d: non-default port %s collapsed into default port: %q", iter, nonDefPort, normNonDef)
		}
		if NormalizeMediaURI(normNonDef) != normNonDef {
			t.Fatalf("iter %d: non-default port URI not idempotent: %q", iter, normNonDef)
		}

		// 5. Empty path normalizes to "/".
		bareA := fmt.Sprintf("%s://%s:%s", randomizeCase(baseScheme), hostMixed, defPort)
		bareB := fmt.Sprintf("%s://%s/", baseScheme, hostLower)
		if NormalizeMediaURI(bareA) != NormalizeMediaURI(bareB) {
			t.Fatalf("iter %d: empty path mismatch: %q -> %q vs %q -> %q",
				iter, bareA, NormalizeMediaURI(bareA), bareB, NormalizeMediaURI(bareB))
		}

		// 6. Non-HTTP(S) URIs stay idempotent and trimmed.
		rtsp := fmt.Sprintf("  rtsp://%s/%s  ", hostMixed, seg)
		normRTSP := NormalizeMediaURI(rtsp)
		if normRTSP != strings.TrimSpace(rtsp) || NormalizeMediaURI(normRTSP) != normRTSP {
			t.Fatalf("iter %d: non-HTTP URI handling broken: %q -> %q", iter, rtsp, normRTSP)
		}
	}
}

func FuzzSanitizeCurrentURIMetaData(f *testing.F) {
	f.Add("")
	f.Add(`<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/"><item id="1" parentID="0" restricted="1"><dc:title>Movie</dc:title></item></DIDL-Lite>`)
	f.Add("\xef\xbb\xbf<?xml version=\"1.0\" encoding=\"UTF-8\"?><DIDL-Lite><item><title>BOM</title></item></DIDL-Lite>")
	f.Add(`<DIDL-Lite><item><title>Evil&#x202E;Title</title></item></DIDL-Lite>`)
	f.Add(`<DIDL-Lite><item><title>Ctrl&#x9B;Title</title></item></DIDL-Lite>`)
	f.Add(`<DIDL-Lite><item><title>Null&#0;Title</title></item></DIDL-Lite>`)
	f.Add(`<NotDIDL><item><title>WrongRoot</title></item></NotDIDL>`)
	f.Add("  <?xml version=\"1.0\"?><DIDL-Lite/>")
	f.Add("<DIDL-Lite>" + strings.Repeat("a", maxStoredMetadataBytes+10) + "</DIDL-Lite>")
	f.Add(`<DIDL-Lite><![CDATA[hello]]></DIDL-Lite>`)

	f.Fuzz(func(t *testing.T, input string) {
		out := sanitizeCurrentURIMetaData(input)
		if len(out) > maxStoredMetadataBytes {
			t.Fatalf("output exceeded maxStoredMetadataBytes: %d > %d", len(out), maxStoredMetadataBytes)
		}
		if hasForbiddenMetadataRune(out) {
			t.Fatalf("sanitized metadata still contains forbidden rune: %q", out)
		}
		if out != "" {
			// Idempotence: sanitizing already-sanitized output must return the exact same string.
			if again := sanitizeCurrentURIMetaData(out); again != out {
				t.Fatalf("sanitizeCurrentURIMetaData not idempotent:\nfirst:  %q\nsecond: %q", out, again)
			}
			title := metadataTitle(out)
			if n := utf8.RuneCountInString(title); n > maxMetadataTitleRunes {
				t.Fatalf("metadataTitle exceeded maxMetadataTitleRunes: %d > %d", n, maxMetadataTitleRunes)
			}
			for _, r := range title {
				if isMetadataControlRune(r) {
					t.Fatalf("metadataTitle returned forbidden control/bidi rune U+%04X in %q", r, title)
				}
			}
		}
		// Direct metadataTitle on arbitrary input must also never panic or emit control/bidi runes.
		directTitle := metadataTitle(input)
		if n := utf8.RuneCountInString(directTitle); n > maxMetadataTitleRunes {
			t.Fatalf("direct metadataTitle exceeded maxMetadataTitleRunes: %d > %d", n, maxMetadataTitleRunes)
		}
		for _, r := range directTitle {
			if isMetadataControlRune(r) {
				t.Fatalf("direct metadataTitle returned forbidden rune U+%04X in %q", r, directTitle)
			}
		}
	})
}
