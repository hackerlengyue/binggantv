package subtitle

import (
	"archive/tar"
	"bytes"
	"compress/bzip2"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRound16TranslatorDisableSystemProxyBypassesEnvProxy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"translations":[{"text":"你好世界"}]}`)
	}))
	defer srv.Close()

	// Point ambient HTTP_PROXY to a closed port so any proxy-honoring client fails.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")

	tr := NewTranslator(TranslatorConfig{
		Provider:           ProviderDeepL,
		DeepLAuthKey:       "test-key",
		EndpointOverride:   srv.URL + "/v2/translate",
		TargetLang:         "ZH",
		DisableSystemProxy: true,
	})
	_, sample, err := tr.TestConnection(context.Background())
	if err != nil || sample != "你好世界" {
		t.Fatalf("expected DisableSystemProxy translator to bypass HTTP_PROXY, got sample=%q err=%v", sample, err)
	}
}

func TestRound16LegacyPartialOneByteASRModelRejectedAndReplaceable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KANKAN_ASR_MODEL_DIR", dir)

	// Simulate a legacy interrupted download: valid tokens.txt + 1-byte truncated ONNX weight file.
	modelRoot := "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30"
	partialDir := filepath.Join(dir, modelRoot)
	if err := os.MkdirAll(partialDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partialDir, "tokens.txt"), []byte("<blk> 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partialDir, "model.int8.onnx"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	mandarin := findModelSpec(t, BuiltinASRModels(), "mandarin")
	if mandarin.Installed {
		t.Fatalf("legacy 1-byte partial ONNX model must NOT be marked installed: %+v", mandarin)
	}

	// Build a valid tar.bz2 archive using system bzip2 (if available) and verify DownloadASRModel replaces partial dir cleanly.
	bzip2Bin, err := exec.LookPath("bzip2")
	if err != nil {
		return
	}
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	tok := []byte("<blk> 0\n你 1\n")
	onnx := bytes.Repeat([]byte("M"), 2048)
	for _, f := range []struct {
		name string
		data []byte
	}{
		{modelRoot + "/tokens.txt", tok},
		{modelRoot + "/model.int8.onnx", onnx},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.data); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()

	cmd := exec.Command(bzip2Bin, "-c")
	cmd.Stdin = bytes.NewReader(tarBuf.Bytes())
	bz2Data, err := cmd.Output()
	if err != nil {
		t.Fatalf("bzip2 compress: %v", err)
	}
	// Sanity-check readable by Go's bzip2 reader.
	if _, err := io.ReadAll(bzip2.NewReader(bytes.NewReader(bz2Data))); err != nil {
		t.Fatalf("verify bz2: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bz2Data)
	}))
	defer srv.Close()

	spec := mandarin
	spec.DownloadURL = srv.URL + "/mandarin.tar.bz2"
	if _, err := DownloadASRModel(context.Background(), srv.Client(), spec, dir); err != nil {
		t.Fatalf("DownloadASRModel replacing legacy partial failed: %v", err)
	}
	if installed := findModelSpec(t, BuiltinASRModels(), "mandarin"); !installed.Installed {
		t.Fatalf("expected replaced ASR model with completion marker to be Installed=true: %+v", installed)
	}
}
