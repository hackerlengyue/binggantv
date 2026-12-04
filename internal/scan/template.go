// Package scan expands channel URL templates and probes the resulting streams.
package scan

import (
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"unsafe"
)

type ExpansionErrorKind string

// MaxExpandedBytes limits the total URL buffer capacity reserved by one expansion.
const MaxExpandedBytes = 8 << 20

const (
	ExpansionEmptyTemplate                ExpansionErrorKind = "emptyTemplate"
	ExpansionMissingRange                 ExpansionErrorKind = "missingRange"
	ExpansionMalformedRange               ExpansionErrorKind = "malformedRange"
	ExpansionDescendingRange              ExpansionErrorKind = "descendingRange"
	ExpansionByteLimit                    ExpansionErrorKind = "byteLimit"
	ExpansionTooManyCandidates            ExpansionErrorKind = "tooManyCandidates"
	ExpansionInvalidMaximumCandidateCount ExpansionErrorKind = "invalidMaximumCandidateCount"
)

// ExpansionError describes a template validation or expansion limit failure.
type ExpansionError struct {
	Kind  ExpansionErrorKind
	Range string
	Limit int
}

func (e *ExpansionError) Error() string {
	switch e.Kind {
	case ExpansionEmptyTemplate:
		return "scan URL template is empty"
	case ExpansionMissingRange:
		return "scan URL template must contain a range such as (0-9)"
	case ExpansionMalformedRange:
		return fmt.Sprintf("malformed scan range %q", e.Range)
	case ExpansionDescendingRange:
		return fmt.Sprintf("descending scan range %q", e.Range)
	case ExpansionByteLimit:
		return fmt.Sprintf("expanded scan URLs exceed the byte budget of %d bytes", e.Limit)
	case ExpansionTooManyCandidates:
		return fmt.Sprintf("scan URL template exceeds the limit of %d candidates", e.Limit)
	case ExpansionInvalidMaximumCandidateCount:
		return fmt.Sprintf("maximum scan candidate count must be positive (got %d)", e.Limit)
	default:
		return string(e.Kind)
	}
}

// Candidate is an expanded URL with a zero-based index and a display name.
type Candidate struct {
	Index int
	Name  string
	URL   string
}

type templateRange struct {
	prefix    string
	start     *big.Int
	startU64  uint64
	useU64    bool
	count     int
	base      int
	width     int
	maxDigits int
	uppercase bool
}

const (
	hexLower = "0123456789abcdef"
	hexUpper = "0123456789ABCDEF"
)

func appendHexUint(dst []byte, v uint64, upper bool) []byte {
	if v == 0 {
		return append(dst, '0')
	}
	digits := hexLower
	if upper {
		digits = hexUpper
	}
	var buf [16]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = digits[v&0xf]
		v >>= 4
	}
	return append(dst, buf[i:]...)
}

// ExpandTemplate expands inclusive ranges, with the rightmost range varying fastest.
// The first hexadecimal letter sets the case for its range.
func ExpandTemplate(template string, maxCandidates int) ([]Candidate, error) {
	ranges, suffix, count, err := parseTemplate(template, maxCandidates)
	if err != nil {
		return nil, err
	}

	candidates := make([]Candidate, count)
	capacity := expandedURLCapacity(ranges, suffix)

	// Pre-size shared backing byte buffers for all URLs and display names so
	// expanding N candidates performs O(1) allocations instead of 2*N.
	urlBuf := make([]byte, 0, count*capacity)
	const namePrefix = "扫源 "
	maxNameDigits := len(strconv.Itoa(count))
	nameBuf := make([]byte, 0, count*(len(namePrefix)+maxNameDigits))
	urlEnds := make([]uint32, count)

	var posStack [8]int
	var pos []int
	if len(ranges) <= len(posStack) {
		pos = posStack[:len(ranges)]
	} else {
		pos = make([]int, len(ranges))
	}

	var value, offset big.Int
	var digits [64]byte
	lastRange := len(ranges) - 1

	for i := range count {
		for r := range ranges {
			spec := &ranges[r]
			urlBuf = append(urlBuf, spec.prefix...)
			if spec.useU64 {
				v := spec.startU64 + uint64(pos[r])
				if spec.width == 0 {
					if spec.base == 10 {
						urlBuf = strconv.AppendUint(urlBuf, v, 10)
					} else {
						urlBuf = appendHexUint(urlBuf, v, spec.uppercase)
					}
				} else {
					var number []byte
					if spec.base == 10 {
						number = strconv.AppendUint(digits[:0], v, 10)
					} else {
						number = appendHexUint(digits[:0], v, spec.uppercase)
					}
					for range spec.width - len(number) {
						urlBuf = append(urlBuf, '0')
					}
					urlBuf = append(urlBuf, number...)
				}
			} else {
				offset.SetInt64(int64(pos[r]))
				value.Add(spec.start, &offset)
				number := value.Append(digits[:0], spec.base)
				if spec.uppercase {
					for j, digit := range number {
						if digit >= 'a' && digit <= 'f' {
							number[j] = digit - 'a' + 'A'
						}
					}
				}
				for range spec.width - len(number) {
					urlBuf = append(urlBuf, '0')
				}
				urlBuf = append(urlBuf, number...)
			}
		}
		urlBuf = append(urlBuf, suffix...)
		urlEnds[i] = uint32(len(urlBuf))

		nameBuf = append(nameBuf, namePrefix...)
		nameBuf = strconv.AppendInt(nameBuf, int64(i+1), 10)

		// Advance odometer from rightmost range.
		for r := lastRange; r >= 0; r-- {
			pos[r]++
			if pos[r] < ranges[r].count {
				break
			}
			pos[r] = 0
		}
	}

	allURLs := unsafe.String(unsafe.SliceData(urlBuf), len(urlBuf))
	allNames := unsafe.String(unsafe.SliceData(nameBuf), len(nameBuf))
	uStart, nStart := 0, 0
	nDigitLen := len(namePrefix) + 1
	nextPow10 := 10
	for i := range candidates {
		if i+1 == nextPow10 {
			nDigitLen++
			nextPow10 *= 10
		}
		uEnd := int(urlEnds[i])
		nEnd := nStart + nDigitLen
		candidates[i] = Candidate{
			Index: i,
			Name:  allNames[nStart:nEnd],
			URL:   allURLs[uStart:uEnd],
		}
		uStart = uEnd
		nStart = nEnd
	}
	return candidates, nil
}

// CountCandidates validates a template and counts its URLs without expanding them.
func CountCandidates(template string, maxCandidates int) (int, error) {
	_, _, count, err := parseTemplate(template, maxCandidates)
	return count, err
}

func parseTemplate(template string, limit int) ([]templateRange, string, int, error) {
	if limit <= 0 {
		return nil, "", 0, &ExpansionError{Kind: ExpansionInvalidMaximumCandidateCount, Limit: limit}
	}
	rest := strings.TrimSpace(template)
	if rest == "" {
		return nil, "", 0, &ExpansionError{Kind: ExpansionEmptyTemplate}
	}

	var ranges []templateRange
	count := 1
	for {
		start := strings.IndexAny(rest, "()")
		if start < 0 {
			break
		}
		raw, suffix, closed := strings.Cut(rest[start+1:], ")")
		if rest[start] != '(' || !closed {
			return nil, "", 0, &ExpansionError{Kind: ExpansionMalformedRange, Range: rest[start:]}
		}

		spec, err := parseRange(raw, limit/count)
		if err != nil {
			if err.Kind == ExpansionTooManyCandidates {
				err.Limit = limit
			}
			return nil, "", 0, err
		}
		spec.prefix = rest[:start]
		ranges = append(ranges, spec)
		count *= spec.count
		rest = suffix
	}
	if len(ranges) == 0 {
		return nil, "", 0, &ExpansionError{Kind: ExpansionMissingRange}
	}
	if expandedURLCapacity(ranges, rest) > MaxExpandedBytes/count {
		return nil, "", 0, &ExpansionError{Kind: ExpansionByteLimit, Limit: MaxExpandedBytes}
	}
	return ranges, rest, count, nil
}

func expandedURLCapacity(ranges []templateRange, suffix string) int {
	// All lengths come from disjoint parts of the input, so their sum fits in int.
	size := len(suffix)
	for _, spec := range ranges {
		size += len(spec.prefix) + spec.maxDigits
	}
	return size
}

func parseRange(raw string, remaining int) (templateRange, *ExpansionError) {
	lower, upper, ok := strings.Cut(raw, "-")
	if !ok || lower == "" || upper == "" {
		return templateRange{}, &ExpansionError{Kind: ExpansionMalformedRange, Range: raw}
	}

	spec := templateRange{base: 10, maxDigits: max(len(lower), len(upper))}
	for _, endpoint := range []string{lower, upper} {
		if len(endpoint) > 1 && endpoint[0] == '0' {
			spec.width = max(spec.width, len(endpoint))
		}
		for _, digit := range endpoint {
			switch {
			case digit >= '0' && digit <= '9':
			case (digit >= 'a' && digit <= 'f') || (digit >= 'A' && digit <= 'F'):
				if spec.base == 10 {
					spec.uppercase = digit >= 'A' && digit <= 'F'
				}
				spec.base = 16
			default:
				return templateRange{}, &ExpansionError{Kind: ExpansionMalformedRange, Range: raw}
			}
		}
	}

	spec.start, _ = new(big.Int).SetString(lower, spec.base)
	end, _ := new(big.Int).SetString(upper, spec.base)
	if spec.start.IsUint64() && end.IsUint64() {
		spec.startU64 = spec.start.Uint64()
		spec.useU64 = true
	}
	difference := end.Sub(end, spec.start)
	if difference.Sign() < 0 {
		return templateRange{}, &ExpansionError{Kind: ExpansionDescendingRange, Range: raw}
	}
	// Compare before adding one or multiplying, even when the endpoints exceed int64.
	if difference.Cmp(big.NewInt(int64(remaining))) >= 0 {
		return templateRange{}, &ExpansionError{Kind: ExpansionTooManyCandidates}
	}
	spec.count = int(difference.Int64()) + 1
	return spec, nil
}
