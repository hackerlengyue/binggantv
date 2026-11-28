package subtitle

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound12StreamEmbeddedSubtitlesEnforces32MiBLimitWithoutHang(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake ffmpeg")
	}
	scriptPath := filepath.Join(t.TempDir(), "fake-ffmpeg.sh")
	// Continuously write valid-length lines well past 32 MiB; ignores SIGPIPE so only process kill terminates it.
	script := `#!/bin/sh
trap '' PIPE
line="00:00:01.000 --> 00:00:02.000 xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"
block=""
i=0
while [ $i -lt 64 ]; do
  block="${block}${line}
"
  i=$((i+1))
done
while true; do
  printf '%s' "$block" || sleep 60
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	start := time.Now()
	err := StreamEmbeddedSubtitles(ctx, scriptPath, "file:///fake.mkv", "", nil, "", 0, nil)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected 32 MiB limit error, got nil")
	}
	if !strings.Contains(err.Error(), "32 MiB") {
		t.Fatalf("expected 32 MiB limit error, got: %v (elapsed=%v)", err, elapsed)
	}
	if elapsed > 6*time.Second {
		t.Fatalf("StreamEmbeddedSubtitles took too long (%v) to terminate after exceeding 32 MiB", elapsed)
	}
}

func TestRound12StreamEmbeddedSubtitlesFailsClosedOnBadProxy(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	err := StreamEmbeddedSubtitles(
		context.Background(),
		"",
		srv.URL+"/stream.mkv",
		"TestUA",
		map[string]string{"Authorization": "Bearer secret"},
		"://invalid-proxy",
		0,
		nil,
	)
	if err == nil {
		t.Fatal("expected error when proxy URL is invalid")
	}
	if hits.Load() != 0 {
		t.Fatalf("expected fail-closed (0 upstream hits), got %d", hits.Load())
	}
}
