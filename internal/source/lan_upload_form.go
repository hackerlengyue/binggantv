package source

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	errLANFormEscape = errors.New("invalid URL-encoded form escape")
	errLANFormTitle  = errors.New("form title is too long")
	errLANFormToken  = errors.New("form token is too long")
)

const lanFormBaseBytes = int64(lanUploadMetadataOverheadBytes + len(defaultLANUploadTitle))

const (
	lanFormToken = iota
	lanFormTitle
	lanFormName
	lanFormContent
	lanFormFieldCount
)

type lanUploadForm struct {
	values  [lanFormFieldCount][]byte
	present [lanFormFieldCount]bool
	tooLong [lanFormFieldCount]bool
}

func (f *lanUploadForm) title() ([]byte, error) {
	if f.present[lanFormTitle] {
		if f.tooLong[lanFormTitle] {
			return nil, errLANFormTitle
		}
		return f.values[lanFormTitle], nil
	}
	if f.tooLong[lanFormName] {
		return nil, errLANFormTitle
	}
	return f.values[lanFormName], nil
}

func lanFormField(name string) int {
	switch name {
	case "token":
		return lanFormToken
	case "title":
		return lanFormTitle
	case "name":
		return lanFormName
	case "content":
		return lanFormContent
	default:
		return -1
	}
}

func lanUploadQueryToken(query string) string {
	for pair := range strings.SplitSeq(query, "&") {
		key, value, _ := strings.Cut(pair, "=")
		if len(key) > 3*len("token") || strings.ContainsRune(pair, ';') {
			continue
		}
		if name, err := url.QueryUnescape(key); err == nil && name == "token" {
			if token, err := url.QueryUnescape(value); err == nil {
				return strings.TrimSpace(token)
			}
		}
	}
	return ""
}

// lanFormDecoder decodes into the consumed portion of the reader's buffer.
// Only the partial escape state survives between fragments of a field.
type lanFormDecoder struct {
	digits int
	value  byte
}

func (d *lanFormDecoder) decode(data []byte) ([]byte, error) {
	if d.digits == 0 && bytes.IndexAny(data, "%+;") < 0 {
		return data, nil
	}
	n := 0
	for _, c := range data {
		if d.digits != 0 {
			switch {
			case '0' <= c && c <= '9':
				c -= '0'
			case 'A' <= c && c <= 'F':
				c -= 'A' - 10
			case 'a' <= c && c <= 'f':
				c -= 'a' - 10
			default:
				return nil, errLANFormEscape
			}
			d.value = d.value<<4 | c
			d.digits--
			if d.digits != 0 {
				continue
			}
			c = d.value
		} else {
			switch c {
			case '%':
				d.digits, d.value = 2, 0
				continue
			case '+':
				c = ' '
			case ';':
				return nil, errLANFormEscape
			}
		}
		data[n] = c
		n++
	}
	return data[:n], nil
}

// read retains only the first value of each accepted field. Calling it on the
// body before the query preserves form-field precedence. Unknown and repeated
// fields consume the same fixed reader buffer regardless of their length.
func (f *lanUploadForm) read(r io.Reader, reservation *lanUploadReservation) error {
	const chunkSize = 8 << 10
	reader := bufio.NewReaderSize(r, chunkSize)
	live := lanFormBaseBytes
	for _, value := range f.values {
		live += int64(cap(value))
	}

	var (
		key             [len("content")]byte
		keyLen          int
		field           = -1
		inKey           = true
		decoder         lanFormDecoder
		contentLeadBuf  [4]byte
		contentLeadLen  int
		contentTrimDone bool
		contentTrailOvf bool
		contentTrailBuf [4]byte
		contentTrailLen int
		scratch         []byte
	)
	resetContentTrim := func() {
		contentLeadLen = 0
		contentTrimDone = false
		contentTrailOvf = false
		contentTrailLen = 0
	}
	appendFieldBytes := func(fieldIdx int, data []byte, limit int) error {
		if len(data) == 0 {
			return nil
		}
		value := f.values[fieldIdx]
		needed := len(value) + len(data)
		if needed <= cap(value) {
			f.values[fieldIdx] = append(value, data...)
			return nil
		}
		nextCap := max(needed, 2*cap(value))
		if nextCap >= chunkSize/2 {
			nextCap = max(nextCap, chunkSize)
		}
		nextCap = min(limit, nextCap)
		if !reservation.resize(live + int64(nextCap)) {
			return errLANUploadBudgetExceeded
		}
		grown := make([]byte, len(value), nextCap)
		copy(grown, value)
		f.values[fieldIdx] = append(grown, data...)
		live += int64(nextCap - cap(value))
		reservation.resize(live)
		return nil
	}
	isUTF16BOM := func(b []byte) bool {
		return len(b) >= 2 && ((b[0] == 0xFE && b[1] == 0xFF) || (b[0] == 0xFF && b[1] == 0xFE))
	}
	for {
		chunk, readErr := reader.ReadSlice('&')
		if readErr == nil {
			chunk = chunk[:len(chunk)-1]
		} else if readErr != io.EOF && readErr != bufio.ErrBufferFull {
			return readErr
		}
		end := readErr != bufio.ErrBufferFull
		if inKey {
			keyBytes, value, separator := bytes.Cut(chunk, []byte("="))
			decoded, err := decoder.decode(keyBytes)
			if err != nil {
				return err
			}
			if keyLen+len(decoded) <= len(key) {
				copy(key[keyLen:], decoded)
				keyLen += len(decoded)
			} else {
				keyLen = len(key) + 1
			}
			if !separator && !end {
				continue
			}
			if decoder.digits != 0 {
				return errLANFormEscape
			}
			if keyLen <= len(key) {
				field = lanFormField(string(key[:keyLen]))
				if field >= 0 && f.present[field] {
					field = -1
				}
			}
			resetContentTrim()
			chunk = value
			inKey = false
		}
		decoded, err := decoder.decode(chunk)
		if err != nil {
			return err
		}
		if field >= 0 && len(decoded) > 0 && !f.tooLong[field] {
			switch field {
			case lanFormTitle, lanFormName:
				if len(f.values[field])+len(decoded) > lanTitleMaxBytes {
					// Bound retained memory while parsing; enforce the length
					// limit only after title/name precedence is resolved so an
					// unused overlong name cannot reject a valid title.
					f.tooLong[field] = true
				} else if err := appendFieldBytes(field, decoded, lanTitleMaxBytes); err != nil {
					return err
				}
			case lanFormToken:
				if len(f.values[field])+len(decoded) > 256 {
					// Bound retained memory while parsing; enforce the token
					// length limit only when the request actually relies on the
					// form token instead of already-verified header/query auth.
					f.tooLong[field] = true
				} else if err := appendFieldBytes(field, decoded, 256); err != nil {
					return err
				}
			default: // lanFormContent
				data := decoded
				if !contentTrimDone {
					if contentLeadLen > 0 {
						scratch = append(scratch[:0], contentLeadBuf[:contentLeadLen]...)
						scratch = append(scratch, data...)
						contentLeadLen = 0
						data = scratch
					}
					for len(data) > 0 {
						if !utf8.FullRune(data) {
							contentLeadLen = copy(contentLeadBuf[:], data)
							data = nil
							break
						}
						r, size := utf8.DecodeRune(data)
						if (r == utf8.RuneError && size == 1) || !unicode.IsSpace(r) {
							contentTrimDone = true
							break
						}
						data = data[size:]
					}
				}
				if len(data) == 0 {
					break
				}
				if contentTrailOvf {
					if contentTrailLen > 0 {
						scratch = append(scratch[:0], contentTrailBuf[:contentTrailLen]...)
						scratch = append(scratch, data...)
						contentTrailLen = 0
						data = scratch
					}
					for len(data) > 0 {
						if !utf8.FullRune(data) {
							contentTrailLen = copy(contentTrailBuf[:], data)
							data = nil
							break
						}
						r, size := utf8.DecodeRune(data)
						if (r == utf8.RuneError && size == 1) || !unicode.IsSpace(r) {
							return errPlaylistTooLarge
						}
						data = data[size:]
					}
					break
				}
				value := f.values[field]
				if len(value)+len(data) > maxPlaylistBytes {
					if isUTF16BOM(value) || (len(value) == 0 && isUTF16BOM(data)) {
						return errPlaylistTooLarge
					}
					// Pull back any incomplete trailing UTF-8 sequence from value
					// so a multi-byte space straddling maxPlaylistBytes is
					// classified as a single rune.
					prefixCut := 0
					for k := 1; k <= 3 && k <= len(value); k++ {
						if utf8.RuneStart(value[len(value)-k]) {
							if !utf8.FullRune(value[len(value)-k:]) {
								prefixCut = k
							}
							break
						}
					}
					if prefixCut > 0 {
						scratch = append(scratch[:0], value[len(value)-prefixCut:]...)
						scratch = append(scratch, data...)
						f.values[field] = value[:len(value)-prefixCut]
						value = f.values[field]
						data = scratch
					}
					nonSpaceEnd := 0
					pos := 0
					for pos < len(data) {
						rem := data[pos:]
						if !utf8.FullRune(rem) {
							contentTrailLen = copy(contentTrailBuf[:], rem)
							break
						}
						r, size := utf8.DecodeRune(rem)
						if (r == utf8.RuneError && size == 1) || !unicode.IsSpace(r) {
							nonSpaceEnd = pos + size
						}
						pos += size
					}
					if len(value)+nonSpaceEnd > maxPlaylistBytes {
						return errPlaylistTooLarge
					}
					if nonSpaceEnd > 0 {
						if err := appendFieldBytes(field, data[:nonSpaceEnd], maxPlaylistBytes); err != nil {
							return err
						}
					}
					contentTrailOvf = true
					break
				}
				if err := appendFieldBytes(field, data, maxPlaylistBytes); err != nil {
					return err
				}
			}
		}
		if end {
			if decoder.digits != 0 {
				return errLANFormEscape
			}
			if field == lanFormContent {
				if !contentTrimDone && contentLeadLen > 0 {
					if err := appendFieldBytes(field, contentLeadBuf[:contentLeadLen], maxPlaylistBytes); err != nil {
						return err
					}
				}
				if contentTrailOvf && contentTrailLen > 0 {
					return errPlaylistTooLarge
				}
				resetContentTrim()
			}
			if field >= 0 {
				f.present[field] = true
			}
			if readErr == io.EOF {
				return nil
			}
			keyLen, field, inKey = 0, -1, true
		}
	}
}
