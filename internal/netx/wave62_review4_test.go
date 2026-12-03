package netx

import (
	"strings"
	"testing"
	"time"
)

// feedIPTVHeader feeds body to a fresh scanner in chunks of the requested size.
func feedIPTVHeader(body string, chunk int) (*IPTVHeaderScanner, IPTVHeaderState) {
	var scanner IPTVHeaderScanner
	state := IPTVHeaderNeedMore
	for i := 0; i < len(body); i += chunk {
		end := min(i+chunk, len(body))
		state = scanner.Feed([]byte(body[i:end]))
	}
	return &scanner, state
}

// TestWave62IPTVHeaderScanner pins the streaming grammar against the
// whole-prefix classifier the scan probe used before, including chunk-boundary
// independence.
func TestWave62IPTVHeaderScanner(t *testing.T) {
	tests := []struct {
		name string
		body string
		want IPTVHeaderState
	}{
		{"attribute header", "#EXTM3U url-tvg=\"https://epg.example/guide.xml\"\n", IPTVHeaderComplete},
		{"multiple attributes", "#EXTM3U url-tvg=\"a,b c\" catchup=append\r\n", IPTVHeaderComplete},
		{"bare signature line", "#EXTM3U\n", IPTVHeaderNotIPTV},
		{"bare signature with spaces", "#EXTM3U   \n", IPTVHeaderNotIPTV},
		{"junk after signature", "#EXTM3U junk\n", IPTVHeaderNotIPTV},
		{"space after equals", "#EXTM3U a= \n", IPTVHeaderNotIPTV},
		{"name then space", "#EXTM3U a b=1\n", IPTVHeaderNotIPTV},
		{"bare trailing name after attribute", "#EXTM3U a=1 b\n", IPTVHeaderComplete},
		{"bare trailing name alone", "#EXTM3U b\n", IPTVHeaderNotIPTV},
		{"line ends after equals", "#EXTM3U a=\n", IPTVHeaderComplete},
		{"unquoted value", "#EXTM3U catchup=append\n", IPTVHeaderComplete},
		{"quoted value cut by line end", "#EXTM3U url-tvg=\"https://a\n", IPTVHeaderComplete},
		{"non-name byte", "#EXTM3U \"x\"\n", IPTVHeaderNotIPTV},
	}
	for _, tc := range tests {
		for _, chunk := range []int{1, 2, 3, len(tc.body)} {
			t.Run(tc.name, func(t *testing.T) {
				_, got := feedIPTVHeader(tc.body, chunk)
				if got != tc.want {
					t.Fatalf("Feed(%q in %d-byte chunks) = %v, want %v", tc.body, chunk, got, tc.want)
				}
			})
		}
	}

	// An unfinished header is pending: more bytes may complete it.
	var pending IPTVHeaderScanner
	if got := pending.Feed([]byte("#EXTM3U url-tvg=\"https://epg.example/gui")); got != IPTVHeaderNeedMore || !pending.Pending() {
		t.Fatalf("unterminated attribute header = %v pending=%v, want NeedMore", got, pending.Pending())
	}
	if pending.Complete() {
		t.Fatal("unterminated attribute header reported complete")
	}
}

// TestWave62IPTVHeaderCutoff pins the sample-window classification: a header
// cut after only the signature stays pending at a mid-representation cutoff so
// the MIME fallback is never opened for it, while a true end resolves it.
func TestWave62IPTVHeaderCutoff(t *testing.T) {
	var plain IPTVHeaderScanner
	plain.Feed([]byte("#EXTM3U "))
	if plain.Cutoff(false) || !plain.Pending() {
		t.Fatalf("mid-representation cutoff: complete=%v pending=%v, want pending", plain.Complete(), plain.Pending())
	}
	if plain.Cutoff(true) || plain.Pending() {
		t.Fatalf("true end: complete=%v pending=%v, want rejected", plain.Complete(), plain.Pending())
	}

	var attribute IPTVHeaderScanner
	attribute.Feed([]byte("#EXTM3U url-tvg"))
	if attribute.Cutoff(false) || !attribute.Pending() {
		t.Fatal("bare attribute name at a mid-representation cutoff must stay pending")
	}
	attribute.Feed([]byte("=\"https://epg.example/guide.xml\""))
	if !attribute.Cutoff(false) || !attribute.Complete() {
		t.Fatal("unterminated attribute value at a cutoff must classify as an IPTV header")
	}

	var value IPTVHeaderScanner
	value.Feed([]byte("#EXTM3U url-tvg=\""))
	if !value.Cutoff(true) || !value.Complete() {
		t.Fatal("a value cut at the true end must classify as an IPTV header")
	}
}

// TestWave62IPTVHeaderScannerLinear pins single-pass feeding: a 64 KiB header
// delivered one byte at a time must complete in linear time and leave each
// byte examined once.
func TestWave62IPTVHeaderScannerLinear(t *testing.T) {
	body := "#EXTM3U url-tvg=\"" + strings.Repeat("a", 60<<10)
	start := time.Now()
	var scanner IPTVHeaderScanner
	for i := 0; i < len(body); i++ {
		scanner.Feed([]byte{body[i]})
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("1-byte feeds took %v, want linear time", elapsed)
	}
	if !scanner.Pending() {
		t.Fatal("unterminated quoted value is not pending")
	}
}
