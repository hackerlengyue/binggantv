package netx

// iptvHeaderSignature marks an extended M3U header line carrying player
// attributes, the way the app's own exporter writes it:
//
//	#EXTM3U url-tvg="..." catchup="append"
//
// The strict HLS signature check rejects anything after the token, so this
// scanner exists to recognize an attribute-bearing channel-list header without
// rescanning the accumulated prefix on every read.
const iptvHeaderSignature = "#EXTM3U"

// IPTVHeaderState reports how an attribute-bearing #EXTM3U header line has been
// classified by IPTVHeaderScanner.
type IPTVHeaderState uint8

const (
	// IPTVHeaderNeedMore reports that the bytes seen so far are still a
	// plausible header line: a partial signature, the complete signature, or an
	// attribute list that has not reached the end of its line yet.
	IPTVHeaderNeedMore IPTVHeaderState = iota
	// IPTVHeaderComplete reports a complete attribute-bearing header line.
	IPTVHeaderComplete
	// IPTVHeaderNotIPTV reports that the first line is not an attribute-bearing
	// IPTV header: a plain "#EXTM3U" signature, junk after the signature, or a
	// value the attribute grammar rejects.
	IPTVHeaderNotIPTV
)

// iptvHeaderPhase is the scanner position within the header line.
type iptvHeaderPhase uint8

const (
	iptvPhaseSignature iptvHeaderPhase = iota
	iptvPhaseAfterSignature
	// iptvPhaseGap skips horizontal whitespace between attributes.
	iptvPhaseGap
	iptvPhaseName
	iptvPhaseAfterEquals
	iptvPhaseQuotedValue
	iptvPhaseUnquotedValue
)

// IPTVHeaderScanner incrementally classifies an attribute-bearing #EXTM3U
// header line. Each Feed call examines only the bytes it is given, so a header
// delivered in arbitrarily small reads costs O(n) work overall: no byte is
// ever rescanned. The zero value is ready to use.
//
// The grammar matches the whole-prefix classifier the scan probe used before:
// the signature must be followed by at least one space or tab, then zero or
// more "name=value" attributes separated by horizontal whitespace, terminated
// by CR, LF, or the end of the sample window. A quoted value may contain
// spaces and commas; an unquoted value runs to the next horizontal whitespace.
type IPTVHeaderScanner struct {
	phase      iptvHeaderPhase
	matched    int
	attributes int
	state      IPTVHeaderState
}

// Feed consumes chunk and returns the classification of everything seen so
// far. Once a terminal state is returned it never changes and later chunks are
// ignored.
func (s *IPTVHeaderScanner) Feed(chunk []byte) IPTVHeaderState {
	for i := 0; i < len(chunk) && s.state == IPTVHeaderNeedMore; i++ {
		s.feed(chunk[i])
	}
	return s.state
}

func (s *IPTVHeaderScanner) feed(b byte) {
	switch s.phase {
	case iptvPhaseSignature:
		if b != iptvHeaderSignature[s.matched] {
			s.state = IPTVHeaderNotIPTV
			return
		}
		s.matched++
		if s.matched == len(iptvHeaderSignature) {
			s.phase = iptvPhaseAfterSignature
		}
	case iptvPhaseAfterSignature:
		// The plain "#EXTM3U" line has no attributes; it is classified by the
		// strict HLS scanner instead.
		switch b {
		case ' ', '\t':
			s.phase = iptvPhaseGap
		default:
			s.state = IPTVHeaderNotIPTV
		}
	case iptvPhaseGap:
		switch {
		case b == ' ' || b == '\t':
		case b == '\r' || b == '\n':
			s.endLine()
		case isIPTVHeaderNameByte(b):
			s.phase = iptvPhaseName
		default:
			s.state = IPTVHeaderNotIPTV
		}
	case iptvPhaseName:
		switch {
		case isIPTVHeaderNameByte(b):
		case b == '=':
			s.phase = iptvPhaseAfterEquals
		case b == '\r' || b == '\n':
			// A trailing bare name is tolerated after at least one complete
			// attribute, matching the historical whole-prefix parser.
			s.endLine()
		default:
			// A name followed by anything but '=' (including whitespace) is not
			// a valid attribute list.
			s.state = IPTVHeaderNotIPTV
		}
	case iptvPhaseAfterEquals:
		switch {
		case b == '"':
			s.phase = iptvPhaseQuotedValue
		case b == '\r' || b == '\n':
			// The line ends right after '=': clearly a header.
			s.state = IPTVHeaderComplete
		case b == ' ' || b == '\t':
			// An unquoted value must have at least one byte.
			s.state = IPTVHeaderNotIPTV
		default:
			s.phase = iptvPhaseUnquotedValue
		}
	case iptvPhaseQuotedValue:
		switch b {
		case '"':
			s.attributes++
			s.phase = iptvPhaseGap
		case '\r', '\n':
			// The line ends inside the quotes; the attribute still proves this
			// is an IPTV header line.
			s.state = IPTVHeaderComplete
		}
	case iptvPhaseUnquotedValue:
		switch b {
		case ' ', '\t':
			s.attributes++
			s.phase = iptvPhaseGap
		case '\r', '\n':
			s.state = IPTVHeaderComplete
		}
	}
}

// endLine completes the current header line when at least one attribute has
// been parsed.
func (s *IPTVHeaderScanner) endLine() {
	if s.attributes > 0 {
		s.state = IPTVHeaderComplete
		return
	}
	s.state = IPTVHeaderNotIPTV
}

// Complete reports a complete attribute-bearing header line.
func (s *IPTVHeaderScanner) Complete() bool {
	return s.state == IPTVHeaderComplete
}

// Pending reports that the input so far could still become an attribute-bearing
// header line, so the MIME fallback must wait for more bytes (or the end of the
// representation).
func (s *IPTVHeaderScanner) Pending() bool {
	return s.state == IPTVHeaderNeedMore
}

// Cutoff classifies the header when no more bytes will arrive from the current
// sample. atRepresentationEnd reports a true end of the representation; false
// reports a mid-representation range cutoff, where an unresolved header stays
// pending so the MIME fallback is never opened for it.
//
// A header cut after '=' or inside a value is complete (the attribute proves
// the format). A header cut after only the signature or between attributes is
// complete only when it already has an attribute; otherwise it is either
// rejected at a true end or left pending at a mid-representation cutoff.
func (s *IPTVHeaderScanner) Cutoff(atRepresentationEnd bool) bool {
	switch s.state {
	case IPTVHeaderComplete:
		return true
	case IPTVHeaderNotIPTV:
		return false
	}
	switch s.phase {
	case iptvPhaseAfterEquals, iptvPhaseQuotedValue, iptvPhaseUnquotedValue:
		s.state = IPTVHeaderComplete
	case iptvPhaseGap, iptvPhaseName:
		if s.attributes > 0 {
			s.state = IPTVHeaderComplete
		} else if atRepresentationEnd {
			s.state = IPTVHeaderNotIPTV
		}
	default:
		// Only the signature (or part of it) has arrived.
		if atRepresentationEnd {
			s.state = IPTVHeaderNotIPTV
		}
	}
	return s.state == IPTVHeaderComplete
}

// isIPTVHeaderNameByte reports whether b belongs to a header attribute name
// (the app's exporter uses names such as url-tvg and catchup-source).
func isIPTVHeaderNameByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_'
}
