package subtitle

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRound18ASRReplacementPreservesExistingSessionBackendFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub test runs on POSIX")
	}
	bzip2Bin, err := exec.LookPath("bzip2")
	if err != nil {
		t.Skip("bzip2 binary not available")
	}

	modelDir := t.TempDir()
	specDir := "sherpa-onnx-streaming-zipformer-en-kroko-2025-08-06"

	// Create a fake sherpa-onnx executable that verifies every --tokens/--encoder/--decoder/--joiner file exists
	// and echoes the contents of tokens.txt.
	fakeBin := filepath.Join(t.TempDir(), "sherpa-onnx")
	script := `#!/bin/sh
tok=""
for arg in "$@"; do
  case "$arg" in
    --tokens=*) tok="${arg#--tokens=}"; [ -f "$tok" ] || exit 11 ;;
    --encoder=*|--decoder=*|--joiner=*) f="${arg#*=}"; [ -f "$f" ] || exit 12 ;;
  esac
done
printf '{"text":"%s"}\n' "$(cat "$tok" | tr -d '\n')" >&2
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake sherpa-onnx: %v", err)
	}

	makeTarBz2 := func(tokenContent string) []byte {
		var tarBuf bytes.Buffer
		tw := tar.NewWriter(&tarBuf)
		files := map[string][]byte{
			specDir + "/tokens.txt":       []byte(tokenContent),
			specDir + "/encoder-v.onnx":   bytes.Repeat([]byte("e"), 65536),
			specDir + "/decoder-v.onnx":   bytes.Repeat([]byte("d"), 65536),
			specDir + "/joiner-v.onnx":    bytes.Repeat([]byte("j"), 65536),
		}
		for name, content := range files {
			_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))})
			_, _ = tw.Write(content)
		}
		_ = tw.Close()
		cmd := exec.Command(bzip2Bin, "-c")
		cmd.Stdin = &tarBuf
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("bzip2: %v", err)
		}
		return out
	}

	v1Archive := makeTarBz2("version-1-transcript\n")
	v2Archive := makeTarBz2("version-2-transcript\n")
	current := &v1Archive
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(w, bytes.NewReader(*current))
	}))
	defer srv.Close()

	spec := ASRModelSpec{
		ID:          "english",
		Name:        "English",
		DownloadURL: srv.URL + "/" + specDir + ".tar.bz2",
	}
	if _, err := DownloadASRModel(context.Background(), srv.Client(), spec, modelDir); err != nil {
		t.Fatalf("install v1: %v", err)
	}

	sess := NewLiveASRSession(LiveASRConfig{
		ModelDir:       modelDir,
		ModelID:        "english",
		WhisperBinPath: fakeBin,
	}, nil)
	b1, err := sess.backend()
	if err != nil {
		t.Fatalf("resolve b1: %v", err)
	}
	wav := filepath.Join(t.TempDir(), "chunk.wav")
	_ = os.WriteFile(wav, []byte("RIFF"), 0o644)
	if out, err := b1.transcribe(context.Background(), wav); err != nil || !strings.Contains(out, "version-1-transcript") {
		t.Fatalf("b1 transcribe before replace failed: out=%q err=%v", out, err)
	}

	// Replace with v2 while b1 is still in use.
	current = &v2Archive
	if _, err := DownloadASRModel(context.Background(), srv.Client(), spec, modelDir); err != nil {
		t.Fatalf("replace with v2: %v", err)
	}

	// Newly resolved backend uses v2.
	b2, err := sess.backend()
	if err != nil {
		t.Fatalf("resolve b2: %v", err)
	}
	if out, err := b2.transcribe(context.Background(), wav); err != nil || !strings.Contains(out, "version-2-transcript") {
		t.Fatalf("b2 transcribe after replace failed: out=%q err=%v", out, err)
	}

	// Existing backend b1 must STILL transcribe cleanly without missing-file errors!
	if out, err := b1.transcribe(context.Background(), wav); err != nil || !strings.Contains(out, "version-1-transcript") {
		t.Fatalf("existing backend b1 broke after model replacement: out=%q err=%v", out, err)
	}
}
