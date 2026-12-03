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

func TestRemoveUnlinksWhileDeleteSharingReaderIsOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logo.png")
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(reader)

	original := ntSetInformationFile
	t.Cleanup(func() { ntSetInformationFile = original })
	var posixErr error
	var attempted bool
	ntSetInformationFile = func(handle windows.Handle, iosb *windows.IO_STATUS_BLOCK, buf *byte, size, class uint32) error {
		if !attempted {
			attempted = true
			want := uint32(windows.FILE_DISPOSITION_DELETE | windows.FILE_DISPOSITION_POSIX_SEMANTICS | windows.FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE)
			if class != windows.FileDispositionInformationEx || size != 4 {
				t.Fatalf("first disposition class = %d, size = %d", class, size)
			}
			if flags := *(*uint32)(unsafe.Pointer(buf)); flags != want {
				t.Fatalf("first disposition flags = %#x, want %#x", flags, want)
			}
			posixErr = original(handle, iosb, buf, size, class)
			return posixErr
		}
		return original(handle, iosb, buf, size, class)
	}

	if err := Remove(path); err != nil {
		t.Fatalf("Remove with delete-sharing reader = %v", err)
	}
	if !attempted {
		t.Fatal("Remove never attempted a disposition")
	}
	if unsupportedRenameSemantics(posixErr) {
		t.Skipf("test volume lacks POSIX disposition: %v", posixErr)
	}
	if posixErr != nil {
		t.Fatalf("POSIX disposition = %v", posixErr)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("old name survived Remove: %v", err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0o600); err != nil {
		t.Fatalf("reusing the unlinked name: %v", err)
	}
	var data [8]byte
	var read uint32
	if err := windows.ReadFile(reader, data[:], &read, nil); err != nil || string(data[:read]) != "original" {
		t.Fatalf("open reader = %q, %v", data[:read], err)
	}
}

// TestRemoveLegacyRollbackRestoresReadOnlyAttribute drives the legacy
// disposition fallback to a persistent failure and pins the rollback: a file
// that survives the failed delete must still be read-only, never left writable
// by the attribute clear. Retry is allowed to re-open and retry because the
// rollback succeeded.
func TestRemoveLegacyRollbackRestoresReadOnlyAttribute(t *testing.T) {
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

	origSet := ntSetInformationFile
	origCreate := ntCreateFile
	t.Cleanup(func() {
		ntSetInformationFile = origSet
		ntCreateFile = origCreate
	})
	createCalls := 0
	ntCreateFile = func(handle *windows.Handle, access uint32, oa *windows.OBJECT_ATTRIBUTES, iosb *windows.IO_STATUS_BLOCK, allocationSize *int64, attributes, share, disposition, options uint32, eabuffer uintptr, ealength uint32) error {
		createCalls++
		return origCreate(handle, access, oa, iosb, allocationSize, attributes, share, disposition, options, eabuffer, ealength)
	}
	ntSetInformationFile = func(handle windows.Handle, iosb *windows.IO_STATUS_BLOCK, inBuffer *byte, inBufferLen uint32, class uint32) error {
		switch class {
		case windows.FileDispositionInformationEx:
			return windows.STATUS_INVALID_INFO_CLASS
		case windows.FileDispositionInformation:
			return windows.STATUS_ACCESS_DENIED
		}
		return origSet(handle, iosb, inBuffer, inBufferLen, class)
	}
	err = removeIn(root, "logo.png")
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("removeIn(legacy failure) = %v, want ERROR_ACCESS_DENIED", err)
	}
	if createCalls < 2 {
		t.Fatalf("handle opened %d times, want Retry to reopen after the restored rollback", createCalls)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("file did not survive the failed legacy delete: %v", statErr)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o200 != 0 {
		t.Fatal("failed legacy delete left the surviving file writable")
	}
}

// TestRemoveLegacyRollbackFailureJoinsErrorsAndStopsRetry covers the case the
// rollback cannot fix: the original attributes are lost, so Retry must stop
// instead of reopening the file and repeating the damage. Both the disposition
// failure and the restore failure must survive in the returned error.
func TestRemoveLegacyRollbackFailureJoinsErrorsAndStopsRetry(t *testing.T) {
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

	origSet := ntSetInformationFile
	origSetInfo := setFileInformationByHandle
	origCreate := ntCreateFile
	t.Cleanup(func() {
		ntSetInformationFile = origSet
		setFileInformationByHandle = origSetInfo
		ntCreateFile = origCreate
	})
	createCalls := 0
	ntCreateFile = func(handle *windows.Handle, access uint32, oa *windows.OBJECT_ATTRIBUTES, iosb *windows.IO_STATUS_BLOCK, allocationSize *int64, attributes, share, disposition, options uint32, eabuffer uintptr, ealength uint32) error {
		createCalls++
		return origCreate(handle, access, oa, iosb, allocationSize, attributes, share, disposition, options, eabuffer, ealength)
	}
	ntSetInformationFile = func(handle windows.Handle, iosb *windows.IO_STATUS_BLOCK, inBuffer *byte, inBufferLen uint32, class uint32) error {
		switch class {
		case windows.FileDispositionInformationEx:
			return windows.STATUS_INVALID_INFO_CLASS
		case windows.FileDispositionInformation:
			return windows.STATUS_ACCESS_DENIED
		}
		return origSet(handle, iosb, inBuffer, inBufferLen, class)
	}
	restoreErr := errors.New("injected attribute restore failure")
	setInfoCalls := 0
	setFileInformationByHandle = func(handle windows.Handle, class uint32, buf *byte, bufLen uint32) error {
		setInfoCalls++
		if setInfoCalls == 2 {
			return restoreErr
		}
		return origSetInfo(handle, class, buf, bufLen)
	}
	err = removeIn(root, "logo.png")
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("removeIn = %v, want the joined disposition failure", err)
	}
	if !errors.Is(err, restoreErr) {
		t.Fatalf("removeIn = %v, want the joined rollback failure", err)
	}
	if createCalls != 1 {
		t.Fatalf("handle opened %d times, want Retry to stop after the rollback failure", createCalls)
	}
}

// TestRemoveJoinsAttributeReadError covers a failed attribute read during the
// legacy fallback: the disposition failure stays primary, but the read failure
// that prevented a rollback must be reported too.
func TestRemoveJoinsAttributeReadError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "logo.png")
	if err := os.WriteFile(path, []byte("logo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	origSet := ntSetInformationFile
	origInfo := getFileInformationByEx
	t.Cleanup(func() {
		ntSetInformationFile = origSet
		getFileInformationByEx = origInfo
	})
	ntSetInformationFile = func(handle windows.Handle, iosb *windows.IO_STATUS_BLOCK, inBuffer *byte, inBufferLen uint32, class uint32) error {
		switch class {
		case windows.FileDispositionInformationEx:
			return windows.STATUS_INVALID_INFO_CLASS
		}
		return origSet(handle, iosb, inBuffer, inBufferLen, class)
	}
	infoErr := errors.New("injected attribute read failure")
	getFileInformationByEx = func(handle windows.Handle, class uint32, buf *byte, bufLen uint32) error {
		return infoErr
	}
	err = removeIn(root, "logo.png")
	if !errors.Is(err, infoErr) {
		t.Fatalf("removeIn = %v, want the joined attribute read failure", err)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("file vanished despite the failed attribute read: %v", statErr)
	}
}

// TestRemoveThroughHandleRequestsIgnoreReadOnlyAccess pins the access mask the
// deletion handle opens with. FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE
// is only honoured when the handle also grants FILE_WRITE_ATTRIBUTES (MS-FSA
// disposition access check), and FILE_SYNCHRONOUS_IO_NONALERT requires
// SYNCHRONIZE. FILE_READ_ATTRIBUTES is needed by the legacy-disposition
// fallback, which must read the attributes before clearing the read-only bit.
func TestRemoveThroughHandleRequestsIgnoreReadOnlyAccess(t *testing.T) {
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
	if err := removeThroughHandle(root, "missing.jpg"); err == nil {
		t.Fatal("removeThroughHandle with an injected open failure returned nil")
	}
	want := uint32(windows.DELETE | windows.FILE_READ_ATTRIBUTES | windows.FILE_WRITE_ATTRIBUTES | windows.SYNCHRONIZE)
	if requested != want {
		t.Fatalf("remove handle access = %#x, want %#x", requested, want)
	}
}

// TestRemoveThroughHandleFallsBackToLegacyDisposition covers file systems that
// reject FileDispositionInformationEx (FAT32/exFAT/SMB and Windows < 10 1709):
// the read-only attribute is cleared through the open handle and the delete is
// retried with the legacy FileDispositionInformation class.
func TestRemoveThroughHandleFallsBackToLegacyDisposition(t *testing.T) {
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

	original := ntSetInformationFile
	t.Cleanup(func() { ntSetInformationFile = original })
	exAttempts, legacyAttempts := 0, 0
	ntSetInformationFile = func(handle windows.Handle, iosb *windows.IO_STATUS_BLOCK, inBuffer *byte, inBufferLen uint32, class uint32) error {
		switch class {
		case windows.FileDispositionInformationEx:
			exAttempts++
			return windows.STATUS_INVALID_INFO_CLASS
		case windows.FileDispositionInformation:
			legacyAttempts++
			if inBufferLen != 1 || inBuffer == nil || *inBuffer != 1 {
				t.Errorf("legacy disposition payload = (%p, %d), want the single DeleteFile byte", inBuffer, inBufferLen)
			}
			return original(handle, iosb, inBuffer, inBufferLen, class)
		}
		return original(handle, iosb, inBuffer, inBufferLen, class)
	}
	if err := removeThroughHandle(root, "logo.png"); err != nil {
		t.Fatalf("removeThroughHandle via legacy disposition = %v", err)
	}
	if exAttempts != 1 || legacyAttempts != 1 {
		t.Fatalf("disposition attempts: ex=%d legacy=%d, want one each", exAttempts, legacyAttempts)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("read-only file survived the legacy disposition fallback: %v", err)
	}
}

// TestRestoreNoClobberRetriesTransientLinkViolation pins the retry around the
// hard-link publication: a scanner holding the staging file briefly must not
// fail the restore outright.
func TestRestoreNoClobberRetriesTransientLinkViolation(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "backup.jpg")
	dst := filepath.Join(dir, "live.jpg")
	if err := os.WriteFile(src, []byte("backup-frame"), 0o600); err != nil {
		t.Fatal(err)
	}

	original := linkFileFn
	t.Cleanup(func() { linkFileFn = original })
	attempts := 0
	linkFileFn = func(handle windows.Handle, newname string) error {
		attempts++
		if attempts == 1 {
			return windows.ERROR_SHARING_VIOLATION
		}
		return original(handle, newname)
	}
	if err := RestoreNoClobber(src, dst); err != nil {
		t.Fatalf("RestoreNoClobber with a transient sharing violation = %v", err)
	}
	if attempts != 2 {
		t.Fatalf("link attempted %d times, want a retry after the sharing violation", attempts)
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != "backup-frame" {
		t.Fatalf("restored dst = %q, %v", data, err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("src survived a successful restore: %v", err)
	}
}

// TestRestoreNoClobberKeepsConcurrentlyReplacedSource verifies the hard-link
// cleanup only unlinks the file it linked. If another writer replaces src
// before the cleanup runs, the replacement must survive.
func TestRestoreNoClobberKeepsConcurrentlyReplacedSource(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "backup.jpg")
	dst := filepath.Join(dir, "live.jpg")
	if err := os.WriteFile(src, []byte("backup-frame"), 0o600); err != nil {
		t.Fatal(err)
	}

	original := linkFileFn
	t.Cleanup(func() { linkFileFn = original })
	linkFileFn = func(handle windows.Handle, newname string) error {
		if err := original(handle, newname); err != nil {
			return err
		}
		// Simulate another writer replacing src between link and cleanup.
		if err := os.Rename(src, filepath.Join(dir, "moved.jpg")); err != nil {
			return err
		}
		return os.WriteFile(src, []byte("replacement"), 0o600)
	}
	if err := RestoreNoClobber(src, dst); err != nil {
		t.Fatalf("RestoreNoClobber = %v", err)
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != "backup-frame" {
		t.Fatalf("restored dst = %q, %v", data, err)
	}
	if data, err := os.ReadFile(src); err != nil || string(data) != "replacement" {
		t.Fatalf("replacement src was disturbed: %q, %v", data, err)
	}
}

func TestRestoreNoClobberPinsSourceBeforePublishing(t *testing.T) {
	for _, replaceBeforeLink := range []bool{false, true} {
		name := "both names replaced after linking"
		if replaceBeforeLink {
			name = "source name replaced before linking"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "backup.jpg")
			dst := filepath.Join(dir, "live.jpg")
			if err := os.WriteFile(src, []byte("original"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "replacement.jpg"), []byte("replacement"), 0o600); err != nil {
				t.Fatal(err)
			}

			original := linkFileFn
			t.Cleanup(func() { linkFileFn = original })
			linkFileFn = func(handle windows.Handle, newname string) error {
				if !replaceBeforeLink {
					if err := original(handle, newname); err != nil {
						return err
					}
					if err := os.Rename(dst, filepath.Join(dir, "former-live.jpg")); err != nil {
						return err
					}
				}
				if err := os.Rename(src, filepath.Join(dir, "former-backup.jpg")); err != nil {
					return err
				}
				if err := os.Rename(filepath.Join(dir, "replacement.jpg"), src); err != nil {
					return err
				}
				if replaceBeforeLink {
					return original(handle, newname)
				}
				return os.Link(src, newname)
			}

			if err := RestoreNoClobber(src, dst); err != nil {
				t.Fatalf("RestoreNoClobber = %v", err)
			}
			if data, err := os.ReadFile(src); err != nil || string(data) != "replacement" {
				t.Fatalf("source replacement = %q, %v", data, err)
			}
			want := "replacement"
			if replaceBeforeLink {
				want = "original"
			}
			if data, err := os.ReadFile(dst); err != nil || string(data) != want {
				t.Fatalf("destination = %q, %v, want %q", data, err, want)
			}
		})
	}
}

// TestRestoreNoClobberSkipsUnverifiedSource pins the identity check the source
// cleanup performs through the very handle it would delete with: when that
// handle no longer names the linked file, the source must be left alone. The
// injected identity change stands in for a writer that replaced src between the
// hard link and the cleanup.
func TestRestoreNoClobberSkipsUnverifiedSource(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "backup.jpg")
	dst := filepath.Join(dir, "live.jpg")
	if err := os.WriteFile(src, []byte("backup-frame"), 0o600); err != nil {
		t.Fatal(err)
	}

	origCreate := ntCreateFile
	origInfo := getFileInformationByHandle
	t.Cleanup(func() {
		ntCreateFile = origCreate
		getFileInformationByHandle = origInfo
	})
	var cleanupHandle windows.Handle
	ntCreateFile = func(handle *windows.Handle, access uint32, oa *windows.OBJECT_ATTRIBUTES, iosb *windows.IO_STATUS_BLOCK, allocationSize *int64, attributes, share, disposition, options uint32, eabuffer uintptr, ealength uint32) error {
		err := origCreate(handle, access, oa, iosb, allocationSize, attributes, share, disposition, options, eabuffer, ealength)
		if err == nil && access&windows.DELETE != 0 {
			cleanupHandle = *handle
		}
		return err
	}
	identityChecks := 0
	getFileInformationByHandle = func(handle windows.Handle, info *windows.ByHandleFileInformation) error {
		if err := origInfo(handle, info); err != nil {
			return err
		}
		if cleanupHandle != 0 && handle == cleanupHandle {
			identityChecks++
			// Report a file the link did not publish.
			info.FileIndexLow ^= 1
		}
		return nil
	}

	if err := RestoreNoClobber(src, dst); err != nil {
		t.Fatalf("RestoreNoClobber = %v", err)
	}
	if identityChecks != 1 {
		t.Fatalf("source identity checked through the cleanup handle %d times, want once", identityChecks)
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != "backup-frame" {
		t.Fatalf("restored dst = %q, %v", data, err)
	}
	if data, err := os.ReadFile(src); err != nil || string(data) != "backup-frame" {
		t.Fatalf("unverified source was deleted: %q, %v", data, err)
	}
}

// TestRestoreNoClobberDeletesThroughVerifiedHandle pins the single-handle
// cleanup contract: the source is opened without following a reparse point, its
// identity is read through that handle, and the disposition is issued on the
// same handle. A by-name delete after a separate comparison could unlink a
// replacement created at src in between.
func TestRestoreNoClobberDeletesThroughVerifiedHandle(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "backup.jpg")
	dst := filepath.Join(dir, "live.jpg")
	if err := os.WriteFile(src, []byte("backup-frame"), 0o600); err != nil {
		t.Fatal(err)
	}

	origCreate := ntCreateFile
	origSet := ntSetInformationFile
	origInfo := getFileInformationByHandle
	t.Cleanup(func() {
		ntCreateFile = origCreate
		ntSetInformationFile = origSet
		getFileInformationByHandle = origInfo
	})
	var openHandle windows.Handle
	var gotAccess, gotOptions uint32
	ntCreateFile = func(handle *windows.Handle, access uint32, oa *windows.OBJECT_ATTRIBUTES, iosb *windows.IO_STATUS_BLOCK, allocationSize *int64, attributes, share, disposition, options uint32, eabuffer uintptr, ealength uint32) error {
		err := origCreate(handle, access, oa, iosb, allocationSize, attributes, share, disposition, options, eabuffer, ealength)
		if err == nil && access&windows.DELETE != 0 {
			openHandle, gotAccess, gotOptions = *handle, access, options
		}
		return err
	}
	var dispositionHandle windows.Handle
	ntSetInformationFile = func(handle windows.Handle, iosb *windows.IO_STATUS_BLOCK, inBuffer *byte, inBufferLen uint32, class uint32) error {
		if class == windows.FileDispositionInformationEx {
			dispositionHandle = handle
		}
		return origSet(handle, iosb, inBuffer, inBufferLen, class)
	}
	verified := false
	getFileInformationByHandle = func(handle windows.Handle, info *windows.ByHandleFileInformation) error {
		if err := origInfo(handle, info); err != nil {
			return err
		}
		if openHandle != 0 && handle == openHandle {
			verified = true
		}
		return nil
	}

	if err := RestoreNoClobber(src, dst); err != nil {
		t.Fatalf("RestoreNoClobber = %v", err)
	}
	wantAccess := uint32(windows.DELETE | windows.FILE_READ_ATTRIBUTES | windows.FILE_WRITE_ATTRIBUTES | windows.SYNCHRONIZE)
	if gotAccess != wantAccess {
		t.Fatalf("cleanup handle access = %#x, want %#x", gotAccess, wantAccess)
	}
	wantOptions := uint32(windows.FILE_OPEN_REPARSE_POINT | windows.FILE_NON_DIRECTORY_FILE | windows.FILE_SYNCHRONOUS_IO_NONALERT)
	if gotOptions&wantOptions != wantOptions {
		t.Fatalf("cleanup handle options = %#x, want at least %#x", gotOptions, wantOptions)
	}
	if !verified {
		t.Fatal("source identity was not read through the handle used for deletion")
	}
	if openHandle == 0 || dispositionHandle != openHandle {
		t.Fatalf("disposition handle = %v, verified handle = %v", dispositionHandle, openHandle)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("src survived successful cleanup: %v", err)
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != "backup-frame" {
		t.Fatalf("restored dst = %q, %v", data, err)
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

func TestRestoreNoClobberUsesMoveWhenHandleLinkIsUnsupported(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "backup.jpg")
	dst := filepath.Join(dir, "live.jpg")
	if err := os.WriteFile(src, []byte("backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	original := linkFileFn
	t.Cleanup(func() { linkFileFn = original })
	linkFileFn = func(windows.Handle, string) error { return windows.ERROR_NOT_SUPPORTED }
	if err := RestoreNoClobber(src, dst); err != nil {
		t.Fatalf("restore through MoveFileEx = %v", err)
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != "backup" {
		t.Fatalf("destination = %q, %v", data, err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("source survived move: %v", err)
	}
}

func TestRestoreNoClobberMoveFileExFallbackNormalizesLongPaths(t *testing.T) {
	origMove := moveFileExFn
	origFull := fullPathFn
	t.Cleanup(func() {
		moveFileExFn = origMove
		fullPathFn = origFull
	})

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
	if err := moveRestoreNoClobber(src, dst); err != nil {
		t.Fatalf("RestoreNoClobber = %v", err)
	}
	if gotFrom != `\\?\`+src || gotTo != `\\?\`+dst || gotFlags != 0 {
		t.Fatalf("MoveFileEx got (%q, %q, %d); want (%q, %q, 0)", gotFrom, gotTo, gotFlags, `\\?\`+src, `\\?\`+dst)
	}

	uncDir := `\\server\share\` + strings.Repeat("u", 250)
	uncSrc := uncDir + `\stage.jpg`
	uncDst := uncDir + `\live.jpg`
	if err := moveRestoreNoClobber(uncSrc, uncDst); err != nil {
		t.Fatalf("RestoreNoClobber(UNC) = %v", err)
	}
	wantUNCSrc := `\\?\UNC\` + uncSrc[2:]
	wantUNCDst := `\\?\UNC\` + uncDst[2:]
	if gotFrom != wantUNCSrc || gotTo != wantUNCDst || gotFlags != 0 {
		t.Fatalf("MoveFileEx(UNC) got (%q, %q, %d); want (%q, %q, 0)", gotFrom, gotTo, gotFlags, wantUNCSrc, wantUNCDst)
	}
}
