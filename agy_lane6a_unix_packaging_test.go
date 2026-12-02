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
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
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
