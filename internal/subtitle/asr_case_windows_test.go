//go:build windows

package subtitle

import (
	"os"
	"testing"
)

// TestASRDirectoryCaseSensitivityProbe verifies the real Windows probe can open
// a directory with FILE_READ_ATTRIBUTES and answer the case-sensitivity query.
// A failed query (for example a handle opened with no access rights) would be
// reported as asrCaseUnknown, which this test rejects for a normal directory.
func TestASRDirectoryCaseSensitivityProbe(t *testing.T) {
	dir := t.TempDir()
	got := asrDirCaseSensitivityOf(dir)
	if got == asrCaseUnknown {
		t.Fatalf("asrDirCaseSensitivityOf(%q) = unknown, want a definitive answer", dir)
	}
	if got != asrCaseSensitive && got != asrCaseInsensitive {
		t.Fatalf("asrDirCaseSensitivityOf(%q) = %d, want sensitive or insensitive", dir, got)
	}
	if err := os.WriteFile(dir+`\probe.txt`, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}
