package epg

// BUG-162 regression tests: the tolerant scanner used to walk raw bytes, so an
// XMLTV feed declaring GBK, GB2312, GB18030, ISO-8859-1 or Windows-1252 lost
// every non-ASCII rune to U+FFFD whenever the strict decoder failed (an
// unescaped '&' in Chinese text is enough) or HybridScanner.Parse ran directly.

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"
)

func gbkBytes(t *testing.T, text string) []byte {
	t.Helper()
	out, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte(text))
	if err != nil {
		t.Fatalf("encode GBK: %v", err)
	}
	return out
}

func gb18030Bytes(t *testing.T, text string) []byte {
	t.Helper()
	out, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte(text))
	if err != nil {
		t.Fatalf("encode GB18030: %v", err)
	}
	return out
}

// legacyXMLTVFeed builds a feed whose text fields the strict decoder cannot
// parse (an unescaped '&') so every parse takes the lenient scanner, and whose
// bytes are encoded with encode.
func legacyXMLTVFeed(declaration, title, displayName string, encode func(string) []byte) []byte {
	var buf bytes.Buffer
	buf.WriteString(declaration)
	buf.WriteString(`<tv><channel id="c1"><display-name>`)
	buf.Write(encode(displayName))
	buf.WriteString(`</display-name></channel><programme channel="c1" start="20260101120000 +0800" stop="20260101130000 +0800"><title>`)
	// The raw '&' is what makes this feed malformed; the strict decoder stops
	// here and the tolerant scanner finishes the job.
	buf.Write(encode(title))
	buf.WriteString(`</title></programme></tv>`)
	return buf.Bytes()
}

// assertLegacyGuide checks that both the channel name and the programme title
// survived transcoding intact.
func assertLegacyGuide(t *testing.T, guide *Guide, err error, wantName, wantTitle string) {
	t.Helper()
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(guide.Channels) != 1 || len(guide.Channels[0].Names) != 1 {
		t.Fatalf("channels = %+v, want one channel with one name", guide.Channels)
	}
	if got := guide.Channels[0].Names[0]; got != wantName {
		t.Fatalf("channel name = %q, want %q", got, wantName)
	}
	programs := guide.ProgramsByChannel["c1"]
	if len(programs) != 1 {
		t.Fatalf("programmes = %d, want 1", len(programs))
	}
	if got := programs[0].Title; got != wantTitle {
		t.Fatalf("programme title = %q, want %q", got, wantTitle)
	}
}

func TestBug162GBKFeedThroughParseXMLTV(t *testing.T) {
	const title = "新闻 & 天气"
	const name = "综合频道"
	feed := legacyXMLTVFeed(`<?xml version="1.0" encoding="GBK"?>`, title, name, func(s string) []byte {
		return gbkBytes(t, s)
	})
	for _, tc := range []struct {
		name string
		read func(t *testing.T) io.Reader
	}{
		{"streaming", func(t *testing.T) io.Reader { return struct{ io.Reader }{bytes.NewReader(feed)} }},
		{"seekable", func(t *testing.T) io.Reader { return bytes.NewReader(feed) }},
		{"gzip", func(t *testing.T) io.Reader { return bytes.NewReader(gzipBytes(t, feed)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guide, err := ParseXMLTV(tc.read(t))
			assertLegacyGuide(t, guide, err, name, title)
		})
	}
}

func TestBug162ClockwiseCharsetLabels(t *testing.T) {
	const title = "新闻 & 天气"
	const name = "综合频道"
	cases := []struct {
		label  string
		encode func(string) []byte
	}{
		{"GBK", func(s string) []byte { return gbkBytes(t, s) }},
		{"gb2312", func(s string) []byte { return gbkBytes(t, s) }},
		{"GB18030", func(s string) []byte { return gb18030Bytes(t, s) }},
		{"GbK", func(s string) []byte { return gbkBytes(t, s) }},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			// Single-quoted declaration exercises the quote handling.
			feed := legacyXMLTVFeed(`<?xml version='1.0' encoding='`+tc.label+`'?>`, title, name, tc.encode)
			guide, err := (HybridScanner{}).Parse(bytes.NewReader(feed))
			assertLegacyGuide(t, guide, err, name, title)
		})
	}
}

func TestBug162Latin1AndWindows1252Feeds(t *testing.T) {
	const name = "Chaîne Été"
	for _, tc := range []struct {
		label  string
		title  string
		encode func(string) []byte
	}{
		{"ISO-8859-1", "Café\u0085 & Thé", func(s string) []byte {
			out, err := charmap.ISO8859_1.NewEncoder().Bytes([]byte(s))
			if err != nil {
				t.Fatalf("encode ISO-8859-1: %v", err)
			}
			return out
		}},
		{"Windows-1252", "Café… & Thé", func(s string) []byte {
			out, err := charmap.Windows1252.NewEncoder().Bytes([]byte(s))
			if err != nil {
				t.Fatalf("encode Windows-1252: %v", err)
			}
			return out
		}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			feed := legacyXMLTVFeed(`<?xml version="1.0" encoding="`+tc.label+`"?>`, tc.title, name, tc.encode)
			guide, err := ParseXMLTV(bytes.NewReader(feed))
			assertLegacyGuide(t, guide, err, name, tc.title)

			// The same feed must also survive a direct scanner call.
			direct, err := (HybridScanner{}).Parse(bytes.NewReader(feed))
			assertLegacyGuide(t, direct, err, name, tc.title)
		})
	}
}

func TestBug162Big5WithSpacedDeclaration(t *testing.T) {
	const title, name = "新聞 & 天氣", "綜合頻道"
	feed := legacyXMLTVFeed("\ufeff \n<?XmL version='1.0' ENCODING \t= \n 'Big5' ?>", title, name, func(s string) []byte {
		encoded, err := traditionalchinese.Big5.NewEncoder().Bytes([]byte(s))
		if err != nil {
			t.Fatalf("encode Big5: %v", err)
		}
		return encoded
	})
	guide, err := ParseXMLTV(bytes.NewReader(feed))
	assertLegacyGuide(t, guide, err, name, title)
	direct, err := (HybridScanner{}).Parse(bytes.NewReader(feed))
	assertLegacyGuide(t, direct, err, name, title)
}

// TestBug162UTF8FeedUntouched proves the new decode step does not disturb the
// common UTF-8 path, including a feed with no declaration at all.
func TestBug162UTF8FeedUntouched(t *testing.T) {
	for _, feed := range []string{
		string(round56Guide("新闻 & 天气")),
		`<?xml version="1.0" encoding="utf-8"?>` + round56Guide("新闻 & 天气"),
		`<?xml version="1.0" encoding="UTF-8"?>` + round56Guide("新闻 & 天气"),
	} {
		guide, err := ParseXMLTV(strings.NewReader(feed))
		if err != nil {
			t.Fatalf("parse UTF-8 feed: %v", err)
		}
		programs := guide.ProgramsByChannel["c1"]
		if len(programs) != 1 || programs[0].Title != "新闻 & 天气" {
			t.Fatalf("programmes = %+v, want the original UTF-8 title", programs)
		}
	}
}

// TestBug162UnknownCharsetFallsBack proves an undecodable label leaves the
// capture intact instead of failing the whole feed.
func TestBug162UnknownCharsetFallsBack(t *testing.T) {
	for _, label := range []string{"x-not-a-charset", "replacement"} {
		t.Run(label, func(t *testing.T) {
			feed := legacyXMLTVFeed(`<?xml version="1.0" encoding="`+label+`"?>`, "Plain & Title", "Name", func(s string) []byte {
				return []byte(s)
			})
			guide, err := ParseXMLTV(bytes.NewReader(feed))
			assertLegacyGuide(t, guide, err, "Name", "Plain & Title")
			direct, err := (HybridScanner{}).Parse(bytes.NewReader(feed))
			assertLegacyGuide(t, direct, err, "Name", "Plain & Title")
		})
	}
}

func TestBug162HybridScannerUTF16Direct(t *testing.T) {
	const title, name = "新闻 & 天气", "综合"
	raw := legacyXMLTVFeed(`<?xml version="1.0" encoding="UTF-16"?>`, title, name, func(s string) []byte { return []byte(s) })
	for _, tc := range []struct {
		name   string
		endian unicode.Endianness
		bom    unicode.BOMPolicy
	}{
		{"LE with BOM", unicode.LittleEndian, unicode.UseBOM},
		{"BE with BOM", unicode.BigEndian, unicode.UseBOM},
		{"LE without BOM", unicode.LittleEndian, unicode.IgnoreBOM},
		{"BE without BOM", unicode.BigEndian, unicode.IgnoreBOM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := unicode.UTF16(tc.endian, tc.bom).NewEncoder().Bytes(raw)
			if err != nil {
				t.Fatalf("encode UTF-16: %v", err)
			}
			guide, err := (HybridScanner{}).Parse(bytes.NewReader(encoded))
			assertLegacyGuide(t, guide, err, name, title)
		})
	}
}

// TestBug162DecodedFeedStaysWithinSizeCap proves the transcode output is bounded
// by maxHybridScanBytes rather than letting a declaration expand the capture
// past the size the scanner already agreed to hold.
func TestBug162DecodedFeedStaysWithinSizeCap(t *testing.T) {
	// Each Windows-1252 euro sign becomes three UTF-8 bytes. The malformed
	// title forces ParseXMLTV to take its fallback before reading the padding.
	feed := legacyXMLTVFeed(`<?xml version="1.0" encoding="Windows-1252"?>`, "Plain & Title", "Name", func(s string) []byte { return []byte(s) })
	feed = append(feed, []byte("<!--")...)
	feed = append(feed, bytes.Repeat([]byte{0x80}, maxHybridScanBytes/3+1)...)
	feed = append(feed, []byte("-->")...)
	if len(feed) > maxLenientXMLTVBytes {
		t.Fatalf("test premise: raw feed is %d bytes, over the lenient feed cap", len(feed))
	}
	if _, err := (HybridScanner{}).Parse(bytes.NewReader(feed)); !errors.Is(err, errXMLTVResponseTooLarge) {
		t.Fatalf("HybridScanner.Parse err = %v, want errXMLTVResponseTooLarge", err)
	}
	if _, err := ParseXMLTV(bytes.NewReader(feed)); !errors.Is(err, errXMLTVResponseTooLarge) {
		t.Fatalf("ParseXMLTV err = %v, want errXMLTVResponseTooLarge", err)
	}
}

// utf8BOMString returns the UTF-8 byte order mark as a string literal, kept out
// of the source text so the compiler does not reject it.
func utf8BOMString() string {
	return string([]byte{0xef, 0xbb, 0xbf})
}

// TestDeclaredXMLCharset pins the declaration reader: both quote styles, any
// case, with the declaration preceded by a BOM or whitespace.
func TestDeclaredXMLCharset(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{`<?xml version="1.0" encoding="GBK"?><tv/>`, "gbk"},
		{`<?xml version='1.0' encoding='gb18030'?><tv/>`, "gb18030"},
		{`<?xml version="1.0" encoding="windows-1252" ?><tv/>`, "windows-1252"},
		{`<?xml version="1.0"?><tv/>`, ""},
		{`<tv/>`, ""},
		{utf8BOMString() + `<?xml version="1.0" encoding="Big5"?><tv/>`, "big5"},
		{utf8BOMString() + " \n<?XmL version='1.0' ENCODING \t= \n ' Big5 ' ?>", "big5"},
		{"  \n<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?>", "iso-8859-1"},
		{`<?xml-stylesheet encoding="GBK"?><tv/>`, ""},
		{`<?xml version="encoding='GBK'"?><tv/>`, ""},
		{`<?xml version="1.0" encoding=utf-8?><tv/>`, ""},
		{`<?xml version="1.0" encoding="unterminated><tv/>`, ""},
	}
	for _, tc := range cases {
		if got := declaredXMLCharset([]byte(tc.in)); got != tc.want {
			t.Fatalf("declaredXMLCharset(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
