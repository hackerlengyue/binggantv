// Package scan expands channel URL templates and probes the resulting streams.
package scan

import (
	"fmt"
	"math/big"
	"strconv"
	"strings"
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
	count     int
	base      int
	width     int
	maxDigits int
	uppercase bool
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
	var value, offset big.Int
	var digits [64]byte
	for i := range candidates {
		var url strings.Builder
		url.Grow(capacity)
		stride := count
		for _, spec := range ranges {
			stride /= spec.count
			offset.SetInt64(int64(i / stride % spec.count))
			value.Add(spec.start, &offset)
			var number []byte
			if value.IsUint64() {
				number = strconv.AppendUint(digits[:0], value.Uint64(), spec.base)
			} else {
				number = value.Append(digits[:0], spec.base)
			}
			if spec.uppercase {
				for j, digit := range number {
					if digit >= 'a' && digit <= 'f' {
						number[j] = digit - 'a' + 'A'
					}
				}
			}
			url.WriteString(spec.prefix)
			for range spec.width - len(number) {
				url.WriteByte('0')
			}
			url.Write(number)
		}
		url.WriteString(suffix)
		name := append(digits[:0], "扫源 "...)
		name = strconv.AppendInt(name, int64(i+1), 10)
		candidates[i] = Candidate{Index: i, Name: string(name), URL: url.String()}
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
