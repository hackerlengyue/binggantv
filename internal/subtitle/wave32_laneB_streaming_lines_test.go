package subtitle

import (
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestLineDenseSidecars(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines []string
		parse func(string) []Cue
		want  string
	}{
		{"SRT", []string{"1", "00:00:01,000 --> 00:00:02,000", "hello", "there"}, ParseSRT, "hello\nthere"},
		{"WebVTT", []string{"WEBVTT", "metadata", "", "00:01.000 --> 00:02.000", "hello", "there"}, ParseWebVTT, "hello\nthere"},
		{"ASS", []string{"[Events]", "Format: Start, End, Text", "Dialogue: 0:00:01.00,0:00:02.00,hello"}, ParseASS, "hello"},
	} {
		for name, eol := range map[string]string{"LF": "\n", "CRLF": "\r\n", "CR": "\r"} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				raw := "\ufeff" + strings.Repeat(eol, 1<<20) + strings.Join(tc.lines, eol)
				for parser, parse := range map[string]func(string) []Cue{"direct": tc.parse, "auto": ParseAuto} {
					var before, after runtime.MemStats
					runtime.ReadMemStats(&before)
					cues := parse(raw)
					runtime.ReadMemStats(&after)
					if len(cues) != 1 || cues[0] != (Cue{Start: time.Second, End: 2 * time.Second, Text: tc.want}) {
						t.Fatalf("unexpected cues: %+v", cues)
					}
					// A whole-file line index alone costs at least 8 MiB even on 32-bit builds.
					used := after.TotalAlloc - before.TotalAlloc
					t.Logf("%s parser allocated %d bytes", parser, used)
					if used > 512<<10 {
						t.Fatalf("allocated %d bytes for a single cue after blank lines", used)
					}
				}
			})
		}
	}
}
