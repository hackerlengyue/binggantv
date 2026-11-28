package subtitle

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"testing"
)

func TestRound20ASRInstallerRejectsTruncatedBzip2Archive(t *testing.T) {
	bzip2Bin, err := exec.LookPath("bzip2")
	if err != nil {
		t.Skip("bzip2 binary not available")
	}

	specDir := "sherpa-onnx-streaming-zipformer-en-kroko-2025-08-06"
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	files := map[string][]byte{
		specDir + "/tokens.txt":     []byte("ok\n"),
		specDir + "/encoder-v.onnx": bytes.Repeat([]byte("e"), 65536),
		specDir + "/decoder-v.onnx": bytes.Repeat([]byte("d"), 65536),
		specDir + "/joiner-v.onnx":  bytes.Repeat([]byte("j"), 65536),
	}
	for name, content := range files {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))})
		_, _ = tw.Write(content)
	}
	_ = tw.Close()
	cmd := exec.Command(bzip2Bin, "-c")
	cmd.Stdin = &tarBuf
	fullArchive, err := cmd.Output()
	if err != nil {
		t.Fatalf("bzip2: %v", err)
	}
	if len(fullArchive) < 10 {
		t.Fatalf("archive unexpectedly short: %d", len(fullArchive))
	}
	// Truncate the last 3 bytes (cutting off the bzip2 stream trailer/CRC after TAR EOF).
	truncated := fullArchive[:len(fullArchive)-3]

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(w, bytes.NewReader(truncated))
	}))
	defer srv.Close()

	modelDir := t.TempDir()
	spec := ASRModelSpec{
		ID:          "english",
		Name:        "English",
		DownloadURL: srv.URL + "/" + specDir + ".tar.bz2",
	}
	if _, err := DownloadASRModel(context.Background(), srv.Client(), spec, modelDir); err == nil {
		t.Fatal("expected DownloadASRModel to reject truncated .tar.bz2 archive, but it succeeded")
	}
	for _, m := range BuiltinASRModelsIn(modelDir) {
		if m.ID == "english" && m.Installed {
			t.Fatal("truncated archive must NOT be activated or marked Installed")
		}
	}
}
