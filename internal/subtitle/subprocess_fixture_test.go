package subtitle

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
