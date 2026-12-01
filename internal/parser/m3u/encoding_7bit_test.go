package m3u

import (
	"testing"

	"binggantv/internal/model"
)

func TestParseSevenBitLegacyPlaylists(t *testing.T) {
	for _, tc := range []struct{ encoding, rawName, title string }{
		{"HZ-GB-2312", "~{VP9z~}", "中国"},
		{"HZ continuation", "~{VP~\n9z~}", "中国"},
		{"ISO-2022-JP", "\x1b$BF|K\\8l\x1b(B", "日本語"},
		{"UTF-8", "本地 ~{tag}~", "本地 ~{tag}~"},
		{"escaped tilde", "literal ~~{VP9z~}", "literal ~~{VP9z~}"},
	} {
		t.Run(tc.encoding, func(t *testing.T) {
			raw := []byte("#EXTM3U\n#EXTINF:-1," + tc.rawName + "\nhttps://example.test/Live.m3u8?Sig=Ab\n")
			got, err := ParseBytesWithBase(raw, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Channels) != 1 || got.Channels[0][model.KeyName] != tc.title ||
				got.Channels[0][model.KeyURL] != "https://example.test/Live.m3u8?Sig=Ab" {
				t.Fatalf("channels = %+v, want title %q", got.Channels, tc.title)
			}
		})
	}
}
