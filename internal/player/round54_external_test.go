package player

import (
	"errors"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
)

type recordedCommand struct {
	name string
	args []string
}

type externalTestEnv struct {
	goos     string
	homeDir  string
	homeErr  error
	statSet  map[string]bool
	lookMap  map[string]string
	envMap   map[string]string
	probeFn  func(name string, args ...string) error
	runnerFn func(name string, args ...string) error

	ran    []recordedCommand
	probed []recordedCommand
}

func setupExternalTestEnv(t *testing.T, goos string) *externalTestEnv {
	t.Helper()

	origGOOS := externalGOOS
	origStat := externalStat
	origLookPath := externalLookPath
	origHome := externalUserHomeDir
	origGetenv := externalGetenv
	origProbe := externalCommandProbe
	origRunner := externalCommandRunner

	t.Cleanup(func() {
		externalGOOS = origGOOS
		externalStat = origStat
		externalLookPath = origLookPath
		externalUserHomeDir = origHome
		externalGetenv = origGetenv
		externalCommandProbe = origProbe
		externalCommandRunner = origRunner
	})

	env := &externalTestEnv{
		goos:    goos,
		homeDir: "/Users/tester",
		statSet: make(map[string]bool),
		lookMap: make(map[string]string),
		envMap:  make(map[string]string),
	}

	externalGOOS = env.goos
	externalStat = func(path string) (os.FileInfo, error) {
		if env.statSet[path] {
			return nil, nil
		}
		return nil, os.ErrNotExist
	}
	externalLookPath = func(file string) (string, error) {
		if p, ok := env.lookMap[file]; ok {
			return p, nil
		}
		return "", errors.New("not found: " + file)
	}
	externalUserHomeDir = func() (string, error) {
		if env.homeErr != nil {
			return "", env.homeErr
		}
		return env.homeDir, nil
	}
	externalGetenv = func(key string) string {
		return env.envMap[key]
	}
	externalCommandProbe = func(name string, args ...string) error {
		env.probed = append(env.probed, recordedCommand{name: name, args: append([]string(nil), args...)})
		if env.probeFn != nil {
			return env.probeFn(name, args...)
		}
		return errors.New("probe failed")
	}
	externalCommandRunner = func(name string, args ...string) error {
		env.ran = append(env.ran, recordedCommand{name: name, args: append([]string(nil), args...)})
		if env.runnerFn != nil {
			return env.runnerFn(name, args...)
		}
		return nil
	}

	return env
}

func TestRound54ExternalDarwinDiscoveryAndFallbacks(t *testing.T) {
	cases := []struct {
		name     string
		kind     ExternalPlayerKind
		appName  string
		bundle   string
		deepLink func(string) string
	}{
		{
			name:    "IINA",
			kind:    ExternalIINA,
			appName: "IINA",
			bundle:  "IINA.app",
			deepLink: func(u string) string {
				return "iina://weblink?url=" + url.QueryEscape(u)
			},
		},
		{
			name:    "VLC",
			kind:    ExternalVLC,
			appName: "VLC",
			bundle:  "VLC.app",
			deepLink: func(u string) string {
				return "vlc://" + u
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/system Applications bundle", func(t *testing.T) {
			env := setupExternalTestEnv(t, "darwin")
			env.statSet["/Applications/"+tc.bundle] = true
			env.statSet["/Users/tester/Applications/"+tc.bundle] = true

			if err := LaunchExternalPlayer(tc.kind, "https://stream.example/live.m3u8"); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			want := []recordedCommand{{
				name: "open",
				args: []string{"-a", "/Applications/" + tc.bundle, "https://stream.example/live.m3u8"},
			}}
			if !reflect.DeepEqual(env.ran, want) {
				t.Fatalf("ran = %#v, want %#v", env.ran, want)
			}
		})

		t.Run(tc.name+"/user Applications bundle", func(t *testing.T) {
			env := setupExternalTestEnv(t, "darwin")
			env.homeDir = "/Users/alice/"
			env.statSet["/Users/alice/Applications/"+tc.bundle] = true

			if err := LaunchExternalPlayer(tc.kind, "https://stream.example/live.m3u8"); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			want := []recordedCommand{{
				name: "open",
				args: []string{"-a", "/Users/alice/Applications/" + tc.bundle, "https://stream.example/live.m3u8"},
			}}
			if !reflect.DeepEqual(env.ran, want) {
				t.Fatalf("ran = %#v, want %#v", env.ran, want)
			}
		})

		t.Run(tc.name+"/open -a fallback succeeds when bundle absent", func(t *testing.T) {
			env := setupExternalTestEnv(t, "darwin")

			if err := LaunchExternalPlayer(tc.kind, "https://stream.example/live.m3u8"); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			want := []recordedCommand{{
				name: "open",
				args: []string{"-a", tc.appName, "https://stream.example/live.m3u8"},
			}}
			if !reflect.DeepEqual(env.ran, want) {
				t.Fatalf("ran = %#v, want %#v", env.ran, want)
			}
		})

		t.Run(tc.name+"/remote deep-link fallback when open -a fails", func(t *testing.T) {
			env := setupExternalTestEnv(t, "darwin")
			env.runnerFn = func(name string, args ...string) error {
				if len(args) > 0 && args[0] == "-a" {
					return errors.New("Unable to find application")
				}
				return nil
			}

			remoteURL := "https://stream.example/live.m3u8?token=abc&hd=1"
			if err := LaunchExternalPlayer(tc.kind, "  "+remoteURL+"  "); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			want := []recordedCommand{
				{name: "open", args: []string{"-a", tc.appName, remoteURL}},
				{name: "open", args: []string{tc.deepLink(remoteURL)}},
			}
			if !reflect.DeepEqual(env.ran, want) {
				t.Fatalf("ran = %#v, want %#v", env.ran, want)
			}
		})

		t.Run(tc.name+"/local filesystem path refuses deep-link fallback", func(t *testing.T) {
			env := setupExternalTestEnv(t, "darwin")
			env.runnerFn = func(name string, args ...string) error {
				return errors.New("Unable to find application")
			}

			err := LaunchExternalPlayer(tc.kind, "/Users/tester/Movies/clip.mp4")
			if err == nil {
				t.Fatal("expected error for local path when app is not installed")
			}
			if !strings.Contains(err.Error(), "未安装 "+tc.appName) {
				t.Fatalf("expected clear Chinese not-installed error, got: %v", err)
			}
			want := []recordedCommand{{
				name: "open",
				args: []string{"-a", tc.appName, "/Users/tester/Movies/clip.mp4"},
			}}
			if !reflect.DeepEqual(env.ran, want) {
				t.Fatalf("expected only open -a attempt with no deep-link fallback, ran = %#v", env.ran)
			}
		})

		t.Run(tc.name+"/file URL refuses deep-link fallback and converts to local path", func(t *testing.T) {
			env := setupExternalTestEnv(t, "darwin")
			env.runnerFn = func(name string, args ...string) error {
				return errors.New("Unable to find application")
			}

			err := LaunchExternalPlayer(tc.kind, "file:///Users/tester/Movies/my%20clip%20.mp4")
			if err == nil {
				t.Fatal("expected error for file:// URL when app is not installed")
			}
			if !strings.Contains(err.Error(), "未安装 "+tc.appName) {
				t.Fatalf("expected clear Chinese not-installed error, got: %v", err)
			}
			want := []recordedCommand{{
				name: "open",
				args: []string{"-a", tc.appName, "/Users/tester/Movies/my clip .mp4"},
			}}
			if !reflect.DeepEqual(env.ran, want) {
				t.Fatalf("expected converted local path and no deep-link fallback, ran = %#v", env.ran)
			}
		})
	}
}

func TestRound54ExternalLocalTrailingSpaceAndRemoteTrim(t *testing.T) {
	t.Run("local path preserves leading and trailing spaces verbatim", func(t *testing.T) {
		env := setupExternalTestEnv(t, "darwin")
		env.statSet["/Applications/IINA.app"] = true

		localPaths := []string{
			"/Users/tester/Movies/clip ",
			"/Users/tester/Movies/clip .mp4 ",
			" /Users/tester/Movies/leading and trailing ",
		}
		for _, p := range localPaths {
			env.ran = nil
			if err := LaunchExternalPlayer(ExternalIINA, p); err != nil {
				t.Fatalf("LaunchExternalPlayer(%q) error: %v", p, err)
			}
			if len(env.ran) != 1 || len(env.ran[0].args) != 3 || env.ran[0].args[2] != p {
				t.Fatalf("path %q was altered: ran = %#v", p, env.ran)
			}
		}
	})

	t.Run("file URL preserves trailing space in both raw and percent-encoded forms", func(t *testing.T) {
		env := setupExternalTestEnv(t, "darwin")
		env.statSet["/Applications/VLC.app"] = true

		cases := []struct {
			input string
			want  string
		}{
			{"file:///Users/tester/Movies/clip ", "/Users/tester/Movies/clip "},
			{"file:///Users/tester/Movies/clip%20", "/Users/tester/Movies/clip "},
			{"file://localhost/Users/tester/Movies/demo%20.mkv", "/Users/tester/Movies/demo .mkv"},
		}
		for _, tc := range cases {
			env.ran = nil
			if err := LaunchExternalPlayer(ExternalVLC, tc.input); err != nil {
				t.Fatalf("LaunchExternalPlayer(%q) error: %v", tc.input, err)
			}
			if len(env.ran) != 1 || env.ran[0].args[2] != tc.want {
				t.Fatalf("input %q -> got %#v, want target %q", tc.input, env.ran, tc.want)
			}
		}
	})

	t.Run("remote stream URLs trim surrounding spaces and reject control bytes", func(t *testing.T) {
		env := setupExternalTestEnv(t, "darwin")
		env.statSet["/Applications/VLC.app"] = true

		remotes := []string{
			"http://live.example/1.m3u8",
			"https://live.example/2.m3u8",
			"rtsp://cam.example:554/stream",
			"rtsps://cam.example:322/stream",
			"rtmp://push.example/live/ch1",
			"rtmps://push.example/live/ch1",
			"udp://@239.0.0.1:1234",
			"rtp://239.0.0.1:5004",
			"mms://legacy.example/channel",
			"mmsh://legacy.example/channel",
			"mmst://legacy.example/channel",
			"srt://ingest.example:9000?streamid=live",
		}
		for _, u := range remotes {
			env.ran = nil
			if err := LaunchExternalPlayer(ExternalVLC, "  "+u+"  "); err != nil {
				t.Fatalf("LaunchExternalPlayer(%q) error: %v", u, err)
			}
			if len(env.ran) != 1 || env.ran[0].args[2] != u {
				t.Fatalf("remote %q -> got %#v, want %q", u, env.ran, u)
			}
			for _, bad := range []string{"\t" + u, u + "\n", "\r" + u + "\r\n", "\x00" + u} {
				env.ran = nil
				if err := LaunchExternalPlayer(ExternalVLC, bad); err == nil {
					t.Fatalf("LaunchExternalPlayer(%q) unexpectedly accepted control bytes", bad)
				}
				if len(env.ran) != 0 {
					t.Fatalf("LaunchExternalPlayer(%q) launched command despite control bytes: %#v", bad, env.ran)
				}
			}
		}
	})
}

func TestRound54ExternalWindowsVLCDiscoveryAndFileURL(t *testing.T) {
	t.Run("PATH vlc.exe discovery", func(t *testing.T) {
		env := setupExternalTestEnv(t, "windows")
		env.lookMap["vlc.exe"] = `D:\Tools\VLC\vlc.exe`

		if err := LaunchExternalPlayer(ExternalVLC, "file:///C:/Videos/my%20clip%20.mp4"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []recordedCommand{{
			name: `D:\Tools\VLC\vlc.exe`,
			args: []string{`C:\Videos\my clip .mp4`},
		}}
		if !reflect.DeepEqual(env.ran, want) {
			t.Fatalf("ran = %#v, want %#v", env.ran, want)
		}
	})

	t.Run("ProgramFiles discovery with file URL trailing space", func(t *testing.T) {
		env := setupExternalTestEnv(t, "windows")
		env.envMap["ProgramFiles"] = `D:\Program Files`
		env.statSet[`D:\Program Files\VideoLAN\VLC\vlc.exe`] = true

		if err := LaunchExternalPlayer(ExternalVLC, "file:///C:/Users/Alice/Movies/clip "); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []recordedCommand{{
			name: `D:\Program Files\VideoLAN\VLC\vlc.exe`,
			args: []string{`C:\Users\Alice\Movies\clip `},
		}}
		if !reflect.DeepEqual(env.ran, want) {
			t.Fatalf("ran = %#v, want %#v", env.ran, want)
		}
	})

	t.Run("ProgramFiles(x86) discovery", func(t *testing.T) {
		env := setupExternalTestEnv(t, "windows")
		env.envMap["ProgramFiles"] = `C:\Program Files`
		env.envMap["ProgramFiles(x86)"] = `E:\Program Files (x86)`
		env.statSet[`E:\Program Files (x86)\VideoLAN\VLC\vlc.exe`] = true

		if err := LaunchExternalPlayer(ExternalVLC, "file://localhost/D:/Media/test.mkv"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []recordedCommand{{
			name: `E:\Program Files (x86)\VideoLAN\VLC\vlc.exe`,
			args: []string{`D:\Media\test.mkv`},
		}}
		if !reflect.DeepEqual(env.ran, want) {
			t.Fatalf("ran = %#v, want %#v", env.ran, want)
		}
	})

	t.Run("LOCALAPPDATA discovery", func(t *testing.T) {
		env := setupExternalTestEnv(t, "windows")
		env.envMap["LOCALAPPDATA"] = `C:\Users\Alice\AppData\Local`
		env.statSet[`C:\Users\Alice\AppData\Local\Programs\VideoLAN\VLC\vlc.exe`] = true

		if err := LaunchExternalPlayer(ExternalVLC, "file://nas/share/movie.mp4"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []recordedCommand{{
			name: `C:\Users\Alice\AppData\Local\Programs\VideoLAN\VLC\vlc.exe`,
			args: []string{`\\nas\share\movie.mp4`},
		}}
		if !reflect.DeepEqual(env.ran, want) {
			t.Fatalf("ran = %#v, want %#v", env.ran, want)
		}
	})

	t.Run("hardcoded C drive fallback when env vars unset", func(t *testing.T) {
		env := setupExternalTestEnv(t, "windows")
		env.statSet[`C:\Program Files (x86)\VideoLAN\VLC\vlc.exe`] = true

		if err := LaunchExternalPlayer(ExternalVLC, `C:\Videos\demo .mp4 `); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []recordedCommand{{
			name: `C:\Program Files (x86)\VideoLAN\VLC\vlc.exe`,
			args: []string{`C:\Videos\demo .mp4 `},
		}}
		if !reflect.DeepEqual(env.ran, want) {
			t.Fatalf("ran = %#v, want %#v", env.ran, want)
		}
	})

	t.Run("VLC missing on Windows returns clear error", func(t *testing.T) {
		setupExternalTestEnv(t, "windows")
		err := LaunchExternalPlayer(ExternalVLC, "https://stream.example/live.m3u8")
		if err == nil || !strings.Contains(err.Error(), "未安装 VLC") {
			t.Fatalf("expected VLC not installed error, got: %v", err)
		}
	})
}

func TestRound54ExternalLinuxPathAndFlatpakVLC(t *testing.T) {
	t.Run("PATH vlc preferred over flatpak", func(t *testing.T) {
		env := setupExternalTestEnv(t, "linux")
		env.lookMap["vlc"] = "/usr/bin/vlc"
		env.lookMap["flatpak"] = "/usr/bin/flatpak"

		if err := LaunchExternalPlayer(ExternalVLC, "file:///home/user/video%20.mp4"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []recordedCommand{{
			name: "/usr/bin/vlc",
			args: []string{"/home/user/video .mp4"},
		}}
		if !reflect.DeepEqual(env.ran, want) {
			t.Fatalf("ran = %#v, want %#v", env.ran, want)
		}
		if len(env.probed) != 0 {
			t.Fatalf("expected flatpak probe not to run when vlc is in PATH, probed = %#v", env.probed)
		}
	})

	t.Run("Flatpak fallback launches org.videolan.VLC when installed", func(t *testing.T) {
		env := setupExternalTestEnv(t, "linux")
		env.lookMap["flatpak"] = "/usr/bin/flatpak"
		env.probeFn = func(name string, args ...string) error {
			return nil
		}

		if err := LaunchExternalPlayer(ExternalVLC, "/home/user/movie "); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantProbe := []recordedCommand{{
			name: "/usr/bin/flatpak",
			args: []string{"info", "org.videolan.VLC"},
		}}
		if !reflect.DeepEqual(env.probed, wantProbe) {
			t.Fatalf("probed = %#v, want %#v", env.probed, wantProbe)
		}
		wantRan := []recordedCommand{{
			name: "/usr/bin/flatpak",
			args: []string{"run", "org.videolan.VLC", "/home/user/movie "},
		}}
		if !reflect.DeepEqual(env.ran, wantRan) {
			t.Fatalf("ran = %#v, want %#v", env.ran, wantRan)
		}
	})

	t.Run("Flatpak installed without VLC app returns not-installed error", func(t *testing.T) {
		env := setupExternalTestEnv(t, "linux")
		env.lookMap["flatpak"] = "/usr/bin/flatpak"
		env.probeFn = func(name string, args ...string) error {
			return errors.New("error: org.videolan.VLC not installed")
		}

		err := LaunchExternalPlayer(ExternalVLC, "https://stream.example/live.m3u8")
		if err == nil || !strings.Contains(err.Error(), "未安装 VLC") {
			t.Fatalf("expected VLC not installed error, got: %v", err)
		}
		if len(env.ran) != 0 {
			t.Fatalf("expected no launch when flatpak VLC is absent, ran = %#v", env.ran)
		}
	})

	t.Run("Linux missing both vlc and flatpak returns not-installed error", func(t *testing.T) {
		env := setupExternalTestEnv(t, "linux")

		err := LaunchExternalPlayer(ExternalVLC, "https://stream.example/live.m3u8")
		if err == nil || !strings.Contains(err.Error(), "未安装 VLC") {
			t.Fatalf("expected VLC not installed error, got: %v", err)
		}
		if len(env.probed) != 0 || len(env.ran) != 0 {
			t.Fatalf("unexpected probe/run calls: probed=%#v ran=%#v", env.probed, env.ran)
		}
	})
}

func TestRound54ExternalErrorHandling(t *testing.T) {
	t.Run("empty and whitespace-only URLs rejected", func(t *testing.T) {
		setupExternalTestEnv(t, "darwin")
		for _, bad := range []string{"", " ", "\t\r\n"} {
			err := LaunchExternalPlayer(ExternalIINA, bad)
			if err == nil || !strings.Contains(err.Error(), "当前没有可播放的流地址") {
				t.Fatalf("LaunchExternalPlayer(%q) = %v, want empty URL error", bad, err)
			}
		}
	})

	t.Run("unsupported external player kind rejected", func(t *testing.T) {
		setupExternalTestEnv(t, "darwin")
		err := LaunchExternalPlayer(ExternalPlayerKind("MPV"), "https://stream.example/live.m3u8")
		if err == nil || !strings.Contains(err.Error(), "不支持的外部播放器") {
			t.Fatalf("expected unsupported player error, got: %v", err)
		}
	})

	t.Run("IINA missing on Linux returns clear error", func(t *testing.T) {
		setupExternalTestEnv(t, "linux")
		err := LaunchExternalPlayer(ExternalIINA, "https://stream.example/live.m3u8")
		if err == nil || !strings.Contains(err.Error(), "未安装 IINA") {
			t.Fatalf("expected IINA not installed error, got: %v", err)
		}
	})
}
