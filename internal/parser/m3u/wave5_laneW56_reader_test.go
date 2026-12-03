package m3u

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"binggantv/internal/model"
)

// errorAfterDataReader returns all of data together with a terminal error in
// one Read call, which is legal for an io.Reader and used to prove read errors
// survive the line that consumed their bytes.
type errorAfterDataReader struct {
	data []byte
	err  error
	done bool
}

func (r *errorAfterDataReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	r.done = true
	return copy(p, r.data), r.err
}

// chunkReader returns each scripted chunk with a nil error, then err.
type chunkReader struct {
	chunks [][]byte
	err    error
	reads  int
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if r.reads < len(r.chunks) {
		n := copy(p, r.chunks[r.reads])
		r.reads++
		return n, nil
	}
	if r.err == nil {
		return 0, io.EOF
	}
	err := r.err
	r.err = nil
	return 0, err
}

// TestWave5LineReaderPreservesReadError covers a non-EOF read error that
// arrives with the final bytes of a CR-terminated line, both inside one buffer
// and consumed by the CRLF boundary Peek.
func TestWave5LineReaderPreservesReadError(t *testing.T) {
	errBoom := errors.New("transport boom")

	lr := newPlaylistLineReader(&errorAfterDataReader{
		data: []byte("Ch,http://example.test/1.m3u8\r"),
		err:  errBoom,
	})
	line, err := lr.readLine()
	if err != nil || line != "Ch,http://example.test/1.m3u8" {
		t.Fatalf("line with trailing error = %q, %v", line, err)
	}
	if _, err = lr.readLine(); !errors.Is(err, errBoom) {
		t.Fatalf("next read after a complete line = %v, want the read error", err)
	}

	// A CR that ends a full buffer makes the reader Peek for a CRLF partner;
	// the Peek consumes the transport error and must not swallow it.
	full := strings.Repeat("a", 32767) + "\r"
	lr = newPlaylistLineReader(&chunkReader{chunks: [][]byte{[]byte(full)}, err: errBoom})
	line, err = lr.readLine()
	if err != nil || line != strings.Repeat("a", 32767) {
		t.Fatalf("boundary line = %d bytes, error %v", len(line), err)
	}
	if _, err = lr.readLine(); !errors.Is(err, errBoom) {
		t.Fatalf("read after boundary Peek = %v, want the read error", err)
	}

	// At parse level the error must surface instead of a clean success.
	_, err = ParseReader(&errorAfterDataReader{
		data: []byte("#EXTM3U\r#EXTINF:-1,A\rhttp://a.example/1.m3u8\r"),
		err:  errBoom,
	})
	if !errors.Is(err, errBoom) {
		t.Fatalf("ParseReader error = %v, want the wrapped read error", err)
	}
}

// TestWave5LineReaderByteLimitIncludesTerminator pins the exact line-size
// boundary: the terminator counts toward maxPlaylistLineBytes for LF, CR, CRLF
// and a terminator-less final line.
func TestWave5LineReaderByteLimitIncludesTerminator(t *testing.T) {
	text := func(n int) string { return strings.Repeat("a", n) }
	cases := []struct {
		name     string
		text     string
		term     string
		wantLong bool
	}{
		{"LF exact", text(maxPlaylistLineBytes - 1), "\n", false},
		{"LF over", text(maxPlaylistLineBytes), "\n", true},
		{"CR exact", text(maxPlaylistLineBytes - 1), "\r", false},
		{"CR over", text(maxPlaylistLineBytes), "\r", true},
		{"CRLF exact", text(maxPlaylistLineBytes - 2), "\r\n", false},
		{"CRLF over", text(maxPlaylistLineBytes - 1), "\r\n", true},
		{"EOF exact", text(maxPlaylistLineBytes), "", false},
		{"EOF over", text(maxPlaylistLineBytes + 1), "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lr := newPlaylistLineReader(strings.NewReader(tc.text + tc.term))
			line, err := lr.readLine()
			if tc.wantLong {
				if !errors.Is(err, ErrLineTooLong) || line != "" {
					t.Fatalf("over-limit line = %d bytes, error %v; want ErrLineTooLong", len(line), err)
				}
				return
			}
			if err != nil && !errors.Is(err, io.EOF) {
				t.Fatalf("accepted line returned error %v", err)
			}
			if line != tc.text {
				t.Fatalf("accepted line = %d bytes, want %d", len(line), len(tc.text))
			}
		})
	}
}

// TestWave5LineReaderCROnlyAllocationBound proves CR-only playlists no longer
// copy their unread tail for every line: the old reader allocated ~67 MiB for
// this 1 MiB body, the offset-based reader stays close to the input size.
func TestWave5LineReaderCROnlyAllocationBound(t *testing.T) {
	payload := strings.Repeat(strings.Repeat("x", 250)+"\r", 4096)
	lr := newPlaylistLineReader(strings.NewReader(payload))

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	lines := 0
	for {
		line, err := lr.readLine()
		if err != nil {
			break
		}
		if len(line) != 250 {
			t.Fatalf("line %d has %d bytes, want 250", lines, len(line))
		}
		lines++
	}
	runtime.ReadMemStats(&after)
	if lines != 4096 {
		t.Fatalf("read %d lines, want 4096", lines)
	}
	allocated := after.TotalAlloc - before.TotalAlloc
	if allocated > 8<<20 {
		t.Fatalf("CR-only reader allocated %d bytes for a %d byte body", allocated, len(payload))
	}
}

func BenchmarkWave5LineReaderCROnly(b *testing.B) {
	payload := strings.Repeat(strings.Repeat("x", 250)+"\r", 4096)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		lr := newPlaylistLineReader(strings.NewReader(payload))
		for {
			if _, err := lr.readLine(); err != nil {
				break
			}
		}
	}
}

// TestWave5TXTQuotedPathAndNameQuote covers the quoted-path field rules: a '|'
// inside the quotes belongs to the filename, options start only after the
// closing quote, and a quote inside the channel name does not hide the comma
// that separates the name from the URL.
func TestWave5TXTQuotedPathAndNameQuote(t *testing.T) {
	dir := t.TempDir()
	base, ok := model.LocalFileURL(filepath.ToSlash(filepath.Join(dir, "playlist.txt")), nil)
	if !ok {
		t.Fatal("build file base URL")
	}
	resolve := func(raw string) string {
		t.Helper()
		u, ok := model.LocalFileURL(raw, base)
		if !ok {
			t.Fatalf("resolve %q", raw)
		}
		return u.String()
	}

	// Portable cross-platform quoted path with commas and options after the closing quote.
	res, err := ParseBytesWithBase([]byte("News,\"clips/live,part.mp4\"|User-Agent=Custom/1.0\n"), base)
	if err != nil {
		t.Fatalf("parse quoted path with options: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("quoted path with options parsed %d channels: %+v", len(res.Channels), res.Channels)
	}
	if ch := res.Channels[0]; ch.Name() != "News" || ch.URL() != resolve("clips/live,part.mp4") || ch[model.KeyHTTPUserAgent] != "Custom/1.0" {
		t.Fatalf("quoted path with options = name %q url %q ua %q", ch.Name(), ch.URL(), ch[model.KeyHTTPUserAgent])
	}

	// Literal '|' inside quotes is a valid POSIX filename but disallowed on Windows.
	t.Run("posix literal pipe in quoted path", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows filenames cannot contain '|'")
		}
		res, err := ParseBytesWithBase([]byte("News,\"clips/live,|foo=bar.mp4\"\n"), base)
		if err != nil {
			t.Fatalf("parse quoted pipe path: %v", err)
		}
		if len(res.Channels) != 1 {
			t.Fatalf("quoted pipe path parsed %d channels: %+v", len(res.Channels), res.Channels)
		}
		if ch := res.Channels[0]; ch.Name() != "News" || ch.URL() != resolve("clips/live,|foo=bar.mp4") {
			t.Fatalf("quoted pipe path = name %q url %q", ch.Name(), ch.URL())
		}
	})

	res, err = ParseBytesWithBase([]byte("Kids 12\",https://example.test/live.m3u8\n"), base)
	if err != nil {
		t.Fatalf("parse name with quote: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("name with quote parsed %d channels: %+v", len(res.Channels), res.Channels)
	}
	if ch := res.Channels[0]; ch.Name() != `Kids 12"` || ch.URL() != "https://example.test/live.m3u8" {
		t.Fatalf("name with quote = name %q url %q", ch.Name(), ch.URL())
	}
}

// TestWave5TXTCommaHeavyLocalPathBudget proves a comma-heavy missing local path
// cannot trigger unbounded os.Stat probes: both candidate resolution and the
// existence check share maxNamedLineProbes.
func TestWave5TXTCommaHeavyLocalPathBudget(t *testing.T) {
	dir := t.TempDir()
	base, ok := model.LocalFileURL(filepath.ToSlash(filepath.Join(dir, "playlist.txt")), nil)
	if !ok {
		t.Fatal("build file base URL")
	}
	oldStat := playlistStatFile
	t.Cleanup(func() { playlistStatFile = oldStat })
	stats := 0
	playlistStatFile = func(name string) (os.FileInfo, error) {
		stats++
		return oldStat(name)
	}
	line := "Name," + strings.Repeat("x,", 20_000) + "missing.mp4"
	// A hostile line may end without a channel once the probe budget is spent;
	// what matters is that it finishes with a bounded number of stat calls.
	_, _ = ParseBytesWithBase([]byte(line+"\n"), base)
	if stats > maxNamedLineProbes {
		t.Fatalf("comma-heavy local path ran %d os.Stat probes, want at most %d", stats, maxNamedLineProbes)
	}
}

// TestWave5TXTUnknownOrRemoteLocalitySkipsStat covers finding 10: file:// with
// an empty host is only syntactically local, so an unknown or remote
// filesystem must not be probed and keeps the historical last-comma split.
func TestWave5TXTUnknownOrRemoteLocalitySkipsStat(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base, ok := model.LocalFileURL(filepath.ToSlash(filepath.Join(dir, "playlist.txt")), nil)
	if !ok {
		t.Fatal("build file base URL")
	}
	// The file exists, so a probe would prove the first-comma split.
	if err := os.WriteFile(filepath.Join(dir, "video,local.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	resolved, ok := model.LocalFileURL("local.mp4", base)
	if !ok {
		t.Fatal("resolve relative clip")
	}
	oldLocality := playlistLocalityCheck
	oldStat := playlistStatFile
	t.Cleanup(func() {
		playlistLocalityCheck = oldLocality
		playlistStatFile = oldStat
	})
	stats := 0
	playlistStatFile = func(name string) (os.FileInfo, error) {
		stats++
		return oldStat(name)
	}
	for _, tc := range []struct {
		name  string
		local bool
		known bool
	}{
		{"unknown", false, false},
		{"remote", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			playlistLocalityCheck = func(string) (bool, bool) { return tc.local, tc.known }
			stats = 0
			res, err := ParseBytesWithBase([]byte("News,video,local.mp4\n"), base)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if stats != 0 {
				t.Fatalf("%s locality ran %d os.Stat probes, want none", tc.name, stats)
			}
			if len(res.Channels) != 1 {
				t.Fatalf("parsed %d channels: %+v", len(res.Channels), res.Channels)
			}
			if ch := res.Channels[0]; ch.Name() != "News,video" || ch.URL() != resolved.String() {
				t.Fatalf("last-comma split = name %q url %q", ch.Name(), ch.URL())
			}
		})
	}

	// The positive control: a local filesystem still probes and splits at the
	// first comma because the file exists.
	t.Run("local", func(t *testing.T) {
		playlistLocalityCheck = func(string) (bool, bool) { return true, true }
		stats = 0
		res, err := ParseBytesWithBase([]byte("News,video,local.mp4\n"), base)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if stats == 0 {
			t.Fatal("local filesystem was never probed")
		}
		want, ok := model.LocalFileURL("video,local.mp4", base)
		if !ok {
			t.Fatal("resolve existing clip")
		}
		if ch := res.Channels[0]; ch.Name() != "News" || ch.URL() != want.String() {
			t.Fatalf("first-comma split = name %q url %q", ch.Name(), ch.URL())
		}
	})
}
