package m3u

import (
	"bytes"
	"strings"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/unicode"
)

func TestDecodeToUTF8BytesAndParseBytes(t *testing.T) {
	const playlist = "#EXTM3U\n#EXTINF:-1,中央电视台\nhttps://example.com/live\n"
	utf16LE, err := unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewEncoder().Bytes([]byte(playlist))
	if err != nil {
		t.Fatal(err)
	}
	utf16BE, err := unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM).NewEncoder().Bytes([]byte(playlist))
	if err != nil {
		t.Fatal(err)
	}
	gbk, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte(playlist))
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		input      []byte
		viewOffset int
	}{
		{"UTF-8", []byte(playlist), 0},
		{"UTF-8 BOM", []byte("\xef\xbb\xbf" + playlist), 3},
		{"UTF-8 with stray byte", []byte("#EXTM3U\n#EXTINF:-1,中央电视台\xe9\nhttps://example.com/live\n"), -1},
		{"UTF-16LE BOM", utf16LE, -1},
		{"UTF-16BE", utf16BE, -1},
		{"GBK", gbk, -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decoded := decodeToUTF8Bytes(tt.input)
			if string(decoded) != playlist || DecodeToUTF8(tt.input) != playlist {
				t.Fatalf("decoded playlist = %q", decoded)
			}
			if tt.viewOffset >= 0 && &decoded[0] != &tt.input[tt.viewOffset] {
				t.Fatal("UTF-8 decoding copied its input")
			}
			parsed, err := ParseBytes(tt.input)
			if err != nil || len(parsed.Channels) != 1 || parsed.Channels[0].Name() != "中央电视台" {
				t.Fatalf("ParseBytes: result = %+v, error = %v", parsed, err)
			}
		})
	}
}

func TestDecodeWesternPlaylist(t *testing.T) {
	tests := []struct {
		name string
		text string
		want string
	}{
		{"ISO-8859-1", "Canal+ D\xe9cal\xe9", "Canal+ Décalé"},
		{"Windows-1252", "Canal+ \x96 D\xe9cal\xe9", "Canal+ – Décalé"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			playlist := []byte("#EXTM3U\n#EXTINF:-1," + tt.text + "\nhttps://example.com/live\n")
			res, err := ParseBytes(playlist)
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Channels) != 1 || res.Channels[0].Name() != tt.want {
				t.Fatalf("parsed channels = %v, want %q", res.Channels, tt.want)
			}
		})
	}
}

func TestDecodeShortGBKPlaylist(t *testing.T) {
	// With only two GBK characters, the detector ranks other encodings higher.
	const want = "#EXTM3U\n#EXTINF:-1,新闻\nhttps://example.com/live\n"
	raw, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte(want))
	if err != nil {
		t.Fatal(err)
	}
	if got := DecodeToUTF8(raw); got != want {
		t.Fatalf("decoded GBK playlist = %q, want %q", got, want)
	}
}

func BenchmarkDecodeUTF8Playlist64KiB(b *testing.B) {
	line := []byte("#EXTINF:-1,News\nhttps://example.com/news.m3u8\n")
	raw := bytes.Repeat(line, (64<<10)/len(line)+1)[:64<<10]
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for b.Loop() {
		if decoded := decodeToUTF8Bytes(raw); len(decoded) != len(raw) || &decoded[0] != &raw[0] {
			b.Fatal("UTF-8 decoding changed the playlist")
		}
	}
}

func TestDecodeFourByteGB18030Playlist(t *testing.T) {
	for _, tc := range []struct {
		name          string
		firstNonASCII int
	}{{"𠮷", 70000}, {"📺新闻", 65535}} {
		name := tc.name
		const prefix, entry = "#EXTM3U\n#", "\n#EXTINF:-1,"
		want := prefix + strings.Repeat("x", tc.firstNonASCII-len(prefix)-len(entry)) + entry + name + "\nhttps://example.com/live\n"
		raw, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte(want))
		if err != nil {
			t.Fatal(err)
		}
		res, err := ParseBytes(raw)
		if err != nil || len(res.Channels) != 1 || res.Channels[0].Name() != name {
			t.Errorf("parsed %q as %v, err = %v", name, res, err)
		}
	}
}
