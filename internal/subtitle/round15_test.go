package subtitle

import (
	"archive/tar"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRound15InterruptedASRDownloadDoesNotMarkModelInstalled(t *testing.T) {
	if _, err := exec.LookPath("bzip2"); err != nil {
		t.Skip("bzip2 CLI unavailable to build test archive")
	}

	// Build a valid tar containing tokens.txt + a large model.int8.onnx, compress with bzip2,
	// then truncate the bzip2 stream mid-model so extraction fails after writing partial bytes.
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	modelRoot := builtinASRModels[0].directory
	tokens := []byte("0 <blk>\n1 你\n")
	if err := tw.WriteHeader(&tar.Header{Name: modelRoot + "/tokens.txt", Mode: 0o644, Size: int64(len(tokens))}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write(tokens)
	modelBytes := bytes.Repeat([]byte("ONNX_MODEL_PAYLOAD_0123456789"), 20000)
	if err := tw.WriteHeader(&tar.Header{Name: modelRoot + "/model.int8.onnx", Mode: 0o644, Size: int64(len(modelBytes))}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write(modelBytes)
	_ = tw.Close()

	bzCmd := exec.Command("bzip2", "-c")
	bzCmd.Stdin = &tarBuf
	compressed, err := bzCmd.Output()
	if err != nil || len(compressed) < 64 {
		t.Fatalf("bzip2 test archive failed: %v", err)
	}
	truncated := compressed[:len(compressed)/2]

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(truncated)
	}))
	defer srv.Close()

	dir := t.TempDir()
	spec := ASRModelSpec{
		ID:          builtinASRModels[0].id,
		Name:        builtinASRModels[0].name,
		DownloadURL: srv.URL + "/" + modelRoot + ".tar.bz2",
	}
	if _, err := DownloadASRModel(context.Background(), srv.Client(), spec, dir); err == nil {
		t.Fatal("expected truncated ASR archive download to return an error")
	}

	// Model MUST NOT be marked installed and no leftover staging directories should remain.
	for _, m := range BuiltinASRModelsIn(dir) {
		if m.ID == spec.ID && m.Installed {
			t.Fatalf("interrupted download left %s falsely marked installed at %s", m.ID, m.LocalPath)
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-asr-stage-") {
			t.Fatalf("leftover staging directory was not cleaned up: %s", filepath.Join(dir, e.Name()))
		}
	}
}
