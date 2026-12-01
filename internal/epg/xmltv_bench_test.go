package epg

import (
	"fmt"
	"io"
	"strings"
	"testing"
)

func BenchmarkXMLTV20K(b *testing.B) {
	var feed strings.Builder
	feed.WriteString("<tv>\n")
	for i := range 1000 {
		fmt.Fprintf(&feed, "<channel id=\"station-%d\"><display-name>Station %d</display-name></channel>\n", i, i)
		for hour := range 20 {
			fmt.Fprintf(&feed, "<programme start=\"20261129%02d0000 +0800\" stop=\"20261129%02d0000 +0800\" channel=\"station-%d\"><title> </title><title>Programme %d</title><title lang=\"es\">Programa %d</title><desc>Schedule &amp; highlights.</desc></programme>\n", hour, hour+1, i, hour, hour)
		}
	}
	feed.WriteString("</tv>\n")
	raw := feed.String()
	for _, scanner := range []struct {
		name  string
		parse func(io.Reader) (*Guide, error)
	}{
		{"Strict", ParseXMLTV},
		{"Hybrid", HybridScanner{}.Parse},
	} {
		b.Run(scanner.name, func(b *testing.B) {
			b.SetBytes(int64(len(raw)))
			b.ReportAllocs()
			for b.Loop() {
				guide, err := scanner.parse(strings.NewReader(raw))
				if err != nil || len(guide.ProgramsByChannel) != 1000 || len(guide.ProgramsByChannel["station-0"]) != 20 {
					b.Fatalf("unexpected guide result: %v", err)
				}
			}
		})
	}
}
