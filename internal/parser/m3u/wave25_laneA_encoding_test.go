package m3u

import (
	"testing"

	"github.com/wlynxg/chardet"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"
)

func TestWave25InternationalPlaylistCharsets(t *testing.T) {
	const stream = "https://example.test/Live.m3u8?Sig=Ab"
	for _, tc := range []struct {
		name    string
		charset encoding.Encoding
		title   string
	}{
		{"Shift_JIS", japanese.ShiftJIS, "東京のニュースと天気予報"},
		{"CP932", japanese.ShiftJIS, "東京のニュースと天気予報 ①"},
		{"EUC-JP", japanese.EUCJP, "東京のニュースと天気予報"},
		{"EUC-KR", korean.EUCKR, "서울에서 전하는 오늘의 뉴스와 날씨"},
		{"CP949", korean.EUCKR, "서울에서 전하는 오늘의 뉴스와 날씨 똠양꿍"},
		{"KOI8-R", charmap.KOI8R, "Последние новости России и прогноз погоды"},
		{"TIS-620", charmap.Windows874, "ข่าวและพยากรณ์อากาศประจำวันจากกรุงเทพมหานคร"},
		{"IBM866", charmap.CodePage866, "Последние новости России и прогноз погоды"},
		{"x-mac-cyrillic", charmap.MacintoshCyrillic, "Последние новости России и прогноз погоды"},
		{"macintosh", charmap.Macintosh, "Télévision régionale — émissions, séries et météo"},
		{"GBK", simplifiedchinese.GBK, "中央电视台"},
		{"short GBK", simplifiedchinese.GBK, "新闻"},
		{"Big5", traditionalchinese.Big5, "臺灣公共電視新聞與氣象預報"},
		{"UTF-8", unicode.UTF8, "東京のニュースと天気予報"},
		{"UTF-16LE with BOM", unicode.UTF16(unicode.LittleEndian, unicode.UseBOM), "東京のニュースと天気予報"},
		{"UTF-16BE without BOM", unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM), "東京のニュースと天気予報"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, format := range []struct{ name, playlist string }{
				{"M3U", "#EXTM3U\n#EXTINF:-1," + tc.title + "\n" + stream + "\n"},
				{"TXT", "News,#genre#\n" + tc.title + "," + stream + "\n"},
			} {
				t.Run(format.name, func(t *testing.T) {
					raw, err := tc.charset.NewEncoder().String(format.playlist)
					if err != nil {
						t.Fatal(err)
					}
					if got := DecodeToUTF8([]byte(raw)); got != format.playlist {
						t.Fatalf("detected %+v, decoded %q, want %q", chardet.Detect([]byte(raw)), got, format.playlist)
					}
					parsed, err := ParseBytes([]byte(raw))
					if err != nil {
						t.Fatal(err)
					}
					if len(parsed.Channels) != 1 || parsed.Channels[0].Name() != tc.title || parsed.Channels[0].URL() != stream {
						t.Fatalf("channels = %+v, want title %q and URL %q", parsed.Channels, tc.title, stream)
					}
				})
			}
		})
	}
}
