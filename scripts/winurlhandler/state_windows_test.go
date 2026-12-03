//go:build windows

package winurlhandler

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// stateTestCurrentUserSID returns the SID of the user running the test.
func stateTestCurrentUserSID(t *testing.T) *windows.SID {
	t.Helper()
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	if user.User.Sid == nil {
		t.Fatal("current process token has no user SID")
	}
	return user.User.Sid
}

// stateTestDACL checks the capture directory ACL contract on a real Windows
// security descriptor: every ACE is an allow ACE for the current user, SYSTEM
// or Administrators, and the inheritance flags are exactly what the call site
// expects. A DACL another local user can use fails the trustee check.
func stateTestDACL(t *testing.T, descriptor *windows.SECURITY_DESCRIPTOR, wantProtected, wantInheritable, wantInherited bool) *windows.ACL {
	t.Helper()
	control, _, err := descriptor.Control()
	if err != nil {
		t.Fatalf("cannot read security descriptor control: %v", err)
	}
	if wantProtected && control&windows.SE_DACL_PROTECTED == 0 {
		t.Error("DACL is not protected: inherited ACEs can widen it")
	}
	dacl, _, err := descriptor.DACL()
	if err != nil || dacl == nil {
		t.Fatalf("security descriptor has no DACL: %v", err)
	}
	if dacl.AceCount != 3 {
		t.Errorf("DACL has %d ACEs, want 3", dacl.AceCount)
	}
	user := stateTestCurrentUserSID(t)
	const oici = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
	for index := uint32(0); index < uint32(dacl.AceCount); index++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, index, &ace); err != nil {
			t.Fatalf("ACE %d: %v", index, err)
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			t.Errorf("ACE %d type = %d, want an allow ACE", index, ace.Header.AceType)
			continue
		}
		trustee := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !trustee.Equals(user) &&
			!trustee.IsWellKnown(windows.WinLocalSystemSid) &&
			!trustee.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
			t.Errorf("ACE %d names %s, which must not access the capture directory", index, trustee)
		}
		if wantInheritable && ace.Header.AceFlags&oici != oici {
			t.Errorf("ACE %d flags = %#x, want OI|CI so children inherit the DACL", index, ace.Header.AceFlags)
		}
		if inherited := ace.Header.AceFlags&windows.INHERITED_ACE != 0; inherited != wantInherited {
			t.Errorf("ACE %d inherited = %v, want %v (flags %#x)", index, inherited, wantInherited, ace.Header.AceFlags)
		}
	}
	return dacl
}

// TestStateDirectorySDDLParsesWithInheritance feeds the SDDL through the same
// Windows parser the helper uses. Every ACE must carry OICI, because the
// capture file relies on inheriting the directory's DACL rather than on a DACL
// of its own.
func TestStateDirectorySDDLParsesWithInheritance(t *testing.T) {
	sid := stateTestCurrentUserSID(t).String()
	descriptor, err := windows.SecurityDescriptorFromString(stateDirectorySDDL(sid))
	if err != nil {
		t.Fatalf("stateDirectorySDDL(%q) is not valid SDDL: %v", sid, err)
	}
	stateTestDACL(t, descriptor, true, true, false)
}

// TestRestrictDirectoryToCurrentUserAppliesInheritableDACL exercises the real
// handle-based path: the directory ends up with a protected, inheritable DACL
// and a capture file created inside inherits it instead of whatever %TEMP%
// grants.
func TestRestrictDirectoryToCurrentUserAppliesInheritableDACL(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "urlscheme-state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := restrictDirectoryToCurrentUser(dir); err != nil {
		t.Fatalf("restrictDirectoryToCurrentUser(%q): %v", dir, err)
	}
	descriptor, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	stateTestDACL(t, descriptor, true, true, false)

	capture := filepath.Join(dir, "binggantv-urlscheme-capture.json")
	if err := os.WriteFile(capture, []byte("{}"), stateFilePerms); err != nil {
		t.Fatal(err)
	}
	fileDescriptor, err := windows.GetNamedSecurityInfo(capture, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	// The inherited DACL may be auto-inherited rather than protected; what
	// matters is that every ACE is ours and came from the directory.
	stateTestDACL(t, fileDescriptor, false, false, true)
}

// TestRestrictDirectoryToCurrentUserRejectsReparsePoint proves the handle is
// opened with FILE_FLAG_OPEN_REPARSE_POINT: a junction planted at the capture
// directory is refused and the directory it points at keeps its security.
func TestRestrictDirectoryToCurrentUserRejectsReparsePoint(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	before, err := windows.GetNamedSecurityInfo(target, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "urlscheme-state")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("cannot create a directory symlink: %v", err)
	}
	if err := restrictDirectoryToCurrentUser(link); err == nil {
		t.Fatal("a reparse point must be refused")
	}
	after, err := windows.GetNamedSecurityInfo(target, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if before.String() != after.String() {
		t.Errorf("the reparse point target's security changed: %s -> %s", before.String(), after.String())
	}
}

// TestEnsureStateDirectoryRejectsReparseAtAppComponents plants a junction at
// each app-owned component in turn. The walk must reject the junction before
// creating anything or rewriting a DACL, and the junction target must stay
// untouched. In particular, a junction at BingganTV used to be followed
// because only the final urlscheme-state directory was checked.
func TestEnsureStateDirectoryRejectsReparseAtAppComponents(t *testing.T) {
	for _, tc := range []struct {
		name string
		link string
	}{
		{name: "BingganTV", link: "BingganTV"},
		{name: "urlscheme-state", link: filepath.Join("BingganTV", "urlscheme-state")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			target := t.TempDir()
			if tc.link == "BingganTV" {
				if err := os.Symlink(target, filepath.Join(base, "BingganTV")); err != nil {
					t.Skipf("cannot create a directory junction: %v", err)
				}
			} else {
				if err := os.Mkdir(filepath.Join(base, "BingganTV"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(base, "BingganTV", "urlscheme-state")); err != nil {
					t.Skipf("cannot create a directory junction: %v", err)
				}
			}
			if _, err := ensureStateDirectory(base); err == nil {
				t.Fatalf("a reparse point at %s must be refused", tc.name)
			}
			if _, err := os.Lstat(filepath.Join(target, "urlscheme-state")); !os.IsNotExist(err) {
				t.Errorf("the junction target gained a state directory: %v", err)
			}
		})
	}
}

// TestEnsureStateDirectoryCreatesAndRestrictsChain exercises the happy path:
// both app-owned components are created as real directories, the final one
// carries the protected owner-only DACL, and a second run is idempotent.
func TestEnsureStateDirectoryCreatesAndRestrictsChain(t *testing.T) {
	base := t.TempDir()
	dir, err := ensureStateDirectory(base)
	if err != nil {
		t.Fatalf("ensureStateDirectory(%q): %v", base, err)
	}
	if want := stateDirectoryPath(base); dir != want {
		t.Errorf("state directory = %q, want %q", dir, want)
	}
	for _, path := range []string{filepath.Join(base, "BingganTV"), dir} {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("Lstat(%q): %v", path, err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			t.Errorf("%q must be a real directory", path)
		}
	}
	descriptor, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	stateTestDACL(t, descriptor, true, true, false)
	if _, err := ensureStateDirectory(base); err != nil {
		t.Errorf("re-running ensureStateDirectory must be idempotent: %v", err)
	}
}
