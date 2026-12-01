package preview

import (
	"crypto/sha256"
	"fmt"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func TestCustomLogoStemHashesWindowsReservedNames(t *testing.T) {
	for _, key := range []string{
		"conin$", "conout$", "com0", "lpt0",
		"CONIN$", "CONOUT$", "COM0", "LPT0",
		"conin$.local", "com0.local", "lpt0.local",
	} {
		want := fmt.Sprintf("h~%x", sha256.Sum256([]byte(key)))
		if got := customLogoStem(key); got != want {
			t.Errorf("customLogoStem(%q) = %q, want %q", key, got, want)
		}
	}
}

func TestImportChannelLogoReplacesReadOnlyFile(t *testing.T) {
	src := filepath.Join(t.TempDir(), "logo.jpg")
	dir := t.TempDir()
	const channel = "CONIN$"
	wantPath := filepath.Join(dir, fmt.Sprintf("h~%x.png", sha256.Sum256([]byte("conin$"))))
	importLogo := func(width int) {
		t.Helper()
		data := makeRound54JPEGBytes(t, width, 2, color.RGBA{R: 255, A: 255})
		if err := os.WriteFile(src, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if path, err := ImportChannelLogo(channel, src, dir); err != nil || path != wantPath {
			t.Fatalf("importing %d-pixel logo: path = %q, want %q, err = %v", width, path, wantPath, err)
		}
	}
	importLogo(2)
	if err := os.Chmod(wantPath, 0o444); err != nil {
		t.Fatal(err)
	}
	importLogo(4)
	f, err := os.Open(wantPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if img, err := png.Decode(f); err != nil {
		t.Fatal(err)
	} else if got := img.Bounds().Dx(); got != 4 {
		t.Errorf("replacement width = %d, want 4", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(wantPath) {
		t.Errorf("logo directory after replacement = %v, want only %s", entries, filepath.Base(wantPath))
	}
}

func TestWriteLogoFileAtomicRemovesTempOnReplaceFailure(t *testing.T) {
	dir := t.TempDir()
	const base = "channel.png"
	if err := os.Mkdir(filepath.Join(dir, base), 0o700); err != nil {
		t.Fatal(err)
	}
	if path, err := writeLogoFileAtomic(dir, base, []byte("new logo")); err == nil || path != "" {
		t.Fatalf("replacing directory: path = %q, err = %v", path, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != base || !entries[0].IsDir() {
		t.Errorf("logo directory after failed replacement = %v, want only the original directory %s", entries, base)
	}
}
