package subtitle

import (
	"mime"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"
)

func TestWave25DeclaredSubtitleCharsets(t *testing.T) {
	for _, tc := range []struct {
		label   string
		charset encoding.Encoding
		text    string
	}{
		{"big5", traditionalchinese.Big5, "歡迎收看新聞"},
		{" ShIfT_JiS ", japanese.ShiftJIS, "明日の天気予報です"},
		{"euc-jp", japanese.EUCJP, "明日の天気予報です"},
		{"euc-kr", korean.EUCKR, "오늘의 뉴스입니다"},
		{"windows-1251", charmap.Windows1251, "Добрый вечер!"},
		{"koi8-r", charmap.KOI8R, "Добрый вечер!"},
		{"windows-1256", charmap.Windows1256, "مساء الخير!"},
		{"tis-620", charmap.Windows874, "สวัสดีตอนเย็น"},
		{"iso-8859-1", charmap.ISO8859_1, "éé"},
		{"IBM850", charmap.CodePage850, "Bienvenue à Montréal!"},
		{"utf-16le", unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM), "今晚的新聞 📺"},
		{"utf-16be", unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM), "คืนนี้มีข่าว 📺"},
	} {
		label := strings.ToLower(strings.TrimSpace(tc.label))
		t.Run(label, func(t *testing.T) {
			caption := strings.Replace(captionSRTText, "Hi", tc.text, 1)
			if label == "utf-16le" || label == "utf-16be" {
				// Keep the first timestamp outside the byte-order probe's sample.
				caption = strings.Repeat("\u2003", maxCaptionEncodingSample/2) + "\r\n" + caption
			}
			raw, err := tc.charset.NewEncoder().Bytes([]byte(caption))
			if err != nil {
				t.Fatal(err)
			}
			t.Run("decode", func(t *testing.T) {
				if got := decodeCaptionBytes(raw, tc.label); got != caption {
					t.Fatalf("decoded %q, want %q", got, caption)
				}
			})
			t.Run("HTTP", func(t *testing.T) {
				contentType := mime.FormatMediaType("application/x-subrip", map[string]string{"charset": tc.label})
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", contentType)
					w.Write(raw)
				}))
				defer srv.Close()
				got, err := FetchSubtitleFromURL(t.Context(), srv.Client(), srv.URL, nil)
				want := []Cue{{Start: time.Second, End: 3 * time.Second, Text: tc.text}}
				if err != nil || !slices.Equal(got, want) {
					t.Fatalf("FetchSubtitleFromURL = %+v, %v, want %+v", got, err, want)
				}
			})
		})
	}
}

func TestWave25SubtitleBOMTakesPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name    string
		charset encoding.Encoding
		label   string
	}{
		{"UTF-16LE", unicode.UTF16(unicode.LittleEndian, unicode.UseBOM), "utf-16be"},
		{"UTF-16BE", unicode.UTF16(unicode.BigEndian, unicode.UseBOM), "windows-1251"},
		{"UTF-8", unicode.UTF8BOM, "shift_jis"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := tc.charset.NewEncoder().Bytes([]byte(captionSRTChinese))
			if err != nil {
				t.Fatal(err)
			}
			for _, label := range []string{"", tc.label} {
				if got := decodeCaptionBytes(raw, label); got != captionSRTChinese {
					t.Errorf("charset %q: decoded %q, want %q", label, got, captionSRTChinese)
				}
			}
		})
	}
}

func TestWave25SubtitleCharsetFallback(t *testing.T) {
	for _, label := range []string{"", " UTF-8 ", "utf8", "unknown", "iso-2022-kr"} {
		if got := decodeCaptionBytes([]byte(captionSRTChinese), label); got != captionSRTChinese {
			t.Errorf("charset %q: decoded %q, want %q", label, got, captionSRTChinese)
		}
	}
}
