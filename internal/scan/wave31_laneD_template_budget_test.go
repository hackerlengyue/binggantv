package scan

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"
)

func TestWave31LaneDTemplateBudget(t *testing.T) {
	// Count both ranges, their fixed prefixes, and the multibyte suffix.
	template := "https://example.test/(00-19)/(00-99)/" + strings.Repeat("界", 680)
	count, err := CountCandidates(template, 2000)
	if err != nil || count != 2000 {
		t.Fatalf("CountCandidates = %d, %v", count, err)
	}
	candidates, err := ExpandTemplate(template, 2000)
	if err != nil || len(candidates) != count {
		t.Fatalf("ExpandTemplate returned %d candidates, %v", len(candidates), err)
	}

	boundary := strings.Repeat("a", MaxExpandedBytes/2-1) + "(1-2)"
	if count, err := CountCandidates(boundary, 2); err != nil || count != 2 {
		t.Fatalf("at byte limit: count = %d, %v", count, err)
	}
	for _, tc := range []struct {
		name, template string
		limit          int
	}{
		{"past byte limit", boundary + "x", 2},
		{"large paste", "(0-1999)" + strings.Repeat("a", 2<<20), 2000},
		{"int product would overflow", "https://host/(1-" + strconv.Itoa(math.MaxInt) + ")", math.MaxInt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, err := CountCandidates(tc.template, tc.limit)
			var exp *ExpansionError
			if n != 0 || !errors.As(err, &exp) || exp.Kind != ExpansionByteLimit || exp.Limit != MaxExpandedBytes {
				t.Fatalf("count = %d, error = %v, want byte budget error", n, err)
			}
			got, err := ExpandTemplate(tc.template, tc.limit)
			if got != nil || !errors.As(err, &exp) || exp.Kind != ExpansionByteLimit || exp.Limit != MaxExpandedBytes {
				t.Fatalf("expanded %d candidates, error = %v, want byte budget error", len(got), err)
			}
		})
	}
}
