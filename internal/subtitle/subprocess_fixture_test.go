package subtitle

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ASR selects a backend by its executable name. Give a copy of this test
// binary the real tool name so discovery, argv, pipes and cancellation are
// exercised through the same entry points on every OS.
// asrModelDirEntries lists a model root without the stable cross-process lock
// file. The lock path is never unlinked, so residue checks must ignore it.
func asrModelDirEntries(t *testing.T, dir string) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(entries, func(entry os.DirEntry) bool {
		return entry.Name() == asrFlatLockName
	})
}

func executableFixture(t *testing.T, name string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KANKAN_SUBTITLE_TEST_HELPER", "1")
	t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
	return path
}

func sherpaFixture(t *testing.T, name, text string, stderr bool) string {
	t.Helper()
	t.Setenv("KANKAN_SUBTITLE_TEST_TEXT", text)
	t.Setenv("KANKAN_SUBTITLE_TEST_STDERR", fmt.Sprint(stderr))
	return executableFixture(t, name)
}

func TestMain(m *testing.M) {
	// Package tests use fake in-process RoundTrippers to model download
	// transports. Production rejects opaque transports because the destination
	// binding cannot be verified through them; this seam is the only way for
	// tests to exercise the rest of the download path.
	asrAllowTestTransport.Store(true)
	if os.Getenv("KANKAN_SUBTITLE_TEST_HELPER") != "1" {
		os.Exit(m.Run())
	}
	if err := runSubtitleFixture(strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe"), os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func runSubtitleFixture(name string, args []string) error {
	switch name {
	case asrSherpa, asrSherpaOffline:
		for _, arg := range args {
			key, value, _ := strings.Cut(arg, "=")
			switch key {
			case "--tokens", "--zipformer2-ctc-model", "--encoder", "--decoder", "--joiner":
				if !regularModelFile(value) {
					return fmt.Errorf("missing model file %q", value)
				}
			}
		}
		out := os.Stdout
		if os.Getenv("KANKAN_SUBTITLE_TEST_STDERR") == "true" {
			out = os.Stderr
			fmt.Fprint(out, "sherpa.cc:main:146 ")
		} else {
			fmt.Fprintln(out, "diagnostic")
		}
		_, err := fmt.Fprintf(out, "{\"text\":%q}\n", os.Getenv("KANKAN_SUBTITLE_TEST_TEXT"))
		return err
	case asrWhisperCLI:
		return runWhisperFixture(args)
	case punctuationCLIName:
		return runPunctuationFixture(args)
	case "ffmpeg":
		if os.Getenv("KANKAN_TEST_OVERSIZE_SUBTITLES") == "1" {
			return writeOversizedSubtitleFixture(os.Stdout)
		}
		if os.Getenv("KANKAN_TEST_PADDED_SUBTITLES") == "1" {
			return writePaddedSubtitleFixture(os.Stdout)
		}
		if raw := os.Getenv("KANKAN_TEST_TINY_SUBTITLES"); raw != "" {
			count, err := strconv.Atoi(raw)
			if err != nil || count < 0 {
				return fmt.Errorf("invalid tiny subtitle cue count %q", raw)
			}
			return writeTinySubtitleFixture(os.Stdout, count)
		}
		if raw := os.Getenv("KANKAN_TEST_WIDE_SUBTITLES"); raw != "" {
			count, err := strconv.Atoi(raw)
			if err != nil || count < 0 {
				return fmt.Errorf("invalid wide subtitle cue count %q", raw)
			}
			return writeWideSubtitleFixture(os.Stdout, count)
		}
		if raw := os.Getenv("KANKAN_TEST_EDGE_SUBTITLES"); raw != "" {
			return writeEdgeSubtitleFixture(os.Stdout, raw)
		}
		if marker := os.Getenv("KANKAN_TEST_CAPTURE_MARKER"); marker != "" {
			if err := os.WriteFile(marker, []byte("started"), 0600); err != nil {
				return err
			}
			time.Sleep(time.Minute)
			return errors.New("capture was never canceled")
		}
		if os.Getenv("KANKAN_TEST_CHUNKS") != "" {
			i := slices.Index(args, "-i")
			if i < 0 || i+1 >= len(args) || args[len(args)-1] != "pipe:1" {
				return fmt.Errorf("invalid PCM capture arguments %q", args)
			}
			var readrateErr error
			if log := os.Getenv("KANKAN_TEST_PACING_LOG"); log != "" {
				pace := "-re"
				if j := slices.Index(args[:i], "-readrate"); j >= 0 && j+1 < i {
					pace = "-readrate " + args[j+1]
					readrateErr = errors.New(os.Getenv("KANKAN_TEST_READRATE_ERROR"))
				} else if !slices.Contains(args[:i], "-re") {
					return fmt.Errorf("missing pacing option in %q", args)
				}
				f, err := os.OpenFile(log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
				if err != nil {
					return err
				}
				_, writeErr := fmt.Fprintln(f, pace)
				if err := errors.Join(writeErr, f.Close()); err != nil {
					return err
				}
				if readrateErr != nil && os.Getenv("KANKAN_TEST_READRATE_ERROR_AFTER_PCM") != "1" {
					return readrateErr
				}
			}
			wav, err := os.ReadFile(args[i+1])
			if err != nil {
				return err
			}
			if len(wav) < 44 || string(wav[:4]) != "RIFF" {
				return errors.New("missing fixture WAV header")
			}
			_, err = os.Stdout.Write(wav[44:])
			return errors.Join(err, readrateErr)
		}
		if err := os.WriteFile(os.Getenv("KANKAN_TEST_ARGS"), []byte(strings.Join(args, "\x00")), 0600); err != nil {
			return err
		}
		if slices.Contains(args, "pcm_s16le") {
			return nil
		}
		_, err := fmt.Fprint(os.Stdout, "WEBVTT\n\n00:00:00.000 --> 00:00:01.000\nhello\n\n")
		return err
	}
	return fmt.Errorf("unknown test helper %q", name)
}

// writeOversizedSubtitleFixture emits valid WebVTT cues whose cumulative text
// exceeds maxEmbeddedSubtitleBytes, so ExtractEmbeddedSubtitles must stop at
// its in-memory cue cap instead of retaining the whole stream.
func writeOversizedSubtitleFixture(w io.Writer) error {
	if _, err := io.WriteString(w, "WEBVTT\n\n"); err != nil {
		return err
	}
	text := strings.Repeat("x", 64<<10)
	for range 600 {
		if _, err := fmt.Fprintf(w, "00:00:01.000 --> 00:00:02.000\n%s\n\n", text); err != nil {
			return err
		}
	}
	return nil
}

// paddedSubtitleCueCount and paddedSubtitleCuePadding size the whitespace-padded
// fixture: every cue is one visible byte followed by 8 KiB of spaces, so the
// stream is ~8 MiB while the trimmed cue texts total one byte each.
const (
	paddedSubtitleCueCount   = 1024
	paddedSubtitleCuePadding = 8 << 10
)

// writePaddedSubtitleFixture emits valid WebVTT cues whose text is a single
// visible byte followed by a large whitespace run. Trimming must detach the cue
// text from the padded block, or extracting the track retains the whole stream.
func writePaddedSubtitleFixture(w io.Writer) error {
	_, err := io.WriteString(w, buildPaddedWebVTT())
	return err
}

// buildPaddedWebVTT builds the padded track in memory so parser-level tests can
// measure retention after the returned string is dropped.
func buildPaddedWebVTT() string {
	var b strings.Builder
	b.WriteString("WEBVTT\n\n")
	padding := strings.Repeat(" ", paddedSubtitleCuePadding)
	for range paddedSubtitleCueCount {
		b.WriteString("00:00:01.000 --> 00:00:02.000\nx")
		b.WriteString(padding)
		b.WriteString("\n\n")
	}
	return b.String()
}

// wideSubtitleCueBytes is one byte past Go's 32 KiB large-object threshold, so
// a per-cue string allocation rounds every cue up to a 40 KiB object instead of
// its reported 32,769 bytes.
const wideSubtitleCueBytes = (32 << 10) + 1

// writeTinySubtitleFixture emits count one-byte WebVTT cues so tests can pin
// the exact cue-count cap without the byte budget tripping first.
func writeTinySubtitleFixture(w io.Writer, count int) error {
	bw := bufio.NewWriterSize(w, 64<<10)
	if _, err := io.WriteString(bw, "WEBVTT\n\n"); err != nil {
		return err
	}
	const cue = "00:00:01.000 --> 00:00:02.000\nx\n\n"
	for range count {
		if _, err := io.WriteString(bw, cue); err != nil {
			return err
		}
	}
	return bw.Flush()
}

// writeWideSubtitleFixture emits count WebVTT cues of wideSubtitleCueBytes
// bytes each, so tests can pin both the retained-heap budget and the reject
// threshold for large cue texts.
func writeWideSubtitleFixture(w io.Writer, count int) error {
	bw := bufio.NewWriterSize(w, 64<<10)
	if _, err := io.WriteString(bw, "WEBVTT\n\n"); err != nil {
		return err
	}
	text := strings.Repeat("x", wideSubtitleCueBytes)
	for range count {
		if _, err := fmt.Fprintf(bw, "00:00:01.000 --> 00:00:02.000\n%s\n\n", text); err != nil {
			return err
		}
	}
	return bw.Flush()
}

const (
	// edgeSubtitleCueBytes is the exact-boundary cue text length: 1,024 cues of
	// this size page-round with the 1,024-cue slice to exactly 32 MiB.
	edgeSubtitleCueBytes = 32719
	// edgeSubtitleTailBytes is the extra cue that pushes the page-rounded
	// allocations one page past the 32 MiB budget while the unrounded payload
	// stays exactly at it.
	edgeSubtitleTailBytes = 976
)

// edgeSubtitleFixtureShapes are the exact heap-page boundary tracks: "reject"
// is the 1,024-cue payload plus one 976-byte cue, whose unrounded total is
// exactly 32 MiB but whose page-rounded allocations retain 33,562,624 bytes;
// "accept" is the 1,024-cue prefix, which page-rounds to exactly 33,554,432.
var edgeSubtitleFixtureShapes = map[string][]struct{ count, bytes int }{
	"reject": {{1024, edgeSubtitleCueBytes}, {1, edgeSubtitleTailBytes}},
	"accept": {{1024, edgeSubtitleCueBytes}},
}

// writeEdgeSubtitleFixture emits a WebVTT track whose finalized cue text and
// []Cue allocations land exactly on Go's 8 KiB heap page boundaries, so tests
// can pin the difference between the unrounded payload and the retained heap.
func writeEdgeSubtitleFixture(w io.Writer, mode string) error {
	shapes, ok := edgeSubtitleFixtureShapes[mode]
	if !ok {
		return fmt.Errorf("invalid edge subtitle fixture %q", mode)
	}
	bw := bufio.NewWriterSize(w, 64<<10)
	if _, err := io.WriteString(bw, "WEBVTT\n\n"); err != nil {
		return err
	}
	for _, shape := range shapes {
		text := strings.Repeat("x", shape.bytes)
		for range shape.count {
			if _, err := fmt.Fprintf(bw, "00:00:01.000 --> 00:00:02.000\n%s\n\n", text); err != nil {
				return err
			}
		}
	}
	return bw.Flush()
}

func runWhisperFixture(args []string) error {
	flags := flag.NewFlagSet(asrWhisperCLI, flag.ContinueOnError)
	model := flags.String("m", "", "")
	lang := flags.String("l", "", "")
	input := flags.String("f", "", "")
	output := flags.String("of", "", "")
	flags.Bool("otxt", false, "")
	flags.Bool("np", false, "")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || !regularModelFile(*model) || *output == "" {
		return fmt.Errorf("invalid Whisper arguments %q", args)
	}
	text := os.Getenv("KANKAN_SUBTITLE_TEST_TEXT")
	if dir := os.Getenv("KANKAN_TEST_CHUNKS"); dir != "" {
		if *lang != "en" {
			return fmt.Errorf("unexpected language %q", *lang)
		}
		data, err := os.ReadFile(*input)
		if err != nil {
			return err
		}
		for n := 1; ; n++ {
			chunk := filepath.Join(dir, fmt.Sprintf("%d.wav", n))
			if _, err := os.Stat(chunk); err == nil {
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err := os.WriteFile(chunk, data, 0600); err != nil {
				return err
			}
			text = fmt.Sprintf("Speech %d", n)
			break
		}
	}
	return os.WriteFile(*output+".txt", []byte(text+"\n"), 0600)
}

func runPunctuationFixture(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("invalid punctuation arguments %q", args)
	}
	if marker := os.Getenv("KANKAN_SEC_PUNCT_RAN"); marker != "" {
		if err := os.WriteFile(marker, []byte("ran"), 0600); err != nil {
			return err
		}
		fmt.Println("Hello world.")
		return nil
	}
	f, err := os.OpenFile(os.Getenv("KANKAN_TEST_PUNCTUATION_INVOCATIONS"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(f, args[1])
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	switch args[1] {
	case "hello there":
		fmt.Println("Hello there!")
	case "wrong content":
		fmt.Println("Unrelated words.")
	default:
		return errors.New("fixture failure")
	}
	return nil
}
