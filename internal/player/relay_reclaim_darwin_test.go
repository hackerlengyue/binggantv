//go:build darwin

package player

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"binggantv/internal/store/fileops"
)

func TestDarwinExtendedACLRejectedOnTempBaseAndNamespace(t *testing.T) {
	t.Run("parent tempBase with inheritable everyone allow ACL is rejected", func(t *testing.T) {
		tempBase := t.TempDir()
		cmd := exec.Command("/bin/chmod", "+a", "everyone allow list,search,add_file,delete_child,directory_inherit", tempBase)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("chmod +a unavailable on this filesystem: %v (%s)", err, out)
		}
		t.Cleanup(func() {
			_ = exec.Command("/bin/chmod", "-N", tempBase).Run()
		})

		if _, err := createLockedFFmpegHLSSessionDir(tempBase); !errors.Is(err, errUntrustedTempBase) {
			t.Fatalf("createLockedFFmpegHLSSessionDir(ACL tempBase) err = %v, want errUntrustedTempBase", err)
		}
		if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 0 {
			t.Fatalf("ReclaimStaleFFmpegHLSDirs(ACL tempBase) = %d, want 0", reclaimed)
		}
	})

	t.Run("0700 namespace with everyone allow ACL is rejected", func(t *testing.T) {
		tempBase := t.TempDir()
		nsRoot, nsPath, err := openOrCreateHLSNamespace(tempBase, true)
		if err != nil {
			t.Fatalf("openOrCreateHLSNamespace: %v", err)
		}
		_ = nsRoot.Close()

		// Place an unlocked orphan inside the namespace, then attach a permissive ACL.
		victimDir := filepath.Join(nsPath, "kankan-hls-acl-victim")
		if err := os.Mkdir(victimDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(nsPath, "kankan-hls-acl-victim.lock"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/chmod", "+a", "everyone allow list,search,add_file,delete_child", nsPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("chmod +a unavailable on this filesystem: %v (%s)", err, out)
		}
		t.Cleanup(func() {
			_ = exec.Command("/bin/chmod", "-N", nsPath).Run()
		})

		if _, err := createLockedFFmpegHLSSessionDir(tempBase); !errors.Is(err, errUntrustedNamespace) {
			t.Fatalf("createLockedFFmpegHLSSessionDir(ACL namespace) err = %v, want errUntrustedNamespace", err)
		}
		if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 0 {
			t.Fatalf("ReclaimStaleFFmpegHLSDirs(ACL namespace) = %d, want 0", reclaimed)
		}
		if _, err := os.Stat(victimDir); err != nil {
			t.Fatalf("victimDir inside ACL-broadened namespace was touched: %v", err)
		}
	})
}

func TestDarwinACLTextIsPrivate(t *testing.T) {
	const ownerUID = 501
	cases := []struct {
		name string
		text string
		want bool
	}{
		{
			name: "owner and root allow plus group deny",
			text: "!#acl 1\nuser:ABCDEF:alice:501:allow:list,search\nuser:FFFFEE:root:0:allow:read\ngroup:ABCDEF:everyone:12:deny:delete\n",
			want: true,
		},
		{
			name: "everyone allow rejected",
			text: "!#acl 1\ngroup:ABCDEF:everyone:12:allow:list,search,add_file\n",
			want: false,
		},
		{
			name: "other user allow rejected",
			text: "!#acl 1\nuser:ABCDEF:bob:502:allow:list\n",
			want: false,
		},
		{
			name: "missing header fails closed",
			text: "user:ABCDEF:alice:501:allow:list\n",
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := fileops.DarwinACLTextIsPrivate(tc.text, ownerUID); got != tc.want {
				t.Fatalf("darwinACLTextIsPrivate = %v, want %v", got, tc.want)
			}
		})
	}
}
