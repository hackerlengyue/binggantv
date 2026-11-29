package player

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// TestRound59StopAsyncReturnsFastAndCloseWaits proves StopAsync never blocks
// the caller on FFmpeg teardown while RelayServer.Close still waits for the
// detached cleanup before returning.
func TestRound59StopAsyncReturnsFastAndCloseWaits(t *testing.T) {
	srv := NewRelayServer(false)
	_, epoch, _, err := srv.ensureStarted()
	if err != nil {
		t.Fatalf("ensureStarted: %v", err)
	}

	dir, err := os.MkdirTemp("", "round59-relay-stop-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	if err := os.WriteFile(dir+"/seg_00000.ts", []byte("segment"), 0o600); err != nil {
		t.Fatalf("write segment: %v", err)
	}

	reap := make(chan struct{})
	canceled := make(chan struct{})
	sess := &Session{ID: "round59-stalled", tempDir: dir}
	sess.cmdDone = reap
	sess.cancel = func() { close(canceled) }
	if err := srv.registerSession(context.Background(), epoch, sess); err != nil {
		t.Fatalf("registerSession: %v", err)
	}

	start := time.Now()
	sess.StopAsync()
	if elapsed := time.Since(start); elapsed >= 50*time.Millisecond {
		t.Fatalf("StopAsync blocked for %v; it must not wait for the stalled reap", elapsed)
	}
	select {
	case <-canceled:
	default:
		t.Fatal("StopAsync returned without canceling the session context")
	}
	srv.mu.RLock()
	_, registered := srv.sessions[sess.ID]
	srv.mu.RUnlock()
	if registered {
		t.Fatal("StopAsync left the session registered in the relay server")
	}

	// The subprocess stalls for two seconds before its reap completes.
	go func() {
		time.Sleep(2 * time.Second)
		close(reap)
	}()

	start = time.Now()
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed < 1500*time.Millisecond {
		t.Fatalf("Close returned after %v, before the stalled background cleanup finished", elapsed)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("background cleanup left the temp dir behind: %v", err)
	}

	// Repeated stops of an already stopped session are no-ops.
	start = time.Now()
	sess.Stop()
	sess.StopAsync()
	if elapsed := time.Since(start); elapsed >= 50*time.Millisecond {
		t.Fatalf("repeated Stop/StopAsync blocked for %v", elapsed)
	}
}

// TestRound59RemoveRelayTempDirRetriesTransientFailure proves a failed first
// removal (a segment response still holding a file on Windows) is retried
// instead of leaking the directory.
func TestRound59RemoveRelayTempDirRetriesTransientFailure(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/seg_00001.ts", []byte("segment"), 0o600); err != nil {
		t.Fatalf("write segment: %v", err)
	}

	var calls atomic.Int32
	remove := func(path string) error {
		if calls.Add(1) <= 2 {
			return errors.New("sharing violation")
		}
		return os.RemoveAll(path)
	}
	if ok := removeRelayTempDirWith(dir, remove, relayTempDirRemovalAttempts, time.Millisecond); !ok {
		t.Fatalf("removal helper gave up after %d attempts", calls.Load())
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("removal attempts = %d, want 3", got)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp dir survived a successful retry: %v", err)
	}

	var exhausted atomic.Int32
	failing := func(string) error {
		exhausted.Add(1)
		return errors.New("still held open")
	}
	dir2 := t.TempDir()
	if ok := removeRelayTempDirWith(dir2, failing, relayTempDirRemovalAttempts, time.Millisecond); ok {
		t.Fatal("removal helper reported success while every attempt failed")
	}
	if got := exhausted.Load(); got != relayTempDirRemovalAttempts {
		t.Fatalf("exhausted attempts = %d, want %d", got, relayTempDirRemovalAttempts)
	}
}

// TestRound59PooledGzipPlaylistDecode proves gzip playlist bodies decode
// cleanly through the pooled klauspost reader across repeated borrows.
func TestRound59PooledGzipPlaylistDecode(t *testing.T) {
	playlist := []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg_00000.ts\n")
	for i := 0; i < 4; i++ {
		var wire bytes.Buffer
		writer := gzip.NewWriter(&wire)
		if _, err := writer.Write(playlist); err != nil {
			t.Fatalf("gzip write: %v", err)
		}
		if err := writer.Close(); err != nil {
			t.Fatalf("gzip close: %v", err)
		}

		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Encoding": []string{"gzip"}},
			Body:       io.NopCloser(bytes.NewReader(wire.Bytes())),
		}
		if err := decodeRelayGzipResponse(resp); err != nil {
			t.Fatalf("decode #%d: %v", i, err)
		}
		if !resp.Uncompressed {
			t.Fatalf("decode #%d did not mark the response uncompressed", i)
		}
		if got := resp.Header.Get("Content-Encoding"); got != "" {
			t.Fatalf("decode #%d left Content-Encoding %q", i, got)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read #%d: %v", i, err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatalf("close #%d: %v", i, err)
		}
		if !bytes.Equal(body, playlist) {
			t.Fatalf("decoded body #%d = %q, want %q", i, body, playlist)
		}
	}
}

// TestRound59PooledGzipCorruptChecksumAliasesStdlib keeps the probe's
// ErrChecksum classification working after the decoder switch.
func TestRound59PooledGzipCorruptChecksumAliasesStdlib(t *testing.T) {
	var wire bytes.Buffer
	writer := gzip.NewWriter(&wire)
	if _, err := writer.Write([]byte("#EXTM3U\n")); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	data := wire.Bytes()
	data[len(data)-1] ^= 0xff // corrupt the CRC trailer

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Encoding": []string{"gzip"}},
		Body:       io.NopCloser(bytes.NewReader(data)),
	}
	if err := decodeRelayGzipResponse(resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	_, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !errors.Is(err, gzip.ErrChecksum) {
		t.Fatalf("corrupt member error = %v, want gzip.ErrChecksum", err)
	}
}
