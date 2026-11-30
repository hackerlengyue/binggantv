package subtitle

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPunctuationCircuitBreaker(t *testing.T) {
	modelDir := t.TempDir()
	modelFixture(t, modelDir, punctuationModelDirectory, "model.int8.onnx", "bpe.vocab")
	logPath := filepath.Join(t.TempDir(), "invocations")
	t.Setenv("KANKAN_TEST_PUNCTUATION_INVOCATIONS", logPath)
	cli := executableFixture(t, punctuationCLIName, `
printf '%s\n' "$2" >> "$KANKAN_TEST_PUNCTUATION_INVOCATIONS"
case "$2" in
  "hello there") printf 'Hello there!\n' ;;
  "wrong content") printf 'Unrelated words.\n' ;;
  *) exit 1 ;;
esac
`)
	r := NewPunctuationRestorer(modelDir, cli)
	for _, call := range []struct{ input, want string }{
		{"broken helper", "Broken helper."},
		{"wrong content", "Wrong content."},
		{"hello there", "Hello there!"}, // Success resets the two failures.
		{"broken helper", "Broken helper."},
		{"wrong content", "Wrong content."},
		{"broken helper", "Broken helper."},
		{"hello there", "Hello there."}, // The breaker stays open for this restorer.
	} {
		if got := r.Restore(t.Context(), call.input, true); got != call.want {
			t.Fatalf("Restore(%q) = %q, want %q", call.input, got, call.want)
		}
	}
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(log), "\n"); n != 6 {
		t.Fatalf("helper spawned %d times, want 6", n)
	}
	if got := NewPunctuationRestorer(modelDir, cli).Restore(t.Context(), "hello there", true); got != "Hello there!" {
		t.Fatalf("new restorer returned %q, want helper output", got)
	}
}
