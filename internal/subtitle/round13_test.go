package subtitle

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestRound13StreamEmbeddedSubtitlesFailsClosedOnInvalidProxyWithoutCredentials(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake ffmpeg")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	fakeFFmpeg := filepath.Join(dir, "fake-ffmpeg.sh")
	script := "#!/bin/sh\ntouch \"" + marker + "\"\nprintf 'WEBVTT\\n\\n'\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}

	err := StreamEmbeddedSubtitles(context.Background(), fakeFFmpeg, "http://127.0.0.1:1/live.ts", "", nil, "://malformed-proxy", 0, nil)
	if err == nil {
		t.Fatal("expected StreamEmbeddedSubtitles to fail closed on malformed proxy without credentials")
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("fake ffmpeg was executed despite malformed proxy")
	}
}

func TestRound13StreamEmbeddedSubtitlesEnforcesRawStdout32MiBLimit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake ffmpeg")
	}
	// Emit ~36 MiB of raw bytes using "\r\r\r...\r\n" lines whose trimmed length is 0!
	// If the limit counted trimmed text instead of raw stdout bytes, this would succeed with err == nil.
	fakeFFmpeg := filepath.Join(t.TempDir(), "fake-cr-flood.sh")
	script := `#!/bin/sh
python3 -c '
import sys
sys.stdout.buffer.write(b"WEBVTT\r\n\r\n")
chunk = (b"\r" * 4095 + b"\n") * 256
for _ in range(36):
    sys.stdout.buffer.write(chunk)
sys.stdout.buffer.flush()
'
`
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := StreamEmbeddedSubtitles(ctx, fakeFFmpeg, "file:///fake.mkv", "", nil, "", 0, nil)
	if err == nil {
		t.Fatal("expected raw 32 MiB stdout limit error on CR-padded output, got nil")
	}
	if !strings.Contains(err.Error(), "32 MiB") {
		t.Fatalf("expected 32 MiB limit error, got: %v", err)
	}
}
