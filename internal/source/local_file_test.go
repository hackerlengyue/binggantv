package source

import (
	"os"
	"path/filepath"
	"testing"

	"binggantv/internal/model"
)

func TestImportLocalPlaylistPathAndURI(t *testing.T) {
	dir := t.TempDir()
	filename := filepath.Join(dir, "Local #100%.m3u")
	uri, ok := model.LocalFileURL(filepath.ToSlash(filename), nil)
	if !ok {
		t.Fatal(filename)
	}
	if err := os.WriteFile(filename, []byte("\ufeff#EXTM3U\r\n#EXTINF:-1,Local\r\nclips/First Show.mp4\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	want, _ := model.LocalFileURL(filepath.ToSlash(filepath.Join(dir, "clips", "First Show.mp4")), nil)
	for _, input := range []string{filename, uri.String()} {
		cfg, err := ImportLocalFile(input, "")
		if err != nil || cfg.Title != "Local #100%" || len(cfg.Channels) != 1 || cfg.Channels[0].URL() != want.String() {
			t.Fatalf("import %q = %+v, %v", input, cfg, err)
		}
	}
	if _, err := ImportLocalBytes("upload", []byte("#EXTM3U\r\n#EXTINF:-1,Clip\r\nfile:///C:/clip.mp4")); err == nil {
		t.Fatal("unbased upload accepted a local file")
	}
	if err := os.WriteFile(filename, []byte("\ufeff#EXTM3U\r\n#EXT-X-TARGETDURATION:10\r\n#EXTINF:10,\r\npart.ts\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ImportLocalFile(filename, ""); err == nil {
		t.Fatal("imported HLS segments as channels")
	}
}
