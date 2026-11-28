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

type r21ZeroReader struct{}

func (r21ZeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestRound21ASRRequiresTrueBzip2EOFEvenWithLargePostTarPadding(t *testing.T) {
	bin, err := exec.LookPath("bzip2")
	if err != nil {
		t.Skip("bzip2 binary not available")
	}
	const dir = "sherpa-onnx-streaming-zipformer-en-kroko-2025-08-06"
	var tarData bytes.Buffer
	tw := tar.NewWriter(&tarData)
	for _, name := range []string{"tokens.txt", "encoder-v.onnx", "decoder-v.onnx", "joiner-v.onnx"} {
		data := bytes.Repeat([]byte("x"), 65536)
		if err := tw.WriteHeader(&tar.Header{Name: dir + "/" + name, Mode: 0o644, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		postTar int64
	}{
		{"truncated trailer immediately after TAR EOF", 0},
		{"truncated trailer after drain cap", (512 << 20) + (1 << 20)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(bin, "-c")
			cmd.Stdin = io.MultiReader(bytes.NewReader(tarData.Bytes()), io.LimitReader(r21ZeroReader{}, tc.postTar))
			data, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			data = data[:len(data)-3]

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write(data)
			}))
			defer srv.Close()

			out := t.TempDir()
			if got, err := DownloadASRModel(context.Background(), srv.Client(), ASRModelSpec{
				ID:          "english",
				DownloadURL: srv.URL + "/" + dir + ".tar.bz2",
			}, out); err == nil {
				t.Fatalf("accepted truncated archive (postTar=%d): got=%q", tc.postTar, got)
			}
			for _, m := range BuiltinASRModelsIn(out) {
				if m.ID == "english" && m.Installed {
					t.Fatal("truncated archive must never be marked Installed")
				}
			}
		})
	}
}
