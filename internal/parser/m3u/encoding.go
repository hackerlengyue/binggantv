package m3u

import (
	"bytes"
	"strings"
	stdunicode "unicode"
	"unicode/utf8"

	"github.com/wlynxg/chardet"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

// DecodeToUTF8 detects the playlist encoding and returns clean UTF-8 text.
func DecodeToUTF8(raw []byte) string {
	return string(decodeToUTF8Bytes(raw))
}

// decodeToUTF8Bytes may return a view of raw when the playlist is already UTF-8.
func decodeToUTF8Bytes(raw []byte) []byte {
	// Strip UTF-8 BOM.
	if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		raw = raw[3:]
		if utf8.Valid(raw) {
			return raw
		}
		return bytes.ToValidUTF8(raw, nil)
	}
	// UTF-16 BOMs.
	if bytes.HasPrefix(raw, []byte{0xFF, 0xFE}) {
		if out, _, err := transform.Bytes(unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewDecoder(), raw); err == nil {
			return out
		}
	}
	if bytes.HasPrefix(raw, []byte{0xFE, 0xFF}) {
		if out, _, err := transform.Bytes(unicode.UTF16(unicode.BigEndian, unicode.UseBOM).NewDecoder(), raw); err == nil {
			return out
		}
	}

	// Detect BOM-less UTF-16LE / UTF-16BE before utf8.Valid because NUL bytes are valid UTF-8.
	if endian, ok := detectBOMlessUTF16(raw); ok {
		if out, _, err := transform.Bytes(unicode.UTF16(endian, unicode.IgnoreBOM).NewDecoder(), raw); err == nil && utf8.Valid(out) {
			return out
		}
	}

	if utf8.Valid(raw) {
		// These stateful seven-bit encodings also pass the UTF-8 validator.
		if bytes.Contains(raw, []byte("\x1b$B")) || bytes.Contains(raw, []byte("\x1b$@")) ||
			bytes.Contains(raw, []byte("\x1b(I")) {
			if out, err := japanese.ISO2022JP.NewDecoder().Bytes(raw); err == nil && !bytes.ContainsRune(out, utf8.RuneError) {
				return out
			}
		}
		if hasHZShift(raw) {
			if out, err := simplifiedchinese.HZGB2312.NewDecoder().Bytes(raw); err == nil && !bytes.ContainsRune(out, utf8.RuneError) {
				return out
			}
		}
		return raw
	}
	if mostlyUTF8Multibyte(raw) {
		return bytes.ToValidUTF8(raw, nil)
	}

	// Detect encoding via wlynxg/chardet.
	sample := raw
	if len(sample) > 64*1024 {
		// A long ASCII preamble contains no evidence about the legacy charset.
		// Include the first non-ASCII name in the detector's window.
		if first := bytes.IndexFunc(raw, func(r rune) bool { return r >= utf8.RuneSelf }); first > 0 {
			sample = raw[first:]
		}
		sample = sample[:min(len(sample), 64*1024)]
	}
	res := chardet.Detect(sample)
	cs := strings.ToUpper(strings.TrimSpace(res.Charset))
	if cs == "" {
		cs = strings.ToUpper(strings.TrimSpace(res.Encoding))
	}

	var legacy encoding.Encoding
	tryGBK := res.Confidence < 0.5 && strings.HasPrefix(cs, "WINDOWS-125")
	switch {
	case cs == "UTF-8" || cs == "UTF8":
		return bytes.ToValidUTF8(raw, nil)
	case strings.Contains(cs, "UTF-16LE") || strings.Contains(cs, "UTF16LE"):
		legacy = unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM)
	case strings.Contains(cs, "UTF-16BE") || strings.Contains(cs, "UTF16BE"):
		legacy = unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM)
	case strings.Contains(cs, "UTF-16") || strings.Contains(cs, "UTF16"):
		legacy = unicode.UTF16(unicode.LittleEndian, unicode.UseBOM)
	case strings.Contains(cs, "BIG5"):
		legacy = traditionalchinese.Big5
	case strings.HasPrefix(cs, "HZ"):
		legacy = simplifiedchinese.HZGB2312
	case strings.HasPrefix(cs, "GB"):
		legacy = simplifiedchinese.GB18030
	case strings.HasPrefix(cs, "ISO-8859-"), strings.HasPrefix(cs, "WINDOWS-125"):
		legacy, _ = ianaindex.MIME.Encoding(cs)
	case cs == "CP932":
		legacy = japanese.ShiftJIS
	case cs == "CP949":
		legacy = korean.EUCKR
	default:
		if cs != "" {
			legacy, _ = htmlindex.Get(cs)
			if legacy == nil || legacy == encoding.Replacement {
				legacy, _ = ianaindex.MIME.Encoding(cs)
			}
			if legacy == encoding.Replacement {
				legacy = nil
			}
			// Two GBK characters can register as low-confidence single-byte text.
			tryGBK = res.Confidence < 0.7 && len(bytes.TrimFunc(raw, func(r rune) bool {
				return r < utf8.RuneSelf
			})) == 4
		}
	}
	if legacy == nil || tryGBK {
		if out := decodeLikelyGBK(raw); out != nil {
			return out
		}
	}
	if legacy != nil {
		if out, err := legacy.NewDecoder().Bytes(raw); err == nil {
			return out
		}
	}
	return bytes.ToValidUTF8(raw, nil)
}

// hasHZShift looks for a nonempty GB2312 shift, skipping escaped tildes.
func hasHZShift(raw []byte) bool {
	if !bytes.Contains(raw, []byte("~{")) || !bytes.Contains(raw, []byte("~}")) ||
		bytes.IndexFunc(raw, func(r rune) bool { return r >= utf8.RuneSelf }) >= 0 {
		return false
	}
	inShift, hasPair := false, false
	for len(raw) >= 2 {
		if !inShift {
			start := bytes.IndexByte(raw, '~')
			if start == -1 || start+1 == len(raw) {
				return false
			}
			inShift = raw[start+1] == '{'
			raw = raw[start+2:]
			continue
		}
		first, second := raw[0], raw[1]
		raw = raw[2:]
		switch {
		case first == '~' && second == '}':
			if hasPair {
				return true
			}
			inShift = false
		case first == '~' && (second == '\n' || second == '~'):
			// Line continuation and escaped tildes do not encode a GB pair.
		case first >= 0x21 && first < 0x7e && second >= 0x21 && second <= 0x7e:
			hasPair = true
		default:
			return false
		}
	}
	return false
}

// Short GBK names can be too sparse for the detector. Look for at least two
// adjacent Han characters in a clean GBK decode, with a run of high bytes to
// distinguish it from isolated accented letters or punctuation.
func decodeLikelyGBK(raw []byte) []byte {
	run := 0
	for _, b := range raw {
		if b < utf8.RuneSelf {
			run = 0
		} else {
			run++
		}
		if run == 4 {
			break
		}
	}
	if run < 4 {
		return nil
	}
	out, err := simplifiedchinese.GBK.NewDecoder().Bytes(raw)
	if err != nil || bytes.ContainsRune(out, utf8.RuneError) {
		return nil
	}
	previousHan := false
	for rest := out; len(rest) > 0; {
		r, size := utf8.DecodeRune(rest)
		han := stdunicode.Is(stdunicode.Han, r)
		if previousHan && han {
			return out
		}
		previousHan = han
		rest = rest[size:]
	}
	return nil
}

// ASCII is common to both UTF-8 and legacy encodings. Only count non-ASCII
// bytes and require at least three valid multibyte bytes per invalid byte.
func mostlyUTF8Multibyte(raw []byte) bool {
	var valid, invalid int
	for len(raw) != 0 {
		_, size := utf8.DecodeRune(raw)
		if size > 1 {
			valid += size
		} else if raw[0] >= utf8.RuneSelf {
			invalid++
		}
		raw = raw[size:]
	}
	return valid > 0 && invalid <= valid/3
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

	// A positive match requires ASCII code units with a zero byte. Ordinary
	// UTF-8 playlists can skip the per-pair scan entirely.
	if bytes.IndexByte(sample, 0) < 0 {
		return unicode.BigEndian, false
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
