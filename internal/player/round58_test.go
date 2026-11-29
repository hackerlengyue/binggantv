package player

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"kankan/internal/model"
)

// Round58 tests: Infuse external playback (APTV Ch. 7.9), continuous catchup
// programme advancement (APTV Ch. 7.7), and bundled ffmpeg/ffprobe discovery
// for packaged builds.

// ---------------------------------------------------------------------------
// Infuse external player
// ---------------------------------------------------------------------------

func TestRound58ExternalInfuseDarwinLaunch(t *testing.T) {
	stream := "https://stream.example/live/ch1.m3u8?token=tok123"

	t.Run("system Applications bundle", func(t *testing.T) {
		env := setupExternalTestEnv(t, "darwin")
		env.statSet["/Applications/Infuse.app"] = true

		if err := LaunchExternalPlayer(ExternalInfuse, stream); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []recordedCommand{{
			name: "open",
			args: []string{"-a", "/Applications/Infuse.app", stream},
		}}
		if !reflect.DeepEqual(env.ran, want) {
			t.Fatalf("ran = %#v, want %#v", env.ran, want)
		}
	})

	t.Run("user Applications bundle", func(t *testing.T) {
		env := setupExternalTestEnv(t, "darwin")
		env.statSet["/Users/tester/Applications/Infuse.app"] = true

		if err := LaunchExternalPlayer(ExternalInfuse, stream); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []recordedCommand{{
			name: "open",
			args: []string{"-a", "/Users/tester/Applications/Infuse.app", stream},
		}}
		if !reflect.DeepEqual(env.ran, want) {
			t.Fatalf("ran = %#v, want %#v", env.ran, want)
		}
	})

	t.Run("x-callback-url fallback when open -a fails", func(t *testing.T) {
		env := setupExternalTestEnv(t, "darwin")
		env.runnerFn = func(name string, args ...string) error {
			if len(args) > 0 && args[0] == "-a" {
				return errors.New("Unable to find application")
			}
			return nil
		}

		remote := "  rtsps://alice:secret@stream.example:322/ch/tok98765  "
		if err := LaunchExternalPlayer(ExternalInfuse, remote); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		trimmed := strings.TrimSpace(remote)
		want := []recordedCommand{
			{name: "open", args: []string{"-a", "Infuse", trimmed}},
			{name: "open", args: []string{infusePlayURL(trimmed)}},
		}
		if !reflect.DeepEqual(env.ran, want) {
			t.Fatalf("ran = %#v, want %#v", env.ran, want)
		}
		if got := env.ran[1].args[0]; got != "infuse://x-callback-url/play?url="+url.QueryEscape(trimmed) {
			t.Fatalf("deep link = %q", got)
		}
	})

	t.Run("local file refuses deep-link fallback", func(t *testing.T) {
		env := setupExternalTestEnv(t, "darwin")
		env.runnerFn = func(string, ...string) error {
			return errors.New("Unable to find application")
		}

		err := LaunchExternalPlayer(ExternalInfuse, "/Users/tester/Movies/clip.mkv")
		if err == nil || !strings.Contains(err.Error(), "未安装 Infuse") {
			t.Fatalf("expected not-installed error, got: %v", err)
		}
		want := []recordedCommand{{
			name: "open",
			args: []string{"-a", "Infuse", "/Users/tester/Movies/clip.mkv"},
		}}
		if !reflect.DeepEqual(env.ran, want) {
			t.Fatalf("ran = %#v, want %#v", env.ran, want)
		}
	})

	t.Run("control bytes rejected before launch", func(t *testing.T) {
		env := setupExternalTestEnv(t, "darwin")
		env.statSet["/Applications/Infuse.app"] = true

		if err := LaunchExternalPlayer(ExternalInfuse, "https://stream.example/live.m3u8\r\n--inject"); err == nil {
			t.Fatal("expected control-byte rejection")
		}
		if len(env.ran) != 0 {
			t.Fatalf("launched despite control bytes: %#v", env.ran)
		}
	})

	t.Run("non-darwin binary on PATH", func(t *testing.T) {
		env := setupExternalTestEnv(t, "linux")
		env.lookMap["infuse"] = "/usr/local/bin/infuse"

		if err := LaunchExternalPlayer(ExternalInfuse, stream); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []recordedCommand{{name: "/usr/local/bin/infuse", args: []string{stream}}}
		if !reflect.DeepEqual(env.ran, want) {
			t.Fatalf("ran = %#v, want %#v", env.ran, want)
		}
	})

	t.Run("non-darwin without binary reports not installed", func(t *testing.T) {
		setupExternalTestEnv(t, "linux")

		err := LaunchExternalPlayer(ExternalInfuse, stream)
		if err == nil || !strings.Contains(err.Error(), "未安装 Infuse") {
			t.Fatalf("expected not-installed error, got: %v", err)
		}
	})
}

func TestRound58InfuseDeepLinkEncoding(t *testing.T) {
	stream := "https://alice:s3cr3t+/=&@stream.example/live/my ch.m3u8?token=a b&sig=x/y#frag"
	link := infusePlayURL(stream)

	const prefix = "infuse://x-callback-url/play?url="
	if !strings.HasPrefix(link, prefix) {
		t.Fatalf("link = %q, want prefix %q", link, prefix)
	}
	if raw := link[len(prefix):]; strings.ContainsAny(raw, " #&") {
		t.Fatalf("stream URL not query-escaped: %q", raw)
	}
	parsed, err := url.Parse(link)
	if err != nil {
		t.Fatalf("parse deep link: %v", err)
	}
	if parsed.Scheme != "infuse" || parsed.Host != "x-callback-url" || parsed.Path != "/play" {
		t.Fatalf("parsed link = %#v", parsed)
	}
	if got := parsed.Query().Get("url"); got != stream {
		t.Fatalf("decoded url = %q, want %q", got, stream)
	}
	if got := extractDeepLinkInnerURL(link); got != stream {
		t.Fatalf("extractDeepLinkInnerURL = %q, want %q", got, stream)
	}
}

func TestRound58InfuseSchemeSafety(t *testing.T) {
	stream := "https://alice:s3cr3t+/=&@stream.example/live/ch.m3u8?token=tok123&sig=a/b"
	link := infusePlayURL(stream)

	if !isDeepLinkURL(link) || !isRemoteTarget(link) {
		t.Fatalf("infuse deep link not classified as remote: %q", link)
	}
	target, isLocal, err := prepareExternalTarget(link, "darwin")
	if err != nil || isLocal || target != link {
		t.Fatalf("prepareExternalTarget(%q) = (%q, %v, %v)", link, target, isLocal, err)
	}

	msg := "open failed: " + link + " escaped=" + url.QueryEscape(link)
	scrubbed := scrubStreamSecrets(msg, link)
	for _, secret := range []string{"s3cr3t", "tok123", "stream.example", "x-callback-url"} {
		if strings.Contains(scrubbed, secret) {
			t.Fatalf("scrubbed text leaked %q: %q", secret, scrubbed)
		}
	}

	t.Run("javascript scheme is never turned into a deep link", func(t *testing.T) {
		env := setupExternalTestEnv(t, "darwin")
		env.runnerFn = func(string, ...string) error {
			return errors.New("Unable to find application")
		}

		err := LaunchExternalPlayer(ExternalInfuse, "javascript:alert(document.cookie)")
		if err == nil || !strings.Contains(err.Error(), "未安装 Infuse") {
			t.Fatalf("expected not-installed error, got: %v", err)
		}
		for _, cmd := range env.ran {
			for _, arg := range cmd.args {
				if strings.HasPrefix(strings.ToLower(arg), "infuse://") {
					t.Fatalf("unsafe scheme produced deep link: %#v", cmd)
				}
			}
		}
	})
}

// ---------------------------------------------------------------------------
// Continuous catchup (APTV Ch. 7.7)
// ---------------------------------------------------------------------------

func round58CatchupChannel() model.Channel {
	return model.Channel{
		model.KeyURL:           "http://tv.example/live/ch1.m3u8",
		model.KeyCatchup:       "append",
		model.KeyCatchupSource: "?playseek=${(b)yyyyMMddHHmmss}-${(e)yyyyMMddHHmmss}",
	}
}

func round58CatchupURL(start, end time.Time) string {
	return "http://tv.example/live/ch1.m3u8?playseek=" +
		start.Format("20060102150405") + "-" + end.Format("20060102150405")
}

func TestRound58AdvanceToNextProgramSequential(t *testing.T) {
	ch := round58CatchupChannel()
	base := time.Date(2026, 5, 10, 20, 0, 0, 0, time.UTC)
	p1 := LookBackProgram{Title: "新闻", Start: base, End: base.Add(time.Hour)}
	p2 := LookBackProgram{Title: "电视剧", Start: base.Add(time.Hour), End: base.Add(2 * time.Hour)}
	p3 := LookBackProgram{Title: "体育", Start: base.Add(2 * time.Hour), End: base.Add(3 * time.Hour)}
	now := base.Add(4 * time.Hour) // every programme is over

	sess := &LookBackSession{
		ChannelKey:          "cctv1",
		ProgramTitle:        p1.Title,
		ProgramStart:        p1.Start,
		ProgramEnd:          p1.End,
		CatchupURL:          round58CatchupURL(p1.Start, p1.End),
		IsShift:             true,
		FollowsLiveTimeline: false,
		FollowingPrograms:   []LookBackProgram{p2, p3},
		PlaybackBaseline:    42,
	}

	next, live, ok := sess.AdvanceToNextProgram(ch, "", "", false, now)
	if !ok || live || next == nil {
		t.Fatalf("first advance = (%v, %v, %v), want a next catchup session", next, live, ok)
	}
	if next.ProgramTitle != p2.Title || !next.ProgramStart.Equal(p2.Start) || !next.ProgramEnd.Equal(p2.End) {
		t.Fatalf("next programme = %q [%v, %v], want %q", next.ProgramTitle, next.ProgramStart, next.ProgramEnd, p2.Title)
	}
	if next.CatchupURL != round58CatchupURL(p2.Start, p2.End) {
		t.Fatalf("catchup URL = %q", next.CatchupURL)
	}
	if next.ChannelKey != "cctv1" || !next.IsShift {
		t.Fatalf("session identity lost: channel=%q isShift=%v", next.ChannelKey, next.IsShift)
	}
	if next.FollowsLiveTimeline {
		t.Fatal("a fully past programme must not follow the live timeline")
	}
	if next.PlaybackBaseline != 0 {
		t.Fatalf("new programme baseline = %v, want 0", next.PlaybackBaseline)
	}
	if !reflect.DeepEqual(sess.FollowingPrograms, []LookBackProgram{p3}) {
		t.Fatalf("remaining programmes = %#v, want [p3]", sess.FollowingPrograms)
	}
	if !reflect.DeepEqual(next.FollowingPrograms, []LookBackProgram{p3}) {
		t.Fatalf("next remaining programmes = %#v, want [p3]", next.FollowingPrograms)
	}

	next2, live2, ok2 := next.AdvanceToNextProgram(ch, "", "", false, now)
	if !ok2 || live2 || next2 == nil {
		t.Fatalf("second advance = (%v, %v, %v), want a next catchup session", next2, live2, ok2)
	}
	if next2.ProgramTitle != p3.Title || next2.CatchupURL != round58CatchupURL(p3.Start, p3.End) {
		t.Fatalf("second programme = %q url=%q", next2.ProgramTitle, next2.CatchupURL)
	}
	if len(next2.FollowingPrograms) != 0 {
		t.Fatalf("leftover programmes = %#v, want none", next2.FollowingPrograms)
	}

	next3, live3, ok3 := next2.AdvanceToNextProgram(ch, "", "", false, now)
	if ok3 || live3 || next3 != nil {
		t.Fatalf("third advance = (%v, %v, %v), want no transition", next3, live3, ok3)
	}
}

func TestRound58AdvanceToNextProgramLiveHandover(t *testing.T) {
	ch := round58CatchupChannel()
	base := time.Date(2026, 5, 10, 20, 0, 0, 0, time.UTC)
	p1 := LookBackProgram{Title: "新闻", Start: base, End: base.Add(time.Hour)}
	p2 := LookBackProgram{Title: "电视剧", Start: p1.End, End: p1.End.Add(time.Hour)}

	newSession := func(follow bool, following ...LookBackProgram) *LookBackSession {
		return &LookBackSession{
			ChannelKey:          "cctv1",
			ProgramTitle:        p1.Title,
			ProgramStart:        p1.Start,
			ProgramEnd:          p1.End,
			CatchupURL:          round58CatchupURL(p1.Start, p1.End),
			FollowsLiveTimeline: follow,
			FollowingPrograms:   following,
		}
	}

	t.Run("past ProgramEnd switches to live", func(t *testing.T) {
		sess := newSession(true, p2)
		next, live, ok := sess.AdvanceToNextProgram(ch, "", "", false, p1.End)
		if next != nil || !live || !ok {
			t.Fatalf("advance = (%v, %v, %v), want live handover", next, live, ok)
		}
		if !reflect.DeepEqual(sess.FollowingPrograms, []LookBackProgram{p2}) {
			t.Fatalf("live handover consumed programmes: %#v", sess.FollowingPrograms)
		}
	})

	t.Run("near end within window and no future catchup switches to live", func(t *testing.T) {
		sess := newSession(true)
		now := p1.End.Add(-10 * time.Second)
		if !sess.ShouldTransitionToLive(now, true) {
			t.Fatal("ShouldTransitionToLive(nearEnd) = false, want true")
		}
		if sess.ShouldTransitionToLive(now, false) {
			t.Fatal("ShouldTransitionToLive without nearEnd = true, want false")
		}
		next, live, ok := sess.AdvanceToNextProgram(ch, "", "", false, now)
		if next != nil || !live || !ok {
			t.Fatalf("advance = (%v, %v, %v), want live handover", next, live, ok)
		}
	})

	t.Run("near end outside window stays in catchup", func(t *testing.T) {
		sess := newSession(true)
		now := p1.End.Add(-30 * time.Second)
		if sess.ShouldTransitionToLive(now, true) {
			t.Fatal("ShouldTransitionToLive 30s before the end = true, want false")
		}
		if next, live, ok := sess.AdvanceToNextProgram(ch, "", "", false, now); next != nil || live || ok {
			t.Fatalf("advance = (%v, %v, %v), want no transition", next, live, ok)
		}
	})

	t.Run("near end with an upcoming programme keeps catchup", func(t *testing.T) {
		sess := newSession(true, p2)
		now := p1.End.Add(-10 * time.Second)
		if sess.ShouldTransitionToLive(now, true) {
			t.Fatal("transitioned to live while a following programme is still ahead")
		}
		if next, live, ok := sess.AdvanceToNextProgram(ch, "", "", false, now); next != nil || live || ok {
			t.Fatalf("advance = (%v, %v, %v), want no transition", next, live, ok)
		}
	})

	t.Run("sessions not following the live timeline never hand over", func(t *testing.T) {
		sess := newSession(false)
		now := p1.End.Add(time.Hour)
		if sess.ShouldTransitionToLive(now, true) || sess.ShouldTransitionToLive(now, false) {
			t.Fatal("catchup-only session transitioned to live")
		}
	})

	t.Run("open-ended programme hands over only on near end", func(t *testing.T) {
		sess := &LookBackSession{ProgramStart: p1.Start, FollowsLiveTimeline: true}
		now := base.Add(90 * time.Minute)
		if sess.ShouldTransitionToLive(now, false) {
			t.Fatal("open-ended session handed over without a near-end signal")
		}
		if !sess.ShouldTransitionToLive(now, true) {
			t.Fatal("open-ended session did not hand over on near end")
		}
	})
}

func TestRound58NextFollowingProgram(t *testing.T) {
	base := time.Date(2026, 5, 10, 20, 0, 0, 0, time.UTC)
	dup := LookBackProgram{Title: "当前节目", Start: base, End: base.Add(time.Hour)}
	future := LookBackProgram{Title: "稍后", Start: base.Add(2 * time.Hour), End: base.Add(3 * time.Hour)}
	started := LookBackProgram{Title: "已开始", Start: base.Add(time.Hour), End: base.Add(2 * time.Hour)}

	sess := &LookBackSession{
		ProgramStart:      base,
		ProgramEnd:        base.Add(time.Hour),
		FollowingPrograms: []LookBackProgram{dup, future, started},
	}
	now := base.Add(90 * time.Minute)

	got, ok := sess.NextFollowingProgram(now)
	if !ok || !sameLookBackProgram(got, started) {
		t.Fatalf("NextFollowingProgram = (%#v, %v), want %#v", got, ok, started)
	}
	if !reflect.DeepEqual(sess.FollowingPrograms, []LookBackProgram{dup, future, started}) {
		t.Fatalf("NextFollowingProgram mutated the list: %#v", sess.FollowingPrograms)
	}
	if _, ok := sess.NextFollowingProgram(base.Add(-time.Hour)); ok {
		t.Fatal("NextFollowingProgram returned a programme that has not begun")
	}
	var nilSess *LookBackSession
	if _, ok := nilSess.NextFollowingProgram(now); ok {
		t.Fatal("nil session reported a next programme")
	}
}

func TestRound58AdvanceToNextProgramGuards(t *testing.T) {
	ch := round58CatchupChannel()
	base := time.Date(2026, 5, 10, 20, 0, 0, 0, time.UTC)
	now := base.Add(90 * time.Minute)

	t.Run("nil session is a no-op", func(t *testing.T) {
		var sess *LookBackSession
		next, live, ok := sess.AdvanceToNextProgram(ch, "", "", false, now)
		if next != nil || live || ok {
			t.Fatalf("nil session advance = (%v, %v, %v)", next, live, ok)
		}
		if sess.ShouldTransitionToLive(now, true) {
			t.Fatal("nil session should not transition to live")
		}
	})

	t.Run("ongoing programme without live follow is not joined", func(t *testing.T) {
		ongoing := LookBackProgram{Title: "进行中", Start: base.Add(time.Hour), End: base.Add(2 * time.Hour)}
		sess := &LookBackSession{
			ProgramStart:        base,
			ProgramEnd:          base.Add(30 * time.Minute),
			FollowsLiveTimeline: false,
			FollowingPrograms:   []LookBackProgram{ongoing},
		}
		next, live, ok := sess.AdvanceToNextProgram(ch, "", "", false, now)
		if next != nil || live || ok {
			t.Fatalf("advance = (%v, %v, %v), want no transition", next, live, ok)
		}
		if !reflect.DeepEqual(sess.FollowingPrograms, []LookBackProgram{ongoing}) {
			t.Fatalf("guard consumed the programme: %#v", sess.FollowingPrograms)
		}
	})

	t.Run("unsupported catchup leaves the session untouched", func(t *testing.T) {
		past := LookBackProgram{Title: "上一档", Start: base.Add(-time.Hour), End: base}
		sess := &LookBackSession{
			ProgramStart:        base,
			ProgramEnd:          now,
			FollowsLiveTimeline: false,
			FollowingPrograms:   []LookBackProgram{past},
		}
		plain := model.Channel{model.KeyURL: "http://tv.example/live/ch1.m3u8"}
		next, live, ok := sess.AdvanceToNextProgram(plain, "", "", false, now)
		if next != nil || live || ok {
			t.Fatalf("advance = (%v, %v, %v), want no transition", next, live, ok)
		}
		if !reflect.DeepEqual(sess.FollowingPrograms, []LookBackProgram{past}) {
			t.Fatalf("failed build consumed the programme: %#v", sess.FollowingPrograms)
		}
	})
}

// ---------------------------------------------------------------------------
// Bundled ffmpeg / ffprobe discovery
// ---------------------------------------------------------------------------

func round58WriteFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// round58ExeFixture points bundled discovery at a fake executable inside
// t.TempDir() and restores the overrides when the subtest ends.
func round58ExeFixture(t *testing.T) (exeDir string) {
	t.Helper()
	origGOOS := bundledBinaryGOOS
	origExe := bundledExecutablePathFn
	t.Cleanup(func() {
		bundledBinaryGOOS = origGOOS
		bundledExecutablePathFn = origExe
	})

	exeDir = filepath.Join(t.TempDir(), "Kankan.app", "Contents", "MacOS")
	exe := filepath.Join(exeDir, "kankan")
	round58WriteFile(t, exe)
	bundledExecutablePathFn = func() (string, error) { return exe, nil }
	return exeDir
}

func TestRound58FindBundledBinary(t *testing.T) {
	t.Run("bin subdirectory wins over the executable directory", func(t *testing.T) {
		exeDir := round58ExeFixture(t)
		bundledBinaryGOOS = "darwin"
		want := filepath.Join(exeDir, "bin", "ffmpeg")
		round58WriteFile(t, want)
		round58WriteFile(t, filepath.Join(exeDir, "ffmpeg"))

		if got := FindBundledBinary("ffmpeg"); got != want {
			t.Fatalf("FindBundledBinary = %q, want %q", got, want)
		}
	})

	t.Run("executable directory", func(t *testing.T) {
		exeDir := round58ExeFixture(t)
		bundledBinaryGOOS = "linux"
		want := filepath.Join(exeDir, "ffprobe")
		round58WriteFile(t, want)

		if got := FindBundledBinary("ffprobe"); got != want {
			t.Fatalf("FindBundledBinary = %q, want %q", got, want)
		}
	})

	t.Run("macOS Resources bin", func(t *testing.T) {
		exeDir := round58ExeFixture(t)
		bundledBinaryGOOS = "darwin"
		want := filepath.Join(exeDir, "..", "Resources", "bin", "ffmpeg")
		round58WriteFile(t, want)

		if got := FindBundledBinary("ffmpeg"); got != filepath.Clean(want) {
			t.Fatalf("FindBundledBinary = %q, want %q", got, filepath.Clean(want))
		}
	})

	t.Run("macOS Resources", func(t *testing.T) {
		exeDir := round58ExeFixture(t)
		bundledBinaryGOOS = "darwin"
		want := filepath.Join(exeDir, "..", "Resources", "ffprobe")
		round58WriteFile(t, want)

		if got := FindBundledBinary("ffprobe"); got != filepath.Clean(want) {
			t.Fatalf("FindBundledBinary = %q, want %q", got, filepath.Clean(want))
		}
	})

	t.Run("non-darwin ignores app bundle Resources", func(t *testing.T) {
		exeDir := round58ExeFixture(t)
		bundledBinaryGOOS = "linux"
		round58WriteFile(t, filepath.Join(exeDir, "..", "Resources", "bin", "ffmpeg"))

		if got := FindBundledBinary("ffmpeg"); got != "" {
			t.Fatalf("FindBundledBinary = %q, want no match", got)
		}
	})

	t.Run("windows adds the exe suffix", func(t *testing.T) {
		exeDir := round58ExeFixture(t)
		bundledBinaryGOOS = "windows"
		want := filepath.Join(exeDir, "bin", "ffmpeg.exe")
		round58WriteFile(t, want)

		if got := FindBundledBinary("ffmpeg"); got != want {
			t.Fatalf("FindBundledBinary = %q, want %q", got, want)
		}
	})

	t.Run("directories are not binaries", func(t *testing.T) {
		exeDir := round58ExeFixture(t)
		bundledBinaryGOOS = "linux"
		if err := os.MkdirAll(filepath.Join(exeDir, "ffmpeg"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := FindBundledBinary("ffmpeg"); got != "" {
			t.Fatalf("FindBundledBinary = %q, want no match", got)
		}
	})

	t.Run("path traversal and separators are rejected", func(t *testing.T) {
		round58ExeFixture(t)
		bundledBinaryGOOS = "linux"
		for _, name := range []string{"", ".", "..", "../ffmpeg", "bin/ffmpeg", `bin\ffmpeg`, "/usr/bin/ffmpeg"} {
			if got := FindBundledBinary(name); got != "" {
				t.Fatalf("FindBundledBinary(%q) = %q, want no match", name, got)
			}
		}
	})

	t.Run("executable lookup failure returns no match", func(t *testing.T) {
		origGOOS := bundledBinaryGOOS
		origExe := bundledExecutablePathFn
		t.Cleanup(func() {
			bundledBinaryGOOS = origGOOS
			bundledExecutablePathFn = origExe
		})
		bundledBinaryGOOS = "darwin"
		bundledExecutablePathFn = func() (string, error) { return "", errors.New("no executable") }

		if got := FindBundledBinary("ffmpeg"); got != "" {
			t.Fatalf("FindBundledBinary = %q, want no match", got)
		}
	})
}

func TestRound58BundledBinariesBeforePath(t *testing.T) {
	exeDir := round58ExeFixture(t)
	bundledBinaryGOOS = "darwin"
	ffmpeg := filepath.Join(exeDir, "bin", "ffmpeg")
	ffprobe := filepath.Join(exeDir, "..", "Resources", "bin", "ffprobe")
	round58WriteFile(t, ffmpeg)
	round58WriteFile(t, ffprobe)

	if got := FindFFmpeg(""); got != ffmpeg {
		t.Fatalf("FindFFmpeg = %q, want bundled %q", got, ffmpeg)
	}
	if got := FindFFprobe(""); got != filepath.Clean(ffprobe) {
		t.Fatalf("FindFFprobe = %q, want bundled %q", got, filepath.Clean(ffprobe))
	}

	override := filepath.Join(t.TempDir(), "custom-ffmpeg")
	overrideProbe := filepath.Join(t.TempDir(), "custom-ffprobe")
	round58WriteFile(t, override)
	round58WriteFile(t, overrideProbe)
	if got := FindFFmpeg(override); got != override {
		t.Fatalf("FindFFmpeg(override) = %q, want %q", got, override)
	}
	if got := FindFFprobe(overrideProbe); got != overrideProbe {
		t.Fatalf("FindFFprobe(override) = %q, want %q", got, overrideProbe)
	}

	if got := FindFFmpeg(filepath.Join(t.TempDir(), "missing-ffmpeg")); got != ffmpeg {
		t.Fatalf("FindFFmpeg(stale override) = %q, want bundled %q", got, ffmpeg)
	}
}
