package scan

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// TestPropDashPrefixScannerChunkInvariance (SC1) proves dashPrefixScanner is
// completely invariant to chunk boundaries (whole-buffer == 1-byte == random
// partitions), terminal states are absorbing, and valid/invalid XML prologs
// with comments, PIs, and DOCTYPE internal subsets classify accurately.
func TestPropDashPrefixScannerChunkInvariance(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x5C01, 0xDA54))

	feedWhole := func(data []byte) dashPrefixState {
		var s dashPrefixScanner
		return s.Feed(data)
	}
	feedByteByByte := func(data []byte) dashPrefixState {
		var s dashPrefixScanner
		var st dashPrefixState
		for _, b := range data {
			st = s.Feed([]byte{b})
		}
		return st
	}
	feedRandomChunks := func(data []byte) dashPrefixState {
		var s dashPrefixScanner
		var st dashPrefixState
		for off := 0; off < len(data); {
			n := 1 + rng.IntN(min(11, len(data)-off))
			st = s.Feed(data[off : off+n])
			off += n
		}
		return st
	}

	prologPieces := []string{
		" ", "\t", "\r\n", "\n",
		`<?xml version="1.0" encoding="UTF-8"?>`,
		`<?pi-target some="data" ? ?>`,
		`<!-- comment with - and --!> <MPD> inside -->`,
		`<!DOCTYPE MPD SYSTEM "urn:mpeg:dash:schema:mpd:2011">`,
		`<!DOCTYPE MPD [ <!ENTITY x "<!-- not a comment -->"> <?pi ok?> <!-- c --> ]>`,
	}
	mpdRoots := []string{
		`<MPD xmlns="urn:mpeg:dash:schema:mpd:2011">`,
		`<MPD/>`,
		`<MPD >`,
		`<dash:MPD xmlns:dash="urn:mpeg:dash:schema:mpd:2011">`,
		`<ns_1:MPD/>`,
		`<α:MPD xmlns:α="urn:x">`,
	}
	nonMPDRoots := []string{
		`<html><body>404</body></html>`,
		`<MPD2/>`,
		`<mpd/>`,
		`<xml><MPD/></xml>`,
		`<:MPD/>`,
		`<a:b:MPD/>`,
		`not xml at all`,
		`{"error":"not found"}`,
	}

	for trial := 0; trial < 300; trial++ {
		var sb strings.Builder
		nProlog := rng.IntN(5)
		for i := 0; i < nProlog; i++ {
			sb.WriteString(prologPieces[rng.IntN(len(prologPieces))])
		}
		wantMPD := rng.IntN(2) == 0
		if wantMPD {
			sb.WriteString(mpdRoots[rng.IntN(len(mpdRoots))])
		} else {
			sb.WriteString(nonMPDRoots[rng.IntN(len(nonMPDRoots))])
		}
		if rng.IntN(2) == 0 {
			sb.WriteString("<Period><AdaptationSet/></Period></MPD>")
		}
		doc := []byte(sb.String())

		whole := feedWhole(doc)
		want := dashPrefixNotDASH
		if wantMPD {
			want = dashPrefixMPD
		}
		if whole != want {
			t.Fatalf("trial %d whole=%v want=%v for doc:\n%s", trial, whole, want, string(doc))
		}
		if got1 := feedByteByByte(doc); got1 != whole {
			t.Fatalf("trial %d byte-by-byte=%v != whole=%v for doc:\n%s", trial, got1, whole, string(doc))
		}
		for split := 0; split < 5; split++ {
			if gotR := feedRandomChunks(doc); gotR != whole {
				t.Fatalf("trial %d split %d random-chunk=%v != whole=%v", trial, split, gotR, whole)
			}
		}

		// Terminal absorbing invariant: arbitrary suffix bytes never alter decided state.
		var s dashPrefixScanner
		st := s.Feed(doc)
		if st != dashPrefixNeedMore {
			junk := make([]byte, 32)
			for i := range junk {
				junk[i] = byte(rng.IntN(256))
			}
			if after := s.Feed(junk); after != st {
				t.Fatalf("trial %d terminal state %v mutated to %v after trailing junk", trial, st, after)
			}
		}
	}
}

// FuzzDashPrefixScanner (SC1) fuzzes dashPrefixScanner on arbitrary byte
// streams, proving chunk-boundary invariance and absorbing terminal states.
func FuzzDashPrefixScanner(f *testing.F) {
	f.Add([]byte(`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011"/>`), uint8(3))
	f.Add([]byte(`<!DOCTYPE MPD [<!ENTITY a ">">]><ns:MPD>`), uint8(5))
	f.Add([]byte(`<!-- -- --><html/>`), uint8(2))
	f.Add([]byte(`<α:MPD/>`), uint8(1))
	f.Add([]byte{0xff, 0xfe, '<', 'M', 'P', 'D', '>'}, uint8(1))
	f.Add([]byte(""), uint8(1))

	f.Fuzz(func(t *testing.T, data []byte, stepHint uint8) {
		var wholeScanner dashPrefixScanner
		whole := wholeScanner.Feed(data)

		var byteScanner dashPrefixScanner
		var byByte dashPrefixState
		for _, b := range data {
			byByte = byteScanner.Feed([]byte{b})
		}
		if byByte != whole {
			t.Fatalf("byte-by-byte=%v != whole=%v on %q", byByte, whole, data)
		}

		step := int(stepHint%16) + 1
		var chunkScanner dashPrefixScanner
		var byChunk dashPrefixState
		for off := 0; off < len(data); off += step {
			end := min(off+step, len(data))
			byChunk = chunkScanner.Feed(data[off:end])
		}
		if byChunk != whole {
			t.Fatalf("chunk(%d)=%v != whole=%v on %q", step, byChunk, whole, data)
		}

		if whole != dashPrefixNeedMore {
			if after := wholeScanner.Feed([]byte("<MPD/><html>junk")); after != whole {
				t.Fatalf("decided state %v changed to %v after extra input", whole, after)
			}
		}
	})
}

// TestPropExpandTemplateAndCountCandidatesEquivalence (SC2) runs randomized PBT
// proving CountCandidates and ExpandTemplate agree identically on count, errors,
// byte-cap enforcement, odometer ordering, uniqueness, and big.Int ranges.
func TestPropExpandTemplateAndCountCandidatesEquivalence(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x5C02, 0xE79A))

	errorKindOf := func(err error) ExpansionErrorKind {
		if err == nil {
			return ""
		}
		var ee *ExpansionError
		if errors.As(err, &ee) {
			return ee.Kind
		}
		return ExpansionErrorKind(err.Error())
	}

	for trial := 0; trial < 300; trial++ {
		nRanges := 1 + rng.IntN(3) // 1..3 ranges
		var sb strings.Builder
		sb.WriteString("http://198.51.100.10:8080/ch")
		expectedCount := 1
		for r := 0; r < nRanges; r++ {
			sb.WriteString("/p")
			switch rng.IntN(4) {
			case 0: // decimal with optional zero-padding
				lo := rng.IntN(20)
				span := rng.IntN(5)
				hi := lo + span
				width := 0
				if rng.IntN(2) == 0 {
					width = 3
				}
				if width > 0 {
					sb.WriteString(fmt.Sprintf("(%0*d-%0*d)", width, lo, width, hi))
				} else {
					sb.WriteString(fmt.Sprintf("(%d-%d)", lo, hi))
				}
				expectedCount *= (span + 1)
			case 1: // lowercase hex
				lo := 0xa + rng.IntN(16)
				span := rng.IntN(5)
				sb.WriteString(fmt.Sprintf("(%x-%x)", lo, lo+span))
				expectedCount *= (span + 1)
			case 2: // uppercase hex
				lo := 0xA + rng.IntN(16)
				span := rng.IntN(5)
				sb.WriteString(fmt.Sprintf("(%X-%X)", lo, lo+span))
				expectedCount *= (span + 1)
			case 3: // >uint64 big.Int decimal range
				base := "1844674407370955162" // > MaxUint64 / 10
				lo := rng.IntN(5)
				span := rng.IntN(4)
				sb.WriteString(fmt.Sprintf("(%s%d-%s%d)", base, lo, base, lo+span))
				expectedCount *= (span + 1)
			}
		}
		sb.WriteString("/live.m3u8")
		tpl := sb.String()

		limit := expectedCount + rng.IntN(10)
		if rng.IntN(5) == 0 && expectedCount > 1 {
			limit = expectedCount - 1 // force ExpansionTooManyCandidates
		}

		cnt, cErr := CountCandidates(tpl, limit)
		cands, eErr := ExpandTemplate(tpl, limit)
		if errorKindOf(cErr) != errorKindOf(eErr) {
			t.Fatalf("trial %d CountCandidates err=%v != ExpandTemplate err=%v for %q (limit=%d)",
				trial, cErr, eErr, tpl, limit)
		}
		if expectedCount > limit {
			if errorKindOf(eErr) != ExpansionTooManyCandidates {
				t.Fatalf("trial %d expected ExpansionTooManyCandidates, got %v", trial, eErr)
			}
			continue
		}
		if eErr != nil {
			t.Fatalf("trial %d unexpected ExpandTemplate error: %v", trial, eErr)
		}
		if cnt != expectedCount || len(cands) != expectedCount {
			t.Fatalf("trial %d count=%d len(cands)=%d want=%d", trial, cnt, len(cands), expectedCount)
		}
		seen := make(map[string]struct{}, len(cands))
		totalBytes := 0
		for i, c := range cands {
			if c.Index != i {
				t.Fatalf("trial %d cand[%d].Index = %d", trial, i, c.Index)
			}
			if wantName := "扫源 " + strconv.Itoa(i+1); c.Name != wantName {
				t.Fatalf("trial %d cand[%d].Name = %q, want %q", trial, i, c.Name, wantName)
			}
			if _, dup := seen[c.URL]; dup {
				t.Fatalf("trial %d duplicate expanded URL %q", trial, c.URL)
			}
			seen[c.URL] = struct{}{}
			totalBytes += len(c.URL)
		}
		if totalBytes > MaxExpandedBytes {
			t.Fatalf("trial %d totalBytes %d exceeded MaxExpandedBytes %d", trial, totalBytes, MaxExpandedBytes)
		}
	}

	// Byte-cap boundary check: template exceeding MaxExpandedBytes is rejected identically by both.
	bigPrefix := "http://198.51.100.10/" + strings.Repeat("a", 10000)
	overCapTpl := bigPrefix + "/(0-999).ts" // ~10 MB > 8 MiB
	_, cErr := CountCandidates(overCapTpl, 2000)
	_, eErr := ExpandTemplate(overCapTpl, 2000)
	if errorKindOf(cErr) != ExpansionByteLimit || errorKindOf(eErr) != ExpansionByteLimit {
		t.Fatalf("byte-cap errors: Count=%v Expand=%v, want ExpansionByteLimit", cErr, eErr)
	}
}

// FuzzExpandTemplate (SC2) fuzzes ExpandTemplate and CountCandidates to prove
// crash freedom, error/count equivalence, and strict candidate & byte caps.
func FuzzExpandTemplate(f *testing.F) {
	f.Add("http://host/ch(0-9).m3u8", 32)
	f.Add("http://host/(01-03)/(a-c).ts", 16)
	f.Add("http://host/(9-0).ts", 10)
	f.Add("http://host/((1-2))", 10)
	f.Add("http://host/(999999999999999999990-999999999999999999995)", 10)
	f.Add("", 10)
	f.Add("http://host/no-range", 10)
	f.Add("http://host/(0-9)", 0)

	f.Fuzz(func(t *testing.T, tpl string, rawLimit int) {
		// Clamp limit to keep fuzzing fast while still exercising <=0 and positive caps.
		limit := rawLimit
		if limit > 64 {
			limit = 64
		}
		if limit < -5 {
			limit = -5
		}
		cnt, cErr := CountCandidates(tpl, limit)
		cands, eErr := ExpandTemplate(tpl, limit)
		if (cErr == nil) != (eErr == nil) {
			t.Fatalf("CountCandidates err=%v vs ExpandTemplate err=%v on (%q, %d)", cErr, eErr, tpl, limit)
		}
		if cErr != nil {
			var ce, ee *ExpansionError
			if errors.As(cErr, &ce) && errors.As(eErr, &ee) && ce.Kind != ee.Kind {
				t.Fatalf("error kind mismatch: Count=%s Expand=%s", ce.Kind, ee.Kind)
			}
			return
		}
		if cnt != len(cands) || len(cands) > limit || len(cands) <= 0 {
			t.Fatalf("count mismatch or out of bounds: cnt=%d len=%d limit=%d", cnt, len(cands), limit)
		}
		totalBytes := 0
		for i, c := range cands {
			if c.Index != i {
				t.Fatalf("cand[%d].Index = %d", i, c.Index)
			}
			totalBytes += len(c.URL)
		}
		if totalBytes > MaxExpandedBytes {
			t.Fatalf("expanded bytes %d > MaxExpandedBytes %d", totalBytes, MaxExpandedBytes)
		}
	})
}

// TestPropMMSRewriteRangeRetryAndSecretRedaction (SC3) verifies:
//   - mms:// -> mmsh:// rewrite bijection & component preservation,
//   - HTTP 400/403 synthetic Range retry vs explicit Range preservation,
//   - zero-secret error redaction in newProbeTransportError.
func TestPropMMSRewriteRangeRetryAndSecretRedaction(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x5C03, 0x3354))
	const alpha = "abcdefghijklmnopqrstuvwxyz0123456789"
	randStr := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = alpha[rng.IntN(len(alpha))]
		}
		return string(b)
	}

	// 1. mms:// -> mmsh:// rewrite bijection across 200 randomized URLs.
	mmsCases := []string{"mms", "MMS", "MmS", "mMs"}
	otherSchemes := []string{"mmsh", "MMSH", "mmst", "rtsp", "RTSP", "http", "https"}
	for trial := 0; trial < 200; trial++ {
		host := fmt.Sprintf("%s.radio.example.test:%d", randStr(6), 1755+rng.IntN(200))
		path := "/" + randStr(5) + "/" + randStr(6)
		query := "id=" + randStr(6) + "&tok=" + randStr(8)

		mmsScheme := mmsCases[rng.IntN(len(mmsCases))]
		rawMMS := fmt.Sprintf("%s://%s%s?%s", mmsScheme, host, path, query)
		uMMS, err := url.Parse(rawMMS)
		if err != nil {
			t.Fatalf("parse %q: %v", rawMMS, err)
		}
		got := ffprobeInputTarget(uMMS)
		want := fmt.Sprintf("mmsh://%s%s?%s", host, path, query)
		if got != want {
			t.Fatalf("trial %d ffprobeInputTarget(%q) = %q, want %q", trial, rawMMS, got, want)
		}
		// Idempotence & exact inverse bijection on scheme.
		uGot, err := url.Parse(got)
		if err != nil || ffprobeInputTarget(uGot) != got {
			t.Fatalf("trial %d ffprobeInputTarget not idempotent on %q", trial, got)
		}
		if uGot.Host != uMMS.Host || uGot.Path != uMMS.Path || uGot.RawQuery != uMMS.RawQuery {
			t.Fatalf("trial %d rewrite mutated non-scheme components: %+v vs %+v", trial, uGot, uMMS)
		}

		// Non-mms schemes preserve their lowercased scheme and all components.
		other := otherSchemes[rng.IntN(len(otherSchemes))]
		rawOther := fmt.Sprintf("%s://%s%s?%s", other, host, path, query)
		uOther, _ := url.Parse(rawOther)
		gotOther := ffprobeInputTarget(uOther)
		wantOther := fmt.Sprintf("%s://%s%s?%s", strings.ToLower(other), host, path, query)
		if gotOther != wantOther {
			t.Fatalf("trial %d non-mms ffprobeInputTarget(%q) = %q, want %q", trial, rawOther, gotOther, wantOther)
		}
	}

	// 2. Randomized HTTP 400/403 Range retry PBT (synthetic retries without Range, explicit never retries).
	statuses := []int{http.StatusBadRequest, http.StatusForbidden}
	for trial := 0; trial < 12; trial++ {
		rejectStatus := statuses[trial%len(statuses)]
		useGzip := (trial/2)%2 == 1
		explicitRange := trial >= 8

		var mu sync.Mutex
		var ranges []string
		bodyPayload := []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:4.0,\nseg0.ts\n")
		if useGzip {
			var buf bytes.Buffer
			gz := gzip.NewWriter(&buf)
			_, _ = gz.Write(bodyPayload)
			_ = gz.Close()
			bodyPayload = buf.Bytes()
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			ranges = append(ranges, r.Header.Get("Range"))
			mu.Unlock()
			if r.Header.Get("Range") != "" {
				w.WriteHeader(rejectStatus)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			if useGzip {
				w.Header().Set("Content-Encoding", "gzip")
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bodyPayload)
		}))

		var hdrs map[string]string
		if explicitRange {
			hdrs = map[string]string{"Range": "bytes=0-1023"}
		}
		_, err := HTTPProbe(t.Context(), srv.Client(), srv.URL+"/live.m3u8", "", hdrs)
		srv.Close()

		mu.Lock()
		gotRanges := append([]string(nil), ranges...)
		mu.Unlock()
		if explicitRange {
			if err == nil || len(gotRanges) != 1 || gotRanges[0] != "bytes=0-1023" {
				t.Fatalf("trial %d explicit Range status=%d: err=%v ranges=%q, want error + single explicit Range",
					trial, rejectStatus, err, gotRanges)
			}
		} else {
			if err != nil || len(gotRanges) != 2 || gotRanges[0] != "bytes=0-65535" || gotRanges[1] != "" {
				t.Fatalf("trial %d synthetic Range status=%d gzip=%v: err=%v ranges=%q, want retry without Range",
					trial, rejectStatus, useGzip, err, gotRanges)
			}
		}
	}

	// 3. Zero-secret error redaction PBT in newProbeTransportError.
	for trial := 0; trial < 100; trial++ {
		user := "usr" + randStr(6)
		pass := "pwd" + randStr(10)
		tok := "secret_" + randStr(14)
		frag := "frag_" + randStr(8)
		rawURL := fmt.Sprintf("https://%s:%s@media.example.test:8443/live/stream.m3u8?auth=%s#%s", user, pass, tok, frag)
		wrapped := &url.Error{
			Op:  "Get",
			URL: rawURL,
			Err: errors.New("dial tcp: connection refused"),
		}
		probeErr := newProbeTransportError(wrapped)
		msg := probeErr.Error()
		for _, secret := range []string{user, pass, tok, frag} {
			if strings.Contains(msg, secret) {
				t.Fatalf("trial %d newProbeTransportError leaked secret %q in %q", trial, secret, msg)
			}
		}
	}
}

// FuzzLooksLikeMedia (SC3) fuzzes looksLikeMedia for crash freedom, canonical
// container recognition, and rejection of plain printable text/HTML/JSON.
func FuzzLooksLikeMedia(f *testing.F) {
	f.Add([]byte("FLV\x01\x05\x00\x00\x00\x09"), false)
	f.Add([]byte("\x1a\x45\xdf\xa3\x01\x00"), false)
	f.Add([]byte("OggS\x00\x02"), false)
	f.Add([]byte("fLaC\x00\x00"), false)
	f.Add([]byte("ID3\x03\x00\x00"), false)
	f.Add([]byte("\x00\x00\x00\x18ftypisom"), false)
	f.Add([]byte("<html><body>Not Found</body></html>"), true)
	f.Add([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"), true)
	f.Add([]byte("G"), true)
	f.Add([]byte(""), true)

	f.Fuzz(func(t *testing.T, data []byte, last bool) {
		got := looksLikeMedia(data, last)
		// Plain printable ASCII text (no control bytes other than whitespace)
		// must NEVER be misclassified as binary media (including "GET ..." starting with 'G'=0x47).
		if len(data) > 0 && got {
			allPrintableText := true
			for _, b := range data {
				if !((b >= 0x20 && b <= 0x7e) || b == '\t' || b == '\n' || b == '\r') {
					allPrintableText = false
					break
				}
			}
			// Exception: a 189+ byte printable string whose bytes 0 and 188 are both 'G' (0x47)
			// intentionally matches the MPEG-TS 188-byte sync heuristic.
			tsSpacing := (len(data) > 188 && data[0] == 0x47 && data[188] == 0x47) ||
				(len(data) > 196 && data[4] == 0x47 && data[196] == 0x47) ||
				(len(data) > 204 && data[0] == 0x47 && data[204] == 0x47)
			if allPrintableText && !tsSpacing {
				t.Fatalf("looksLikeMedia(%q, last=%v) falsely accepted plain printable ASCII text", data, last)
			}
		}
		// Any input accepted with last=false must also be accepted with last=true (monotonicity in last).
		if !last && got && !looksLikeMedia(data, true) {
			t.Fatalf("looksLikeMedia not monotonic in last on %x", data)
		}
	})
}
