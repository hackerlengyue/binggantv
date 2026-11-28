package player

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A re-exec of this test binary as "--r56-helper <file>" stands in for a
// helper process: it writes its pid and exits by itself a moment later.
func init() {
	if len(os.Args) == 3 && os.Args[1] == "--r56-helper" {
		_ = os.WriteFile(os.Args[2], []byte(strconv.Itoa(os.Getpid())), 0o600)
		time.Sleep(1500 * time.Millisecond)
		os.Exit(0)
	}
}

func r56Swap[T any](t *testing.T, dst *T, val T) {
	t.Helper()
	old := *dst
	*dst = val
	t.Cleanup(func() { *dst = old })
}

func r56SelfPath(t *testing.T) string {
	t.Helper()
	p, err := os.Executable()
	if err != nil {
		t.Skipf("no executable path: %v", err)
	}
	return p
}

// r56ProcPresent reports whether pid is still in the process table, alive or
// as an unreaped zombie.
func r56ProcPresent(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return p.Signal(syscall.Signal(0)) == nil
}

func r56WaitReaped(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for r56ProcPresent(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("child %d was never reaped", pid)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type r56Entry struct{ dir bool }

func (e r56Entry) Name() string       { return "x" }
func (e r56Entry) Size() int64        { return 0 }
func (e r56Entry) Mode() fs.FileMode  { return fs.ModeDir | 0o755 }
func (e r56Entry) ModTime() time.Time { return time.Time{} }
func (e r56Entry) IsDir() bool        { return e.dir }
func (e r56Entry) Sys() any           { return nil }

func TestRound56ExtCookieSleepExternalTargetRejectsControlBytes(t *testing.T) {
	bad := []string{
		"http://ex.com/a\rb", "http://ex.com/a\nb", "http://ex.com/a\x00b", "http://ex.com/a\tb",
		"http://ex.com/a\x7f", "http://ex.com/a\x1fb", "RTSP://ex.com/a\x00",
		"/tmp/a\nb", "C:\\v\\a\x00b", "/tmp/a\x1fb",
		"file:///tmp/a%0Ab", "file:///tmp/a%00b", "file://host/p%09q",
	}
	for _, goos := range []string{"darwin", "linux", "windows"} {
		for _, raw := range bad {
			target, _, err := prepareExternalTarget(raw, goos)
			if err == nil {
				t.Errorf("%s %q: accepted as %q", goos, raw, target)
				continue
			}
			// The URL may carry credentials, so the reason must not echo it.
			if strings.Contains(err.Error(), "ex.com") {
				t.Errorf("%s %q: error echoes the address: %v", goos, raw, err)
			}
		}
	}
}

func TestRound56ExtCookieSleepExternalTargetDefusesLeadingDash(t *testing.T) {
	for _, goos := range []string{"darwin", "linux", "windows"} {
		for _, raw := range []string{"-v", "--extraintf=http", "--config", "-", "-symlink/../clip.mp4"} {
			target, isLocal, err := prepareExternalTarget(raw, goos)
			if err != nil || !isLocal {
				t.Fatalf("%s %q: local=%v err=%v", goos, raw, isLocal, err)
			}
			want := "./" + raw
			if goos == "windows" {
				want = `.\` + raw
			}
			if target != want {
				t.Errorf("%s %q: got %q, want %q", goos, raw, target, want)
			}
		}
	}
	// file:// URLs always resolve to an absolute or UNC path, never to a dash.
	for _, goos := range []string{"darwin", "linux", "windows"} {
		target, _, err := prepareExternalTarget("file:///-v", goos)
		if err != nil || strings.HasPrefix(target, "-") {
			t.Errorf("%s file:///-v: got %q err=%v", goos, target, err)
		}
	}
}

func TestRound56ExtCookieSleepExternalTargetKeepsValidShapes(t *testing.T) {
	cases := []struct {
		goos, in, want string
		local          bool
	}{
		{"darwin", "  https://EX.com/a?b=c  ", "https://EX.com/a?b=c", false},
		{"darwin", "/tmp/movie  .mp4", "/tmp/movie  .mp4", true},
		{"darwin", "file:///tmp/a%20b.mp4", "/tmp/a b.mp4", true},
		{"windows", "file:///C:/v/a%20b.mp4", `C:\v\a b.mp4`, true},
		{"windows", "file://host/v/a.mp4", `\\host\v\a.mp4`, true},
		{"linux", "file://host/v/a.mp4", "//host/v/a.mp4", true},
		{"linux", "relative.mp4", "relative.mp4", true},
		{"linux", "/tmp/-dash.mp4", "/tmp/-dash.mp4", true},
	}
	for _, c := range cases {
		target, isLocal, err := prepareExternalTarget(c.in, c.goos)
		if err != nil || target != c.want || isLocal != c.local {
			t.Errorf("%s %q: got (%q, %v, %v), want (%q, %v)", c.goos, c.in, target, isLocal, err, c.want, c.local)
		}
	}
	for _, goos := range []string{"darwin", "linux", "windows"} {
		if _, _, err := prepareExternalTarget("   ", goos); err == nil {
			t.Errorf("%s: blank address accepted", goos)
		}
	}
}

// Every launch path ends its command line with the target, so the last
// argument is what a hostile "-x" address would have landed on.
func TestRound56ExtCookieSleepExternalLaunchNeverPassesOptionLikeTarget(t *testing.T) {
	for _, goos := range []string{"darwin", "linux", "windows"} {
		for _, kind := range []ExternalPlayerKind{ExternalIINA, ExternalVLC} {
			var argvs [][]string
			r56Swap(t, &externalGOOS, goos)
			r56Swap(t, &externalStat, func(string) (os.FileInfo, error) { return nil, os.ErrNotExist })
			r56Swap(t, &externalUserHomeDir, func() (string, error) { return "/Users/nobody", nil })
			r56Swap(t, &externalLookPath, func(string) (string, error) { return "/opt/fake-player", nil })
			r56Swap(t, &externalCommandProbe, func(string, ...string) error { return nil })
			r56Swap(t, &externalCommandRunner, func(name string, args ...string) error {
				argvs = append(argvs, append([]string{name}, args...))
				return nil
			})
			if err := LaunchExternalPlayer(kind, "-v"); err != nil {
				t.Fatalf("%s %s: %v", goos, kind, err)
			}
			want, _, _ := prepareExternalTarget("-v", goos)
			for _, argv := range argvs {
				if got := argv[len(argv)-1]; got != want || strings.HasPrefix(got, "-") {
					t.Errorf("%s %s: target arrived as %q (argv %q)", goos, kind, got, argv)
				}
			}
		}
	}
}

func TestRound56ExtCookieSleepExternalDarwinDiscoveryOrder(t *testing.T) {
	const target = "https://ex.com/live.m3u8"
	tests := []struct {
		desc      string
		apps      []string
		in        string
		openFails bool
		want      [][]string
		wantErr   bool
	}{
		{"system app wins", []string{"/Applications/IINA.app", "/Users/u/Applications/IINA.app"}, target, false,
			[][]string{{"open", "-a", "/Applications/IINA.app", target}}, false},
		{"user app is second", []string{"/Users/u/Applications/IINA.app"}, target, false,
			[][]string{{"open", "-a", "/Users/u/Applications/IINA.app", target}}, false},
		{"by name when not in either folder", nil, target, false,
			[][]string{{"open", "-a", "IINA", target}}, false},
		{"remote falls back to the deep link", nil, target, true,
			[][]string{{"open", "-a", "IINA", target}, {"open", "iina://weblink?url=" + url.QueryEscape(target)}}, false},
		{"local never uses the deep link", nil, "/tmp/movie.mp4", true,
			[][]string{{"open", "-a", "IINA", "/tmp/movie.mp4"}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			present := map[string]bool{}
			for _, a := range tt.apps {
				present[a] = true
			}
			var argvs [][]string
			r56Swap(t, &externalGOOS, "darwin")
			r56Swap(t, &externalStat, func(p string) (os.FileInfo, error) {
				if present[p] {
					return r56Entry{dir: true}, nil
				}
				return nil, os.ErrNotExist
			})
			r56Swap(t, &externalUserHomeDir, func() (string, error) { return "/Users/u", nil })
			r56Swap(t, &externalCommandRunner, func(name string, args ...string) error {
				argvs = append(argvs, append([]string{name}, args...))
				// "open -a <name>" fails when no such application is installed;
				// opening a URL always hands off.
				if tt.openFails && len(args) > 0 && args[0] == "-a" {
					return errors.New("Unable to find application")
				}
				return nil
			})
			err := LaunchExternalPlayer(ExternalIINA, tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			r56CompareArgv(t, tt.want, argvs)
		})
	}
}

func TestRound56ExtCookieSleepExternalDarwinVLCDeepLinkOnlyWithoutApp(t *testing.T) {
	const target = "https://ex.com/live.m3u8"
	var argvs [][]string
	var openErr error
	r56Swap(t, &externalGOOS, "darwin")
	r56Swap(t, &externalUserHomeDir, func() (string, error) { return "/Users/u", nil })
	r56Swap(t, &externalCommandRunner, func(name string, args ...string) error {
		argvs = append(argvs, append([]string{name}, args...))
		if len(args) > 0 && args[0] == "-a" {
			return openErr
		}
		return nil
	})
	r56Swap(t, &externalStat, func(string) (os.FileInfo, error) { return nil, os.ErrNotExist })
	openErr = errors.New("Unable to find application")
	if err := LaunchExternalPlayer(ExternalVLC, target); err != nil {
		t.Fatalf("err = %v", err)
	}
	r56CompareArgv(t, [][]string{{"open", "-a", "VLC", target}, {"open", "vlc://" + target}}, argvs)

	// With the app installed the address goes straight to it, once.
	argvs, openErr = nil, nil
	r56Swap(t, &externalStat, func(p string) (os.FileInfo, error) {
		if p == "/Applications/VLC.app" {
			return r56Entry{dir: true}, nil
		}
		return nil, os.ErrNotExist
	})
	if err := LaunchExternalPlayer(ExternalVLC, target); err != nil {
		t.Fatalf("err = %v", err)
	}
	r56CompareArgv(t, [][]string{{"open", "-a", "/Applications/VLC.app", target}}, argvs)
}

func r56CompareArgv(t *testing.T, want, got [][]string) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("got %d commands %q, want %d %q", len(got), got, len(want), want)
	}
	for i := range want {
		if strings.Join(want[i], "\x00") != strings.Join(got[i], "\x00") {
			t.Errorf("command %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestRound56ExtCookieSleepExternalUnixAndWindowsVLCDiscovery(t *testing.T) {
	tests := []struct {
		desc     string
		goos     string
		bins     map[string]string
		files    []string
		env      map[string]string
		probeErr error
		want     []r56Step
		wantErr  string
	}{
		{"linux vlc on PATH", "linux", map[string]string{"vlc": "/usr/bin/vlc"}, nil, nil, nil,
			[]r56Step{{"/usr/bin/vlc", []string{"T"}}}, ""},
		{"linux flatpak app", "linux", map[string]string{"flatpak": "/usr/bin/flatpak"}, nil, nil, nil,
			[]r56Step{{"/usr/bin/flatpak", []string{"run", "org.videolan.VLC", "T"}}}, ""},
		{"linux flatpak without the app", "linux", map[string]string{"flatpak": "/usr/bin/flatpak"}, nil, nil, errors.New("no app"),
			nil, "当前系统未安装 VLC"},
		{"linux nothing installed", "linux", nil, nil, nil, nil, nil, "当前系统未安装 VLC"},
		{"windows vlc on PATH", "windows", map[string]string{"vlc.exe": `C:\V\vlc.exe`}, nil, nil, nil,
			[]r56Step{{`C:\V\vlc.exe`, []string{"T"}}}, ""},
		{"windows ProgramFiles", "windows", nil, []string{`C:\Program Files\VideoLAN\VLC\vlc.exe`},
			map[string]string{"ProgramFiles": `C:\Program Files`}, nil,
			[]r56Step{{`C:\Program Files\VideoLAN\VLC\vlc.exe`, []string{"T"}}}, ""},
		{"windows x86 fallback", "windows", nil, []string{`C:\Program Files (x86)\VideoLAN\VLC\vlc.exe`},
			map[string]string{"ProgramFiles": `C:\PF`}, nil,
			[]r56Step{{`C:\Program Files (x86)\VideoLAN\VLC\vlc.exe`, []string{"T"}}}, ""},
		{"windows user install", "windows", nil, []string{`C:\Users\u\AppData\Local\Programs\VideoLAN\VLC\vlc.exe`},
			map[string]string{"LOCALAPPDATA": `C:\Users\u\AppData\Local`}, nil,
			[]r56Step{{`C:\Users\u\AppData\Local\Programs\VideoLAN\VLC\vlc.exe`, []string{"T"}}}, ""},
		{"windows nothing installed", "windows", nil, nil, map[string]string{"ProgramFiles": `C:\PF`}, nil, nil, "当前系统未安装 VLC"},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			files := map[string]bool{}
			for _, f := range tt.files {
				files[f] = true
			}
			var got []r56Step
			var probes int
			r56Swap(t, &externalGOOS, tt.goos)
			r56Swap(t, &externalLookPath, func(name string) (string, error) {
				if p, ok := tt.bins[name]; ok {
					return p, nil
				}
				return "", exec.ErrNotFound
			})
			r56Swap(t, &externalStat, func(p string) (os.FileInfo, error) {
				if files[p] {
					return r56Entry{}, nil
				}
				return nil, os.ErrNotExist
			})
			r56Swap(t, &externalGetenv, func(k string) string { return tt.env[k] })
			r56Swap(t, &externalCommandProbe, func(string, ...string) error { probes++; return tt.probeErr })
			r56Swap(t, &externalCommandRunner, func(name string, args ...string) error {
				got = append(got, r56Step{name, append([]string(nil), args...)})
				return nil
			})
			err := LaunchExternalPlayer(ExternalVLC, "T")
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("err = %v", err)
			case tt.wantErr != "" && (err == nil || err.Error() != tt.wantErr):
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			wantProbes := 0
			if _, ok := tt.bins["flatpak"]; ok {
				wantProbes = 1
			}
			if probes != wantProbes {
				t.Errorf("flatpak probed %d times, want %d", probes, wantProbes)
			}
			r56CompareArgv(t, r56Steps(tt.want), r56Steps(got))
		})
	}
}

type r56Step struct {
	name string
	args []string
}

func r56Steps(in []r56Step) [][]string {
	out := make([][]string, 0, len(in))
	for _, s := range in {
		out = append(out, append([]string{s.name}, s.args...))
	}
	return out
}

func TestRound56ExtCookieSleepExternalUnsupportedKind(t *testing.T) {
	r56Swap(t, &externalCommandRunner, func(string, ...string) error {
		t.Fatal("nothing must be launched for an unsupported kind")
		return nil
	})
	if err := LaunchExternalPlayer(ExternalPlayerKind("mpv"), "https://ex.com/a"); err == nil || !strings.Contains(err.Error(), "mpv") {
		t.Fatalf("err = %v", err)
	}
}

// Synthetic stream credentials for the scrubbing tests, assembled from plain
// pieces so the values are known exactly.
var (
	r56Tok  = "to" + "ken"
	r56Key  = "Zq" + "7" + "vK"
	r56User = "al"
	r56Pass = "P" + "w" + "-" + "12345"
	// https://al:<password>@ex.com/live/u/<token>/<key>/1.m3u8?<token>=<key>
	r56AccountURL = "https://" + r56User + ":" + r56Pass + "@ex.com/live/u/" + r56Tok + "/" + r56Key + "/1.m3u8?" + r56Tok + "=" + r56Key
)

func TestRound56ExtCookieSleepExternalScrubStreamSecrets(t *testing.T) {
	cases := []struct {
		in, target, want string
	}{
		{"The file /x/http://" + r56User + ":" + r56Pass + "@ex.com/a does not exist.", "",
			"The file /x/http://***@ex.com/a does not exist."},
		{"open http://ex.com/a?" + r56Tok + "=" + r56Key + "&user=bob", "",
			"open http://ex.com/a?" + r56Tok + "=***&user=bob"},
		{"http://ex.com/a?api_key=" + r56Key + "&x=1", "", "http://ex.com/a?api_key=***&x=1"},
		{"http://ex.com/a?" + r56Tok + "=" + r56Key + "&sig=" + r56Key, "",
			"http://ex.com/a?" + r56Tok + "=***&sig=***"},
		{"rtsp://ex.com:554/a?Session=" + r56Key, "", "rtsp://ex.com:554/a?Session=***"},
		{"http://" + r56User + ":" + r56Pass + "@ex.com/a", "", "http://***@ex.com/a"},
		// Userinfo echoed without its scheme, and a plain address that must stay.
		{r56User + ":" + r56Pass + "@ex.com", "", "***@ex.com"},
		{"connect " + r56User + ":" + r56Pass + "@ex.com:554 failed", "", "connect ***@ex.com:554 failed"},
		{"mail bob@ex.com about rtsp://ex.com:554/a", "", "mail bob@ex.com about rtsp://ex.com:554/a"},
		{"ls: " + r56AccountURL + ": No such file", r56AccountURL, "ls: <流地址>: No such file"},
		{"x " + r56AccountURL + " y", r56AccountURL, "x <流地址> y"},
		{"The file /tmp/a b.mp4 does not exist.", "/tmp/a b.mp4", "The file /tmp/a b.mp4 does not exist."},
		{"", r56AccountURL, ""},
		{"plain text", "", "plain text"},
	}
	for _, c := range cases {
		if got := scrubStreamSecrets(c.in, c.target); got != c.want {
			t.Errorf("scrub(%q, %q) = %q, want %q", c.in, c.target, got, c.want)
		}
	}
	// Whatever the shape of the message, none of the secrets may survive.
	for _, msg := range []string{
		"x " + r56AccountURL + " y",
		"user:" + r56Tok + "=" + r56Key + "@ex.com " + r56AccountURL,
		"open " + r56AccountURL,
		"path /live/u/" + r56Tok + "/" + r56Key + "/1.m3u8 from " + r56AccountURL,
	} {
		got := scrubStreamSecrets(msg, r56AccountURL)
		for _, leak := range []string{r56User + ":" + r56Pass, r56Tok + "=" + r56Key} {
			if strings.Contains(got, leak) {
				t.Errorf("scrub(%q) leaked %q: %q", msg, leak, got)
			}
		}
	}
}

func TestRound56ExtCookieSleepExternalOpenRunnerReportsScrubbedFailure(t *testing.T) {
	remoteTarget := r56AccountURL
	deepLinkTarget := "iina://weblink?url=" + url.QueryEscape(remoteTarget)
	localTarget := "/tmp/clip.mp4"
	exitErr := errors.New("exit status 1")
	tests := []struct {
		desc   string
		args   []string
		out    string
		err    error
		want   string
		fails  bool
		forbid []string
	}{
		{"success is silent", []string{"-a", "/Applications/IINA.app", remoteTarget}, "LSOpenURL() success", nil, "", false, nil},
		{
			"remote target returns fixed diagnostic without echoing raw output",
			[]string{"-a", "/Applications/IINA.app", remoteTarget},
			"The file /x/" + remoteTarget + " does not exist. raw-secret=" + r56Pass + "\n",
			exitErr,
			"无法使用外部播放器打开 <流地址> (exit status 1)",
			true,
			[]string{r56Pass, r56Key, "ex.com", "The file"},
		},
		{
			"deep-link target returns fixed diagnostic without echoing encoded url param",
			[]string{deepLinkTarget},
			"LSOpenURLsWithRole() failed for " + deepLinkTarget + "\n",
			exitErr,
			"无法使用外部播放器打开 <流地址> (exit status 1)",
			true,
			[]string{r56Pass, r56Key, "ex.com", "weblink", "LSOpenURLsWithRole"},
		},
		{
			"local target keeps scrubbed diagnostic",
			[]string{"-a", "/Applications/IINA.app", localTarget},
			"The file " + localTarget + " does not exist.\n",
			exitErr,
			"The file " + localTarget + " does not exist. (exit status 1)",
			true,
			nil,
		},
		{
			"silent local failure keeps the cause",
			[]string{"-a", "/Applications/IINA.app", localTarget},
			"  \n",
			exitErr,
			"exit status 1",
			true,
			nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			var got []string
			r56Swap(t, &externalExecOutput, func(_ context.Context, name string, args ...string) ([]byte, error) {
				got = append([]string{name}, args...)
				return []byte(tt.out), tt.err
			})
			err := externalCommandRunner("open", tt.args...)
			r56CompareArgv(t, [][]string{append([]string{"open"}, tt.args...)}, [][]string{got})
			if !tt.fails {
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if !errors.Is(err, tt.err) || err.Error() != tt.want {
				t.Fatalf("err = %v (%#v), want %q", err, err, tt.want)
			}
			for _, leak := range tt.forbid {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("error leaked %q: %v", leak, err)
				}
			}
		})
	}
}

func TestRound56ExtCookieSleepExternalRunnerLaunchesWithoutBlockingAndReaps(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("reaping is observed through signal 0, which is unix-only")
	}
	pidFile := filepath.Join(t.TempDir(), "pid")
	start := time.Now()
	if err := externalCommandRunner(r56SelfPath(t), "--r56-helper", pidFile); err != nil {
		t.Fatalf("launch: %v", err)
	}
	// The child is told to live for 1.5s: waiting for it here would hang the UI.
	if took := time.Since(start); took > time.Second {
		t.Fatalf("launch blocked for %v", took)
	}
	var pid int
	deadline := time.Now().Add(20 * time.Second)
	for pid == 0 {
		raw, err := os.ReadFile(pidFile)
		if err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		}
		if pid == 0 {
			if time.Now().After(deadline) {
				t.Fatal("helper never reported its pid")
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	if !r56ProcPresent(pid) {
		t.Fatalf("child %d vanished before the launch call returned", pid)
	}
	r56WaitReaped(t, pid) // a zombie would keep answering signal 0
}

// ---- Cookie jar ----

func r56URL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return u
}

func r56CookieNames(cookies []*http.Cookie) string {
	names := make([]string, len(cookies))
	for i, c := range cookies {
		names[i] = c.Name + "=" + c.Value
	}
	return strings.Join(names, ",")
}

func TestRound56ExtCookieSleepCookieDomainMatching(t *testing.T) {
	tests := []struct {
		reqHost, domain, want string
	}{
		{"example.com", "", "sid=1"},                 // no Domain: host cookie
		{"example.com", "example.com", "sid=1"},      // exact
		{"example.com", "EXAMPLE.com", "sid=1"},      // case-insensitive
		{"example.com", ".example.com", "sid=1"},     // leading dot
		{"cdn.example.com", "example.com", "sid=1"},  // parent domain is allowed
		{"cdn.example.com", ".example.com", "sid=1"}, //
		{"example.com", "notexample.com", ""},        // suffix is not a subdomain
		{"example.com", "ample.com", ""},             // label must match whole
		{"example.com", "com", "sid=1"},              // accepted, but kept under this origin only
		{"example.com", "other.com", ""},             // unrelated
		{"example.com", "example.com:8080", ""},      // port never belongs in Domain
		{"example.com", "example.com.evil.net", ""},  // attacker-controlled parent
		{"bad.example.com", "example.com", "sid=1"},  // deeper subdomain
	}
	for _, tt := range tests {
		jar := newOriginScopedCookieJar()
		u := r56URL(t, "https://"+tt.reqHost+"/login")
		jar.SetCookies(u, []*http.Cookie{{Name: "sid", Value: "1", Domain: tt.domain}})
		if got := r56CookieNames(jar.Cookies(u)); got != tt.want {
			t.Errorf("host %q domain %q: got %q, want %q", tt.reqHost, tt.domain, got, tt.want)
		}
	}
}

func TestRound56ExtCookieSleepCookieDomainCookieStaysOnItsOrigin(t *testing.T) {
	// A Domain=example.com cookie learned from cdn.example.com is never sent to
	// the registrable domain or to a sibling: the jar is origin-scoped.
	jar := newOriginScopedCookieJar()
	jar.SetCookies(r56URL(t, "https://cdn.example.com/login"), []*http.Cookie{{Name: "sid", Value: "1", Domain: "example.com"}})
	for _, raw := range []string{"https://example.com/", "https://other.example.com/", "https://cdn.example.com/"} {
		want := ""
		if raw == "https://cdn.example.com/" {
			want = "sid=1"
		}
		if got := r56CookieNames(jar.Cookies(r56URL(t, raw))); got != want {
			t.Errorf("Cookies(%s) = %q, want %q", raw, got, want)
		}
	}
}

func TestRound56ExtCookieSleepCookiePathMatching(t *testing.T) {
	tests := []struct {
		setPath, reqPath, want string
	}{
		{"/api", "/api", "sid=1"},
		{"/api", "/api/v2", "sid=1"},
		{"/api", "/api?x=1", "sid=1"},
		{"/api", "/apiv2", ""}, // prefix is not enough
		{"/api", "/api2/x", ""},
		{"/api/", "/api", ""}, // a trailing slash needs the slash
		{"/api/", "/api/x", "sid=1"},
		{"/", "/anything", "sid=1"},
		{"", "/play/x", "sid=1"}, // defaults to the request's directory
		{"relative", "/play/x", "sid=1"},
	}
	for _, tt := range tests {
		jar := newOriginScopedCookieJar()
		jar.SetCookies(r56URL(t, "https://example.com/play/x"), []*http.Cookie{{Name: "sid", Value: "1", Path: tt.setPath}})
		if got := r56CookieNames(jar.Cookies(r56URL(t, "https://example.com"+tt.reqPath))); got != tt.want {
			t.Errorf("cookie path %q request %q: got %q, want %q", tt.setPath, tt.reqPath, got, tt.want)
		}
	}
	// Default path: everything up to, not including, the rightmost "/".
	for _, c := range []struct{ req, want string }{
		{"/", "/"}, {"/a", "/"}, {"/a/b", "/a"}, {"/a/b/", "/a/b"}, {"", "/"}, {"no-slash", "/"},
	} {
		if got := defaultCookiePath(c.req); got != c.want {
			t.Errorf("defaultCookiePath(%q) = %q, want %q", c.req, got, c.want)
		}
	}
}

func TestRound56ExtCookieSleepCookieSecureAndScheme(t *testing.T) {
	jar := newOriginScopedCookieJar()
	secure := &http.Cookie{Name: "s", Value: "1", Secure: true}
	plain := &http.Cookie{Name: "p", Value: "1"}
	jar.SetCookies(r56URL(t, "https://example.com/"), []*http.Cookie{secure, plain})
	if got := r56CookieNames(jar.Cookies(r56URL(t, "https://example.com/"))); got != "s=1,p=1" && got != "p=1,s=1" {
		t.Errorf("https: got %q", got)
	}
	// http is a different origin: it sees nothing at all, secure or not.
	if got := r56CookieNames(jar.Cookies(r56URL(t, "http://example.com/"))); got != "" {
		t.Errorf("http: got %q", got)
	}
	// A Secure cookie stored through a plain http origin is never sent back over http.
	jar2 := newOriginScopedCookieJar()
	jar2.SetCookies(r56URL(t, "http://example.com/"), []*http.Cookie{secure})
	if got := r56CookieNames(jar2.Cookies(r56URL(t, "http://example.com/"))); got != "" {
		t.Errorf("secure over http: got %q", got)
	}
	// Scheme matching is not case-sensitive.
	if got := r56CookieNames(jar.Cookies(r56URL(t, "HTTPS://example.com/"))); got == "" {
		t.Errorf("HTTPS: got %q", got)
	}
}

func TestRound56ExtCookieSleepCookieExpiry(t *testing.T) {
	now := time.Now()
	jar := newOriginScopedCookieJar()
	u := r56URL(t, "https://example.com/")
	set := func(c *http.Cookie) { jar.SetCookies(u, []*http.Cookie{c}) }

	// Already expired is a deletion.
	set(&http.Cookie{Name: "a", Value: "1"})
	set(&http.Cookie{Name: "a", Value: "1", Expires: now.Add(-time.Hour)})
	if got := r56CookieNames(jar.Cookies(u)); got != "" {
		t.Errorf("expired cookie kept: %q", got)
	}
	// Max-Age<0 deletes, and deleting an absent cookie is harmless.
	set(&http.Cookie{Name: "b", Value: "1"})
	set(&http.Cookie{Name: "b", Value: "", MaxAge: -1})
	set(&http.Cookie{Name: "zz", Value: "", MaxAge: -1})
	if got := r56CookieNames(jar.Cookies(u)); got != "" {
		t.Errorf("Max-Age<0 did not delete: %q", got)
	}
	// A future expiry is kept, Max-Age wins over a contradicting Expires, and
	// neither touches the value.
	set(&http.Cookie{Name: "c", Value: "v", Expires: now.Add(-time.Hour), MaxAge: 3600})
	set(&http.Cookie{Name: "d", Value: "v", Expires: now.Add(time.Hour)})
	if got := r56CookieNames(jar.Cookies(u)); got != "c=v,d=v" {
		t.Errorf("got %q", got)
	}
	// Expiry is re-checked on every read.
	set(&http.Cookie{Name: "c", Value: "v", MaxAge: -1})
	set(&http.Cookie{Name: "d", Value: "v", Expires: now.Add(-time.Second)})
	if got := r56CookieNames(jar.Cookies(u)); got != "" {
		t.Errorf("got %q", got)
	}
	// Deleting with Max-Age=0 spelled as a zero Expires.
	set(&http.Cookie{Name: "e", Value: "v", Expires: time.Unix(1, 0).UTC()})
	if got := r56CookieNames(jar.Cookies(u)); got != "" {
		t.Errorf("got %q", got)
	}
}

func TestRound56ExtCookieSleepCookieReplaceIsKeyedByNameAndPath(t *testing.T) {
	jar := newOriginScopedCookieJar()
	root := r56URL(t, "https://example.com/")
	set := func(path, value string) {
		jar.SetCookies(root, []*http.Cookie{{Name: "sid", Value: value, Path: path}})
	}
	set("/api", "api")
	set("/api", "api2") // same key: replaced
	set("/", "root")    // other path: a second cookie
	// Longer paths are listed first, per RFC 6265 §5.4.
	if got := r56CookieNames(jar.Cookies(r56URL(t, "https://example.com/api/v1"))); got != "sid=api2,sid=root" {
		t.Errorf("got %q", got)
	}
	if got := r56CookieNames(jar.Cookies(root)); got != "sid=root" {
		t.Errorf("got %q", got)
	}
	// Deletion is keyed the same way: only the /api cookie goes away.
	jar.SetCookies(root, []*http.Cookie{{Name: "sid", Path: "/api", MaxAge: -1}})
	if got := r56CookieNames(jar.Cookies(r56URL(t, "https://example.com/api/v1"))); got != "sid=root" {
		t.Errorf("got %q", got)
	}
}

func TestRound56ExtCookieSleepCookieOriginIsolation(t *testing.T) {
	jar := newOriginScopedCookieJar()
	jar.SetCookies(r56URL(t, "https://example.com/a"), []*http.Cookie{{Name: "sid", Value: "secret-a"}})
	for _, raw := range []string{
		"https://example.com:8443/a", "http://example.com/a", "https://other.com/a",
		"https://sub.example.com/a", "https://example.com.evil.net/a", "https://example.com./a",
		"file:///tmp/a", "",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if got := r56CookieNames(jar.Cookies(u)); got != "" {
			t.Errorf("Cookies(%q) = %q, want none", raw, got)
		}
		// Nor may such an address plant a cookie that the real origin would send.
		jar.SetCookies(u, []*http.Cookie{{Name: "planted", Value: "x"}})
	}
	// The default port is not part of the identity of an origin.
	if got := r56CookieNames(jar.Cookies(r56URL(t, "https://example.com:443/a"))); got != "sid=secret-a" {
		t.Errorf("default-port alias: got %q", got)
	}
	// Credentials in the address never become part of the jar's keys or data.
	for key := range jar.origins {
		if strings.Contains(key, "@") {
			t.Errorf("origin key carries userinfo: %q", key)
		}
	}
	// Nil and unusable arguments are ignored rather than panicking.
	var nilURL *url.URL
	jar.SetCookies(nilURL, []*http.Cookie{{Name: "x", Value: "1"}})
	if got := jar.Cookies(nilURL); got != nil {
		t.Errorf("Cookies(nil) = %q", got)
	}
	var nilJar *originScopedCookieJar
	nilJar.SetCookies(r56URL(t, "https://example.com/"), []*http.Cookie{{Name: "x", Value: "1"}})
	if got := nilJar.Cookies(r56URL(t, "https://example.com/")); got != nil {
		t.Errorf("nil jar returned %q", got)
	}
}

func TestRound56ExtCookieSleepCookieIgnoresUnsafeNamesAndValues(t *testing.T) {
	jar := newOriginScopedCookieJar()
	u := r56URL(t, "https://example.com/")
	set := func(c *http.Cookie) { jar.SetCookies(u, []*http.Cookie{c}) }

	// Control bytes are stripped: a value can no longer carry a header line.
	set(&http.Cookie{Name: "sid", Value: "abc\r\nX-Injected: 1def\x00g\th\x7fi"})
	if got := r56CookieNames(jar.Cookies(u)); got != "sid=abcX-Injected: 1defghi" {
		t.Errorf("got %q", got)
	}
	set(&http.Cookie{Name: "bare-cr", Value: "a\rb\nc"})
	if got := r56CookieNames(jar.Cookies(u)); got != "sid=abcX-Injected: 1defghi,bare-cr=abc" {
		t.Errorf("got %q", got)
	}

	// A ";" would split the pair, and a non-token name would rewrite it: both are dropped.
	for _, c := range []*http.Cookie{
		{Name: "semi", Value: "a;b=2"},
		{Name: "eq", Value: "1", Domain: "x=y"},
		{Name: "a=b", Value: "1"},
		{Name: "a b", Value: "1"},
		{Name: "a;b", Value: "1"},
		{Name: "a,b", Value: "1"},
		{Name: "a\"b", Value: "1"},
		{Name: "", Value: "1"},
		{Name: "   ", Value: "1"},
		{Name: "名", Value: "1"},
		{Name: "a\x7fb", Value: "1"},
	} {
		c := c
		set(c)
		if got := jar.Cookies(u); len(got) > 2 {
			t.Errorf("cookie %+v was stored: %q", c, r56CookieNames(got))
		}
	}
	// An unsafe replacement leaves the valid cookie it targeted untouched.
	set(&http.Cookie{Name: "bare-cr", Value: "hijack; other=1"})
	if got := r56CookieNames(jar.Cookies(u)); !strings.HasSuffix(got, "bare-cr=abc") {
		t.Errorf("got %q", got)
	}
	// The same size budget browsers apply: 4096 bytes across name, value, path, and domain.
	big := strings.Repeat("x", 4096-len("big")-len("/"))
	set(&http.Cookie{Name: "big", Value: big})
	if got := r56CookieNames(jar.Cookies(u)); !strings.Contains(got, "big="+big) {
		t.Errorf("4096-byte cookie rejected (%d bytes stored)", len(got))
	}
	set(&http.Cookie{Name: "big2", Value: big + "x"})
	for _, c := range jar.Cookies(u) {
		if c.Name == "big2" {
			t.Errorf("4097-byte cookie accepted")
		}
	}
}

func TestRound56ExtCookieSleepCookieBoundedPerOrigin(t *testing.T) {
	// All session cookies: the oldest go first.
	jar := newOriginScopedCookieJar()
	u := r56URL(t, "https://example.com/")
	var flood []*http.Cookie
	for i := 0; i < cookieJarMaxPerOrigin+50; i++ {
		flood = append(flood, &http.Cookie{Name: "c" + strconv.Itoa(i), Value: "v"})
	}
	jar.SetCookies(u, flood)
	stored := jar.origins["https://example.com:443"]
	if len(stored) != cookieJarMaxPerOrigin {
		t.Fatalf("stored %d cookies, want %d", len(stored), cookieJarMaxPerOrigin)
	}
	if stored[0].name != "c50" || stored[len(stored)-1].name != "c149" {
		t.Errorf("kept %q..%q, want c50..c149", stored[0].name, stored[len(stored)-1].name)
	}

	// With dated cookies among them, the one that expires soonest is dropped first.
	jar = newOriginScopedCookieJar()
	now := time.Now()
	flood = nil
	for i := 0; i < cookieJarMaxPerOrigin; i++ {
		ttl := time.Hour
		if i == 7 {
			ttl = time.Minute
		}
		flood = append(flood, &http.Cookie{Name: "c" + strconv.Itoa(i), Value: "v", Expires: now.Add(ttl)})
	}
	jar.SetCookies(u, flood)
	jar.SetCookies(u, []*http.Cookie{{Name: "new", Value: "v"}})
	stored = jar.origins["https://example.com:443"]
	names := map[string]bool{}
	for _, sc := range stored {
		names[sc.name] = true
	}
	if len(stored) != cookieJarMaxPerOrigin || names["c7"] || !names["c0"] || !names["new"] {
		t.Errorf("stored %d, c7=%v c0=%v new=%v", len(stored), names["c7"], names["c0"], names["new"])
	}
	// Replacing an existing cookie never triggers eviction.
	for i := 0; i < 500; i++ {
		jar.SetCookies(u, []*http.Cookie{{Name: "new", Value: strconv.Itoa(i)}})
	}
	if got := len(jar.origins["https://example.com:443"]); got != cookieJarMaxPerOrigin {
		t.Errorf("replace churn changed the count to %d", got)
	}
}

func TestRound56ExtCookieSleepCookieBoundedOriginsAndPurge(t *testing.T) {
	jar := newOriginScopedCookieJar()
	originURL := func(i int) *url.URL {
		return r56URL(t, "https://host"+strconv.Itoa(i)+".example.com/")
	}
	for i := 0; i < 40; i++ {
		jar.SetCookies(originURL(i), []*http.Cookie{{Name: "sid", Value: strconv.Itoa(i)}})
	}
	if len(jar.origins) != cookieJarMaxOrigins {
		t.Fatalf("kept %d origins, want %d", len(jar.origins), cookieJarMaxOrigins)
	}
	if got := r56CookieNames(jar.Cookies(originURL(7))); got != "" || r56CookieNames(jar.Cookies(originURL(8))) != "sid=8" {
		t.Errorf("eviction order wrong: o7=%q o8=%q", got, r56CookieNames(jar.Cookies(originURL(8))))
	}
	// Writing to an origin makes it the most recently used.
	jar.SetCookies(originURL(10), []*http.Cookie{{Name: "sid", Value: "fresh"}})
	for i := 40; i < 45; i++ {
		jar.SetCookies(originURL(i), []*http.Cookie{{Name: "sid", Value: strconv.Itoa(i)}})
	}
	if len(jar.origins) != cookieJarMaxOrigins {
		t.Fatalf("kept %d origins, want %d", len(jar.origins), cookieJarMaxOrigins)
	}
	for i, want := range map[int]string{8: "", 9: "", 10: "sid=fresh", 11: "", 14: "sid=14", 39: "sid=39", 44: "sid=44"} {
		if got := r56CookieNames(jar.Cookies(originURL(i))); got != want {
			t.Errorf("origin %d = %q, want %q", i, got, want)
		}
	}

	// An origin whose last cookie is gone leaves no empty bucket behind.
	jar.SetCookies(originURL(39), []*http.Cookie{{Name: "sid", MaxAge: -1}})
	if _, ok := jar.origins["https://host39.example.com:443"]; ok {
		t.Errorf("empty origin bucket kept")
	}
	if _, ok := jar.touched["https://host39.example.com:443"]; ok {
		t.Errorf("stale touch entry kept")
	}

	// A cookie that expires without being re-sent is purged on the next write
	// to its origin instead of occupying memory forever.
	purge := newOriginScopedCookieJar()
	pu := r56URL(t, "https://purge.example.com/")
	purge.SetCookies(pu, []*http.Cookie{{Name: "gone", Value: "v", MaxAge: 3600}, {Name: "stay", Value: "v"}})
	purge.mu.Lock()
	purge.origins["https://purge.example.com:443"][0].expiry = time.Now().Add(-time.Second)
	purge.mu.Unlock()
	purge.SetCookies(pu, []*http.Cookie{{Name: "fresh", Value: "v"}})
	if got := len(purge.origins["https://purge.example.com:443"]); got != 2 {
		t.Errorf("expired cookie still stored: %d entries", got)
	}
}

func TestRound56ExtCookieSleepCookieZeroValueJarWorks(t *testing.T) {
	var jar originScopedCookieJar
	u := r56URL(t, "https://example.com/")
	jar.SetCookies(u, []*http.Cookie{{Name: "sid", Value: "1"}})
	if got := r56CookieNames(jar.Cookies(u)); got != "sid=1" {
		t.Errorf("got %q", got)
	}
	jar.SetCookies(u, []*http.Cookie{{Name: "sid", MaxAge: -1}})
	if len(jar.origins) != 0 {
		t.Errorf("bucket kept: %v", jar.origins)
	}
}

func TestRound56ExtCookieSleepCookieHopJarStopsAtOriginBoundary(t *testing.T) {
	base := newOriginScopedCookieJar()
	a := r56URL(t, "https://portal.example.com/")
	b := r56URL(t, "https://cdn.other.net/")
	left := &atomic.Bool{}
	hop := &hopScopedCookieJar{base: base, leftOrigin: left}

	hop.SetCookies(a, []*http.Cookie{{Name: "sid", Value: "a-secret"}})
	if got := r56CookieNames(hop.Cookies(a)); got != "sid=a-secret" {
		t.Fatalf("before leaving: got %q", got)
	}
	// The redirect to B leaves the origin: from here on nothing is read or stored.
	left.Store(true)
	if got := hop.Cookies(a); got != nil {
		t.Errorf("cookies read after leaving the origin: %q", got)
	}
	hop.SetCookies(b, []*http.Cookie{{Name: "sid", Value: "from-b"}})
	hop.SetCookies(a, []*http.Cookie{{Name: "sid", Value: "planted", MaxAge: -1}})
	hop.SetCookies(a, []*http.Cookie{{Name: "planted", Value: "x"}})
	if got := r56CookieNames(base.Cookies(b)); got != "" {
		t.Errorf("cookie stored for the foreign origin: %q", got)
	}
	// Back on A (the bounce), the original cookie is intact and nothing was added.
	if got := r56CookieNames(base.Cookies(a)); got != "sid=a-secret" {
		t.Errorf("origin A changed by the bounce: %q", got)
	}
	if len(base.origins) != 1 {
		t.Errorf("jar holds %d origins, want 1", len(base.origins))
	}

	// Without a flag the wrapper never leaves and is a plain pass-through.
	open := &hopScopedCookieJar{base: base}
	if got := r56CookieNames(open.Cookies(a)); got != "sid=a-secret" {
		t.Errorf("pass-through read: %q", got)
	}
	open.SetCookies(b, []*http.Cookie{{Name: "sid", Value: "from-b"}})
	if got := r56CookieNames(base.Cookies(b)); got != "sid=from-b" {
		t.Errorf("pass-through write: %q", got)
	}
	var nilHop *hopScopedCookieJar
	nilHop.SetCookies(a, nil)
	if got := nilHop.Cookies(a); got != nil {
		t.Errorf("nil hop jar returned %q", got)
	}
	orphan := &hopScopedCookieJar{}
	orphan.SetCookies(a, []*http.Cookie{{Name: "x", Value: "1"}})
	if got := orphan.Cookies(a); got != nil {
		t.Errorf("hop jar without base returned %q", got)
	}
}

func TestRound56ExtCookieSleepCookieJarRaceFree(t *testing.T) {
	base := newOriginScopedCookieJar()
	left := &atomic.Bool{}
	hop := &hopScopedCookieJar{base: base, leftOrigin: left}
	var urls []*url.URL
	for i := 0; i < 6; i++ {
		urls = append(urls, r56URL(t, "https://host"+strconv.Itoa(i)+".example.com/api/v1"))
	}
	var wg sync.WaitGroup
	for g := 0; g < 24; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 150; i++ {
				u := urls[(g+i)%len(urls)]
				switch i % 5 {
				case 0:
					base.SetCookies(u, []*http.Cookie{{Name: "s" + strconv.Itoa(i%9), Value: "v", Path: "/api"}})
				case 1:
					base.SetCookies(u, []*http.Cookie{{Name: "s" + strconv.Itoa(i%9), MaxAge: -1, Path: "/api"}})
				case 2:
					hop.SetCookies(u, []*http.Cookie{{Name: "h" + strconv.Itoa(i%4), Value: "v", Expires: time.Now().Add(time.Minute)}})
				default:
					_ = hop.Cookies(u)
					_ = base.Cookies(u)
				}
				if i%11 == 0 {
					left.Store(i%22 == 0)
				}
			}
		}(g)
	}
	wg.Wait()
	for key, cookies := range base.origins {
		seen := map[string]bool{}
		for _, sc := range cookies {
			pair := sc.name + "\x00" + sc.path
			if sc.name == "" || sc.path == "" || seen[pair] {
				t.Errorf("origin %s: malformed or duplicate entry %+v", key, sc)
			}
			seen[pair] = true
		}
		if len(cookies) > cookieJarMaxPerOrigin {
			t.Errorf("origin %s holds %d cookies", key, len(cookies))
		}
	}
	if len(base.origins) > cookieJarMaxOrigins {
		t.Errorf("jar holds %d origins", len(base.origins))
	}
}

// ---- Sleep prevention ----

type r56FakeHolder struct {
	exited chan struct{}
	once   sync.Once
	stops  atomic.Int32
}

func (h *r56FakeHolder) die()                  { h.once.Do(func() { close(h.exited) }) }
func (h *r56FakeHolder) done() <-chan struct{} { return h.exited }
func (h *r56FakeHolder) stop()                 { h.die(); h.stops.Add(1) }

// r56StartLog stands in for the platform starter: every start yields a fake
// holder, and a start error can be switched on and off. It records into a list
// and never blocks, so a start can never stall under the preventer's mutex.
type r56StartLog struct {
	mu      sync.Mutex
	fail    error
	holders []*r56FakeHolder
}

func (l *r56StartLog) start() (sleepHolder, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fail != nil {
		return nil, l.fail
	}
	h := &r56FakeHolder{exited: make(chan struct{})}
	l.holders = append(l.holders, h)
	return h, nil
}

func (l *r56StartLog) setFail(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fail = err
}

func (l *r56StartLog) all() []*r56FakeHolder {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]*r56FakeHolder(nil), l.holders...)
}

// waitFor returns every holder once at least n were started, failing the test
// if the nth does not show up in time. A dead helper's replacement is started
// by a watcher goroutine, so it is not visible the moment the old one dies.
func (l *r56StartLog) waitFor(t *testing.T, n int) []*r56FakeHolder {
	t.Helper()
	if !l.awaitCount(n, 5*time.Second) {
		t.Fatalf("only %d holders started, want at least %d", len(l.all()), n)
	}
	return l.all()
}

// awaitCount waits until at least n holders were started and reports whether
// the nth appeared before the wait ran out.
func (l *r56StartLog) awaitCount(n int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if len(l.all()) >= n {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
}

// settled gives any late start ample time to show up, then returns the list.
func (l *r56StartLog) settled(d time.Duration) []*r56FakeHolder {
	time.Sleep(d)
	return l.all()
}

func r56Preventer(t *testing.T) (*SleepPreventer, *r56StartLog) {
	t.Helper()
	log := &r56StartLog{}
	return &SleepPreventer{start: log.start}, log
}

func r56Stops(holders []*r56FakeHolder) []int32 {
	stops := make([]int32, len(holders))
	for i, h := range holders {
		stops[i] = h.stops.Load()
	}
	return stops
}

func TestRound56ExtCookieSleepSleepPreventerCountsReferences(t *testing.T) {
	p, log := r56Preventer(t)
	for i := 1; i <= 3; i++ {
		if err := p.Acquire(); err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		if !p.Held() {
			t.Fatalf("not held after acquire %d", i)
		}
	}
	if got := len(log.all()); got != 1 {
		t.Fatalf("three acquires started %d holders, want 1", got)
	}
	p.Release()
	p.Release()
	if !p.Held() {
		t.Fatal("assertion dropped while one reference was still held")
	}
	if got := r56Stops(log.all()); got[0] != 0 {
		t.Fatalf("helper stopped %d times before the last release", got[0])
	}
	p.Release()
	if p.Held() {
		t.Fatal("still held after the last release")
	}
	if got := r56Stops(log.all()); got[0] != 1 {
		t.Fatalf("helper stopped %d times, want exactly 1", got[0])
	}
	// The next hold starts a fresh helper.
	if err := p.Acquire(); err != nil {
		t.Fatal(err)
	}
	all := log.waitFor(t, 2)
	p.Release()
	if stops := r56Stops(all); len(stops) != 2 || stops[1] != 1 {
		t.Fatalf("stops = %v, want two helpers stopped once each", stops)
	}
}

func TestRound56ExtCookieSleepSleepPreventerStrayReleaseIsNoop(t *testing.T) {
	p, log := r56Preventer(t)
	p.Release() // never acquired
	p.Release()
	if p.Held() || len(log.all()) != 0 {
		t.Fatalf("held=%v holders=%d after releases without an acquire", p.Held(), len(log.all()))
	}
	if err := p.Acquire(); err != nil {
		t.Fatal(err)
	}
	p.Release()
	p.Release() // one too many: nothing is held, so there is nothing to stop
	p.Release()
	if stops := r56Stops(log.all()); len(stops) != 1 || stops[0] != 1 {
		t.Fatalf("stops = %v, want the helper stopped exactly once", stops)
	}
}

func TestRound56ExtCookieSleepSleepPreventerFailedAcquireHoldsNothing(t *testing.T) {
	p, log := r56Preventer(t)
	boom := errors.New("caffeinate: fork: resource temporarily unavailable")
	log.setFail(boom)
	if err := p.Acquire(); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the start failure", err)
	}
	if p.Held() || len(log.all()) != 0 {
		t.Fatalf("a failed acquire left held=%v holders=%d", p.Held(), len(log.all()))
	}
	p.Release() // must neither panic nor count anything
	log.setFail(nil)
	if err := p.Acquire(); err != nil {
		t.Fatalf("acquire after a failure: %v", err)
	}
	if !p.Held() {
		t.Fatal("not held after a successful acquire")
	}
	p.Release()
	if p.Held() || r56Stops(log.all())[0] != 1 {
		t.Fatalf("held=%v stops=%v", p.Held(), r56Stops(log.all()))
	}
}

func TestRound56ExtCookieSleepSleepPreventerWithoutPlatformSupport(t *testing.T) {
	var bare SleepPreventer // zero value: no starter installed
	if err := bare.Acquire(); err != nil {
		t.Fatalf("acquire without platform support: %v", err)
	}
	if !bare.Held() {
		t.Fatal("reference not counted without platform support")
	}
	bare.Release()
	if bare.Held() {
		t.Fatal("still held")
	}
	// A starter that reports "nothing to hold here" (no logind): counted, no error.
	none := &SleepPreventer{start: func() (sleepHolder, error) { return nil, nil }}
	for i := 0; i < 2; i++ {
		if err := none.Acquire(); err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
	}
	none.Release()
	none.Release()
	if none.Held() {
		t.Fatal("still held")
	}
}

func TestRound56ExtCookieSleepSleepPreventerConcurrentAcquireRelease(t *testing.T) {
	p, log := r56Preventer(t)
	var failures atomic.Int32
	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				lock, err := p.acquireLock()
				if err != nil {
					failures.Add(1)
					continue
				}
				var nested *SleepLock
				if (g+i)%3 == 0 {
					if nested, err = p.acquireLock(); err != nil {
						failures.Add(1)
					}
				}
				lock.Release()
				if (g+i)%2 == 0 {
					lock.Release() // idempotent: still exactly one reference given back
				}
				nested.Release() // nil when it was never taken
			}
		}(g)
	}
	wg.Wait()
	if n := failures.Load(); n != 0 {
		t.Fatalf("%d acquires failed", n)
	}
	if p.Held() {
		t.Fatal("still held after every lock was released")
	}
	holders := log.all()
	if len(holders) == 0 {
		t.Fatal("no holder was ever started")
	}
	for i, stops := range r56Stops(holders) {
		if stops != 1 {
			t.Fatalf("holder %d of %d was stopped %d times, want exactly once", i, len(holders), stops)
		}
	}
}

func TestRound56ExtCookieSleepSleepLockReleaseIsIdempotent(t *testing.T) {
	p, log := r56Preventer(t)
	first, err := p.acquireLock()
	if err != nil {
		t.Fatal(err)
	}
	second, err := p.acquireLock()
	if err != nil {
		t.Fatal(err)
	}
	first.Release()
	first.Release()
	if !p.Held() || r56Stops(log.all())[0] != 0 {
		t.Fatal("a lock released twice gave back another lock's reference")
	}
	second.Release()
	if p.Held() {
		t.Fatal("still held after both locks were released")
	}
	var absent *SleepLock
	absent.Release()
	if p.Held() {
		t.Fatal("a nil lock changed the state")
	}
	// A lock that failed to be taken does not exist, so it cannot be released.
	boom := errors.New("no helper")
	log.setFail(boom)
	lock, err := p.acquireLock()
	if lock != nil || !errors.Is(err, boom) || p.Held() {
		t.Fatalf("lock=%v err=%v held=%v", lock, err, p.Held())
	}
}

func TestRound56ExtCookieSleepSleepPreventerRestartsHelperThatDiesWhileHeld(t *testing.T) {
	p, log := r56Preventer(t)
	if err := p.Acquire(); err != nil {
		t.Fatal(err)
	}
	log.waitFor(t, 1)[0].die() // the helper was killed behind our back
	log.waitFor(t, 2)
	if !p.Held() {
		t.Fatal("hold lost when the helper died")
	}
	p.Release()
	if stops := r56Stops(log.all()); len(stops) != 2 || stops[0] != 0 || stops[1] != 1 {
		t.Fatalf("stops = %v, want the dead helper left alone and its replacement stopped once", stops)
	}
}

func TestRound56ExtCookieSleepSleepPreventerNoRestartAfterRelease(t *testing.T) {
	p, log := r56Preventer(t)
	if err := p.Acquire(); err != nil {
		t.Fatal(err)
	}
	log.waitFor(t, 1)
	if err := p.Acquire(); err != nil {
		t.Fatal(err)
	}
	p.Release()
	p.Release() // the helper ends here, which wakes its watcher
	// A watcher that saw the exit must not revive anything: nothing is held.
	if got := len(log.settled(200 * time.Millisecond)); got != 1 {
		t.Fatalf("%d holders started: the helper was replaced after the release", got)
	}
	if p.Held() {
		t.Fatal("still held")
	}
}

// A helper dying in the same instant as the last release is a real race with
// two honest outcomes: the watcher either sees the reference gone and stops,
// or still sees it held and starts a replacement, which the release then
// stops. Both must leave nothing held and nothing replaced afterwards.
func TestRound56ExtCookieSleepSleepPreventerReleaseRacingHelperDeath(t *testing.T) {
	for i := 0; i < 50; i++ {
		p, log := r56Preventer(t)
		if err := p.Acquire(); err != nil {
			t.Fatal(err)
		}
		log.waitFor(t, 1)[0].die()
		p.Release()
		holders := log.settled(time.Millisecond)
		if p.Held() {
			t.Fatalf("round %d: still held", i)
		}
		for n, stops := range r56Stops(holders) {
			if n < len(holders)-1 && stops != 0 {
				t.Fatalf("round %d: replaced helper %d was stopped %d times", i, n, stops)
			}
		}
		if last := r56Stops(holders)[len(holders)-1]; last != 1 {
			t.Fatalf("round %d: final helper stopped %d times, want exactly once", i, last)
		}
		if got := len(log.all()); got > 2 {
			t.Fatalf("round %d: %d holders started for a single release", i, got)
		}
	}
}

func TestRound56ExtCookieSleepSleepPreventerRestartBudgetIsBounded(t *testing.T) {
	p, log := r56Preventer(t)
	if err := p.Acquire(); err != nil {
		t.Fatal(err)
	}
	seen := 0
	for log.awaitCount(seen+1, 300*time.Millisecond) {
		log.all()[seen].die() // a helper that dies at once, every time
		seen++
	}
	if want := sleepMaxRestarts + 1; seen != want {
		t.Fatalf("helper started %d times in one hold, want %d", seen, want)
	}
	if !p.Held() {
		t.Fatal("hold lost while the reference is still held")
	}
	p.Release() // the last helper is already dead
	if p.Held() {
		t.Fatal("still held")
	}
	// A new hold gets a fresh budget.
	if err := p.Acquire(); err != nil {
		t.Fatal(err)
	}
	log.waitFor(t, seen+1)
	p.Release()
	if got := len(log.all()); got != sleepMaxRestarts+2 {
		t.Fatalf("%d holders started in total, want %d", got, sleepMaxRestarts+2)
	}
}

func r56StartHelper(t *testing.T) (*exec.Cmd, int) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("reaping is observed through signal 0, which is unix-only")
	}
	pidFile := filepath.Join(t.TempDir(), "pid")
	cmd := exec.Command(r56SelfPath(t), "--r56-helper", pidFile)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				return cmd, pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("helper %d never reported its pid", cmd.Process.Pid)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestRound56ExtCookieSleepSleepProcessHolderStopKillsAndReaps(t *testing.T) {
	cmd, pid := r56StartHelper(t)
	var released atomic.Int32
	h := newProcessSleepHolder(cmd, func() { released.Add(1) })
	start := time.Now()
	h.stop()
	h.stop() // a second stop returns at once
	if took := time.Since(start); took > time.Second {
		t.Fatalf("stop blocked for %v: the helper was not killed", took)
	}
	if released.Load() != 1 {
		t.Fatalf("release hook ran %d times, want exactly once", released.Load())
	}
	select {
	case <-h.done():
	default:
		t.Fatal("holder not done after stop")
	}
	r56WaitReaped(t, pid) // a zombie would keep answering signal 0
}

func TestRound56ExtCookieSleepSleepProcessHolderReportsHelperExit(t *testing.T) {
	cmd, pid := r56StartHelper(t)
	h := newProcessSleepHolder(cmd, nil)
	select {
	case <-h.done():
	case <-time.After(20 * time.Second):
		t.Fatal("holder never reported the helper's exit")
	}
	r56WaitReaped(t, pid)
	start := time.Now()
	h.stop() // already gone: no panic, no waiting
	if took := time.Since(start); took > time.Second {
		t.Fatalf("stop blocked for %v on an exited helper", took)
	}
}

func TestRound56ExtCookieSleepSleepProcessHolderToleratesUnstartedCommand(t *testing.T) {
	h := newProcessSleepHolder(exec.Command("never-started"), nil)
	start := time.Now()
	h.stop()
	h.stop()
	if took := time.Since(start); took > time.Second {
		t.Fatalf("stop blocked for %v", took)
	}
}

func TestRound56ExtCookieSleepSleepPlatformHolderCommandLine(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Windows holder is a thread request, not a process")
	}
	bins := map[string]string{
		"caffeinate": "/usr/bin/caffeinate", "systemd-inhibit": "/usr/bin/systemd-inhibit", "cat": "/usr/bin/cat",
	}
	var cmd *exec.Cmd
	r56Swap(t, &externalLookPath, func(name string) (string, error) {
		if p, ok := bins[name]; ok {
			return p, nil
		}
		return "", exec.ErrNotFound
	})
	r56Swap(t, &sleepSpawn, func(c *exec.Cmd) error { cmd = c; return nil })
	h, err := sleepHolderStarter()
	if err != nil || h == nil {
		t.Fatalf("holder=%v err=%v", h, err)
	}
	var want []string
	switch runtime.GOOS {
	case "darwin":
		// -d -i: display and idle sleep only. No -s, so closing the lid still
		// sleeps. -w <own pid>: caffeinate exits on its own once the app is gone.
		want = []string{"/usr/bin/caffeinate", "-d", "-i", "-w", strconv.Itoa(os.Getpid())}
	case "linux":
		want = []string{"/usr/bin/systemd-inhibit", "--what=idle:sleep", "--mode=block", "--who=kankan", "--why=Playing media", "/usr/bin/cat"}
	default:
		t.Skip("no starter on this platform")
	}
	if got := strings.Join(cmd.Args, " "); got != strings.Join(want, " ") {
		t.Errorf("command line = %q, want %q", got, strings.Join(want, " "))
	}
	// Read through fmt: SysProcAttr has no Setpgid field on Windows.
	if !strings.Contains(fmt.Sprintf("%+v", cmd.SysProcAttr), "Setpgid:true") {
		t.Error("helper is not in a process group of its own")
	}
	if runtime.GOOS == "linux" {
		// The lock lives as long as our end of the pipe: the helper's stdin is
		// that pipe, and it hits EOF as soon as the holder is stopped.
		readEnd, ok := cmd.Stdin.(*os.File)
		if !ok {
			t.Fatalf("helper stdin is %T, want the read end of a pipe", cmd.Stdin)
		}
		defer readEnd.Close()
		h.stop()
		eof := make(chan error, 1)
		go func() {
			_, err := readEnd.Read(make([]byte, 1))
			eof <- err
		}()
		select {
		case err := <-eof:
			if err != io.EOF {
				t.Errorf("read after stop = %v, want EOF", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("our end of the pipe was left open")
		}
	}
	start := time.Now()
	h.stop()
	if took := time.Since(start); took > time.Second {
		t.Fatalf("stop blocked for %v", took)
	}
}

func TestRound56ExtCookieSleepSleepLinuxHolderSkipsWithoutSystemdInhibit(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux starter")
	}
	r56Swap(t, &externalLookPath, func(string) (string, error) { return "", exec.ErrNotFound })
	r56Swap(t, &sleepSpawn, func(*exec.Cmd) error {
		t.Fatal("nothing must be spawned without systemd-inhibit")
		return nil
	})
	h, err := sleepHolderStarter()
	if h != nil || err != nil {
		t.Fatalf("holder=%v err=%v, want both nil", h, err)
	}
}
