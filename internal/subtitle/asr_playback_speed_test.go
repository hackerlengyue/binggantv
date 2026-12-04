package subtitle

import (
	"slices"
	"testing"
	"time"
)

func TestLiveASRSessionTimingAndRateAccessors(t *testing.T) {
	var nilSess *LiveASRSession
	if nilSess.IsFinite() {
		t.Fatal("nil session reported IsFinite() = true")
	}
	if got := nilSess.PlaybackRate(); got != 1 {
		t.Fatalf("nil session PlaybackRate() = %v, want 1", got)
	}
	if got := nilSess.StartOffset(); got != 0 {
		t.Fatalf("nil session StartOffset() = %v, want 0", got)
	}

	rolling := NewLiveASRSession(LiveASRConfig{
		StreamURL:    "https://example.test/catchup-rolling.m3u8",
		IsFinite:     false,
		PlaybackRate: 2.0,
	}, nil)
	if rolling.IsFinite() {
		t.Fatal("rolling HTTP catch-up session reported IsFinite() = true")
	}
	rollingArgs, err := rolling.AudioCaptureArgs()
	if err != nil {
		t.Fatalf("rolling AudioCaptureArgs: %v", err)
	}
	if slices.Contains(rollingArgs, "-readrate") || slices.Contains(rollingArgs, "-re") {
		t.Fatalf("non-finite session unexpectedly added pacing flags: %q", rollingArgs)
	}

	finite := NewLiveASRSession(LiveASRConfig{
		StreamURL:    "https://example.test/catchup-archive.m3u8",
		IsFinite:     true,
		StartOffset:  42 * time.Second,
		PlaybackRate: 0.5,
	}, nil)
	if !finite.IsFinite() {
		t.Fatal("finite archive session reported IsFinite() = false")
	}
	if got := finite.PlaybackRate(); got != 0.5 {
		t.Fatalf("finite PlaybackRate() = %v, want 0.5", got)
	}
	if got := finite.StartOffset(); got != 42*time.Second {
		t.Fatalf("finite StartOffset() = %v, want 42s", got)
	}
	finiteArgs, err := finite.AudioCaptureArgs()
	if err != nil {
		t.Fatalf("finite AudioCaptureArgs: %v", err)
	}
	rrIdx := slices.Index(finiteArgs, "-readrate")
	if rrIdx < 0 || rrIdx+1 >= len(finiteArgs) || finiteArgs[rrIdx+1] != "0.5" {
		t.Fatalf("finite AudioCaptureArgs missing -readrate 0.5: %q", finiteArgs)
	}
	ssIdx := slices.Index(finiteArgs, "-ss")
	if ssIdx < 0 || ssIdx+1 >= len(finiteArgs) || finiteArgs[ssIdx+1] != "42.000" {
		t.Fatalf("finite AudioCaptureArgs missing -ss 42.000: %q", finiteArgs)
	}

	local := NewLiveASRSession(LiveASRConfig{
		StreamURL:    "/tmp/sample.mp4",
		IsFinite:     false,
		PlaybackRate: 2.0,
	}, nil)
	if !local.IsFinite() {
		t.Fatal("local file session reported IsFinite() = false")
	}
	if got := local.PlaybackRate(); got != 2.0 {
		t.Fatalf("local PlaybackRate() = %v, want 2.0", got)
	}

	if !IsLocalASRInput("/tmp/sample.mp4") || !IsLocalASRInput("file:///tmp/sample.mp4") {
		t.Fatal("IsLocalASRInput rejected local file inputs")
	}
	if IsLocalASRInput("https://example.test/live.m3u8") {
		t.Fatal("IsLocalASRInput classified HTTP stream as local")
	}
	if !IsFiniteASRInput("/tmp/sample.mp4", false) {
		t.Fatal("IsFiniteASRInput returned false for local file with isFinite=false")
	}
	if !IsFiniteASRInput("https://example.test/vod.m3u8", true) {
		t.Fatal("IsFiniteASRInput returned false for HTTP stream with isFinite=true")
	}
	if IsFiniteASRInput("https://example.test/live.m3u8", false) {
		t.Fatal("IsFiniteASRInput returned true for HTTP stream with isFinite=false")
	}
}
