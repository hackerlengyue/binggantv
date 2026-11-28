package epg

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/model"
)

func TestRound37InvalidTransportDoesNotCommitXMLTV(t *testing.T) {
	var hits, validations atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, round35Guide)
	}))
	defer server.Close()

	dir := t.TempDir()
	mgr := NewManager(dir, time.Hour)
	spec := SourceSpec{URL: server.URL + "/demo-a.xml", TransportKey: "demo-a", CacheValid: func() bool {
		validations.Add(1)
		return false
	}}
	ch := model.Channel{model.KeyTvgID: "demo-a"}
	lookup := func(manager *Manager, spec SourceSpec, wantCache bool) {
		t.Helper()
		result := manager.Lookup(t.Context(), server.Client(), ch, []SourceSpec{spec}, time.Now())
		if len(result.Programs) != 1 || len(result.Attempts) != 1 ||
			result.Attempts[0].FromCache != wantCache || !result.Attempts[0].Success {
			t.Fatalf("lookup = %+v, want cache=%t", result, wantCache)
		}
	}
	key := guideCacheKey(spec)
	checkNoFile := func() {
		t.Helper()
		for _, suffix := range []string{"", ".url"} {
			if _, err := os.Stat(filepath.Join(dir, key+suffix)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid transport left a cache file (%q): %v", suffix, err)
			}
		}
	}

	lookup(mgr, spec, false)
	checkNoFile()
	lookup(mgr, spec, false)
	checkNoFile()
	lookup(NewManager(dir, time.Hour), spec, false)
	checkNoFile()
	if hits.Load() != 3 || validations.Load() != 3 {
		t.Fatalf("invalid transport fetched %d times and validated %d times", hits.Load(), validations.Load())
	}

	spec.CacheValid = func() bool { return true }
	lookup(mgr, spec, false)
	lookup(mgr, spec, true)
	lookup(NewManager(dir, time.Hour), spec, true)
	if hits.Load() != 4 {
		t.Fatalf("valid transport fetched %d times in total, want 4", hits.Load())
	}
}
