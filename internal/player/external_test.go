package player

import (
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestURLPrefixMatchesLowercasedPrefix(t *testing.T) {
	for _, target := range []string{"https://example.com/Live", "HTTPS://example.com/Live", "İİNA://open", "vlc://Open", "httpſ://example.com", "file://clip.mp4"} {
		for _, prefixes := range [][]string{remoteStreamPrefixes, externalDeepLinkPrefixes} {
			for _, prefix := range prefixes {
				want := strings.HasPrefix(strings.ToLower(target), prefix)
				if got := hasURLPrefix(target, prefix); got != want {
					t.Errorf("hasURLPrefix(%q, %q) = %v, want %v", target, prefix, got, want)
				}
			}
		}
	}
}

func TestWindowsExternalPlayerDiscovery(t *testing.T) {
	const target = "https://example.test/live"
	tests := []struct {
		name            string
		kind            ExternalPlayerKind
		look            map[string]string
		registry        []string
		env             map[string]string
		files           []string
		want            string
		useEndOfOptions bool
	}{
		{
			name:     "VLC registry after script shim",
			kind:     ExternalVLC,
			look:     map[string]string{"vlc.exe": `D:\shims\vlc.cmd`},
			registry: []string{`D:\tools\vlc.exe`},
			files:    []string{`D:\tools\vlc.exe`},
			want:     `D:\tools\vlc.exe`,
		},
		{
			name:  "PotPlayer 64-bit installed alongside 32-bit on PATH",
			kind:  ExternalPotPlayer,
			look:  map[string]string{"PotPlayerMini.exe": `E:\PotPlayer\PotPlayerMini.exe`},
			env:   map[string]string{"ProgramFiles": `D:\Program Files`},
			files: []string{`D:\Program Files\DAUM\PotPlayer\PotPlayerMini64.exe`},
			want:  `D:\Program Files\DAUM\PotPlayer\PotPlayerMini64.exe`,
		},
		{
			name:     "mpv.net App Paths after relative and extensionless matches",
			kind:     ExternalMPV,
			look:     map[string]string{"mpv.exe": `.\mpv.exe`, "mpvnet.exe": `D:\tools\mpvnet`},
			registry: []string{`C:mpv.exe`, `D:\tools\mpvnet.exe`},
			files:    []string{`C:mpv.exe`, `D:\tools\mpvnet.exe`},
			want:     `D:\tools\mpvnet.exe`,
		},
		{
			name:            "mpv-git Scoop installation",
			kind:            ExternalMPV,
			env:             map[string]string{"USERPROFILE": `C:\Users\Alice`},
			files:           []string{`C:\Users\Alice\scoop\apps\mpv-git\current\mpv.exe`},
			want:            `C:\Users\Alice\scoop\apps\mpv-git\current\mpv.exe`,
			useEndOfOptions: true,
		},
		{
			name:            "mpv Winget installation",
			kind:            ExternalMPV,
			env:             map[string]string{"LOCALAPPDATA": `C:\Users\Alice\AppData\Local`},
			files:           []string{`C:\Users\Alice\AppData\Local\Microsoft\WinGet\Links\mpv.exe`},
			want:            `C:\Users\Alice\AppData\Local\Microsoft\WinGet\Links\mpv.exe`,
			useEndOfOptions: true,
		},
		{
			name:     "relative paths and commands rejected",
			kind:     ExternalVLC,
			look:     map[string]string{"vlc.exe": `tools\vlc.exe`},
			registry: []string{`C:\tools\vlc.bat`, `\vlc.exe`, `C:vlc.exe`},
			files:    []string{`C:\tools\vlc.bat`, `\vlc.exe`, `C:vlc.exe`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := setupExternalTestEnv(t, "windows")
			env.lookMap = tt.look
			env.envMap = tt.env
			for _, path := range tt.files {
				env.statSet[path] = true
			}
			r56Swap(t, &externalWindowsRegistryPaths, func(kind ExternalPlayerKind) []string {
				if kind != tt.kind {
					t.Fatalf("registry lookup for %q, want %q", kind, tt.kind)
				}
				return tt.registry
			})
			err := LaunchExternalPlayer(tt.kind, target)
			if tt.want == "" {
				if err == nil || len(env.ran) != 0 {
					t.Fatalf("expected missing player, launch error = %v, commands = %v", err, env.ran)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			args := []string{target}
			if tt.useEndOfOptions {
				args = []string{"--", target}
			}
			want := []recordedCommand{{name: tt.want, args: args}}
			if !reflect.DeepEqual(env.ran, want) {
				t.Fatalf("commands = %v, want %v", env.ran, want)
			}
		})
	}
}

func TestExternalMPVUnix(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			env := setupExternalTestEnv(t, goos)
			env.lookMap["mpv"] = "/usr/local/bin/mpv"
			if err := LaunchExternalPlayer(ExternalMPV, "file:///video.mp4"); err != nil {
				t.Fatal(err)
			}
			want := []recordedCommand{{name: "/usr/local/bin/mpv", args: []string{"--", "/video.mp4"}}}
			if !reflect.DeepEqual(env.ran, want) {
				t.Fatalf("commands = %v, want %v", env.ran, want)
			}
		})
	}
}

func TestWindowsExternalPlayerDecodesLegacyDriveFileURL(t *testing.T) {
	env := setupExternalTestEnv(t, "windows")
	env.lookMap["mpv.exe"] = `C:\Apps\mpv.exe`
	if err := LaunchExternalPlayer(ExternalMPV, "file://C%3A/My%20Videos/clip.mp4"); err != nil {
		t.Fatal(err)
	}
	if len(env.ran) != 1 || !slices.Equal(env.ran[0].args, []string{"--", `C:\My Videos\clip.mp4`}) {
		t.Fatalf("Windows mpv command = %+v", env.ran)
	}
}

// TestSleepHolderTimeoutSignalsBeforeReap pins Wave-7 R2-C5: on a grace
// timeout the kill hook runs while the reaper is still blocked, and the
// barrier hook runs exactly once immediately before the reap.
func TestSleepHolderTimeoutSignalsBeforeReap(t *testing.T) {
	killReturned := make(chan struct{})
	var killed atomic.Int32
	var barrier atomic.Int32
	r56Swap(t, &waitSleepHolderProcess, func(_ *exec.Cmd, beforeReap func()) error {
		// The reaper cannot proceed until the timeout kill has run, so a
		// grace-timeout kill always happens before the barrier is published.
		<-killReturned
		if beforeReap != nil {
			beforeReap()
		}
		return nil
	})
	h := newGracefulProcessSleepHolder(exec.Command("sleep", "60"), nil, nil, time.Nanosecond, func() {
		killed.Add(1)
		close(killReturned)
	}, func() { barrier.Add(1) })
	h.stop()
	if killed.Load() != 1 || barrier.Load() != 1 {
		t.Fatalf("kills = %d, barrier = %d; want one of each", killed.Load(), barrier.Load())
	}
}

// TestSleepGroupGuardRefusesSignalAfterReapBarrier pins the serialization
// primitive used by the Linux holder: once the pre-reap barrier is published,
// no signal may target the process-group ID.
func TestSleepGroupGuardRefusesSignalAfterReapBarrier(t *testing.T) {
	var guard sleepGroupGuard
	guard.pgid = 424242
	signals := 0
	signal := func(pgid int) error {
		if pgid != guard.pgid {
			t.Fatalf("signal target = %d, want %d", pgid, guard.pgid)
		}
		signals++
		return nil
	}
	if err, armed := guard.beginKill(signal); err != nil || !armed || signals != 1 {
		t.Fatalf("pre-barrier kill = %v, armed %t, signals %d", err, armed, signals)
	}
	guard.markReaping()
	if err, armed := guard.beginKill(signal); err != nil || armed || signals != 1 {
		t.Fatalf("post-barrier kill = %v, armed %t, signals %d; want refused", err, armed, signals)
	}
}

// TestLaunchExternalPlayerRejectsForeignDeepLinkKind pins Wave-7 R2-C7: a
// deep link addressed to another player is rejected on every platform before
// any binary is launched, while the owning player still receives it.
func TestLaunchExternalPlayerRejectsForeignDeepLinkKind(t *testing.T) {
	iinaLink := "iina://weblink?url=https%3A%2F%2Forigin.example%2Flive"
	vlcLink := "vlc://https%3A%2F%2Forigin.example%2Flive"
	infuseLink := "infuse://x-callback-url/play?url=https%3A%2F%2Forigin.example%2Flive"
	for _, tc := range []struct {
		name    string
		goos    string
		kind    ExternalPlayerKind
		target  string
		look    map[string]string
		stat    []string
		wantErr bool
	}{
		{"windows VLC rejects IINA link", "windows", ExternalVLC, iinaLink, map[string]string{"vlc.exe": `C:\Tools\vlc.exe`}, nil, true},
		{"windows Infuse rejects VLC link", "windows", ExternalInfuse, vlcLink, map[string]string{"infuse.exe": `C:\Tools\infuse.exe`}, nil, true},
		{"windows VLC accepts its own link", "windows", ExternalVLC, vlcLink, map[string]string{"vlc.exe": `C:\Tools\vlc.exe`}, nil, false},
		{"linux mpv rejects IINA link", "linux", ExternalMPV, iinaLink, map[string]string{"mpv": "/usr/bin/mpv"}, nil, true},
		{"linux IINA accepts its own link", "linux", ExternalIINA, iinaLink, map[string]string{"iina": "/usr/bin/iina"}, nil, false},
		{"darwin mpv rejects Infuse link", "darwin", ExternalMPV, infuseLink, map[string]string{"mpv": "/opt/homebrew/bin/mpv"}, nil, true},
		{"darwin IINA accepts its own link", "darwin", ExternalIINA, iinaLink, nil, []string{"/Applications/IINA.app"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := setupExternalTestEnv(t, tc.goos)
			for name, path := range tc.look {
				env.lookMap[name] = path
			}
			for _, path := range tc.stat {
				env.statSet[path] = true
			}
			err := LaunchExternalPlayer(tc.kind, tc.target)
			if tc.wantErr {
				if err == nil || len(env.ran) != 0 {
					t.Fatalf("foreign deep link launched %v (err %v)", env.ran, err)
				}
				if !strings.Contains(err.Error(), "深链协议") {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err != nil || len(env.ran) != 1 || !slices.Contains(env.ran[0].args, tc.target) {
				t.Fatalf("own deep link = %v, err %v", env.ran, err)
			}
		})
	}
}

// TestSleepHolderOwnedWaitOwnsReapBarrier pins Wave-7 R2-C5: a holder built
// with a platform wait function never reaches for the global default, and the
// reap barrier is published by that wait — not by the holder before the helper
// exited. A wait that only reports exit after the timeout kill still lets
// stop() finish instead of deadlocking on an already-published barrier.
func TestSleepHolderOwnedWaitOwnsReapBarrier(t *testing.T) {
	r56Swap(t, &waitSleepHolderProcess, func(*exec.Cmd, func()) error {
		t.Error("owned-group holder used the global wait function")
		return nil
	})
	killed := make(chan struct{})
	var barrier atomic.Int32
	wait := func(beforeReap func()) error {
		<-killed
		if beforeReap != nil {
			beforeReap()
		}
		return nil
	}
	h := newGracefulProcessSleepHolderWithWait(exec.Command("sleep", "60"), wait, nil, nil, time.Nanosecond, func() {
		close(killed)
	}, func() { barrier.Add(1) })
	h.stop()
	if barrier.Load() != 1 {
		t.Fatalf("reap barrier ran %d times, want once", barrier.Load())
	}
}

func TestExternalPlayerSupportsCustomHeaders(t *testing.T) {
	for _, kind := range []ExternalPlayerKind{
		ExternalIINA,
		ExternalVLC,
		ExternalInfuse,
		ExternalPotPlayer,
		ExternalMPV,
	} {
		if ExternalPlayerSupportsCustomHeaders(kind) {
			t.Errorf("ExternalPlayerSupportsCustomHeaders(%q) = true, want false", kind)
		}
	}
}
