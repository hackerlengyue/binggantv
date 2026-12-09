package main

import (
	"testing"

	"binggantv/internal/i18n"
	"binggantv/internal/player"
)

// audioTracksTestState reads the fake surface's recorded live controls under
// its lock so the race detector stays happy.
type audioTracksTestState struct {
	audioDelayMs  int
	audioTrack    int
	subtitleTrack int
	quality       bool
	frameInterp   bool
}

func audioTracksTestSnapshot(f *fakeNativePlayerSurface) audioTracksTestState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return audioTracksTestState{
		audioDelayMs:  f.audioDelayMs,
		audioTrack:    f.audioTrack,
		subtitleTrack: f.subtitleTrack,
		quality:       f.quality,
		frameInterp:   f.frameInterp,
	}
}

func TestFormatAudioTrackLabel(t *testing.T) {
	tests := []struct {
		name  string
		track player.BackendTrack
		index int
		want  string
	}{
		{
			name: "full label dedupes name and language",
			track: player.BackendTrack{
				Name:          "中文",
				Language:      "zh",
				Codec:         "aac",
				Channels:      2,
				SampleRate:    48000,
				ChannelLayout: "stereo",
			},
			index: 0,
			want:  "中文 · AAC · stereo · 48kHz",
		},
		{
			name: "language only fills the identity",
			track: player.BackendTrack{
				Language:   "eng",
				Codec:      "eac3",
				Channels:   6,
				SampleRate: 48000,
			},
			index: 1,
			want:  "英语 · EAC3 · 5.1 · 48kHz",
		},
		{
			name: "missing metadata uses the ordinal fallback",
			track: player.BackendTrack{
				Codec:         "ac3",
				Channels:      6,
				ChannelLayout: "5.1",
			},
			index: 0,
			want:  "音轨 1 · AC3 · 5.1",
		},
		{
			name:  "empty track",
			track: player.BackendTrack{},
			index: 2,
			want:  "音轨 3",
		},
		{
			name:  "negative index omits the ordinal",
			track: player.BackendTrack{},
			index: -1,
			want:  "音轨",
		},
		{
			name: "engine echoes the language code as the title",
			track: player.BackendTrack{
				Name:       "eng",
				Language:   "eng",
				Codec:      "aac",
				Channels:   2,
				SampleRate: 44100,
			},
			index: 0,
			want:  "英语 · AAC · stereo · 44.1kHz",
		},
		{
			name: "region and three-letter tags resolve",
			track: player.BackendTrack{
				Name:     "导演评论",
				Language: "zh-CN",
				Codec:    " ac3 ",
			},
			index: 3,
			want:  "导演评论 · 中文 · AC3",
		},
		{
			name: "underscore region tag resolves",
			track: player.BackendTrack{
				Language: "zho_Hant",
				Codec:    "aac",
			},
			index: 0,
			want:  "中文 · AAC",
		},
		{
			name: "undetermined language is omitted",
			track: player.BackendTrack{
				Name:     "评论",
				Language: "und",
				Codec:    "aac",
			},
			index: 0,
			want:  "评论 · AAC",
		},
		{
			name: "full language name is kept as identity",
			track: player.BackendTrack{
				Language: "Chinese",
				Codec:    "aac",
			},
			index: 0,
			want:  "Chinese · AAC",
		},
		{
			name: "unknown code-shaped tag stays visible",
			track: player.BackendTrack{
				Language: "haw",
				Codec:    "aac",
			},
			index: 2,
			want:  "HAW · AAC",
		},
		{
			name: "unmapped channel count",
			track: player.BackendTrack{
				Codec:    "pcm_s16le",
				Channels: 4,
			},
			index: 0,
			want:  "音轨 1 · PCM_S16LE · 4ch",
		},
		{
			name: "fractional sample rate keeps its decimals",
			track: player.BackendTrack{
				SampleRate: 22050,
			},
			index: 0,
			want:  "音轨 1 · 22.05kHz",
		},
		{
			name: "reported layout wins over the channel count",
			track: player.BackendTrack{
				Codec:         "ac3",
				Channels:      2,
				ChannelLayout: " 5.1(side) ",
			},
			index: 0,
			want:  "音轨 1 · AC3 · 5.1(side)",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatAudioTrackLabel(tc.track, tc.index, i18n.LangZhHans); got != tc.want {
				t.Fatalf("formatAudioTrackLabel(%+v, %d) = %q, want %q", tc.track, tc.index, got, tc.want)
			}
		})
	}
}

func TestApplyLiveAudioDelay(t *testing.T) {
	tests := []struct {
		name          string
		withSurface   bool
		offsetMs      int
		homePodMode   bool
		wantApplied   bool
		wantEffective int
	}{
		{name: "live surface", withSurface: true, offsetMs: 250, wantApplied: true, wantEffective: 250},
		{name: "live surface homepod", withSurface: true, offsetMs: 250, homePodMode: true, wantApplied: true, wantEffective: 50},
		{name: "live surface negative offset", withSurface: true, offsetMs: -75, wantApplied: true, wantEffective: -75},
		{name: "live surface homepod zero", withSurface: true, offsetMs: 0, homePodMode: true, wantApplied: true, wantEffective: -200},
		{name: "nil surface still reports effective offset", offsetMs: 100, wantApplied: false, wantEffective: 100},
		{name: "nil surface homepod still reports effective offset", offsetMs: 100, homePodMode: true, wantApplied: false, wantEffective: -100},
		{name: "nil surface negative offset", offsetMs: -400, homePodMode: true, wantApplied: false, wantEffective: -600},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var fake *fakeNativePlayerSurface
			var surf nativePlayerSurface
			if tc.withSurface {
				fake = newFakeNativePlayerSurface("fake")
				surf = fake
			}

			applied, effective := applyLiveAudioDelay(surf, tc.offsetMs, tc.homePodMode)
			if applied != tc.wantApplied {
				t.Fatalf("applyLiveAudioDelay(...) applied = %v, want %v", applied, tc.wantApplied)
			}
			if effective != tc.wantEffective {
				t.Fatalf("applyLiveAudioDelay(...) effective = %d, want %d", effective, tc.wantEffective)
			}
			if fake == nil {
				return
			}
			if got := audioTracksTestSnapshot(fake).audioDelayMs; got != tc.wantEffective {
				t.Fatalf("SetAudioDelayMs received %d, want %d", got, tc.wantEffective)
			}
		})
	}
}

func TestApplyLiveAudioTrack(t *testing.T) {
	if applyLiveAudioTrack(nil, 2) {
		t.Fatal("applyLiveAudioTrack(nil) = true, want false")
	}

	for _, trackID := range []int{0, 3, -1} {
		fake := newFakeNativePlayerSurface("fake")
		if !applyLiveAudioTrack(fake, trackID) {
			t.Fatalf("applyLiveAudioTrack(fake, %d) = false, want true", trackID)
		}
		state := audioTracksTestSnapshot(fake)
		if state.audioTrack != trackID {
			t.Fatalf("SelectAudioTrack received %d, want %d", state.audioTrack, trackID)
		}
		if state.subtitleTrack != 0 {
			t.Fatalf("audio selection touched subtitle track %d, want 0", state.subtitleTrack)
		}
	}
}

func TestApplyLiveSubtitleTrack(t *testing.T) {
	if applyLiveSubtitleTrack(nil, 2) {
		t.Fatal("applyLiveSubtitleTrack(nil) = true, want false")
	}

	for _, trackID := range []int{0, 7, -1} {
		fake := newFakeNativePlayerSurface("fake")
		if !applyLiveSubtitleTrack(fake, trackID) {
			t.Fatalf("applyLiveSubtitleTrack(fake, %d) = false, want true", trackID)
		}
		state := audioTracksTestSnapshot(fake)
		if state.subtitleTrack != trackID {
			t.Fatalf("SelectSubtitleTrack received %d, want %d (negative disables)", state.subtitleTrack, trackID)
		}
		if state.audioTrack != 0 {
			t.Fatalf("subtitle selection touched audio track %d, want 0", state.audioTrack)
		}
	}
}

func TestApplyLiveVideoEffects(t *testing.T) {
	if applyLiveVideoEffects(nil, true, true) {
		t.Fatal("applyLiveVideoEffects(nil) = true, want false")
	}

	tests := []struct {
		name           string
		qualityEnhance bool
		frameInterp    bool
	}{
		{name: "both on", qualityEnhance: true, frameInterp: true},
		{name: "both off", qualityEnhance: false, frameInterp: false},
		{name: "quality only", qualityEnhance: true, frameInterp: false},
		{name: "frame interp only", qualityEnhance: false, frameInterp: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeNativePlayerSurface("fake")
			if !applyLiveVideoEffects(fake, tc.qualityEnhance, tc.frameInterp) {
				t.Fatal("applyLiveVideoEffects(fake) = false, want true")
			}
			state := audioTracksTestSnapshot(fake)
			if state.quality != tc.qualityEnhance {
				t.Fatalf("SetQualityEnhance received %v, want %v", state.quality, tc.qualityEnhance)
			}
			if state.frameInterp != tc.frameInterp {
				t.Fatalf("SetFrameInterp received %v, want %v", state.frameInterp, tc.frameInterp)
			}
		})
	}
}

// TestApplyLiveVideoEffectsNativeFrameInterpContract pins the AUDIT-6 P1-1
// contract: neither native engine runs the 2x interpolator, so requesting it
// live must report false (the caller reloads onto the FFmpeg relay) instead of
// silently pretending the filter is running. The quality half still applies
// immediately.
func TestApplyLiveVideoEffectsNativeFrameInterpContract(t *testing.T) {
	for _, kind := range []string{backendKindAppleplayer, backendKindLibmpv} {
		t.Run(kind+" rejects live frame interpolation", func(t *testing.T) {
			fake := newFakeNativePlayerSurface(kind)
			if applyLiveVideoEffects(fake, true, true) {
				t.Fatal("applyLiveVideoEffects = true, want false so the caller reloads onto the FFmpeg relay")
			}
			state := audioTracksTestSnapshot(fake)
			if !state.quality {
				t.Fatal("quality enhance was not applied live before reporting the reload")
			}
			if state.frameInterp {
				t.Fatal("SetFrameInterp was called on an engine that cannot interpolate")
			}
		})

		t.Run(kind+" applies quality-only and stopping interpolation", func(t *testing.T) {
			fake := newFakeNativePlayerSurface(kind)
			if !applyLiveVideoEffects(fake, true, false) {
				t.Fatal("quality-only request should apply live")
			}
			if state := audioTracksTestSnapshot(fake); !state.quality || state.frameInterp {
				t.Fatalf("state = %+v, want quality on and no interpolation", state)
			}
			// Simulate a stale "interpolation on" flag, then turn it off: that
			// always needs no reload.
			fake.SetFrameInterp(true)
			if !applyLiveVideoEffects(fake, true, false) {
				t.Fatal("turning interpolation off on a native surface should apply live")
			}
			if state := audioTracksTestSnapshot(fake); state.frameInterp {
				t.Fatal("interpolation flag was not cleared")
			}
		})
	}

	if nativeSurfaceRunsFrameInterp(nil) {
		t.Fatal("nativeSurfaceRunsFrameInterp(nil) = true, want false")
	}
	if !nativeSurfaceRunsFrameInterp(newFakeNativePlayerSurface("relay")) {
		t.Fatal("unknown/relay surface kinds should not be second-guessed")
	}
}

// TestApplyLiveAudioDelayUsesEnginePolicyConstant guards the shared HomePod
// compensation value: the live helper and the native open plan must agree.
func TestApplyLiveAudioDelayUsesEnginePolicyConstant(t *testing.T) {
	if player.HomePodAudioDelayCompensationMs != 200 {
		t.Fatalf("player.HomePodAudioDelayCompensationMs = %d, want 200", player.HomePodAudioDelayCompensationMs)
	}
	if _, effective := applyLiveAudioDelay(nil, 0, true); effective != -player.HomePodAudioDelayCompensationMs {
		t.Fatalf("HomePod effective delay = %d, want %d", effective, -player.HomePodAudioDelayCompensationMs)
	}
}

func TestAudioDelayAppleplayerStartupAndEngineRouting(t *testing.T) {
	tests := []struct {
		name         string
		activeEngine string
		offsetMs     int
		homePodMode  bool
		wantApplied  bool
		wantEffMs    int
	}{
		{
			name:         "in-flight open with empty engine rejects nonzero offset",
			activeEngine: "",
			offsetMs:     120,
			homePodMode:  false,
			wantApplied:  false,
			wantEffMs:    120,
		},
		{
			name:         "in-flight open with empty engine rejects homepod compensation",
			activeEngine: "",
			offsetMs:     0,
			homePodMode:  true,
			wantApplied:  false,
			wantEffMs:    -player.HomePodAudioDelayCompensationMs,
		},
		{
			name:         "avplayer rejects nonzero offset",
			activeEngine: player.EngineAVPlayer,
			offsetMs:     -150,
			homePodMode:  false,
			wantApplied:  false,
			wantEffMs:    -150,
		},
		{
			name:         "ksplayer applies nonzero offset live",
			activeEngine: player.EngineKSPlayer,
			offsetMs:     100,
			homePodMode:  true,
			wantApplied:  true,
			wantEffMs:    100 - player.HomePodAudioDelayCompensationMs,
		},
		{
			name:         "empty engine applies zero effective delay live",
			activeEngine: "",
			offsetMs:     player.HomePodAudioDelayCompensationMs,
			homePodMode:  true,
			wantApplied:  true,
			wantEffMs:    0,
		},
		{
			name:         "avplayer applies zero effective delay live",
			activeEngine: player.EngineAVPlayer,
			offsetMs:     0,
			homePodMode:  false,
			wantApplied:  true,
			wantEffMs:    0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeNativePlayerSurface(backendKindAppleplayer)
			fake.emit(player.BackendSnapshot{ActiveEngine: tc.activeEngine})
			const sentinel = 9999
			fake.SetAudioDelayMs(sentinel)

			applied, effMs := applyLiveAudioDelay(fake, tc.offsetMs, tc.homePodMode)
			if applied != tc.wantApplied {
				t.Fatalf("applyLiveAudioDelay applied = %v, want %v", applied, tc.wantApplied)
			}
			if effMs != tc.wantEffMs {
				t.Fatalf("applyLiveAudioDelay effectiveMs = %d, want %d", effMs, tc.wantEffMs)
			}
			state := audioTracksTestSnapshot(fake)
			if tc.wantApplied {
				if state.audioDelayMs != tc.wantEffMs {
					t.Fatalf("SetAudioDelayMs recorded %d, want %d", state.audioDelayMs, tc.wantEffMs)
				}
			} else if state.audioDelayMs != sentinel {
				t.Fatalf("SetAudioDelayMs unexpectedly called with %d when applied == false", state.audioDelayMs)
			}
		})
	}
}

func BenchmarkLocalizedAudioTrackLabel(b *testing.B) {
	track := player.BackendTrack{Language: "eng", Name: "eng", Codec: "aac", Channels: 2, SampleRate: 48000}
	for _, lang := range []i18n.Lang{i18n.LangZhHans, i18n.LangEn} {
		b.Run(string(lang), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if formatAudioTrackLabel(track, 0, lang) == "" {
					b.Fatal("missing audio track label")
				}
			}
		})
	}
}
