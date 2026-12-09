//go:build darwin

package epg

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"binggantv/internal/store/fileops"
)

func wave5SetTempDir(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Setenv("TMP", dir)
		t.Setenv("TEMP", dir)
		return
	}
	t.Setenv("TMPDIR", dir)
}

func TestWave5CalendarDarwinACLTextIsPrivate(t *testing.T) {
	const ownerUID uint32 = 501
	cases := []struct {
		name string
		text string
		want bool
	}{
		{
			name: "empty header only",
			text: "!#acl 1\n",
			want: true,
		},
		{
			name: "owner allow only",
			text: "!#acl 1\nuser:AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE:alice:501:allow:read,write\n",
			want: true,
		},
		{
			name: "root allow only",
			text: "!#acl 1\nuser:FFFFEEEE-DDDD-CCCC-BBBB-AAAA00000000:root:0:allow:read,write\n",
			want: true,
		},
		{
			name: "pure deny entry",
			text: "!#acl 1\ngroup:ABCDEFAB-CDEF-ABCD-EFAB-CDEF0000000C:everyone:12:deny:delete\n",
			want: true,
		},
		{
			name: "everyone allow rejected",
			text: "!#acl 1\ngroup:ABCDEFAB-CDEF-ABCD-EFAB-CDEF0000000C:everyone:12:allow,inherited,file_inherit,directory_inherit:read,write,execute\n",
			want: false,
		},
		{
			name: "other user allow rejected",
			text: "!#acl 1\nuser:11111111-2222-3333-4444-555555555555:bob:502:allow:read\n",
			want: false,
		},
		{
			name: "malformed header rejected",
			text: "not-an-acl\n",
			want: false,
		},
		{
			name: "malformed line rejected",
			text: "!#acl 1\ngarbage\n",
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := fileops.DarwinACLTextIsPrivate(tc.text, ownerUID); got != tc.want {
				t.Fatalf("darwinACLTextIsPrivate(%q) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestWave5CalendarDarwinInheritedACLRejected(t *testing.T) {
	parent := t.TempDir()
	child := filepath.Join(parent, "child")
	t.Cleanup(func() {
		_ = exec.Command("chmod", "-N", child).Run()
		_ = exec.Command("chmod", "-N", parent).Run()
	})

	cmd := exec.Command("chmod", "+a", "everyone allow list,add_file,search,file_inherit,directory_inherit", parent)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("filesystem does not support macOS ACLs: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(child)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("child mode = %o, want 0700", info.Mode().Perm())
	}
	root, err := os.OpenRoot(child)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if calendarDirIsPrivate(root, info) {
		t.Fatal("0700 directory with inherited everyone-allow ACL was accepted as private")
	}

	// Verify defaultCalendarExportDir rejects the ACL-bearing TMPDIR parent and
	// falls back to the user-private cache directory.
	fallbackBase := t.TempDir()
	prevCacheDir := calendarUserCacheDir
	t.Cleanup(func() { calendarUserCacheDir = prevCacheDir })
	calendarUserCacheDir = func() (string, error) { return fallbackBase, nil }
	wave5SetTempDir(t, parent)

	exportRoot, err := defaultCalendarExportDir()
	if err != nil {
		t.Fatalf("defaultCalendarExportDir fallback failed: %v", err)
	}
	defer exportRoot.Close()
	wantPrefix := filepath.Join(fallbackBase, "kankan")
	if !strings.HasPrefix(exportRoot.Name(), wantPrefix) {
		t.Fatalf("export root = %q, want fallback under %q", exportRoot.Name(), wantPrefix)
	}
}
