package m3u

import (
	"testing"

	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

func encodeUTF16NoBOM(t *testing.T, s string, endian unicode.Endianness) []byte {
	t.Helper()
	out, _, err := transform.Bytes(unicode.UTF16(endian, unicode.IgnoreBOM).NewEncoder(), []byte(s))
	if err != nil {
		t.Fatalf("encode UTF-16 (%v): %v", endian, err)
	}
	return out
}

func TestRound54BOMlessUTF16Playlists(t *testing.T) {
	m3uText := "#EXTM3U\n" +
		"#EXTINF:-1 tvg-id=\"cctv1\" group-title=\"央视\",第一频道 CCTV-1 综合\n" +
		"http://live.example.com/cctv1.m3u8\n" +
		"#EXTINF:-1 group-title=\"卫视\",湖南卫视 HD\n" +
		"https://live.example.com/hunan.m3u8\n"

	txtText := "央视,#genre#\n" +
		"第一频道 CCTV-1,http://live.example.com/cctv1.m3u8#http://backup.example.com/cctv1.m3u8\n" +
		"卫视,#genre#\n" +
		"湖南卫视,https://live.example.com/hunan.m3u8\n"

	for _, tc := range []struct {
		name   string
		endian unicode.Endianness
	}{
		{name: "UTF-16LE", endian: unicode.LittleEndian},
		{name: "UTF-16BE", endian: unicode.BigEndian},
	} {
		t.Run("M3U_"+tc.name, func(t *testing.T) {
			raw := encodeUTF16NoBOM(t, m3uText, tc.endian)
			res, err := ParseBytes(raw)
			if err != nil {
				t.Fatalf("ParseBytes BOM-less %s M3U failed: %v", tc.name, err)
			}
			if len(res.Channels) != 2 {
				t.Fatalf("expected 2 channels, got %d: %+v", len(res.Channels), res.Channels)
			}
			if res.Channels[0].Name() != "第一频道 CCTV-1 综合" || res.Channels[0].Group() != "央视" || res.Channels[0].URL() != "http://live.example.com/cctv1.m3u8" {
				t.Fatalf("unexpected channel[0]: %+v", res.Channels[0])
			}
			if res.Channels[1].Name() != "湖南卫视 HD" || res.Channels[1].Group() != "卫视" || res.Channels[1].URL() != "https://live.example.com/hunan.m3u8" {
				t.Fatalf("unexpected channel[1]: %+v", res.Channels[1])
			}
		})

		t.Run("TXT_"+tc.name, func(t *testing.T) {
			raw := encodeUTF16NoBOM(t, txtText, tc.endian)
			res, err := ParseBytes(raw)
			if err != nil {
				t.Fatalf("ParseBytes BOM-less %s TXT failed: %v", tc.name, err)
			}
			if len(res.Channels) != 2 {
				t.Fatalf("expected 2 channels, got %d: %+v", len(res.Channels), res.Channels)
			}
			if res.Channels[0].Name() != "第一频道 CCTV-1" || res.Channels[0].Group() != "央视" ||
				res.Channels[0].URL() != "http://live.example.com/cctv1.m3u8" ||
				res.Channels[0].SubChannelCount() != 1 ||
				res.Channels[0].SubChannels()[0].URL() != "http://backup.example.com/cctv1.m3u8" {
				t.Fatalf("unexpected channel[0]: %+v", res.Channels[0])
			}
			if res.Channels[1].Name() != "湖南卫视" || res.Channels[1].Group() != "卫视" {
				t.Fatalf("unexpected channel[1]: %+v", res.Channels[1])
			}
		})
	}

	// Normal UTF-8 and binary garbage must not be misclassified as UTF-16.
	if _, ok := detectBOMlessUTF16([]byte(m3uText)); ok {
		t.Fatal("normal UTF-8 M3U was misclassified as UTF-16")
	}
	if _, ok := detectBOMlessUTF16([]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00}); ok {
		t.Fatal("all-NUL binary payload was misclassified as UTF-16")
	}
	if _, ok := detectBOMlessUTF16([]byte{0x01, 0x00, 0x02, 0x00, 0x03, 0x00, 0x04, 0x00}); ok {
		t.Fatal("non-text alternating control bytes were misclassified as UTF-16")
	}
}

func TestRound54SplitMultiRouteSkipsMalformedAlternateRoutes(t *testing.T) {
	t.Run("TXT_valid_primary_malformed_backup", func(t *testing.T) {
		txt := "央视,#genre#\n" +
			"CCTV-1,http://good.example/live.m3u8#http://bad.example:/x\n" +
			"CCTV-2,http://good2.example/live.m3u8#http://bad host/live.m3u8\n"
		res, err := ParseString(txt)
		if err != nil {
			t.Fatalf("ParseString TXT failed: %v", err)
		}
		if len(res.Channels) != 2 {
			t.Fatalf("expected 2 channels, got %d: %+v", len(res.Channels), res.Channels)
		}
		if res.Channels[0].Name() != "CCTV-1" || res.Channels[0].URL() != "http://good.example/live.m3u8" || res.Channels[0].SubChannelCount() != 0 {
			t.Fatalf("unexpected channel[0]: %+v", res.Channels[0])
		}
		if res.Channels[1].Name() != "CCTV-2" || res.Channels[1].URL() != "http://good2.example/live.m3u8" || res.Channels[1].SubChannelCount() != 0 {
			t.Fatalf("unexpected channel[1]: %+v", res.Channels[1])
		}
	})

	t.Run("TXT_valid_primary_malformed_second_valid_third", func(t *testing.T) {
		txt := "CCTV-1,http://good1.example/live.m3u8#http://bad.example:/x#http://good3.example/live.m3u8\n"
		res, err := ParseString(txt)
		if err != nil {
			t.Fatalf("ParseString TXT failed: %v", err)
		}
		if len(res.Channels) != 1 {
			t.Fatalf("expected 1 channel, got %d", len(res.Channels))
		}
		ch := res.Channels[0]
		if ch.URL() != "http://good1.example/live.m3u8" {
			t.Fatalf("unexpected primary URL: %q", ch.URL())
		}
		subs := ch.SubChannels()
		if len(subs) != 1 || subs[0].URL() != "http://good3.example/live.m3u8" {
			t.Fatalf("expected third route preserved, got subs=%+v", subs)
		}
	})

	t.Run("M3U_valid_primary_malformed_backup_and_valid_third", func(t *testing.T) {
		input := "#EXTM3U\n" +
			"#EXTINF:-1 group-title=\"央视\",CCTV-1\n" +
			"http://good1.example/live.m3u8#http://bad.example:/x\n" +
			"#EXTINF:-1 group-title=\"央视\",CCTV-2\n" +
			"http://good2.example/live.m3u8#http://bad host/x#https://good3.example/live.m3u8\n"
		res, err := ParseString(input)
		if err != nil {
			t.Fatalf("ParseString M3U failed: %v", err)
		}
		if len(res.Channels) != 2 {
			t.Fatalf("expected 2 channels, got %d: %+v", len(res.Channels), res.Channels)
		}
		if res.Channels[0].URL() != "http://good1.example/live.m3u8" || res.Channels[0].SubChannelCount() != 0 {
			t.Fatalf("unexpected M3U channel[0]: %+v", res.Channels[0])
		}
		if res.Channels[1].URL() != "http://good2.example/live.m3u8" ||
			res.Channels[1].SubChannelCount() != 1 ||
			res.Channels[1].SubChannels()[0].URL() != "https://good3.example/live.m3u8" {
			t.Fatalf("unexpected M3U channel[1]: %+v", res.Channels[1])
		}
	})

	t.Run("invalid_primary_with_valid_backup_still_rejected", func(t *testing.T) {
		if urls := splitMultiRouteURLs("http://bad.example:/x#http://good.example/live.m3u8"); urls != nil {
			t.Fatalf("expected invalid primary to return nil, got %+v", urls)
		}
		if _, err := ParseString("CCTV-1,http://bad.example:/x#http://good.example/live.m3u8\n"); err == nil {
			t.Fatal("expected TXT line with invalid primary to be rejected")
		}
		if _, err := ParseString("#EXTM3U\n#EXTINF:-1,CCTV-1\nhttp://bad.example:/x#http://good.example/live.m3u8\n"); err == nil {
			t.Fatal("expected M3U line with invalid primary to be rejected")
		}
	})

	t.Run("empty_scheme_final_alternate_preserves_valid_primary", func(t *testing.T) {
		txt := "News,http://good.example/live.m3u8 #http://\n" +
			"Sports,https://sports.example/live.m3u8 #https://\n" +
			"Multi,http://primary.example/live.m3u8 #http:// #https://backup.example/live.m3u8\n"
		res, err := ParseString(txt)
		if err != nil {
			t.Fatalf("ParseString TXT failed: %v", err)
		}
		if len(res.Channels) != 3 {
			t.Fatalf("expected 3 TXT channels, got %d: %+v", len(res.Channels), res.Channels)
		}
		if res.Channels[0].Name() != "News" || res.Channels[0].URL() != "http://good.example/live.m3u8" || res.Channels[0].SubChannelCount() != 0 {
			t.Fatalf("unexpected TXT News channel: %+v", res.Channels[0])
		}
		if res.Channels[1].Name() != "Sports" || res.Channels[1].URL() != "https://sports.example/live.m3u8" || res.Channels[1].SubChannelCount() != 0 {
			t.Fatalf("unexpected TXT Sports channel: %+v", res.Channels[1])
		}
		if res.Channels[2].Name() != "Multi" || res.Channels[2].URL() != "http://primary.example/live.m3u8" ||
			res.Channels[2].SubChannelCount() != 1 || res.Channels[2].SubChannels()[0].URL() != "https://backup.example/live.m3u8" {
			t.Fatalf("unexpected TXT Multi channel: %+v", res.Channels[2])
		}

		m3uInput := "#EXTM3U\n" +
			"#EXTINF:-1,News\n" +
			"http://good.example/live.m3u8 #http://\n" +
			"#EXTINF:-1,Sports\n" +
			"https://sports.example/live.m3u8 #https://\n"
		m3uRes, err := ParseString(m3uInput)
		if err != nil {
			t.Fatalf("ParseString M3U failed: %v", err)
		}
		if len(m3uRes.Channels) != 2 {
			t.Fatalf("expected 2 M3U channels, got %d: %+v", len(m3uRes.Channels), m3uRes.Channels)
		}
		if m3uRes.Channels[0].Name() != "News" || m3uRes.Channels[0].URL() != "http://good.example/live.m3u8" || m3uRes.Channels[0].SubChannelCount() != 0 {
			t.Fatalf("unexpected M3U News channel: %+v", m3uRes.Channels[0])
		}
		if m3uRes.Channels[1].Name() != "Sports" || m3uRes.Channels[1].URL() != "https://sports.example/live.m3u8" || m3uRes.Channels[1].SubChannelCount() != 0 {
			t.Fatalf("unexpected M3U Sports channel: %+v", m3uRes.Channels[1])
		}
	})

	t.Run("normal_url_fragment_preserved_with_or_without_empty_alternate", func(t *testing.T) {
		txt := "FragOnly,http://good.example/live.m3u8#token=abc\n" +
			"FragWithEmptyAlt,http://good.example/live.m3u8#section1 #http://\n"
		res, err := ParseString(txt)
		if err != nil {
			t.Fatalf("ParseString TXT failed: %v", err)
		}
		if len(res.Channels) != 2 {
			t.Fatalf("expected 2 channels, got %d: %+v", len(res.Channels), res.Channels)
		}
		if res.Channels[0].URL() != "http://good.example/live.m3u8#token=abc" || res.Channels[0].SubChannelCount() != 0 {
			t.Fatalf("fragment-only URL corrupted: %+v", res.Channels[0])
		}
		if res.Channels[1].URL() != "http://good.example/live.m3u8#section1" || res.Channels[1].SubChannelCount() != 0 {
			t.Fatalf("fragment URL with trailing #http:// corrupted: %+v", res.Channels[1])
		}
	})
}
