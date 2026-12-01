//go:build darwin || linux

package scan

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestScanReapsChildHoldingStdoutAfterSuccessfulProbe(t *testing.T) {
	shim := filepath.Join(t.TempDir(), "ffprobe")
	script := `#!/bin/sh
printf '%s\n' '{"streams":[{"codec_type":"video","width":640,"height":360}]}'
sleep 8 &
`
	if err := os.WriteFile(shim, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	target := &url.URL{Scheme: "rtsp", Host: "example.test", Path: "/live"}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	got, err := probeMedia(ctx, shim, target, "", nil, false)
	if err != nil || got.Width != 640 || got.Height != 360 {
		t.Fatalf("probe = %+v, %v", got, err)
	}
}
