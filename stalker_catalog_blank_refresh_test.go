package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"binggantv/internal/model"
)

func TestStalkerVODRefreshBlankOrTruncatedPreservesCatalogAndValidEmptySucceeds(t *testing.T) {
	// Modes:
	// 0: healthy populated 2-item catalog
	// 1: HTTP 200 blank/whitespace-only page 1
	// 2: HTTP 200 page 1 advertises total_items=2 with 1 item, page 2 is blank/whitespace-only
	// 3: HTTP 200 valid empty JSON {"js":{"data":[],"total_items":0}}
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch q.Get("action") {
		case "handshake":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"js":{"token":"tok-vod-refresh"}}`))
		case "get_profile":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
		case "get_categories":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"Movies"},{"id":"2","title":"Docs"}]}`))
		case "get_ordered_list":
			switch mode.Load() {
			case 0:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"js":{"total_items":2,"max_page_items":14,"data":[
					{"id":"10","name":"Interstellar","cmd":"/media/10.mpg","category_id":"1"},
					{"id":"11","name":"Planet Earth","cmd":"/media/11.mpg","category_id":"2"}
				]}}`))
			case 1:
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("   \r\n\t  "))
			case 2:
				if q.Get("p") == "1" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"js":{"total_items":2,"max_page_items":1,"data":[
						{"id":"99","name":"Partial Movie","cmd":"/media/99.mpg","category_id":"1"}
					]}}`))
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(" \n "))
			case 3:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"js":{"data":[],"total_items":0}}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := newApp()
	defer a.shutdown()
	disp := newTestUIDispatcher(a)

	cfg := &model.Config{
		ID:        "cfg-stalker-vod-refresh",
		Title:     "Stalker VOD",
		Type:      model.ConfigTypeStalker,
		RemoteURL: srv.URL + "/c",
		Password:  "00:1A:79:11:22:33",
		Selected:  true,
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID

	// Initial load populates the cached VOD catalog.
	a.ensureVODLoaded(cfg, false)
	disp.waitAndDrain(t, func() bool {
		e := a.vodCacheEntryFor(cfg)
		return e.loaded && !e.loading
	})
	entry := a.vodCacheEntryFor(cfg)
	if entry.err != nil || len(entry.items) != 2 || len(entry.cats) != 2 {
		t.Fatalf("initial VOD load failed: err=%v items=%d cats=%v", entry.err, len(entry.items), entry.cats)
	}

	wantNotice := vodSeriesErrorText(a.settings.language, &model.SourceError{Kind: model.ErrKindInvalidContent})

	// 1. Refresh against blank/whitespace-only first page -> error surfaced, catalog preserved.
	a.scopedNotices = nil
	mode.Store(1)
	a.ensureVODLoaded(cfg, true)
	disp.waitAndDrain(t, func() bool { return !a.vodCacheEntryFor(cfg).loading })
	var srcErr *model.SourceError
	if !errors.As(entry.err, &srcErr) || srcErr.Kind != model.ErrKindInvalidContent {
		t.Fatalf("blank first-page VOD refresh err = %v, want SourceError(ErrKindInvalidContent)", entry.err)
	}
	if !entry.loaded || len(entry.items) != 2 || entry.items[0].Name() != "Interstellar" || entry.items[1].Name() != "Planet Earth" {
		t.Fatalf("blank first-page VOD refresh overwrote cached catalog: loaded=%v items=%+v", entry.loaded, entry.items)
	}
	if len(a.scopedNotices) != 1 || a.scopedNotices[0].scope != winScopeMain || a.scopedNotices[0].toast.Type != "error" || a.scopedNotices[0].toast.Title != wantNotice {
		t.Fatalf("blank first-page VOD refresh notice = %+v, want error %q", a.scopedNotices, wantNotice)
	}

	// 2. Refresh against page 1 with total_items > len(page1) + blank page 2 -> error surfaced, catalog preserved.
	a.scopedNotices = nil
	mode.Store(2)
	a.ensureVODLoaded(cfg, true)
	disp.waitAndDrain(t, func() bool { return !a.vodCacheEntryFor(cfg).loading })
	srcErr = nil
	if !errors.As(entry.err, &srcErr) || srcErr.Kind != model.ErrKindInvalidContent {
		t.Fatalf("blank second-page VOD refresh err = %v, want SourceError(ErrKindInvalidContent)", entry.err)
	}
	if !entry.loaded || len(entry.items) != 2 || entry.items[0].Name() != "Interstellar" || entry.items[1].Name() != "Planet Earth" {
		t.Fatalf("blank second-page VOD refresh overwrote cached catalog: loaded=%v items=%+v", entry.loaded, entry.items)
	}
	if len(a.scopedNotices) != 1 || a.scopedNotices[0].scope != winScopeMain || a.scopedNotices[0].toast.Type != "error" || a.scopedNotices[0].toast.Title != wantNotice {
		t.Fatalf("blank second-page VOD refresh notice = %+v, want error %q", a.scopedNotices, wantNotice)
	}

	// 3. Refresh against valid empty JSON {"js":{"data":[],"total_items":0}} -> accepted cleanly.
	a.scopedNotices = nil
	mode.Store(3)
	a.ensureVODLoaded(cfg, true)
	disp.waitAndDrain(t, func() bool { return !a.vodCacheEntryFor(cfg).loading })
	if entry.err != nil {
		t.Fatalf("valid empty JSON VOD refresh failed: %v", entry.err)
	}
	if !entry.loaded || len(entry.items) != 0 || len(entry.cats) != 0 {
		t.Fatalf("valid empty JSON VOD refresh expected empty loaded catalog, got loaded=%v items=%d cats=%d",
			entry.loaded, len(entry.items), len(entry.cats))
	}
	if len(a.scopedNotices) != 0 {
		t.Fatalf("valid empty JSON VOD refresh queued unexpected notices: %+v", a.scopedNotices)
	}
}

func TestStalkerSeriesRefreshBlankOrTruncatedPreservesCatalogAndValidEmptySucceeds(t *testing.T) {
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch q.Get("action") {
		case "handshake":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"js":{"token":"tok-series-refresh"}}`))
		case "get_profile":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
		case "get_categories":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"js":[{"id":"9","title":"Crime"}]}`))
		case "get_ordered_list":
			switch mode.Load() {
			case 0:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"js":{"total_items":2,"max_page_items":14,"data":[
					{"id":"77","name":"Breaking Bad","category_id":"9"},
					{"id":"88","name":"The Wire","category_id":"9"}
				]}}`))
			case 1:
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("\t\r\n "))
			case 2:
				if q.Get("p") == "1" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"js":{"total_items":2,"max_page_items":1,"data":[
						{"id":"99","name":"Partial Show","category_id":"9"}
					]}}`))
					return
				}
				w.WriteHeader(http.StatusOK)
			case 3:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"js":{"data":[],"total_items":0}}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := newApp()
	defer a.shutdown()
	disp := newTestUIDispatcher(a)

	cfg := &model.Config{
		ID:        "cfg-stalker-series-refresh",
		Title:     "Stalker Series",
		Type:      model.ConfigTypeStalker,
		RemoteURL: srv.URL + "/c",
		Password:  "00:1A:79:AA:BB:CC",
		Selected:  true,
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID

	// Initial load populates the cached Series catalog.
	a.ensureSeriesLoaded(cfg, false)
	disp.waitAndDrain(t, func() bool {
		e := a.seriesCacheEntryFor(cfg)
		return e.loaded && !e.loading
	})
	entry := a.seriesCacheEntryFor(cfg)
	if entry.err != nil || len(entry.items) != 2 || len(entry.cats) != 1 {
		t.Fatalf("initial Series load failed: err=%v items=%d cats=%v", entry.err, len(entry.items), entry.cats)
	}

	wantNotice := vodSeriesErrorText(a.settings.language, &model.SourceError{Kind: model.ErrKindInvalidContent})

	// 1. Refresh against blank/whitespace-only first page -> error surfaced, catalog preserved.
	a.scopedNotices = nil
	mode.Store(1)
	a.ensureSeriesLoaded(cfg, true)
	disp.waitAndDrain(t, func() bool { return !a.seriesCacheEntryFor(cfg).loading })
	var srcErr *model.SourceError
	if !errors.As(entry.err, &srcErr) || srcErr.Kind != model.ErrKindInvalidContent {
		t.Fatalf("blank first-page Series refresh err = %v, want SourceError(ErrKindInvalidContent)", entry.err)
	}
	if !entry.loaded || len(entry.items) != 2 || entry.items[0].Name != "Breaking Bad" || entry.items[1].Name != "The Wire" {
		t.Fatalf("blank first-page Series refresh overwrote cached catalog: loaded=%v items=%+v", entry.loaded, entry.items)
	}
	if len(a.scopedNotices) != 1 || a.scopedNotices[0].scope != winScopeMain || a.scopedNotices[0].toast.Type != "error" || a.scopedNotices[0].toast.Title != wantNotice {
		t.Fatalf("blank first-page Series refresh notice = %+v, want error %q", a.scopedNotices, wantNotice)
	}

	// 2. Refresh against page 1 with total_items > len(page1) + blank page 2 -> error surfaced, catalog preserved.
	a.scopedNotices = nil
	mode.Store(2)
	a.ensureSeriesLoaded(cfg, true)
	disp.waitAndDrain(t, func() bool { return !a.seriesCacheEntryFor(cfg).loading })
	srcErr = nil
	if !errors.As(entry.err, &srcErr) || srcErr.Kind != model.ErrKindInvalidContent {
		t.Fatalf("blank second-page Series refresh err = %v, want SourceError(ErrKindInvalidContent)", entry.err)
	}
	if !entry.loaded || len(entry.items) != 2 || entry.items[0].Name != "Breaking Bad" || entry.items[1].Name != "The Wire" {
		t.Fatalf("blank second-page Series refresh overwrote cached catalog: loaded=%v items=%+v", entry.loaded, entry.items)
	}
	if len(a.scopedNotices) != 1 || a.scopedNotices[0].scope != winScopeMain || a.scopedNotices[0].toast.Type != "error" || a.scopedNotices[0].toast.Title != wantNotice {
		t.Fatalf("blank second-page Series refresh notice = %+v, want error %q", a.scopedNotices, wantNotice)
	}

	// 3. Refresh against valid empty JSON {"js":{"data":[],"total_items":0}} -> accepted cleanly.
	a.scopedNotices = nil
	mode.Store(3)
	a.ensureSeriesLoaded(cfg, true)
	disp.waitAndDrain(t, func() bool { return !a.seriesCacheEntryFor(cfg).loading })
	if entry.err != nil {
		t.Fatalf("valid empty JSON Series refresh failed: %v", entry.err)
	}
	if !entry.loaded || len(entry.items) != 0 || len(entry.cats) != 0 {
		t.Fatalf("valid empty JSON Series refresh expected empty loaded catalog, got loaded=%v items=%d cats=%d",
			entry.loaded, len(entry.items), len(entry.cats))
	}
	if len(a.scopedNotices) != 0 {
		t.Fatalf("valid empty JSON Series refresh queued unexpected notices: %+v", a.scopedNotices)
	}
}
