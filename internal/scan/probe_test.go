package scan

import (
	"slices"
	"testing"

	"binggantv/internal/model"
)

func TestValidateStreamURLSupportsMMSAndMMSH(t *testing.T) {
	for _, raw := range []string{
		"mms://radio.example.test/live",
		"mmsh://radio.example.test:8080/live/station?token=1",
		"MMS://radio.example.test/Channel1",
		"MMSH://radio.example.test/Channel2",
	} {
		if got, err := validateStreamURL(raw, ModeEnhanced); err != nil || got == nil {
			t.Fatalf("validateStreamURL(%q, ModeEnhanced) = (%v, %v), want valid URL", raw, got, err)
		}
		if _, err := validateStreamURL(raw, ModeHTTP); err == nil {
			t.Fatalf("validateStreamURL(%q, ModeHTTP) succeeded, want rejection in HTTP-only mode", raw)
		}
	}
}

func TestEnhancedProbeRewritesMMSToMMSHAndPreservesCandidateURL(t *testing.T) {
	recorded := recordProbeArgs(t)
	ffprobe := fakeFFprobe(t, `{"streams":[{"codec_type":"video","codec_name":"wmv3","width":1280,"height":720},{"codec_type":"audio","codec_name":"wmav2","channels":2}]}`)

	// 1. Direct MediaProbe rewrites mms:// -> mmsh:// on -i and keeps mmsh:// intact.
	for _, tc := range []struct {
		rawURL     string
		wantTarget string
	}{
		{"mms://radio.example.test:1755/live/station?id=7", "mmsh://radio.example.test:1755/live/station?id=7"},
		{"MMS://radio.example.test/Live/Station", "mmsh://radio.example.test/Live/Station"},
		{"mmsh://radio.example.test/live/station", "mmsh://radio.example.test/live/station"},
		{"MMSH://radio.example.test/Live/Station", "mmsh://radio.example.test/Live/Station"},
	} {
		meta, err := MediaProbe(t.Context(), ffprobe, tc.rawURL, "ScanAgent", nil, false)
		if err != nil {
			t.Fatalf("MediaProbe(%q) error: %v", tc.rawURL, err)
		}
		if meta.Codec != "wmv3" || meta.DPI != "720P" {
			t.Fatalf("MediaProbe(%q) meta = %+v", tc.rawURL, meta)
		}
		calls := recorded()
		if len(calls) != 1 {
			t.Fatalf("MediaProbe(%q) invoked ffprobe %d times, want 1", tc.rawURL, len(calls))
		}
		args := calls[0]
		idx := slices.Index(args, "-i")
		if idx < 0 || idx+1 >= len(args) || args[idx+1] != tc.wantTarget {
			t.Fatalf("MediaProbe(%q) ffprobe args = %q, want -i %q", tc.rawURL, args, tc.wantTarget)
		}
	}

	// 2. Enhanced scan Run rewrites mms:// -> mmsh:// for FFprobe while preserving
	// the original mms:// URL on Result.Candidate.URL and ResultsToChannels.
	cfg := scanConfig("mms://radio.example.test/ch(1-2)")
	cfg.Mode = ModeEnhanced
	cfg.Concurrency = 1
	cfg.FFprobePath = ffprobe

	results, phase, err := Run(t.Context(), cfg, nil)
	if err != nil || phase != PhaseCompleted || len(results) != 2 {
		t.Fatalf("Run(mms://) = %+v, phase=%v, err=%v", results, phase, err)
	}

	wantCandidates := []string{
		"mms://radio.example.test/ch1",
		"mms://radio.example.test/ch2",
	}
	for i, res := range results {
		if !res.Reachable || res.Candidate.URL != wantCandidates[i] {
			t.Fatalf("result[%d] = %+v, want reachable with URL %q", i, res, wantCandidates[i])
		}
	}
	channels := ResultsToChannels(results, "MMS 扫源", 0)
	if len(channels) != 2 || channels[0][model.KeyURL] != wantCandidates[0] || channels[1][model.KeyURL] != wantCandidates[1] {
		t.Fatalf("ResultsToChannels = %+v, want preserved mms:// URLs", channels)
	}

	calls := recorded()
	if len(calls) != 2 {
		t.Fatalf("Run(mms://) ffprobe calls = %d, want 2", len(calls))
	}
	var gotTargets []string
	for _, args := range calls {
		idx := slices.Index(args, "-i")
		if idx < 0 || idx+1 >= len(args) {
			t.Fatalf("missing -i in %q", args)
		}
		gotTargets = append(gotTargets, args[idx+1])
	}
	slices.Sort(gotTargets)
	wantTargets := []string{
		"mmsh://radio.example.test/ch1",
		"mmsh://radio.example.test/ch2",
	}
	if !slices.Equal(gotTargets, wantTargets) {
		t.Fatalf("ffprobe -i targets = %q, want %q", gotTargets, wantTargets)
	}
}
