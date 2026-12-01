package source

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"binggantv/internal/model"
)

func TestImportWindowsExtendedPlaylistPath(t *testing.T) {
	dir := t.TempDir()
	for len(dir) < 300 {
		dir = filepath.Join(dir, strings.Repeat("x", 50))
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "list.txt")
	if err := os.WriteFile(p, []byte("Local,media clip.mp4\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	raw := `\\?\` + p
	if strings.HasPrefix(p, `\\`) {
		raw = `\\?\UNC\` + p[2:]
	}
	cfg, err := ImportLocalFile(raw, "")
	want, _ := model.LocalFileURL(filepath.ToSlash(filepath.Join(dir, "media clip.mp4")), nil)
	if err != nil || len(cfg.Channels) != 1 || cfg.Channels[0].URL() != want.String() {
		t.Fatalf("extended path: %+v, %v", cfg, err)
	}
}
