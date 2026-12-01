package subtitle

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
)

func TestPublishASRStageReplacesActivePointer(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode os.FileMode
	}{
		{name: "writable", mode: 0o644},
		{name: "read-only", mode: 0o444},
	} {
		t.Run(tc.name, func(t *testing.T) {
			targetDir := t.TempDir()
			stageDir := t.TempDir()
			modelName := builtinASRModels[0].directory
			previousName := modelName + ".v1"
			previousDir := modelFixture(t, targetDir, previousName, "tokens.txt")
			modelFixture(t, stageDir, modelName, "tokens.txt")
			ptrPath := filepath.Join(targetDir, modelName+".active")
			if err := os.WriteFile(ptrPath, []byte(previousName+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(ptrPath, tc.mode); err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(stageDir)
			if err != nil {
				t.Fatal(err)
			}

			if err := publishASRStage(targetDir, stageDir, entries); err != nil {
				t.Fatal(err)
			}
			pointer, err := os.ReadFile(ptrPath)
			if err != nil {
				t.Fatal(err)
			}
			activeName := strings.TrimSpace(string(pointer))
			if activeName == previousName || !asrVersionName(activeName, modelName) {
				t.Fatalf("active pointer = %q, want a new %s version", activeName, modelName)
			}
			for _, dir := range []string{filepath.Join(targetDir, activeName), previousDir} {
				if _, err := os.Stat(filepath.Join(dir, "tokens.txt")); err != nil {
					t.Error(err)
				}
			}
		})
	}
}

func TestDeleteModelRemovesActivePointer(t *testing.T) {
	asr := builtinASRModels[0]
	for _, tc := range []struct {
		modelName string
		remove    func(string) error
	}{
		{asr.directory, func(dir string) error { return DeleteASRModelIn(ASRModelSpec{ID: asr.id}, dir) }},
		{punctuationModelDirectory, DeletePunctuationModelIn},
	} {
		t.Run(tc.modelName, func(t *testing.T) {
			dir := t.TempDir()
			versionName := tc.modelName + ".v1"
			versionDir := modelFixture(t, dir, versionName)
			ptrPath := filepath.Join(dir, tc.modelName+".active")
			if err := os.WriteFile(ptrPath, []byte(versionName+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			synctest.Test(t, func(t *testing.T) {
				reader, err := os.Open(ptrPath)
				if err != nil {
					t.Fatal(err)
				}
				result := make(chan error, 1)
				go func() { result <- tc.remove(dir) }()
				// On Windows the reader blocks removal. Keep it open until
				// the first attempt reaches the retry delay.
				synctest.Wait()
				if err := reader.Close(); err != nil {
					t.Error(err)
				}
				if err := <-result; err != nil {
					t.Fatal(err)
				}
			})
			for _, path := range []string{ptrPath, versionDir} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("Lstat(%q) = %v, want ErrNotExist", path, err)
				}
			}
			if err := tc.remove(dir); err != nil {
				t.Fatalf("delete with missing pointer: %v", err)
			}
		})
	}
}
