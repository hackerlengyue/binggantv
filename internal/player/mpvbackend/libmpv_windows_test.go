package mpvbackend

import (
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"

	"binggantv/internal/player"
)

func TestLibMPVWindowsCandidates(t *testing.T) {
	dir := t.TempDir()
	override := filepath.Join(dir, "custom", "libmpv.dll")
	primary := filepath.Join(dir, "播放器 视频", "mpv-2.dll")
	t.Setenv("BINGGANTV_LIBMPV", primary)
	t.Setenv("KANKAN_LIBMPV", override)
	t.Setenv("MPV_LIBRARY", "")
	want := []string{
		primary, override,
		filepath.Join(dir, "bin", "libmpv-2.dll"),
		filepath.Join(dir, "bin", "mpv-2.dll"),
		filepath.Join(dir, "libmpv-2.dll"),
		filepath.Join(dir, "mpv-2.dll"),
	}
	got := libMPVDLLCandidates(dir)
	if len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
		t.Fatalf("DLL candidates = %q, want prefix %q", got, want)
	}
	for _, path := range got {
		if !filepath.IsAbs(path) {
			t.Errorf("bundled DLL candidate is relative: %q", path)
		}
	}
}

func TestLibMPVWindowsInstallCandidates(t *testing.T) {
	pf := t.TempDir()
	home := t.TempDir()
	t.Setenv("BINGGANTV_LIBMPV", "")
	t.Setenv("KANKAN_LIBMPV", "")
	t.Setenv("MPV_LIBRARY", "")
	t.Setenv("ProgramFiles", pf)
	t.Setenv("LOCALAPPDATA", `relative\AppData`)
	t.Setenv("USERPROFILE", home)
	// Only admin-protected machine-wide roots are probed implicitly; the
	// per-user %LOCALAPPDATA% and scoop directories were removed because the
	// current user can write them.
	want := []string{
		filepath.Join(pf, "mpv.net", "libmpv-2.dll"),
		filepath.Join(pf, "mpv", "libmpv-2.dll"),
		filepath.Join(pf, "mpv.net", "mpv-2.dll"),
		filepath.Join(pf, "mpv", "mpv-2.dll"),
	}
	if got := libMPVDLLCandidates(""); !slices.Equal(got, want) {
		t.Fatalf("DLL candidates = %q, want %q", got, want)
	}
}

func TestLibMPVWindowsRejectsInvalidDiscoveryRoots(t *testing.T) {
	for _, env := range libMPVOverrideEnv {
		t.Setenv(env, "")
	}
	for _, root := range []string{`\\server\share`, `\\?\C:\app`, `\\.\C:\app`, `C:\one\..\two`} {
		t.Setenv("ProgramFiles", root)
		if got := libMPVDLLCandidates(root); len(got) != 0 {
			t.Errorf("DLL candidates for root %q = %q, want none", root, got)
		}
	}
}

func TestLoadMPVDLLContinuesPastMissingExports(t *testing.T) {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	traversal := dir + `\..\` + filepath.Base(dir) + `\kernel32.dll`
	candidates := []string{"libmpv-2.dll", traversal, filepath.Join(dir, "kernel32.dll"), filepath.Join(dir, "ntdll.dll")}
	lib, err := loadMPVDLL(candidates)
	if lib != nil || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("loadMPVDLL = %p, %v", lib, err)
	}
	for _, want := range []string{"must be an absolute path", "kernel32.dll: missing mpv_create", "ntdll.dll: missing mpv_create"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("loadMPVDLL error = %v, missing %q", err, want)
		}
	}
	if got := strings.Count(err.Error(), "must be an absolute path"); got != 2 {
		t.Errorf("loadMPVDLL rejected %d candidate paths by syntax, want 2: %v", got, err)
	}
}

func TestWindowsPuregoPassesSecondDoubleArgument(t *testing.T) {
	if runtime.GOARCH != "amd64" {
		t.Skip("exercises the Windows amd64 positional floating-point ABI")
	}
	dll := windows.NewLazySystemDLL("ucrtbase.dll")
	if err := dll.Load(); err != nil {
		t.Fatal(err)
	}
	var pow func(float64, float64) float64
	if err := bindMPVDLLFunc(windows.Handle(dll.Handle()), &pow, "pow"); err != nil {
		t.Fatal(err)
	}
	if got := pow(2, 3); got != 8 {
		t.Fatalf("pow(2, 3) = %v, want 8", got)
	}
}

func TestLibMPVWindowsDrainsOnlyActivePlaylistErrors(t *testing.T) {
	var events []*mpvEvent
	b := &Backend{
		handle:              1,
		loadFileWithEntryID: func(uintptr, string) (int64, int32) { return 42, 0 },
		lib: &mpvLib{
			command:           func(uintptr, **byte) int32 { return 0 },
			setPropertyString: func(uintptr, *byte, *byte) int32 { return 0 },
			getPropertyString: func(uintptr, *byte) unsafe.Pointer { return nil },
			waitEvent: func(_ uintptr, timeout float64) unsafe.Pointer {
				if timeout != 0 {
					t.Errorf("event drain timeout = %v, want nonblocking", timeout)
				}
				if len(events) == 0 {
					return nil
				}
				event := events[0]
				events = events[1:]
				return unsafe.Pointer(event)
			},
		},
	}
	if err := b.Open(player.BackendOpenRequest{URL: "https://example.test/stream"}); err != nil {
		t.Fatal(err)
	}
	push := func(end mpvEventEndFile) {
		events = append(events, &mpvEvent{eventID: mpvEventIDEndFile, data: unsafe.Pointer(&end)})
	}
	push(mpvEventEndFile{reason: mpvEndFileReasonError, err: -13, playlistEntryID: 41})
	push(mpvEventEndFile{reason: mpvEndFileReasonRedirect, playlistEntryID: 42, playlistInsertID: 103, playlistInsertNumItems: 2})
	b.drainEvents()
	b.pollStats()
	if snap := b.Snapshot(); snap.Error != "" {
		t.Fatalf("old playlist entry set playback error: %q", snap.Error)
	}
	push(mpvEventEndFile{reason: mpvEndFileReasonError, err: -13, playlistEntryID: 104})
	b.drainEvents()
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "loading" || snap.Error != "" {
		t.Fatalf("owned playlist sibling should keep loading: state=%q, error=%q", snap.State, snap.Error)
	}
	push(mpvEventEndFile{reason: mpvEndFileReasonError, err: -13, playlistEntryID: 103})
	b.drainEvents()
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "failed" || snap.Error == "" {
		t.Fatalf("exhausted playlist should fail: state=%q, error=%q", snap.State, snap.Error)
	}
}
