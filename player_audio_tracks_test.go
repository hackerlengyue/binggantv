package main

import (
	"fmt"
	"math/rand/v2"
	"net/url"
	"strings"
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

func TestProp_AudioTrackISO639BAndOriginAndProxyCacheKey(t *testing.T) {
	t.Run("ISO639_2B_All13Locales", func(t *testing.T) {
		bibCodes := []string{
			"alb", "arm", "baq", "bur", "chi",
			"cze", "dut", "fre", "geo", "ger",
			"gre", "ice", "mac", "mao", "may",
			"per", "rum", "slo", "tib", "wel",
		}
		if len(bibCodes) != 20 || len(iso639BibliographicCodes) != 20 {
			t.Fatalf("ISO 639-2/B code count = %d (map=%d), want 20", len(bibCodes), len(iso639BibliographicCodes))
		}
		langs := i18n.SupportedLanguages()
		if len(langs) != 13 {
			t.Fatalf("i18n.SupportedLanguages() count = %d, want 13", len(langs))
		}
		for _, code := range bibCodes {
			iso1, ok := iso639BibliographicCodes[code]
			if !ok {
				t.Fatalf("missing bibliographic code %q in iso639BibliographicCodes", code)
			}
			for _, lo := range langs {
				got := audioLanguageDisplayName(code, lo.Code)
				if got == "" {
					t.Fatalf("audioLanguageDisplayName(%q, %q) is empty", code, lo.Code)
				}
				if strings.Contains(strings.ToLower(got), "unknown language") {
					t.Fatalf("audioLanguageDisplayName(%q, %q) = %q, must never be Unknown language", code, lo.Code, got)
				}
				if got == strings.ToUpper(code) {
					t.Fatalf("audioLanguageDisplayName(%q, %q) = %q, fell back to raw code", code, lo.Code, got)
				}
				want := audioLanguageDisplayName(iso1, lo.Code)
				if got != want {
					t.Fatalf("audioLanguageDisplayName(%q, %q) = %q, want parity with %q (%q)", code, lo.Code, got, iso1, want)
				}
				// Case and region suffix variants must resolve identically.
				if gotReg := audioLanguageDisplayName(strings.ToUpper(code)+"-XX", lo.Code); gotReg != want {
					t.Fatalf("audioLanguageDisplayName(%q, %q) = %q, want %q", strings.ToUpper(code)+"-XX", lo.Code, gotReg, want)
				}
				label := formatAudioTrackLabel(player.BackendTrack{Language: code, Codec: "aac", Channels: 2}, 0, lo.Code)
				if !strings.Contains(label, got) {
					t.Fatalf("formatAudioTrackLabel(%q, %q) = %q, missing localized name %q", code, lo.Code, label, got)
				}
			}
		}
	})

	t.Run("ValidCompanionAudioOriginHeader_CE1_5_500Trials", func(t *testing.T) {
		mustReject := []string{
			"https://[fe80::1%25en%200]",
			"https://example.com%c3%a9",
			"https://example.com%20bad",
			"https://[fe80::1%25en%c3%a9]",
			"https://[fe80::1%25en0%5d]",
			"https://[fe80::1%25]",
			"https://example.com:/a",
			"https://example.com:",
			"https://example.com:0",
			"https://example.com:65536",
			"https://user:pass@example.com",
			"https://example.com/path",
			"https://example.com\r\nX-Test: 1",
		}
		for _, raw := range mustReject {
			if out, ok := validCompanionAudioOriginHeader(raw); ok {
				t.Fatalf("validCompanionAudioOriginHeader(%q) = (%q, true), want rejected", raw, out)
			}
		}
		mustAccept := [][2]string{
			{"HTTPS://EXAMPLE.COM", "https://example.com"},
			{"http://Example.COM:080", "http://example.com:80"},
			{"https://player.example.com.:8443", "https://player.example.com.:8443"},
			{"https://[FE80::1%25en0]:8443", "https://[fe80::1%25en0]:8443"},
			{"http://[::1]:8080", "http://[::1]:8080"},
		}
		for _, tc := range mustAccept {
			got, ok := validCompanionAudioOriginHeader(tc[0])
			if !ok || got != tc[1] {
				t.Fatalf("validCompanionAudioOriginHeader(%q) = (%q, %v), want (%q, true)", tc[0], got, ok, tc[1])
			}
		}

		rng := rand.New(rand.NewPCG(20261209, 15))
		schemes := []string{"http", "https", "HTTP", "HTTPS", "ftp", "ws", ""}
		userinfos := []string{"", "u:p@", "admin@"}
		hosts := []string{
			"example.com", "EXAMPLE.COM", "sub.Example.COM.", "127.0.0.1", "localhost",
			"example.com%20bad", "example.com%c3%a9", "ex%0d%0aample.com", "exämple.com",
			"[::1]", "[FE80::1]", "[fe80::1%25en0]", "[FE80::1%25eth0-1]",
			"[fe80::1%25en%200]", "[fe80::1%25en%c3%a9]", "[fe80::1%25en0%5d]", "[fe80::1%25en%250]",
			"bad host", "..example.com", "",
		}
		ports := []string{"", ":", ":80", ":443", ":080", ":8080", ":0", ":65535", ":65536", ":abc"}
		suffixes := []string{"", "/", "/live.m3u8", "?a=1", "#frag", "\r\n", " "}

		accepted := 0
		for range 500 {
			raw := fmt.Sprintf("%s://%s%s%s%s",
				schemes[rng.IntN(len(schemes))],
				userinfos[rng.IntN(len(userinfos))],
				hosts[rng.IntN(len(hosts))],
				ports[rng.IntN(len(ports))],
				suffixes[rng.IntN(len(suffixes))],
			)
			out, ok := validCompanionAudioOriginHeader(raw)
			if !ok {
				continue
			}
			accepted++
			if !strings.HasPrefix(out, "http://") && !strings.HasPrefix(out, "https://") {
				t.Fatalf("trial %q -> %q: invalid scheme", raw, out)
			}
			for i := 0; i < len(out); i++ {
				if out[i] < 0x21 || out[i] > 0x7e {
					t.Fatalf("trial %q -> %q: non-printable/space byte 0x%02x at %d", raw, out, out[i], i)
				}
			}
			_, auth, _ := strings.Cut(out, "://")
			if strings.ContainsAny(auth, "/?#\\@") {
				t.Fatalf("trial %q -> %q: unexpected delimiter in authority", raw, out)
			}
			if strings.HasPrefix(auth, "[") {
				end := strings.IndexByte(auth, ']')
				if end < 0 {
					t.Fatalf("trial %q -> %q: unclosed IPv6 literal", raw, out)
				}
				inner := auth[1:end]
				if zIdx := strings.IndexByte(inner, '%'); zIdx >= 0 {
					if !strings.HasPrefix(inner[zIdx:], "%25") {
						t.Fatalf("trial %q -> %q: IPv6 zone not encoded as %%25", raw, out)
					}
					addrPart, zonePart := inner[:zIdx], inner[zIdx+3:]
					if addrPart != strings.ToLower(addrPart) || zonePart == "" {
						t.Fatalf("trial %q -> %q: bad IPv6 addr/zone", raw, out)
					}
					for i := 0; i < len(zonePart); i++ {
						if !isRFC6874UnreservedByte(zonePart[i]) {
							t.Fatalf("trial %q -> %q: non-RFC6874 byte 0x%02x in zone", raw, out, zonePart[i])
						}
					}
				} else if inner != strings.ToLower(inner) {
					t.Fatalf("trial %q -> %q: IPv6 literal not lowercased", raw, out)
				}
			} else {
				if strings.Contains(auth, "%") {
					t.Fatalf("trial %q -> %q: non-IPv6 origin contains %%", raw, out)
				}
				if auth != strings.ToLower(auth) {
					t.Fatalf("trial %q -> %q: host not lowercased", raw, out)
				}
			}
			if parsed, err := url.Parse(out); err != nil || parsed.Host == "" {
				t.Fatalf("trial %q -> %q: url.Parse failed: %v", raw, out, err)
			}
			if out2, ok2 := validCompanionAudioOriginHeader(out); !ok2 || out2 != out {
				t.Fatalf("trial %q -> %q: not idempotent: (%q, %v)", raw, out, out2, ok2)
			}
		}
		if accepted == 0 {
			t.Fatal("expected some valid origins across 500 trials")
		}
	})

	t.Run("CanonicalSystemProxyCacheKey_CE2_3_500Trials", func(t *testing.T) {
		parityCases := [][2]string{
			{"http://example.com:/a", "http://example.com/a"},
			{"http://[::1]:/a", "http://[::1]/a"},
			{"https://EXAMPLE.COM:", "https://example.com"},
			{"http://MÜNCHEN.DE:8080/a", "http://m%C3%BCnchen.de:8080/a"},
			{"http://M%C3%9CNCHEN.DE:8080/a", "http://m%C3%BCnchen.de:8080/a"},
			{"http://host:80/a", "http://host:80/a"},
			{"http://host:080/a", "http://host:080/a"},
			{"https://host:443", "https://host:443"},
			{"https://host", "https://host"},
			{"https://host/", "https://host/"},
			{"HTTP://user:pw@HOST:80/live.m3u8?k=1#frag", "http://host:80/live.m3u8?k=1"},
		}
		for _, tc := range parityCases {
			if got := canonicalSystemProxyCacheKey(tc[0]); got != tc[1] {
				t.Fatalf("canonicalSystemProxyCacheKey(%q) = %q, want %q", tc[0], got, tc[1])
			}
		}

		rng := rand.New(rand.NewPCG(20261209, 23))
		schemes := []string{"http", "https", "HTTP", "HTTPS", "rtsp"}
		userinfos := []string{"", "u:p@", "tok@"}
		hosts := []string{
			"example.com", "EXAMPLE.COM", "host.", "MÜNCHEN.DE", "m%c3%bcnchen.de", "例え.jp",
			"[::1]", "[FE80::1%25en0]", "[fe80::1%2525en0]", "[fe80::1%25eth%5D0]",
			"[fe80::1%25en%200]", "bad host",
		}
		ports := []string{"", ":", ":80", ":443", ":080", ":0443", ":8080", ":0", ":70000"}
		paths := []string{"", "/", "/live.m3u8", "/a/b%20c/stream.ts"}
		queries := []string{"", "?", "?token=1&a=2"}
		frags := []string{"", "#top", "#t=10"}

		accepted := 0
		for range 500 {
			scheme := schemes[rng.IntN(len(schemes))]
			ui := userinfos[rng.IntN(len(userinfos))]
			host := hosts[rng.IntN(len(hosts))]
			port := ports[rng.IntN(len(ports))]
			pathPart := paths[rng.IntN(len(paths))]
			query := queries[rng.IntN(len(queries))]
			frag := frags[rng.IntN(len(frags))]

			raw := scheme + "://" + ui + host + port + pathPart + query + frag
			k := canonicalSystemProxyCacheKey(raw)
			if k == "" {
				continue
			}
			accepted++
			if !strings.HasPrefix(k, "http://") && !strings.HasPrefix(k, "https://") {
				t.Fatalf("trial %q -> %q: invalid scheme", raw, k)
			}
			if strings.Contains(k, "#") {
				t.Fatalf("trial %q -> %q: fragment leaked", raw, k)
			}
			_, rest, _ := strings.Cut(k, "://")
			auth := rest
			if cut := strings.IndexAny(rest, "/?"); cut >= 0 {
				auth = rest[:cut]
			}
			if strings.Contains(auth, "@") {
				t.Fatalf("trial %q -> %q: userinfo leaked in authority %q", raw, k, auth)
			}
			if strings.HasSuffix(auth, ":") {
				t.Fatalf("trial %q -> %q: bare trailing colon in authority %q", raw, k, auth)
			}
			for i := 0; i < len(auth); i++ {
				if auth[i] < 0x21 || auth[i] > 0x7e {
					t.Fatalf("trial %q -> %q: non-ASCII/control byte 0x%02x in authority %q", raw, k, auth[i], auth)
				}
			}
			if k2 := canonicalSystemProxyCacheKey(k); k2 != k {
				t.Fatalf("trial %q -> %q: not idempotent (got %q)", raw, k, k2)
			}
			// Stripping userinfo & fragment must yield the exact same key.
			stripped := scheme + "://" + host + port + pathPart + query
			if kStrip := canonicalSystemProxyCacheKey(stripped); kStrip != k {
				t.Fatalf("trial %q -> %q vs stripped %q -> %q", raw, k, stripped, kStrip)
			}
		}
		if accepted == 0 {
			t.Fatal("expected some valid cache keys across 500 trials")
		}
	})
}
