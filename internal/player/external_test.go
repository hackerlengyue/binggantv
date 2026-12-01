package player

import (
	"reflect"
	"slices"
	"strings"
	"testing"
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
