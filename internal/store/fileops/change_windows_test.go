package fileops

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestReplaceRequiresSameDirectory(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "Exports")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(dir, "stage")
	if err := os.WriteFile(staged, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	// A file of the same name in the destination directory must never be
	// mistaken for the requested staging file.
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "stage"), []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Replace(staged, filepath.Join(other, "backup")); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("publish across directories: %v", err)
	}
	alternate := filepath.Join(parent, "exports")
	if _, err := os.Stat(alternate); errors.Is(err, os.ErrNotExist) {
		// Case-sensitive NTFS can hold both spellings independently.
		if err := os.Mkdir(alternate, 0700); err != nil {
			t.Fatal(err)
		}
		if err := Replace(staged, filepath.Join(alternate, "backup")); !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("published across case-sensitive directories: %v", err)
		}
		return
	} else if err != nil {
		t.Fatal(err)
	}
	if err := Replace(staged, filepath.Join(alternate, "backup")); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "backup")); err != nil || string(b) != "new" {
		t.Fatalf("published file = %q, %v", b, err)
	}
}

func TestRemoveClearsReadOnlyAttribute(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "logo.png")
	if err := os.WriteFile(path, []byte("logo"), 0600); err != nil {
		t.Fatal(err)
	}
	// A 0444 mode sets FILE_ATTRIBUTE_READONLY, which makes os.Remove fail with
	// ERROR_ACCESS_DENIED on Windows.
	if err := os.Chmod(path, 0444); err != nil {
		t.Fatal(err)
	}
	if err := Remove(path); err != nil {
		t.Fatalf("Remove(read-only file) = %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("read-only file survived deletion: %v", err)
	}
	if err := Remove(path); !os.IsNotExist(err) {
		t.Fatalf("Remove(missing file) = %v, want a not-exist error", err)
	}
}

// TestRemoveReadOnlyFallbackRunsWhenOrdinaryRemoveDenied forces the initial
// delete to fail with access denied. Go 1.27's os.Remove already clears the
// read-only attribute on ordinary volumes, so the plain Remove test above can
// pass without ever reaching removeReadOnly; this one proves the fallback
// (open by handle, FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE) actually runs and
// succeeds.
func TestRemoveReadOnlyFallbackRunsWhenOrdinaryRemoveDenied(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "logo.png")
	if err := os.WriteFile(path, []byte("logo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	attempts := 0
	denied := func(*os.Root, string) error {
		attempts++
		return windows.ERROR_ACCESS_DENIED
	}
	if err := removeInWith(root, "logo.png", denied); err != nil {
		t.Fatalf("removeInWith(read-only fallback) = %v", err)
	}
	if attempts != 1 {
		t.Fatalf("ordinary remove attempted %d times, want the one denied attempt", attempts)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("read-only file survived the fallback: %v", err)
	}
}

// TestRemoveReadOnlyRequestsIgnoreReadOnlyAccess pins the access mask the
// read-only delete fallback opens with. FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE
// is only honoured when the handle also grants FILE_WRITE_ATTRIBUTES (MS-FSA
// disposition access check), and FILE_SYNCHRONOUS_IO_NONALERT requires
// SYNCHRONIZE.
func TestRemoveReadOnlyRequestsIgnoreReadOnlyAccess(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	original := ntCreateFile
	t.Cleanup(func() { ntCreateFile = original })
	var requested uint32
	ntCreateFile = func(handle *windows.Handle, access uint32, oa *windows.OBJECT_ATTRIBUTES, iosb *windows.IO_STATUS_BLOCK, allocationSize *int64, attributes, share, disposition, options uint32, eabuffer uintptr, ealength uint32) error {
		requested = access
		return windows.STATUS_INVALID_HANDLE
	}
	if err := removeReadOnly(root, "missing.jpg"); err == nil {
		t.Fatal("removeReadOnly with an injected open failure returned nil")
	}
	want := uint32(windows.DELETE | windows.FILE_WRITE_ATTRIBUTES | windows.SYNCHRONIZE)
	if requested != want {
		t.Fatalf("remove handle access = %#x, want %#x", requested, want)
	}
}

type ntEvent struct {
	kind   string
	handle windows.Handle
	access uint32
	class  uint32
}

// TestReplaceReadOnlyClosesAttributeHandleBeforeRename pins the stage-four
// contract: the handle that clears the destination's read-only attribute is
// opened with FILE_READ_ATTRIBUTES|FILE_WRITE_ATTRIBUTES|SYNCHRONIZE and closed
// before the legacy rename is retried, so a file system that refuses to rename
// a file while another handle to it is open cannot fail the retry with a
// sharing violation. A successful retry must not reopen and re-apply the
// original attributes to the replacement file.
func TestReplaceReadOnlyClosesAttributeHandleBeforeRename(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "stage")
	dst := filepath.Join(dir, "target")
	if err := os.WriteFile(src, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dst, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dst, 0o600) })

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	originalCreate := ntCreateFile
	originalSet := ntSetInformationFile
	originalClose := ntCloseHandle
	t.Cleanup(func() {
		ntCreateFile = originalCreate
		ntSetInformationFile = originalSet
		ntCloseHandle = originalClose
	})

	const attributeAccess = uint32(windows.FILE_READ_ATTRIBUTES | windows.FILE_WRITE_ATTRIBUTES | windows.SYNCHRONIZE)
	var events []ntEvent
	ntCreateFile = func(handle *windows.Handle, access uint32, oa *windows.OBJECT_ATTRIBUTES, iosb *windows.IO_STATUS_BLOCK, allocationSize *int64, attributes, share, disposition, options uint32, eabuffer uintptr, ealength uint32) error {
		err := originalCreate(handle, access, oa, iosb, allocationSize, attributes, share, disposition, options, eabuffer, ealength)
		if err == nil && access == attributeAccess {
			events = append(events, ntEvent{kind: "create-attribute", handle: *handle, access: access})
		}
		return err
	}
	ntCloseHandle = func(handle windows.Handle) error {
		events = append(events, ntEvent{kind: "close", handle: handle})
		return originalClose(handle)
	}
	firstLegacy := true
	ntSetInformationFile = func(handle windows.Handle, iosb *windows.IO_STATUS_BLOCK, inBuffer *byte, inBufferLen uint32, class uint32) error {
		events = append(events, ntEvent{kind: "set", handle: handle, class: class})
		switch class {
		case fileRenameInformationEx:
			// Force the legacy-class fallback on every Ex stage.
			return windows.STATUS_NOT_SUPPORTED
		case windows.FileRenameInformation:
			if firstLegacy {
				// The read-only destination makes the first legacy attempt fail;
				// stage four runs and the retry must then succeed.
				firstLegacy = false
				return windows.STATUS_ACCESS_DENIED
			}
			return originalSet(handle, iosb, inBuffer, inBufferLen, class)
		}
		return originalSet(handle, iosb, inBuffer, inBufferLen, class)
	}

	if err := replaceReadOnly(root, "stage", "target"); err != nil {
		t.Fatalf("replaceReadOnly = %v", err)
	}

	attributeCreates, attributeHandle, createIdx, closeIdx, retryIdx, legacyCalls := 0, windows.Handle(0), -1, -1, -1, 0
	for i, ev := range events {
		switch {
		case ev.kind == "create-attribute":
			attributeCreates++
			if createIdx < 0 {
				createIdx, attributeHandle = i, ev.handle
			}
			if ev.access != attributeAccess {
				t.Fatalf("attribute handle access = %#x, want %#x", ev.access, attributeAccess)
			}
		case ev.kind == "close" && attributeHandle != 0 && ev.handle == attributeHandle && closeIdx < 0:
			closeIdx = i
		case ev.kind == "set" && ev.class == windows.FileRenameInformation:
			legacyCalls++
			if legacyCalls == 2 {
				retryIdx = i
			}
		}
	}
	if attributeCreates != 1 || createIdx < 0 {
		t.Fatalf("attribute handles opened %d times, want exactly one stage-four clear", attributeCreates)
	}
	if closeIdx < 0 || closeIdx < createIdx {
		t.Fatalf("attribute handle was not closed (create at %d, close at %d)", createIdx, closeIdx)
	}
	if legacyCalls < 2 || retryIdx < 0 || retryIdx < closeIdx {
		t.Fatalf("legacy rename retry at %d (calls %d), want it after the attribute handle close at %d", retryIdx, legacyCalls, closeIdx)
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != "new" {
		t.Fatalf("published destination = %q, %v", data, err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("staged file survived the rename: %v", err)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o200 == 0 {
		t.Fatal("successful rename restored the read-only attribute onto the replacement file")
	}
}

// TestBuildRenameInfoLayout pins the FILE_RENAME_INFORMATION(_EX) layout the
// legacy fallback depends on: ReplaceIfExists is byte 0 of the flags word and
// RootDirectory stays pointer-aligned on both 32-bit and 64-bit Windows.
func TestBuildRenameInfoLayout(t *testing.T) {
	const name = "target.jpg"
	const root = windows.Handle(0x1234)
	utf16Name, err := windows.UTF16FromString(name)
	if err != nil {
		t.Fatal(err)
	}
	wantSize := int(unsafe.Offsetof(renameInfo{}.name)) + len(utf16Name)*2

	legacy, err := buildRenameInfo(root, name, 1)
	if err != nil {
		t.Fatal(err)
	}
	info := (*renameInfo)(unsafe.Pointer(&legacy[0]))
	if info.flags != 1 || legacy[0] != 1 {
		t.Fatalf("legacy flags = %#x (byte 0 %#x), want ReplaceIfExists=1 in byte 0", info.flags, legacy[0])
	}
	if info.root != root {
		t.Fatalf("RootDirectory = %#x, want %#x", info.root, root)
	}
	if want := unsafe.Offsetof(renameInfo{}.root); want != unsafe.Alignof(uintptr(0)) {
		t.Fatalf("RootDirectory offset = %d, want pointer alignment %d", want, unsafe.Alignof(uintptr(0)))
	}
	if info.nameBytes != uint32((len(utf16Name)-1)*2) {
		t.Fatalf("FileNameLength = %d, want %d", info.nameBytes, (len(utf16Name)-1)*2)
	}
	if len(legacy) < wantSize {
		t.Fatalf("buffer = %d bytes, want at least %d", len(legacy), wantSize)
	}
	got := unsafe.Slice(&info.name[0], len(utf16Name))
	for i := range utf16Name {
		if got[i] != utf16Name[i] {
			t.Fatalf("name[%d] = %#x, want %#x", i, got[i], utf16Name[i])
		}
	}
	if got[len(utf16Name)-1] != 0 {
		t.Fatal("rename name is not NUL terminated")
	}

	exFlags := uint32(windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS | windows.FILE_RENAME_IGNORE_READONLY_ATTRIBUTE)
	ex, err := buildRenameInfo(root, name, exFlags)
	if err != nil {
		t.Fatal(err)
	}
	if got := (*renameInfo)(unsafe.Pointer(&ex[0])).flags; got != exFlags {
		t.Fatalf("Ex flags = %#x, want %#x", got, exFlags)
	}
	if got := unsafe.Sizeof(fileBasicInfo{}); got != 40 {
		t.Fatalf("FILE_BASIC_INFO size = %d, want the kernel's 40 bytes on every architecture", got)
	}
}

// TestUnsupportedRenameSemantics pins the status values that advance the
// rename fallback: the Ex class/flags being unsupported must fall through to a
// simpler class instead of failing the publication outright.
func TestUnsupportedRenameSemantics(t *testing.T) {
	for _, status := range []windows.NTStatus{
		windows.STATUS_INVALID_PARAMETER,
		windows.STATUS_NOT_SUPPORTED,
		windows.STATUS_INVALID_INFO_CLASS,
	} {
		if !unsupportedRenameSemantics(status) {
			t.Errorf("unsupportedRenameSemantics(%v) = false, want the fallback to advance", status)
		}
	}
	for _, status := range []windows.NTStatus{
		windows.STATUS_ACCESS_DENIED,
		windows.STATUS_OBJECT_NAME_COLLISION,
	} {
		if unsupportedRenameSemantics(status) {
			t.Errorf("unsupportedRenameSemantics(%v) = true, want a terminal status", status)
		}
	}
	if unsupportedRenameSemantics(errors.New("not an NTSTATUS")) {
		t.Error("a non-NTSTATUS error advanced the rename fallback")
	}
}

// TestReplaceReadOnlyRollbackSkipsReplacedDestination verifies that when the
// legacy rename retry fails after another writer replaces dst with a different
// file, rollback checks the destination file identity and does not mark the
// unrelated replacement file read-only.
func TestReplaceReadOnlyRollbackSkipsReplacedDestination(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "stage")
	dst := filepath.Join(dir, "target")
	if err := os.WriteFile(src, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dst, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dst, 0o600) })

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	origSet := ntSetInformationFile
	origInfo := getFileInformationByHandle
	t.Cleanup(func() {
		ntSetInformationFile = origSet
		getFileInformationByHandle = origInfo
	})

	infoCalls := 0
	getFileInformationByHandle = func(handle windows.Handle, data *windows.ByHandleFileInformation) error {
		if err := origInfo(handle, data); err != nil {
			return err
		}
		infoCalls++
		if infoCalls == 2 {
			// Simulate another writer having replaced dst with a distinct file
			// identity between clearDestinationReadOnly and rollback.
			data.FileIndexLow++
		}
		return nil
	}
	legacyCalls := 0
	ntSetInformationFile = func(handle windows.Handle, iosb *windows.IO_STATUS_BLOCK, inBuffer *byte, inBufferLen uint32, class uint32) error {
		switch class {
		case fileRenameInformationEx:
			return windows.STATUS_NOT_SUPPORTED
		case windows.FileRenameInformation:
			legacyCalls++
			if legacyCalls == 1 {
				return windows.STATUS_ACCESS_DENIED
			}
			// Simulate concurrent writer replacing dst while our retry fails.
			other := filepath.Join(dir, "other")
			if err := os.WriteFile(other, []byte("other-writer"), 0o600); err != nil {
				return err
			}
			if err := os.Rename(other, dst); err != nil {
				return err
			}
			return windows.STATUS_SHARING_VIOLATION
		}
		return origSet(handle, iosb, inBuffer, inBufferLen, class)
	}

	err = replaceReadOnly(root, "stage", "target")
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("replaceReadOnly = %v, want ERROR_SHARING_VIOLATION", err)
	}
	if info, statErr := os.Stat(dst); statErr != nil {
		t.Fatal(statErr)
	} else if info.Mode().Perm()&0o200 == 0 {
		t.Fatal("rollback marked a replaced destination file read-only")
	}
}

// TestReplaceReadOnlyRollbackReturnsJoinedError verifies that a failure while
// restoring the read-only attribute after a failed legacy rename retry is
// joined into the returned error instead of being silently discarded.
func TestReplaceReadOnlyRollbackReturnsJoinedError(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "stage")
	dst := filepath.Join(dir, "target")
	if err := os.WriteFile(src, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dst, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dst, 0o600) })

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	origRename := rootRename
	origSet := ntSetInformationFile
	origSetInfo := setFileInformationByHandle
	t.Cleanup(func() {
		rootRename = origRename
		ntSetInformationFile = origSet
		setFileInformationByHandle = origSetInfo
	})

	renameCalls := 0
	rootRename = func(*os.Root, string, string) error {
		renameCalls++
		if renameCalls == 1 {
			return windows.ERROR_ACCESS_DENIED
		}
		return os.ErrNotExist
	}
	legacyCalls := 0
	ntSetInformationFile = func(handle windows.Handle, iosb *windows.IO_STATUS_BLOCK, inBuffer *byte, inBufferLen uint32, class uint32) error {
		switch class {
		case fileRenameInformationEx:
			return windows.STATUS_NOT_SUPPORTED
		case windows.FileRenameInformation:
			legacyCalls++
			if legacyCalls == 1 {
				return windows.STATUS_ACCESS_DENIED
			}
			return windows.STATUS_SHARING_VIOLATION
		}
		return origSet(handle, iosb, inBuffer, inBufferLen, class)
	}
	setInfoCalls := 0
	rollbackErr := errors.New("injected rollback failure")
	setFileInformationByHandle = func(handle windows.Handle, class uint32, buf *byte, bufLen uint32) error {
		setInfoCalls++
		if setInfoCalls == 2 {
			return rollbackErr
		}
		return origSetInfo(handle, class, buf, bufLen)
	}

	err = ReplaceIn(root, "stage", "target")
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("ReplaceIn = %v, want ERROR_SHARING_VIOLATION", err)
	}
	if !errors.Is(err, rollbackErr) {
		t.Fatalf("ReplaceIn = %v, want joined rollback error", err)
	}
	if renameCalls != 1 || legacyCalls != 2 || setInfoCalls != 2 {
		t.Fatalf("unexpected retry: ordinary=%d legacy=%d attribute=%d", renameCalls, legacyCalls, setInfoCalls)
	}
}

func TestRestoreNoClobberMoveFileExFallbackNormalizesLongPaths(t *testing.T) {
	origLink := linkFileFn
	origMove := moveFileExFn
	origFull := fullPathFn
	t.Cleanup(func() {
		linkFileFn = origLink
		moveFileExFn = origMove
		fullPathFn = origFull
	})

	linkFileFn = func(_, _ string) error {
		return windows.ERROR_NOT_SUPPORTED
	}
	fullPathFn = func(p string) (string, error) {
		return p, nil
	}

	var gotFrom, gotTo string
	var gotFlags uint32
	moveFileExFn = func(from, to *uint16, flags uint32) error {
		gotFrom = windows.UTF16PtrToString(from)
		gotTo = windows.UTF16PtrToString(to)
		gotFlags = flags
		return nil
	}

	longDir := `C:\` + strings.Repeat("d", 250)
	src := longDir + `\stage.jpg`
	dst := longDir + `\live.jpg`
	if err := RestoreNoClobber(src, dst); err != nil {
		t.Fatalf("RestoreNoClobber = %v", err)
	}
	if gotFrom != `\\?\`+src || gotTo != `\\?\`+dst || gotFlags != 0 {
		t.Fatalf("MoveFileEx got (%q, %q, %d); want (%q, %q, 0)", gotFrom, gotTo, gotFlags, `\\?\`+src, `\\?\`+dst)
	}

	uncDir := `\\server\share\` + strings.Repeat("u", 250)
	uncSrc := uncDir + `\stage.jpg`
	uncDst := uncDir + `\live.jpg`
	if err := RestoreNoClobber(uncSrc, uncDst); err != nil {
		t.Fatalf("RestoreNoClobber(UNC) = %v", err)
	}
	wantUNCSrc := `\\?\UNC\` + uncSrc[2:]
	wantUNCDst := `\\?\UNC\` + uncDst[2:]
	if gotFrom != wantUNCSrc || gotTo != wantUNCDst || gotFlags != 0 {
		t.Fatalf("MoveFileEx(UNC) got (%q, %q, %d); want (%q, %q, 0)", gotFrom, gotTo, gotFlags, wantUNCSrc, wantUNCDst)
	}
}
