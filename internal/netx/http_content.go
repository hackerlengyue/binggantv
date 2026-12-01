package netx

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode"
)

// HTTPHTMLSampleSize limits the body prefix inspected for mislabeled HTML.
const HTTPHTMLSampleSize = 4096

const utf8BOM = "\xef\xbb\xbf"

// HTTPMediaType returns the normalized media type, ignoring any parameters.
func HTTPMediaType(contentType string) string {
	if !strings.ContainsRune(contentType, ';') {
		return strings.ToLower(strings.TrimSpace(contentType))
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType, _, _ = strings.Cut(contentType, ";")
		mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	}
	return mediaType
}

// IsHTMLMediaType reports whether the normalized type identifies HTML or XHTML.
func IsHTMLMediaType(mediaType string) bool {
	mt := HTTPMediaType(mediaType)
	return mt == "text/html" || mt == "application/xhtml+xml"
}

// LooksLikeHTML reports whether a body prefix identifies HTML after leading comments and processing instructions.
func LooksLikeHTML(sample []byte) bool {
	if len(sample) > HTTPHTMLSampleSize {
		sample = sample[:HTTPHTMLSampleSize]
	}
	return looksLikeHTMLPrefix(htmlPrefix(sample))
}

// ReadLooksLikeHTML samples a stream until it can classify the prefix or reaches the sample limit.
// A stream that ends before providing any bytes returns io.ErrUnexpectedEOF.
func ReadLooksLikeHTML(r io.Reader) (bool, error) {
	return readLooksLikeHTML(r, false)
}

// ReadResponseLooksLikeHTML also checks for decompression errors in the sampled response bytes.
func ReadResponseLooksLikeHTML(resp *http.Response) (bool, error) {
	if resp == nil || resp.Body == nil {
		return false, io.ErrUnexpectedEOF
	}
	return readLooksLikeHTML(resp.Body, resp.Uncompressed)
}

// maxEmptyReads is how many times readLooksLikeHTML tolerates a reader that returns neither
// bytes nor an error before giving up, the way io.ReadAll does.
const maxEmptyReads = 100

func readLooksLikeHTML(r io.Reader, decoded bool) (bool, error) {
	if r == nil {
		return false, io.ErrUnexpectedEOF
	}
	var sample [HTTPHTMLSampleSize]byte
	size := 0
	emptyReads := 0
	for {
		n, err := r.Read(sample[size:])
		if n < 0 || n > len(sample)-size {
			return false, errors.New("netx: invalid read count")
		}
		size += n
		prefix := htmlPrefix(sample[:size])
		// Incomplete comments and processing instructions can precede HTML.
		if n > 0 && !bytes.HasPrefix(prefix, []byte("<!--")) && !bytes.HasPrefix(prefix, []byte("<?")) {
			if looksLikeHTMLPrefix(prefix) {
				return true, nil
			}
			if !mayStillBeHTML(prefix) && (!decoded || err == nil || errors.Is(err, io.EOF)) {
				return false, nil
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if size == 0 {
					return false, io.ErrUnexpectedEOF
				}
				return looksLikeHTMLPrefix(prefix), nil
			}
			return false, err
		}
		if size == len(sample) {
			return looksLikeHTMLPrefix(prefix), nil
		}
		if n > 0 {
			emptyReads = 0
		} else if emptyReads++; emptyReads >= maxEmptyReads {
			// A reader that neither produces bytes nor fails must not hang the caller.
			return false, io.ErrNoProgress
		}
	}
}

func htmlPrefix(sample []byte) []byte {
	prefix := bytes.TrimLeftFunc(sample, unicode.IsSpace)
	prefix = bytes.TrimLeftFunc(bytes.TrimPrefix(prefix, []byte(utf8BOM)), unicode.IsSpace)
	for {
		var opening, closing string
		switch {
		case bytes.HasPrefix(prefix, []byte("<!--")):
			opening, closing = "<!--", "-->"
		case bytes.HasPrefix(prefix, []byte("<?")):
			opening, closing = "<?", "?>"
		default:
			return prefix
		}
		end := bytes.Index(prefix[len(opening):], []byte(closing))
		if end < 0 {
			return prefix
		}
		prefix = bytes.TrimLeftFunc(prefix[len(opening)+end+len(closing):], unicode.IsSpace)
	}
}

func mayStillBeHTML(prefix []byte) bool {
	if len(prefix) == 0 {
		return true
	}
	// Allow enough bytes for an HTML tag and its terminating byte.
	return bytes.HasPrefix([]byte(utf8BOM), prefix) || (prefix[0] == '<' && len(prefix) < 16)
}

func looksLikeHTMLPrefix(prefix []byte) bool {
	if len(prefix) == 0 || prefix[0] != '<' || bytes.HasPrefix(prefix, []byte("<!--")) {
		return false
	}
	for _, marker := range []string{
		"<!doctype", "<html", "<head", "<body", "<title", "<meta", "<link", "<style", "<script", "<noscript", "<base",
		"<h1", "<h2", "<h3", "<h4", "<h5", "<h6", "<div", "<p", "<span", "<a", "<section", "<main", "<header",
		"<footer", "<nav", "<article", "<form", "<table", "<ul", "<ol", "<iframe", "<center", "<pre", "<br", "<img",
	} {
		if len(prefix) > len(marker) && strings.ContainsRune(" \t\r\n>/", rune(prefix[len(marker)])) &&
			strings.EqualFold(string(prefix[:len(marker)]), marker) {
			return true
		}
	}
	return strings.HasPrefix(http.DetectContentType(prefix), "text/html")
}
