package subtitle

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func BenchmarkRound2ASS(b *testing.B) {
	const dialogue = `Dialogue: 0,0:01:02.50,0:01:04.50,Default,,0,0,0,,{\i1}News, weather and sports{\i0}\NHighlights` + "\n"
	raw := "[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
		strings.Repeat(dialogue, 5000)
	for b.Loop() {
		if len(ParseASS(raw)) != 5000 {
			b.Fatal("missing cues")
		}
	}
}

func BenchmarkRound2LiveIndexBuild(b *testing.B) {
	cues := make([]Cue, 5000)
	for i := range cues {
		cues[i] = Cue{Start: time.Duration(i) * time.Second, End: time.Duration(i+2) * time.Second, Text: fmt.Sprintf("Caption %d\n Second line", i)}
	}
	for b.Loop() {
		if NewLiveCueIndex(cues).Len() != len(cues) {
			b.Fatal("missing cues")
		}
	}
}

func BenchmarkRound2CueAt(b *testing.B) {
	cues := make([]Cue, 5000)
	for i := range cues {
		cues[i] = Cue{Start: time.Duration(i*2) * time.Second, End: time.Duration(i*2+1) * time.Second}
	}
	for _, tc := range []struct {
		name string
		pos  time.Duration
		want *Cue
	}{
		{"Active", cues[2400].Start, &cues[2400]},
		{"Gap", cues[2400].End, nil},
	} {
		b.Run(tc.name, func(b *testing.B) {
			for b.Loop() {
				if CueAt(cues, tc.pos) != tc.want {
					b.Fatal("wrong cue")
				}
			}
		})
	}
}

func BenchmarkRound2TranslationPrompt(b *testing.B) {
	const text = "Let's return to our live coverage."
	b.Run("Plain", func(b *testing.B) {
		for b.Loop() {
			if llmUserMessage(TranslatorConfig{}, text, nil, MediaContext{}) == "" {
				b.Fatal("missing prompt")
			}
		}
	})
	b.Run("LiveContext", func(b *testing.B) {
		config := TranslatorConfig{LLMEnableContext: true, LLMMaxContextLines: 5}
		media := MediaContext{ChannelName: "Channel One", Category: "News & Weather", ProgramTitle: "晚间新闻 Live"}
		lines := []string{"Welcome to the evening bulletin.", "It is the first major storm of the season.", "Our correspondent joins us now."}
		for b.Loop() {
			if llmUserMessage(config, text, lines, media) == "" {
				b.Fatal("missing prompt")
			}
		}
	})
}
