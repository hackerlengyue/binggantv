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

	// Detect BOM-less UTF-16LE / UTF-16BE before utf8.Valid because NUL bytes are valid UTF-8.
	if endian, ok := detectBOMlessUTF16(raw); ok {
		if out, _, err := transform.Bytes(unicode.UTF16(endian, unicode.IgnoreBOM).NewDecoder(), raw); err == nil && utf8.Valid(out) {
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
	case strings.Contains(cs, "UTF-16LE") || strings.Contains(cs, "UTF16LE"):
		if out, _, err := transform.Bytes(unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM).NewDecoder(), raw); err == nil {
			return string(out)
		}
	case strings.Contains(cs, "UTF-16BE") || strings.Contains(cs, "UTF16BE"):
		if out, _, err := transform.Bytes(unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM).NewDecoder(), raw); err == nil {
			return string(out)
		}
	case strings.Contains(cs, "UTF-16") || strings.Contains(cs, "UTF16"):
		if out, _, err := transform.Bytes(unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewDecoder(), raw); err == nil {
			return string(out)
		}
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

// detectBOMlessUTF16 inspects an even-length byte slice for the strong alternating-NUL
// distribution characteristic of BOM-less UTF-16LE or UTF-16BE playlist text, without
// misclassifying normal UTF-8 or binary payloads.
func detectBOMlessUTF16(raw []byte) (unicode.Endianness, bool) {
	if len(raw) < 4 || len(raw)%2 != 0 {
		return unicode.BigEndian, false
	}
	sample := raw
	if len(sample) > 64*1024 {
		sample = sample[:64*1024]
	}

	pairs := len(sample) / 2
	var oddNul, evenNul, leASCII, beASCII int
	for i := 0; i < len(sample); i += 2 {
		b0, b1 := sample[i], sample[i+1]
		if b0 == 0 && b1 == 0 {
			return unicode.BigEndian, false
		}
		if b1 == 0 {
			oddNul++
			if isUTF16TextASCII(b0) {
				leASCII++
			}
		} else if b0 == 0 {
			evenNul++
			if isUTF16TextASCII(b1) {
				beASCII++
			}
		}
	}

	if leASCII >= 2 && leASCII*5 >= pairs && oddNul >= evenNul*4 && leASCII*4 >= oddNul*3 {
		if isValidUTF16Sample(sample, true) {
			return unicode.LittleEndian, true
		}
	}
	if beASCII >= 2 && beASCII*5 >= pairs && evenNul >= oddNul*4 && beASCII*4 >= evenNul*3 {
		if isValidUTF16Sample(sample, false) {
			return unicode.BigEndian, true
		}
	}
	return unicode.BigEndian, false
}

func isUTF16TextASCII(b byte) bool {
	return (b >= 0x20 && b <= 0x7E) || b == '\n' || b == '\r' || b == '\t'
}

func isValidUTF16Sample(sample []byte, littleEndian bool) bool {
	for i := 0; i+1 < len(sample); i += 2 {
		var u uint16
		if littleEndian {
			u = uint16(sample[i]) | uint16(sample[i+1])<<8
		} else {
			u = uint16(sample[i])<<8 | uint16(sample[i+1])
		}
		if u >= 0xD800 && u <= 0xDBFF {
			if i+3 >= len(sample) {
				break
			}
			var low uint16
			if littleEndian {
				low = uint16(sample[i+2]) | uint16(sample[i+3])<<8
			} else {
				low = uint16(sample[i+2])<<8 | uint16(sample[i+3])
			}
			if low < 0xDC00 || low > 0xDFFF {
				return false
			}
			i += 2
		} else if u >= 0xDC00 && u <= 0xDFFF {
			return false
		}
	}
	return true
}
