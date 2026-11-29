package subtitle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRound60ASRDownloadCancelBeforePublish cancels the download while the
// model is being validated, after every file has already landed. The validated
// staging directory must not be published into the model root and must be
// removed.
func TestRound60ASRDownloadCancelBeforePublish(t *testing.T) {
	dir := t.TempDir()
	spec := findModelSpec(t, BuiltinASRModelsIn(dir), "cantonese")
	modelDirectory := specDownloadDirectory(t, "cantonese")

	payloads := []struct {
		name string
		data []byte
	}{
		{"model.int8.onnx", bytes.Repeat([]byte("w"), 4096)},
		{"tokens.txt", []byte("0 <blk>\n1 你\n")},
	}
	var requested int
	server := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		requested++
		name := strings.TrimPrefix(r.URL.Path, "/")
		for _, payload := range payloads {
			if name == payload.name {
				_, _ = w.Write(payload.data)
				return
			}
		}
		http.NotFound(w, r)
	})

	files := make([]ASRDownloadFile, 0, len(payloads))
	for _, payload := range payloads {
		sum := sha256.Sum256(payload.data)
		files = append(files, ASRDownloadFile{
			URL:          server.URL + "/" + payload.name,
			RelativePath: modelDirectory + "/" + payload.name,
			Size:         int64(len(payload.data)),
			SHA256:       hex.EncodeToString(sum[:]),
		})
	}
	spec.Files = files

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sawExtracting := false
	_, err := DownloadASRModelWithProgress(ctx, server.Client(), spec, dir, func(p ASRDownloadProgress) {
		if p.Status == ASRStatusExtracting {
			sawExtracting = true
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled download error = %v, want context.Canceled", err)
	}
	if !sawExtracting {
		t.Fatal("download never reached the extracting stage")
	}
	if requested != len(payloads) {
		t.Fatalf("downloaded %d files, want the complete manifest of %d", requested, len(payloads))
	}
	if _, statErr := os.Lstat(filepath.Join(dir, modelDirectory)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("canceled download published the model: %v", statErr)
	}
	if findModelSpec(t, BuiltinASRModelsIn(dir), "cantonese").Installed {
		t.Fatal("canceled download left the model marked installed")
	}
	entries, readErr := os.ReadDir(dir)
	if readErr != nil {
		t.Fatalf("read model dir: %v", readErr)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".tmp-asr-stage-") {
			t.Fatalf("canceled download left staging directory %q behind", entry.Name())
		}
	}
}
