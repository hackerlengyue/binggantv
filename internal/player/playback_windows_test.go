package player

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsPowerRequestRestoresThreadState(t *testing.T) {
	type call struct{ flags, thread uint32 }
	var calls []call
	const prior = esContinuous | esSystemRequired
	r56Swap(t, &setThreadExecutionState, func(flags uint32) (uint32, error) {
		calls = append(calls, call{flags, windows.GetCurrentThreadId()})
		return prior, nil
	})
	p := newSleepPreventer()
	first, err := p.acquireLock()
	if err != nil {
		t.Fatal(err)
	}
	defer first.Release()
	second, err := p.acquireLock()
	if err != nil {
		t.Fatal(err)
	}
	defer second.Release()
	first.Release()
	first.Release()
	if len(calls) != 1 || !p.Held() {
		t.Fatalf("overlapping locks: calls=%v, held=%v", calls, p.Held())
	}
	second.Release()
	if len(calls) != 2 || calls[0].flags != esContinuous|esSystemRequired|esDisplayRequired || calls[1].flags != prior || calls[0].thread != calls[1].thread || p.Held() {
		t.Fatalf("power request lifecycle: calls=%v, held=%v", calls, p.Held())
	}
}

func TestWindowsPowerRequestFailedAcquireCanRetry(t *testing.T) {
	want := errors.New("power request failed")
	r56Swap(t, &setThreadExecutionState, func(uint32) (uint32, error) { return 0, want })
	p := newSleepPreventer()
	if err := p.Acquire(); !errors.Is(err, want) || p.Held() {
		t.Fatalf("failed Acquire: %v, held=%v", err, p.Held())
	}
	setThreadExecutionState = func(uint32) (uint32, error) { return esContinuous, nil }
	if err := p.Acquire(); err != nil {
		t.Fatal(err)
	}
	p.Release()
}

func TestWindowsSegmentReaderPermitsRotationOnLongUnicodePath(t *testing.T) {
	dir := t.TempDir()
	for len([]rune(dir)) < 275 {
		dir = filepath.Join(dir, strings.Repeat("节目", 10))
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "直播.ts")
	if err := os.WriteFile(path, []byte("old segment"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := openRelayFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("new segment"), 0600); err != nil {
		t.Fatal(err)
	}
	old, err := io.ReadAll(f)
	if err != nil || string(old) != "old segment" {
		t.Fatalf("old handle returned %q, %v", old, err)
	}
}
