//go:build windows

package store

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// aclTrustees returns the SIDs named by path's DACL together with the DACL's protected bit.
// It reads the security descriptor with GetNamedSecurityInfo on the path itself, so it sees
// exactly what the OS enforces rather than what the code intended to write.
func aclTrustees(t *testing.T, path string) (sids []*windows.SID, protected bool) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo %s: %v", path, err)
	}
	control, _, err := sd.Control()
	if err != nil {
		t.Fatalf("sd.Control %s: %v", path, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		t.Fatalf("sd.DACL %s: dacl=%v err=%v", path, dacl, err)
	}
	for index := uint32(0); index < uint32(dacl.AceCount); index++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, index, &ace); err != nil {
			t.Fatalf("GetAce %s[%d]: %v", path, index, err)
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			continue
		}
		// A simple allow ACE stores its SID immediately after the 32-bit access mask.
		sids = append(sids, (*windows.SID)((unsafe.Pointer)(&ace.SidStart)))
	}
	return sids, control&windows.SE_DACL_PROTECTED != 0
}

func currentUserSID(t *testing.T) *windows.SID {
	t.Helper()
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		t.Fatalf("OpenCurrentProcessToken: %v", err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatalf("GetTokenUser: %v", err)
	}
	return user.User.Sid
}

// assertOwnerOnly fails unless path's DACL names only the current user, excludes every
// broad principal an NTFS default grants, and is marked protected so directory inheritance
// cannot re-widen it later.
func assertOwnerOnly(t *testing.T, path string, wantInherit bool) {
	t.Helper()
	user := currentUserSID(t)
	sids, protected := aclTrustees(t, path)
	if !protected {
		t.Fatalf("%s: DACL is not protected, so parent ACEs still apply", filepath.Base(path))
	}
	if len(sids) == 0 {
		t.Fatalf("%s: DACL has no allow ACEs", filepath.Base(path))
	}
	for _, sid := range sids {
		if !sid.Equals(user) {
			t.Fatalf("%s: DACL grants %s, want only the current user", filepath.Base(path), sid.String())
		}
		for _, broad := range []windows.WELL_KNOWN_SID_TYPE{
			windows.WinBuiltinUsersSid,
			windows.WinAuthenticatedUserSid,
			windows.WinBuiltinAdministratorsSid,
			windows.WinLocalSystemSid,
		} {
			if sid.IsWellKnown(broad) {
				t.Fatalf("%s: DACL still names broad principal %s", filepath.Base(path), sid.String())
			}
		}
	}
	if wantInherit {
		assertACEInherits(t, path)
	}
}

// assertACEInherits checks the directory's single ACE carries the inherit flags, otherwise a
// database file created inside it would start with no owner ACE at all.
func assertACEInherits(t *testing.T, path string) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo %s: %v", path, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		t.Fatalf("sd.DACL %s: dacl=%v err=%v", path, dacl, err)
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, 0, &ace); err != nil {
		t.Fatalf("GetAce %s: %v", path, err)
	}
	const want = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
	if flags := uint32(ace.Header.AceFlags); flags&want != want {
		t.Fatalf("%s: ACE flags = %#x, want sub-container and sub-object inheritance", path, flags)
	}
}

// TestRedTeam16WindowsDBDirAndSidecarsOwnerOnly covers the P1 finding: the database
// directory, the database file and every sidecar must be reachable only by the current user,
// even though the directory is created under a parent that grants broad inherited access.
func TestRedTeam16WindowsDBDirAndSidecarsOwnerOnly(t *testing.T) {
	base := t.TempDir()
	appDir := filepath.Join(base, "kankan-secure")
	dbPath := filepath.Join(appDir, "kankan.db")

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	// A write forces SQLite to materialise the -wal/-shm sidecars that carry the same
	// plaintext credentials as the database.
	if err := st.SetSetting("k", "v"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}

	assertOwnerOnly(t, appDir, true)
	assertOwnerOnly(t, dbPath, false)
	sawSidecar := false
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Lstat(dbPath + suffix); err != nil {
			continue // SQLite may have checkpointed it away already.
		}
		sawSidecar = true
		assertOwnerOnly(t, dbPath+suffix, false)
	}
	if !sawSidecar {
		t.Fatalf("no -wal/-shm sidecar existed to verify")
	}

	// A sidecar left group-readable by a restore or a permissive backup tool must be
	// re-restricted mid-session, not only at the next Open.
	widened := dbPath + "-wal"
	if _, err := os.Lstat(widened); err == nil {
		if err := widenACLToUsers(t, widened); err != nil {
			t.Fatalf("widen ACL: %v", err)
		}
		if sids, _ := aclTrustees(t, widened); len(sids) < 2 {
			t.Fatalf("test setup: widened sidecar still names %d trustees", len(sids))
		}
		st.tightenSidecarPermissions()
		assertOwnerOnly(t, widened, false)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Close re-checks the paths, so the narrowed ACLs must survive a final tightening pass.
	assertOwnerOnly(t, appDir, true)
	assertOwnerOnly(t, dbPath, false)
}

// TestRedTeam16WindowsExistingPermissiveDBRetightened reopens a database that was written
// before the directory was ever restricted, exactly the upgrade case on a user's machine.
func TestRedTeam16WindowsExistingPermissiveDBRetightened(t *testing.T) {
	appDir := filepath.Join(t.TempDir(), "legacy")
	dbPath := filepath.Join(appDir, "kankan.db")
	if err := os.MkdirAll(appDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := widenACLToUsers(t, appDir); err != nil {
		t.Fatalf("widen dir ACL: %v", err)
	}

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	assertOwnerOnly(t, appDir, true)
	assertOwnerOnly(t, dbPath, false)
}

// TestRedTeam16WindowsRestrictFileToCurrentUserIsIdempotent checks the exported helper that
// owner-only export paths call, and that repeating it converges on the same single-ACE DACL.
func TestRedTeam16WindowsRestrictFileToCurrentUserIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	exportPath := filepath.Join(dir, ".kankan-export-1.tmp")
	if err := os.WriteFile(exportPath, []byte("backup"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := widenACLToUsers(t, exportPath); err != nil {
		t.Fatalf("widen file ACL: %v", err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := RestrictFileToCurrentUser(exportPath); err != nil {
			t.Fatalf("RestrictFileToCurrentUser attempt %d: %v", attempt, err)
		}
		sids, protected := aclTrustees(t, exportPath)
		if !protected || len(sids) != 1 {
			t.Fatalf("attempt %d: DACL has %d trustees, protected=%v", attempt, len(sids), protected)
		}
		assertOwnerOnly(t, exportPath, false)
	}
	// The content must still be readable by us afterwards; tightening cannot be a lockdown.
	if data, err := os.ReadFile(exportPath); err != nil || string(data) != "backup" {
		t.Fatalf("ReadFile after restrict = %q, %v", data, err)
	}
}

// TestRedTeam16WindowsRestrictFileRejectsMissingPath makes sure a failed export surfaces as
// an error instead of silently publishing a file with the directory's broad inherited ACL.
func TestRedTeam16WindowsRestrictFileRejectsMissingPath(t *testing.T) {
	if err := RestrictFileToCurrentUser(filepath.Join(t.TempDir(), "absent.tmp")); err == nil {
		t.Fatal("RestrictFileToCurrentUser on a missing path returned nil, want error")
	}
	if err := RestrictFileToCurrentUser(""); err == nil {
		t.Fatal("RestrictFileToCurrentUser(\"\") returned nil, want error")
	}
}

func TestWindowsRestrictFileRejectsReparsePoint(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := widenACLToUsers(t, target); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
		t.Skip("Windows symlink creation requires Developer Mode or privileges")
	} else if err != nil {
		t.Fatal(err)
	}
	if err := RestrictFileToCurrentUser(link); err == nil {
		t.Fatal("restricted a symlink")
	}
	if _, protected := aclTrustees(t, target); protected {
		t.Fatal("the symlink target's DACL was modified")
	}
}

func TestWindowsPrivateExportTempKeepsDACLAfterRename(t *testing.T) {
	dir := t.TempDir()
	tmp, err := CreatePrivateExportTemp(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Close()
	if reader, err := os.Open(tmp.Name()); err == nil {
		reader.Close()
		t.Fatal("staging file allowed a data open")
	} else if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("open staging file: %v", err)
	}
	if err := RestrictFileToCurrentUser(tmp.Name()); err != nil {
		t.Fatalf("secure staging file while writer is open: %v", err)
	}
	if _, err := tmp.WriteString("backup"); err != nil {
		t.Fatal(err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		t.Fatal(err)
	}
	if err := tmp.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "backup")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PublishExportFile(tmp.Name(), target); err != nil {
		t.Fatal(err)
	}
	assertOwnerOnly(t, target, false)
	if data, err := os.ReadFile(target); err != nil || string(data) != "backup" {
		t.Fatalf("read renamed backup: %q, %v", data, err)
	}
}

// widenACLToUsers grants the builtin Users group access to path, reproducing the inherited
// broad ACL that a file in a shared directory (or one restored by a permissive tool) carries.
func widenACLToUsers(t *testing.T, path string) error {
	t.Helper()
	users, err := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
	if err != nil {
		return err
	}
	var pin runtime.Pinner
	pin.Pin(users)
	defer pin.Unpin()
	entries := []windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.GENERIC_READ | windows.GENERIC_WRITE,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.NO_INHERITANCE,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
			TrusteeValue: windows.TrusteeValueFromSID(users),
		},
	}}
	dacl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil)
}

func TestWindowsDatabaseNamesAndLinkedFiles(t *testing.T) {
	for _, invalid := range []string{`C:\data\CON.db`, `C:\data\live.db:stream`, `C:\data\NUL\data.db`, `C:\data\list.`, `C:\data\list `, `\\.\pipe\stream`, `C:\bad?\data.db`} {
		if validWindowsDatabasePath(invalid) {
			t.Errorf("accepted %q", invalid)
		}
	}
	for _, valid := range []string{`data.db`, `C:\data\101% #1.db`, `\\server\share\data.db`, `\\?\C:\data\long.db`} {
		if !validWindowsDatabasePath(valid) {
			t.Errorf("rejected %q", valid)
		}
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "other")
	staged := filepath.Join(dir, "stage")
	if err := os.WriteFile(target, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(target, staged); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	if err := RestrictFileToCurrentUser(staged); err == nil {
		t.Fatal("changed ACL of multiply linked file")
	}
}

func TestWindowsStoreRejectsRedirectedAncestorBeforeCreation(t *testing.T) {
	base := t.TempDir()
	target := t.TempDir()
	link := filepath.Join(base, "redirect")
	if err := os.Symlink(target, link); errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
		t.Skip("symlink privilege unavailable")
	} else if err != nil {
		t.Fatal(err)
	}
	if s, err := Open(filepath.Join(link, "private", "user.db")); err == nil {
		s.Close()
		t.Fatal("opened store beneath reparse point")
	}
	if _, err := os.Stat(filepath.Join(target, "private")); !os.IsNotExist(err) {
		t.Fatalf("created redirected directory: %v", err)
	}
}
