package player

import (
	"errors"
	"net/url"
	"os"
	"reflect"
	"testing"
)

func TestExternalDeepLinkValidatesInnerStream(t *testing.T) {
	const stream = "https://media.example.test/live?name=a+b&token=%2B"
	escapedStream := url.QueryEscape(stream)
	for _, tt := range []struct {
		name string
		raw  string
		ok   bool
	}{
		{"VLC raw stream", "vlc://" + stream, true},
		{"VLC encoded stream", "VLC://" + escapedStream, true},
		{"IINA raw stream", "iina://weblink?url=https://media.example.test/live", true},
		{"IINA encoded stream", "iina://weblink?url=" + escapedStream, true},
		{"Infuse raw stream", "infuse://x-callback-url/play?url=https://media.example.test/live", true},
		{"Infuse encoded stream", infusePlayURL(stream), true},
		{"VLC empty", "vlc://", false},
		{"Infuse missing URL", "infuse://x-callback-url/play", false},
		{"VLC file URL", "vlc://file://media.example.test/share/clip.mp4", false},
		{"IINA file URL", "iina://weblink?url=" + url.QueryEscape("file://media.example.test/share/clip.mp4"), false},
		{"Infuse local file", infusePlayURL("file:///clip.mp4"), false},
		{"VLC UNC", `vlc://\\media.example.test\share\clip.mp4`, false},
		{"Infuse SMB URL", infusePlayURL("smb://media.example.test/share/clip.mp4"), false},
		{"IINA unsupported scheme", "iina://weblink?url=" + url.QueryEscape("about:blank"), false},
		{"VLC nested player link", "vlc://iina://weblink?url=" + escapedStream, false},
		{"VLC hostless stream", "vlc://https:///live", false},
		{"VLC raw control", "vlc://" + stream + "\r", false},
		{"IINA decoded control", "iina://weblink?url=" + url.QueryEscape(stream+"\n"), false},
		{"Infuse control in stream escape", infusePlayURL("https://media.example.test/%00"), false},
		{"IINA duplicate URL", "iina://weblink?url=" + escapedStream + "&url=" + escapedStream, false},
		{"IINA unsupported action", "iina://other?url=" + escapedStream, false},
		{"Infuse unsupported action", "infuse://x-callback-url/other?url=" + escapedStream, false},
		{"Infuse extra query key", infusePlayURL(stream) + "&extra=1", false},
		{"Infuse malformed query", infusePlayURL(stream) + "&broken=%zz", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, local, err := prepareExternalTarget(tt.raw, "windows")
			if !tt.ok {
				if err == nil || got != "" || local {
					t.Fatalf("prepareExternalTarget = (%q, %v, %v), want rejection", got, local, err)
				}
				return
			}
			if err != nil || got != tt.raw || local {
				t.Fatalf("prepareExternalTarget = (%q, %v, %v), want original remote deep link", got, local, err)
			}
		})
	}
}

func TestExternalDarwinDeepLinkMatchesSelectedPlayer(t *testing.T) {
	const stream = "https://media.example.test/live"
	for _, tt := range []struct {
		kind    ExternalPlayerKind
		link    string
		foreign string
	}{
		{ExternalVLC, "vlc://" + stream, "iina://weblink?url=" + stream},
		{ExternalIINA, "IINA://weblink?url=" + stream, infusePlayURL(stream)},
		{ExternalInfuse, infusePlayURL(stream), "vlc://" + stream},
	} {
		t.Run(string(tt.kind), func(t *testing.T) {
			env := setupExternalTestEnv(t, "darwin")
			env.runnerFn = func(_ string, args ...string) error {
				if len(args) > 1 {
					return errors.New("app unavailable by name")
				}
				return nil
			}
			if err := LaunchExternalPlayer(tt.kind, tt.foreign); err == nil || len(env.ran) != 0 {
				t.Fatalf("foreign deep link: error = %v, commands = %v, want rejection before launch", err, env.ran)
			}
			if err := LaunchExternalPlayer(tt.kind, tt.link); err != nil {
				t.Fatal(err)
			}
			want := []recordedCommand{
				{name: "open", args: []string{"-a", string(tt.kind), tt.link}},
				{name: "open", args: []string{tt.link}},
			}
			if !reflect.DeepEqual(env.ran, want) {
				t.Fatalf("matching deep link: commands = %v, want %v", env.ran, want)
			}
		})
	}
}

func TestExternalWindowsEXERequiresDriveRoot(t *testing.T) {
	const local = `C:\Program Files\VideoLAN\VLC\vlc.exe`
	for _, tt := range []struct {
		name string
		path string
	}{
		{"UNC name", `\\server\share\vlc.exe`},
		{"UNC IP", `\\192.0.2.1\share\vlc.exe`},
		{"extended UNC", `\\?\UNC\server\share\vlc.exe`},
		{"UNC forward slashes", `//server/share/vlc.exe`},
		{"drive-relative", `C:vlc.exe`},
		{"parent segment", `C:\VideoLAN\..\VLC\vlc.exe`},
		{"parent segment mixed separators", `C:\VideoLAN/../VLC\vlc.exe`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := setupExternalTestEnv(t, "windows")
			r56Swap(t, &externalWindowsRegistryPaths, func(ExternalPlayerKind) []string { return []string{tt.path, local} })
			r56Swap(t, &externalStat, func(path string) (os.FileInfo, error) {
				if path != local {
					t.Fatalf("unexpected filesystem lookup: %q", path)
				}
				return nil, nil
			})
			if isAbsoluteWindowsEXE(tt.path) {
				t.Errorf("isAbsoluteWindowsEXE accepted %q", tt.path)
			}
			if err := LaunchExternalPlayer(ExternalVLC, "https://media.example.test/live"); err != nil {
				t.Fatal(err)
			}
			if len(env.ran) != 1 || env.ran[0].name != local {
				t.Fatalf("expected VLC to launch from the local drive, commands = %v", env.ran)
			}
		})
	}
}

func TestExternalDefusesVLCPerItemOptions(t *testing.T) {
	for _, tt := range []struct {
		goos   string
		prefix string
	}{
		{"darwin", "./"},
		{"linux", "./"},
		{"windows", `.\`},
	} {
		t.Run(tt.goos, func(t *testing.T) {
			for _, arg := range []string{":sout=placeholder", ":file-logging"} {
				got, local, err := prepareExternalTarget(arg, tt.goos)
				if want := tt.prefix + arg; got != want || !local || err != nil {
					t.Errorf("prepareExternalTarget(%q) = (%q, %v, %v), want (%q, true, nil)", arg, got, local, err, want)
				}
			}
		})
	}
}
