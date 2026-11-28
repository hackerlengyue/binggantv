package subtitle

import (
	"encoding/binary"
	"slices"
	"testing"
	"time"
	"unicode/utf16"
)

func TestRound50AutoParsesCaptionBOMs(t *testing.T) {
	const text = "demo-b 中文 😀"
	want := []Cue{{Start: time.Second, End: 3 * time.Second, Text: text}}
	for _, format := range []struct{ name, content string }{
		{"SRT", "1\r\n00:00:01,000 --> 00:00:03,000\r\n" + text},
		{"VTT", "WEBVTT\n\n00:00:01.000 --> 00:00:03.000\n" + text},
		{"ASS", "[Script Info]\nScriptType: v4.00+\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,," + text},
		{"SSA", "[Script Info]\nScriptType: v4.00\n[Events]\nFormat: Marked, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: Marked=0,0:00:01.00,0:00:03.00,Default,,0,0,0,," + text},
	} {
		for _, encoding := range []struct {
			name, bom string
			byteOrder binary.ByteOrder
			oddByte   bool
		}{
			{name: "UTF-8"},
			{name: "UTF-8 BOM", bom: "\xef\xbb\xbf"},
			{name: "UTF-16LE BOM", bom: "\xff\xfe", byteOrder: binary.LittleEndian, oddByte: true},
			{name: "UTF-16BE BOM", bom: "\xfe\xff", byteOrder: binary.BigEndian},
		} {
			t.Run(format.name+"/"+encoding.name, func(t *testing.T) {
				raw := []byte(encoding.bom)
				if encoding.byteOrder == nil {
					raw = append(raw, format.content...)
				} else {
					for _, unit := range utf16.Encode([]rune(format.content)) {
						var encoded [2]byte
						encoding.byteOrder.PutUint16(encoded[:], unit)
						raw = append(raw, encoded[:]...)
					}
				}
				if encoding.oddByte {
					raw = append(raw, 0xff)
				}
				if got := DecodeCaptionBytes(raw); got != format.content {
					t.Fatalf("decoded content = %q, want %q", got, format.content)
				}
				for _, got := range [][]Cue{ParseAutoBytes(raw), ParseAuto(string(raw))} {
					if !slices.Equal(got, want) {
						t.Fatalf("cues = %+v, want %+v", got, want)
					}
					if cue := CueAt(got, time.Second); cue == nil || cue.Text != text || CueAt(got, 3*time.Second) != nil {
						t.Fatalf("lookup returned %+v with captions %+v", cue, got)
					}
				}
			})
		}
	}
}

func TestRound50CaptionDecoderHandlesShortInput(t *testing.T) {
	for _, raw := range [][]byte{nil, {0xff, 0xfe}, {0xfe, 0xff, 0}} {
		if text := DecodeCaptionBytes(raw); text != "" || len(ParseAutoBytes(raw)) != 0 {
			t.Fatalf("decoded empty input %x as %q", raw, text)
		}
	}
}
