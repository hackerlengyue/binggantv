package epg

// Wave-4 Lane J2: a valid guide larger than maxLenientXMLTVBytes but within the
// streaming limit must keep its strict result even when it holds no
// <programme> elements. The zero-programme fallback used to rescan it through
// the capped tolerant path and report a false "XMLTV feed exceeds 256 MiB"
// error, so the guide could never be cached.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// wave4LaneJ2Padding is a one-MiB XML comment. Padding with comments inflates
// the feed without crossing the per-token cap or adding records.
var wave4LaneJ2Padding = "<!--" + strings.Repeat("x", (1<<20)-len("<!--")-len("-->")) + "-->"

// wave4LaneJ2ChannelOnlyFeed builds a well-formed XMLTV document with three
// <channel> entries, optional programmes, and comment padding up to size bytes.
// The final comment may push it past size, so callers assert a lower bound.
func wave4LaneJ2ChannelOnlyFeed(size int, withProgramme bool) []byte {
	var b bytes.Buffer
	b.Grow(size + 2<<20)
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><tv>`)
	b.WriteString(`<channel id="c1"><display-name>One</display-name></channel>`)
	b.WriteString(`<channel id="c2"><display-name>Two</display-name></channel>`)
	b.WriteString(`<channel id="c3"><display-name>Three</display-name></channel>`)
	if withProgramme {
		b.WriteString(`<programme channel="c1" start="20260101120000" stop="20260101130000"><title>P</title></programme>`)
	}
	for b.Len() < size {
		b.WriteString(wave4LaneJ2Padding)
	}
	b.WriteString(`</tv>`)
	return b.Bytes()
}

// wave4LaneJ2MalformedFeed starts a channel tag it never closes, behind valid
// filler records, so the strict decoder reports a syntax error.
func wave4LaneJ2MalformedFeed(size int) []byte {
	var b bytes.Buffer
	b.Grow(size + 1024)
	b.WriteString(`<tv><broken`)
	const chunk = `<channel id="m"/><programme channel="c1" start="20261128080000" stop="20261128090000"><title>T</title></programme>`
	for b.Len() < size {
		b.WriteString(chunk)
	}
	return b.Bytes()
}

func wave4LaneJ2WantChannelMetadata(t *testing.T, guide *Guide) {
	t.Helper()
	want := map[string]string{"c1": "One", "c2": "Two", "c3": "Three"}
	if len(guide.Channels) != len(want) {
		t.Fatalf("guide kept %d channels, want %d: %+v", len(guide.Channels), len(want), guide.Channels)
	}
	for _, channel := range guide.Channels {
		name, ok := want[channel.ID]
		if !ok {
			t.Fatalf("unexpected channel %q: %+v", channel.ID, guide.Channels)
		}
		if len(channel.Names) != 1 || channel.Names[0] != name {
			t.Fatalf("channel %q names = %v, want [%q]", channel.ID, channel.Names, name)
		}
	}
	if got := len(guide.ProgramsByChannel); got != 0 {
		t.Fatalf("guide has %d programme channels, want none", got)
	}
}

// TestWave4LaneJ2ValidChannelOnlyFeedPastLenientCap pins the reported bug: a
// valid >16 MiB feed without <programme> elements is not an oversized feed.
// Both the seekable rewind path and the spooled replay path must return the
// strict guide with its channel metadata intact.
func TestWave4LaneJ2ValidChannelOnlyFeedPastLenientCap(t *testing.T) {
	feed := wave4LaneJ2ChannelOnlyFeed(maxLenientXMLTVBytes+(1<<20), false)
	if len(feed) <= maxLenientXMLTVBytes {
		t.Fatalf("test premise: feed is %d bytes, want over the %d-byte lenient cap", len(feed), maxLenientXMLTVBytes)
	}
	if int64(len(feed)) > maxXMLTVBytes {
		t.Fatalf("test premise: feed is %d bytes, over the streaming cap", len(feed))
	}

	for name, r := range map[string]io.Reader{
		"seekable":     bytes.NewReader(feed),
		"non-seekable": struct{ io.Reader }{bytes.NewReader(feed)},
	} {
		t.Run(name, func(t *testing.T) {
			guide, err := ParseXMLTV(r)
			if err != nil {
				t.Fatalf("valid channel-only feed err = %v, want nil", err)
			}
			wave4LaneJ2WantChannelMetadata(t, guide)
		})
	}
}

// TestWave4LaneJ2ValidChannelOnlyFeedUnderLenientCap guards the ordinary
// tolerant path for a valid feed that fits the lenient capture.
func TestWave4LaneJ2ValidChannelOnlyFeedUnderLenientCap(t *testing.T) {
	feed := wave4LaneJ2ChannelOnlyFeed(1<<20, false)
	if len(feed) > maxLenientXMLTVBytes {
		t.Fatalf("test premise: feed is %d bytes, want under the lenient cap", len(feed))
	}
	for name, r := range map[string]io.Reader{
		"seekable":     bytes.NewReader(feed),
		"non-seekable": struct{ io.Reader }{bytes.NewReader(feed)},
	} {
		t.Run(name, func(t *testing.T) {
			guide, err := ParseXMLTV(r)
			if err != nil {
				t.Fatalf("valid channel-only feed err = %v, want nil", err)
			}
			wave4LaneJ2WantChannelMetadata(t, guide)
		})
	}
}

// TestWave4LaneJ2MalformedFeedPastLenientCapStillTooLarge proves the fix does
// not let a malformed >16 MiB feed through: without a successful strict pass
// there is no guide to preserve, and the feed is still reported as too large to
// salvage tolerantly.
func TestWave4LaneJ2MalformedFeedPastLenientCapStillTooLarge(t *testing.T) {
	feed := wave4LaneJ2MalformedFeed(maxLenientXMLTVBytes + 1)
	if len(feed) <= maxLenientXMLTVBytes {
		t.Fatalf("test premise: feed is %d bytes, want over the lenient cap", len(feed))
	}

	for name, r := range map[string]io.Reader{
		"seekable":     bytes.NewReader(feed),
		"non-seekable": struct{ io.Reader }{bytes.NewReader(feed)},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseXMLTV(r); !errors.Is(err, errXMLTVLenientTooLarge) {
				t.Fatalf("malformed >16 MiB feed err = %v, want errXMLTVLenientTooLarge", err)
			}
		})
	}
}

// TestWave4LaneJ2OversizedFeedStillTooLarge proves feeds that genuinely exceed
// the streaming limit are still rejected as errXMLTVResponseTooLarge on both
// paths, with and without <programme> elements, so the lenient-cap fix cannot
// mask the real size limit. A small custom limit keeps the test fast.
func TestWave4LaneJ2OversizedFeedStillTooLarge(t *testing.T) {
	const limit = 512 << 10
	started := time.Now()
	for _, withProgramme := range []bool{false, true} {
		name := "channel-only"
		if withProgramme {
			name = "with-programmes"
		}
		t.Run(name, func(t *testing.T) {
			feed := wave4LaneJ2ChannelOnlyFeed(limit+(1<<20), withProgramme)
			if int64(len(feed)) <= limit {
				t.Fatalf("test premise: feed is %d bytes, want over the %d-byte limit", len(feed), limit)
			}

			_, err := parseXMLTVSeekable(context.Background(), bytes.NewReader(feed), 0, limit, started)
			if !errors.Is(err, errXMLTVResponseTooLarge) {
				t.Fatalf("seekable oversized feed err = %v, want errXMLTVResponseTooLarge", err)
			}

			_, err = parseXMLTVWithLimit(struct{ io.Reader }{bytes.NewReader(feed)}, limit, started)
			if !errors.Is(err, errXMLTVResponseTooLarge) {
				t.Fatalf("non-seekable oversized feed err = %v, want errXMLTVResponseTooLarge", err)
			}
		})
	}
}
