package scan

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

func runDashScannerChunked(data []byte, sizes []int) dashPrefixState {
	var sc dashPrefixScanner
	state := dashPrefixNeedMore
	offset := 0
	idx := 0
	for offset < len(data) {
		n := sizes[idx%len(sizes)]
		idx++
		if n < 0 {
			n = 0
		}
		end := min(offset+n, len(data))
		state = sc.Feed(data[offset:end])
		offset = end
		if n == 0 && offset < len(data) {
			// Ensure forward progress after exercising empty-chunk Feed([]byte{}).
			continue
		}
	}
	// Extra empty feed at end must not alter terminal state.
	final := sc.Feed(nil)
	if final != state {
		return dashPrefixState(255) // sentinel mismatch
	}
	return state
}

func assertDashChunkInvariance(t *testing.T, label string, data []byte, rng *rand.Rand) dashPrefixState {
	t.Helper()
	var ref dashPrefixScanner
	want := ref.Feed(data)

	// Strategy 1: 1-byte chunks
	if got := runDashScannerChunked(data, []int{1}); got != want {
		t.Fatalf("%s: 1-byte chunk state=%v != single-shot=%v (len=%d data=%q)", label, got, want, len(data), data)
	}
	// Strategy 2: 2-byte chunks
	if got := runDashScannerChunked(data, []int{2}); got != want {
		t.Fatalf("%s: 2-byte chunk state=%v != single-shot=%v (len=%d data=%q)", label, got, want, len(data), data)
	}
	// Strategy 3: 3-byte chunks (splits 2- and 4-byte UTF-8 sequences across boundaries)
	if got := runDashScannerChunked(data, []int{3}); got != want {
		t.Fatalf("%s: 3-byte chunk state=%v != single-shot=%v (len=%d data=%q)", label, got, want, len(data), data)
	}
	// Strategy 4: Random chunk sizes (including 0-length chunks)
	for round := range 4 {
		sizes := make([]int, 16)
		for i := range sizes {
			sizes[i] = rng.IntN(17)
		}
		sizes[0] = 0 // explicitly exercise empty chunk at start
		sizes[1] = 1 + rng.IntN(5)
		if got := runDashScannerChunked(data, sizes); got != want {
			t.Fatalf("%s: random chunk round %d sizes=%v state=%v != single-shot=%v (data=%q)",
				label, round, sizes, got, want, data)
		}
	}
	// Strategy 5: Exhaustive 2-way split at every single byte offset for short buffers
	if len(data) <= 128 {
		for cut := 0; cut <= len(data); cut++ {
			var sc dashPrefixScanner
			_ = sc.Feed(data[:cut])
			got := sc.Feed(data[cut:])
			if got != want {
				t.Fatalf("%s: split at %d/%d state=%v != single-shot=%v (data=%q)",
					label, cut, len(data), got, want, data)
			}
		}
	}
	// Strategy 6: Terminal state latching — once decided, arbitrary trailing bytes never change state.
	if want != dashPrefixNeedMore {
		trailing := []byte("<MPD xmlns=\"urn:mpeg:dash:schema:mpd:2011\"><html><!-- -->\x00\xff")
		if got := ref.Feed(trailing); got != want {
			t.Fatalf("%s: terminal state %v mutated to %v after trailing bytes", label, want, got)
		}
	}
	return want
}

func TestPropDashPrefixScannerChunkInvariance(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xda545ca1, 0x09112233))

	wsChars := []string{" ", "\t", "\r", "\n"}
	randWS := func(maxN int) string {
		n := rng.IntN(maxN + 1)
		var b strings.Builder
		for range n {
			b.WriteString(wsChars[rng.IntN(len(wsChars))])
		}
		return b.String()
	}

	randProlog := func() string {
		var b strings.Builder
		b.WriteString(randWS(4))
		if rng.IntN(2) == 0 {
			b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
			b.WriteString(randWS(3))
		}
		prologItems := rng.IntN(4)
		for range prologItems {
			switch rng.IntN(4) {
			case 0: // Comment with single dashes and '?' inside
				b.WriteString("<!-- dash - comment ? " + fmt.Sprintf("%d", rng.IntN(100)) + " -->")
			case 1: // Processing instruction with '?' inside
				b.WriteString("<?style href=\"x?a=1\" ?? ?>")
			case 2: // Simple DOCTYPE with quotes
				if rng.IntN(2) == 0 {
					b.WriteString(`<!DOCTYPE MPD SYSTEM "http://example.test/mpd>fake.dtd">`)
				} else {
					b.WriteString(`<!DOCTYPE MPD PUBLIC '-//TEST//DTD>' 'a>b'>`)
				}
			case 3: // DOCTYPE with internal subset containing comment, PI, entity with '>' and quotes
				b.WriteString(`<!DOCTYPE MPD [<!ENTITY x "a>b"> <!-- inner ]> --> <?pi ]> ?> <!ELEMENT MPD ANY>]>`)
			}
			b.WriteString(randWS(3))
		}
		return b.String()
	}

	validPrefixes := []string{"", "mpd:", "dash:", "ns_1.2-a:", "媒体:", "αβγ:", "x:"}
	validDelims := []string{" ", "\t", "\r", "\n", ">", "/>"}
	invalidRoots := []string{
		"html", "HTML", "MPD2", "mpd", "Mpd", "ns:MPDX", "ns:mpd",
		":MPD", "a:b:MPD", "1bad:MPD", "-bad:MPD", ".bad:MPD", "rss", "xml",
	}

	// 1. 200 random valid MPD documents -> must ALWAYS classify as dashPrefixMPD and be chunk-invariant.
	for trial := range 200 {
		prefix := validPrefixes[rng.IntN(len(validPrefixes))]
		delim := validDelims[rng.IntN(len(validDelims))]
		tail := `xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic"></MPD>`
		if delim == "/>" {
			tail = ""
		} else if delim == ">" {
			tail = "</" + prefix + "MPD>"
		}
		doc := []byte(randProlog() + "<" + prefix + "MPD" + delim + tail)
		got := assertDashChunkInvariance(t, fmt.Sprintf("validMPD#%d", trial), doc, rng)
		if got != dashPrefixMPD {
			t.Fatalf("validMPD#%d classified as %v, want dashPrefixMPD; doc=%q", trial, got, doc)
		}
	}

	// 2. 150 random non-DASH XML / HTML / malformed documents -> must ALWAYS classify as dashPrefixNotDASH and be chunk-invariant.
	for trial := range 150 {
		var doc []byte
		switch trial % 5 {
		case 0:
			root := invalidRoots[rng.IntN(len(invalidRoots))]
			doc = []byte(randProlog() + "<" + root + " attr=\"1\"></" + root + ">")
		case 1:
			// Malformed comment opener <!-x or NUL byte inside comment
			if trial%2 == 0 {
				doc = []byte(randProlog() + "<!- bad comment --><MPD/>")
			} else {
				doc = []byte(randProlog() + "<!-- nul\x00in comment --><MPD/>")
			}
		case 2:
			// Leading garbage before '<'
			doc = []byte(randWS(2) + "not-xml <MPD/>")
		case 3:
			// Self-closing slash followed by non-'>'
			doc = []byte(randProlog() + "<MPD/ >")
		case 4:
			// Truncated/invalid UTF-8 inside root prefix
			doc = []byte(randProlog() + "<\xff\xfe:MPD>")
		}
		got := assertDashChunkInvariance(t, fmt.Sprintf("invalidDoc#%d", trial), doc, rng)
		if got != dashPrefixNotDASH {
			t.Fatalf("invalidDoc#%d classified as %v, want dashPrefixNotDASH; doc=%q", trial, got, doc)
		}
	}

	// 3. 100 random arbitrary byte streams & truncated valid MPDs -> chunk-invariant (any state allowed).
	for trial := range 100 {
		var doc []byte
		if trial%2 == 0 {
			full := []byte(randProlog() + "<" + validPrefixes[rng.IntN(len(validPrefixes))] + "MPD>")
			cut := rng.IntN(len(full) + 1)
			doc = full[:cut]
		} else {
			n := rng.IntN(96)
			doc = make([]byte, n)
			alphabet := []byte("<>?!-[]\"': \t\r\nMPDmpdDOCTYPE\xc2\xa0\xe5\xaa\x92\xff")
			for i := range n {
				if rng.IntN(4) == 0 {
					doc[i] = byte(rng.IntN(256))
				} else {
					doc[i] = alphabet[rng.IntN(len(alphabet))]
				}
			}
		}
		assertDashChunkInvariance(t, fmt.Sprintf("arbitrary#%d", trial), doc, rng)
	}
}

func FuzzDashPrefixScanner(f *testing.F) {
	seeds := [][]byte{
		[]byte(`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011"/>`),
		[]byte("  \t\r\n<!-- c1 --><?pi a?b ?><!DOCTYPE MPD [<!ENTITY x \"a>b\"><!-- c2 -->]><dash:MPD >"),
		[]byte("<媒体:MPD/>"),
		[]byte("<!DOCTYPE html><html><body>404</body></html>"),
		[]byte("<MPD2></MPD2>"),
		[]byte("<mpd></mpd>"),
		[]byte("<!-- bad -- comment --><MPD/>"),
		[]byte("<MPD/x>"),
		[]byte("<?xml version=\"1.0\"?>"),
		[]byte("<:MPD>"),
		[]byte("<\xc0\xaf:MPD>"),
		{},
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 16*1024 {
			data = data[:16*1024]
		}
		var single dashPrefixScanner
		want := single.Feed(data)

		// 1-byte chunks
		if got := runDashScannerChunked(data, []int{1}); got != want {
			t.Fatalf("1-byte chunk state=%v != single-shot=%v for %q", got, want, data)
		}
		// 3-byte chunks
		if got := runDashScannerChunked(data, []int{3}); got != want {
			t.Fatalf("3-byte chunk state=%v != single-shot=%v for %q", got, want, data)
		}
		// Deterministic pseudo-random chunks derived from data bytes
		var seed uint64 = uint64(len(data)) + 1
		for i := 0; i < len(data) && i < 16; i++ {
			seed = seed*131 + uint64(data[i])
		}
		rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
		sizes := make([]int, 12)
		sizes[0] = 0
		for i := 1; i < len(sizes); i++ {
			sizes[i] = 1 + rng.IntN(11)
		}
		if got := runDashScannerChunked(data, sizes); got != want {
			t.Fatalf("random chunk sizes=%v state=%v != single-shot=%v for %q", sizes, got, want, data)
		}
	})
}
