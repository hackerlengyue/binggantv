package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRound71LinuxPortableInstallerQuotesPrefix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a Unix shell")
	}
	dir := t.TempDir()
	packager, err := os.ReadFile("scripts/package_linux.sh")
	if err != nil {
		t.Fatal(err)
	}
	generator, ok := strings.CutSuffix(string(packager), "main \"$@\"\n")
	if !ok {
		t.Fatal("could not isolate the Linux packager's launcher generator")
	}
	fixture := filepath.Join(dir, "generate.sh")
	// Generate the same desktop entry and installer that go in the portable tarball.
	generator += `write_desktop_file "$1/binggantv.desktop"` + "\n" + `write_install_script "$1/install.sh"` + "\n"
	if err := os.WriteFile(fixture, []byte(generator), 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command("bash", fixture, dir).CombinedOutput(); err != nil {
		t.Fatalf("generate installer: %v\n%s", err, output)
	}
	if err := os.WriteFile(filepath.Join(dir, "binggantv"), []byte("#!/bin/sh\nprintf '%s\\n' \"$1\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	prefix := filepath.Join(dir, `Portable & $literal 'quoted' %100 \path`)
	install := exec.Command("sh", filepath.Join(dir, "install.sh"))
	install.Env = append(os.Environ(), "PREFIX="+prefix)
	if output, err := install.CombinedOutput(); err != nil {
		t.Fatalf("install: %v\n%s", err, output)
	}
	launcher := filepath.Join(prefix, "bin", "binggantv")
	if output, err := exec.Command(launcher, "binggantv://test").CombinedOutput(); err != nil || string(output) != "binggantv://test\n" {
		t.Errorf("installed wrapper did not forward the URL: %v\n%s", err, output)
	}
	desktop, err := os.ReadFile(filepath.Join(prefix, "share", "applications", "binggantv.desktop"))
	if err != nil {
		t.Fatal(err)
	}
	desktopEscaper := strings.NewReplacer(`\`, `\\\\`, "$", `\\$`, "%", "%%")
	want := `Exec=/bin/sh "` + desktopEscaper.Replace(launcher) + `" %U`
	if !strings.Contains(string(desktop), "\n"+want+"\n") {
		t.Errorf("installed desktop entry did not quote the wrapper and preserve %%U:\n%s", desktop)
	}
}

func TestRound3LinuxFailedAppImageRemovesStaleChecksum(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	packager, err := os.ReadFile("scripts/package_linux.sh")
	if err != nil {
		t.Fatal(err)
	}
	generator, ok := strings.CutSuffix(string(packager), "main \"$@\"\n")
	if !ok {
		t.Fatal("could not isolate the Linux packager")
	}
	dir := t.TempDir()
	fixture := filepath.Join(dir, "build.sh")
	generator += `
ROOT="$1"
OUTPUT_DIR="$1/dist"
VERSION=1.2.3
ARCH=amd64
load_manifest() { :; }
build_binary() { :; }
stage_appdir() { :; }
check_bundle_closure() { :; }
create_tarball() { touch "$DIST_DIR/binggantv-$VERSION-linux-$ARCH.tar.gz"; }
create_deb() { touch "$DIST_DIR/binggantv-$VERSION-linux-$ARCH.deb"; }
appimagetool() { printf 'partial' > "$2"; return 1; }
mkdir -p "$OUTPUT_DIR"
printf 'old checksum\n' > "$OUTPUT_DIR/binggantv-$VERSION-linux-$ARCH.AppImage.sha256"
main
`
	if err := os.WriteFile(fixture, []byte(generator), 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command("bash", fixture, dir).CombinedOutput(); err != nil {
		t.Fatalf("packaging without AppImage should still succeed: %v\n%s", err, output)
	}
	for _, suffix := range []string{".AppImage", ".AppImage.sha256"} {
		path := filepath.Join(dir, "dist", "binggantv-1.2.3-linux-amd64"+suffix)
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("failed build left %s (stat: %v)", suffix, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "dist", "binggantv-1.2.3-linux-amd64.tar.gz.sha256")); err != nil {
		t.Errorf("missing portable archive checksum: %v", err)
	}
}

func TestLinuxPackagerDropsSkippedArtifacts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	packager, err := os.ReadFile("scripts/package_linux.sh")
	if err != nil {
		t.Fatal(err)
	}
	script, ok := strings.CutSuffix(string(packager), "main \"$@\"\n")
	if !ok {
		t.Fatal("could not isolate Linux packager")
	}
	dir := t.TempDir()
	stem := "binggantv-1.2.3-linux-amd64"
	suffixes := []string{".AppImage", ".AppImage.sha256", ".deb", ".deb.sha256"}
	for _, suffix := range suffixes {
		if err := os.WriteFile(filepath.Join(dir, stem+suffix), []byte("previous build"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	script += `
ROOT="$1"
OUTPUT_DIR="$1"
VERSION=1.2.3
ARCH=amd64
load_manifest() { :; }
resolve_ffmpeg_sources() { :; }
resolve_libmpv_source() { :; }
build_binary() { :; }
stage_appdir() { :; }
check_bundle_closure() { :; }
create_tarball() { touch "$DIST_DIR/binggantv-$VERSION-linux-$ARCH.tar.gz"; }
command() {
	case "$*" in '-v appimagetool'|'-v dpkg-deb') return 1 ;; esac
	builtin command "$@"
}
main
`
	fixture := filepath.Join(dir, "build.sh")
	if err := os.WriteFile(fixture, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command("bash", fixture, dir).CombinedOutput(); err != nil {
		t.Fatalf("portable build: %v\n%s", err, output)
	}
	for _, suffix := range suffixes {
		if _, err := os.Stat(filepath.Join(dir, stem+suffix)); !os.IsNotExist(err) {
			t.Errorf("skipped optional artifact %s still present: %v", suffix, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, stem+".tar.gz.sha256")); err != nil {
		t.Fatalf("portable build checksum: %v", err)
	}
}
