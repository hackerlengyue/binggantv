package m3u

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestReview6TXTSearchOnlyDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory read permissions")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	search := filepath.Join(dir, "search")
	if err := os.Mkdir(search, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(search, "clip,part.mp4")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(search, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(search, 0o700); err != nil {
			t.Error(err)
		}
	})
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("stat known child in search-only directory: %v", err)
	}
	parseReview6LocalTXT(t, dir, "News,search/clip,part.mp4", "News", "search/clip,part.mp4")
}

func TestReview6DarwinCaseVariantMount(t *testing.T) {
	const mount, alias = "/System/Volumes/Preboot", "/System/Volumes/preboot"
	entries := playlistMountEntries()
	if !slices.ContainsFunc(entries, func(entry playlistMountEntry) bool {
		return entry.mountPoint == mount
	}) {
		t.Skipf("mount fixture unavailable: %s", mount)
	}
	canonical, err := os.Stat(mount)
	if err != nil {
		t.Skipf("mount fixture unavailable: %v", err)
	}
	variant, err := os.Stat(alias)
	if err != nil || !os.SameFile(canonical, variant) {
		t.Skipf("case-variant mount fixture unavailable: %s", alias)
	}
	for _, dir := range []string{mount, alias} {
		target := filepath.Join(dir, t.Name()+"-missing")
		if _, err := playlistStatWithMounts(target, entries); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("lookup below %s = %v, want missing file", dir, err)
		}
	}
}
