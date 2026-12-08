package subtitle

import (
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
)

// captionSRTText is ASCII so it encodes identically in every charset, which
// lets the timing assertions below focus on the decoder rather than the glyphs.
const captionSRTText = "1\r\n00:00:01,000 --> 00:00:03,000\r\nHi\r\n"

const captionSRTChinese = "1\r\n00:00:01,000 --> 00:00:03,000\r\n你好，世界\r\n"

const captionASSChinese = "[Script Info]\nScriptType: v4.00+\n[Events]\n" +
	"Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
	"Dialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,中文对白\n"

func TestParseASSMiddleTextField(t *testing.T) {
	raw := `[Events]
Format: Layer, Text, End, Start
Dialogue: 0,One, two\{\i1}Nthree{unfinished,0:00:03.00,0:00:01.00
Dialogue: 0,incomplete,0:00:03.00
Dialogue: 0,{\i1}Four\hfive\q\nsix,0:00:05.00,0:00:03.00
`
	want := []Cue{
		{Start: time.Second, End: 3 * time.Second, Text: "One, two three{unfinished"},
		{Start: 3 * time.Second, End: 5 * time.Second, Text: `Four five\q six`},
	}
	if got := ParseASS(raw); !slices.Equal(got, want) {
		t.Fatalf("ParseASS = %+v, want %+v", got, want)
	}
}

func captionUTF16Bytes(t *testing.T, text string, order binary.ByteOrder) []byte {
	t.Helper()
	units := utf16Encode(t, text)
	out := make([]byte, len(units)*2)
	for i, unit := range units {
		order.PutUint16(out[i*2:], unit)
	}
	return out
}

func utf16Encode(t *testing.T, text string) []uint16 {
	t.Helper()
	units := make([]uint16, 0, len(text))
	for _, r := range text {
		if r < 0x10000 {
			units = append(units, uint16(r))
			continue
		}
		high, low := utf16SurrogatePair(r)
		units = append(units, high, low)
	}
	return units
}

func utf16SurrogatePair(r rune) (uint16, uint16) {
	r -= 0x10000
	return uint16(0xD800 + (r >> 10)), uint16(0xDC00 + (r & 0x3FF))
}

func TestDecodeCaptionBytesBOMlessUTF16(t *testing.T) {
	oneCue := []Cue{{Start: time.Second, End: 3 * time.Second, Text: "Hi"}}
	for _, tc := range []struct {
		name  string
		order binary.ByteOrder
	}{
		{"UTF-16LE", binary.LittleEndian},
		{"UTF-16BE", binary.BigEndian},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := captionUTF16Bytes(t, captionSRTText, tc.order)
			if strings.ContainsRune(string(raw), 0) == false {
				t.Fatal("fixture carries no NUL bytes, so it is not BOM-less UTF-16 ASCII")
			}
			if got := DecodeCaptionBytes(raw); got != captionSRTText {
				t.Fatalf("DecodeCaptionBytes = %q, want %q", got, captionSRTText)
			}
			for name, cues := range map[string][]Cue{
				"ParseAutoBytes": ParseAutoBytes(raw),
				"ParseAuto":      ParseAuto(string(raw)),
			} {
				if !slices.Equal(cues, oneCue) {
					t.Fatalf("%s = %+v, want %+v", name, cues, oneCue)
				}
			}
		})
	}
}

// TestDecodeCaptionBytesBOMlessUTF16Chinese covers the Chinese case, where most
// units are non-ASCII and only the ASCII timing lines produce NULs.
func TestDecodeCaptionBytesBOMlessUTF16Chinese(t *testing.T) {
	want := []Cue{{Start: time.Second, End: 3 * time.Second, Text: "你好，世界"}}
	for _, tc := range []struct {
		name  string
		order binary.ByteOrder
	}{
		{"UTF-16LE", binary.LittleEndian},
		{"UTF-16BE", binary.BigEndian},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := captionUTF16Bytes(t, captionSRTChinese, tc.order)
			if cues := ParseAutoBytes(raw); !slices.Equal(cues, want) {
				t.Fatalf("cues = %+v, want %+v", cues, want)
			}
		})
	}
}

func TestDecodeCaptionBytesBOMlessUTF16EdgeCases(t *testing.T) {
	const timing = "1\r\n00:00:01,000 --> 00:00:03,000\r\n"
	for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		t.Run(order.String(), func(t *testing.T) {
			for _, tc := range []struct {
				name, text string
				trailing   []byte
			}{
				{name: "dense CJK", text: strings.Repeat("一你好", 48)},
				{name: "surrogate at sample boundary", text: strings.Repeat("x", maxCaptionEncodingSample/2-len(timing)-1) + "😀"},
				{name: "truncated code unit", text: "你好", trailing: []byte{0x00}},
				{name: "NUL terminator", text: "你好", trailing: []byte{0x00, 0x00}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					raw := append(captionUTF16Bytes(t, timing+tc.text, order), tc.trailing...)
					want := []Cue{{Start: time.Second, End: 3 * time.Second, Text: tc.text}}
					if got := DecodeCaptionBytes(raw); got != timing+tc.text {
						t.Fatalf("DecodeCaptionBytes = %q, want %q", got, timing+tc.text)
					}
					for name, got := range map[string][]Cue{"ParseAutoBytes": ParseAutoBytes(raw), "ParseAuto": ParseAuto(string(raw))} {
						if !slices.Equal(got, want) {
							t.Errorf("%s = %+v, want %+v", name, got, want)
						}
					}
				})
			}
		})
	}
}

func TestDecodeCaptionBytesRejectsAmbiguousLegacyGuess(t *testing.T) {
	for name, text := range map[string]string{
		"UTF-8 BOM with damaged tail": "\xef\xbb\xbf" + captionSRTChinese + "\xff",
		"binary":                      "\x80\x00\x81\x00\x82\x00",
	} {
		t.Run(name, func(t *testing.T) {
			want := strings.TrimPrefix(text, "\ufeff")
			if got := DecodeCaptionBytes([]byte(text)); got != want {
				t.Fatalf("DecodeCaptionBytes = %q, want %q", got, want)
			}
		})
	}
}

func TestDecodeCaptionBytesLegacyChinese(t *testing.T) {
	encode := func(t *testing.T, text string) []byte {
		t.Helper()
		encoded, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte(text))
		if err != nil {
			t.Fatalf("encode GBK fixture: %v", err)
		}
		return encoded
	}
	t.Run("SRT", func(t *testing.T) {
		want := []Cue{{Start: time.Second, End: 3 * time.Second, Text: "你好，世界"}}
		raw := encode(t, captionSRTChinese)
		if got := DecodeCaptionBytes(raw); got != captionSRTChinese {
			t.Fatalf("DecodeCaptionBytes = %q, want %q", got, captionSRTChinese)
		}
		for name, cues := range map[string][]Cue{
			"ParseAutoBytes": ParseAutoBytes(raw),
			"ParseAuto":      ParseAuto(string(raw)),
		} {
			if !slices.Equal(cues, want) {
				t.Fatalf("%s = %+v, want %+v", name, cues, want)
			}
		}
	})
	t.Run("ASS", func(t *testing.T) {
		const text = "《中文》\t对白，　你好！"
		ass := strings.ReplaceAll(strings.Replace(captionASSChinese, "中文对白", `{\an8}`+text, 1), "\n", "\r\n")
		want := []Cue{{Start: time.Second, End: 3 * time.Second, Text: text}}
		raw := encode(t, ass)
		if got := DecodeCaptionBytes(raw); got != ass {
			t.Fatalf("DecodeCaptionBytes = %q, want %q", got, ass)
		}
		for name, cues := range map[string][]Cue{
			"ParseAutoBytes": ParseAutoBytes(raw),
			"ParseAuto":      ParseAuto(string(raw)),
		} {
			if !slices.Equal(cues, want) {
				t.Fatalf("%s = %+v, want %+v", name, cues, want)
			}
		}
	})
	t.Run("GBK pair with ASCII trail", func(t *testing.T) {
		text := strings.Replace(captionSRTChinese, "你好，世界", "語", 1)
		if got := DecodeCaptionBytes(encode(t, text)); got != text {
			t.Fatalf("DecodeCaptionBytes = %q, want %q", got, text)
		}
	})
	t.Run("GB18030 four-byte character", func(t *testing.T) {
		text := strings.Replace(captionSRTChinese, "你好，世界", "𠀀", 1)
		raw, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		if got := DecodeCaptionBytes(raw); got != text {
			t.Fatalf("DecodeCaptionBytes = %q, want %q", got, text)
		}
	})
}

// TestDecodeCaptionBytesUnlabeledLegacyScripts pins the Wave-6 W6-4C fix: an
// unlabeled non-UTF-8 caption is chosen from the whole document, so valid GBK
// extension pairs, Big5 and Shift-JIS no longer decode as Windows-1252 mojibake
// and Windows-1252 prose is no longer rewritten as CJK.
func TestDecodeCaptionBytesUnlabeledLegacyScripts(t *testing.T) {
	encode := func(t *testing.T, enc encoding.Encoding, text string) []byte {
		t.Helper()
		raw, err := enc.NewEncoder().Bytes([]byte(text))
		if err != nil {
			t.Fatalf("encode fixture: %v", err)
		}
		return raw
	}
	srt := func(text string) string {
		return "1\r\n00:00:01,000 --> 00:00:03,000\r\n" + text + "\r\n"
	}
	for _, tc := range []struct {
		name  string
		enc   encoding.Encoding
		text  string
		bytes []byte // overrides enc when set
	}{
		{
			name: "Windows-1252 euro",
			enc:  charmap.Windows1252,
			text: "Price: 5€",
		},
		{
			name: "Windows-1252 inverted marks",
			enc:  charmap.Windows1252,
			text: "¡Ánimo!",
		},
		{
			name: "Windows-1252 smart punctuation",
			enc:  charmap.Windows1252,
			text: "“Hello” — café €5…",
		},
		{
			name: "Windows-1252 accented word start",
			enc:  charmap.Windows1252,
			text: "Ça va très bien",
		},
		{
			// The exact bytes from the review repro: 兩個 in GBK's extension area.
			name:  "GBK extension ideographs",
			text:  "兩個",
			bytes: []byte{0x83, 0xc9, 0x82, 0x80},
		},
		{
			// Short GBK caption ending in 82 80 must not regress to Windows-1252 "1‚€".
			name:  "GBK short digit plus extension ideograph",
			text:  "1個",
			bytes: []byte{0x31, 0x82, 0x80},
		},
		{
			name:  "GBK phone with Windows-1252 lookalikes",
			text:  "電話",
			bytes: []byte{0xeb, 0x8a, 0xd4, 0x92},
		},
		{
			name: "GB2312 Chinese",
			enc:  simplifiedchinese.GBK,
			text: "你好，世界",
		},
		{
			name: "GB18030 four-byte extension",
			enc:  simplifiedchinese.GB18030,
			text: "𠀀中文",
		},
		{
			name: "Big5 traditional Chinese",
			enc:  traditionalchinese.Big5,
			text: "你好，世界",
		},
		{
			name: "Shift-JIS Japanese",
			enc:  japanese.ShiftJIS,
			text: "こんにちは",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := tc.bytes
			if raw == nil {
				raw = encode(t, tc.enc, srt(tc.text))
			} else {
				raw = append([]byte("1\r\n00:00:01,000 --> 00:00:03,000\r\n"), raw...)
				raw = append(raw, []byte("\r\n")...)
			}
			want := []Cue{{Start: time.Second, End: 3 * time.Second, Text: tc.text}}
			if got := DecodeCaptionBytes(raw); got != srt(tc.text) {
				t.Fatalf("DecodeCaptionBytes = %q, want %q", got, srt(tc.text))
			}
			for name, cues := range map[string][]Cue{
				"ParseAutoBytes": ParseAutoBytes(raw),
				"ParseAuto":      ParseAuto(string(raw)),
			} {
				if !slices.Equal(cues, want) {
					t.Fatalf("%s = %+v, want %+v", name, cues, want)
				}
			}
		})
	}
}

// TestDecodeCaptionBytesKeepsValidUTF8 proves the new detection never rewrites
// text that is already correct UTF-8, BOM or no BOM.
func TestDecodeCaptionBytesKeepsValidUTF8(t *testing.T) {
	want := []Cue{{Start: time.Second, End: 3 * time.Second, Text: "你好，世界"}}
	for name, raw := range map[string][]byte{
		"plain":   []byte(captionSRTChinese),
		"withBOM": append([]byte("\xef\xbb\xbf"), captionSRTChinese...),
	} {
		if got := DecodeCaptionBytes(raw); got != captionSRTChinese {
			t.Fatalf("%s: DecodeCaptionBytes = %q, want %q", name, got, captionSRTChinese)
		}
		if cues := ParseAuto(string(raw)); !slices.Equal(cues, want) {
			t.Fatalf("%s: ParseAuto = %+v, want %+v", name, cues, want)
		}
		if cues := ParseAutoBytes(raw); !slices.Equal(cues, want) {
			t.Fatalf("%s: ParseAutoBytes = %+v, want %+v", name, cues, want)
		}
	}
}

// TestDecodeCaptionBytesUTF16WithBOM keeps the pre-existing BOM behavior exact.
func TestDecodeCaptionBytesUTF16WithBOM(t *testing.T) {
	for _, tc := range []struct {
		name  string
		bom   []byte
		order binary.ByteOrder
	}{
		{"UTF-16LE", []byte{0xff, 0xfe}, binary.LittleEndian},
		{"UTF-16BE", []byte{0xfe, 0xff}, binary.BigEndian},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := append(tc.bom, captionUTF16Bytes(t, captionSRTText, tc.order)...)
			if got := DecodeCaptionBytes(raw); got != captionSRTText {
				t.Fatalf("DecodeCaptionBytes = %q, want %q", got, captionSRTText)
			}
		})
	}
}

// TestDetectBOMlessCaptionUTF16RejectsAmbiguousInput pins the detection guards:
// binary padding, UTF-8, and short input must all be left alone.
func TestDetectBOMlessCaptionUTF16RejectsAmbiguousInput(t *testing.T) {
	for name, raw := range map[string][]byte{
		"short":            []byte{0x41, 0x00},
		"zero padded":      {0x01, 0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00},
		"utf8":             []byte(captionSRTChinese),
		"ascii":            []byte(captionSRTText),
		"control chars LE": append([]byte{0x01, 0x00, 0x02, 0x00, 0x03, 0x00, 0x41, 0x00}, make([]byte, 8)...),
	} {
		if order, ok := detectBOMlessCaptionUTF16(raw); ok {
			t.Fatalf("%s: detected %v on %x", name, order, raw)
		}
	}
}

func TestParseTerminatedUTF16CaptionWithBOM(t *testing.T) {
	const caption = "1\r\n00:00:01,000 --> 00:00:03,000\r\nfirst\r\n最后"
	for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		t.Run(order.String(), func(t *testing.T) {
			raw := captionUTF16Bytes(t, "\ufeff"+caption+"\x00", order)
			got := ParseAutoBytes(raw)
			if len(got) != 1 || got[0].Text != "first\n最后" {
				t.Fatalf("decoded cues = %+q", got)
			}
		})
	}
}

func TestParseWindows1252Captions(t *testing.T) {
	const raw = "1\r\n00:00:01,000 --> 00:00:03,000\r\n\x93Un \xe9lan\x94\r\n"
	const want = "“Un élan”"
	if got := ParseAutoBytes([]byte(raw)); len(got) != 1 || got[0].Text != want {
		t.Errorf("Windows-1252 cues = %+v, want %q", got, want)
	}
}

// TestDecodeCaptionBytesKeepsWindows1252Punctuation pins Wave-6 CI #1: the euro
// sign and the curly punctuation bytes are also valid GB18030 lead/trail bytes,
// and treating any adjacent high bytes as GBK evidence decoded Western
// subtitles into CJK mojibake. Every case below must stay Windows-1252.
func TestDecodeCaptionBytesKeepsWindows1252Punctuation(t *testing.T) {
	for _, tc := range []struct{ name, raw, want string }{
		{"euro and apostrophe", "It costs \x8050, don\x92t miss it.", "It costs €50, don’t miss it."},
		{"ellipsis and closing quote", "Wait\x85\x94", "Wait…”"},
		{"opening quote and ellipsis", "\x93Wait\x85", "“Wait…"},
		{"em dash and opening quote", "Stop\x97\x93", "Stop—“"},
		{"accented letter and ellipsis", "caf\xe9\x85", "café…"},
		{"inverted exclamation and closing quote", "\x93\xa1Hola!\x94", "“¡Hola!”"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte("1\r\n00:00:01,000 --> 00:00:03,000\r\n" + tc.raw + "\r\n")
			cues := ParseAutoBytes(raw)
			if len(cues) != 1 || cues[0].Text != tc.want {
				t.Fatalf("ParseAutoBytes = %+v, want text %q", cues, tc.want)
			}
		})
	}
}

func TestFetchSubtitleUsesDeclaredWindowsCodePage(t *testing.T) {
	const legacyText = "\xe9\xe9"
	chinese, err := simplifiedchinese.GBK.NewDecoder().String(legacyText)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ charset, want string }{{"windows-1252", "éé"}, {"cp936", chinese}} {
		t.Run(tc.charset, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/x-subrip; charset="+tc.charset)
				io.WriteString(w, "1\r\n00:00:01,000 --> 00:00:03,000\r\n"+legacyText+"\r\n")
			}))
			defer srv.Close()
			cues, err := FetchSubtitleFromURL(t.Context(), srv.Client(), srv.URL, nil)
			if err != nil || len(cues) != 1 || cues[0].Text != tc.want {
				t.Fatalf("decoded cues %+v, %v, want %q", cues, err, tc.want)
			}
		})
	}
}

func makeBenchWebVTT5000() string {
	var b strings.Builder
	b.WriteString("WEBVTT\n\n")
	for i := 0; i < 5000; i++ {
		startSec := i * 2
		endSec := startSec + 1
		fmt.Fprintf(&b, "%02d:%02d:%02d.000 --> %02d:%02d:%02d.800\n",
			startSec/3600, (startSec/60)%60, startSec%60,
			endSec/3600, (endSec/60)%60, endSec%60)
		switch i % 4 {
		case 0:
			b.WriteString("<v Host><c.yellow>Hello world</c> <00:00:01.200>from cue</v>\n\n")
		case 1:
			b.WriteString("<i>Line one</i> with <b>bold</b> text\nSecond line here\n\n")
		case 2:
			b.WriteString("Plain subtitle line without markup or entities\n\n")
		default:
			b.WriteString("<font color=\"#fff\">Rock &amp; Roll</font> &lt;live&gt;\n\n")
		}
	}
	return b.String()
}

func makeBenchASS5000() string {
	var b strings.Builder
	b.WriteString("[Script Info]\nScriptType: v4.00+\n[Events]\n")
	b.WriteString("Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n")
	for i := 0; i < 5000; i++ {
		startSec := i * 2
		endSec := startSec + 1
		fmt.Fprintf(&b, "Dialogue: 0,%d:%02d:%02d.00,%d:%02d:%02d.80,Default,,0,0,0,,{\\an8}Line %d\\N{\\i1}Second part{\\i0}\n",
			startSec/3600, (startSec/60)%60, startSec%60,
			endSec/3600, (endSec/60)%60, endSec%60, i)
	}
	return b.String()
}

func BenchmarkParseWebVTT5000(b *testing.B) {
	raw := makeBenchWebVTT5000()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		cues := ParseWebVTT(raw)
		if len(cues) != 5000 {
			b.Fatalf("len(cues) = %d, want 5000", len(cues))
		}
	}
}

func BenchmarkParseASS5000(b *testing.B) {
	raw := makeBenchASS5000()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		cues := ParseASS(raw)
		if len(cues) != 5000 {
			b.Fatalf("len(cues) = %d, want 5000", len(cues))
		}
	}
}

func BenchmarkStripCaptionMarkup5000(b *testing.B) {
	samples := []string{
		"<v Host><c.yellow>Hello world</c> <00:00:01.200>from cue</v>",
		"<i>Line one</i> with <b>bold</b> text",
		"Plain subtitle line without markup or entities",
		"{\\an8}ASS override with <u>underline</u>",
	}
	var scratch []byte
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		total := 0
		for i := 0; i < 5000; i++ {
			var out string
			out, scratch = stripCaptionMarkup(samples[i&3], scratch)
			total += len(out)
		}
		if total == 0 {
			b.Fatal("unexpected zero output")
		}
	}
}
