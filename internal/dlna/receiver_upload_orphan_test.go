package dlna

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReceiverStartupSweepsStaleUploads(t *testing.T) {
	root := t.TempDir()
	for _, variable := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(variable, root)
	}
	stale := filepath.Join(root, "kankan-dlna-media-123")
	active := filepath.Join(root, fmt.Sprintf("kankan-dlna-media-%d-456", os.Getpid()))
	unrelated := filepath.Join(root, "kankan-dlna-media-custom")
	for _, dir := range []string{stale, active, unrelated} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(filepath.Join(dir, "upload-old.mp4"))
		if err != nil {
			t.Fatal(err)
		}
		err = errors.Join(f.Truncate(512<<20), f.Close())
		if err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-48 * time.Hour)
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}

	receiver := &Receiver{DisableSSDP: true, ListenAddr: "127.0.0.1:0"}
	if _, err := receiver.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = receiver.Stop() })
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale upload directory exists after startup: %v", err)
	}
	for _, keep := range []string{active, unrelated} {
		if _, err := os.Stat(filepath.Join(keep, "upload-old.mp4")); err != nil {
			t.Fatalf("expected %q to be preserved: %v", keep, err)
		}
	}
}
