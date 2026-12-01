package subtitle

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestASRDownloadRejectsTinyWeightResponse(t *testing.T) {
	root := t.TempDir()
	client := &http.Client{Transport: providerTestTransport(func(*http.Request) (*http.Response, error) {
		payload := "short response"
		return &http.Response{
			StatusCode: http.StatusOK, ContentLength: int64(len(payload)),
			Header: make(http.Header), Body: io.NopCloser(strings.NewReader(payload)),
		}, nil
	})}
	spec := ASRModelSpec{ID: "cantonese", Files: []ASRDownloadFile{
		{RelativePath: "tokens.txt", URL: "https://models.example/tokens"},
		{RelativePath: "model.int8.onnx", URL: "https://models.example/weights"},
	}}
	if _, err := DownloadASRModel(t.Context(), client, spec, root); err == nil || !strings.Contains(err.Error(), "模型权重文件") {
		t.Fatalf("tiny weight with matching Content-Length: %v", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed install left entries %+v: %v", entries, err)
	}
}

func TestASRTinyWeightCannotUseRecordedSizeToAppearInstalled(t *testing.T) {
	root := t.TempDir()
	spec := builtinModel(t, "cantonese")
	dir := modelFixture(t, root, spec.directory, "tokens.txt", "model.int8.onnx")
	if err := os.Truncate(filepath.Join(dir, "model.int8.onnx"), 12); err != nil {
		t.Fatal(err)
	}
	if err := writeASRCompleteMarker(dir); err != nil {
		t.Fatal(err)
	}
	if got := findModelSpec(t, BuiltinASRModelsIn(root), spec.id); got.Installed {
		t.Fatalf("tiny weight with recorded size was selected: %+v", got)
	}
}

func TestASRStartupSweepReapsAbandonedDirectory(t *testing.T) {
	root := t.TempDir()
	orphan := modelFixture(t, root, ".kankan-asr-reap-123-1", "model.int8.onnx")
	oldStage := modelFixture(t, root, ".tmp-asr-stage-123", "tokens.txt")
	freshStage := modelFixture(t, root, ".tmp-asr-stage-124", "tokens.txt")
	unrelated := modelFixture(t, root, ".kankan-asr-reap-manual", "tokens.txt")
	inUse := modelFixture(t, root, "pending", "tokens.txt")
	old := time.Now().Add(-2 * asrStaleStageMaxAge)
	for _, path := range []string{oldStage, filepath.Join(oldStage, "tokens.txt")} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	asrDirMu.Lock()
	activeReap, moved := vacateASRPathLocked(inUse)
	asrDirMu.Unlock()
	if !moved {
		t.Fatalf("could not vacate fixture %s", inUse)
	}
	defer reapASRDir(activeReap)

	BuiltinASRModelsIn(root)
	for _, gone := range []string{orphan, oldStage} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("abandoned path %q remains: %v", gone, err)
		}
	}
	for _, keep := range []string{freshStage, unrelated, activeReap} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("expected %q to be preserved: %v", keep, err)
		}
	}
}
