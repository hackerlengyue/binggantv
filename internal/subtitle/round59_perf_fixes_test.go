package subtitle

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Round59: subtitle capture must not hang when a descendant of the helper keeps
// the inherited stdout handle open after the helper exits, and per-frame cue
// lookup must have an O(log N) entry point over sorted cues.

// round59SleeperPid waits until pid no longer exists. Both capture fixtures
// spawn a background `sleep` that inherits stdout; killing it is what lets the
// reader reach EOF, so a surviving sleeper would either stall the capture or
// leave a stray process behind.
func round59WaitForProcessExit(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		proc, err := os.FindProcess(pid)
		if err == nil {
			err = proc.Signal(syscall.Signal(0))
		}
		if err != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("background descendant %d is still alive: capture did not terminate the helper's process group", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func round59ReadPidFile(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read descendant pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("descendant pid file %q holds %q: %v", path, string(raw), err)
	}
	return pid
}

func TestRound59EmbeddedSubtitlesDescendantHoldingStdout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "sleeper.pid")
	// The helper writes a complete WebVTT track, starts a background child that
	// inherits stdout, records its PID, and exits immediately. The old
	// StdoutPipe+read-to-EOF-before-Wait flow blocked until the context expired
	// because the sleeper still held the write end.
	ffmpeg := executableFixture(t, "ffmpeg", `
printf 'WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nfirst cue\n\n00:00:03.000 --> 00:00:04.000\nsecond cue\n\n'
sleep 10 &
printf '%d' $! > "`+pidFile+`"
`)

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var cues []Cue
	started := time.Now()
	err := StreamEmbeddedSubtitles(ctx, ffmpeg, filepath.Join(dir, "media.mkv"), "", nil, "", 0, func(c Cue) {
		cues = append(cues, c)
	})
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("StreamEmbeddedSubtitles with a descendant holding stdout: %v (elapsed=%v)", err, elapsed)
	}
	if elapsed >= time.Second {
		t.Fatalf("subtitle extraction took %v; a descendant holding stdout must not stall it until the context expires", elapsed)
	}
	if len(cues) != 2 || cues[0].Text != "first cue" || cues[1].Text != "second cue" {
		t.Fatalf("cues = %+v, want the two WebVTT cues", cues)
	}
	round59WaitForProcessExit(t, round59ReadPidFile(t, pidFile))
}

func TestRound59ASRCaptureDescendantHoldingStdout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "sleeper.pid")
	// Same shape as the subtitle fixture: emit PCM (one short read is one
	// chunk), leave a background child holding stdout, exit.
	ffmpeg := executableFixture(t, "ffmpeg", `
printf '\0\0\0\0'
sleep 10 &
printf '%d' $! > "`+pidFile+`"
`)
	recognizer := executableFixture(t, "sherpa-onnx-offline", `printf '{"text":"round59-asr"}\n'`)

	var lines []LiveSubtitleLine
	session := NewLiveASRSession(LiveASRConfig{
		StreamURL:    filepath.Join(dir, "sample.wav"),
		ChunkSeconds: 1,
	}, func(line LiveSubtitleLine) { lines = append(lines, line) })
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()

	started := time.Now()
	retryable, err := session.runAudioCapture(ctx, ffmpeg, session.config.StreamURL, dir,
		[]string{"-i", "ignored-by-fixture"}, localASR{kind: asrSherpaOffline, bin: recognizer}, false, false)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("runAudioCapture with a descendant holding stdout: %v (elapsed=%v)", err, elapsed)
	}
	if retryable {
		t.Fatal("runAudioCapture reported a retryable failure for a successful capture")
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("ASR capture took %v; a descendant holding stdout must not stall it until the context expires", elapsed)
	}
	if len(lines) != 1 || lines[0].Original != "round59-asr" || !lines[0].Final {
		t.Fatalf("transcripts = %+v, want one final round59-asr line", lines)
	}
	round59WaitForProcessExit(t, round59ReadPidFile(t, pidFile))
}

func TestRound59EmbeddedSubtitlesEscapedDescendantDrains(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "escaped.pid")
	// Job control puts the sleeper in its own process group, so the capture's
	// process-group kill after FFmpeg exits cannot reach it. The bounded drain
	// must close the pipe anyway and keep the buffered cue.
	ffmpeg := executableFixture(t, "ffmpeg", `
printf 'WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nbuffered cue\n\n'
set -m
sleep 10 &
set +m
printf '%d' $! > "`+pidFile+`"
`)

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var cues []Cue
	started := time.Now()
	err := StreamEmbeddedSubtitles(ctx, ffmpeg, filepath.Join(dir, "media.mkv"), "", nil, "", 0, func(c Cue) {
		cues = append(cues, c)
	})
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("StreamEmbeddedSubtitles with an escaped descendant: %v (elapsed=%v)", err, elapsed)
	}
	if elapsed >= 4*time.Second {
		t.Fatalf("subtitle extraction took %v; the bounded drain must end it long before the context expires", elapsed)
	}
	if len(cues) != 1 || cues[0].Text != "buffered cue" {
		t.Fatalf("cues = %+v, want the buffered cue written before FFmpeg exited", cues)
	}
	pid := round59ReadPidFile(t, pidFile)
	if proc, findErr := os.FindProcess(pid); findErr == nil {
		_ = proc.Kill()
	}
	round59WaitForProcessExit(t, pid)
}

func TestRound59ASRCaptureEscapedDescendantDrains(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "escaped.pid")
	ffmpeg := executableFixture(t, "ffmpeg", `
printf '\0\0\0\0'
set -m
sleep 10 &
set +m
printf '%d' $! > "`+pidFile+`"
`)
	recognizer := executableFixture(t, "sherpa-onnx-offline", `printf '{"text":"round59-drained"}\n'`)

	var lines []LiveSubtitleLine
	session := NewLiveASRSession(LiveASRConfig{
		StreamURL:    filepath.Join(dir, "sample.wav"),
		ChunkSeconds: 1,
	}, func(line LiveSubtitleLine) { lines = append(lines, line) })
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()

	started := time.Now()
	retryable, err := session.runAudioCapture(ctx, ffmpeg, session.config.StreamURL, dir,
		[]string{"-i", "ignored-by-fixture"}, localASR{kind: asrSherpaOffline, bin: recognizer}, false, false)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("runAudioCapture with an escaped descendant: %v (elapsed=%v)", err, elapsed)
	}
	if retryable {
		t.Fatal("runAudioCapture reported a retryable failure for a successful capture")
	}
	if elapsed >= 4*time.Second {
		t.Fatalf("ASR capture took %v; the bounded drain must end it long before the context expires", elapsed)
	}
	// The drain-closed pipe must reach the decoder as a clean end of stream, so
	// the PCM already read is still transcribed.
	if len(lines) != 1 || lines[0].Original != "round59-drained" || !lines[0].Final {
		t.Fatalf("transcripts = %+v, want one final round59-drained line", lines)
	}
	pid := round59ReadPidFile(t, pidFile)
	if proc, findErr := os.FindProcess(pid); findErr == nil {
		_ = proc.Kill()
	}
	round59WaitForProcessExit(t, pid)
}

func TestRound59CueAtSortedMatchesCueAt(t *testing.T) {
	const count = 10_000
	cues := make([]Cue, count)
	for i := range cues {
		start := time.Duration(i) * 1500 * time.Millisecond
		cues[i] = Cue{Start: start, End: start + 3*time.Second, Text: fmt.Sprintf("cue-%d", i)}
	}

	positions := []time.Duration{-2 * time.Second, 0}
	for i := 0; i < count; i += 41 {
		c := cues[i]
		positions = append(positions,
			c.Start-1, c.Start, c.Start+time.Second, c.End-1, c.End, c.End+time.Second)
	}
	last := cues[count-1]
	positions = append(positions, last.Start, last.End, last.End+time.Hour)

	for _, pos := range positions {
		want := CueAt(cues, pos)
		got := CueAtSorted(cues, pos)
		if got != want {
			t.Fatalf("CueAtSorted(%v) = %+v, CueAt = %+v over %d cues", pos, got, want, count)
		}
	}
	// The most recently started active cue wins: with a 1.5s stride and 3s
	// spans exactly two cues overlap in the middle of each stride.
	if cue := CueAtSorted(cues, 2*time.Second); cue == nil || cue.Text != "cue-1" {
		t.Fatalf("CueAtSorted(mid-overlap) = %+v, want cue-1 (the later start)", cue)
	}
	if cue := CueAtSorted(cues, cues[5000].Start); cue == nil || cue.Text != "cue-5000" {
		t.Fatalf("CueAtSorted(exact start) = %+v, want cue-5000", cue)
	}
	// At cue-5000's end, cue-5001 is still running and cue-5002 starts exactly
	// there (a 1.5s stride against 3s spans), so the most recently started cue
	// is cue-5002: End is exclusive for cue-5000 but Start is inclusive.
	if cue := CueAtSorted(cues, cues[5000].End); cue == nil || cue.Text != "cue-5002" {
		t.Fatalf("CueAtSorted(exact end) = %+v, want cue-5002", cue)
	}
	if cue := CueAtSorted(cues, last.End); cue != nil {
		t.Fatalf("CueAtSorted(past the last end) = %+v, want nil", cue)
	}

	// Equal starts favor the earliest active cue in slice order, exactly like
	// CueAt's tie-breaking.
	equalStart := []Cue{
		{Start: 2 * time.Second, End: 2500 * time.Millisecond, Text: "first"},
		{Start: 2 * time.Second, End: 3 * time.Second, Text: "second"},
		{Start: 2 * time.Second, End: 4 * time.Second, Text: "third"},
	}
	for _, tc := range []struct {
		pos  time.Duration
		want string
	}{
		{1900 * time.Millisecond, ""},
		{2 * time.Second, "first"},
		{2400 * time.Millisecond, "first"},
		{2500 * time.Millisecond, "second"},
		{3100 * time.Millisecond, "third"},
		{4 * time.Second, ""},
	} {
		got := ""
		if cue := CueAtSorted(equalStart, tc.pos); cue != nil {
			got = cue.Text
		}
		if got != tc.want {
			t.Fatalf("CueAtSorted(equal-start, %v) = %q, want %q", tc.pos, got, tc.want)
		}
		if cue, wantCue := CueAtSorted(equalStart, tc.pos), CueAt(equalStart, tc.pos); cue != wantCue {
			t.Fatalf("CueAtSorted(equal-start, %v) = %+v, CueAt = %+v", tc.pos, cue, wantCue)
		}
	}

	// Overlapping cues with a gap, plus the empty slice.
	gapped := []Cue{
		{Start: 0, End: 2 * time.Second, Text: "early"},
		{Start: time.Second, End: 1500 * time.Millisecond, Text: "short"},
	}
	for _, tc := range []struct {
		pos  time.Duration
		want string
	}{
		{1200 * time.Millisecond, "short"},
		{1700 * time.Millisecond, "early"},
		{2500 * time.Millisecond, ""},
	} {
		got := ""
		if cue := CueAtSorted(gapped, tc.pos); cue != nil {
			got = cue.Text
		}
		if got != tc.want {
			t.Fatalf("CueAtSorted(gapped, %v) = %q, want %q", tc.pos, got, tc.want)
		}
	}
	if cue := CueAtSorted(nil, time.Second); cue != nil {
		t.Fatalf("CueAtSorted(nil) = %+v, want nil", cue)
	}
	if cue := CueAtSorted([]Cue{}, time.Second); cue != nil {
		t.Fatalf("CueAtSorted(empty) = %+v, want nil", cue)
	}
}
