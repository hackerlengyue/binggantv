//go:build linux

package mpvbackend

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// RedTeam-16: the explicit KANKAN_LIBMPV / MPV_LIBRARY override must not be
// satisfied out of the current directory. Before this, a relative value such as
// "./libmpv.so" reached purego.Dlopen verbatim, so a .so dropped next to the
// user's working directory was loaded as native code at player startup.
func TestSecLinuxLibMPVOverrideRejectsRelativePaths(t *testing.T) {
	for _, raw := range []string{
		"libmpv.so", "libmpv.so.2",
		"./libmpv.so", "../libmpv.so", "sub/libmpv.so", "./sub/libmpv.so",
		"~/libmpv.so", "lib/libmpv.so.2",
	} {
		if got, err := validateLinuxLibMPVOverride(raw); err == nil {
			t.Errorf("validateLinuxLibMPVOverride(%q) = (%q, nil), want a rejection", raw, got)
		}
	}
}

func TestSecLinuxLibMPVOverrideRejectsBlankAndDirectory(t *testing.T) {
	for _, raw := range []string{"", "   ", "\t\n"} {
		if got, err := validateLinuxLibMPVOverride(raw); err == nil {
			t.Errorf("validateLinuxLibMPVOverride(%q) = (%q, nil), want a rejection", raw, got)
		}
	}
	if got, err := validateLinuxLibMPVOverride(t.TempDir()); err == nil {
		t.Errorf("validateLinuxLibMPVOverride(dir) = (%q, nil), want a rejection", got)
	}
}

func TestSecLinuxLibMPVOverrideRejectsDevice(t *testing.T) {
	if _, err := validateLinuxLibMPVOverride(os.DevNull); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("validateLinuxLibMPVOverride(%q) error = %v, want a regular-file rejection", os.DevNull, err)
	}
}

// A library another local user can rewrite must not be loaded, even when the
// path is absolute: that would turn a per-user write into native code the
// player runs at startup.
func TestSecLinuxLibMPVOverrideRejectsWritableLibrary(t *testing.T) {
	for _, mode := range []os.FileMode{0o666, 0o664, 0o646, 0o777, 0o757, 0o707} {
		path := filepath.Join(t.TempDir(), "libmpv.so.2")
		if err := os.WriteFile(path, []byte("not a real library"), mode); err != nil {
			t.Fatal(err)
		}
		// WriteFile is subject to the umask; force the mode the test is about.
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if got, err := validateLinuxLibMPVOverride(path); err == nil {
			t.Errorf("mode %v: validateLinuxLibMPVOverride(%q) = (%q, nil), want a rejection", mode, path, got)
		}
	}
}

func TestSecLinuxLibMPVOverrideRejectsMissingFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent", "libmpv.so.2")
	if got, err := validateLinuxLibMPVOverride(missing); err == nil {
		t.Errorf("validateLinuxLibMPVOverride(%q) = (%q, nil), want a rejection", missing, got)
	}
}

func TestSecLinuxLibMPVOverrideAcceptsOwnerControlledAbsolutePath(t *testing.T) {
	for _, mode := range []os.FileMode{0o600, 0o644, 0o755, 0o444} {
		path := filepath.Join(t.TempDir(), "libmpv.so.2")
		if err := os.WriteFile(path, []byte("bundle"), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		got, err := validateLinuxLibMPVOverride("  " + path + "\n")
		if err != nil || got != filepath.Clean(path) {
			t.Errorf("mode %v: validateLinuxLibMPVOverride(%q) = (%q, %v), want (%q, nil)", mode, path, got, err, filepath.Clean(path))
		}
	}
}

// A redirected override is judged by the file it resolves to, so a writable
// target cannot be reached through a tidy-looking symlink.
func TestSecLinuxLibMPVOverrideFollowsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real.so")
	if err := os.WriteFile(target, []byte("bundle"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "libmpv.so.2")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := validateLinuxLibMPVOverride(link); err != nil {
		t.Fatalf("owner-controlled symlink rejected: %v", err)
	}
	if err := os.Chmod(target, 0o666); err != nil {
		t.Fatal(err)
	}
	if got, err := validateLinuxLibMPVOverride(link); err == nil {
		t.Errorf("symlink to a writable library accepted as %q", got)
	}
}

// The rejection has to surface as a load error rather than a silent fallback:
// falling back would quietly load a different library than the one configured.
func TestSecLinuxLibMPVOverrideRejectionIsReported(t *testing.T) {
	for _, env := range libMPVOverrideEnv {
		t.Run(env, func(t *testing.T) {
			t.Setenv("BINGGANTV_LIBMPV", "")
			t.Setenv("KANKAN_LIBMPV", "")
			t.Setenv("MPV_LIBRARY", "")
			t.Setenv(env, "./libmpv.so")
			handle, path, err := openLibMPVWith(func(path string, _ int) (uintptr, error) {
				t.Fatalf("attempted to open %q after rejecting %s", path, env)
				return 0, nil
			})
			if handle != 0 || path != "" || err == nil || !strings.Contains(err.Error(), env+": libmpv override must be an absolute path") {
				t.Fatalf("load attempt = (%d, %q, %v), want an invalid override error for %s", handle, path, err, env)
			}
		})
	}
}

func TestLoadLinuxMPVRejectsNullHandleWithoutDlclose(t *testing.T) {
	for _, env := range libMPVOverrideEnv {
		t.Setenv(env, "")
	}
	lib, err := loadLinuxMPV(
		func(string, int) (uintptr, error) { return 0, nil },
		func(uintptr, *mpvLib) error {
			t.Fatal("bind must not be called with a null handle")
			return nil
		},
		func(uintptr) error {
			t.Fatal("dlclose must not be called with a null handle")
			return nil
		},
	)
	if lib != nil || err == nil {
		t.Fatalf("loadLinuxMPV(null handle) = (%v, %v), want (nil, error)", lib, err)
	}
}
