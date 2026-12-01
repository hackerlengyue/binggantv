package dlna

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestReceiverStopReportsLockedUpload(t *testing.T) {
	r := &Receiver{ListenAddr: "127.0.0.1:0", DisableSSDP: true}
	if _, err := r.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop() })
	dir := r.run.mediaDir
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	f, err := os.Create(filepath.Join(dir, "held.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	err = r.Stop()
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("Stop returned %v for an open upload", err)
	}
}
