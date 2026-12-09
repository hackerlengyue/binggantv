package netx

import "bytes"

// SkipXMLDoctype consumes an XML DOCTYPE declaration up to and including its
// closing '>' outside quoted values and an optional internal subset. b starts
// immediately after "<!DOCTYPE". It reports false while the declaration is
// still open, so callers can keep reading.
func SkipXMLDoctype(b []byte) ([]byte, bool) {
	var quote byte
	bracketDepth := 0
	for i := 0; i < len(b); i++ {
		c := b[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if bracketDepth > 0 && bytes.HasPrefix(b[i:], []byte("<!--")) {
			end := bytes.Index(b[i+4:], []byte("-->"))
			if end < 0 {
				return nil, false
			}
			i += 4 + end + 2
			continue
		}
		if bracketDepth > 0 && bytes.HasPrefix(b[i:], []byte("<?")) {
			end := bytes.Index(b[i+2:], []byte("?>"))
			if end < 0 {
				return nil, false
			}
			i += 2 + end + 1
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
		case '>':
			if bracketDepth == 0 {
				return b[i+1:], true
			}
		}
	}
	return nil, false
}
