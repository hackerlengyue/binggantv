package m3u

import (
	"bytes"
	"strings"
	"unicode/utf8"

	"github.com/wlynxg/chardet"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

// DecodeToUTF8 detects UTF-8 / UTF-16 / GB18030 / GBK / Big5 and returns clean UTF-8 text.
func DecodeToUTF8(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	// Strip UTF-8 BOM.
	if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		raw = raw[3:]
	}
	// UTF-16 BOMs.
	if bytes.HasPrefix(raw, []byte{0xFF, 0xFE}) {
		if out, _, err := transform.Bytes(unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewDecoder(), raw); err == nil {
			return string(out)
		}
	}
	if bytes.HasPrefix(raw, []byte{0xFE, 0xFF}) {
		if out, _, err := transform.Bytes(unicode.UTF16(unicode.BigEndian, unicode.UseBOM).NewDecoder(), raw); err == nil {
			return string(out)
		}
	}

	if utf8.Valid(raw) {
		return string(raw)
	}

	// Detect encoding via wlynxg/chardet.
	sample := raw
	if len(sample) > 64*1024 {
		sample = sample[:64*1024]
	}
	res := chardet.Detect(sample)
	cs := strings.ToUpper(strings.TrimSpace(res.Charset))
	if cs == "" {
		cs = strings.ToUpper(strings.TrimSpace(res.Encoding))
	}

	switch {
	case strings.Contains(cs, "BIG5"):
		if out, _, err := transform.Bytes(traditionalchinese.Big5.NewDecoder(), raw); err == nil {
			return string(out)
		}
	case strings.Contains(cs, "GB") || strings.Contains(cs, "HZ"):
		if out, _, err := transform.Bytes(simplifiedchinese.GB18030.NewDecoder(), raw); err == nil {
			return string(out)
		}
	}

	// Lossy fallback: try GB18030 first for Chinese IPTV sources, then valid UTF-8 replacement.
	if out, _, err := transform.Bytes(simplifiedchinese.GB18030.NewDecoder(), raw); err == nil && utf8.Valid(out) {
		return string(out)
	}
	return strings.ToValidUTF8(string(raw), "")
}
