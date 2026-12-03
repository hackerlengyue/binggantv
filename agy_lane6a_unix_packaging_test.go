package main

// Lane 6A: Unix packaging portability checks.
//
//   - package_macos.sh check_native_links() must inspect every Mach-O slice
//     (otool -arch all), fail closed without otool when
//     REQUIRE_PORTABLE_BUNDLE=1, and die on issues in strict mode while still
//     only warning otherwise. A nonzero otool exit status is an inspection
//     failure, not a clean binary. @rpath dependencies count as bundled only
//     when dyld's LC_RPATH resolution finds the complete suffix inside the app
//     bundle; a same-named file elsewhere in the bundle is not a match.
//   - package_macos.sh canonical_path() resolves symlinks physically, the way
//     dyld does, so a ".." after a symlink cannot collapse lexically back
//     inside the bundle and accept a decoy, and only a regular file counts as
//     a bundled library.
//   - package_macos.sh check_portability() shares that parser, so dependency
//     paths containing spaces survive in full instead of being cut at the
//     first space.
//   - package_linux.sh resolve_libmpv_source() must reject non-ELF, ELF32,
//     big-endian, wrong-architecture, truncated and non-shared-object (ET_EXEC
//     or ET_REL) LIBMPV_SO files by reading the ELF header itself, without
//     readelf and independent of the locale.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	elfpkg "debug/elf"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

// agyLane6AFixture copies a packager script without its final `main "$@"`
// invocation, so a test can source the function definitions and call one.
func agyLane6AFixture(t *testing.T, name string) (root, script string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("scripts", name))
	if err != nil {
		t.Fatalf("read scripts/%s: %v", name, err)
	}
	definitions, ok := strings.CutSuffix(string(raw), "main \"$@\"\n")
	if !ok {
		t.Fatalf("scripts/%s: could not isolate the function definitions", name)
	}
	root = t.TempDir()
	scripts := filepath.Join(root, "scripts")
	if err := os.Mkdir(scripts, 0700); err != nil {
		t.Fatal(err)
	}
	script = filepath.Join(scripts, name)
	if err := os.WriteFile(script, []byte(definitions), 0600); err != nil {
		t.Fatal(err)
	}
	return root, script
}

// agyLane6ARun sources the fixture and runs body with the given environment.
func agyLane6ARun(t *testing.T, root, script, body string, env ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", "-c", "source \"$1\"\n"+body, "bash", script)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), append([]string{"LC_ALL=C"}, env...)...)
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	err := cmd.Run()
	return output.String(), err
}

// agyLane6ARestrictedPATH builds a PATH holding only the named system tools,
// which hides tools that must not be found (otool or readelf on some hosts).
func agyLane6ARestrictedPATH(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range names {
		target, err := exec.LookPath(name)
		if err != nil {
			t.Fatalf("%s is required by the packager fixture: %v", name, err)
		}
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// agyLane6AOtoolStub renders a stub otool that answers `-arch all -L` and
// `-arch all -l` for the named target file and rejects every other call. The
// listings must end with a newline so the heredocs close correctly.
func agyLane6AOtoolStub(target, listing, rpaths string) string {
	return `#!/usr/bin/env bash
if [[ "$1" != "-arch" || "$2" != "all" || -z "${4:-}" ]]; then
	printf 'unexpected otool invocation: %s\n' "$*" >&2
	exit 9
fi
if [[ "$(basename "$4")" != "` + target + `" ]]; then
	exit 0
fi
case "$3" in
-L)
	cat <<'AGY_LANE6A_OTOOL'
` + listing + `AGY_LANE6A_OTOOL
	;;
-l)
	cat <<'AGY_LANE6A_RPATHS'
` + rpaths + `AGY_LANE6A_RPATHS
	;;
*)
	printf 'unexpected otool invocation: %s\n' "$*" >&2
	exit 9
	;;
esac
`
}

// agyLane6AWriteOtool installs the stub otool rendering listing and rpaths for
// one file and returns the directory to prepend to PATH.
func agyLane6AWriteOtool(t *testing.T, root, target, listing, rpaths string) string {
	t.Helper()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	stub := agyLane6AOtoolStub(target, listing, rpaths)
	if err := os.WriteFile(filepath.Join(bin, "otool"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	return bin
}

// agyLane6AWriteFailingOtool installs a stub otool that always fails the way a
// real otool does on an unreadable or malformed file.
func agyLane6AWriteFailingOtool(t *testing.T, root string) string {
	t.Helper()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	stub := `#!/usr/bin/env bash
printf 'error: otool cannot inspect this file\n' >&2
exit 4
`
	if err := os.WriteFile(filepath.Join(bin, "otool"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	return bin
}

// agyLane6AWriteOtoolFailingL installs a stub otool that answers
// `-arch all -L` for the target file but fails `-arch all -l`, the way a real
// otool does on a malformed load-command table.
func agyLane6AWriteOtoolFailingL(t *testing.T, root, target, listing string) string {
	t.Helper()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	stub := `#!/usr/bin/env bash
if [[ "$1" != "-arch" || "$2" != "all" || -z "${4:-}" ]]; then
	printf 'unexpected otool invocation: %s\n' "$*" >&2
	exit 9
fi
if [[ "$(basename "$4")" != "` + target + `" ]]; then
	exit 0
fi
case "$3" in
-L)
	cat <<'AGY_LANE6A_OTOOL'
` + listing + `AGY_LANE6A_OTOOL
	;;
-l)
	printf 'error: otool cannot read the load commands\n' >&2
	exit 4
	;;
*)
	printf 'unexpected otool invocation: %s\n' "$*" >&2
	exit 9
	;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "otool"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	return bin
}

// agyLane6AListing renders an `otool -L` listing for libprobe.dylib with the
// given dependencies followed by the usual system library.
func agyLane6AListing(deps ...string) string {
	var b strings.Builder
	b.WriteString("libprobe.dylib (architecture arm64):\n")
	for _, dep := range deps {
		fmt.Fprintf(&b, "\t%s (compatibility version 1.0.0, current version 1.0.0)\n", dep)
	}
	b.WriteString("\t/usr/lib/libSystem.B.dylib (compatibility version 1.0.0, current version 1359.40.3)\n")
	return b.String()
}

// agyLane6ARPaths renders an `otool -l` listing for libprobe.dylib carrying
// the given LC_RPATH entries.
func agyLane6ARPaths(rpaths ...string) string {
	var b strings.Builder
	b.WriteString("libprobe.dylib (architecture arm64):\n")
	for i, rpath := range rpaths {
		fmt.Fprintf(&b, "Load command %d\n          cmd LC_RPATH\n      cmdsize 40\n         path %s (offset 12)\n", i+10, rpath)
	}
	return b.String()
}

// agyLane6ASlice describes one architecture slice of a fixture Mach-O file.
// An empty arch renders a thin header with no "(architecture ...)" suffix.
// noisePath, when set, is emitted as a "path ... (offset ...)" line under
// LC_LOAD_DYLINKER: only LC_RPATH's own path lines are runpaths.
type agyLane6ASlice struct {
	arch      string
	deps      []string
	rpaths    []string
	noisePath string
}

// agyLane6AWriteSliceHeader writes the unindented header otool prints before
// the dependencies or load commands of one architecture slice.
func agyLane6AWriteSliceHeader(b *strings.Builder, arch string) {
	b.WriteString("libprobe.dylib")
	if arch != "" {
		fmt.Fprintf(b, " (architecture %s)", arch)
	}
	b.WriteString(":\n")
}

// agyLane6AListingSlices renders an `otool -L` listing for the given slices,
// each ending with the usual system library.
func agyLane6AListingSlices(slices ...agyLane6ASlice) string {
	var b strings.Builder
	for _, slice := range slices {
		agyLane6AWriteSliceHeader(&b, slice.arch)
		for _, dep := range slice.deps {
			fmt.Fprintf(&b, "\t%s (compatibility version 1.0.0, current version 1.0.0)\n", dep)
		}
		b.WriteString("\t/usr/lib/libSystem.B.dylib (compatibility version 1.0.0, current version 1359.40.3)\n")
	}
	return b.String()
}

// agyLane6ARPathsSlices renders an `otool -l` listing for the given slices.
// Every slice also carries an LC_ID_DYLIB "name ... (offset ...)" line, and a
// slice's noisePath is emitted as a "path ... (offset ...)" line under
// LC_LOAD_DYLINKER; neither is a runpath, so a parser that does not pin itself
// to cmd LC_RPATH would wrongly accept them.
func agyLane6ARPathsSlices(slices ...agyLane6ASlice) string {
	var b strings.Builder
	for _, slice := range slices {
		agyLane6AWriteSliceHeader(&b, slice.arch)
		b.WriteString("Load command 1\n          cmd LC_ID_DYLIB\n      cmdsize 48\n" +
			"         name @loader_path (offset 24)\n")
		if slice.noisePath != "" {
			fmt.Fprintf(&b, "Load command 2\n          cmd LC_LOAD_DYLINKER\n      cmdsize 32\n         path %s (offset 12)\n", slice.noisePath)
		}
		for i, rpath := range slice.rpaths {
			fmt.Fprintf(&b, "Load command %d\n          cmd LC_RPATH\n      cmdsize 40\n         path %s (offset 12)\n", i+10, rpath)
		}
	}
	return b.String()
}

// agyLane6AMode returns the mode label and REQUIRE_PORTABLE_BUNDLE value.
func agyLane6AMode(strict bool) (string, string) {
	if strict {
		return "strict", "1"
	}
	return "warn", "0"
}

func TestAgyLane6AMacCheckNativeLinksUniversalAndPortableMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	// Only the second (x86_64) slice links the Homebrew library, so the
	// dependency is invisible to a host-slice-only scan.
	universalSlices := `libprobe.dylib (architecture arm64):
	@rpath/libdep.dylib (compatibility version 1.0.0, current version 1.0.0)
	/usr/lib/libSystem.B.dylib (compatibility version 1.0.0, current version 1319.100.3)
libprobe.dylib (architecture x86_64):
	/usr/lib/libSystem.B.dylib (compatibility version 1.0.0, current version 1319.100.3)
	/opt/homebrew/lib/libfoo.dylib (compatibility version 1.0.0, current version 1.0.0)
`
	missingRPath := `libprobe.dylib (architecture arm64):
	@rpath/libmissing.dylib (compatibility version 1.0.0, current version 1.0.0)
	/usr/lib/libSystem.B.dylib (compatibility version 1.0.0, current version 1319.100.3)
`
	frameworkRPaths := "libprobe.dylib (architecture arm64):\n" +
		"Load command 10\n          cmd LC_RPATH\n      cmdsize 40\n" +
		"         path @loader_path/../Frameworks (offset 12)\n"
	for _, tc := range []struct {
		name     string
		listing  string
		rpaths   string
		bundled  []string
		wantDep  string
		wantWarn string
	}{
		{
			name:     "universal-non-system-slice",
			listing:  universalSlices,
			rpaths:   frameworkRPaths,
			bundled:  []string{"libdep.dylib"},
			wantDep:  "/opt/homebrew/lib/libfoo.dylib",
			wantWarn: "outside the bundle",
		},
		{
			name:     "unbundled-rpath",
			listing:  missingRPath,
			rpaths:   frameworkRPaths,
			wantDep:  "@rpath/libmissing.dylib",
			wantWarn: "not bundled in Contents/Frameworks",
		},
	} {
		for _, strict := range []bool{true, false} {
			mode, strictValue := agyLane6AMode(strict)
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				root, script := agyLane6AFixture(t, "package_macos.sh")
				frameworks := filepath.Join(root, "Fixture.app", "Contents", "Frameworks")
				if err := os.MkdirAll(frameworks, 0700); err != nil {
					t.Fatal(err)
				}
				for _, name := range append([]string{"libprobe.dylib"}, tc.bundled...) {
					if err := os.WriteFile(filepath.Join(frameworks, name), []byte("fixture"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				bin := agyLane6AWriteOtool(t, root, "libprobe.dylib", tc.listing, tc.rpaths)
				output, err := agyLane6ARun(t, root, script,
					`check_native_links "$ROOT/Fixture.app/Contents/Frameworks"`,
					"REQUIRE_PORTABLE_BUNDLE="+strictValue,
					"PATH="+bin+":"+os.Getenv("PATH"))
				if !strings.Contains(output, tc.wantDep) {
					t.Fatalf("dependency %s was not reported:\n%s", tc.wantDep, output)
				}
				if strings.Contains(output, "compatibility version") {
					t.Errorf("otool's version suffix must be stripped from dependency paths:\n%s", output)
				}
				if strings.Contains(output, "outside the bundle: libprobe.dylib") {
					t.Errorf("slice headers must not be reported as dependencies:\n%s", output)
				}
				if strict {
					if err == nil {
						t.Fatalf("REQUIRE_PORTABLE_BUNDLE=1 must fail on a portability issue:\n%s", output)
					}
					if !strings.Contains(output, "portability") {
						t.Errorf("strict failure should explain the portability issue:\n%s", output)
					}
					return
				}
				if err != nil {
					t.Fatalf("REQUIRE_PORTABLE_BUNDLE=0 must only warn: %v\n%s", err, output)
				}
				if !strings.Contains(output, "warning:") || !strings.Contains(output, tc.wantWarn) {
					t.Errorf("expected a warning mentioning %q:\n%s", tc.wantWarn, output)
				}
			})
		}
	}

	for _, strict := range []bool{true, false} {
		mode, strictValue := agyLane6AMode(strict)
		t.Run("otool-missing/"+mode, func(t *testing.T) {
			root, script := agyLane6AFixture(t, "package_macos.sh")
			frameworks := filepath.Join(root, "Fixture.app", "Contents", "Frameworks")
			if err := os.MkdirAll(frameworks, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(frameworks, "libprobe.dylib"), []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			path := agyLane6ARestrictedPATH(t, "dirname")
			output, err := agyLane6ARun(t, root, script,
				`check_native_links "$ROOT/Fixture.app/Contents/Frameworks"`,
				"REQUIRE_PORTABLE_BUNDLE="+strictValue,
				"PATH="+path)
			if !strict {
				if err != nil {
					t.Fatalf("without otool a non-strict check must be skipped: %v\n%s", err, output)
				}
				return
			}
			if err == nil || !strings.Contains(output, "otool") {
				t.Fatalf("REQUIRE_PORTABLE_BUNDLE=1 without otool must fail closed: %v\n%s", err, output)
			}
		})
	}
}

// TestAgyLane6AMacOtoolFailureFailsClosed covers finding 1: a nonzero otool
// exit status must never read as "no dependencies".
func TestAgyLane6AMacOtoolFailureFailsClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	cases := []struct {
		name string
		dir  string
		file string
		body string
	}{
		{
			name: "check_native_links",
			dir:  filepath.Join("Fixture.app", "Contents", "Frameworks"),
			file: "libprobe.dylib",
			body: `check_native_links "$ROOT/Fixture.app/Contents/Frameworks"`,
		},
		{
			name: "check_portability",
			dir:  "bundle",
			file: "ffmpeg",
			body: `check_portability "$ROOT/bundle/ffmpeg"`,
		},
	}
	for _, tc := range cases {
		for _, strict := range []bool{false, true} {
			mode, strictValue := agyLane6AMode(strict)
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				root, script := agyLane6AFixture(t, "package_macos.sh")
				dir := filepath.Join(root, tc.dir)
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, tc.file), []byte("fixture"), 0600); err != nil {
					t.Fatal(err)
				}
				bin := agyLane6AWriteFailingOtool(t, root)
				output, err := agyLane6ARun(t, root, script, tc.body,
					"REQUIRE_PORTABLE_BUNDLE="+strictValue,
					"PATH="+bin+":"+os.Getenv("PATH"))
				if !strings.Contains(output, "otool failed") {
					t.Errorf("a nonzero otool exit must be reported, not ignored:\n%s", output)
				}
				if strict {
					if err == nil {
						t.Fatalf("REQUIRE_PORTABLE_BUNDLE=1 must fail closed when otool fails:\n%s", output)
					}
					return
				}
				if err != nil {
					t.Fatalf("REQUIRE_PORTABLE_BUNDLE=0 must only warn when otool fails: %v\n%s", err, output)
				}
				if !strings.Contains(output, "warning:") {
					t.Errorf("expected a warning when otool fails:\n%s", output)
				}
			})
		}
	}
}

// TestAgyLane6AMacRPathResolution covers finding 2: @rpath dependencies are
// resolved through the binary's LC_RPATH entries and must land inside the app
// bundle; a same-named file anywhere else is not bundled.
func TestAgyLane6AMacRPathResolution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	for _, tc := range []struct {
		name    string
		listing string
		rpaths  string
		// files are paths relative to the fixture root; the first is always
		// the probe dylib in Contents/Frameworks.
		files   []string
		wantDep string
	}{
		{
			name:    "same-named-file-elsewhere-in-bundle",
			listing: agyLane6AListing("@rpath/libmissing.dylib"),
			rpaths:  agyLane6ARPaths("@loader_path/../Frameworks"),
			files:   []string{"Fixture.app/Contents/Frameworks/Other.framework/Versions/A/libmissing.dylib"},
			wantDep: "@rpath/libmissing.dylib",
		},
		{
			name:    "runpath-resolution-succeeds",
			listing: agyLane6AListing("@rpath/libdep.dylib"),
			rpaths:  agyLane6ARPaths("@loader_path/../Frameworks/Libs"),
			files:   []string{"Fixture.app/Contents/Frameworks/Libs/libdep.dylib"},
		},
		{
			name:    "plain-loader-path-resolution-succeeds",
			listing: agyLane6AListing("@rpath/libdep.dylib"),
			rpaths:  agyLane6ARPaths("@loader_path"),
			files:   []string{"Fixture.app/Contents/Frameworks/libdep.dylib"},
		},
		{
			name:    "executable-path-resolution-succeeds",
			listing: agyLane6AListing("@rpath/libdep.dylib"),
			rpaths:  agyLane6ARPaths("@executable_path/../Frameworks/Libs"),
			files: []string{
				"Fixture.app/Contents/MacOS/Fixture",
				"Fixture.app/Contents/Frameworks/Libs/libdep.dylib",
			},
		},
		{
			name:    "runpath-escaping-the-bundle-is-rejected",
			listing: agyLane6AListing("@rpath/libescape.dylib"),
			rpaths:  agyLane6ARPaths("@loader_path/../../../outside"),
			files:   []string{"outside/libescape.dylib"},
			wantDep: "@rpath/libescape.dylib",
		},
		{
			name:    "suffix-traversal-is-rejected",
			listing: agyLane6AListing("@rpath/../../../outside/libescape.dylib"),
			files:   []string{"outside/libescape.dylib"},
			wantDep: "@rpath/../../../outside/libescape.dylib",
		},
	} {
		for _, strict := range []bool{false, true} {
			mode, strictValue := agyLane6AMode(strict)
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				root, script := agyLane6AFixture(t, "package_macos.sh")
				if err := os.MkdirAll(filepath.Join(root, "Fixture.app", "Contents", "Frameworks"), 0700); err != nil {
					t.Fatal(err)
				}
				files := append([]string{"Fixture.app/Contents/Frameworks/libprobe.dylib"}, tc.files...)
				for _, rel := range files {
					path := filepath.Join(root, rel)
					if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				bin := agyLane6AWriteOtool(t, root, "libprobe.dylib", tc.listing, tc.rpaths)
				output, err := agyLane6ARun(t, root, script,
					`check_native_links "$ROOT/Fixture.app/Contents/Frameworks"`,
					"REQUIRE_PORTABLE_BUNDLE="+strictValue,
					"PATH="+bin+":"+os.Getenv("PATH"))
				if tc.wantDep == "" {
					if err != nil {
						t.Fatalf("resolved @rpath dependency was rejected: %v\n%s", err, output)
					}
					return
				}
				if !strings.Contains(output, tc.wantDep) {
					t.Fatalf("unresolved dependency %s was not reported:\n%s", tc.wantDep, output)
				}
				if strict {
					if err == nil {
						t.Fatalf("REQUIRE_PORTABLE_BUNDLE=1 must fail on %s:\n%s", tc.wantDep, output)
					}
					return
				}
				if err != nil {
					t.Fatalf("REQUIRE_PORTABLE_BUNDLE=0 must only warn: %v\n%s", err, output)
				}
				if !strings.Contains(output, "warning:") {
					t.Errorf("expected a warning for %s:\n%s", tc.wantDep, output)
				}
			})
		}
	}
}

// TestAgyLane6AMacRPathRequiresMatchingLC_RPath covers finding 1: a same-named
// file in Contents/Frameworks is not "bundled" unless an LC_RPATH of the
// binary's own matching architecture slice resolves to it.
func TestAgyLane6AMacRPathRequiresMatchingLC_RPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	for _, tc := range []struct {
		name   string
		rpaths []string
		// extra files, relative to the fixture root, that make an unrelated
		// LC_RPATH plausible without resolving the dependency.
		extra []string
	}{
		{name: "no-lc-rpath"},
		{
			name:   "unrelated-lc-rpath",
			rpaths: []string{"@loader_path/other"},
			extra:  []string{"Fixture.app/Contents/Frameworks/other/README"},
		},
		{
			name:   "lc-rpath-outside-bundle",
			rpaths: []string{"@loader_path/../../../outside"},
			extra:  []string{"outside/libdep.dylib"},
		},
	} {
		for _, strict := range []bool{false, true} {
			mode, strictValue := agyLane6AMode(strict)
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				root, script := agyLane6AFixture(t, "package_macos.sh")
				frameworks := filepath.Join(root, "Fixture.app", "Contents", "Frameworks")
				if err := os.MkdirAll(frameworks, 0700); err != nil {
					t.Fatal(err)
				}
				// libdep.dylib sits exactly where the removed unconditional
				// Contents/Frameworks lookup would have found it.
				for _, name := range []string{"libprobe.dylib", "libdep.dylib"} {
					if err := os.WriteFile(filepath.Join(frameworks, name), []byte("fixture"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				for _, rel := range tc.extra {
					path := filepath.Join(root, rel)
					if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				bin := agyLane6AWriteOtool(t, root, "libprobe.dylib",
					agyLane6AListingSlices(agyLane6ASlice{arch: "arm64", deps: []string{"@rpath/libdep.dylib"}}),
					agyLane6ARPathsSlices(agyLane6ASlice{arch: "arm64", rpaths: tc.rpaths, noisePath: "@loader_path"}))
				output, err := agyLane6ARun(t, root, script,
					`check_native_links "$ROOT/Fixture.app/Contents/Frameworks"`,
					"REQUIRE_PORTABLE_BUNDLE="+strictValue,
					"PATH="+bin+":"+os.Getenv("PATH"))
				if !strings.Contains(output, "@rpath/libdep.dylib") ||
					!strings.Contains(output, "not bundled in Contents/Frameworks") {
					t.Fatalf("an @rpath dependency without a matching LC_RPATH must be reported as unbundled:\n%s", output)
				}
				if strict {
					if err == nil {
						t.Fatalf("REQUIRE_PORTABLE_BUNDLE=1 must fail when no LC_RPATH resolves the dependency:\n%s", output)
					}
					return
				}
				if err != nil {
					t.Fatalf("REQUIRE_PORTABLE_BUNDLE=0 must only warn: %v\n%s", err, output)
				}
				if !strings.Contains(output, "warning:") {
					t.Errorf("expected a warning:\n%s", output)
				}
			})
		}
	}
}

// agyLane6ASymlinkEscapeFixture makes Contents/Frameworks/sub a symlink to a
// directory outside the bundle whose parent holds libescape.dylib, and plants a
// decoy Contents/Frameworks/libescape.dylib inside the bundle. dyld resolves
// "sub/.." physically, so the dependency lands outside the bundle; a logical
// `cd` collapses "sub/.." lexically and would wrongly accept the decoy.
func agyLane6ASymlinkEscapeFixture(t *testing.T, root, frameworks string) {
	t.Helper()
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(filepath.Join(outside, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "libescape.dylib"), []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(frameworks, "libescape.dylib"), []byte("decoy"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "nested"), filepath.Join(frameworks, "sub")); err != nil {
		t.Fatal(err)
	}
}

// TestAgyLane6AMacRPathPhysicalResolution covers two findings: canonical_path
// must resolve symlinks physically, like dyld, so ".." after a symlink cannot
// collapse back inside the bundle and accept an in-bundle decoy; and the
// resolved dependency must be a regular file, so a directory at the dependency
// path is not bundled.
func TestAgyLane6AMacRPathPhysicalResolution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	for _, tc := range []struct {
		name     string
		dep      string
		rpath    string
		setup    func(t *testing.T, root, frameworks string)
		wantFail bool
	}{
		{
			name:     "symlink-dotdot-escape-in-runpath",
			dep:      "@rpath/libescape.dylib",
			rpath:    "@loader_path/sub/..",
			setup:    agyLane6ASymlinkEscapeFixture,
			wantFail: true,
		},
		{
			name:     "symlink-dotdot-escape-in-suffix",
			dep:      "@rpath/sub/../libescape.dylib",
			rpath:    "@loader_path",
			setup:    agyLane6ASymlinkEscapeFixture,
			wantFail: true,
		},
		{
			name:  "directory-at-dependency-path",
			dep:   "@rpath/libisdir.dylib",
			rpath: "@loader_path",
			setup: func(t *testing.T, root, frameworks string) {
				if err := os.MkdirAll(filepath.Join(frameworks, "libisdir.dylib"), 0700); err != nil {
					t.Fatal(err)
				}
			},
			wantFail: true,
		},
		{
			name:  "trailing-slash-regular-file-rejected",
			dep:   "@rpath/libdep.dylib/",
			rpath: "@loader_path",
			setup: func(t *testing.T, root, frameworks string) {
				if err := os.WriteFile(filepath.Join(frameworks, "libdep.dylib"), []byte("fixture"), 0600); err != nil {
					t.Fatal(err)
				}
			},
			wantFail: true,
		},
		{
			name:  "symlink-to-bundled-file-passes",
			dep:   "@rpath/liblink.dylib",
			rpath: "@loader_path",
			setup: func(t *testing.T, root, frameworks string) {
				libs := filepath.Join(frameworks, "Libs")
				if err := os.MkdirAll(libs, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(libs, "libdep.dylib"), []byte("fixture"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join("Libs", "libdep.dylib"), filepath.Join(frameworks, "liblink.dylib")); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		for _, strict := range []bool{false, true} {
			mode, strictValue := agyLane6AMode(strict)
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				root, script := agyLane6AFixture(t, "package_macos.sh")
				frameworks := filepath.Join(root, "Fixture.app", "Contents", "Frameworks")
				if err := os.MkdirAll(frameworks, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(frameworks, "libprobe.dylib"), []byte("fixture"), 0600); err != nil {
					t.Fatal(err)
				}
				tc.setup(t, root, frameworks)
				bin := agyLane6AWriteOtool(t, root, "libprobe.dylib",
					agyLane6AListingSlices(agyLane6ASlice{arch: "arm64", deps: []string{tc.dep}}),
					agyLane6ARPathsSlices(agyLane6ASlice{arch: "arm64", rpaths: []string{tc.rpath}}))
				output, err := agyLane6ARun(t, root, script,
					`check_native_links "$ROOT/Fixture.app/Contents/Frameworks"`,
					"REQUIRE_PORTABLE_BUNDLE="+strictValue,
					"PATH="+bin+":"+os.Getenv("PATH"))
				if !tc.wantFail {
					if err != nil {
						t.Fatalf("a symlink that stays inside the bundle must pass: %v\n%s", err, output)
					}
					if strings.Contains(output, "warning:") {
						t.Fatalf("a fully resolved bundle must not warn:\n%s", output)
					}
					return
				}
				if !strings.Contains(output, tc.dep) ||
					!strings.Contains(output, "not bundled in Contents/Frameworks") {
					t.Fatalf("%s must be reported as unbundled:\n%s", tc.dep, output)
				}
				if strict {
					if err == nil {
						t.Fatalf("REQUIRE_PORTABLE_BUNDLE=1 must fail on %s:\n%s", tc.dep, output)
					}
					return
				}
				if err != nil {
					t.Fatalf("REQUIRE_PORTABLE_BUNDLE=0 must only warn: %v\n%s", err, output)
				}
				if !strings.Contains(output, "warning:") {
					t.Errorf("expected a warning for %s:\n%s", tc.dep, output)
				}
			})
		}
	}
}

// TestAgyLane6AMacRPathPerSlice covers finding 2: LC_RPATH entries belong to
// one architecture slice and must never be pooled across a universal binary.
func TestAgyLane6AMacRPathPerSlice(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	dep := []string{"@rpath/libdep.dylib"}
	for _, tc := range []struct {
		name     string
		slices   []agyLane6ASlice
		runpaths []agyLane6ASlice
		wantFail bool
	}{
		{
			name: "second-slice-has-no-lc-rpath",
			slices: []agyLane6ASlice{
				{arch: "arm64", deps: dep},
				{arch: "x86_64", deps: dep},
			},
			runpaths: []agyLane6ASlice{
				{arch: "arm64", rpaths: []string{"@loader_path"}},
				{arch: "x86_64"},
			},
			wantFail: true,
		},
		{
			name: "second-slice-lc-rpath-does-not-resolve",
			slices: []agyLane6ASlice{
				{arch: "arm64", deps: dep},
				{arch: "x86_64", deps: dep},
			},
			runpaths: []agyLane6ASlice{
				{arch: "arm64", rpaths: []string{"@loader_path"}},
				{arch: "x86_64", rpaths: []string{"@loader_path/other"}},
			},
			wantFail: true,
		},
		{
			name: "both-slices-resolve",
			slices: []agyLane6ASlice{
				{arch: "arm64", deps: dep},
				{arch: "x86_64", deps: dep},
			},
			runpaths: []agyLane6ASlice{
				{arch: "arm64", rpaths: []string{"@loader_path"}},
				{arch: "x86_64", rpaths: []string{"@executable_path/../Frameworks"}},
			},
		},
		{
			name:     "thin-header-without-architecture",
			slices:   []agyLane6ASlice{{deps: dep}},
			runpaths: []agyLane6ASlice{{rpaths: []string{"@loader_path/../Frameworks"}}},
		},
	} {
		for _, strict := range []bool{false, true} {
			mode, strictValue := agyLane6AMode(strict)
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				root, script := agyLane6AFixture(t, "package_macos.sh")
				frameworks := filepath.Join(root, "Fixture.app", "Contents", "Frameworks")
				if err := os.MkdirAll(frameworks, 0700); err != nil {
					t.Fatal(err)
				}
				// @executable_path/../Frameworks only canonicalizes when
				// Contents/MacOS exists, as it does in a real bundle.
				if err := os.MkdirAll(filepath.Join(root, "Fixture.app", "Contents", "MacOS"), 0700); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"libprobe.dylib", "libdep.dylib"} {
					if err := os.WriteFile(filepath.Join(frameworks, name), []byte("fixture"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				bin := agyLane6AWriteOtool(t, root, "libprobe.dylib",
					agyLane6AListingSlices(tc.slices...),
					agyLane6ARPathsSlices(tc.runpaths...))
				output, err := agyLane6ARun(t, root, script,
					`check_native_links "$ROOT/Fixture.app/Contents/Frameworks"`,
					"REQUIRE_PORTABLE_BUNDLE="+strictValue,
					"PATH="+bin+":"+os.Getenv("PATH"))
				if !tc.wantFail {
					if err != nil {
						t.Fatalf("per-slice LC_RPATH resolution rejected a bundled dependency: %v\n%s", err, output)
					}
					if strings.Contains(output, "warning:") {
						t.Fatalf("a fully resolved bundle must not warn:\n%s", output)
					}
					return
				}
				if !strings.Contains(output, "@rpath/libdep.dylib") ||
					!strings.Contains(output, "not bundled in Contents/Frameworks") {
					t.Fatalf("the slice without a matching LC_RPATH must be reported:\n%s", output)
				}
				if strict {
					if err == nil {
						t.Fatalf("REQUIRE_PORTABLE_BUNDLE=1 must fail when one slice cannot resolve the dependency:\n%s", output)
					}
					return
				}
				if err != nil {
					t.Fatalf("REQUIRE_PORTABLE_BUNDLE=0 must only warn: %v\n%s", err, output)
				}
				if !strings.Contains(output, "warning:") {
					t.Errorf("expected a warning:\n%s", output)
				}
			})
		}
	}
}

// TestAgyLane6AMacRPathInspectionFailsClosed covers finding 5: a failed
// `otool -arch all -l` is an inspection failure, not a clean binary.
func TestAgyLane6AMacRPathInspectionFailsClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	for _, strict := range []bool{false, true} {
		mode, strictValue := agyLane6AMode(strict)
		t.Run(mode, func(t *testing.T) {
			root, script := agyLane6AFixture(t, "package_macos.sh")
			frameworks := filepath.Join(root, "Fixture.app", "Contents", "Frameworks")
			if err := os.MkdirAll(frameworks, 0700); err != nil {
				t.Fatal(err)
			}
			// The dependency exists at the Frameworks root, so only the failed
			// inspection can make this bundle look broken.
			for _, name := range []string{"libprobe.dylib", "libdep.dylib"} {
				if err := os.WriteFile(filepath.Join(frameworks, name), []byte("fixture"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			bin := agyLane6AWriteOtoolFailingL(t, root, "libprobe.dylib",
				agyLane6AListingSlices(agyLane6ASlice{arch: "arm64", deps: []string{"@rpath/libdep.dylib"}}))
			output, err := agyLane6ARun(t, root, script,
				`check_native_links "$ROOT/Fixture.app/Contents/Frameworks"`,
				"REQUIRE_PORTABLE_BUNDLE="+strictValue,
				"PATH="+bin+":"+os.Getenv("PATH"))
			if !strings.Contains(output, "otool failed to inspect") ||
				!strings.Contains(output, "LC_RPATH") {
				t.Fatalf("an unreadable load-command table must be reported as an inspection failure:\n%s", output)
			}
			if strict {
				if err == nil {
					t.Fatalf("REQUIRE_PORTABLE_BUNDLE=1 must fail closed when LC_RPATH cannot be inspected:\n%s", output)
				}
				return
			}
			if err != nil {
				t.Fatalf("REQUIRE_PORTABLE_BUNDLE=0 must only warn: %v\n%s", err, output)
			}
			if !strings.Contains(output, "warning:") {
				t.Errorf("expected a warning:\n%s", output)
			}
		})
	}
}

// TestAgyLane6AMacPortabilityKeepsPathsWithSpaces covers finding 3: parsing
// otool output with awk '{print $1}' truncated dependencies like
// "/Users/dev/My Libs/libfoo.dylib" at the first space.
func TestAgyLane6AMacPortabilityKeepsPathsWithSpaces(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	const spacedDep = "/Users/dev/My Libs/libfoo.dylib"
	listing := "ffmpeg (architecture arm64):\n" +
		"\t" + spacedDep + " (compatibility version 1.0.0, current version 1.0.0)\n" +
		"\t/usr/lib/libSystem.B.dylib (compatibility version 1.0.0, current version 1359.40.3)\n"
	for _, strict := range []bool{false, true} {
		mode, strictValue := agyLane6AMode(strict)
		t.Run(mode, func(t *testing.T) {
			root, script := agyLane6AFixture(t, "package_macos.sh")
			dir := filepath.Join(root, "bundle")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			bin := agyLane6AWriteOtool(t, root, "ffmpeg", listing, "")
			output, err := agyLane6ARun(t, root, script,
				`check_portability "$ROOT/bundle/ffmpeg"`,
				"REQUIRE_PORTABLE_BUNDLE="+strictValue,
				"PATH="+bin+":"+os.Getenv("PATH"))
			if !strings.Contains(output, spacedDep) {
				t.Fatalf("dependency path with spaces was not preserved in full:\n%s", output)
			}
			if strings.Contains(output, "/Users/dev/My\n") {
				t.Errorf("dependency path was truncated at the first space:\n%s", output)
			}
			if strict {
				if err == nil {
					t.Fatalf("REQUIRE_PORTABLE_BUNDLE=1 must fail on a non-system library:\n%s", output)
				}
				return
			}
			if err != nil {
				t.Fatalf("REQUIRE_PORTABLE_BUNDLE=0 must only warn: %v\n%s", err, output)
			}
			if !strings.Contains(output, "warning:") {
				t.Errorf("expected a warning for the non-system library:\n%s", output)
			}
		})
	}
}

func TestAgyLane6ALinuxLibmpvArchValidation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	// A complete 64-byte ELF64 header. e_type lives at bytes 16..17 and
	// e_machine at 18..19; only ET_DYN (3) is a shared object.
	elf := func(class, data byte, machine, eType uint16) []byte {
		header := make([]byte, 64)
		copy(header, "\x7fELF")
		header[4], header[5] = class, data
		binary.LittleEndian.PutUint16(header[16:], eType)
		binary.LittleEndian.PutUint16(header[18:], machine)
		return header
	}
	truncated := elf(2, 1, 62, 3)[:20]
	for _, tc := range []struct {
		name    string
		arch    string
		content []byte
		want    string
	}{
		{"native-amd64", "amd64", elf(2, 1, 62, 3), ""},
		{"native-arm64", "arm64", elf(2, 1, 183, 3), ""},
		{"wrong-arch", "arm64", elf(2, 1, 62, 3), "is amd64; required ARCH=arm64"},
		{"non-elf", "amd64", []byte("#!/bin/sh\n"), "is non-ELF; required ARCH=amd64"},
		{"elf32", "amd64", elf(1, 1, 62, 3), "class=01"},
		{"big-endian", "amd64", elf(2, 2, 62, 3), "data=02"},
		{"truncated-header", "amd64", truncated, "only 20 byte(s)"},
		{"exec-not-shared-object", "amd64", elf(2, 1, 62, 2), "not a shared object"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, script := agyLane6AFixture(t, "package_linux.sh")
			lib := filepath.Join(root, "libmpv.so.2")
			if err := os.WriteFile(lib, tc.content, 0600); err != nil {
				t.Fatal(err)
			}
			// readelf is deliberately absent from PATH: header inspection must
			// not depend on it.
			path := agyLane6ARestrictedPATH(t, "dirname", "od", "tr", "basename", "wc")
			output, err := agyLane6ARun(t, root, script, "resolve_libmpv_source",
				"ARCH="+tc.arch,
				"LIBMPV_SO="+lib,
				"REQUIRE_PORTABLE_BUNDLE=0",
				"PATH="+path)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("valid LIBMPV_SO rejected: %v\n%s", err, output)
				}
				return
			}
			if err == nil {
				t.Fatalf("LIBMPV_SO %s must be rejected:\n%s", tc.name, output)
			}
			for _, want := range []string{"LIBMPV_SO", "ARCH=" + tc.arch, tc.want} {
				if !strings.Contains(output, want) {
					t.Errorf("rejection should mention %q:\n%s", want, output)
				}
			}
		})
	}
}

func TestAgyLane6ALinuxPortableLibmpvAndDebClean(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}

	// 1. REQUIRE_LIBMPV=1 must fail when LIBMPV_SO is omitted.
	t.Run("require-libmpv-fails-when-unset", func(t *testing.T) {
		root, script := agyLane6AFixture(t, "package_linux.sh")
		output, err := agyLane6ARun(t, root, script, "resolve_libmpv_source",
			"ARCH=amd64", "LIBMPV_SO=", "REQUIRE_LIBMPV=1")
		if err == nil || !strings.Contains(output, "REQUIRE_LIBMPV=1 requires LIBMPV_SO") {
			t.Fatalf("expected REQUIRE_LIBMPV=1 failure, got %v\n%s", err, output)
		}
	})

	// 2. Portable AppImage & tarball stage libmpv + private codec deps (skipping
	//    base glibc and host desktop/GPU ABI libs), pass strict closure, while
	//    .deb stays clean and relies on Recommends: libmpv2 | libmpv1.
	t.Run("portable-bundles-libmpv-and-deb-stays-clean", func(t *testing.T) {
		root, script := agyLane6AFixture(t, "package_linux.sh")
		elf64Dyn := make([]byte, 64)
		copy(elf64Dyn, "\x7fELF")
		elf64Dyn[4], elf64Dyn[5] = 2, 1
		binary.LittleEndian.PutUint16(elf64Dyn[16:], 3)
		binary.LittleEndian.PutUint16(elf64Dyn[18:], 62)

		libDir := filepath.Join(root, "syslib")
		if err := os.MkdirAll(libDir, 0700); err != nil {
			t.Fatal(err)
		}
		libmpvPath := filepath.Join(libDir, "libmpv.so.2.2.0")
		codecPath := filepath.Join(libDir, "libavcodec.so.60")
		for _, p := range []string{libmpvPath, codecPath} {
			if err := os.WriteFile(p, elf64Dyn, 0600); err != nil {
				t.Fatal(err)
			}
		}

		body := `
ARCH=amd64
VERSION=1.2.3
APP_DISPLAY_NAME="Fixture TV"
BUNDLE_ID=com.example.fixture
WORK_DIR="$ROOT/work"
DIST_DIR="$ROOT/dist"
APPDIR="$WORK_DIR/AppDir"
mkdir -p "$WORK_DIR" "$DIST_DIR"
printf '#!/bin/sh\n' > "$WORK_DIR/binggantv"
chmod 0755 "$WORK_DIR/binggantv"

readelf() {
	case "$2" in
	*libmpv.so*)
		printf ' 0x000000000000000e (SONAME) Library soname: [libmpv.so.2]\n'
		printf ' 0x0000000000000001 (NEEDED) Shared library: [libavcodec.so.60]\n'
		;;
	*libavcodec.so*)
		printf ' 0x0000000000000001 (NEEDED) Shared library: [libc.so.6]\n'
		;;
	esac
}
patchelf() {
	printf '%s\n' "$*" >> "$ROOT/patchelf.log"
}
# ldd is an executable, not a shell function, because the closure check runs it
# through env -u LD_LIBRARY_PATH: a shell function would not survive env.
# The stub resolves the private codec only through the bundle's RUNPATH, and
# fails for any staged file while LD_LIBRARY_PATH is still set, which is what a
# regression back to an inherited search path would look like.
mkdir -p "$ROOT/bin"
cat > "$ROOT/bin/ldd" <<'LDD'
#!/usr/bin/env bash
case "$1" in
"$APPDIR"/*)
	if [[ -n "${LD_LIBRARY_PATH:-}" ]]; then
		printf '\tlibavcodec.so.60 => not found\n'
		exit 1
	fi
	;;
esac
case "$1" in
*libmpv.so*)
	if [[ "$1" == "$APPDIR"/* && -f "$APPDIR/usr/lib/mpv/libavcodec.so.60" ]]; then
		printf '\tlibavcodec.so.60 => %s/usr/lib/mpv/libavcodec.so.60 (0x0)\n' "$APPDIR"
	else
		printf '\tlibavcodec.so.60 => %s/syslib/libavcodec.so.60 (0x0)\n' "$ROOT"
	fi
	printf '\tlibEGL.so.1 => /usr/lib/x86_64-linux-gnu/libEGL.so.1 (0x0)\n'
	printf '\tlibc.so.6 => /usr/lib/x86_64-linux-gnu/libc.so.6 (0x0)\n'
	;;
*libavcodec.so*)
	printf '\tlibc.so.6 => /usr/lib/x86_64-linux-gnu/libc.so.6 (0x0)\n'
	;;
esac
LDD
chmod 0755 "$ROOT/bin/ldd"
export ROOT APPDIR
export PATH="$ROOT/bin:$PATH"
dpkg-deb() {
	local stage="${@: -2:1}" out="${@: -1}"
	cp -R "$stage" "$ROOT/deb-stage"
	touch "$out"
}

resolve_libmpv_source
stage_appdir "$WORK_DIR/binggantv"
check_bundle_closure "$APPDIR"
create_tarball "$WORK_DIR/binggantv" "$VERSION" >/dev/null
create_deb >/dev/null
`
		output, err := agyLane6ARun(t, root, script, body,
			"LIBMPV_SO="+libmpvPath,
			"REQUIRE_LIBMPV=1",
			"BUNDLE_LIBMPV_DEPS=1",
			"REQUIRE_PORTABLE_BUNDLE=1",
			// The closure check must unset this; otherwise the ldd stub reports
			// the private codec as not found and packaging fails below.
			"LD_LIBRARY_PATH=/agy-lane6a-sentinel")
		if err != nil {
			t.Fatalf("portable libmpv packaging failed: %v\n%s", err, output)
		}

		// AppDir must contain libmpv.so.2, its private codec dep isolated under
		// usr/lib/mpv with $ORIGIN RUNPATHs, and the usr/bin/lib lookup symlink.
		for _, rel := range []string{
			"work/AppDir/usr/lib/libmpv.so.2",
			"work/AppDir/usr/lib/mpv/libavcodec.so.60",
			"work/AppDir/usr/bin/lib/libmpv.so.2",
		} {
			if _, err := os.Stat(filepath.Join(root, rel)); err != nil {
				t.Errorf("missing expected AppDir file %s: %v", rel, err)
			}
		}
		for _, unwanted := range []string{"libEGL.so.1", "libc.so.6"} {
			if _, err := os.Stat(filepath.Join(root, "work/AppDir/usr/lib", unwanted)); !os.IsNotExist(err) {
				t.Errorf("host/base library %s must not be bundled into AppDir/usr/lib", unwanted)
			}
			if _, err := os.Stat(filepath.Join(root, "work/AppDir/usr/lib/mpv", unwanted)); !os.IsNotExist(err) {
				t.Errorf("host/base library %s must not be bundled into AppDir/usr/lib/mpv", unwanted)
			}
		}
		patchelfLog, err := os.ReadFile(filepath.Join(root, "patchelf.log"))
		if err != nil {
			t.Fatalf("patchelf was not invoked: %v", err)
		}
		for _, want := range []string{
			"--set-rpath $ORIGIN/mpv " + filepath.Join(root, "work/AppDir/usr/lib/libmpv.so.2"),
			"--set-rpath $ORIGIN " + filepath.Join(root, "work/AppDir/usr/lib/mpv/libavcodec.so.60"),
		} {
			if !strings.Contains(string(patchelfLog), want) {
				t.Errorf("patchelf log missing %q:\n%s", want, patchelfLog)
			}
		}
		for _, rel := range []string{
			"work/AppDir/AppRun",
			"work/binggantv-1.2.3-linux-amd64/install.sh",
		} {
			launcher, err := os.ReadFile(filepath.Join(root, rel))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(launcher), "LD_LIBRARY_PATH=") {
				t.Errorf("%s must not put bundled libraries on LD_LIBRARY_PATH:\n%s", rel, launcher)
			}
		}

		// Tarball must contain lib/libmpv.so.2 and lib/mpv/libavcodec.so.60.
		tarball := filepath.Join(root, "dist", "binggantv-1.2.3-linux-amd64.tar.gz")
		tarList, err := exec.Command("tar", "-tzf", tarball).CombinedOutput()
		if err != nil {
			t.Fatalf("list tarball: %v\n%s", err, tarList)
		}
		for _, want := range []string{"/lib/libmpv.so.2", "/lib/mpv/libavcodec.so.60"} {
			if !strings.Contains(string(tarList), want) {
				t.Errorf("tarball missing %s:\n%s", want, tarList)
			}
		}

		// .deb must stay clean (no embedded libmpv or private deps at all).
		if _, err := os.Stat(filepath.Join(root, "deb-stage/usr/lib/binggantv/lib/libmpv.so.2")); !os.IsNotExist(err) {
			t.Errorf(".deb should not bundle libmpv")
		}
		control, err := os.ReadFile(filepath.Join(root, "deb-stage/DEBIAN/control"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(control), "Depends: libgtk-3-0 | libgtk-3-0t64, libwebkit2gtk-4.1-0 | libwebkit2gtk-4.0-37\n") ||
			!strings.Contains(string(control), "Recommends: libmpv2 | libmpv1\n") {
			t.Errorf("unexpected .deb control metadata:\n%s", control)
		}
	})

	// 3. LIBMPV_DEPS_DIR symlinks must be resolved to the regular files they
	//    point at, so an absolute or escaping link never reaches the package.
	t.Run("libmpv-deps-symlinks-resolve-to-files", func(t *testing.T) {
		root, script := agyLane6AFixture(t, "package_linux.sh")
		outside := filepath.Join(root, "private", "libavcodec.so.60")
		if err := os.MkdirAll(filepath.Dir(outside), 0700); err != nil {
			t.Fatal(err)
		}
		elf64Dyn := make([]byte, 64)
		copy(elf64Dyn, "\x7fELF")
		elf64Dyn[4], elf64Dyn[5] = 2, 1
		binary.LittleEndian.PutUint16(elf64Dyn[16:], 3)
		binary.LittleEndian.PutUint16(elf64Dyn[18:], 62)
		want := append(append([]byte{}, elf64Dyn...), []byte("private-codec")...)
		if err := os.WriteFile(outside, want, 0600); err != nil {
			t.Fatal(err)
		}
		depsDir := filepath.Join(root, "deps")
		if err := os.MkdirAll(depsDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(depsDir, "libavcodec.so.60")); err != nil {
			t.Fatal(err)
		}
		body := `
ARCH=amd64
LIBMPV_SRC="$ROOT/syslib/libmpv.so.2"
LIBMPV_SONAME="libmpv.so.2"
LIBMPV_SONAME_KNOWN=1
mkdir -p "$ROOT/out"
printf 'libmpv' > "$ROOT/out/libmpv.so.2"
patchelf() { printf '%s\n' "$*" >> "$ROOT/patchelf.log"; }
bundle_libmpv_deps "$ROOT/out"
`
		output, err := agyLane6ARun(t, root, script, body, "LIBMPV_DEPS_DIR="+depsDir)
		if err != nil {
			t.Fatalf("resolving LIBMPV_DEPS_DIR symlinks failed: %v\n%s", err, output)
		}
		staged := filepath.Join(root, "out", "mpv", "libavcodec.so.60")
		info, err := os.Lstat(staged)
		if err != nil {
			t.Fatalf("staged dependency missing: %v", err)
		}
		if !info.Mode().IsRegular() {
			t.Errorf("staged dependency must be a regular file, got mode %s", info.Mode())
		}
		content, err := os.ReadFile(staged)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(content, want) {
			t.Errorf("staged dependency content = %q, want the symlink target's bytes %q", content, want)
		}
		patchelfLog, err := os.ReadFile(filepath.Join(root, "patchelf.log"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(patchelfLog), "--set-rpath $ORIGIN "+staged) {
			t.Errorf("staged dependency did not get a $ORIGIN RUNPATH:\n%s", patchelfLog)
		}
	})

	// 3b. Explicit LIBMPV_DEPS_DIR entries are untrusted input too: they go
	//     through the same base-library, host-ABI and ELF/architecture checks
	//     as LIBMPV_SO before anything is staged.
	for _, tc := range []struct{ name, file, want string }{
		{"base-library", "libc.so.6", "base or host-ABI library"},
		{"host-abi-library", "libEGL.so.1", "base or host-ABI library"},
		{"wrong-architecture", "libavcodec.so.60", "is arm64; required ARCH=amd64"},
	} {
		t.Run("libmpv-deps-rejects-"+tc.name, func(t *testing.T) {
			root, script := agyLane6AFixture(t, "package_linux.sh")
			depsDir := filepath.Join(root, "deps")
			if err := os.MkdirAll(depsDir, 0700); err != nil {
				t.Fatal(err)
			}
			header := make([]byte, 64)
			copy(header, "\x7fELF")
			header[4], header[5] = 2, 1
			binary.LittleEndian.PutUint16(header[16:], 3)
			machine := uint16(62) // EM_X86_64
			if tc.name == "wrong-architecture" {
				machine = 183 // EM_AARCH64
			}
			binary.LittleEndian.PutUint16(header[18:], machine)
			if err := os.WriteFile(filepath.Join(depsDir, tc.file), header, 0600); err != nil {
				t.Fatal(err)
			}
			body := `
ARCH=amd64
LIBMPV_SRC="$ROOT/syslib/libmpv.so.2"
LIBMPV_SONAME="libmpv.so.2"
LIBMPV_SONAME_KNOWN=1
mkdir -p "$ROOT/out"
patchelf() { printf '%s\n' "$*" >> "$ROOT/patchelf.log"; }
bundle_libmpv_deps "$ROOT/out"
`
			output, err := agyLane6ARun(t, root, script, body, "LIBMPV_DEPS_DIR="+depsDir)
			if err == nil || !strings.Contains(output, tc.want) {
				t.Fatalf("LIBMPV_DEPS_DIR entry %s must be rejected with %q: %v\n%s", tc.file, tc.want, err, output)
			}
		})
	}

	t.Run("libmpv-deps-dangling-symlink-is-rejected", func(t *testing.T) {
		root, script := agyLane6AFixture(t, "package_linux.sh")
		depsDir := filepath.Join(root, "deps")
		if err := os.MkdirAll(depsDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("missing-target.so.1", filepath.Join(depsDir, "libmissing.so.1")); err != nil {
			t.Fatal(err)
		}
		body := `
LIBMPV_SRC="$ROOT/syslib/libmpv.so.2"
LIBMPV_SONAME="libmpv.so.2"
mkdir -p "$ROOT/out"
bundle_libmpv_deps "$ROOT/out"
`
		output, err := agyLane6ARun(t, root, script, body, "LIBMPV_DEPS_DIR="+depsDir)
		if err == nil || !strings.Contains(output, "dangling or looping symlink") {
			t.Fatalf("dangling LIBMPV_DEPS_DIR symlink must be rejected: %v\n%s", err, output)
		}
	})

	// 4. Release workflow must install libmpv2/libmpv1 on the Ubuntu 22.04
	//    baseline, pass LIBMPV_SO, and verify AppImage + tarball.
	t.Run("release-workflow-bundles-and-verifies-libmpv", func(t *testing.T) {
		workflowBytes, err := os.ReadFile(".github/workflows/release.yml")
		if err != nil {
			t.Fatal(err)
		}
		workflow := string(workflowBytes)
		_, linuxJob, ok := strings.Cut(workflow, "\n  package-linux:")
		if !ok {
			t.Fatal("missing package-linux job in release.yml")
		}
		linuxJob, _, _ = strings.Cut(linuxJob, "\n  package-windows:")
		for _, fragment := range []string{
			"runs-on: ubuntu-22.04",
			"for candidate in libmpv2 libmpv1",
			`sudo apt-get install -y --no-install-recommends "$candidate"`,
			"sudo apt-get install -y --no-install-recommends patchelf",
			"2.35",
			"LIBMPV_SO=",
			`REQUIRE_LIBMPV: "1"`,
			`BUNDLE_LIBMPV_DEPS: "1"`,
			"LIBMPV_SO: ${{ env.LIBMPV_SO }}",
			"--appimage-extract",
			`/lib/libmpv\.so\.(2|1)$`,
		} {
			if !strings.Contains(linuxJob, fragment) {
				t.Errorf("release.yml package-linux missing %q", fragment)
			}
		}

		// The release also runs the relocated bundle on a baseline image
		// without a system libmpv, with LD_LIBRARY_PATH unset, so a missing
		// $ORIGIN RUNPATH fails the release instead of being masked.
		_, verifyJob, ok := strings.Cut(workflow, "\n  verify-linux-runtime:")
		if !ok {
			t.Fatal("missing verify-linux-runtime job in release.yml")
		}
		verifyJob, _, _ = strings.Cut(verifyJob, "\n  release:")
		for _, fragment := range []string{
			"needs: package-linux",
			"runs-on: ubuntu-22.04",
			"name: binggantv-linux",
			"--strip-components=1",
			`mv "$extract_dir" "$relocated/bundle"`,
			`env -u LD_LIBRARY_PATH python3 -c 'import ctypes, sys; ctypes.CDLL(sys.argv[1])'`,
			`grep -Eq 'libmpv\.so'`,
		} {
			if !strings.Contains(verifyJob, fragment) {
				t.Errorf("release.yml verify-linux-runtime missing %q", fragment)
			}
		}
	})
}

func TestAgyLane6ATarballInstallerPreservesUserLibraries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	root, script := agyLane6AFixture(t, "package_linux.sh")
	if output, err := agyLane6ARun(t, root, script, `
mkdir -p "$ROOT/payload" "$ROOT/payload-nolib"
write_install_script "$ROOT/payload/install.sh"
write_install_script "$ROOT/payload-nolib/install.sh"
`); err != nil {
		t.Fatalf("generate install.sh: %v\n%s", err, output)
	}
	writeFile := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	readFile := func(path string) string {
		t.Helper()
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return string(content)
	}
	runInstaller := func(payload, prefix string) {
		t.Helper()
		cmd := exec.Command("sh", filepath.Join(root, payload, "install.sh"))
		cmd.Env = append(os.Environ(), "PREFIX="+prefix)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("install.sh (%s) failed: %v\n%s", payload, err, out)
		}
	}
	noTempTrees := func(prefix string) {
		t.Helper()
		entries, err := os.ReadDir(filepath.Join(prefix, "lib", "binggantv"))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "lib.binggantv-") {
				t.Errorf("installer left a temporary library tree: %s", entry.Name())
			}
		}
	}

	// An upgrade that ships libmpv must replace package-owned files, remove a
	// file the previous manifest owned but this payload no longer ships, and
	// keep a library the user added.
	prefix := filepath.Join(root, "prefix")
	libdir := filepath.Join(prefix, "lib", "binggantv", "lib")
	writeFile(filepath.Join(root, "payload", "binggantv"), "binary")
	writeFile(filepath.Join(root, "payload", "lib", "libmpv.so.2"), "new-libmpv")
	writeFile(filepath.Join(root, "payload", "lib", "mpv", "libavcodec.so.60"), "new-codec")
	writeFile(filepath.Join(root, "payload", "lib", ".binggantv-package-files"),
		"libmpv.so.2\nmpv/libavcodec.so.60\n")
	writeFile(filepath.Join(libdir, "libmpv.so.2"), "old-libmpv")
	writeFile(filepath.Join(libdir, "liboldcodec.so"), "old-codec")
	writeFile(filepath.Join(libdir, "libuser-custom.so"), "user-library")
	writeFile(filepath.Join(libdir, ".binggantv-package-files"),
		"libmpv.so.2\nliboldcodec.so\nmpv/libavcodec.so.60\n")
	runInstaller("payload", prefix)

	if got := readFile(filepath.Join(libdir, "libmpv.so.2")); got != "new-libmpv" {
		t.Errorf("libmpv.so.2 = %q, want the new payload", got)
	}
	if got := readFile(filepath.Join(libdir, "mpv", "libavcodec.so.60")); got != "new-codec" {
		t.Errorf("libavcodec.so.60 = %q, want the new payload", got)
	}
	if got := readFile(filepath.Join(libdir, "libuser-custom.so")); got != "user-library" {
		t.Errorf("user-supplied library was changed to %q", got)
	}
	if _, err := os.Stat(filepath.Join(libdir, "liboldcodec.so")); !os.IsNotExist(err) {
		t.Errorf("a file owned by the previous package must be removed, got %v", err)
	}
	if got := readFile(filepath.Join(libdir, ".binggantv-package-files")); got != "libmpv.so.2\nmpv/libavcodec.so.60\n" {
		t.Errorf("package manifest = %q, want this payload's manifest", got)
	}
	noTempTrees(prefix)

	// An edition without libmpv must remove only what the previous manifest
	// owned and leave the user's library in place.
	prefix2 := filepath.Join(root, "prefix2")
	libdir2 := filepath.Join(prefix2, "lib", "binggantv", "lib")
	writeFile(filepath.Join(root, "payload-nolib", "binggantv"), "binary")
	writeFile(filepath.Join(libdir2, "libmpv.so.2"), "old-libmpv")
	writeFile(filepath.Join(libdir2, "libuser-custom.so"), "user-library")
	writeFile(filepath.Join(libdir2, ".binggantv-package-files"), "libmpv.so.2\n")
	runInstaller("payload-nolib", prefix2)

	if _, err := os.Stat(filepath.Join(libdir2, "libmpv.so.2")); !os.IsNotExist(err) {
		t.Errorf("the package-owned libmpv must be removed when the edition bundles none, got %v", err)
	}
	if got := readFile(filepath.Join(libdir2, "libuser-custom.so")); got != "user-library" {
		t.Errorf("user-supplied library was changed to %q", got)
	}
	if _, err := os.Stat(filepath.Join(libdir2, ".binggantv-package-files")); !os.IsNotExist(err) {
		t.Errorf("the stale package manifest must be removed, got %v", err)
	}
	noTempTrees(prefix2)

	// Manifest entries can never escape the library directory or name an
	// absolute path, even if a previous (or corrupted) package wrote them.
	prefix3 := filepath.Join(root, "prefix3")
	libdir3 := filepath.Join(prefix3, "lib", "binggantv", "lib")
	escapeNextToLib := filepath.Join(prefix3, "lib", "binggantv", "escape")
	outside := filepath.Join(root, "outside-keep")
	writeFile(escapeNextToLib, "keep")
	writeFile(outside, "keep")
	writeFile(filepath.Join(libdir3, ".binggantv-package-files"),
		"../escape\n"+outside+"\nsub/../../escape\nlibmpv.so.2\n")
	writeFile(filepath.Join(libdir3, "libmpv.so.2"), "old-libmpv")
	runInstaller("payload-nolib", prefix3)
	if got := readFile(escapeNextToLib); got != "keep" {
		t.Errorf("a relative manifest escape removed %q", got)
	}
	if got := readFile(outside); got != "keep" {
		t.Errorf("an absolute manifest entry removed %q", got)
	}
	if _, err := os.Stat(filepath.Join(libdir3, "libmpv.so.2")); !os.IsNotExist(err) {
		t.Errorf("the package-owned libmpv must still be removed, got %v", err)
	}
}

func TestAgyLane6AMacNotarizationProfileFallbackAndCIProvision(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}

	t.Run("missing-profile-falls-back-to-apple-id", func(t *testing.T) {
		root, script := agyLane6AFixture(t, "package_macos.sh")
		body := `
WORK_DIR="$ROOT/work"; mkdir -p "$WORK_DIR"
security() { printf 'security\n' >> "$ROOT/security.log"; return 44; }
xcrun() {
	if [[ " $* " == *" --keychain-profile "* ]]; then
		printf 'Error: No Keychain password item found for profile: ci-missing-profile\n' >&2
		return 1
	fi
	printf '%s\n' "$@" > "$ROOT/xcrun.args"
	printf '{"id":"sub-1","status":"Accepted"}\n'
}
plutil() {
	if [[ "$2" == "status" ]]; then printf 'Accepted'; else printf 'sub-1'; fi
}
notarization_credentials
notarize_submit "$ROOT/app.zip" "app.zip"
`
		output, err := agyLane6ARun(t, root, script, body,
			"NOTARY_PROFILE=ci-missing-profile",
			"APPLE_ID=dev@example.test",
			"APPLE_TEAM_ID=TEAM123456",
			"APPLE_APP_PASSWORD=app-pass-fixture")
		if err != nil {
			t.Fatalf("fallback notarization failed: %v\n%s", err, output)
		}
		argsBytes, err := os.ReadFile(filepath.Join(root, "xcrun.args"))
		if err != nil {
			t.Fatal(err)
		}
		args := string(argsBytes)
		if strings.Contains(args, "--keychain-profile") {
			t.Errorf("missing profile must not be passed to notarytool:\n%s", args)
		}
		for _, want := range []string{"--apple-id", "dev@example.test", "--team-id", "TEAM123456", "--password", "app-pass-fixture"} {
			if !strings.Contains(args, want) {
				t.Errorf("fallback notarytool args missing %q:\n%s", want, args)
			}
		}
		if _, err := os.Stat(filepath.Join(root, "security.log")); !os.IsNotExist(err) {
			t.Errorf("notarytool, not `security`, must resolve the profile")
		}
	})

	t.Run("existing-profile-uses-keychain-profile-and-keychain", func(t *testing.T) {
		root, script := agyLane6AFixture(t, "package_macos.sh")
		// The profile is resolvable only through notarytool (as for a profile
		// in the data-protection keychain); `security` would not find it.
		body := `
WORK_DIR="$ROOT/work"; mkdir -p "$WORK_DIR"
security() { printf 'security\n' >> "$ROOT/security.log"; return 44; }
xcrun() {
	printf '%s\n' "$@" > "$ROOT/xcrun.args"
	printf '{"id":"sub-2","status":"Accepted"}\n'
}
plutil() {
	if [[ "$2" == "status" ]]; then printf 'Accepted'; else printf 'sub-2'; fi
}
notarization_credentials
notarize_submit "$ROOT/app.zip" "app.zip"
`
		output, err := agyLane6ARun(t, root, script, body,
			"NOTARY_PROFILE=ci-profile",
			"NOTARY_KEYCHAIN=/tmp/build.keychain-db",
			"APPLE_ID=dev@example.test",
			"APPLE_TEAM_ID=TEAM123456",
			"APPLE_APP_PASSWORD=app-pass-fixture")
		if err != nil {
			t.Fatalf("profile notarization failed: %v\n%s", err, output)
		}
		argsBytes, err := os.ReadFile(filepath.Join(root, "xcrun.args"))
		if err != nil {
			t.Fatal(err)
		}
		args := string(argsBytes)
		for _, want := range []string{"--keychain-profile", "ci-profile", "--keychain", "/tmp/build.keychain-db"} {
			if !strings.Contains(args, want) {
				t.Errorf("profile notarytool args missing %q:\n%s", want, args)
			}
		}
		if strings.Contains(args, "--apple-id") {
			t.Errorf("existing profile should not also pass --apple-id:\n%s", args)
		}
		if _, err := os.Stat(filepath.Join(root, "security.log")); !os.IsNotExist(err) {
			t.Errorf("notarytool, not `security`, must resolve the profile")
		}
	})

	t.Run("unusable-profile-without-apple-id-fails-cleanly", func(t *testing.T) {
		root, script := agyLane6AFixture(t, "package_macos.sh")
		body := `
WORK_DIR="$ROOT/work"; mkdir -p "$WORK_DIR"
xcrun() {
	printf 'Error: No Keychain password item found for profile: missing-only\n' >&2
	return 1
}
notarize_submit "$ROOT/app.zip" "app.zip"
`
		output, err := agyLane6ARun(t, root, script, body,
			"NOTARY_PROFILE=missing-only", "APPLE_ID=", "APPLE_TEAM_ID=", "APPLE_APP_PASSWORD=")
		if err == nil || !strings.Contains(output, "is not usable by notarytool") {
			t.Fatalf("unusable profile without Apple ID creds must fail cleanly: %v\n%s", err, output)
		}
	})

	t.Run("other-notarytool-errors-do-not-fall-back", func(t *testing.T) {
		root, script := agyLane6AFixture(t, "package_macos.sh")
		body := `
WORK_DIR="$ROOT/work"; mkdir -p "$WORK_DIR"
xcrun() {
	printf 'Error: HTTP 500 from the notary service\n' >&2
	return 1
}
notarize_submit "$ROOT/app.zip" "app.zip"
`
		output, err := agyLane6ARun(t, root, script, body,
			"NOTARY_PROFILE=ci-profile",
			"APPLE_ID=dev@example.test",
			"APPLE_TEAM_ID=TEAM123456",
			"APPLE_APP_PASSWORD=app-pass-fixture")
		if err == nil || !strings.Contains(output, "notarytool failed for") {
			t.Fatalf("a real notarytool failure must not fall back to Apple ID: %v\n%s", err, output)
		}
		if _, err := os.Stat(filepath.Join(root, "xcrun.args")); !os.IsNotExist(err) {
			t.Errorf("must not retry with Apple ID credentials after a non-profile error")
		}
	})

	t.Run("release-workflow-provisions-notary-profile", func(t *testing.T) {
		workflowBytes, err := os.ReadFile(".github/workflows/release.yml")
		if err != nil {
			t.Fatal(err)
		}
		workflow := string(workflowBytes)
		_, macJob, ok := strings.Cut(workflow, "\n  package-macos:")
		if !ok {
			t.Fatal("missing package-macos job in release.yml")
		}
		macJob, _, _ = strings.Cut(macJob, "\n  package-linux:")
		for _, fragment := range []string{
			`if xcrun notarytool store-credentials "$NOTARY_PROFILE"`,
			`--keychain "$keychain_path"`,
			`NOTARY_KEYCHAIN=%s`,
			`NOTARY_KEYCHAIN: ${{ env.NOTARY_KEYCHAIN }}`,
			`NOTARY_PROFILE_STORED=failed`,
			`unset NOTARY_PROFILE`,
		} {
			if !strings.Contains(macJob, fragment) {
				t.Errorf("release.yml package-macos missing %q", fragment)
			}
		}
	})

	t.Run("notarization-diagnostics-are-private-and-cleaned", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join("scripts", "package_macos.sh"))
		if err != nil {
			t.Fatal(err)
		}
		script := string(raw)
		for _, fragment := range []string{
			`errfile="$(mktemp "${TMPDIR:-/tmp}/binggantv-notarytool-error.XXXXXX")"`,
			`NOTARY_ERROR_FILE="$errfile"`,
			`rm -f "${NOTARY_ERROR_FILE:-}"`,
		} {
			if !strings.Contains(script, fragment) {
				t.Errorf("package_macos.sh missing private notarization diagnostics fragment %q", fragment)
			}
		}
		if strings.Contains(script, "notarytool-error.txt") {
			t.Errorf("package_macos.sh must not leave a shared fixed notarization diagnostics file")
		}
	})
}

// agyLane6AELF64Header returns a minimal little-endian ELF64 ET_DYN header for
// amd64, which is all the packager's architecture checks read before the
// library-name checks reject a fixture.
func agyLane6AELF64Header() []byte {
	header := make([]byte, 64)
	copy(header, "\x7fELF")
	header[4], header[5] = 2, 1
	binary.LittleEndian.PutUint16(header[16:], 3)
	binary.LittleEndian.PutUint16(header[18:], 62)
	return header
}

// LIBMPV_DEPS_DIR is untrusted input: the entry name, the file a symlink
// resolves to, and the ELF DT_SONAME are all checked, so an unversioned
// libgtk-3.so link or a private-looking file whose SONAME is libssl.so.3
// cannot shadow a host library.
func TestAgyLane6ALinuxLibmpvDepsRejectsResolvedAndSonameHostLibraries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash and symlinks")
	}
	newDeps := func(t *testing.T) (root, script, depsDir string) {
		t.Helper()
		root, script = agyLane6AFixture(t, "package_linux.sh")
		depsDir = filepath.Join(root, "deps")
		if err := os.MkdirAll(depsDir, 0700); err != nil {
			t.Fatal(err)
		}
		return root, script, depsDir
	}
	body := `
ARCH=amd64
LIBMPV_SRC="$ROOT/syslib/libmpv.so.2"
LIBMPV_SONAME="libmpv.so.2"
LIBMPV_SONAME_KNOWN=1
mkdir -p "$ROOT/out"
patchelf() { printf '%s\n' "$*" >> "$ROOT/patchelf.log"; }
readelf() {
	case "$2" in
	*libcodec-private.so*) printf ' 0x000000000000000e (SONAME) Library soname: [libssl.so.3]\n' ;;
	esac
	return 0
}
bundle_libmpv_deps "$ROOT/out"
`

	t.Run("unversioned-host-symlink-name", func(t *testing.T) {
		root, script, depsDir := newDeps(t)
		target := filepath.Join(depsDir, "host-library.so.0")
		if err := os.WriteFile(target, agyLane6AELF64Header(), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(depsDir, "libgtk-3.so")); err != nil {
			t.Fatal(err)
		}
		output, err := agyLane6ARun(t, root, script, body, "LIBMPV_DEPS_DIR="+depsDir)
		if err == nil || !strings.Contains(output, "libgtk-3.so") || !strings.Contains(output, "host-ABI") {
			t.Fatalf("an unversioned host-ABI symlink must be rejected: %v\n%s", err, output)
		}
		if _, statErr := os.Stat(filepath.Join(root, "out", "mpv", "libgtk-3.so")); !os.IsNotExist(statErr) {
			t.Errorf("a rejected dependency must not be staged, got %v", statErr)
		}
	})

	t.Run("private-name-with-host-soname", func(t *testing.T) {
		root, script, depsDir := newDeps(t)
		if err := os.WriteFile(filepath.Join(depsDir, "libcodec-private.so.60"), agyLane6AELF64Header(), 0600); err != nil {
			t.Fatal(err)
		}
		output, err := agyLane6ARun(t, root, script, body, "LIBMPV_DEPS_DIR="+depsDir)
		if err == nil || !strings.Contains(output, "libssl.so.3") || !strings.Contains(output, "host-ABI") {
			t.Fatalf("a host-ABI DT_SONAME must be rejected: %v\n%s", err, output)
		}
		if _, statErr := os.Stat(filepath.Join(root, "out", "mpv", "libcodec-private.so.60")); !os.IsNotExist(statErr) {
			t.Errorf("a rejected dependency must not be staged, got %v", statErr)
		}
	})
}

// The tarball installer must not overwrite a library the previous package did
// not own. It stages everything first, so aborting leaves the live install
// untouched, including the executable.
func TestAgyLane6ATarballInstallerRejectsUnownedLibraryCollision(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	root, script := agyLane6AFixture(t, "package_linux.sh")
	if output, err := agyLane6ARun(t, root, script, `
mkdir -p "$ROOT/payload"
write_install_script "$ROOT/payload/install.sh"
`); err != nil {
		t.Fatalf("generate install.sh: %v\n%s", err, output)
	}
	writeFile := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	readFile := func(path string) string {
		t.Helper()
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return string(content)
	}

	payload := filepath.Join(root, "payload")
	writeFile(filepath.Join(payload, "binggantv"), "new-binary")
	writeFile(filepath.Join(payload, "lib", "libmpv.so.1"), "new-libmpv")
	writeFile(filepath.Join(payload, "lib", ".binggantv-package-files"), "libmpv.so.1\n")

	prefix := filepath.Join(root, "prefix")
	libdir := filepath.Join(prefix, "lib", "binggantv", "lib")
	writeFile(filepath.Join(prefix, "lib", "binggantv", "binggantv"), "old-binary")
	writeFile(filepath.Join(libdir, "libmpv.so.1"), "user-library")
	writeFile(filepath.Join(libdir, ".binggantv-package-files"), "libother.so.1\n")
	writeFile(filepath.Join(libdir, "libother.so.1"), "old-package-owned")

	cmd := exec.Command("sh", filepath.Join(payload, "install.sh"))
	cmd.Env = append(os.Environ(), "PREFIX="+prefix)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("an unowned library collision must fail the install:\n%s", out)
	}
	for _, want := range []string{"refusing to overwrite", "libmpv.so.1", "not owned by a previous"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("collision error missing %q:\n%s", want, out)
		}
	}
	if got := readFile(filepath.Join(libdir, "libmpv.so.1")); got != "user-library" {
		t.Errorf("the unowned library was overwritten: %q", got)
	}
	if got := readFile(filepath.Join(libdir, "libother.so.1")); got != "old-package-owned" {
		t.Errorf("the previous package's library was changed: %q", got)
	}
	if got := readFile(filepath.Join(prefix, "lib", "binggantv", "binggantv")); got != "old-binary" {
		t.Errorf("aborting the install must leave the executable untouched, got %q", got)
	}
	entries, err := os.ReadDir(filepath.Join(prefix, "lib", "binggantv"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".binggantv-new.") || strings.Contains(entry.Name(), ".binggantv-old.") {
			t.Errorf("aborted install left staging state: %s", entry.Name())
		}
	}
	if _, err := os.Stat(filepath.Join(prefix, ".binggantv-install.lock")); err != nil {
		t.Errorf("the prefix lock file must be kept: %v", err)
	}
}

// Concurrent installers into one prefix serialize on the prefix lock, so the
// final tree is one complete payload and never a staged tree nested inside
// lib/.
func TestAgyLane6ATarballInstallerSerializesConcurrentInstalls(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	root, script := agyLane6AFixture(t, "package_linux.sh")
	if output, err := agyLane6ARun(t, root, script, `
mkdir -p "$ROOT/payload-a" "$ROOT/payload-b"
write_install_script "$ROOT/payload-a/install.sh"
write_install_script "$ROOT/payload-b/install.sh"
`); err != nil {
		t.Fatalf("generate install.sh: %v\n%s", err, output)
	}
	writeFile := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, payload := range []string{"payload-a", "payload-b"} {
		writeFile(filepath.Join(root, payload, "binggantv"), "binary-"+payload)
		writeFile(filepath.Join(root, payload, "lib", "libmpv.so.2"), "libmpv-"+payload)
		writeFile(filepath.Join(root, payload, "lib", ".binggantv-package-files"), "libmpv.so.2\n")
	}
	prefix := filepath.Join(root, "prefix")
	const workers = 4
	commands := make([]*exec.Cmd, 0, workers)
	outputs := make([]*bytes.Buffer, 0, workers)
	for i := 0; i < workers; i++ {
		payload := "payload-a"
		if i%2 == 1 {
			payload = "payload-b"
		}
		cmd := exec.Command("sh", filepath.Join(root, payload, "install.sh"))
		cmd.Env = append(os.Environ(), "PREFIX="+prefix)
		var output bytes.Buffer
		cmd.Stdout, cmd.Stderr = &output, &output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		commands = append(commands, cmd)
		outputs = append(outputs, &output)
	}
	for i, cmd := range commands {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("concurrent installer %d failed: %v\n%s", i, err, outputs[i])
		}
	}

	libdir := filepath.Join(prefix, "lib", "binggantv", "lib")
	content, err := os.ReadFile(filepath.Join(libdir, "libmpv.so.2"))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(content); got != "libmpv-payload-a" && got != "libmpv-payload-b" {
		t.Errorf("final libmpv content = %q, want one complete payload", got)
	}
	if _, err := os.Stat(filepath.Join(libdir, "lib")); !os.IsNotExist(err) {
		t.Errorf("a staged tree was nested inside lib/: %v", err)
	}
	for _, parent := range []string{filepath.Join(prefix, "lib", "binggantv"), libdir} {
		entries, err := os.ReadDir(parent)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.Contains(entry.Name(), ".binggantv-new.") || strings.Contains(entry.Name(), ".binggantv-old.") {
				t.Errorf("installer left temporary state %s in %s", entry.Name(), parent)
			}
		}
	}
	if info, err := os.Stat(filepath.Join(prefix, "bin", "binggantv")); err != nil || info.Mode().Perm()&0111 == 0 {
		t.Errorf("launcher wrapper missing or not executable: %v", err)
	}
}

// The release runtime smoke test must select the libmpv candidate that the
// tarball actually contains. Literal array entries would leave two candidates
// even with nullglob, failing every release that bundles only libmpv.so.1.
func TestAgyLane6AReleaseLinuxRuntimeSelectsBundledLibmpv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	workflow := string(agyLane6AReadFile(t, ".github/workflows/release.yml"))
	step := agyLane6AWorkflowStep(t, workflow, "Load bundled libmpv from a relocated prefix")
	script := agyLane6AWorkflowScript(t, step)

	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "load.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	stubDir := filepath.Join(dir, "stubs")
	if err := os.MkdirAll(stubDir, 0700); err != nil {
		t.Fatal(err)
	}
	stub := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(stubDir, name), []byte("#!/bin/sh\n"+body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	stub("ldconfig", "printf '%s\\n' \"${LDCONFIG_OUTPUT:-}\"\n")
	stub("python3", "printf '%s\\n' \"$@\" > \"$PYTHON_LOG\"\n")

	run := func(t *testing.T, files map[string]string, ldconfigOutput string) (string, error) {
		t.Helper()
		runnerTemp := filepath.Join(t.TempDir(), "runner")
		artifacts := filepath.Join(runnerTemp, "linux-artifacts")
		if err := os.MkdirAll(artifacts, 0700); err != nil {
			t.Fatal(err)
		}
		tarball := filepath.Join(artifacts, "binggantv-linux.tar.gz")
		agyLane6AWriteTarGz(t, tarball, files)
		pythonLog := filepath.Join(runnerTemp, "python.log")
		cmd := exec.Command("bash", scriptPath)
		cmd.Env = append(os.Environ(),
			"RUNNER_TEMP="+runnerTemp,
			"PYTHON_LOG="+pythonLog,
			"LDCONFIG_OUTPUT="+ldconfigOutput,
			"PATH="+stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err == nil {
			if log, readErr := os.ReadFile(pythonLog); readErr == nil {
				out = append(out, log...)
			}
		}
		return string(out), err
	}

	t.Run("no-bundled-libmpv-fails", func(t *testing.T) {
		output, err := run(t, map[string]string{"bundle/binggantv": "binary"}, "")
		if err == nil || !strings.Contains(output, "found 0") {
			t.Fatalf("a bundle without libmpv must fail with the candidate count: %v\n%s", err, output)
		}
	})
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"only-libmpv-so-1", map[string]string{"bundle/lib/libmpv.so.1": "one"}, "libmpv.so.1"},
		{"only-libmpv-so-2", map[string]string{"bundle/lib/libmpv.so.2": "two"}, "libmpv.so.2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output, err := run(t, tc.files, "")
			if err != nil {
				t.Fatalf("a bundle with exactly one libmpv candidate must load it: %v\n%s", err, output)
			}
			if !strings.Contains(output, tc.want) {
				t.Errorf("the loader did not use %s:\n%s", tc.want, output)
			}
		})
	}
	t.Run("both-candidates-fail", func(t *testing.T) {
		output, err := run(t, map[string]string{
			"bundle/lib/libmpv.so.1": "one",
			"bundle/lib/libmpv.so.2": "two",
		}, "")
		if err == nil || !strings.Contains(output, "found 2") {
			t.Fatalf("two bundled libmpv candidates must fail instead of picking one: %v\n%s", err, output)
		}
	})
	t.Run("system-libmpv-still-fails-the-smoke-test", func(t *testing.T) {
		output, err := run(t, map[string]string{"bundle/lib/libmpv.so.1": "one"},
			"libmpv.so.2 (libc6,x86-64) => /usr/lib/x86_64-linux-gnu/libmpv.so.2")
		if err == nil || !strings.Contains(output, "unexpectedly provides a system libmpv") {
			t.Fatalf("a system libmpv must fail the relocated smoke test: %v\n%s", err, output)
		}
	})
}

func agyLane6AReadFile(t *testing.T, path string) []byte {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

// agyLane6AWorkflowStep returns one `- name:` step of a GitHub workflow. It
// stops at the first non-empty line indented less than a step key, so a step
// that is last in its job does not swallow the following job definition.
func agyLane6AWorkflowStep(t *testing.T, workflow, name string) string {
	t.Helper()
	workflow = strings.ReplaceAll(workflow, "\r\n", "\n")
	_, step, ok := strings.Cut(workflow, "      - name: "+name+"\n")
	if !ok {
		t.Fatalf("missing workflow step %q", name)
	}
	var kept []string
	for _, line := range strings.Split(step, "\n") {
		if line != "" && !strings.HasPrefix(line, "        ") {
			break
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

func agyLane6AWorkflowScript(t *testing.T, step string) string {
	t.Helper()
	step = strings.ReplaceAll(step, "\r\n", "\n")
	_, run, ok := strings.Cut(step, "        run: ")
	if !ok {
		t.Fatal("missing workflow step script")
	}
	_, script, ok := strings.Cut(run, "|\n")
	if !ok {
		t.Fatal("expected a multiline workflow step")
	}
	return strings.ReplaceAll("\n"+script, "\n          ", "\n")
}

func agyLane6AWriteTarGz(t *testing.T, path string, files map[string]string) {
	t.Helper()
	var buffer bytes.Buffer
	gzipWriter := gzip.NewWriter(&buffer)
	tarWriter := tar.NewWriter(gzipWriter)
	for name, content := range files {
		if err := tarWriter.WriteHeader(&tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(content)),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tarWriter.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buffer.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
}

// The release glibc baseline check must fail closed when objdump is missing,
// the payload cannot be enumerated, a file cannot be read, an ELF is corrupt,
// or the payload yields no ELF data, instead of leaving the "newest version"
// comparison vacuous.
func TestAgyLane6AReleaseWorkflowGlibcBaselineFailsClosed(t *testing.T) {
	workflow := string(agyLane6AReadFile(t, ".github/workflows/release.yml"))
	step := agyLane6AWorkflowStep(t, workflow, "Verify bundled libmpv in portable packages")
	script := agyLane6AWorkflowScript(t, step)
	for _, fragment := range []string{
		"command -v objdump",
		"::error::objdump not found",
		`find "$root" -type f -print0`,
		"find failed while enumerating",
		`[ ! -r "$candidate" ]`,
		"cannot read $candidate",
		"No ELF files were found",
		"objdump -T failed",
		"No GLIBC symbol versions were found",
		"program header table",
		"statically linked",
		"glibc baseline",
		"2.35",
	} {
		if !strings.Contains(script, fragment) {
			t.Errorf("glibc baseline check missing %q", fragment)
		}
	}
}

// agyLane6AMinimalELF renders a complete little-endian ELF64 image with one
// program header: PT_DYNAMIC (2) for a dynamically linked object, PT_LOAD (1)
// for a static one. The glibc gate validates the structure from the program
// headers before it scans dynamic symbols.
func agyLane6AMinimalELF(dynamic bool) []byte {
	programType := uint32(1) // PT_LOAD
	if dynamic {
		programType = 2 // PT_DYNAMIC
	}
	return agyLane6AELF64ProgramHeaders(programType)
}

// agyLane6AELF64ProgramHeaders renders an ELF64 little-endian image with one
// program header of each given type. A PT_DYNAMIC header is backed by a real,
// in-bounds dynamic segment terminated by DT_NULL, so the fixture is a valid
// ELF for readers that validate the segment (the glibc gate and the installer's
// legacy-library classifier) instead of a header-only approximation. It builds
// the fixture shapes those readers must distinguish: an ET_DYN shared object
// (PT_LOAD/PT_DYNAMIC only) versus a PIE executable (PT_INTERP).
func agyLane6AELF64ProgramHeaders(programTypes ...uint32) []byte {
	dynamicSegments := 0
	for _, programType := range programTypes {
		if programType == 2 { // PT_DYNAMIC
			dynamicSegments++
		}
	}
	image := make([]byte, 64+56*len(programTypes)+16*dynamicSegments)
	copy(image, "\x7fELF")
	image[4], image[5], image[6] = 2, 1, 1        // ELFCLASS64, ELFDATA2LSB, EV_CURRENT
	binary.LittleEndian.PutUint16(image[16:], 3)  // e_type = ET_DYN
	binary.LittleEndian.PutUint16(image[18:], 62) // e_machine = EM_X86_64
	binary.LittleEndian.PutUint32(image[20:], 1)  // e_version
	binary.LittleEndian.PutUint64(image[32:], 64) // e_phoff
	binary.LittleEndian.PutUint16(image[52:], 64) // e_ehsize
	binary.LittleEndian.PutUint16(image[54:], 56) // e_phentsize
	binary.LittleEndian.PutUint16(image[56:], uint16(len(programTypes)))
	dynamicOffset := 64 + 56*len(programTypes)
	for index, programType := range programTypes {
		base := 64 + index*56
		binary.LittleEndian.PutUint32(image[base:], programType)
		if programType == 2 {
			binary.LittleEndian.PutUint64(image[base+8:], uint64(dynamicOffset)) // p_offset
			binary.LittleEndian.PutUint64(image[base+32:], 16)                   // p_filesz = one Elf64_Dyn
			// The segment stays all zeroes: its first entry is DT_NULL.
			dynamicOffset += 16
		}
	}
	return image
}

// agyLane6AStaticPIEElf renders the shape `gcc -static-pie` emits: an ET_DYN
// executable with PT_LOAD and a validated PT_DYNAMIC carrying DF_1_PIE, no
// PT_INTERP and (unless needed is set) no DT_NEEDED dependency.
func agyLane6AStaticPIEElf(needed bool) []byte {
	const entries = 3 // DT_FLAGS_1, optional DT_NEEDED, DT_NULL
	image := make([]byte, 64+2*56+16*entries)
	copy(image, "\x7fELF")
	image[4], image[5], image[6] = 2, 1, 1                         // ELFCLASS64, ELFDATA2LSB, EV_CURRENT
	binary.LittleEndian.PutUint16(image[16:], 3)                   // e_type = ET_DYN
	binary.LittleEndian.PutUint16(image[18:], 62)                  // e_machine = EM_X86_64
	binary.LittleEndian.PutUint32(image[20:], 1)                   // e_version
	binary.LittleEndian.PutUint64(image[32:], 64)                  // e_phoff
	binary.LittleEndian.PutUint16(image[52:], 64)                  // e_ehsize
	binary.LittleEndian.PutUint16(image[54:], 56)                  // e_phentsize
	binary.LittleEndian.PutUint16(image[56:], 2)                   // e_phnum
	binary.LittleEndian.PutUint32(image[64:], 1)                   // PT_LOAD
	binary.LittleEndian.PutUint32(image[120:], 2)                  // PT_DYNAMIC
	binary.LittleEndian.PutUint64(image[128:], 176)                // p_offset
	binary.LittleEndian.PutUint64(image[152:], uint64(16*entries)) // p_filesz
	dynamic := 176
	binary.LittleEndian.PutUint64(image[dynamic:], 0x6ffffffb)   // DT_FLAGS_1
	binary.LittleEndian.PutUint64(image[dynamic+8:], 0x08000000) // DF_1_PIE
	dynamic += 16
	if needed {
		binary.LittleEndian.PutUint64(image[dynamic:], 1) // DT_NEEDED
		dynamic += 16
	}
	// The remaining entry stays zero: DT_NULL terminates the segment.
	return image
}

// TestAgyLane6AReleaseWorkflowGlibcBaselineFailsClosedPerElf runs the
// workflow's extracted glibc gate against fixtures. The gate must scan every
// dynamic ELF (one good file must never mask a failed scan), accept a valid
// static ELF without an objdump scan, and fail closed on unreadable files,
// corrupt ELF headers and find enumeration errors.
func TestAgyLane6AReleaseWorkflowGlibcBaselineFailsClosedPerElf(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	workflow := string(agyLane6AReadFile(t, ".github/workflows/release.yml"))
	step := agyLane6AWorkflowStep(t, workflow, "Verify bundled libmpv in portable packages")
	script := agyLane6AWorkflowScript(t, step)

	// Prefer the dedicated gate function. Before the fix the check was inline;
	// run that block the same way so the regression reproduces the masking bug
	// instead of only a missing function.
	const functionMarker = "verify_glibc_baseline() {"
	var body string
	legacyLayout := false
	if start := strings.Index(script, functionMarker); start >= 0 {
		rest := script[start:]
		end := strings.Index(rest, "\n}\n")
		if end < 0 {
			t.Fatal("cannot find the end of verify_glibc_baseline")
		}
		body = "set -euo pipefail\n" + rest[:end+len("\n}")] + "\nverify_glibc_baseline \"$1\"\n"
	} else {
		legacyLayout = true
		start := strings.Index(script, `objdump_output="$(`)
		if start < 0 {
			t.Fatalf("the workflow has no extractable glibc baseline check:\n%s", script)
		}
		rest := script[start:]
		end := strings.Index(rest, "\ndepends=\"$(dpkg-deb")
		if end < 0 {
			t.Fatalf("cannot find the end of the inline glibc baseline check:\n%s", rest)
		}
		body = "set -euo pipefail\nextract_dir=\"$1\"\n" + rest[:end] + "\n"
	}

	run := func(t *testing.T, files map[string][]byte, modes map[string]os.FileMode, blockedDirs []string) (string, error) {
		t.Helper()
		dir := t.TempDir()
		binDir := filepath.Join(dir, "bin")
		if err := os.MkdirAll(binDir, 0700); err != nil {
			t.Fatal(err)
		}
		// static-elf has a PT_LOAD program header and no PT_DYNAMIC, so the
		// gate must accept it without ever calling objdump. Any unexpected
		// objdump invocation fails, which catches a gate that still scans it.
		stub := `#!/bin/sh
while [ $# -gt 0 ]; do
	case "$1" in
	-T) shift ;;
	*) file="$1"; break ;;
	esac
done
case "$(basename "$file")" in
good-elf)
	printf '%s\n' 'file format elf64-x86-64' '0000000000000000 g    DF .text 0000000000000030 GLIBC_2.35 printf'
	exit 0
	;;
bad-elf)
	printf 'objdump: %s: file truncated\n' "$file" >&2
	exit 1
	;;
*)
	exit 1
	;;
esac
`
		if err := os.WriteFile(filepath.Join(binDir, "objdump"), []byte(stub), 0700); err != nil {
			t.Fatal(err)
		}
		payload := filepath.Join(dir, "payload")
		root := payload
		if legacyLayout {
			root = filepath.Join(payload, "squashfs-root")
		}
		for name, content := range files {
			path := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, content, 0600); err != nil {
				t.Fatal(err)
			}
		}
		for name, mode := range modes {
			if err := os.Chmod(filepath.Join(root, name), mode); err != nil {
				t.Fatal(err)
			}
		}
		for _, name := range blockedDirs {
			if err := os.Chmod(filepath.Join(root, name), 0000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, name), 0700) })
		}
		runner := filepath.Join(dir, "run.sh")
		if err := os.WriteFile(runner, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", runner, payload)
		cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	elf := agyLane6AMinimalELF(true)
	staticELF := agyLane6AMinimalELF(false)
	t.Run("objdump failure on a later ELF fails the gate", func(t *testing.T) {
		out, err := run(t, map[string][]byte{
			"good-elf":  elf,
			"bad-elf":   elf,
			"README.md": []byte("not an ELF file"),
		}, nil, nil)
		if err == nil {
			t.Fatalf("a failing objdump -T must fail the glibc gate:\n%s", out)
		}
		if !legacyLayout && !strings.Contains(out, "objdump -T failed") {
			t.Errorf("gate failure should name the failed objdump scan:\n%s", out)
		}
	})
	t.Run("clean ELF payload passes", func(t *testing.T) {
		out, err := run(t, map[string][]byte{
			"good-elf":  elf,
			"README.md": []byte("not an ELF file"),
		}, nil, nil)
		if err != nil {
			t.Fatalf("a GLIBC_2.35 payload must pass: %v\n%s", err, out)
		}
	})
	t.Run("payload without ELF files fails", func(t *testing.T) {
		out, err := run(t, map[string][]byte{"README.md": []byte("not an ELF file")}, nil, nil)
		if err == nil {
			t.Fatalf("a payload with no ELF files must fail the gate:\n%s", out)
		}
		if !strings.Contains(out, "No ELF files were found") {
			t.Errorf("gate failure should report that the payload has no ELF files:\n%s", out)
		}
	})
	t.Run("static ELF helper is accepted without an objdump scan", func(t *testing.T) {
		out, err := run(t, map[string][]byte{
			"good-elf":   elf,
			"static-elf": staticELF,
			"README.md":  []byte("not an ELF file"),
		}, nil, nil)
		if err != nil {
			t.Fatalf("a valid static ELF helper must pass: %v\n%s", err, out)
		}
	})
	t.Run("fully static payload passes", func(t *testing.T) {
		out, err := run(t, map[string][]byte{"static-elf": staticELF}, nil, nil)
		if err != nil {
			t.Fatalf("a payload with only static ELF files has no GLIBC requirements: %v\n%s", err, out)
		}
	})
	t.Run("corrupt ELF fails closed", func(t *testing.T) {
		out, err := run(t, map[string][]byte{
			"good-elf":    elf,
			"corrupt-elf": append([]byte("\x7fELF"), 'x', 'x'),
		}, nil, nil)
		if err == nil {
			t.Fatalf("a corrupt ELF header must fail the gate:\n%s", out)
		}
	})
	// The program-header table is what classifies an ELF as static or dynamic.
	// A header that claims program headers but points the table at offset zero
	// made the old gate read the ELF header itself as a PT_LOAD and accept a
	// corrupt file as "static". The offset, entry size and complete bounds must
	// all be validated before classification.
	t.Run("static ELF with a zero program header offset fails", func(t *testing.T) {
		broken := append([]byte(nil), staticELF...)
		binary.LittleEndian.PutUint64(broken[32:], 0) // e_phoff = 0, e_phnum stays 1
		out, err := run(t, map[string][]byte{
			"good-elf":      elf,
			"broken-static": broken,
		}, nil, nil)
		if err == nil {
			t.Fatalf("an ELF whose program header table points at offset zero must fail the gate:\n%s", out)
		}
	})
	t.Run("static ELF with a program header inside the ELF header fails", func(t *testing.T) {
		broken := append([]byte(nil), staticELF...)
		binary.LittleEndian.PutUint64(broken[32:], 16) // e_phoff inside the 64-byte header
		out, err := run(t, map[string][]byte{
			"good-elf":      elf,
			"broken-static": broken,
		}, nil, nil)
		if err == nil {
			t.Fatalf("a program header table inside the ELF header must fail the gate:\n%s", out)
		}
	})
	t.Run("static ELF with a wrong program header entry size fails", func(t *testing.T) {
		broken := append([]byte(nil), staticELF...)
		binary.LittleEndian.PutUint16(broken[54:], 64) // e_phentsize must be exactly 56 for ELF64
		out, err := run(t, map[string][]byte{
			"good-elf":      elf,
			"broken-static": broken,
		}, nil, nil)
		if err == nil {
			t.Fatalf("a wrong e_phentsize must fail the gate:\n%s", out)
		}
	})
	// e_ehsize declares where the program header table may start. A value that
	// is not exactly the header this reader parsed must fail, even when
	// e_phoff happens to look sane: 0xffff used to be accepted because only
	// values smaller than the expected size were rejected.
	t.Run("static ELF with a corrupt e_ehsize fails", func(t *testing.T) {
		broken := append([]byte(nil), staticELF...)
		binary.LittleEndian.PutUint16(broken[52:], 0xffff) // e_ehsize must be exactly 64
		out, err := run(t, map[string][]byte{
			"good-elf":      elf,
			"broken-static": broken,
		}, nil, nil)
		if err == nil {
			t.Fatalf("a corrupt e_ehsize must fail the gate:\n%s", out)
		}
	})
	// A static PIE is ET_DYN with a PT_DYNAMIC segment, but it has no loader,
	// no DT_NEEDED and DF_1_PIE set. It is statically linked, so it has no
	// GLIBC symbol versions and must be classified as static instead of
	// failing the gate for lacking them. The objdump stub fails every file
	// other than good-elf, so a misclassification is visible as a gate error.
	t.Run("valid static PIE is accepted without an objdump scan", func(t *testing.T) {
		out, err := run(t, map[string][]byte{"static-pie": agyLane6AStaticPIEElf(false)}, nil, nil)
		if err != nil {
			t.Fatalf("a valid static PIE has no GLIBC requirements and must pass: %v\n%s", err, out)
		}
		if strings.Contains(out, "No GLIBC symbol versions") {
			t.Errorf("a static PIE must not be scanned for GLIBC symbol versions:\n%s", out)
		}
	})
	t.Run("static PIE with DT_NEEDED stays dynamic", func(t *testing.T) {
		if out, err := run(t, map[string][]byte{"dynamic-pie": agyLane6AStaticPIEElf(true)}, nil, nil); err == nil {
			t.Fatalf("a PIE with an external dependency must be scanned as dynamic:\n%s", out)
		}
	})
	t.Run("compiled static PIE is accepted", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no POSIX C toolchain")
		}
		cc, err := exec.LookPath("cc")
		if err != nil {
			cc, err = exec.LookPath("gcc")
		}
		if err != nil {
			t.Skip("no C compiler")
		}
		dir := t.TempDir()
		src := filepath.Join(dir, "main.c")
		if err := os.WriteFile(src, []byte("int main(void) { return 0; }\n"), 0600); err != nil {
			t.Fatal(err)
		}
		binaryPath := filepath.Join(dir, "static-pie")
		if out, err := exec.Command(cc, "-static-pie", "-O0", "-o", binaryPath, src).CombinedOutput(); err != nil {
			t.Skipf("cc -static-pie unavailable: %v\n%s", err, out)
		}
		content, err := os.ReadFile(binaryPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(content) < 4 || string(content[:4]) != "\x7fELF" {
			t.Skip("compiler did not produce an ELF executable")
		}
		parsed, err := elfpkg.Open(binaryPath)
		if err != nil {
			t.Skipf("cannot parse the compiled ELF: %v", err)
		}
		for _, program := range parsed.Progs {
			if program.Type == elfpkg.PT_INTERP {
				t.Skip("the compiler emitted a dynamic PIE")
			}
		}
		flags, err := parsed.DynValue(elfpkg.DT_FLAGS_1)
		if err != nil || len(flags) == 0 || flags[0]&0x08000000 == 0 {
			t.Skip("the compiler did not emit DF_1_PIE")
		}
		if needed, err := parsed.DynValue(elfpkg.DT_NEEDED); err == nil && len(needed) != 0 {
			t.Skip("the compiled static PIE still declares shared dependencies")
		}
		out, err := run(t, map[string][]byte{"static-pie": content}, nil, nil)
		if err != nil {
			t.Fatalf("a compiled static PIE must pass the glibc gate: %v\n%s", err, out)
		}
	})
	t.Run("unreadable ELF fails closed", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can read a mode-000 file")
		}
		out, err := run(t, map[string][]byte{
			"good-elf":   elf,
			"locked-elf": elf,
			"README.md":  []byte("not an ELF file"),
		}, map[string]os.FileMode{"locked-elf": 0}, nil)
		if err == nil {
			t.Fatalf("an unreadable file must fail the gate instead of being skipped:\n%s", out)
		}
		if !strings.Contains(out, "cannot read") {
			t.Errorf("gate failure should name the unreadable file:\n%s", out)
		}
	})
	t.Run("find enumeration failure fails closed", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can read through a mode-000 directory")
		}
		out, err := run(t, map[string][]byte{
			"good-elf":      elf,
			"sealed/hidden": []byte("payload"),
		}, nil, []string{"sealed"})
		if err == nil {
			t.Fatalf("a find enumeration error must fail the gate:\n%s", out)
		}
	})
}

// agyLane6AToolPath resolves a required system tool for the lock fixture.
func agyLane6AToolPath(t *testing.T, name string) string {
	t.Helper()
	target, err := exec.LookPath(name)
	if err != nil {
		t.Fatalf("%s is required by the lock fixture: %v", name, err)
	}
	return target
}

// agyLane6ALockFallbackFixture builds a PATH without flock and with a python3
// that exists but cannot import fcntl, the way Windows CPython behaves. Only
// bash, sh, perl, mkdir and dirname are reachable, so a fallback that still
// tries python3 fails instead of silently skipping the lock.
func agyLane6ALockFallbackFixture(t *testing.T) (bashPath, binDir, lockDir string) {
	t.Helper()
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash unavailable")
	}
	perlPath, err := exec.LookPath("perl")
	if err != nil {
		t.Skip("perl unavailable")
	}
	binDir = t.TempDir()
	for name, target := range map[string]string{
		"perl":    perlPath,
		"sh":      agyLane6AToolPath(t, "sh"),
		"mkdir":   agyLane6AToolPath(t, "mkdir"),
		"dirname": agyLane6AToolPath(t, "dirname"),
	} {
		if err := os.Symlink(target, filepath.Join(binDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(binDir, "python3"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	lockDir = filepath.Join(t.TempDir(), "lock")
	return bashPath, binDir, lockDir
}

func TestAgyLane6AWindowsResourceLockFallsBackWithoutFcntl(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX host")
	}
	bashPath, binDir, lockDir := agyLane6ALockFallbackFixture(t)
	cmd := exec.Command(bashPath, "scripts/with_windows_resource_lock.sh", "sh", "-c", "printf ran")
	cmd.Env = append(os.Environ(),
		"PATH="+binDir,
		"WINDOWS_RESOURCE_LOCK="+filepath.Join(lockDir, "windows-resource.lock"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("a python3 without fcntl must fall back to perl: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ran") {
		t.Fatalf("the command never ran under the fallback lock:\n%s", out)
	}
}

func TestAgyLane6AWindowsResourceLockRetriesTransientOpenFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX host")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores the unreadable lock file mode")
	}
	bashPath, binDir, lockDir := agyLane6ALockFallbackFixture(t)
	if err := os.MkdirAll(lockDir, 0700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(lockDir, "windows-resource.lock")
	if err := os.WriteFile(lockPath, nil, 0000); err != nil {
		t.Fatal(err)
	}
	// Windows surfaces a FileShare.None holder as a failure to open the lock
	// file at all; a briefly unreadable lock models that sharing violation.
	time.AfterFunc(700*time.Millisecond, func() { _ = os.Chmod(lockPath, 0644) })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bashPath, "scripts/with_windows_resource_lock.sh", "sh", "-c", "printf retried")
	cmd.Env = append(os.Environ(),
		"PATH="+binDir,
		"WINDOWS_RESOURCE_LOCK="+lockPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("a transient open failure must be retried until the deadline: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "retried") {
		t.Fatalf("the command never ran after the open failure cleared:\n%s", out)
	}
}

// A portable tarball installed over a pre-manifest binggantv install must
// replace the files it ships while still refusing collisions with user files
// or escaping symlinks when no prior binggantv install exists.
func TestAgyLane6ATarballInstallerUpgradesPreManifestInstall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	root, script := agyLane6AFixture(t, "package_linux.sh")
	if output, err := agyLane6ARun(t, root, script, `
mkdir -p "$ROOT/payload"
write_install_script "$ROOT/payload/install.sh"
`); err != nil {
		t.Fatalf("generate install.sh: %v\n%s", err, output)
	}
	writeFile := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	readFile := func(path string) string {
		t.Helper()
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return string(content)
	}
	runInstaller := func(prefix string) (string, error) {
		t.Helper()
		cmd := exec.Command("sh", filepath.Join(root, "payload", "install.sh"))
		cmd.Env = append(os.Environ(), "PREFIX="+prefix)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	noTempTrees := func(prefix string) {
		t.Helper()
		entries, err := os.ReadDir(filepath.Join(prefix, "lib", "binggantv"))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "lib.binggantv-") {
				t.Errorf("installer left a temporary library tree: %s", entry.Name())
			}
		}
	}

	payload := filepath.Join(root, "payload")
	writeFile(filepath.Join(payload, "binggantv"), "new-binary")
	writeFile(filepath.Join(payload, "lib", "libmpv.so.2"), "new-libmpv")
	writeFile(filepath.Join(payload, "lib", "mpv", "libavcodec.so.60"), "new-codec")
	writeFile(filepath.Join(payload, "lib", ".binggantv-package-files"), "libmpv.so.2\nmpv/libavcodec.so.60\n")

	// 1. A pre-manifest install has the executable but no ownership manifest.
	// Without a manifest the installer cannot tell a legacy package file from a
	// user-supplied library, so a regular-file collision under lib/ is refused
	// and the user's libmpv.so.2 survives untouched.
	prefix := filepath.Join(root, "premanifest")
	libdir := filepath.Join(prefix, "lib", "binggantv", "lib")
	writeFile(filepath.Join(prefix, "lib", "binggantv", "binggantv"), "old-binary")
	writeFile(filepath.Join(libdir, "libmpv.so.2"), "user-libmpv")
	out, err := runInstaller(prefix)
	if err == nil {
		t.Fatalf("a pre-manifest install must not overwrite an unverified lib/ file:\n%s", out)
	}
	for _, want := range []string{"refusing to overwrite", "no package manifest proves"} {
		if !strings.Contains(out, want) {
			t.Errorf("collision error missing %q:\n%s", want, out)
		}
	}
	if got := readFile(filepath.Join(libdir, "libmpv.so.2")); got != "user-libmpv" {
		t.Errorf("the user-supplied libmpv.so.2 was overwritten: %q", got)
	}
	if got := readFile(filepath.Join(prefix, "lib", "binggantv", "binggantv")); got != "old-binary" {
		t.Errorf("a refused install must leave the old binary: %q", got)
	}
	if _, err := os.Stat(filepath.Join(libdir, ".binggantv-package-files")); !os.IsNotExist(err) {
		t.Errorf("a refused install must not write a package manifest: %v", err)
	}

	// 2. A pre-manifest upgrade that replaces the standard executable and adds
	// non-colliding libraries still succeeds, and keeps a user library at an
	// unrelated path.
	upgradePrefix := filepath.Join(root, "premanifest-upgrade")
	upgradeLibdir := filepath.Join(upgradePrefix, "lib", "binggantv", "lib")
	writeFile(filepath.Join(upgradePrefix, "lib", "binggantv", "binggantv"), "old-binary")
	writeFile(filepath.Join(upgradeLibdir, "libuser-custom.so"), "user-library")
	out, err = runInstaller(upgradePrefix)
	if err != nil {
		t.Fatalf("upgrading a pre-manifest install must succeed: %v\n%s", err, out)
	}
	if got := readFile(filepath.Join(upgradePrefix, "lib", "binggantv", "binggantv")); got != "new-binary" {
		t.Errorf("binary = %q, want the new payload", got)
	}
	if got := readFile(filepath.Join(upgradeLibdir, "libmpv.so.2")); got != "new-libmpv" {
		t.Errorf("libmpv.so.2 = %q, want the new payload", got)
	}
	if got := readFile(filepath.Join(upgradeLibdir, "mpv", "libavcodec.so.60")); got != "new-codec" {
		t.Errorf("libavcodec.so.60 = %q, want the new payload", got)
	}
	if got := readFile(filepath.Join(upgradeLibdir, "libuser-custom.so")); got != "user-library" {
		t.Errorf("user-supplied library was changed to %q", got)
	}
	if got := readFile(filepath.Join(upgradeLibdir, ".binggantv-package-files")); got != "libmpv.so.2\nmpv/libavcodec.so.60\n" {
		t.Errorf("package manifest = %q, want this payload's manifest", got)
	}
	noTempTrees(upgradePrefix)

	// 3. Only the launcher wrapper is left, and it points at this install:
	// that still identifies a pre-manifest binggantv installation, so the
	// upgrade proceeds when the payload does not collide with user files.
	wrapperPrefix := filepath.Join(root, "wrapper-only")
	wrapperLibdir := filepath.Join(wrapperPrefix, "lib", "binggantv", "lib")
	writeFile(filepath.Join(wrapperPrefix, "bin", "binggantv"),
		"#!/bin/sh\nlibdir='"+filepath.Join(wrapperPrefix, "lib", "binggantv")+"'\nexec \"$libdir/binggantv\" \"$@\"\n")
	if out, err := runInstaller(wrapperPrefix); err != nil {
		t.Fatalf("a wrapper pointing at the install must be upgraded: %v\n%s", err, out)
	}
	if got := readFile(filepath.Join(wrapperLibdir, "libmpv.so.2")); got != "new-libmpv" {
		t.Errorf("wrapper-only upgrade left libmpv.so.2 = %q", got)
	}

	// 4. A library directory without any binggantv install is not package state,
	// so the user's colliding file must survive.
	unrelated := filepath.Join(root, "unrelated")
	unrelatedLibdir := filepath.Join(unrelated, "lib", "binggantv", "lib")
	writeFile(filepath.Join(unrelatedLibdir, "libmpv.so.2"), "user-library")
	out, err = runInstaller(unrelated)
	if err == nil {
		t.Fatalf("an unrelated library collision must fail:\n%s", out)
	}
	for _, want := range []string{"refusing to overwrite", "not owned by a previous"} {
		if !strings.Contains(out, want) {
			t.Errorf("collision error missing %q:\n%s", want, out)
		}
	}
	if got := readFile(filepath.Join(unrelatedLibdir, "libmpv.so.2")); got != "user-library" {
		t.Errorf("the unrelated library was overwritten: %q", got)
	}

	// 5. A pre-manifest install whose colliding path is a symlink escaping the
	// install root is still refused, and its target is untouched.
	escaping := filepath.Join(root, "escaping")
	escapingLibdir := filepath.Join(escaping, "lib", "binggantv", "lib")
	outside := filepath.Join(root, "outside-target")
	writeFile(filepath.Join(escaping, "lib", "binggantv", "binggantv"), "old-binary")
	writeFile(outside, "keep")
	if err := os.MkdirAll(escapingLibdir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(escapingLibdir, "libmpv.so.2")); err != nil {
		t.Fatal(err)
	}
	out, err = runInstaller(escaping)
	if err == nil {
		t.Fatalf("an escaping symlink must not be overwritten:\n%s", out)
	}
	if !strings.Contains(out, "symbolic link does not stay inside") {
		t.Errorf("symlink refusal missing from output:\n%s", out)
	}
	if got := readFile(outside); got != "keep" {
		t.Errorf("the symlink target was changed to %q", got)
	}
	noTempTrees(escaping)

	// 6. An approved in-tree symlink is package-like state: the payload's
	// regular file replaces the link itself, and the link's target file is
	// never written through.
	symlinkPrefix := filepath.Join(root, "symlink-collision")
	symlinkLibdir := filepath.Join(symlinkPrefix, "lib", "binggantv", "lib")
	writeFile(filepath.Join(symlinkPrefix, "lib", "binggantv", "binggantv"), "old-binary")
	writeFile(filepath.Join(symlinkLibdir, "libmpv-real.so.2"), "target-content")
	if err := os.Symlink("libmpv-real.so.2", filepath.Join(symlinkLibdir, "libmpv.so.2")); err != nil {
		t.Fatal(err)
	}
	if out, err := runInstaller(symlinkPrefix); err != nil {
		t.Fatalf("an in-tree symlink collision must be upgradeable: %v\n%s", err, out)
	}
	info, err := os.Lstat(filepath.Join(symlinkLibdir, "libmpv.so.2"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Errorf("the approved symlink must be replaced by the payload's regular file")
	}
	if got := readFile(filepath.Join(symlinkLibdir, "libmpv.so.2")); got != "new-libmpv" {
		t.Errorf("libmpv.so.2 = %q, want the new payload", got)
	}
	if got := readFile(filepath.Join(symlinkLibdir, "libmpv-real.so.2")); got != "target-content" {
		t.Errorf("the symlink target was overwritten: %q", got)
	}
	noTempTrees(symlinkPrefix)
}

// Releases up to 3625505e shipped no ownership manifest, but their launcher
// put the install's lib directory on LD_LIBRARY_PATH and their installer
// replaced libmpv.so* unconditionally. That signature must let a genuine
// legacy install upgrade, while an ambiguous user file stays refused unless
// the user explicitly authorizes replacing the pre-manifest install with
// --replace-legacy or BINGGANTV_REPLACE_LEGACY=1.
func TestAgyLane6ATarballInstallerUpgradesLegacy3625505eInstall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	root, script := agyLane6AFixture(t, "package_linux.sh")
	if output, err := agyLane6ARun(t, root, script, `
mkdir -p "$ROOT/payload"
write_install_script "$ROOT/payload/install.sh"
`); err != nil {
		t.Fatalf("generate install.sh: %v\n%s", err, output)
	}
	writeFile := func(path string, content []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	readFile := func(path string) string {
		t.Helper()
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return string(content)
	}
	runInstaller := func(prefix string, extraEnv []string, args ...string) (string, error) {
		t.Helper()
		cmd := exec.Command("sh", append([]string{filepath.Join(root, "payload", "install.sh")}, args...)...)
		cmd.Env = append(os.Environ(), "PREFIX="+prefix)
		cmd.Env = append(cmd.Env, extraEnv...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	payload := filepath.Join(root, "payload")
	writeFile(filepath.Join(payload, "binggantv"), []byte("new-binary"))
	writeFile(filepath.Join(payload, "lib", "libmpv.so.2"), []byte("new-libmpv"))
	writeFile(filepath.Join(payload, "lib", "mpv", "libavcodec.so.60"), []byte("new-codec"))
	writeFile(filepath.Join(payload, "lib", ".binggantv-package-files"), []byte("libmpv.so.2\nmpv/libavcodec.so.60\n"))

	// writeLegacyInstall recreates the 3625505e layout: the executable under
	// lib/binggantv, the launcher with the literal libdir and the
	// LD_LIBRARY_PATH block, and bundled ELF libraries with no manifest.
	writeLegacyInstall := func(prefix string, liveLibmpv []byte, withLauncher bool) (libdir string) {
		t.Helper()
		libdir = filepath.Join(prefix, "lib", "binggantv", "lib")
		writeFile(filepath.Join(prefix, "lib", "binggantv", "binggantv"), []byte("old-binary"))
		writeFile(filepath.Join(libdir, "libmpv.so.2"), liveLibmpv)
		writeFile(filepath.Join(libdir, "mpv", "libavcodec.so.60"), agyLane6AMinimalELF(false))
		if withLauncher {
			writeFile(filepath.Join(prefix, "bin", "binggantv"), []byte(
				"#!/bin/sh\nlibdir='"+filepath.Join(prefix, "lib", "binggantv")+"'\n"+
					"export LD_LIBRARY_PATH=\"$libdir/lib${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}\"\n"+
					"exec \"$libdir/binggantv\" \"$@\"\n"))
		}
		return libdir
	}
	assertUpgraded := func(prefix, libdir string) {
		t.Helper()
		if got := readFile(filepath.Join(prefix, "lib", "binggantv", "binggantv")); got != "new-binary" {
			t.Errorf("binary = %q, want the new payload", got)
		}
		if got := readFile(filepath.Join(libdir, "libmpv.so.2")); got != "new-libmpv" {
			t.Errorf("libmpv.so.2 = %q, want the new payload", got)
		}
		if got := readFile(filepath.Join(libdir, "mpv", "libavcodec.so.60")); got != "new-codec" {
			t.Errorf("libavcodec.so.60 = %q, want the new payload", got)
		}
		if got := readFile(filepath.Join(libdir, ".binggantv-package-files")); got != "libmpv.so.2\nmpv/libavcodec.so.60\n" {
			t.Errorf("package manifest = %q, want this payload's manifest", got)
		}
	}

	// 1. A launcher-marked 3625505e install with ELF libraries upgrades without
	// any opt-in: the launcher proves the package created lib/ and the payload
	// only replaces the files that release owned.
	legacy := filepath.Join(root, "legacy-3625505e")
	legacyLibdir := writeLegacyInstall(legacy, agyLane6AMinimalELF(true), true)
	if out, err := runInstaller(legacy, nil); err != nil {
		t.Fatalf("a 3625505e-style install must upgrade: %v\n%s", err, out)
	}
	assertUpgraded(legacy, legacyLibdir)

	// 2. The same layout with a non-ELF file at libmpv.so.2 is ambiguous: the
	// file may be user-supplied, so it stays refused without explicit consent.
	ambiguous := filepath.Join(root, "legacy-ambiguous")
	ambiguousLibdir := writeLegacyInstall(ambiguous, []byte("user-libmpv"), true)
	out, err := runInstaller(ambiguous, nil)
	if err == nil {
		t.Fatalf("a non-ELF libmpv collision must stay refused:\n%s", out)
	}
	for _, want := range []string{"refusing to overwrite", "no package manifest proves"} {
		if !strings.Contains(out, want) {
			t.Errorf("collision error missing %q:\n%s", want, out)
		}
	}
	if got := readFile(filepath.Join(ambiguousLibdir, "libmpv.so.2")); got != "user-libmpv" {
		t.Errorf("the unverified library was overwritten: %q", got)
	}
	if got := readFile(filepath.Join(ambiguous, "lib", "binggantv", "binggantv")); got != "old-binary" {
		t.Errorf("a refused install must leave the old binary: %q", got)
	}
	if _, err := os.Stat(filepath.Join(ambiguousLibdir, ".binggantv-package-files")); !os.IsNotExist(err) {
		t.Errorf("a refused install must not write a package manifest: %v", err)
	}

	// 3. BINGGANTV_REPLACE_LEGACY=1 explicitly authorizes replacing the
	// pre-manifest install, including a libmpv.so.2 the evidence alone rejects.
	envAuthorized := filepath.Join(root, "legacy-env-authorized")
	envLibdir := writeLegacyInstall(envAuthorized, []byte("user-libmpv"), true)
	if out, err := runInstaller(envAuthorized, []string{"BINGGANTV_REPLACE_LEGACY=1"}); err != nil {
		t.Fatalf("BINGGANTV_REPLACE_LEGACY=1 must authorize the upgrade: %v\n%s", err, out)
	}
	assertUpgraded(envAuthorized, envLibdir)

	// 4. --replace-legacy is the equivalent explicit opt-in.
	flagAuthorized := filepath.Join(root, "legacy-flag-authorized")
	flagLibdir := writeLegacyInstall(flagAuthorized, []byte("user-libmpv"), true)
	if out, err := runInstaller(flagAuthorized, nil, "--replace-legacy"); err != nil {
		t.Fatalf("--replace-legacy must authorize the upgrade: %v\n%s", err, out)
	}
	assertUpgraded(flagAuthorized, flagLibdir)

	// 5. The opt-in never reaches an unrelated tree: a launcher-less directory
	// with a user library and no binary is not a pre-manifest install.
	unrelated := filepath.Join(root, "legacy-unrelated")
	unrelatedLibdir := filepath.Join(unrelated, "lib", "binggantv", "lib")
	writeFile(filepath.Join(unrelatedLibdir, "libmpv.so.2"), []byte("user-libmpv"))
	out, err = runInstaller(unrelated, []string{"BINGGANTV_REPLACE_LEGACY=1"})
	if err == nil {
		t.Fatalf("the opt-in must not authorize an unrelated library collision:\n%s", out)
	}
	if got := readFile(filepath.Join(unrelatedLibdir, "libmpv.so.2")); got != "user-libmpv" {
		t.Errorf("the unrelated library was overwritten: %q", got)
	}
}

// A manifest entry or payload destination whose parent component is a symbolic
// link lets rm or cp leave the installation: rm follows the parent link and
// deletes the target's file, and cp writes the payload through it. The
// installer must validate every parent component before removing or overlaying
// anything, and abort with the live tree and the link target untouched.
func TestAgyLane6ATarballInstallerRefusesSymlinkedLibraryParents(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash and symlinks")
	}
	root, script := agyLane6AFixture(t, "package_linux.sh")
	if output, err := agyLane6ARun(t, root, script, `
mkdir -p "$ROOT/payload"
write_install_script "$ROOT/payload/install.sh"
`); err != nil {
		t.Fatalf("generate install.sh: %v\n%s", err, output)
	}
	writeFile := func(path string, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	readFile := func(path string) string {
		t.Helper()
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return string(content)
	}
	runInstaller := func(prefix string) (string, error) {
		t.Helper()
		cmd := exec.Command("sh", filepath.Join(root, "payload", "install.sh"))
		cmd.Env = append(os.Environ(), "PREFIX="+prefix)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	noTempTrees := func(prefix string) {
		t.Helper()
		entries, err := os.ReadDir(filepath.Join(prefix, "lib", "binggantv"))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "lib.binggantv-") {
				t.Errorf("installer left a temporary library tree: %s", entry.Name())
			}
		}
	}

	payload := filepath.Join(root, "payload")
	writeFile(filepath.Join(payload, "binggantv"), "new-binary")
	writeFile(filepath.Join(payload, "lib", "libmpv.so.2"), "new-libmpv")
	writeFile(filepath.Join(payload, "lib", "mpv", "libavcodec.so.60"), "new-codec")
	writeFile(filepath.Join(payload, "lib", ".binggantv-package-files"), "libmpv.so.2\nmpv/libavcodec.so.60\n")

	// 1. A previous manifest names a path under a symlinked parent. The old
	// removal followed the link and deleted the target's file.
	prefix := filepath.Join(root, "manifest-symlink-parent")
	prefixLibdir := filepath.Join(prefix, "lib", "binggantv", "lib")
	outside := filepath.Join(root, "outside-lib")
	writeFile(filepath.Join(prefix, "lib", "binggantv", "binggantv"), "old-binary")
	writeFile(filepath.Join(prefixLibdir, ".binggantv-package-files"), "mpv/libavcodec.so.60\n")
	writeFile(filepath.Join(outside, "libavcodec.so.60"), "outside-keep")
	if err := os.Symlink(outside, filepath.Join(prefixLibdir, "mpv")); err != nil {
		t.Skipf("cannot create a directory symlink: %v", err)
	}
	out, err := runInstaller(prefix)
	if err == nil {
		t.Fatalf("a manifest path under a symlinked parent must abort the install:\n%s", out)
	}
	for _, want := range []string{"refusing to remove", "mpv", "is a symbolic link inside the binggantv install"} {
		if !strings.Contains(out, want) {
			t.Errorf("manifest-parent refusal missing %q:\n%s", want, out)
		}
	}
	if got := readFile(filepath.Join(outside, "libavcodec.so.60")); got != "outside-keep" {
		t.Errorf("the symlinked parent's file was changed to %q", got)
	}
	if got := readFile(filepath.Join(prefix, "lib", "binggantv", "binggantv")); got != "old-binary" {
		t.Errorf("a refused install must leave the old binary: %q", got)
	}
	if got := readFile(filepath.Join(prefixLibdir, ".binggantv-package-files")); got != "mpv/libavcodec.so.60\n" {
		t.Errorf("a refused install must leave the live manifest: %q", got)
	}
	noTempTrees(prefix)

	// 2. A pre-manifest install with a symlinked parent that does not yet hold
	// the payload file. The old overlay copied through the link and created the
	// file outside the installation.
	overlayPrefix := filepath.Join(root, "payload-symlink-parent")
	overlayLibdir := filepath.Join(overlayPrefix, "lib", "binggantv", "lib")
	overlayOutside := filepath.Join(root, "outside-overlay")
	writeFile(filepath.Join(overlayPrefix, "lib", "binggantv", "binggantv"), "old-binary")
	if err := os.MkdirAll(overlayLibdir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(overlayOutside, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(overlayOutside, filepath.Join(overlayLibdir, "mpv")); err != nil {
		t.Fatal(err)
	}
	out, err = runInstaller(overlayPrefix)
	if err == nil {
		t.Fatalf("a payload destination under a symlinked parent must abort the install:\n%s", out)
	}
	for _, want := range []string{"refusing to overlay", "mpv", "is a symbolic link inside the binggantv install"} {
		if !strings.Contains(out, want) {
			t.Errorf("payload-parent refusal missing %q:\n%s", want, out)
		}
	}
	entries, err := os.ReadDir(overlayOutside)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		t.Errorf("the overlay wrote outside the install: %s", entry.Name())
	}
	if got := readFile(filepath.Join(overlayPrefix, "lib", "binggantv", "binggantv")); got != "old-binary" {
		t.Errorf("a refused install must leave the old binary: %q", got)
	}
	noTempTrees(overlayPrefix)
}

// The launcher is written with mv. A directory at $PREFIX/bin/binggantv makes
// mv move the wrapper inside it, and a symlink to an outside directory makes it
// write through the link; both used to happen after the commit and report
// success. The destination is now validated before the swap.
func TestAgyLane6ATarballInstallerRefusesUnsafeWrapperDestination(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash and symlinks")
	}
	root, script := agyLane6AFixture(t, "package_linux.sh")
	if output, err := agyLane6ARun(t, root, script, `
mkdir -p "$ROOT/payload"
write_install_script "$ROOT/payload/install.sh"
`); err != nil {
		t.Fatalf("generate install.sh: %v\n%s", err, output)
	}
	writeFile := func(path string, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	readFile := func(path string) string {
		t.Helper()
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return string(content)
	}
	runInstaller := func(prefix string) (string, error) {
		t.Helper()
		cmd := exec.Command("sh", filepath.Join(root, "payload", "install.sh"))
		cmd.Env = append(os.Environ(), "PREFIX="+prefix)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	newInstall := func(prefix string) {
		t.Helper()
		writeFile(filepath.Join(prefix, "lib", "binggantv", "binggantv"), "old-binary")
		if err := os.MkdirAll(filepath.Join(prefix, "bin"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(filepath.Join(root, "payload", "binggantv"), "new-binary")

	// 1. A directory in the launcher's place is refused before the swap.
	dirPrefix := filepath.Join(root, "wrapper-dir")
	newInstall(dirPrefix)
	if err := os.MkdirAll(filepath.Join(dirPrefix, "bin", "binggantv"), 0700); err != nil {
		t.Fatal(err)
	}
	out, err := runInstaller(dirPrefix)
	if err == nil {
		t.Fatalf("a directory at bin/binggantv must abort the install:\n%s", out)
	}
	if !strings.Contains(out, "a directory is in the way") {
		t.Errorf("directory refusal missing from output:\n%s", out)
	}
	entries, err := os.ReadDir(filepath.Join(dirPrefix, "bin", "binggantv"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		t.Errorf("the wrapper was moved into the directory: %s", entry.Name())
	}
	if got := readFile(filepath.Join(dirPrefix, "lib", "binggantv", "binggantv")); got != "old-binary" {
		t.Errorf("a refused install must leave the old binary: %q", got)
	}

	// 2. A symlink to an outside directory must not receive the wrapper.
	linkPrefix := filepath.Join(root, "wrapper-link")
	newInstall(linkPrefix)
	outside := filepath.Join(root, "outside-bin")
	if err := os.MkdirAll(outside, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(linkPrefix, "bin", "binggantv")); err != nil {
		t.Skipf("cannot create a directory symlink: %v", err)
	}
	out, err = runInstaller(linkPrefix)
	if err == nil {
		t.Fatalf("a symlinked launcher destination outside the prefix must abort the install:\n%s", out)
	}
	if !strings.Contains(out, "does not stay inside") {
		t.Errorf("symlink refusal missing from output:\n%s", out)
	}
	entries, err = os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		t.Errorf("the wrapper was written through the escaping symlink: %s", entry.Name())
	}
	if got := readFile(filepath.Join(linkPrefix, "lib", "binggantv", "binggantv")); got != "old-binary" {
		t.Errorf("a refused install must leave the old binary: %q", got)
	}

	// 3. A symlink that stays inside the prefix is allowed: the payload's
	// wrapper replaces the link and the link target is never written through.
	insidePrefix := filepath.Join(root, "wrapper-inside")
	newInstall(insidePrefix)
	target := filepath.Join(insidePrefix, "bin", "wrapper-target")
	writeFile(target, "keep")
	if err := os.Symlink("wrapper-target", filepath.Join(insidePrefix, "bin", "binggantv")); err != nil {
		t.Fatal(err)
	}
	if out, err := runInstaller(insidePrefix); err != nil {
		t.Fatalf("an in-prefix launcher symlink must be upgradeable: %v\n%s", err, out)
	}
	info, err := os.Lstat(filepath.Join(insidePrefix, "bin", "binggantv"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Errorf("the launcher symlink must be replaced by the payload's regular file")
	}
	if got := readFile(filepath.Join(insidePrefix, "bin", "binggantv")); !strings.Contains(got, "libdir='") {
		t.Errorf("the installed launcher does not name its library directory: %q", got)
	}
	if got := readFile(target); got != "keep" {
		t.Errorf("the launcher symlink target was overwritten: %q", got)
	}
}

// agyLane6AInstallerFixture generates the tarball installer into a fresh
// payload directory and returns the fixture root, that directory and a runner
// that executes install.sh with PREFIX set.
func agyLane6AInstallerFixture(t *testing.T) (root, payload string, run func(prefix string, env []string, args ...string) (string, error)) {
	t.Helper()
	root, script := agyLane6AFixture(t, "package_linux.sh")
	if output, err := agyLane6ARun(t, root, script, `
mkdir -p "$ROOT/payload"
write_install_script "$ROOT/payload/install.sh"
`); err != nil {
		t.Fatalf("generate install.sh: %v\n%s", err, output)
	}
	payload = filepath.Join(root, "payload")
	run = func(prefix string, env []string, args ...string) (string, error) {
		t.Helper()
		cmd := exec.Command("sh", append([]string{filepath.Join(payload, "install.sh")}, args...)...)
		cmd.Env = append(os.Environ(), "PREFIX="+prefix)
		cmd.Env = append(cmd.Env, env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	return root, payload, run
}

func agyLane6AWriteFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func agyLane6AReadFixtureFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(content)
}

// agyLane6AWriteLegacyInstall recreates the 3625505e layout: the executable
// under lib/binggantv, a launcher that records libdirString literally and
// carries the LD_LIBRARY_PATH block, and bundled ELF libraries with no
// manifest.
func agyLane6AWriteLegacyInstall(t *testing.T, prefix, libdirString string) (libdir string) {
	t.Helper()
	libdir = filepath.Join(prefix, "lib", "binggantv", "lib")
	agyLane6AWriteFixtureFile(t, filepath.Join(prefix, "lib", "binggantv", "binggantv"), "old-binary")
	agyLane6AWriteFixtureFile(t, filepath.Join(prefix, "bin", "binggantv"),
		"#!/bin/sh\nlibdir='"+libdirString+"'\n"+
			"export LD_LIBRARY_PATH=\"$libdir/lib${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}\"\n"+
			"exec \"$libdir/binggantv\" \"$@\"\n")
	return libdir
}

// An install failure must never publish part of an upgrade. The launcher and
// desktop files are staged before any live entry is swapped, so a permission
// error in PREFIX/bin aborts with the old executable, libraries, manifest and
// launcher untouched instead of replacing them and then failing.
func TestAgyLane6ATarballInstallerStagesBeforeSwap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only directory mode")
	}
	root, payload, run := agyLane6AInstallerFixture(t)
	writeFile := func(path, content string) { agyLane6AWriteFixtureFile(t, path, content) }
	readFile := func(path string) string { return agyLane6AReadFixtureFile(t, path) }

	writeFile(filepath.Join(payload, "binggantv"), "new-binary")
	writeFile(filepath.Join(payload, "lib", "libmpv.so.2"), "new-libmpv")
	writeFile(filepath.Join(payload, "lib", ".binggantv-package-files"), "libmpv.so.2\n")
	writeFile(filepath.Join(payload, "binggantv.desktop"), "[Desktop Entry]\nType=Application\nName=binggantv\nExec=binggantv %U\n")
	writeFile(filepath.Join(payload, "binggantv.png"), "png")

	newInstall := func(prefix string) {
		t.Helper()
		writeFile(filepath.Join(prefix, "lib", "binggantv", "binggantv"), "old-binary")
		writeFile(filepath.Join(prefix, "lib", "binggantv", "lib", "libmpv.so.2"), "old-libmpv")
		writeFile(filepath.Join(prefix, "lib", "binggantv", "lib", ".binggantv-package-files"), "libmpv.so.2\n")
		writeFile(filepath.Join(prefix, "bin", "binggantv"), "old-launcher\n")
	}
	assertUntouched := func(prefix string) {
		t.Helper()
		if got := readFile(filepath.Join(prefix, "lib", "binggantv", "binggantv")); got != "old-binary" {
			t.Errorf("a failed install must leave the old executable, got %q", got)
		}
		if got := readFile(filepath.Join(prefix, "lib", "binggantv", "lib", "libmpv.so.2")); got != "old-libmpv" {
			t.Errorf("a failed install must leave the old library, got %q", got)
		}
		if got := readFile(filepath.Join(prefix, "lib", "binggantv", "lib", ".binggantv-package-files")); got != "libmpv.so.2\n" {
			t.Errorf("a failed install must leave the old manifest, got %q", got)
		}
		if got := readFile(filepath.Join(prefix, "bin", "binggantv")); got != "old-launcher\n" {
			t.Errorf("a failed install must leave the old launcher, got %q", got)
		}
	}

	// 1. PREFIX/bin is not writable: the launcher cannot be staged, so the
	// executable and libraries must not have been replaced either.
	readOnly := filepath.Join(root, "bin-readonly")
	newInstall(readOnly)
	binDir := filepath.Join(readOnly, "bin")
	if err := os.Chmod(binDir, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(binDir, 0755) })
	out, err := run(readOnly, nil)
	if err == nil {
		t.Fatalf("an unwritable launcher directory must fail the install:\n%s", out)
	}
	if !strings.Contains(out, "cannot stage") {
		t.Errorf("the staging failure should be reported before any swap:\n%s", out)
	}
	assertUntouched(readOnly)
	if _, statErr := os.Stat(filepath.Join(readOnly, "share", "applications", "binggantv.desktop")); !os.IsNotExist(statErr) {
		t.Errorf("an aborted install must not publish the desktop entry, got %v", statErr)
	}
	entries, err := os.ReadDir(binDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".binggantv-wrapper") {
			t.Errorf("an aborted install left a staged launcher: %s", entry.Name())
		}
	}

	// 2. A directory where the desktop entry belongs is refused while staging,
	// before the executable swap, instead of failing after the commit.
	desktopBlocked := filepath.Join(root, "desktop-blocked")
	newInstall(desktopBlocked)
	if err := os.MkdirAll(filepath.Join(desktopBlocked, "share", "applications", "binggantv.desktop"), 0700); err != nil {
		t.Fatal(err)
	}
	out, err = run(desktopBlocked, nil)
	if err == nil {
		t.Fatalf("a directory at the desktop entry destination must fail the install:\n%s", out)
	}
	if !strings.Contains(out, "a directory is in the way") {
		t.Errorf("the desktop destination refusal is missing:\n%s", out)
	}
	assertUntouched(desktopBlocked)
	if _, statErr := os.Stat(filepath.Join(desktopBlocked, "share", "icons", "hicolor", "256x256", "apps", "binggantv.png")); !os.IsNotExist(statErr) {
		t.Errorf("an aborted install must not publish the icon, got %v", statErr)
	}
}

// An upgrade to an edition without bundled libraries must remove the previous
// bundle when the user explicitly authorizes replacing the pre-manifest
// install. libmpv.so* is the package's own known name and is removed on the
// launcher evidence alone, but the dependency names under mpv/ are arbitrary
// and could be user files, so --replace-legacy is what authorizes removing
// them. Non-shared-object user files still survive.
func TestAgyLane6ATarballInstallerRemovesLegacyLibrariesWithoutPayloadLibraries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	root, payload, run := agyLane6AInstallerFixture(t)
	agyLane6AWriteFixtureFile(t, filepath.Join(payload, "binggantv"), "new-binary")

	prefix := filepath.Join(root, "legacy-nolib")
	libdir := agyLane6AWriteLegacyInstall(t, prefix, filepath.Join(prefix, "lib", "binggantv"))
	agyLane6AWriteFixtureFile(t, filepath.Join(libdir, "libmpv.so.2"), string(agyLane6AMinimalELF(true)))
	agyLane6AWriteFixtureFile(t, filepath.Join(libdir, "mpv", "libavcodec.so.60"), string(agyLane6AMinimalELF(false)))
	agyLane6AWriteFixtureFile(t, filepath.Join(libdir, "libuser-custom.so"), "user-library")

	out, err := run(prefix, nil, "--replace-legacy")
	if err != nil {
		t.Fatalf("an authorized legacy install must upgrade to an edition without libraries: %v\n%s", err, out)
	}
	if _, statErr := os.Stat(filepath.Join(libdir, "libmpv.so.2")); !os.IsNotExist(statErr) {
		t.Errorf("the old bundled libmpv must be removed when the payload bundles none, got %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(libdir, "mpv", "libavcodec.so.60")); !os.IsNotExist(statErr) {
		t.Errorf("the old bundled dependency must be removed when the payload bundles none, got %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(libdir, "mpv")); !os.IsNotExist(statErr) {
		t.Errorf("the emptied mpv directory must be pruned, got %v", statErr)
	}
	if got := agyLane6AReadFixtureFile(t, filepath.Join(libdir, "libuser-custom.so")); got != "user-library" {
		t.Errorf("a user library must survive: %q", got)
	}
	if got := agyLane6AReadFixtureFile(t, filepath.Join(prefix, "lib", "binggantv", "binggantv")); got != "new-binary" {
		t.Errorf("binary = %q, want the new payload", got)
	}
	launcher := agyLane6AReadFixtureFile(t, filepath.Join(prefix, "bin", "binggantv"))
	if strings.Contains(launcher, "LD_LIBRARY"+"_PATH") {
		t.Errorf("the upgraded launcher must not keep the legacy library path:\n%s", launcher)
	}
}

// Two spellings of the same prefix (a trailing slash or //) name the same
// installation. The launcher's stored libdir is parsed as data and compared by
// physical directory identity, so an automatic legacy migration is not blocked
// by raw string equality.
func TestAgyLane6ATarballInstallerMatchesEquivalentLegacyPrefixSpelling(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	root, payload, run := agyLane6AInstallerFixture(t)
	agyLane6AWriteFixtureFile(t, filepath.Join(payload, "binggantv"), "new-binary")
	agyLane6AWriteFixtureFile(t, filepath.Join(payload, "lib", "libmpv.so.2"), "new-libmpv")
	agyLane6AWriteFixtureFile(t, filepath.Join(payload, "lib", ".binggantv-package-files"), "libmpv.so.2\n")

	// 1. The launcher records the directory with a doubled slash
	// (PREFIX=/tmp/example/ produces /tmp/example//lib/binggantv).
	same := filepath.Join(root, "prefix-double-slash")
	libdir := agyLane6AWriteLegacyInstall(t, same, same+"//lib/binggantv")
	agyLane6AWriteFixtureFile(t, filepath.Join(libdir, "libmpv.so.2"), string(agyLane6AMinimalELF(true)))
	out, err := run(same, nil)
	if err != nil {
		t.Fatalf("an equivalent prefix spelling must upgrade without --replace-legacy: %v\n%s", err, out)
	}
	if got := agyLane6AReadFixtureFile(t, filepath.Join(libdir, "libmpv.so.2")); got != "new-libmpv" {
		t.Errorf("libmpv.so.2 = %q, want the new payload", got)
	}
	if got := agyLane6AReadFixtureFile(t, filepath.Join(libdir, ".binggantv-package-files")); got != "libmpv.so.2\n" {
		t.Errorf("package manifest = %q, want this payload's manifest", got)
	}

	// 2. A launcher that names a different directory is still not proof of this
	// installation, so the collision stays refused.
	other := filepath.Join(root, "prefix-other")
	otherLibdir := agyLane6AWriteLegacyInstall(t, other, filepath.Join(root, "elsewhere", "lib", "binggantv"))
	agyLane6AWriteFixtureFile(t, filepath.Join(otherLibdir, "libmpv.so.2"), string(agyLane6AMinimalELF(true)))
	out, err = run(other, nil)
	if err == nil {
		t.Fatalf("a launcher naming another directory must not authorize the upgrade:\n%s", out)
	}
	if !strings.Contains(out, "refusing to overwrite") {
		t.Errorf("the collision refusal is missing:\n%s", out)
	}
	if got := agyLane6AReadFixtureFile(t, filepath.Join(otherLibdir, "libmpv.so.2")); got != string(agyLane6AMinimalELF(true)) {
		t.Errorf("the refused library was overwritten")
	}
	if got := agyLane6AReadFixtureFile(t, filepath.Join(other, "lib", "binggantv", "binggantv")); got != "old-binary" {
		t.Errorf("a refused install must leave the old binary: %q", got)
	}

	// 3. The stored path is parsed as data, never evaluated: a launcher whose
	// libdir is a command substitution must not run it.
	marker := filepath.Join(root, "launcher-eval-marker")
	hostile := filepath.Join(root, "prefix-hostile")
	hostileLibdir := agyLane6AWriteLegacyInstall(t, hostile, "$(touch "+marker+")")
	agyLane6AWriteFixtureFile(t, filepath.Join(hostileLibdir, "libmpv.so.2"), string(agyLane6AMinimalELF(true)))
	if out, err := run(hostile, nil); err == nil {
		t.Fatalf("a launcher that does not name this install must not authorize the upgrade:\n%s", out)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Errorf("the launcher's libdir was evaluated instead of parsed as data")
	}
}

// ELF magic alone does not prove a file came from the legacy package. The
// legacy installer shipped shared objects, so only an ET_DYN file without
// PT_INTERP is package state; a copied executable (a PIE, or a non-ET_DYN
// executable) must be refused without explicit opt-in.
func TestAgyLane6ATarballInstallerRefusesNonLibraryELFAsLegacyOwned(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	root, payload, run := agyLane6AInstallerFixture(t)
	agyLane6AWriteFixtureFile(t, filepath.Join(payload, "binggantv"), "new-binary")
	agyLane6AWriteFixtureFile(t, filepath.Join(payload, "lib", "libmpv.so.2"), "new-libmpv")
	agyLane6AWriteFixtureFile(t, filepath.Join(payload, "lib", ".binggantv-package-files"), "libmpv.so.2\n")

	pie := agyLane6AELF64ProgramHeaders(3, 1) // PT_INTERP + PT_LOAD: an executable PIE
	executable := agyLane6AELF64ProgramHeaders(1)
	binary.LittleEndian.PutUint16(executable[16:], 2) // e_type = ET_EXEC

	for _, tc := range []struct {
		name  string
		image []byte
	}{
		{"pie-with-interp", pie},
		{"et-exec", executable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := filepath.Join(root, "legacy-"+tc.name)
			libdir := agyLane6AWriteLegacyInstall(t, prefix, filepath.Join(prefix, "lib", "binggantv"))
			agyLane6AWriteFixtureFile(t, filepath.Join(libdir, "libmpv.so.2"), string(tc.image))
			out, err := run(prefix, nil)
			if err == nil {
				t.Fatalf("an executable at libmpv.so.2 must not be treated as legacy package state:\n%s", out)
			}
			if !strings.Contains(out, "refusing to overwrite") {
				t.Errorf("the collision refusal is missing:\n%s", out)
			}
			if got := agyLane6AReadFixtureFile(t, filepath.Join(libdir, "libmpv.so.2")); got != string(tc.image) {
				t.Errorf("the executable was overwritten")
			}
			if got := agyLane6AReadFixtureFile(t, filepath.Join(prefix, "lib", "binggantv", "binggantv")); got != "old-binary" {
				t.Errorf("a refused install must leave the old binary: %q", got)
			}
		})
	}

	// A genuine ET_DYN shared object stays upgradeable without opt-in.
	t.Run("shared-object", func(t *testing.T) {
		prefix := filepath.Join(root, "legacy-shared-object")
		libdir := agyLane6AWriteLegacyInstall(t, prefix, filepath.Join(prefix, "lib", "binggantv"))
		agyLane6AWriteFixtureFile(t, filepath.Join(libdir, "libmpv.so.2"), string(agyLane6AMinimalELF(true)))
		if out, err := run(prefix, nil); err != nil {
			t.Fatalf("a shared object must remain legacy package state: %v\n%s", err, out)
		}
		if got := agyLane6AReadFixtureFile(t, filepath.Join(libdir, "libmpv.so.2")); got != "new-libmpv" {
			t.Errorf("libmpv.so.2 = %q, want the new payload", got)
		}
	})
}

// The launcher destination validation must follow the complete symbolic link
// chain, not one hop: a link inside the prefix that points at another link
// escaping it used to be accepted. A chain that leaves the prefix, or loops, is
// refused before anything is swapped; an in-prefix chain stays upgradeable.
func TestAgyLane6ATarballInstallerRefusesEscapingLauncherSymlinkChain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash and symlinks")
	}
	root, payload, run := agyLane6AInstallerFixture(t)
	agyLane6AWriteFixtureFile(t, filepath.Join(payload, "binggantv"), "new-binary")

	newInstall := func(prefix string) {
		t.Helper()
		agyLane6AWriteFixtureFile(t, filepath.Join(prefix, "lib", "binggantv", "binggantv"), "old-binary")
		if err := os.MkdirAll(filepath.Join(prefix, "bin"), 0700); err != nil {
			t.Fatal(err)
		}
	}

	// 1. bin/binggantv -> link-two -> a file outside the prefix.
	escaping := filepath.Join(root, "chain-escaping")
	newInstall(escaping)
	outside := filepath.Join(root, "outside-launcher-target")
	agyLane6AWriteFixtureFile(t, outside, "keep")
	if err := os.Symlink("link-two", filepath.Join(escaping, "bin", "binggantv")); err != nil {
		t.Skipf("cannot create a symbolic link: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(escaping, "bin", "link-two")); err != nil {
		t.Fatal(err)
	}
	out, err := run(escaping, nil)
	if err == nil {
		t.Fatalf("an escaping launcher symlink chain must abort the install:\n%s", out)
	}
	if !strings.Contains(out, "does not stay inside") {
		t.Errorf("the chain refusal is missing:\n%s", out)
	}
	if got := agyLane6AReadFixtureFile(t, filepath.Join(escaping, "lib", "binggantv", "binggantv")); got != "old-binary" {
		t.Errorf("a refused install must leave the old binary: %q", got)
	}
	if got := agyLane6AReadFixtureFile(t, outside); got != "keep" {
		t.Errorf("the chain target was changed to %q", got)
	}
	if info, statErr := os.Lstat(filepath.Join(escaping, "bin", "binggantv")); statErr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("a refused install must leave the launcher link in place: %v", statErr)
	}

	// 2. A loop must be detected instead of followed forever.
	looping := filepath.Join(root, "chain-loop")
	newInstall(looping)
	if err := os.Symlink("link-loop", filepath.Join(looping, "bin", "binggantv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("binggantv", filepath.Join(looping, "bin", "link-loop")); err != nil {
		t.Fatal(err)
	}
	out, err = run(looping, nil)
	if err == nil {
		t.Fatalf("a looping launcher symlink chain must abort the install:\n%s", out)
	}
	if !strings.Contains(out, "too deep or loops") {
		t.Errorf("the loop refusal is missing:\n%s", out)
	}
	if got := agyLane6AReadFixtureFile(t, filepath.Join(looping, "lib", "binggantv", "binggantv")); got != "old-binary" {
		t.Errorf("a refused install must leave the old binary: %q", got)
	}

	// 3. A chain that stays inside the prefix is allowed; the payload replaces
	// the first link and never writes through the chain.
	inside := filepath.Join(root, "chain-inside")
	newInstall(inside)
	target := filepath.Join(inside, "bin", "wrapper-target")
	agyLane6AWriteFixtureFile(t, target, "keep")
	if err := os.Symlink("link-two", filepath.Join(inside, "bin", "binggantv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("wrapper-target", filepath.Join(inside, "bin", "link-two")); err != nil {
		t.Fatal(err)
	}
	if out, err := run(inside, nil); err != nil {
		t.Fatalf("an in-prefix launcher symlink chain must be upgradeable: %v\n%s", err, out)
	}
	launcher := filepath.Join(inside, "bin", "binggantv")
	info, err := os.Lstat(launcher)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Errorf("the launcher link chain must be replaced by the payload's regular file")
	}
	if got := agyLane6AReadFixtureFile(t, launcher); !strings.Contains(got, "libdir='") {
		t.Errorf("the installed launcher does not name its library directory: %q", got)
	}
	if got := agyLane6AReadFixtureFile(t, target); got != "keep" {
		t.Errorf("the chain target was overwritten: %q", got)
	}
}

// The generated tarball installer is executed by /bin/sh, which is Dash on
// Debian and Ubuntu and ash on BusyBox systems. A Bash substring expansion
// (${var:offset:length}) inside it is a hard runtime failure on those shells:
// every install and upgrade exits with "Bad substitution". The ELF
// classification that used to slice the ident bytes with Bash syntax now
// reads them with POSIX od, and the whole script must stay inside POSIX sh.
func TestAgyLane6ATarballInstallerGeneratedScriptIsPosixSh(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	root, script := agyLane6AFixture(t, "package_linux.sh")
	if output, err := agyLane6ARun(t, root, script, `
mkdir -p "$ROOT/payload"
write_install_script "$ROOT/payload/install.sh"
`); err != nil {
		t.Fatalf("generate install.sh: %v\n%s", err, output)
	}
	installPath := filepath.Join(root, "payload", "install.sh")
	content := string(agyLane6AReadFile(t, installPath))
	if match := regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*:[0-9]`).FindString(content); match != "" {
		t.Errorf("generated install.sh uses Bash substring expansion %q; Dash and BusyBox ash reject it", match)
	}
	if strings.Contains(content, "[[") {
		t.Errorf("generated install.sh uses the Bash [[ test; use case or test instead")
	}
	if regexp.MustCompile(`(?m)(^|[[:space:]])local[[:space:]]`).MatchString(content) {
		t.Errorf("generated install.sh declares local; POSIX sh has no local builtin")
	}
	if out, err := exec.Command("sh", "-n", installPath).CombinedOutput(); err != nil {
		t.Fatalf("sh -n rejected the generated installer: %v\n%s", err, out)
	}
	shell, err := exec.LookPath("dash")
	if err != nil {
		shell, err = exec.LookPath("sh")
	}
	if err != nil {
		t.Skip("no POSIX shell available")
	}
	// Run a legacy upgrade that reaches the ELF classifier. Before the fix,
	// the Bash-only expansion aborted this path with "Bad substitution".
	agyLane6AWriteFixtureFile(t, filepath.Join(root, "payload", "binggantv"), "new-binary")
	prefix := filepath.Join(root, "prefix")
	libdir := agyLane6AWriteLegacyInstall(t, prefix, filepath.Join(prefix, "lib", "binggantv"))
	agyLane6AWriteFixtureFile(t, filepath.Join(libdir, "libmpv.so.2"), string(agyLane6AMinimalELF(true)))
	cmd := exec.Command(shell, installPath)
	cmd.Env = append(os.Environ(), "PREFIX="+prefix)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s must execute the generated installer without a substitution error: %v\n%s", filepath.Base(shell), err, out)
	}
	if _, statErr := os.Stat(filepath.Join(libdir, "libmpv.so.2")); !os.IsNotExist(statErr) {
		t.Errorf("the legacy libmpv must be classified and removed under %s, got %v", filepath.Base(shell), statErr)
	}
}

// A launcher-marked pre-manifest install proves the package wrote libmpv.so
// and libmpv.so.<N>, whose names are the package's own. Files under lib/mpv/
// have arbitrary dependency names that a user could equally have placed there,
// so an upgrade must preserve them unless --replace-legacy explicitly
// authorizes replacing the pre-manifest install.
func TestAgyLane6ATarballInstallerPreservesAmbiguousLegacyLibraries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	root, payload, run := agyLane6AInstallerFixture(t)
	agyLane6AWriteFixtureFile(t, filepath.Join(payload, "binggantv"), "new-binary")
	sharedObject := string(agyLane6AMinimalELF(false))

	newLegacy := func(name string) (prefix, libdir string) {
		prefix = filepath.Join(root, name)
		libdir = agyLane6AWriteLegacyInstall(t, prefix, filepath.Join(prefix, "lib", "binggantv"))
		agyLane6AWriteFixtureFile(t, filepath.Join(libdir, "libmpv.so.2"), sharedObject)
		agyLane6AWriteFixtureFile(t, filepath.Join(libdir, "mpv", "libuser-added.so"), sharedObject)
		agyLane6AWriteFixtureFile(t, filepath.Join(libdir, "mpv", "libavcodec.so.60"), sharedObject)
		agyLane6AWriteFixtureFile(t, filepath.Join(libdir, "libuser-custom.so"), "user-library")
		return prefix, libdir
	}

	// 1. Without explicit authorization, only the known libmpv names are
	// removed. Every arbitrary shared object under mpv/ stays, whether the
	// legacy package or the user put it there.
	prefix, libdir := newLegacy("legacy-ambiguous-mpv")
	out, err := run(prefix, nil)
	if err != nil {
		t.Fatalf("an unbundled upgrade must not fail on user libraries: %v\n%s", err, out)
	}
	if _, statErr := os.Stat(filepath.Join(libdir, "libmpv.so.2")); !os.IsNotExist(statErr) {
		t.Errorf("the package-owned libmpv must be removed, got %v", statErr)
	}
	for _, name := range []string{"libuser-added.so", "libavcodec.so.60"} {
		if got := agyLane6AReadFixtureFile(t, filepath.Join(libdir, "mpv", name)); got != sharedObject {
			t.Errorf("ambiguous legacy library mpv/%s was removed or changed", name)
		}
	}
	if got := agyLane6AReadFixtureFile(t, filepath.Join(libdir, "libuser-custom.so")); got != "user-library" {
		t.Errorf("a non-ELF user library must survive: %q", got)
	}

	// 2. --replace-legacy is the explicit authorization that permits removing
	// the package's verified shared objects under mpv/. A non-ELF user file
	// still survives because it is not a shared object the legacy installer
	// could have written.
	prefix2, libdir2 := newLegacy("legacy-authorized-mpv")
	out, err = run(prefix2, nil, "--replace-legacy")
	if err != nil {
		t.Fatalf("--replace-legacy must upgrade the legacy bundle: %v\n%s", err, out)
	}
	if _, statErr := os.Stat(filepath.Join(libdir2, "libmpv.so.2")); !os.IsNotExist(statErr) {
		t.Errorf("the authorized legacy libmpv must be removed, got %v", statErr)
	}
	for _, name := range []string{"libuser-added.so", "libavcodec.so.60"} {
		if _, statErr := os.Stat(filepath.Join(libdir2, "mpv", name)); !os.IsNotExist(statErr) {
			t.Errorf("authorized legacy library mpv/%s must be removed, got %v", name, statErr)
		}
	}
	if got := agyLane6AReadFixtureFile(t, filepath.Join(libdir2, "libuser-custom.so")); got != "user-library" {
		t.Errorf("a non-ELF user library must survive authorization: %q", got)
	}
}

// A static PIE executable has ET_DYN but no PT_INTERP, so the old classifier
// mistook `gcc -static-pie` output for a legacy shared object and deleted it.
// DF_1_PIE in PT_DYNAMIC now identifies it as an executable: it is preserved
// on an unbundled upgrade and refuses an unverified payload collision.
func TestAgyLane6ATarballInstallerRefusesStaticPIELegacyLibrary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	root, payload, run := agyLane6AInstallerFixture(t)
	agyLane6AWriteFixtureFile(t, filepath.Join(payload, "binggantv"), "new-binary")
	staticPIE := string(agyLane6AStaticPIEElf(false))

	// 1. An unbundled upgrade must not delete a static PIE executable parked
	// at lib/libmpv.so.2.
	prefix := filepath.Join(root, "legacy-static-pie-nolib")
	libdir := agyLane6AWriteLegacyInstall(t, prefix, filepath.Join(prefix, "lib", "binggantv"))
	agyLane6AWriteFixtureFile(t, filepath.Join(libdir, "libmpv.so.2"), staticPIE)
	if out, err := run(prefix, nil); err != nil {
		t.Fatalf("an unbundled upgrade must succeed: %v\n%s", err, out)
	}
	if got := agyLane6AReadFixtureFile(t, filepath.Join(libdir, "libmpv.so.2")); got != staticPIE {
		t.Errorf("a static PIE executable at libmpv.so.2 must be preserved, not classified as a legacy shared object")
	}

	// 2. A bundled payload collides with the same path. Without a manifest the
	// static PIE is not provably package state, so the collision is refused.
	agyLane6AWriteFixtureFile(t, filepath.Join(payload, "lib", "libmpv.so.2"), "new-libmpv")
	agyLane6AWriteFixtureFile(t, filepath.Join(payload, "lib", ".binggantv-package-files"), "libmpv.so.2\n")
	prefix2 := filepath.Join(root, "legacy-static-pie-collision")
	libdir2 := agyLane6AWriteLegacyInstall(t, prefix2, filepath.Join(prefix2, "lib", "binggantv"))
	agyLane6AWriteFixtureFile(t, filepath.Join(libdir2, "libmpv.so.2"), staticPIE)
	out, err := run(prefix2, nil)
	if err == nil {
		t.Fatalf("a static PIE at a colliding libmpv.so.2 must not be overwritten without authorization:\n%s", out)
	}
	if !strings.Contains(out, "refusing to overwrite") {
		t.Errorf("the collision refusal is missing:\n%s", out)
	}
	if got := agyLane6AReadFixtureFile(t, filepath.Join(libdir2, "libmpv.so.2")); got != staticPIE {
		t.Errorf("the static PIE was overwritten")
	}
}

// A failing publish must restore live entries that were moved aside even when
// they are dangling symbolic links. Rollback used to test only -e, which is
// false for a broken link, so the backup names were left behind and the
// installation lost its entries.
func TestAgyLane6ATarballInstallerRollsBackDanglingLegacySymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash and symlinks")
	}
	root, payload, run := agyLane6AInstallerFixture(t)
	agyLane6AWriteFixtureFile(t, filepath.Join(payload, "binggantv"), "new-binary")
	agyLane6AWriteFixtureFile(t, filepath.Join(payload, "binggantv.desktop"),
		"[Desktop Entry]\nType=Application\nName=binggantv\nExec=binggantv %U\n")
	agyLane6AWriteFixtureFile(t, filepath.Join(payload, "binggantv.png"), "png")

	prefix := filepath.Join(root, "rollback-dangling")
	libbase := filepath.Join(prefix, "lib", "binggantv")
	if err := os.MkdirAll(libbase, 0700); err != nil {
		t.Fatal(err)
	}
	targets := map[string]string{
		"binggantv": filepath.Join(root, "missing-binary"),
		"bin":       filepath.Join(root, "missing-bin-tree"),
		"lib":       filepath.Join(root, "missing-lib-tree"),
	}
	for name, target := range targets {
		if err := os.Symlink(target, filepath.Join(libbase, name)); err != nil {
			t.Skipf("cannot create a symbolic link: %v", err)
		}
	}

	realMv, err := exec.LookPath("mv")
	if err != nil {
		t.Skip("mv unavailable")
	}
	stubDir := filepath.Join(root, "stub-bin")
	if err := os.MkdirAll(stubDir, 0700); err != nil {
		t.Fatal(err)
	}
	// Fail the icon publish (the last commit step) and delegate every other
	// mv, so the installer reaches rollback with the executable, tools and
	// library backups already created.
	stub := "#!/bin/sh\nfor last; do :; done\n" +
		"case \"$last\" in\n*/binggantv.png) printf 'mv: cannot publish %s\\n' \"$last\" >&2; exit 1 ;;\nesac\n" +
		"exec \"" + realMv + "\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(stubDir, "mv"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}

	out, err := run(prefix, []string{"PATH=" + stubDir + string(os.PathListSeparator) + os.Getenv("PATH")})
	if err == nil {
		t.Fatalf("the failed icon publish must fail the install:\n%s", out)
	}
	for name, want := range targets {
		path := filepath.Join(libbase, name)
		info, statErr := os.Lstat(path)
		if statErr != nil {
			t.Errorf("rollback must restore the dangling %s link: %v", name, statErr)
			continue
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("rollback must restore %s as a symbolic link, got %s", name, info.Mode())
			continue
		}
		if got, readErr := os.Readlink(path); readErr != nil || got != want {
			t.Errorf("restored %s link points at %q, want %q", name, got, want)
		}
	}
	entries, err := os.ReadDir(libbase)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".binggantv-old.") {
			t.Errorf("rollback left a backup behind: %s", entry.Name())
		}
	}
}

// The launcher must be contained by the physical prefix even when the
// destination file does not exist yet. A symlinked PREFIX/bin used to receive
// the launcher while the installer exited 0, and a parent symlink that leaves
// the prefix and resolves back inside was accepted as well.
func TestAgyLane6ATarballInstallerRefusesEscapingLauncherParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash and symlinks")
	}
	root, payload, run := agyLane6AInstallerFixture(t)
	agyLane6AWriteFixtureFile(t, filepath.Join(payload, "binggantv"), "new-binary")

	// 1. PREFIX/bin is a symlink to a sibling directory: the launcher must not
	// be staged or published there.
	prefix := filepath.Join(root, "bin-sibling")
	if err := os.MkdirAll(prefix, 0700); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(root, "sibling-bin")
	if err := os.MkdirAll(sibling, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sibling, filepath.Join(prefix, "bin")); err != nil {
		t.Skipf("cannot create a symbolic link: %v", err)
	}
	out, err := run(prefix, nil)
	if err == nil {
		t.Fatalf("a PREFIX/bin symlink outside the prefix must abort the install:\n%s", out)
	}
	if !strings.Contains(out, "does not stay inside") {
		t.Errorf("the launcher parent refusal is missing:\n%s", out)
	}
	if entries, readErr := os.ReadDir(sibling); readErr != nil || len(entries) != 0 {
		t.Errorf("the launcher was written outside the prefix: %v %v", entries, readErr)
	}

	// 2. bin -> an outside directory symlink -> back inside the prefix. The
	// hop itself escapes, so it must be refused before anything is written.
	prefix2 := filepath.Join(root, "bin-hop")
	realbin := filepath.Join(prefix2, "realbin")
	if err := os.MkdirAll(realbin, 0700); err != nil {
		t.Fatal(err)
	}
	hop := filepath.Join(root, "outside-hop")
	if err := os.Symlink(realbin, hop); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hop, filepath.Join(prefix2, "bin")); err != nil {
		t.Fatal(err)
	}
	out, err = run(prefix2, nil)
	if err == nil {
		t.Fatalf("a launcher path that leaves the prefix and returns must abort the install:\n%s", out)
	}
	entries, err := os.ReadDir(realbin)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		t.Errorf("the launcher reached the prefix through the escaping hop: %s", entry.Name())
	}

	// 3. A directory symlink that stays inside the prefix is still supported.
	prefix3 := filepath.Join(root, "bin-inside")
	insideRealbin := filepath.Join(prefix3, "realbin")
	if err := os.MkdirAll(insideRealbin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("realbin", filepath.Join(prefix3, "bin")); err != nil {
		t.Fatal(err)
	}
	if out, err := run(prefix3, nil); err != nil {
		t.Fatalf("an in-prefix PREFIX/bin symlink must be installable: %v\n%s", err, out)
	}
	launcher := filepath.Join(insideRealbin, "binggantv")
	info, err := os.Lstat(launcher)
	if err != nil {
		t.Fatalf("the launcher was not installed through the in-prefix link: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Errorf("the installed launcher must be a regular file")
	}
	if got := agyLane6AReadFixtureFile(t, launcher); !strings.Contains(got, "libdir='") {
		t.Errorf("the installed launcher does not name its library directory: %q", got)
	}
}

// Legacy cleanup classifies every candidate before removing any of them. A
// package alias such as libmpv.so.2 -> libmpv.so.1 used to survive because
// removing libmpv.so.1 first made the alias dangling, so classification of
// libmpv.so.2 failed and the link was left behind.
func TestAgyLane6ATarballInstallerRemovesLegacySymlinkAlias(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash and symlinks")
	}
	root, payload, run := agyLane6AInstallerFixture(t)
	agyLane6AWriteFixtureFile(t, filepath.Join(payload, "binggantv"), "new-binary")

	prefix := filepath.Join(root, "legacy-symlink-alias")
	libdir := agyLane6AWriteLegacyInstall(t, prefix, filepath.Join(prefix, "lib", "binggantv"))
	agyLane6AWriteFixtureFile(t, filepath.Join(libdir, "libmpv.so.1"), string(agyLane6AMinimalELF(false)))
	if err := os.Symlink("libmpv.so.1", filepath.Join(libdir, "libmpv.so.2")); err != nil {
		t.Skipf("cannot create a symbolic link: %v", err)
	}
	if out, err := run(prefix, nil); err != nil {
		t.Fatalf("the aliased legacy install must upgrade: %v\n%s", err, out)
	}
	for _, name := range []string{"libmpv.so.1", "libmpv.so.2"} {
		if _, statErr := os.Lstat(filepath.Join(libdir, name)); !os.IsNotExist(statErr) {
			t.Errorf("legacy cleanup must remove %s, got %v", name, statErr)
		}
	}
}
