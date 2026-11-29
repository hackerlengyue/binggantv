package m3u

// Round58 Codex sign-off fix P0-6: unknown #EXTINF attributes are discarded, so
// they must never size the retained channel maps nor inflate the parser's
// reusable attribute scratch map.

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"kankan/internal/model"
)

// round58CodexPlaylist builds a playlist whose #EXTINF lines carry either
// unsupported attributes or same-length padding that is not an attribute.
func round58CodexPlaylist(channels, tokens int, attributes bool) string {
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n")
	for i := 0; i < channels; i++ {
		sb.WriteString("#EXTINF:-1")
		for j := 0; j < tokens; j++ {
			if attributes {
				fmt.Fprintf(&sb, ` custom-%03d="vvv"`, j)
			} else {
				// Same byte length as the attribute token but without `="`, so the
				// scanner skips it and nothing is retained from it.
				fmt.Fprintf(&sb, ` padpadpadpad-%03d`, j)
			}
		}
		fmt.Fprintf(&sb, ",频道 %d\nhttp://example.com/%d.m3u8\n", i, i)
	}
	return sb.String()
}

// round58CodexParseAllocated parses content and reports the cumulative bytes the
// parse allocated. Cumulative allocation is monotonic (unlike live-heap samples,
// which depend on sweep timing), and the equal-sized control playlist cancels
// the line buffers, so the difference isolates what each channel map reserves.
func round58CodexParseAllocated(t *testing.T, content string, wantChannels int) int64 {
	t.Helper()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	res, err := ParseString(content)
	if err != nil {
		t.Fatalf("ParseString: %v", err)
	}
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if len(res.Channels) != wantChannels {
		t.Fatalf("channels = %d, want %d", len(res.Channels), wantChannels)
	}
	runtime.KeepAlive(res)
	return int64(after.TotalAlloc - before.TotalAlloc)
}

func TestRound58CodexUnknownAttributesDoNotInflateChannelMaps(t *testing.T) {
	// Every retained channel must only carry supported fields.
	const probeChannels = 4
	probe, err := ParseString(round58CodexPlaylist(probeChannels, 300, true))
	if err != nil {
		t.Fatalf("ParseString(probe): %v", err)
	}
	if len(probe.Channels) != probeChannels {
		t.Fatalf("probe channels = %d, want %d", len(probe.Channels), probeChannels)
	}
	for i, ch := range probe.Channels {
		if len(ch) > 8 {
			t.Fatalf("channel %d map has %d keys for a line with no supported attributes", i, len(ch))
		}
		for k := range ch {
			if strings.HasPrefix(k, "custom-") {
				t.Fatalf("channel %d retained unsupported attribute %q", i, k)
			}
			if _, ok := knownChannelAttrKeys[k]; ok {
				continue
			}
			switch k {
			case model.KeyName, model.KeyGroupTitle, model.KeyURL, model.KeyChannelKey, model.KeyEntryID:
			default:
				t.Fatalf("channel %d has unexpected key %q", i, k)
			}
		}
	}

	// Comparing against an equal-sized playlist whose lines carry no attributes
	// isolates the per-channel map reservation: only the unknown attributes
	// differ. One channel map sized from the raw attribute count allocates
	// several KiB, so 128 channels put any reversion far above the threshold
	// while the fixed sizing stays at a few KiB.
	const (
		channels  = 128
		tokens    = 300
		tolerance = 128 << 10
	)
	attributed := round58CodexPlaylist(channels, tokens, true)
	padded := round58CodexPlaylist(channels, tokens, false)
	if len(attributed) != len(padded) {
		t.Fatalf("playlist sizes differ: attributed=%d padded=%d", len(attributed), len(padded))
	}

	attributedAllocated := round58CodexParseAllocated(t, attributed, channels)
	paddedAllocated := round58CodexParseAllocated(t, padded, channels)
	runtime.KeepAlive(attributed)
	runtime.KeepAlive(padded)
	t.Logf("parse allocations: attributed=%d padded=%d diff=%d", attributedAllocated, paddedAllocated, attributedAllocated-paddedAllocated)
	if diff := attributedAllocated - paddedAllocated; diff > tolerance {
		t.Fatalf("%d unknown attributes per channel allocated %d extra bytes (attributed=%d padded=%d), want <= %d",
			tokens, diff, attributedAllocated, paddedAllocated, tolerance)
	}
}

// TestRound58CodexRecognizedAttrsSurviveUnknownFlood reproduces P1: the attribute
// scanner used to stop once the scratch map held a fixed number of attributes,
// so a channel carrying many unknown attributes before its real ones silently
// lost every recognized field (including the x-kankan-route marker). The scan
// must cover the whole line while unknown attributes still cost no map space.
func TestRound58CodexRecognizedAttrsSurviveUnknownFlood(t *testing.T) {
	const unknown = 100
	var flood strings.Builder
	for i := 0; i < unknown; i++ {
		fmt.Fprintf(&flood, ` custom-%03d="vvv"`, i)
	}
	input := "#EXTM3U\n" +
		`#EXTINF:-1 tvg-id="base",Base` + "\n" +
		"http://a.example/base.m3u8\n" +
		"#EXTINF:-1" + flood.String() +
		` http-user-agent="MyUA" http-referrer="https://ref.example" group-title="Sports" tvg-id="ch1" x-kankan-route="1",Alt` + "\n" +
		"http://a.example/alt.m3u8\n" +
		`#EXTINF:-1 tvg-id="plain",Plain` + "\n" +
		"http://a.example/plain.m3u8\n"

	res, err := ParseString(input)
	if err != nil {
		t.Fatalf("ParseString: %v", err)
	}
	if len(res.Channels) != 2 {
		t.Fatalf("channels = %d, want 2 (the x-kankan-route line must stay an alt route)", len(res.Channels))
	}

	subs := res.Channels[0].SubChannels()
	if len(subs) != 1 {
		t.Fatalf("alt routes = %d, want 1: x-kankan-route after %d unknown attributes was dropped", len(subs), unknown)
	}
	alt := subs[0]
	for k, want := range map[string]string{
		model.KeyHTTPUserAgent: "MyUA",
		model.KeyHTTPReferrer:  "https://ref.example",
		model.KeyGroupTitle:    "Sports",
		model.KeyTvgID:         "ch1",
		model.KeyName:          "Alt",
		model.KeyURL:           "http://a.example/alt.m3u8",
	} {
		if got := alt[k]; got != want {
			t.Fatalf("alt route %s = %q, want %q (full: %+v)", k, got, want, alt)
		}
	}
	// The retained channel map stays tiny: only supported keys are imported, so
	// 100 unknown attributes never reserve map buckets in the channel.
	if len(alt) > 8 {
		t.Fatalf("alt route map has %d keys for a line with %d unknown attributes: %+v", len(alt), unknown, alt)
	}
	for k := range alt {
		if strings.HasPrefix(k, "custom-") {
			t.Fatalf("unsupported attribute %q was retained: %+v", k, alt)
		}
	}

	// A following plain entry must not inherit any of the flooded line's fields.
	plain := res.Channels[1]
	if plain[model.KeyHTTPUserAgent] != "" || plain[model.KeyHTTPReferrer] != "" ||
		plain.Group() != model.DefaultUncategorizedGroup || plain.Name() != "Plain" {
		t.Fatalf("entry after the flooded line leaked attributes: %+v", plain)
	}

	// Export keeps every recognized field and the internal route marker.
	exported := ExportM3U(res)
	for _, want := range []string{
		`http-user-agent="MyUA"`, `http-referrer="https://ref.example"`,
		`group-title="Sports"`, `tvg-id="ch1"`, `x-kankan-route="1"`,
	} {
		if !strings.Contains(exported, want) {
			t.Fatalf("export lost %s:\n%s", want, exported)
		}
	}
	if strings.Contains(exported, "custom-") {
		t.Fatalf("export leaked unsupported attributes:\n%s", exported)
	}
}
