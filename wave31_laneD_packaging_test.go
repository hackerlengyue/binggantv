package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWave31LaneDDebDepends(t *testing.T) {
	dir := t.TempDir()
	cmd := wave15Packager(t, dir, "linux", `
WORK_DIR="$ROOT/work"
DIST_DIR="$ROOT/dist"
VERSION=1.0
BUNDLE_ID=com.example.fixture
mkdir -p "$WORK_DIR" "$DIST_DIR"
touch "$WORK_DIR/binggantv"
dpkg-deb() { cp "${@: -2:1}/DEBIAN/control" "$ROOT/control"; }
create_deb
`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create_deb: %v\n%s", err, out)
	}
	control := string(wave15Read(t, filepath.Join(dir, "control")))
	const depends = "Depends: libgtk-3-0 | libgtk-3-0t64, libwebkit2gtk-4.1-0 | libwebkit2gtk-4.0-37"
	if !strings.Contains(control, "\n"+depends+"\n") {
		t.Fatalf("missing required runtime dependencies in control file:\n%s", control)
	}
}

func TestWave31LaneDMacHelperSlices(t *testing.T) {
	const both = "x86_64 arm64"
	for _, tc := range []struct{ name, arch, ffmpeg, ffprobe, bad string }{
		{"thin arm", "arm64", "arm64", both, ""},
		{"thin intel", "amd64", both, "x86_64", ""},
		{"both universal", "universal", both, both, ""},
		{"wrong arm", "arm64", "arm64e", both, "ffmpeg"},
		{"wrong intel", "amd64", both, "arm64", "ffprobe"},
		{"thin ffmpeg", "universal", "x86_64", both, "ffmpeg"},
		{"thin ffprobe", "universal", both, "arm64", "ffprobe"},
		{"unreadable Mach-O", "universal", both, "", "ffprobe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cmd := wave15Packager(t, dir, "macos", `
FFMPEG_SRC="$ROOT/ffmpeg"
FFPROBE_SRC="$ROOT/ffprobe"
lipo() {
	[[ $# == 2 && $1 == -archs && -s "$2" ]] || return 1
	cat "$2"
}
otool() {
	printf '%s (architecture arm64):\n\t/usr/lib/libSystem.B.dylib (compatibility version 1.0.0)\n' "${@: -1}"
	printf '%s (architecture x86_64):\n\t/usr/lib/libSystem.B.dylib (compatibility version 1.0.0)\n' "${@: -1}"
}
REQUIRE_PORTABLE_BUNDLE=1
bundle_ffmpeg "$ROOT/app"
`)
			cmd.Env = append(cmd.Env, "ARCH="+tc.arch)
			wave15Write(t, filepath.Join(dir, "ffmpeg"), []byte(tc.ffmpeg), 0755)
			wave15Write(t, filepath.Join(dir, "ffprobe"), []byte(tc.ffprobe), 0755)
			out, err := cmd.CombinedOutput()
			bin := filepath.Join(dir, "app/Contents/Resources/bin")
			if tc.bad != "" {
				if err == nil || !strings.Contains(string(out), "/"+tc.bad) || !strings.Contains(string(out), "ARCH="+tc.arch) {
					t.Fatalf("expected %s validation failure, got %v\n%s", tc.bad, err, out)
				}
				if _, err := os.Stat(bin); !os.IsNotExist(err) {
					t.Fatalf("helpers staged before validation: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("bundle_ffmpeg: %v\n%s", err, out)
			}
			for name, slices := range map[string]string{"ffmpeg": tc.ffmpeg, "ffprobe": tc.ffprobe} {
				if got := string(wave15Read(t, filepath.Join(bin, name))); got != slices {
					t.Errorf("bundled %s = %q, want %q", name, got, slices)
				}
			}
		})
	}
}
