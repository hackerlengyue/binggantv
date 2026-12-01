package store

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"binggantv/internal/model"
)

func TestSettingsCannotMutateConfigRevisionCounter(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	cfg := &model.Config{ID: "recreated", Type: model.ConfigTypeLocal}
	if err := s.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	previous, err := s.GetConfigRev(cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteConfig(cfg.ID); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		mutate func() error
	}{
		{"set", func() error { return s.SetSetting(configRevSeqKey, "0") }},
		{"delete", func() error { return s.DeleteSetting(configRevSeqKey) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, exists, err := s.GetSetting(configRevSeqKey)
			if err != nil || !exists {
				t.Fatalf("read stored revision counter: exists=%t, error=%v", exists, err)
			}
			if err := tc.mutate(); err == nil || !strings.Contains(err.Error(), "reserved") {
				t.Errorf("mutation error = %v, want reserved-key error", err)
			}
			after, exists, err := s.GetSetting(configRevSeqKey)
			if err != nil || !exists || after != before {
				t.Errorf("revision counter = %q, exists=%t, error=%v, want %q", after, exists, err, before)
			}
		})
	}
	if err := s.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if current, err := s.GetConfigRev(cfg.ID); err != nil || current <= previous {
		t.Errorf("recreated revision = %d, error=%v, want a revision above %d", current, err, previous)
	}
}

func TestQuarantineKeepsDatabaseAndSidecarsPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	suffixes := []string{"", "-wal", "-shm", "-journal"}
	for _, suffix := range suffixes {
		if err := os.WriteFile(path+suffix, []byte("data"+suffix), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	backup, err := quarantineDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Dir(backup))
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o700 {
			t.Errorf("quarantine directory mode = %o, want 700", mode)
		}
	}
	for _, suffix := range suffixes {
		if got, err := os.ReadFile(backup + suffix); err != nil || string(got) != "data"+suffix {
			t.Errorf("quarantined file %q = %q, error=%v", suffix, got, err)
		}
		if _, err := os.Stat(path + suffix); !os.IsNotExist(err) {
			t.Errorf("original file %q still accessible, stat error=%v", suffix, err)
		}
	}
}
