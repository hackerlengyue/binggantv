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

func TestRound22ASRRejectsOversizedSkippedTarPayload(t *testing.T) {
	bin, err := exec.LookPath("bzip2")
	if err != nil {
		t.Skip("bzip2 binary not available")
	}
	const dir = "sherpa-onnx-streaming-zipformer-en-kroko-2025-08-06"

	// Stream a valid TAR with required regular files PLUS a skipped (TypeSymlink/TypeXHeader/ignored non-regular
	// or large TypeGNULongName/non-Reg payload? Use a large TypeChar/TypeReg-ignored-type or large file inside tar)
	// Wait: tar.TypeReg is extracted, whereas an unknown/ignored type (e.g. 'x' / 'g' or '1' or custom type 'Z' with payload)
	// has its payload skipped by tar.Reader.Next()! Let's build a 512 MiB + 1 MiB skipped entry!
	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		for _, name := range []string{"tokens.txt", "encoder-v.onnx", "decoder-v.onnx", "joiner-v.onnx"} {
			data := bytes.Repeat([]byte("x"), 65536)
			if err := tw.WriteHeader(&tar.Header{Name: dir + "/" + name, Mode: 0o644, Size: int64(len(data))}); err != nil {
				_ = pw.CloseWithError(err)
				return
			}
			if _, err := tw.Write(data); err != nil {
				_ = pw.CloseWithError(err)
				return
			}
		}
		// Add a 513 MiB entry with a non-regular Typeflag whose payload is skipped by tar.Reader.Next().
		const skippedSize = (512 << 20) + (1 << 20)
		if err := tw.WriteHeader(&tar.Header{
			Name:     dir + "/ignored-blob",
			Typeflag: 'Z',
			Mode:     0o644,
			Size:     skippedSize,
		}); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if _, err := io.Copy(tw, io.LimitReader(r21ZeroReader{}, skippedSize)); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		_ = pw.CloseWithError(tw.Close())
	}()

	cmd := exec.Command(bin, "-c")
	cmd.Stdin = pr
	archive, err := cmd.Output()
	if err != nil {
		t.Fatalf("bzip2 compress: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	}))
	defer srv.Close()

	out := t.TempDir()
	if got, err := DownloadASRModel(context.Background(), srv.Client(), ASRModelSpec{
		ID:          "english",
		DownloadURL: srv.URL + "/" + dir + ".tar.bz2",
	}, out); err == nil {
		t.Fatalf("expected oversized skipped TAR payload to be rejected, got %q", got)
	}
	for _, m := range BuiltinASRModelsIn(out) {
		if m.ID == "english" && m.Installed {
			t.Fatal("oversized archive must never be marked Installed")
		}
	}
}
