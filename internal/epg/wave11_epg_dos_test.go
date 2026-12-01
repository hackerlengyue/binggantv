package epg

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ulikunitz/xz"
)

func TestXMLTVStructureTokenLimit(t *testing.T) {
	const size = 5 << 20
	for _, tc := range []struct {
		name, prefix, fill, suffix string
	}{
		{"comment", "<tv><!--", "x", "--></tv>"},
		{"attribute", `<tv source="`, "x", `"/>`},
		{"leading space", "\ufeff", " ", "<tv/>"},
		{"trailing space", "<tv/>", " ", ""},
		{"skipped subtree", "<tv><unknown><child><!--", "x", "--></child></unknown></tv>"},
		{"channel", "<tv><channel id='c'><!--", "x", "--></channel></tv>"},
		{"programme", "<tv><programme><!--", "x", "--></programme></tv>"},
		{"skipped text field subtree", "<tv><programme><desc><ignored><!--", "x", "--></ignored></desc></programme></tv>"},
		{"after charset conversion", `<?xml version="1.0" encoding="ISO-8859-1"?><tv><!--`, "x", "--></tv>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			feed := tc.prefix + strings.Repeat(tc.fill, size) + tc.suffix
			input := strings.NewReader(feed)
			guide, err := ParseXMLTV(struct{ io.Reader }{input})
			if guide != nil || !errors.Is(err, errXMLTVTokenTooLarge) {
				t.Fatalf("expected a token limit error, got guide=%v err=%v", guide != nil, err)
			}
			if n := len(feed) - input.Len(); n > len(tc.prefix)+maxXMLTVTokenBytes+2*xmltvBufferSize {
				t.Fatalf("parser consumed %d bytes before rejecting the token", n)
			}
		})
	}
}

func TestXMLTVSkippedElementDepthLimit(t *testing.T) {
	feed := "<tv>" + strings.Repeat("<ignored>", maxXMLTVSkipDepth+1) + strings.Repeat("</ignored>", maxXMLTVSkipDepth+1) + "</tv>"
	if _, err := ParseXMLTV(strings.NewReader(feed)); !errors.Is(err, errXMLTVElementTooDeep) {
		t.Fatalf("expected an element depth limit error, got %v", err)
	}
}

func TestXMLTVProgrammeChannelLimits(t *testing.T) {
	const start = "20260101000000 +0800"
	t.Run("count and promotion", func(t *testing.T) {
		b := newXMLTVBuilder()
		b.maxChannels = 2
		if err := b.addChannel("declared", nil); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := b.addProgramme(start, "", "implicit", "title", ""); err != nil {
				t.Fatal(err)
			}
		}
		before := b.channelTextBytes
		if want := int64(len("declared") + len("implicit")); before != want {
			t.Fatalf("channel IDs charged %d bytes, want %d", before, want)
		}
		if err := b.addChannel("implicit", []string{"name"}); err != nil {
			t.Fatal(err)
		}
		if b.channelTextBytes != before+int64(len("name")) {
			t.Fatalf("promotion charged bytes for an existing channel: %d -> %d", before, b.channelTextBytes)
		}
		if err := b.addProgramme(start, "", "excess", "title", ""); !errors.Is(err, errTooManyChannels) {
			t.Fatalf("expected a channel count error, got %v", err)
		}
		if len(b.guide.ProgramsByChannel) != 1 || len(b.guide.ProgramsByChannel["implicit"]) != 2 {
			t.Fatalf("programme map changed after rejection: %+v", b.guide.ProgramsByChannel)
		}
	})
	t.Run("text budget", func(t *testing.T) {
		b := newXMLTVBuilder()
		b.maxChannelBytes = 7
		for _, id := range []string{"abcd", "abcd", "efg"} {
			if err := b.addProgramme(start, "", id, "title", ""); err != nil {
				t.Fatal(err)
			}
		}
		if err := b.addProgramme(start, "", "h", "title", ""); !errors.Is(err, errChannelMetadataTooLarge) {
			t.Fatalf("expected a channel metadata error, got %v", err)
		}
	})
	t.Run("key length", func(t *testing.T) {
		b := newXMLTVBuilder()
		if err := b.addProgramme(start, "", strings.Repeat("c", maxXMLTVChannelIDBytes+1), "title", ""); !errors.Is(err, errChannelMetadataTooLarge) {
			t.Fatalf("expected a channel key length error, got %v", err)
		}
	})
}

func TestXMLTVBoundedTimestamps(t *testing.T) {
	const compact = "20260101000000 +0800"
	const fractional = "20260101000000.123456789 +08:00"
	const rfc = "2026-01-01T00:00:00Z"
	longFraction := "20260101000000." + strings.Repeat("1", 1024) + " +0800"
	tooLong := "20260101000000" + strings.Repeat(" ", 64) + "+0800"
	var feed strings.Builder
	feed.WriteString("<tv>")
	for _, tc := range []struct{ id, start, stop string }{
		{"compact", " " + compact + " ", " 20260101010000 +0800 "},
		{"fractional", fractional, ""},
		{"rfc", rfc, ""},
		{"too many digits", "20260101000000.1234567890 +0800", ""},
		{"rfc too many digits", "2026-01-01T00:00:00.1234567890Z", ""},
		{"long start", longFraction, ""},
		{"long stop", compact, longFraction},
		{"too long", tooLong, ""},
	} {
		feed.WriteString(`<programme channel="` + tc.id + `" start="` + tc.start + `" stop="` + tc.stop + `"><title>Title</title></programme>`)
	}
	feed.WriteString("</tv>")
	for _, tc := range []struct {
		name  string
		parse func(io.Reader) (*Guide, error)
	}{{"strict", ParseXMLTV}, {"hybrid", (HybridScanner{}).Parse}} {
		t.Run(tc.name, func(t *testing.T) {
			guide, err := tc.parse(strings.NewReader(feed.String()))
			if err != nil {
				t.Fatal(err)
			}
			if n := len(guide.ProgramsByChannel); n != 3 {
				t.Fatalf("expected three channels with valid timestamps, got %d", n)
			}
			for id, want := range map[string]string{"compact": compact, "fractional": fractional, "rfc": rfc} {
				p := guide.ProgramsByChannel[id]
				if len(p) != 1 || p[0].StartRaw != want {
					t.Fatalf("%s programmes = %+v, want start %q", id, p, want)
				}
			}
			if got := guide.ProgramsByChannel["compact"][0].StopRaw; got != "20260101010000 +0800" {
				t.Fatalf("stop timestamp retained as %q", got)
			}
		})
	}
}

func TestEPGRejectsMultipleXZLayers(t *testing.T) {
	endpoint, err := parseEndpoint("http://127.0.0.1/guide.xml.xz")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, encoding string
		payload        []byte
	}{
		{"repeated header", "xz, xz", xzXMLTV(t, xz.WriterConfig{DictCap: 4096}, xmlGuide)},
		{"header aliases", "x-Xz, xz", xzXMLTV(t, xz.WriterConfig{DictCap: 4096}, xmlGuide)},
		{"body signature", "xz", xzXMLTV(t, xz.WriterConfig{DictCap: 4096}, xzMagic)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: wave11XZTransport(tc.encoding, tc.payload)}
			body, err := openResponse(t.Context(), client, endpoint, nil)
			if err == nil {
				defer body.Close()
				_, err = io.Copy(io.Discard, body)
			}
			if !errors.Is(err, errMultipleXZLayers) {
				t.Fatalf("expected an XZ layer limit error, got %v", err)
			}
		})
	}
}

func TestEPGGuideCompressionCompatibility(t *testing.T) {
	endpoint, err := parseEndpoint("http://127.0.0.1/guide.xml")
	if err != nil {
		t.Fatal(err)
	}
	guideXML := "\ufeff" + strings.Replace(xmlGuide, "<tv>", "<!-- guide\nmetadata -->\n<tv>", 1)
	xzData := xzXMLTV(t, xz.WriterConfig{DictCap: 4096}, guideXML)
	for _, tc := range []struct {
		encoding string
		payload  []byte
	}{
		{"gzip", gzipBytes(t, []byte(guideXML))},
		{"xz, gzip", gzipBytes(t, xzData)},
	} {
		t.Run(tc.encoding, func(t *testing.T) {
			client := &http.Client{Transport: wave11XZTransport(tc.encoding, tc.payload)}
			body, err := openResponse(t.Context(), client, endpoint, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer body.Close()
			g, err := ParseXMLTV(body)
			if err != nil {
				t.Fatal(err)
			}
			if got := g.ProgramsByChannel["station-5"]; len(got) != 2 || got[0].Title != "News & Sports" {
				t.Fatalf("programmes = %+v", got)
			}
		})
	}
}

func TestFetchJSONXZLimits(t *testing.T) {
	endpoint, err := parseEndpoint("http://127.0.0.1/guide.json")
	if err != nil {
		t.Fatal(err)
	}
	const document = `{"epg_listings":[]}`
	payload := xzXMLTV(t, xz.WriterConfig{DictCap: 4096}, document)
	for _, encoding := range []string{"", "xz"} {
		t.Run("dictionary/"+encoding, func(t *testing.T) {
			valid := &http.Client{Transport: wave11XZTransport(encoding, payload)}
			got, err := fetchJSON(t.Context(), valid, endpoint, nil)
			if err != nil || string(got) != document {
				t.Fatalf("valid XZ JSON: got %q, err=%v", got, err)
			}
			oversized := bytes.Clone(payload)
			const property = xz.HeaderLen + 4
			if oversized[property-2] != 0x21 || oversized[property-1] != 1 {
				t.Fatal("unexpected XZ block layout")
			}
			oversized[property] = 25 // 24 MiB. The guard runs before the block CRC check.
			client := &http.Client{Transport: wave11XZTransport(encoding, oversized)}
			if _, err := fetchJSON(t.Context(), client, endpoint, nil); err == nil || !strings.Contains(err.Error(), "dictionary exceeds 16 MiB") {
				t.Fatalf("expected an XZ dictionary limit error, got %v", err)
			}
		})
	}
	t.Run("encoded input", func(t *testing.T) {
		// XZ permits zero padding in multiples of four bytes after a stream.
		padded := make([]byte, maxJSONBytes+4)
		copy(padded, payload)
		client := &http.Client{Transport: wave11XZTransport("xz", padded)}
		if _, err := fetchJSON(t.Context(), client, endpoint, nil); !errors.Is(err, errJSONResponseTooLarge) {
			t.Fatalf("expected the JSON byte limit error, got %v", err)
		}
	})
	t.Run("decoded output", func(t *testing.T) {
		oversized := xzXMLTV(t, xz.WriterConfig{DictCap: 4096}, document+strings.Repeat(" ", maxJSONBytes))
		client := &http.Client{Transport: wave11XZTransport("", oversized)}
		if _, err := fetchJSON(t.Context(), client, endpoint, nil); !errors.Is(err, errJSONResponseTooLarge) {
			t.Fatalf("expected the JSON byte limit error, got %v", err)
		}
	})
}

func wave11XZTransport(encoding string, payload []byte) roundTripFunc {
	return func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        http.Header{"Content-Encoding": {encoding}},
			Body:          io.NopCloser(bytes.NewReader(payload)),
			ContentLength: int64(len(payload)),
			Request:       req,
		}, nil
	}
}
