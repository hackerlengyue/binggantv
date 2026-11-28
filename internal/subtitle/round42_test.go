package subtitle

import (
	"context"
	"testing"
	"time"

	"kankan/internal/testmedia"
)

func TestRound42SubtitlesFromScriptHLS(t *testing.T) {
	ffmpeg := ffmpegForTest(t)
	testmedia.RunScriptHLS(t, ffmpeg, func(t *testing.T, f *testmedia.ScriptHLS) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		var cues []Cue
		err := StreamEmbeddedSubtitlesWithOptions(ctx, ffmpeg, f.URL, "", f.Headers, f.ProxyURL, true, 0,
			func(cue Cue) { cues = append(cues, cue) })
		if err != nil || len(cues) != 1 || cues[0].Text != "demo-a" || cues[0].End <= cues[0].Start {
			t.Fatalf("subtitle cues=%+v, err=%v", cues, err)
		}
	})
}

func TestRound42ASRCapturesScriptHLS(t *testing.T) {
	ffmpeg := ffmpegForTest(t)
	dir := t.TempDir()
	modelFixture(t, dir, "english", "model.bin")
	recognizer := executableFixture(t, "whisper-cli", `
while [ "$#" -gt 0 ]; do
	case "$1" in
		-f) input="$2"; shift 2 ;;
		-of) output="$2"; shift 2 ;;
		*) shift ;;
	esac
done
test "$(wc -c < "$input")" -ge 32044 || exit 1
printf 'demo-b\n' > "$output.txt"
`)
	testmedia.RunScriptHLS(t, ffmpeg, func(t *testing.T, f *testmedia.ScriptHLS) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		var lines []LiveSubtitleLine
		session := NewLiveASRSession(LiveASRConfig{
			StreamURL: f.URL, Headers: f.Headers, ProxyURL: f.ProxyURL, DisableSystemProxy: true,
			FFmpegPath: ffmpeg, WhisperBinPath: recognizer,
			ModelID: "english", ModelDir: dir, ChunkSeconds: 4,
		}, func(line LiveSubtitleLine) { lines = append(lines, line) })
		err := session.Run(ctx)
		if err != nil || len(lines) == 0 || lines[0].Original != "demo-b" || !lines[0].Final {
			t.Fatalf("ASR lines=%+v, err=%v", lines, err)
		}
	})
}
