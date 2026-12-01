package player

import (
	"slices"
	"testing"

	"golang.org/x/sys/windows/registry"
)

func TestWave14C7RegistryReaderFiltersCandidatePaths(t *testing.T) {
	const vlcInstall = `SOFTWARE\VideoLAN\VLC`
	const vlcApp = `SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\vlc.exe`
	const potInstall = `SOFTWARE\DAUM\PotPlayer64`
	for _, tc := range []struct {
		name, dir, exe string
	}{
		{"UNC", `\\server\share`, `\\server\share\vlc.exe`},
		{"relative", `tools`, `tools\vlc.exe`},
		{"drive relative", `C:`, `C:vlc.exe`},
		{"parent traversal", `C:\VideoLAN/../VLC`, `C:\VideoLAN/../VLC\vlc.exe`},
		{"non-executable value", "", `C:\VideoLAN\vlc.cmd`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := func(root registry.Key, key, name string, access uint32) string {
				if root != registry.CURRENT_USER || access != registry.QUERY_VALUE|registry.WOW64_64KEY {
					return ""
				}
				switch {
				case key == vlcInstall && name == "InstallDir":
					return tc.dir
				case key == vlcApp && name == "":
					return tc.exe
				case key == potInstall && name == "ProgramPath":
					return tc.dir
				}
				return ""
			}
			for _, kind := range []ExternalPlayerKind{ExternalVLC, ExternalPotPlayer} {
				if got := windowsExternalRegistryPaths(kind, read); len(got) != 0 {
					t.Errorf("invalid %s registry paths survived: %q", kind, got)
				}
			}
		})
	}

	readValid := func(root registry.Key, key, name string, access uint32) string {
		if root != registry.LOCAL_MACHINE || access != registry.QUERY_VALUE|registry.WOW64_32KEY {
			return ""
		}
		switch {
		case key == vlcInstall && name == "InstallDir":
			return `C:\VideoLAN\VLC\`
		case key == vlcApp && name == "":
			return `D:\Apps\vlc.EXE`
		case key == potInstall && name == "ProgramPath":
			return `D:\Apps\PotPlayer.exe`
		}
		return ""
	}
	if got, want := windowsExternalRegistryPaths(ExternalVLC, readValid), []string{`C:\VideoLAN\VLC\vlc.exe`, `D:\Apps\vlc.EXE`}; !slices.Equal(got, want) {
		t.Errorf("VLC registry paths = %q, want %q", got, want)
	}
	if got := windowsExternalRegistryPaths(ExternalPotPlayer, readValid); !slices.Contains(got, `D:\Apps\PotPlayer.exe`) || !slices.Contains(got, `D:\Apps\PotPlayerMini64.exe`) {
		t.Errorf("PotPlayer registry paths omitted the installed player or launcher: %q", got)
	}
}
