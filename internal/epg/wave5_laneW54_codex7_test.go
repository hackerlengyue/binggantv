package epg

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/model"
)

type codex7RoundTripFunc func(*http.Request) (*http.Response, error)

func (fn codex7RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

// Codex Review #7 P3 #1: if caller ctx is canceled during either today's DIYP
// request or the overnight backfill and the transport returns an ordinary
// connection error, lookupDIYP must return ctx.Err() (not the transport error).
func TestCodex7DIYPCanceledCallerReturnsCtxErrOnTransportError(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 3, 0, 30, 0, 0, loc)
	ch := model.Channel{model.KeyName: "CCTV1", model.KeyTvgName: "CCTV1"}
	spec := SourceSpec{URL: "http://epg.example.test/diyp"}

	for _, tc := range []struct {
		name           string
		cancelOnSecond bool
	}{
		{name: "today_request", cancelOnSecond: false},
		{name: "overnight_backfill", cancelOnSecond: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			calls := 0
			client := &http.Client{
				Transport: codex7RoundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					if tc.cancelOnSecond && calls == 1 {
						return &http.Response{
							StatusCode: http.StatusNotFound,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader("not found")),
							Request:    r,
						}, nil
					}
					cancel()
					return nil, errors.New("connection reset by peer")
				}),
			}
			m := NewManager("", time.Hour)
			var attempt AttemptResult
			_, err := m.lookupDIYP(ctx, client, ch, spec, now, lookupDay{}, &attempt, diypLookupVersion{})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("lookupDIYP err = %v, want context.Canceled", err)
			}
		})
	}
}

// Codex Review #7 P3 #2: at 00:30 when today's DIYP returns 404 and yesterday's
// schedule holds an overnight programme (23:30-01:00) that is still airing,
// HasFreshCacheForChannel must recognize it as fresh (and return false once
// that overnight programme has ended).
func TestCodex7HasFreshCacheForChannelRecognizesOvernightProgramme(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 3, 0, 30, 0, 0, loc)
	ch := model.Channel{model.KeyName: "CCTV1", model.KeyTvgName: "CCTV1"}
	spec := SourceSpec{URL: "http://epg.example.test/diyp"}

	client := &http.Client{
		Transport: codex7RoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Query().Get("date") {
			case "2026-12-03":
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("not found")),
					Request:    r,
				}, nil
			case "2026-12-02":
				body := `{"channel_name":"CCTV1","date":"2026-12-02","epg_data":[{"start":"23:30","end":"01:00","title":"Late Movie"}]}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    r,
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("unexpected date")),
					Request:    r,
				}, nil
			}
		}),
	}

	m := NewManager("", time.Hour)
	res := m.Lookup(context.Background(), client, ch, []SourceSpec{spec}, now)
	if res.Current == nil || res.Current.Title != "Late Movie" {
		t.Fatalf("Current = %+v (attempts=%+v), want Late Movie", res.Current, res.Attempts)
	}
	// Align cached fetchedAt with the simulated clock `now`.
	m.mu.Lock()
	for _, entry := range m.diyp {
		entry.fetchedAt = now
	}
	m.mu.Unlock()

	if !m.HasFreshCacheForChannel([]SourceSpec{spec}, ch, time.Time{}, now, time.Hour) {
		t.Fatal("live HasFreshCacheForChannel returned false for a cached overnight programme still airing at 00:30")
	}

	// Once the overnight programme has ended (01:30), a live probe (zero day)
	// must no longer suppress today's foreground refresh, whereas an explicit
	// date probe for today still recognizes the usable overnight schedule.
	later := time.Date(2026, 12, 3, 1, 30, 0, 0, loc)
	if m.HasFreshCacheForChannel([]SourceSpec{spec}, ch, time.Time{}, later, 2*time.Hour) {
		t.Fatal("live HasFreshCacheForChannel returned true after the overnight programme ended at 01:00")
	}
	if !m.HasFreshCacheForChannel([]SourceSpec{spec}, ch, later, later, 2*time.Hour) {
		t.Fatal("explicit-date HasFreshCacheForChannel returned false for today's usable overnight programme at 01:30")
	}
}

type codex8CancelOnCloseBody struct {
	r      *strings.Reader
	cancel func()
}

func (b *codex8CancelOnCloseBody) Read(p []byte) (int, error) { return b.r.Read(p) }
func (b *codex8CancelOnCloseBody) Close() error {
	b.cancel()
	return nil
}

// Codex Review #8 P3 #1: caller cancellation occurring during an XMLTV-formatted
// DIYP response must return context.Canceled rather than errXMLTVResponse.
func TestCodex8CancellationWinsOverXMLTVFormat(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, loc)
	ch := model.Channel{model.KeyName: "CCTV1", model.KeyTvgName: "CCTV1"}
	spec := SourceSpec{URL: "http://epg.example.test/diyp"}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &http.Client{
		Transport: codex7RoundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/xml"}},
				Body:       &codex8CancelOnCloseBody{r: strings.NewReader("<tv></tv>"), cancel: cancel},
				Request:    r,
			}, nil
		}),
	}
	m := NewManager("", time.Hour)
	var attempt AttemptResult
	_, err := m.lookupDIYP(ctx, client, ch, spec, now, lookupDay{}, &attempt, diypLookupVersion{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("lookupDIYP err = %v, want context.Canceled", err)
	}
}

// Codex Review #8 P3 #2: an overnight row from the preceding provider date must
// start at or before the shifted window boundary (not solely before providerNow)
// to match lookupDIYP's backfill filter.
func TestCodex8FreshOvernightMustCrossShiftedBoundary(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	// +1h shift puts today's shifted provider boundary at 2026-12-02 23:00.
	// At requester 00:30, providerNow is 2026-12-02 23:30.
	now := time.Date(2026, 12, 3, 0, 30, 0, 0, loc)
	ch := model.Channel{
		model.KeyName:     "CCTV1",
		model.KeyTvgName:  "CCTV1",
		model.KeyTvgShift: "+1",
	}
	spec := SourceSpec{URL: "http://epg.example.test/diyp"}

	// Preceding provider date (2026-12-01) has two rows:
	//   - 22:30-23:10 (ended before providerNow 23:30)
	//   - 23:15-23:45 (started AFTER the 23:00 shifted boundary, so lookupDIYP excludes it)
	prevDay := time.Date(2026, 12, 1, 0, 0, 0, 0, loc)
	m := NewManager("", time.Hour)
	m.mu.Lock()
	m.diyp[diypCacheKey(spec, "CCTV1", prevDay)] = &diypEntry{
		specKey:   diypSpecKey(spec),
		date:      prevDay,
		fetchedAt: now,
		programs: []Programme{
			{
				Title: "Ended Before Now",
				Start: time.Date(2026, 12, 2, 22, 30, 0, 0, loc),
				Stop:  time.Date(2026, 12, 2, 23, 10, 0, 0, loc),
			},
			{
				Title: "Started After Boundary",
				Start: time.Date(2026, 12, 2, 23, 15, 0, 0, loc),
				Stop:  time.Date(2026, 12, 2, 23, 45, 0, 0, loc),
			},
		},
	}
	m.mu.Unlock()

	if m.HasFreshCacheForChannel([]SourceSpec{spec}, ch, time.Time{}, now, time.Hour) {
		t.Fatal("live HasFreshCacheForChannel accepted a preceding-date row that started after the shifted boundary")
	}
	// An explicit-date probe for today accepts Row 1 (22:30-23:10 crosses the
	// 23:00 shifted boundary), but rejects when only Row 2 (23:15-23:45) exists.
	if !m.HasFreshCacheForChannel([]SourceSpec{spec}, ch, now, now, time.Hour) {
		t.Fatal("explicit-date HasFreshCacheForChannel missed Row 1 crossing the 23:00 shifted boundary")
	}
	m.mu.Lock()
	m.diyp[diypCacheKey(spec, "CCTV1", prevDay)].programs = m.diyp[diypCacheKey(spec, "CCTV1", prevDay)].programs[1:]
	m.mu.Unlock()
	if m.HasFreshCacheForChannel([]SourceSpec{spec}, ch, now, now, time.Hour) {
		t.Fatal("explicit-date HasFreshCacheForChannel accepted a preceding-date row that started after the shifted boundary")
	}
}

// Codex Review #9 P3: when the first provider date already has a route-valid
// cached schedule under its cache TTL whose first programme starts at or before
// the shifted boundary (so lookup skips overnight backfill), HasFreshCacheForChannel
// must not accept the preceding date's overnight row.
func TestCodex9FreshOvernightSkippedByFirstDate(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	// tvg-shift=-1 shifts requester 2026-12-03 [00:00, 24:00) to provider
	// [2026-12-03 01:00, 2026-12-04 01:00).
	day := time.Date(2026, 12, 3, 0, 0, 0, 0, loc)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, loc)
	ch := model.Channel{
		model.KeyName:     "CCTV1",
		model.KeyTvgName:  "CCTV1",
		model.KeyTvgShift: "-1",
	}
	spec := SourceSpec{URL: "http://epg.example.test/diyp"}

	prevDay := time.Date(2026, 12, 2, 0, 0, 0, 0, loc)
	firstDay := time.Date(2026, 12, 3, 0, 0, 0, 0, loc)
	m := NewManager("", time.Hour)
	m.mu.Lock()
	m.diyp[diypCacheKey(spec, "CCTV1", prevDay)] = &diypEntry{
		specKey:   diypSpecKey(spec),
		date:      prevDay,
		fetchedAt: now,
		programs: []Programme{
			{
				Title: "Overnight Movie",
				Start: time.Date(2026, 12, 2, 23, 30, 0, 0, loc),
				Stop:  time.Date(2026, 12, 3, 2, 0, 0, 0, loc),
			},
		},
	}
	m.diyp[diypCacheKey(spec, "CCTV1", firstDay)] = &diypEntry{
		specKey:   diypSpecKey(spec),
		date:      firstDay,
		fetchedAt: now,
		programs: []Programme{
			{
				Title: "Early News",
				Start: time.Date(2026, 12, 3, 0, 0, 0, 0, loc),
				Stop:  time.Date(2026, 12, 3, 0, 30, 0, 0, loc),
			},
		},
	}
	m.mu.Unlock()

	if m.HasFreshCacheForChannel([]SourceSpec{spec}, ch, day, now, time.Hour) {
		t.Fatal("HasFreshCacheForChannel accepted preceding-date overnight row despite first-date schedule suppressing backfill")
	}
}

// Codex Review #10 P3 #1: backfill eligibility uses the shifted window start
// (`01:00`), not provider-now (`01:30`), so a first-date schedule starting at
// `01:15` (within TTL but older than maxAge) does not suppress a fresh
// preceding-date overnight programme still airing at `01:30`.
func TestCodex10FreshOvernightUsesShiftedDayStartForEligibility(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	// Local 00:30 with tvg-shift=-1 => shifted window starts at 01:00,
	// providerNow is 01:30.
	now := time.Date(2026, 12, 3, 0, 30, 0, 0, loc)
	ch := model.Channel{
		model.KeyName:     "CCTV1",
		model.KeyTvgName:  "CCTV1",
		model.KeyTvgShift: "-1",
	}
	spec := SourceSpec{URL: "http://epg.example.test/diyp"}

	prevDay := time.Date(2026, 12, 2, 0, 0, 0, 0, loc)
	firstDay := time.Date(2026, 12, 3, 0, 0, 0, 0, loc)
	m := NewManager("", time.Hour)
	m.mu.Lock()
	m.diyp[diypCacheKey(spec, "CCTV1", prevDay)] = &diypEntry{
		specKey:   diypSpecKey(spec),
		date:      prevDay,
		fetchedAt: now, // fresh within 5m maxAge
		programs: []Programme{
			{
				Title: "Overnight Movie",
				Start: time.Date(2026, 12, 2, 23, 30, 0, 0, loc),
				Stop:  time.Date(2026, 12, 3, 2, 0, 0, 0, loc),
			},
		},
	}
	m.diyp[diypCacheKey(spec, "CCTV1", firstDay)] = &diypEntry{
		specKey:   diypSpecKey(spec),
		date:      firstDay,
		fetchedAt: now.Add(-10 * time.Minute), // within diypTodayTTL, older than 5m maxAge
		programs: []Programme{
			{
				Title: "Starts After 01:00",
				Start: time.Date(2026, 12, 3, 1, 15, 0, 0, loc),
				Stop:  time.Date(2026, 12, 3, 1, 20, 0, 0, loc),
			},
		},
	}
	m.mu.Unlock()

	if !m.HasFreshCacheForChannel([]SourceSpec{spec}, ch, now, now, 5*time.Minute) {
		t.Fatal("HasFreshCacheForChannel missed a fresh preceding-date overnight programme when first-date started after shifted window start")
	}
}

// Codex Review #10 P3 #2: returning context.Canceled from a DIYP transport
// while caller ctx is active must stop the source loop without requesting
// backup sources.
func TestCodex10TransportCancellationStopsSourceFallback(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, loc)
	ch := model.Channel{model.KeyName: "CCTV1", model.KeyTvgName: "CCTV1"}
	primary := SourceSpec{URL: "http://primary.example.test/diyp"}
	backup := SourceSpec{URL: "http://backup.example.test/diyp"}

	backupCalled := false
	client := &http.Client{
		Transport: codex7RoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "backup.example.test" {
				backupCalled = true
				return nil, errors.New("unexpected backup request")
			}
			return nil, context.Canceled
		}),
	}
	m := NewManager("", time.Hour)
	res := m.Lookup(context.Background(), client, ch, []SourceSpec{primary, backup}, now)
	if backupCalled {
		t.Fatal("Lookup requested backup source after primary transport returned context.Canceled")
	}
	if !res.Attempts[0].Attempted || res.Attempts[1].Attempted {
		t.Fatalf("unexpected attempts: %+v", res.Attempts)
	}
}

// Codex Review #10 P3 #3: canceling a lookup during XMLTV route invalidation
// must abort promptly instead of blocking until another holder releases the
// directory lock.
func TestCodex10CanceledLoadDoesNotWaitForRouteInvalidationLock(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	holder := NewManager(dir, time.Hour)
	spec := SourceSpec{
		URL: "https://guide.example.com/codex10-invalidate.xml",
		ValidateHops: func(hops map[string]string) bool {
			return false
		},
	}
	key := guideCacheKey(spec)
	m.mu.Lock()
	m.entries[key] = &guideEntry{
		guide:      &Guide{LoadedAt: time.Now()},
		lastUsed:   time.Now(),
		nativeHops: map[string]string{spec.URL: ""},
	}
	m.mu.Unlock()

	unlockHolder, err := holder.lockCacheDirectory()
	if err != nil {
		t.Fatalf("hold exclusive directory lock: %v", err)
	}
	defer unlockHolder()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, loadErr := m.loadGuide(ctx, &http.Client{}, spec)
		done <- loadErr
	}()
	time.Sleep(25 * time.Millisecond)
	cancel()

	select {
	case loadErr := <-done:
		if !errors.Is(loadErr, context.Canceled) {
			t.Fatalf("loadGuide err = %v, want context.Canceled", loadErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled loadGuide blocked on route invalidation directory lock")
	}
}

// Codex Review #11 P3: distinguish live probes (zero day: require a current or
// upcoming programme) from explicit date probes (non-zero day: require overlap
// with the shifted day window, including overnight backfill).
func TestCodex11LiveVsExplicitDateFreshness(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)

	t.Run("live_rejects_finished_shifted_schedule", func(t *testing.T) {
		// At 02:00 with tvg-shift=+1, yesterday's 23:15-23:30 programme ended
		// at 00:30 local time; today returns 404. Lookup has no current or next
		// programme, so a live probe must return false.
		now := time.Date(2026, 12, 3, 2, 0, 0, 0, loc)
		ch := model.Channel{
			model.KeyName:     "CCTV1",
			model.KeyTvgName:  "CCTV1",
			model.KeyTvgShift: "+1",
		}
		spec := SourceSpec{URL: "http://epg.example.test/diyp"}
		yesterday := time.Date(2026, 12, 2, 0, 0, 0, 0, loc)

		m := NewManager("", time.Hour)
		m.mu.Lock()
		m.diyp[diypCacheKey(spec, "CCTV1", yesterday)] = &diypEntry{
			specKey:   diypSpecKey(spec),
			date:      yesterday,
			fetchedAt: now,
			programs: []Programme{
				{
					Title: "Finished Show",
					Start: time.Date(2026, 12, 2, 23, 15, 0, 0, loc),
					Stop:  time.Date(2026, 12, 2, 23, 30, 0, 0, loc),
				},
			},
		}
		m.mu.Unlock()

		if m.HasFreshCacheForChannel([]SourceSpec{spec}, ch, time.Time{}, now, time.Hour) {
			t.Fatal("live HasFreshCacheForChannel reported a finished shifted schedule as fresh")
		}
		if !m.HasFreshCacheForChannel([]SourceSpec{spec}, ch, now, now, time.Hour) {
			t.Fatal("explicit-date HasFreshCacheForChannel rejected a schedule overlapping today's shifted window")
		}
	})

	t.Run("explicit_today_accepts_overnight_after_end", func(t *testing.T) {
		// At 02:00, today returns 404 and yesterday has 23:30-01:00.
		// LookupForDate(today) serves that overnight programme, so explicit
		// probe must return true while live probe returns false.
		now := time.Date(2026, 12, 3, 2, 0, 0, 0, loc)
		ch := model.Channel{model.KeyName: "CCTV1", model.KeyTvgName: "CCTV1"}
		spec := SourceSpec{URL: "http://epg.example.test/diyp"}
		yesterday := time.Date(2026, 12, 2, 0, 0, 0, 0, loc)

		m := NewManager("", time.Hour)
		m.mu.Lock()
		m.diyp[diypCacheKey(spec, "CCTV1", yesterday)] = &diypEntry{
			specKey:   diypSpecKey(spec),
			date:      yesterday,
			fetchedAt: now,
			programs: []Programme{
				{
					Title: "Overnight Movie",
					Start: time.Date(2026, 12, 2, 23, 30, 0, 0, loc),
					Stop:  time.Date(2026, 12, 3, 1, 0, 0, 0, loc),
				},
			},
		}
		m.mu.Unlock()

		if m.HasFreshCacheForChannel([]SourceSpec{spec}, ch, time.Time{}, now, time.Hour) {
			t.Fatal("live HasFreshCacheForChannel returned true for an already-ended overnight programme at 02:00")
		}
		if !m.HasFreshCacheForChannel([]SourceSpec{spec}, ch, now, now, time.Hour) {
			t.Fatal("explicit-date HasFreshCacheForChannel returned false for today's usable overnight programme at 02:00")
		}
	})
}

// Codex Review #12 P3s:
//  1. Warm XMLTV miss on an extensionless endpoint must continue to DIYP so a
//     cached overnight DIYP row that HasFreshCacheForChannel accepts is reachable.
//  2. An XMLTV response on the second shifted date must evaluate accumulated
//     DIYP rows before falling back to XMLTV.
//  3. HasFreshCacheForChannel must share LookupForDate's civil-date catch-up
//     range check and reject dates outside [today-MaxEPGBackfillDays, today].
func TestCodex12WarmXMLTVMissShiftedFallbackAndDateWindow(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)

	t.Run("warm_xmltv_miss_serves_cached_overnight_diyp", func(t *testing.T) {
		// Use wall-aligned dates so fetchDIYPForDate's time.Now() TTL check
		// agrees with now.
		base := time.Now().In(loc)
		today := time.Date(base.Year(), base.Month(), base.Day(), 0, 30, 0, 0, loc)
		yesterday := addCivilDays(civilDayStart(today, loc), -1)
		yesterdayStr := yesterday.Format("2006-01-02")
		todayStr := today.Format("2006-01-02")

		xmlOther := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="other"><display-name>OtherCH</display-name></channel>` +
			`<programme start="` + today.Format("20060102") + `000000 +0800" stop="` + today.Format("20060102") + `020000 +0800" channel="other"><title>Other</title></programme></tv>`
		diypYesterday := `{"channel_name":"CCTV1","date":"` + yesterdayStr + `","epg_data":[{"start":"23:30","end":"01:00","title":"Late Movie"}]}`

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("date") == yesterdayStr {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(diypYesterday))
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlOther))
		}))
		t.Cleanup(srv.Close)

		spec := SourceSpec{URL: srv.URL + "/epg"}
		ch := model.Channel{model.KeyName: "CCTV1", model.KeyTvgName: "CCTV1"}
		otherCh := model.Channel{model.KeyName: "OtherCH", model.KeyTvgName: "OtherCH"}

		m := NewManager("", time.Hour)
		// 1. Cache yesterday's DIYP overnight programme (23:30-01:00).
		if res := m.LookupForDate(t.Context(), srv.Client(), ch, []SourceSpec{spec}, today, yesterday); len(res.Programs) == 0 {
			t.Fatalf("failed to seed yesterday DIYP cache: %+v", res.Attempts)
		}
		// 2. Warm the extensionless endpoint's XMLTV cache using another channel.
		if res := m.Lookup(t.Context(), srv.Client(), otherCh, []SourceSpec{spec}, today); len(res.Programs) == 0 {
			t.Fatalf("failed to seed warm XMLTV cache for %s: %+v", todayStr, res.Attempts)
		}
		// 3. Probe and live Lookup at 00:30 must agree: both see the overnight row.
		if !m.HasFreshCacheForChannel([]SourceSpec{spec}, ch, time.Time{}, today, time.Hour) {
			t.Fatal("HasFreshCacheForChannel expected true for cached overnight DIYP row")
		}
		res := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, today)
		if res.Current == nil || res.Current.Title != "Late Movie" || !res.UsedDIYP {
			t.Fatalf("Lookup at 00:30 after warm XMLTV miss = (current=%+v, usedDIYP=%v, attempts=%+v), want Late Movie via DIYP",
				res.Current, res.UsedDIYP, res.Attempts)
		}
	})

	t.Run("secondary_shifted_date_xmltv_preserves_usable_diyp", func(t *testing.T) {
		base := time.Now().In(loc)
		now := time.Date(base.Year(), base.Month(), base.Day(), 0, 45, 0, 0, loc)
		yesterday := addCivilDays(civilDayStart(now, loc), -1)
		yesterdayStr := yesterday.Format("2006-01-02")

		xmlOther := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="other"><display-name>OtherCH</display-name></channel></tv>`
		diypYesterday := `{"channel_name":"CCTV1","date":"` + yesterdayStr + `","epg_data":[{"start":"23:30","end":"24:00","title":"Shifted Airing"}]}`

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("date") == yesterdayStr {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(diypYesterday))
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlOther))
		}))
		t.Cleanup(srv.Close)

		spec := SourceSpec{URL: srv.URL + "/epg"}
		ch := model.Channel{
			model.KeyName:     "CCTV1",
			model.KeyTvgName:  "CCTV1",
			model.KeyTvgShift: "+1",
		}
		m := NewManager("", time.Hour)
		res := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now)
		if res.Current == nil || res.Current.Title != "Shifted Airing" || !res.UsedDIYP {
			t.Fatalf("Lookup with shifted DIYP + secondary XMLTV = (current=%+v, usedDIYP=%v, attempts=%+v), want Shifted Airing via DIYP",
				res.Current, res.UsedDIYP, res.Attempts)
		}
		if !m.HasFreshCacheForChannel([]SourceSpec{spec}, ch, time.Time{}, now, time.Hour) {
			t.Fatal("HasFreshCacheForChannel returned false for shifted airing DIYP programme")
		}
	})

	t.Run("explicit_date_out_of_catchup_window_not_fresh", func(t *testing.T) {
		beforeMidnight := time.Date(2026, 12, 3, 23, 59, 0, 0, loc)
		afterMidnight := time.Date(2026, 12, 4, 0, 1, 0, 0, loc)
		earliest := addCivilDays(civilDayStart(beforeMidnight, loc), -MaxEPGBackfillDays)

		spec := SourceSpec{URL: "http://epg.example.test/diyp"}
		ch := model.Channel{model.KeyName: "CCTV1", model.KeyTvgName: "CCTV1"}
		m := NewManager("", time.Hour)
		m.mu.Lock()
		m.diyp[diypCacheKey(spec, "CCTV1", earliest)] = &diypEntry{
			specKey:   diypSpecKey(spec),
			date:      earliest,
			fetchedAt: beforeMidnight,
			programs: []Programme{
				{
					Title: "Old Day Show",
					Start: time.Date(earliest.Year(), earliest.Month(), earliest.Day(), 12, 0, 0, 0, loc),
					Stop:  time.Date(earliest.Year(), earliest.Month(), earliest.Day(), 13, 0, 0, 0, loc),
				},
			},
		}
		m.mu.Unlock()

		if !m.HasFreshCacheForChannel([]SourceSpec{spec}, ch, earliest, beforeMidnight, time.Hour) {
			t.Fatal("earliest selectable day at 23:59 should be fresh")
		}
		if m.HasFreshCacheForChannel([]SourceSpec{spec}, ch, earliest, afterMidnight, time.Hour) {
			t.Fatal("earliest day after leaving catch-up window at 00:01 must not report fresh")
		}
		res := m.LookupForDate(t.Context(), nil, ch, []SourceSpec{spec}, afterMidnight, earliest)
		if len(res.Programs) != 0 {
			t.Fatalf("LookupForDate accepted out-of-window date: %+v", res.Programs)
		}
	})
}

// Codex Review #13 P3s:
//  1. XMLTV on first shifted date must still check remaining shifted dates in cache.
//  2. Overnight backfill must stay cache-only once XMLTV is detected.
//  3. Warm XMLTV with an upcoming Next programme (e.g. tomorrow) is usable for
//     live lookup without probing DIYP over the network.
//  4. Expired DIYP on one alias must not suppress usable XMLTV on another alias.
func TestCodex13ShiftedCacheOnlyWarmNextAndExpiredFallback(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)

	t.Run("xmltv_on_first_shifted_date_serves_cached_second_date_diyp", func(t *testing.T) {
		base := time.Now().In(loc)
		now := time.Date(base.Year(), base.Month(), base.Day(), 1, 30, 0, 0, loc)
		todayDate := civilDayStart(now, loc)
		todayStr := todayDate.Format("2006-01-02")

		xmlOther := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="other"><display-name>OtherCH</display-name></channel></tv>`
		diypToday := `{"channel_name":"CCTV1","date":"` + todayStr + `","epg_data":[{"start":"00:00","end":"02:00","title":"Today Live"}]}`

		var hits int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			if r.URL.Query().Get("date") == todayStr {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(diypToday))
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlOther))
		}))
		t.Cleanup(srv.Close)

		spec := SourceSpec{URL: srv.URL + "/epg"}
		chNoShift := model.Channel{model.KeyName: "CCTV1", model.KeyTvgName: "CCTV1"}
		chShifted := model.Channel{model.KeyName: "CCTV1", model.KeyTvgName: "CCTV1", model.KeyTvgShift: "+1"}
		m := NewManager("", time.Hour)

		// Seed today's DIYP schedule into cache.
		if res := m.Lookup(t.Context(), srv.Client(), chNoShift, []SourceSpec{spec}, now); res.Current == nil {
			t.Fatalf("failed to seed today DIYP: %+v", res.Attempts)
		}
		hits = 0
		if !m.HasFreshCacheForChannel([]SourceSpec{spec}, chShifted, time.Time{}, now, time.Hour) {
			t.Fatal("HasFreshCacheForChannel expected true for cached today DIYP under tvg-shift=+1")
		}
		res := m.Lookup(t.Context(), srv.Client(), chShifted, []SourceSpec{spec}, now)
		if res.Current == nil || res.Current.Title != "Today Live" || !res.UsedDIYP {
			t.Fatalf("Lookup = (current=%+v, usedDIYP=%v, attempts=%+v), want Today Live via DIYP",
				res.Current, res.UsedDIYP, res.Attempts)
		}
		if hits != 1 {
			t.Fatalf("expected only 1 probe (yesterday), got %d HTTP hits", hits)
		}
	})

	t.Run("overnight_backfill_stays_cache_only_after_xmltv_detection", func(t *testing.T) {
		base := time.Now().In(loc)
		now := time.Date(base.Year(), base.Month(), base.Day(), 1, 30, 0, 0, loc)
		todayDate := civilDayStart(now, loc)
		yesterdayStr := addCivilDays(todayDate, -1).Format("2006-01-02")

		xmlOther := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="other"><display-name>OtherCH</display-name></channel></tv>`
		var yesterdayHits int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("date") == yesterdayStr {
				yesterdayHits++
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlOther))
		}))
		t.Cleanup(srv.Close)

		spec := SourceSpec{URL: srv.URL + "/epg"}
		ch := model.Channel{model.KeyTvgName: "PrimaryAlias", model.KeyName: "SecondaryAlias"}
		m := NewManager("", time.Hour)
		m.mu.Lock()
		m.diyp[diypCacheKey(spec, "SecondaryAlias", todayDate)] = &diypEntry{
			specKey:   diypSpecKey(spec),
			date:      todayDate,
			fetchedAt: time.Now(),
			programs: []Programme{
				{
					Title: "Starts At One",
					Start: time.Date(todayDate.Year(), todayDate.Month(), todayDate.Day(), 1, 0, 0, 0, loc),
					Stop:  time.Date(todayDate.Year(), todayDate.Month(), todayDate.Day(), 2, 0, 0, 0, loc),
				},
			},
		}
		m.mu.Unlock()

		res := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now)
		if res.Current == nil || res.Current.Title != "Starts At One" || !res.UsedDIYP {
			t.Fatalf("Lookup = (current=%+v, usedDIYP=%v, attempts=%+v), want Starts At One via cached DIYP",
				res.Current, res.UsedDIYP, res.Attempts)
		}
		if yesterdayHits != 0 {
			t.Fatalf("overnight backfill issued %d network request(s) after XMLTV detection, want 0", yesterdayHits)
		}
	})

	t.Run("warm_xmltv_with_tomorrow_next_skips_diyp_probe", func(t *testing.T) {
		base := time.Now().In(loc)
		now := time.Date(base.Year(), base.Month(), base.Day(), 23, 0, 0, 0, loc)
		tomorrow := addCivilDays(civilDayStart(now, loc), 1)
		xmlBody := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="c1"><display-name>CCTV1</display-name></channel>` +
			`<programme start="` + tomorrow.Format("20060102") + `010000 +0800" stop="` + tomorrow.Format("20060102") + `020000 +0800" channel="c1"><title>Tomorrow Show</title></programme></tv>`

		var blockDIYP bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if blockDIYP && r.URL.Query().Get("ch") != "" {
				<-r.Context().Done()
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlBody))
		}))
		t.Cleanup(srv.Close)

		spec := SourceSpec{URL: srv.URL + "/epg"}
		ch := model.Channel{model.KeyName: "CCTV1", model.KeyTvgName: "CCTV1"}
		m := NewManager("", time.Hour)

		// Warm XMLTV cache.
		if res := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now); res.Next == nil || res.Next.Title != "Tomorrow Show" {
			t.Fatalf("warm seed failed: %+v", res)
		}
		blockDIYP = true
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		res := m.Lookup(ctx, srv.Client(), ch, []SourceSpec{spec}, now)
		if res.Next == nil || res.Next.Title != "Tomorrow Show" {
			t.Fatalf("warm XMLTV live lookup lost Next: %+v", res)
		}
	})

	t.Run("expired_diyp_on_primary_alias_yields_to_usable_xmltv", func(t *testing.T) {
		base := time.Now().In(loc)
		now := time.Date(base.Year(), base.Month(), base.Day(), 12, 0, 0, 0, loc)
		todayDate := civilDayStart(now, loc)
		todayStr := todayDate.Format("2006-01-02")

		diypExpired := `{"channel_name":"PrimaryAlias","date":"` + todayStr + `","epg_data":[{"start":"01:00","end":"02:00","title":"Old Show"}]}`
		xmlLive := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="sec"><display-name>SecondaryAlias</display-name></channel>` +
			`<programme start="` + todayDate.Format("20060102") + `110000 +0800" stop="` + todayDate.Format("20060102") + `130000 +0800" channel="sec"><title>Noon Live</title></programme></tv>`

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("ch") == "PrimaryAlias" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(diypExpired))
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlLive))
		}))
		t.Cleanup(srv.Close)

		spec := SourceSpec{URL: srv.URL + "/epg"}
		ch := model.Channel{model.KeyTvgName: "PrimaryAlias", model.KeyName: "SecondaryAlias"}
		m := NewManager("", time.Hour)

		res := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now)
		if res.Current == nil || res.Current.Title != "Noon Live" || res.UsedDIYP {
			t.Fatalf("Lookup = (current=%+v, usedDIYP=%v, attempts=%+v), want Noon Live via XMLTV",
				res.Current, res.UsedDIYP, res.Attempts)
		}
	})
}

// Codex Review #14 P3s:
//  1. HasFreshCacheForChannel live probe accepts a warm XMLTV guide whose only
//     upcoming programme starts tomorrow (matching live Lookup).
//  2. XMLTV first detected during overnight backfill is recorded and triggers
//     XMLTV fallback (with remaining DIYP checks staying cache-only).
//  3. The .xml lookup path preserves expired DIYP as a last resort when XMLTV
//     cannot serve the channel.
//  4. A shifted cache miss on the first date does not discard today's valid
//     expired DIYP schedule under another alias when XMLTV has no match.
func TestCodex14FreshTomorrowBackfillXMLTVAndExpiredLastResort(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)

	t.Run("live_freshness_accepts_warm_xmltv_with_tomorrow_next", func(t *testing.T) {
		now := time.Now().In(loc)
		tomorrow := addCivilDays(civilDayStart(now, loc), 1)
		xmlBody := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="c1"><display-name>CCTV1</display-name></channel>` +
			`<programme start="` + tomorrow.Format("20060102") + `010000 +0800" stop="` + tomorrow.Format("20060102") + `020000 +0800" channel="c1"><title>Tomorrow Show</title></programme></tv>`

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlBody))
		}))
		t.Cleanup(srv.Close)

		spec := SourceSpec{URL: srv.URL + "/epg"}
		ch := model.Channel{model.KeyName: "CCTV1", model.KeyTvgName: "CCTV1"}
		m := NewManager("", time.Hour)

		if res := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now); res.Next == nil {
			t.Fatalf("warm seed failed: %+v", res)
		}
		if !m.HasFreshCacheForChannel([]SourceSpec{spec}, ch, time.Time{}, now, time.Hour) {
			t.Fatal("live HasFreshCacheForChannel returned false for warm XMLTV with tomorrow's Next")
		}
		if m.HasFreshCacheForChannel([]SourceSpec{spec}, ch, now, now, time.Hour) {
			t.Fatal("explicit-date HasFreshCacheForChannel for today should stay false when only tomorrow has programmes")
		}
	})

	t.Run("xmltv_detected_during_overnight_backfill_triggers_fallback", func(t *testing.T) {
		base := time.Now().In(loc)
		now := time.Date(base.Year(), base.Month(), base.Day(), 12, 0, 0, 0, loc)
		todayDate := civilDayStart(now, loc)
		todayStr := todayDate.Format("2006-01-02")
		yesterdayStr := addCivilDays(todayDate, -1).Format("2006-01-02")

		// Today's DIYP starts at 01:00 (so overnight backfill triggers for yesterday)
		// and ends at 02:00 (expired at noon).
		diypExpired := `{"channel_name":"Primary","date":"` + todayStr + `","epg_data":[{"start":"01:00","end":"02:00","title":"Expired"}]}`
		xmlLive := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
			`<programme start="` + todayDate.Format("20060102") + `110000 +0800" stop="` + todayDate.Format("20060102") + `130000 +0800" channel="c1"><title>Live XMLTV</title></programme></tv>`

		var secondaryHits int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("ch") == "Secondary" {
				secondaryHits++
			}
			if r.URL.Query().Get("ch") == "Primary" && r.URL.Query().Get("date") == todayStr {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(diypExpired))
				return
			}
			if r.URL.Query().Get("date") == yesterdayStr || r.URL.Query().Get("ch") == "" {
				w.Header().Set("Content-Type", "application/xml")
				_, _ = w.Write([]byte(xmlLive))
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlLive))
		}))
		t.Cleanup(srv.Close)

		spec := SourceSpec{URL: srv.URL + "/epg"}
		ch := model.Channel{model.KeyTvgName: "Primary", model.KeyName: "Secondary"}
		m := NewManager("", time.Hour)

		res := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now)
		if res.Current == nil || res.Current.Title != "Live XMLTV" || res.UsedDIYP {
			t.Fatalf("Lookup = (current=%+v, usedDIYP=%v, attempts=%+v), want Live XMLTV",
				res.Current, res.UsedDIYP, res.Attempts)
		}
		if secondaryHits != 0 {
			t.Fatalf("secondary alias made %d network hits after backfill XMLTV detection, want 0", secondaryHits)
		}
	})

	t.Run("xml_endpoint_preserves_expired_diyp_as_last_resort", func(t *testing.T) {
		base := time.Now().In(loc)
		now := time.Date(base.Year(), base.Month(), base.Day(), 12, 0, 0, 0, loc)
		todayDate := civilDayStart(now, loc)
		todayStr := todayDate.Format("2006-01-02")

		diypPrimary := `{"channel_name":"Primary","date":"` + todayStr + `","epg_data":[{"start":"00:00","end":"02:00","title":"Expired Primary"}]}`
		xmlOther := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="other"><display-name>OtherCH</display-name></channel></tv>`

		var serveXMLOnBase bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("ch") == "Primary" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(diypPrimary))
				return
			}
			if r.URL.Query().Get("ch") == "" && !serveXMLOnBase {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(diypPrimary))
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlOther))
		}))
		t.Cleanup(srv.Close)

		spec := SourceSpec{URL: srv.URL + "/guide.xml"}
		ch := model.Channel{model.KeyTvgName: "Primary", model.KeyName: "Secondary"}
		m := NewManager("", time.Hour)

		// First lookup marks guide.xml as detected DIYP.
		_ = m.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyName: "Primary"}, []SourceSpec{spec}, now)
		serveXMLOnBase = true

		res := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now)
		if len(res.Programs) == 0 || !res.UsedDIYP || res.Programs[0].Title != "Expired Primary" {
			t.Fatalf("xml endpoint last-resort = (progs=%+v, usedDIYP=%v, attempts=%+v), want Expired Primary via DIYP",
				res.Programs, res.UsedDIYP, res.Attempts)
		}
	})

	t.Run("shifted_cache_miss_retains_today_expired_diyp_for_last_resort", func(t *testing.T) {
		base := time.Now().In(loc)
		now := time.Date(base.Year(), base.Month(), base.Day(), 3, 0, 0, 0, loc)
		todayDate := civilDayStart(now, loc)

		xmlOther := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="other"><display-name>OtherCH</display-name></channel></tv>`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlOther))
		}))
		t.Cleanup(srv.Close)

		spec := SourceSpec{URL: srv.URL + "/epg"}
		ch := model.Channel{
			model.KeyTvgName:  "Primary",
			model.KeyName:     "Secondary",
			model.KeyTvgShift: "+1",
		}
		m := NewManager("", time.Hour)
		m.mu.Lock()
		m.diyp[diypCacheKey(spec, "Secondary", todayDate)] = &diypEntry{
			specKey:   diypSpecKey(spec),
			date:      todayDate,
			fetchedAt: time.Now(),
			programs: []Programme{
				{
					Title: "Early Today Expired",
					Start: time.Date(todayDate.Year(), todayDate.Month(), todayDate.Day(), 0, 0, 0, 0, loc),
					Stop:  time.Date(todayDate.Year(), todayDate.Month(), todayDate.Day(), 1, 0, 0, 0, loc),
				},
			},
		}
		m.mu.Unlock()

		res := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now)
		if len(res.Programs) == 0 || !res.UsedDIYP || res.Programs[0].Title != "Early Today Expired" {
			t.Fatalf("shifted cache-miss last-resort = (progs=%+v, usedDIYP=%v, attempts=%+v), want Early Today Expired via DIYP",
				res.Programs, res.UsedDIYP, res.Attempts)
		}
	})
}

// Codex Review #15 P3s:
//  1. Same-channel XMLTV containing only yesterday's rows must not override
//     today's retained expired DIYP schedule (on both .xml and extensionless).
//  2. Cold and forced .xml lookups must return last-resort DIYP rows when the
//     base URL already proved XMLTV is unavailable and a secondary alias returns XMLTV.
//  3. Warm live XMLTV already in memory must beat expired DIYP on .xml endpoints.
func TestCodex15YesterdayXMLTVColdXMLFallbackAndWarmLiveMasking(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)

	t.Run("yesterday_xmltv_does_not_override_today_expired_diyp", func(t *testing.T) {
		base := time.Now().In(loc)
		now := time.Date(base.Year(), base.Month(), base.Day(), 12, 0, 0, 0, loc)
		todayDate := civilDayStart(now, loc)
		yesterdayDate := addCivilDays(todayDate, -1)
		todayStr := todayDate.Format("2006-01-02")

		diypPrimary := `{"channel_name":"Primary","date":"` + todayStr + `","epg_data":[{"start":"00:00","end":"02:00","title":"Today Expired DIYP"}]}`
		xmlYesterday := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
			`<programme start="` + yesterdayDate.Format("20060102") + `100000 +0800" stop="` + yesterdayDate.Format("20060102") + `110000 +0800" channel="c1"><title>Yesterday XMLTV</title></programme></tv>`

		for _, pathSuffix := range []string{"/epg", "/guide.xml"} {
			t.Run(pathSuffix, func(t *testing.T) {
				var serveXMLOnBase bool
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("ch") == "Primary" {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(diypPrimary))
						return
					}
					if pathSuffix == "/guide.xml" && r.URL.Query().Get("ch") == "" && !serveXMLOnBase {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(diypPrimary))
						return
					}
					w.Header().Set("Content-Type", "application/xml")
					_, _ = w.Write([]byte(xmlYesterday))
				}))
				t.Cleanup(srv.Close)

				spec := SourceSpec{URL: srv.URL + pathSuffix}
				ch := model.Channel{model.KeyTvgName: "Primary", model.KeyName: "Secondary"}
				m := NewManager("", time.Hour)
				if pathSuffix == "/guide.xml" {
					_ = m.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyName: "Primary"}, []SourceSpec{spec}, now)
					serveXMLOnBase = true
				}
				res := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now)
				if len(res.Programs) == 0 || !res.UsedDIYP || res.Programs[0].Title != "Today Expired DIYP" {
					t.Fatalf("%s = (progs=%+v, usedDIYP=%v, attempts=%+v), want Today Expired DIYP",
						pathSuffix, res.Programs, res.UsedDIYP, res.Attempts)
				}
			})
		}
	})

	t.Run("cold_and_forced_xml_preserve_last_resort_diyp", func(t *testing.T) {
		base := time.Now().In(loc)
		now := time.Date(base.Year(), base.Month(), base.Day(), 12, 0, 0, 0, loc)
		todayDate := civilDayStart(now, loc)
		todayStr := todayDate.Format("2006-01-02")

		diypPrimary := `{"channel_name":"Primary","date":"` + todayStr + `","epg_data":[{"start":"00:00","end":"02:00","title":"Expired Primary"}]}`
		xmlOther := `<?xml version="1.0" encoding="UTF-8"?><tv><channel id="other"><display-name>Other</display-name></channel></tv>`

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("ch") == "Secondary" {
				w.Header().Set("Content-Type", "application/xml")
				_, _ = w.Write([]byte(xmlOther))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(diypPrimary))
		}))
		t.Cleanup(srv.Close)

		ch := model.Channel{model.KeyTvgName: "Primary", model.KeyName: "Secondary"}
		for _, force := range []bool{false, true} {
			m := NewManager("", time.Hour)
			spec := SourceSpec{URL: srv.URL + "/guide.xml", ForceRefresh: force}
			res := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now)
			if len(res.Programs) == 0 || !res.UsedDIYP || res.Programs[0].Title != "Expired Primary" {
				t.Fatalf("force=%v = (progs=%+v, usedDIYP=%v, attempts=%+v), want Expired Primary via DIYP",
					force, res.Programs, res.UsedDIYP, res.Attempts)
			}
		}
	})

	t.Run("warm_live_xmltv_beats_expired_diyp_on_xml_endpoint", func(t *testing.T) {
		now := time.Now().In(loc)
		todayDate := civilDayStart(now, loc)
		todayStr := todayDate.Format("2006-01-02")
		liveStart := now.Add(-30 * time.Minute).Format("20060102150405 -0700")
		liveStop := now.Add(30 * time.Minute).Format("20060102150405 -0700")
		expStart := now.Add(-3 * time.Hour).Format("15:04")
		expStop := now.Add(-2 * time.Hour).Format("15:04")
		if now.Hour() < 3 {
			// Ensure expired DIYP stays on todayDate when run near midnight.
			now = time.Date(todayDate.Year(), todayDate.Month(), todayDate.Day(), 12, 0, 0, 0, loc)
			liveStart = now.Add(-30 * time.Minute).Format("20060102150405 -0700")
			liveStop = now.Add(30 * time.Minute).Format("20060102150405 -0700")
			expStart = "00:00"
			expStop = "01:00"
		}

		diypExpired := `{"channel_name":"CCTV1","date":"` + todayStr + `","epg_data":[{"start":"` + expStart + `","end":"` + expStop + `","title":"Expired DIYP"}]}`
		xmlLive := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="c1"><display-name>CCTV1</display-name></channel>` +
			`<programme start="` + liveStart + `" stop="` + liveStop + `" channel="c1"><title>Warm Live XMLTV</title></programme></tv>`

		var serveXMLOnBase bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("ch") == "" && serveXMLOnBase {
				w.Header().Set("Content-Type", "application/xml")
				_, _ = w.Write([]byte(xmlLive))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(diypExpired))
		}))
		t.Cleanup(srv.Close)

		spec := SourceSpec{URL: srv.URL + "/guide.xml"}
		ch := model.Channel{model.KeyName: "CCTV1", model.KeyTvgName: "CCTV1"}
		m := NewManager("", time.Hour)

		// 1. Seed expired DIYP and mark /guide.xml as detected DIYP.
		_ = m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now)
		// 2. Force-refresh base URL to load live XMLTV into memory.
		serveXMLOnBase = true
		forceSpec := spec
		forceSpec.ForceRefresh = true
		if res := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{forceSpec}, now); res.Current == nil || res.Current.Title != "Warm Live XMLTV" {
			t.Fatalf("force-refresh XMLTV seed failed: %+v", res)
		}
		// 3. Normal lookup must return the warm live XMLTV, not expired DIYP.
		res := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now)
		if res.Current == nil || res.Current.Title != "Warm Live XMLTV" || res.UsedDIYP {
			t.Fatalf("normal lookup = (current=%+v, usedDIYP=%v, attempts=%+v), want Warm Live XMLTV",
				res.Current, res.UsedDIYP, res.Attempts)
		}
	})
}

// Codex Review #16 P3s:
//  1. A slow/hanging DIYP alias must not starve a usable warm XMLTV guide
//     already in memory on a .xml endpoint (while preserving precedence for a
//     usable cached DIYP schedule).
//  2. Freshly fetched DIYP rows restored after rejecting a warm yesterday-only
//     XMLTV guide must not inherit FromCache=true from the rejected XMLTV guide.
func TestCodex16SlowDIYPAliasAndFreshDIYPDiagnostics(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)

	t.Run("slow_diyp_alias_does_not_block_warm_live_xmltv_on_xml_endpoint", func(t *testing.T) {
		now := time.Now().In(loc)
		todayDate := civilDayStart(now, loc)
		todayStr := todayDate.Format("2006-01-02")
		liveStart := now.Add(-30 * time.Minute).Format("20060102150405 -0700")
		liveStop := now.Add(30 * time.Minute).Format("20060102150405 -0700")
		expStart := now.Add(-3 * time.Hour).Format("15:04")
		expStop := now.Add(-2 * time.Hour).Format("15:04")
		if now.Hour() < 3 {
			now = time.Date(todayDate.Year(), todayDate.Month(), todayDate.Day(), 12, 0, 0, 0, loc)
			liveStart = now.Add(-30 * time.Minute).Format("20060102150405 -0700")
			liveStop = now.Add(30 * time.Minute).Format("20060102150405 -0700")
			expStart = "00:00"
			expStop = "01:00"
		}

		diypExpired := `{"channel_name":"Primary","date":"` + todayStr + `","epg_data":[{"start":"` + expStart + `","end":"` + expStop + `","title":"Expired DIYP"}]}`
		xmlLive := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
			`<programme start="` + liveStart + `" stop="` + liveStop + `" channel="c1"><title>Warm Live XMLTV</title></programme></tv>`

		var serveXMLOnBase, hangSecondary bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hangSecondary && r.URL.Query().Get("ch") == "Secondary" {
				<-r.Context().Done()
				return
			}
			if r.URL.Query().Get("ch") == "" && serveXMLOnBase {
				w.Header().Set("Content-Type", "application/xml")
				_, _ = w.Write([]byte(xmlLive))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(diypExpired))
		}))
		t.Cleanup(srv.Close)

		spec := SourceSpec{URL: srv.URL + "/guide.xml"}
		ch := model.Channel{model.KeyTvgName: "Primary", model.KeyName: "Secondary"}
		m := NewManager("", time.Hour)

		_ = m.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyName: "Primary"}, []SourceSpec{spec}, now)
		serveXMLOnBase = true
		forceSpec := spec
		forceSpec.ForceRefresh = true
		if res := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{forceSpec}, now); res.Current == nil {
			t.Fatalf("force-refresh seed failed: %+v", res)
		}
		hangSecondary = true
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		res := m.Lookup(ctx, srv.Client(), ch, []SourceSpec{spec}, now)
		if res.Current == nil || res.Current.Title != "Warm Live XMLTV" || res.UsedDIYP {
			t.Fatalf("lookup with hanging DIYP alias = (current=%+v, usedDIYP=%v, attempts=%+v), want Warm Live XMLTV",
				res.Current, res.UsedDIYP, res.Attempts)
		}
	})

	t.Run("freshly_fetched_diyp_not_labeled_from_cache_when_warm_yesterday_xmltv_rejected", func(t *testing.T) {
		base := time.Now().In(loc)
		now := time.Date(base.Year(), base.Month(), base.Day(), 12, 0, 0, 0, loc)
		todayDate := civilDayStart(now, loc)
		yesterdayDate := addCivilDays(todayDate, -1)
		todayStr := todayDate.Format("2006-01-02")

		diypPrimary := `{"channel_name":"Primary","date":"` + todayStr + `","epg_data":[{"start":"00:00","end":"02:00","title":"Fresh Expired DIYP"}]}`
		xmlYesterday := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
			`<programme start="` + yesterdayDate.Format("20060102") + `100000 +0800" stop="` + yesterdayDate.Format("20060102") + `110000 +0800" channel="c1"><title>Yesterday XMLTV</title></programme></tv>`

		diypOther := `{"channel_name":"OtherDIYP","date":"` + todayStr + `","epg_data":[{"start":"00:00","end":"02:00","title":"Other"}]}`
		var serveXMLOnBase bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("ch") == "OtherDIYP" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(diypOther))
				return
			}
			if r.URL.Query().Get("ch") == "Primary" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(diypPrimary))
				return
			}
			if r.URL.Query().Get("ch") == "" && !serveXMLOnBase {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(diypOther))
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlYesterday))
		}))
		t.Cleanup(srv.Close)

		spec := SourceSpec{URL: srv.URL + "/guide.xml"}
		ch := model.Channel{model.KeyTvgName: "Primary", model.KeyName: "Secondary"}
		m := NewManager("", time.Hour)

		// 1. Mark /guide.xml as detected DIYP, then warm yesterday-only XMLTV in memory.
		_ = m.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyName: "OtherDIYP"}, []SourceSpec{spec}, now)
		serveXMLOnBase = true
		forceSpec := spec
		forceSpec.ForceRefresh = true
		_ = m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{forceSpec}, now)

		// 2. Normal lookup fetches Primary's DIYP freshly over HTTP, gets XMLTV on Secondary,
		//    rejects warm yesterday-only XMLTV, and returns fresh DIYP with FromCache=false.
		res := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now)
		if len(res.Programs) == 0 || !res.UsedDIYP || res.Programs[0].Title != "Fresh Expired DIYP" {
			t.Fatalf("lookup = (progs=%+v, usedDIYP=%v, attempts=%+v), want Fresh Expired DIYP",
				res.Programs, res.UsedDIYP, res.Attempts)
		}
		if len(res.Attempts) != 1 || res.Attempts[0].FromCache {
			t.Fatalf("freshly fetched DIYP attempt = %+v, want FromCache=false", res.Attempts)
		}
	})
}

// Codex Review #17 P3s:
//  1. A hanging previous-day backfill request for a cached DIYP alias must not
//     block returning that usable cached DIYP schedule on a .xml endpoint.
//  2. Cached DIYP rows must report FromCache=true on both .xml and extensionless
//     endpoints, including when restored after rejecting stale XMLTV.
//  3. A warm XMLTV guide with only finished programmes for today must not
//     suppress a live DIYP schedule on either .xml or extensionless endpoints
//     (while remaining available for explicit-date lookup and fallback).
func TestCodex17CachedDIYPPrecedenceFromCacheAndFinishedXMLTV(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)

	t.Run("hanging_backfill_does_not_block_usable_cached_diyp_on_xml_endpoint", func(t *testing.T) {
		base := time.Now().In(loc)
		now := time.Date(base.Year(), base.Month(), base.Day(), 12, 0, 0, 0, loc)
		todayDate := civilDayStart(now, loc)
		todayStr := todayDate.Format("2006-01-02")
		yesterdayStr := addCivilDays(todayDate, -1).Format("2006-01-02")

		diypPrimary := `{"channel_name":"Primary","date":"` + todayStr + `","epg_data":[{"start":"00:00","end":"02:00","title":"Expired Primary"}]}`
		diypSecondary := `{"channel_name":"Secondary","date":"` + todayStr + `","epg_data":[{"start":"10:00","end":"15:00","title":"Live Secondary DIYP"}]}`
		xmlLive := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
			`<programme start="` + todayDate.Format("20060102") + `110000 +0800" stop="` + todayDate.Format("20060102") + `130000 +0800" channel="c1"><title>Warm Live XMLTV</title></programme></tv>`

		var serveXMLOnBase, hangSecondaryYesterday bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			qCh := r.URL.Query().Get("ch")
			qDate := r.URL.Query().Get("date")
			if hangSecondaryYesterday && qCh == "Secondary" && qDate == yesterdayStr {
				<-r.Context().Done()
				return
			}
			if qCh == "" && serveXMLOnBase {
				w.Header().Set("Content-Type", "application/xml")
				_, _ = w.Write([]byte(xmlLive))
				return
			}
			if qCh == "Secondary" {
				w.Header().Set("Content-Type", "application/json")
				if qDate == yesterdayStr {
					_, _ = w.Write([]byte(`{"channel_name":"Secondary","date":"` + yesterdayStr + `","epg_data":[]}`))
					return
				}
				_, _ = w.Write([]byte(diypSecondary))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(diypPrimary))
		}))
		t.Cleanup(srv.Close)

		spec := SourceSpec{URL: srv.URL + "/guide.xml"}
		ch := model.Channel{model.KeyTvgName: "Primary", model.KeyName: "Secondary"}
		m := NewManager("", time.Hour)

		// Seed Primary (expired) and Secondary (live 10:00-15:00) into DIYP cache
		// (only today for Secondary, leaving yesterday uncached), and warm live XMLTV.
		_ = m.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyName: "Primary"}, []SourceSpec{spec}, now)
		m.storeDIYPSchedule(diypCacheKey(spec, "Secondary", todayDate), spec, todayDate, []Programme{
			{
				Start: time.Date(todayDate.Year(), todayDate.Month(), todayDate.Day(), 10, 0, 0, 0, loc),
				Stop:  time.Date(todayDate.Year(), todayDate.Month(), todayDate.Day(), 15, 0, 0, 0, loc),
				Title: "Live Secondary DIYP",
			},
		}, diypLookupVersion{})
		serveXMLOnBase = true
		forceSpec := spec
		forceSpec.ForceRefresh = true
		if res := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{forceSpec}, now); res.Current == nil {
			t.Fatalf("force-refresh XMLTV seed failed: %+v", res)
		}

		hangSecondaryYesterday = true
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		res := m.Lookup(ctx, srv.Client(), ch, []SourceSpec{spec}, now)
		if res.Current == nil || res.Current.Title != "Live Secondary DIYP" || !res.UsedDIYP {
			t.Fatalf("lookup with hanging backfill = (current=%+v, usedDIYP=%v, attempts=%+v), want Live Secondary DIYP",
				res.Current, res.UsedDIYP, res.Attempts)
		}
		if len(res.Attempts) != 1 || !res.Attempts[0].FromCache {
			t.Fatalf("cached DIYP attempt = %+v, want FromCache=true", res.Attempts)
		}
	})

	for _, ep := range []struct {
		name string
		path string
	}{
		{"xml_endpoint", "/guide.xml"},
		{"extensionless_endpoint", "/guide"},
	} {
		t.Run("cached_diyp_reports_from_cache_true_"+ep.name, func(t *testing.T) {
			base := time.Now().In(loc)
			now := time.Date(base.Year(), base.Month(), base.Day(), 12, 0, 0, 0, loc)
			todayDate := civilDayStart(now, loc)
			yesterdayDate := addCivilDays(todayDate, -1)
			todayStr := todayDate.Format("2006-01-02")

			diypPrimary := `{"channel_name":"Primary","date":"` + todayStr + `","epg_data":[{"start":"00:00","end":"02:00","title":"Cached Primary DIYP"}]}`
			diypOther := `{"channel_name":"OtherDIYP","date":"` + todayStr + `","epg_data":[{"start":"00:00","end":"02:00","title":"Other"}]}`
			xmlYesterday := `<?xml version="1.0" encoding="UTF-8"?>` +
				`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
				`<programme start="` + yesterdayDate.Format("20060102") + `100000 +0800" stop="` + yesterdayDate.Format("20060102") + `110000 +0800" channel="c1"><title>Yesterday XMLTV</title></programme></tv>`

			var serveXMLOnBase, warmXMLOnly bool
			var primaryHits int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				qCh := r.URL.Query().Get("ch")
				if warmXMLOnly {
					w.Header().Set("Content-Type", "application/xml")
					_, _ = w.Write([]byte(xmlYesterday))
					return
				}
				if qCh == "OtherDIYP" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(diypOther))
					return
				}
				if qCh == "Primary" {
					primaryHits++
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(diypPrimary))
					return
				}
				if qCh == "" && !serveXMLOnBase {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(diypOther))
					return
				}
				w.Header().Set("Content-Type", "application/xml")
				_, _ = w.Write([]byte(xmlYesterday))
			}))
			t.Cleanup(srv.Close)

			spec := SourceSpec{URL: srv.URL + ep.path}
			ch := model.Channel{model.KeyTvgName: "Primary", model.KeyName: "Secondary"}
			m := NewManager("", time.Hour)

			// Seed DIYP detection (for .xml) and warm yesterday-only XMLTV without caching Primary DIYP.
			_ = m.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyName: "OtherDIYP"}, []SourceSpec{spec}, now)
			serveXMLOnBase = true
			warmXMLOnly = true
			forceSpec := spec
			forceSpec.ForceRefresh = true
			_ = m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{forceSpec}, now)
			warmXMLOnly = false

			// First lookup fetches Primary over HTTP -> FromCache=false.
			first := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now)
			if len(first.Programs) == 0 || !first.UsedDIYP || first.Programs[0].Title != "Cached Primary DIYP" {
				t.Fatalf("first lookup = %+v, want Cached Primary DIYP", first)
			}
			if len(first.Attempts) != 1 || first.Attempts[0].FromCache {
				t.Fatalf("first attempt = %+v, want FromCache=false", first.Attempts)
			}
			if primaryHits != 1 {
				t.Fatalf("primaryHits after first lookup = %d, want 1", primaryHits)
			}

			// Second lookup reuses Primary's cached DIYP schedule -> FromCache=true.
			second := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now)
			if len(second.Programs) == 0 || !second.UsedDIYP || second.Programs[0].Title != "Cached Primary DIYP" {
				t.Fatalf("second lookup = %+v, want Cached Primary DIYP", second)
			}
			if len(second.Attempts) != 1 || !second.Attempts[0].FromCache {
				t.Fatalf("second attempt = %+v, want FromCache=true", second.Attempts)
			}
			if primaryHits != 1 {
				t.Fatalf("primaryHits after second lookup = %d, want 1 (reused cache)", primaryHits)
			}
		})

		t.Run("finished_warm_xmltv_does_not_suppress_live_diyp_"+ep.name, func(t *testing.T) {
			base := time.Now().In(loc)
			now := time.Date(base.Year(), base.Month(), base.Day(), 12, 0, 0, 0, loc)
			todayDate := civilDayStart(now, loc)
			todayStr := todayDate.Format("2006-01-02")

			diypLive := `{"channel_name":"CCTV1","date":"` + todayStr + `","epg_data":[{"start":"00:00","end":"23:59","title":"Live DIYP All Day"}]}`
			diypOther := `{"channel_name":"OtherDIYP","date":"` + todayStr + `","epg_data":[{"start":"00:00","end":"02:00","title":"Other"}]}`
			xmlFinished := `<?xml version="1.0" encoding="UTF-8"?>` +
				`<tv><channel id="c1"><display-name>CCTV1</display-name></channel>` +
				`<programme start="` + todayDate.Format("20060102") + `000000 +0800" stop="` + todayDate.Format("20060102") + `020000 +0800" channel="c1"><title>Finished XMLTV</title></programme></tv>`

			var serveXMLOnBase, warmXMLOnly bool
			var cctvHits int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				qCh := r.URL.Query().Get("ch")
				if warmXMLOnly {
					w.Header().Set("Content-Type", "application/xml")
					_, _ = w.Write([]byte(xmlFinished))
					return
				}
				if qCh == "OtherDIYP" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(diypOther))
					return
				}
				if qCh == "CCTV1" {
					cctvHits++
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(diypLive))
					return
				}
				if qCh == "" && !serveXMLOnBase {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(diypOther))
					return
				}
				w.Header().Set("Content-Type", "application/xml")
				_, _ = w.Write([]byte(xmlFinished))
			}))
			t.Cleanup(srv.Close)

			spec := SourceSpec{URL: srv.URL + ep.path}
			ch := model.Channel{model.KeyName: "CCTV1", model.KeyTvgName: "CCTV1"}
			m := NewManager("", time.Hour)

			// Seed DIYP detection (for .xml) and warm finished-only XMLTV for CCTV1 without caching CCTV1 DIYP.
			_ = m.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyName: "OtherDIYP"}, []SourceSpec{spec}, now)
			serveXMLOnBase = true
			warmXMLOnly = true
			forceSpec := spec
			forceSpec.ForceRefresh = true
			if seeded := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{forceSpec}, now); len(seeded.Programs) == 0 {
				t.Fatalf("failed to warm finished XMLTV: %+v", seeded)
			}
			warmXMLOnly = false

			// Explicit-date lookup for today still finds the warm finished XMLTV without hitting DIYP.
			explicitRes := m.LookupForDate(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now, todayDate)
			if len(explicitRes.Programs) == 0 || explicitRes.Programs[0].Title != "Finished XMLTV" || explicitRes.UsedDIYP {
				t.Fatalf("explicit-date lookup = %+v, want warm Finished XMLTV", explicitRes)
			}
			if cctvHits != 0 {
				t.Fatalf("explicit-date lookup hit DIYP %d times, want 0", cctvHits)
			}

			// Live lookup must NOT be suppressed by finished-only XMLTV; it probes DIYP and returns Live DIYP.
			liveRes := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now)
			if liveRes.Current == nil || liveRes.Current.Title != "Live DIYP All Day" || !liveRes.UsedDIYP {
				t.Fatalf("live lookup = (current=%+v, usedDIYP=%v, attempts=%+v), want Live DIYP All Day",
					liveRes.Current, liveRes.UsedDIYP, liveRes.Attempts)
			}
			if cctvHits == 0 {
				t.Fatal("live lookup did not query DIYP when warm XMLTV only had finished programmes")
			}
		})
	}
}

// Codex Review #18 P2 & P3:
//  1. A shifted .xml catch-up lookup (tvg-shift=+2) with only yesterday cached
//     must NOT take the cache shortcut and omit today's programmes; it must
//     fetch the missing provider date and return both shifted rows.
//  2. A hanging previous-day backfill request must not block a fully cached live
//     DIYP alias on extensionless endpoints either.
func TestCodex18ShiftedCatchupCompletenessAndExtensionlessCachedDIYP(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)

	t.Run("shifted_xml_catchup_fetches_uncached_provider_date", func(t *testing.T) {
		base := time.Now().In(loc)
		now := time.Date(base.Year(), base.Month(), base.Day(), 12, 0, 0, 0, loc)
		todayDate := civilDayStart(now, loc)
		yesterdayDate := addCivilDays(todayDate, -1)
		todayStr := todayDate.Format("2006-01-02")
		yesterdayStr := yesterdayDate.Format("2006-01-02")

		diypYesterday := `{"channel_name":"CCTV1","date":"` + yesterdayStr + `","epg_data":[{"start":"23:00","end":"23:45","title":"Late Yesterday"}]}`
		diypToday := `{"channel_name":"CCTV1","date":"` + todayStr + `","epg_data":[{"start":"10:00","end":"11:30","title":"Midday Today"}]}`
		diypOther := `{"channel_name":"OtherDIYP","date":"` + todayStr + `","epg_data":[{"start":"00:00","end":"02:00","title":"Other"}]}`

		var todayHits int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			qCh := r.URL.Query().Get("ch")
			qDate := r.URL.Query().Get("date")
			if qCh == "OtherDIYP" || qCh == "" {
				_, _ = w.Write([]byte(diypOther))
				return
			}
			if qDate == yesterdayStr {
				_, _ = w.Write([]byte(diypYesterday))
				return
			}
			todayHits++
			_, _ = w.Write([]byte(diypToday))
		}))
		t.Cleanup(srv.Close)

		spec := SourceSpec{URL: srv.URL + "/guide.xml"}
		ch := model.Channel{model.KeyName: "CCTV1", model.KeyTvgName: "CCTV1", model.KeyTvgShift: "+2"}
		m := NewManager("", time.Hour)

		// Mark /guide.xml as detected DIYP and cache ONLY yesterday's 23:00-23:45 row.
		_ = m.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyName: "OtherDIYP"}, []SourceSpec{spec}, now)
		m.storeDIYPSchedule(diypCacheKey(spec, "CCTV1", yesterdayDate), spec, yesterdayDate, []Programme{
			{
				Start: time.Date(yesterdayDate.Year(), yesterdayDate.Month(), yesterdayDate.Day(), 23, 0, 0, 0, loc),
				Stop:  time.Date(yesterdayDate.Year(), yesterdayDate.Month(), yesterdayDate.Day(), 23, 45, 0, 0, loc),
				Title: "Late Yesterday",
			},
		}, diypLookupVersion{})

		// Explicit LookupForDate(today) with tvg-shift=+2 spans [yesterday, today];
		// because today is uncached, lookup must fetch today and return BOTH rows.
		res := m.LookupForDate(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now, todayDate)
		if todayHits == 0 {
			t.Fatal("shifted catch-up lookup skipped fetching uncached today provider date")
		}
		if len(res.Programs) != 2 || res.Programs[0].Title != "Late Yesterday" || res.Programs[1].Title != "Midday Today" {
			t.Fatalf("shifted catch-up programs = %+v, want [Late Yesterday, Midday Today]", res.Programs)
		}
	})

	t.Run("hanging_backfill_does_not_block_cached_live_diyp_on_extensionless_endpoint", func(t *testing.T) {
		base := time.Now().In(loc)
		now := time.Date(base.Year(), base.Month(), base.Day(), 12, 0, 0, 0, loc)
		todayDate := civilDayStart(now, loc)
		todayStr := todayDate.Format("2006-01-02")
		yesterdayStr := addCivilDays(todayDate, -1).Format("2006-01-02")

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("ch") == "Secondary" && r.URL.Query().Get("date") == yesterdayStr {
				<-r.Context().Done()
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"channel_name":"Primary","date":"` + todayStr + `","epg_data":[{"start":"00:00","end":"02:00","title":"Expired Primary"}]}`))
		}))
		t.Cleanup(srv.Close)

		spec := SourceSpec{URL: srv.URL + "/guide"}
		ch := model.Channel{model.KeyTvgName: "Primary", model.KeyName: "Secondary"}
		m := NewManager("", time.Hour)

		m.storeDIYPSchedule(diypCacheKey(spec, "Primary", todayDate), spec, todayDate, []Programme{
			{
				Start: time.Date(todayDate.Year(), todayDate.Month(), todayDate.Day(), 0, 0, 0, 0, loc),
				Stop:  time.Date(todayDate.Year(), todayDate.Month(), todayDate.Day(), 2, 0, 0, 0, loc),
				Title: "Expired Primary",
			},
		}, diypLookupVersion{})
		m.storeDIYPSchedule(diypCacheKey(spec, "Secondary", todayDate), spec, todayDate, []Programme{
			{
				Start: time.Date(todayDate.Year(), todayDate.Month(), todayDate.Day(), 10, 0, 0, 0, loc),
				Stop:  time.Date(todayDate.Year(), todayDate.Month(), todayDate.Day(), 15, 0, 0, 0, loc),
				Title: "Live Secondary DIYP",
			},
		}, diypLookupVersion{})

		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		res := m.Lookup(ctx, srv.Client(), ch, []SourceSpec{spec}, now)
		if res.Current == nil || res.Current.Title != "Live Secondary DIYP" || !res.UsedDIYP {
			t.Fatalf("extensionless lookup with hanging backfill = (current=%+v, usedDIYP=%v, attempts=%+v), want Live Secondary DIYP",
				res.Current, res.UsedDIYP, res.Attempts)
		}
		if len(res.Attempts) != 1 || !res.Attempts[0].FromCache {
			t.Fatalf("extensionless cached DIYP attempt = %+v, want FromCache=true", res.Attempts)
		}
	})
}

// Codex Review #19 P2s:
//  1. A warm shifted explicit-date catch-up lookup must NOT skip fetching an
//     uncached preceding provider date needed for overnight backfill.
//  2. An XMLTV response returned by optional overnight backfill must NOT
//     suppress fetching the remaining required provider dates for the same candidate.
func TestCodex19ShiftedCatchupOvernightAndBackfillOrder(t *testing.T) {
	for _, ep := range []struct {
		name string
		path string
	}{
		{"xml_endpoint", "/guide.xml"},
		{"extensionless_endpoint", "/guide"},
	} {
		t.Run("warm_shifted_catchup_fetches_missing_overnight_date_"+ep.name, func(t *testing.T) {
			jan2 := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
			jan3 := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
			jan4 := time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC)
			now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)

			var jan2Hits int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Query().Get("ch") == "OtherDIYP" || r.URL.Query().Get("ch") == "" {
					_, _ = w.Write([]byte(`{"channel_name":"OtherDIYP","date":"2026-01-03","epg_data":[{"start":"00:00","end":"02:00","title":"Other"}]}`))
					return
				}
				if r.URL.Query().Get("date") == "2026-01-02" {
					jan2Hits++
					_, _ = w.Write([]byte(`{"channel_name":"CCTV1","date":"2026-01-02","epg_data":[{"start":"23:30","end":"03:00","title":"Overnight Jan2"}]}`))
					return
				}
				_, _ = w.Write([]byte(`{"channel_name":"CCTV1","date":"` + r.URL.Query().Get("date") + `","epg_data":[{"start":"03:00","end":"05:00","title":"Daytime"}]}`))
			}))
			t.Cleanup(srv.Close)

			spec := SourceSpec{URL: srv.URL + ep.path}
			ch := model.Channel{model.KeyName: "CCTV1", model.KeyTvgName: "CCTV1", model.KeyTvgShift: "-2"}
			m := NewManager("", time.Hour)

			// Seed DIYP detection (for .xml) and cache Jan 3 + Jan 4 starting at 03:00 (after 02:00 boundary), leaving Jan 2 uncached.
			_ = m.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyName: "OtherDIYP"}, []SourceSpec{spec}, now)
			m.storeDIYPSchedule(diypCacheKey(spec, "CCTV1", jan3), spec, jan3, []Programme{
				{Start: jan3.Add(3 * time.Hour), Stop: jan3.Add(5 * time.Hour), Title: "Daytime Jan3"},
			}, diypLookupVersion{})
			m.storeDIYPSchedule(diypCacheKey(spec, "CCTV1", jan4), spec, jan4, []Programme{
				{Start: jan4.Add(3 * time.Hour), Stop: jan4.Add(5 * time.Hour), Title: "Daytime Jan4"},
			}, diypLookupVersion{})
			_ = jan2

			res := m.LookupForDate(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now, jan3)
			if jan2Hits == 0 {
				t.Fatal("shifted catch-up lookup skipped fetching uncached overnight date Jan 2")
			}
			if len(res.Programs) != 2 || res.Programs[0].Title != "Overnight Jan2" || res.Programs[1].Title != "Daytime Jan3" {
				t.Fatalf("programs = %+v, want [Overnight Jan2, Daytime Jan3]", res.Programs)
			}
		})

		t.Run("xmltv_from_overnight_backfill_does_not_suppress_required_date_"+ep.name, func(t *testing.T) {
			jan2 := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
			jan3 := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
			now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)

			var jan3Hits int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				qCh := r.URL.Query().Get("ch")
				qDate := r.URL.Query().Get("date")
				if qCh == "OtherDIYP" || qCh == "" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"channel_name":"OtherDIYP","date":"2026-01-03","epg_data":[{"start":"00:00","end":"02:00","title":"Other"}]}`))
					return
				}
				if qDate == "2026-01-01" {
					w.Header().Set("Content-Type", "application/xml")
					_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><tv></tv>`))
					return
				}
				if qDate == "2026-01-03" {
					jan3Hits++
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"channel_name":"CCTV1","date":"2026-01-03","epg_data":[{"start":"10:00","end":"11:30","title":"Midday Jan3"}]}`))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"channel_name":"CCTV1","date":"2026-01-02","epg_data":[{"start":"23:00","end":"23:45","title":"Late Jan2"}]}`))
			}))
			t.Cleanup(srv.Close)

			spec := SourceSpec{URL: srv.URL + ep.path}
			ch := model.Channel{model.KeyName: "CCTV1", model.KeyTvgName: "CCTV1", model.KeyTvgShift: "+2"}
			m := NewManager("", time.Hour)

			// Seed DIYP detection (for .xml) and cache Jan 2's 23:00-23:45 row.
			_ = m.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyName: "OtherDIYP"}, []SourceSpec{spec}, now)
			m.storeDIYPSchedule(diypCacheKey(spec, "CCTV1", jan2), spec, jan2, []Programme{
				{Start: jan2.Add(23 * time.Hour), Stop: jan2.Add(23*time.Hour + 45*time.Minute), Title: "Late Jan2"},
			}, diypLookupVersion{})

			res := m.LookupForDate(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now, jan3)
			if jan3Hits == 0 {
				t.Fatal("XMLTV response from Jan 1 overnight backfill suppressed fetching required date Jan 3")
			}
			if len(res.Programs) != 2 || res.Programs[0].Title != "Late Jan2" || res.Programs[1].Title != "Midday Jan3" {
				t.Fatalf("programs = %+v, want [Late Jan2, Midday Jan3]", res.Programs)
			}
			if len(res.Attempts) != 1 || res.Attempts[0].FromCache {
				t.Fatalf("attempt = %+v, want FromCache=false since Jan 3 was fetched over HTTP", res.Attempts)
			}
		})
	}
}

// Codex Review #20 P2:
// An optional overnight backfill returning XMLTV must NOT block later DIYP
// aliases from fetching their required dates when XMLTV fallback yields no
// usable guide.
func TestCodex20OptionalOvernightXMLTVAllowsLaterDIYPAlias(t *testing.T) {
	for _, ep := range []struct {
		name string
		path string
	}{
		{"xml_endpoint", "/guide.xml"},
		{"extensionless_endpoint", "/guide"},
	} {
		t.Run(ep.name, func(t *testing.T) {
			jan3 := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
			now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)

			var secondaryHits int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				qCh := r.URL.Query().Get("ch")
				qDate := r.URL.Query().Get("date")
				if qCh == "" || qCh == "OtherDIYP" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"channel_name":"OtherDIYP","date":"2026-01-03","epg_data":[{"start":"00:00","end":"02:00","title":"Other"}]}`))
					return
				}
				if qCh == "Primary" {
					switch qDate {
					case "2026-01-03":
						http.NotFound(w, r)
					case "2026-01-04":
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"channel_name":"Primary","date":"2026-01-04","epg_data":[{"start":"03:00","end":"04:00","title":"Outside Window"}]}`))
					case "2026-01-02":
						w.Header().Set("Content-Type", "application/xml")
						_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><tv></tv>`))
					default:
						http.NotFound(w, r)
					}
					return
				}
				if qCh == "Secondary" {
					secondaryHits++
					w.Header().Set("Content-Type", "application/json")
					switch qDate {
					case "2026-01-03":
						_, _ = w.Write([]byte(`{"channel_name":"Secondary","date":"2026-01-03","epg_data":[{"start":"01:00","end":"03:00","title":"Secondary Jan3"}]}`))
					case "2026-01-04":
						_, _ = w.Write([]byte(`{"channel_name":"Secondary","date":"2026-01-04","epg_data":[{"start":"00:30","end":"01:30","title":"Secondary Jan4"}]}`))
					default:
						http.NotFound(w, r)
					}
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(srv.Close)

			spec := SourceSpec{URL: srv.URL + ep.path}
			ch := model.Channel{
				model.KeyTvgName:  "Primary",
				model.KeyName:     "Secondary",
				model.KeyTvgShift: "-2",
			}
			m := NewManager("", time.Hour)
			_ = m.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyName: "OtherDIYP"}, []SourceSpec{spec}, now)

			res := m.LookupForDate(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now, jan3)
			if secondaryHits == 0 {
				t.Fatal("optional overnight XMLTV on Primary suppressed required-date fetches on Secondary")
			}
			if !res.UsedDIYP || len(res.Programs) != 2 || res.Programs[0].Title != "Secondary Jan3" || res.Programs[1].Title != "Secondary Jan4" {
				t.Fatalf("programs = %+v (usedDIYP=%v, attempts=%+v), want [Secondary Jan3, Secondary Jan4]",
					res.Programs, res.UsedDIYP, res.Attempts)
			}
		})
	}
}

// Codex Review #21 P3:
// When lookupDIYP already loaded the base XMLTV guide during an optional
// overnight backfill check, the final fallback must reuse that result (including
// its error and original FromCache flag) instead of issuing a second GET.
func TestCodex21FinalFallbackReusesOptionalXMLTVProbe(t *testing.T) {
	for _, ep := range []struct {
		name string
		path string
	}{
		{"xml_endpoint", "/guide.xml"},
		{"extensionless_endpoint", "/guide"},
	} {
		t.Run("reuses_503_error_without_second_get_"+ep.name, func(t *testing.T) {
			now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
			var baseHits atomic.Int32
			var seeded atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				qCh := r.URL.Query().Get("ch")
				qDate := r.URL.Query().Get("date")
				if qCh == "OtherDIYP" || (!seeded.Load() && qCh == "") {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"channel_name":"OtherDIYP","date":"2026-01-03","epg_data":[{"start":"00:00","end":"02:00","title":"Other"}]}`))
					return
				}
				if qCh == "" {
					if baseHits.Add(1) == 1 {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					<-r.Context().Done()
					return
				}
				if qCh == "Primary" && qDate == "2026-01-03" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"channel_name":"Primary","date":"2026-01-03","epg_data":[{"start":"01:00","end":"02:00","title":"Retained Primary"}]}`))
					return
				}
				if qCh == "Primary" && qDate == "2026-01-02" {
					w.Header().Set("Content-Type", "application/xml")
					_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><tv></tv>`))
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(srv.Close)

			spec := SourceSpec{URL: srv.URL + ep.path}
			ch := model.Channel{model.KeyTvgName: "Primary", model.KeyName: "Secondary"}
			m := NewManager("", time.Hour)
			_ = m.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyName: "OtherDIYP"}, []SourceSpec{spec}, now)
			seeded.Store(true)

			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			res := m.Lookup(ctx, srv.Client(), ch, []SourceSpec{spec}, now)
			if got := baseHits.Load(); got != 1 {
				t.Fatalf("base GET count = %d, want 1", got)
			}
			if !res.UsedDIYP || len(res.Programs) != 1 || res.Programs[0].Title != "Retained Primary" {
				t.Fatalf("lookup = %+v, want Retained Primary", res)
			}
		})

		t.Run("reuses_finished_xmltv_with_original_from_cache_false_"+ep.name, func(t *testing.T) {
			now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
			var baseHits atomic.Int32
			var seeded atomic.Bool
			xmlFinished := `<?xml version="1.0" encoding="UTF-8"?>` +
				`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
				`<programme start="20260103030000 +0000" stop="20260103040000 +0000" channel="c1"><title>Finished XMLTV</title></programme></tv>`
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				qCh := r.URL.Query().Get("ch")
				qDate := r.URL.Query().Get("date")
				if qCh == "OtherDIYP" || (!seeded.Load() && qCh == "") {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"channel_name":"OtherDIYP","date":"2026-01-03","epg_data":[{"start":"00:00","end":"02:00","title":"Other"}]}`))
					return
				}
				if qCh == "" {
					baseHits.Add(1)
					w.Header().Set("Content-Type", "application/xml")
					_, _ = w.Write([]byte(xmlFinished))
					return
				}
				if qCh == "Primary" && qDate == "2026-01-03" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"channel_name":"Primary","date":"2026-01-03","epg_data":[{"start":"01:00","end":"02:00","title":"Retained Primary"}]}`))
					return
				}
				if qCh == "Primary" && qDate == "2026-01-02" {
					w.Header().Set("Content-Type", "application/xml")
					_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><tv></tv>`))
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(srv.Close)

			spec := SourceSpec{URL: srv.URL + ep.path}
			ch := model.Channel{model.KeyTvgName: "Primary", model.KeyName: "Secondary"}
			m := NewManager("", time.Hour)
			_ = m.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyName: "OtherDIYP"}, []SourceSpec{spec}, now)
			seeded.Store(true)

			res := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now)
			if got := baseHits.Load(); got != 1 {
				t.Fatalf("base GET count = %d, want 1", got)
			}
			if res.UsedDIYP || len(res.Programs) != 1 || res.Programs[0].Title != "Finished XMLTV" {
				t.Fatalf("lookup = %+v, want Finished XMLTV", res)
			}
			if len(res.Attempts) != 1 || res.Attempts[0].FromCache {
				t.Fatalf("attempt = %+v, want FromCache=false", res.Attempts)
			}
		})
	}
}

// Codex Review #22 P3:
// Cold and forced .xml lookups must retain a finished XMLTV guide fetched
// during optional overnight backfill (preserving original FromCache=false and
// issuing no extra base GET).
func TestCodex22ColdAndForcedXMLRetainsFinishedBackfillGuide(t *testing.T) {
	for _, force := range []bool{false, true} {
		name := "cold"
		if force {
			name = "forced"
		}
		t.Run(name, func(t *testing.T) {
			now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
			var baseHits atomic.Int32
			xmlFinished := `<?xml version="1.0" encoding="UTF-8"?>` +
				`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
				`<programme start="20260103030000 +0000" stop="20260103040000 +0000" channel="c1"><title>Finished Cold XMLTV</title></programme></tv>`
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				qCh := r.URL.Query().Get("ch")
				qDate := r.URL.Query().Get("date")
				if qCh == "" {
					if baseHits.Add(1) == 1 {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"channel_name":"Other","date":"2026-01-03","epg_data":[{"start":"00:00","end":"01:00","title":"Other"}]}`))
						return
					}
					w.Header().Set("Content-Type", "application/xml")
					_, _ = w.Write([]byte(xmlFinished))
					return
				}
				if qCh == "Primary" && qDate == "2026-01-02" {
					w.Header().Set("Content-Type", "application/xml")
					_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><tv></tv>`))
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(srv.Close)

			spec := SourceSpec{URL: srv.URL + "/guide.xml", ForceRefresh: force}
			ch := model.Channel{model.KeyName: "Primary", model.KeyTvgName: "Primary"}
			m := NewManager("", time.Hour)

			res := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now)
			if got := baseHits.Load(); got != 2 {
				t.Fatalf("base GET count = %d, want 2 (1 initial DIYP detect + 1 XMLTV load)", got)
			}
			if res.UsedDIYP || len(res.Programs) != 1 || res.Programs[0].Title != "Finished Cold XMLTV" {
				t.Fatalf("lookup = %+v, want Finished Cold XMLTV", res)
			}
			if len(res.Attempts) != 1 || res.Attempts[0].FromCache {
				t.Fatalf("attempt = %+v, want FromCache=false", res.Attempts)
			}
		})
	}
}

// Codex Review #23 P3:
// A cold or forced .xml fallback must NOT return coldPreload with Success=true
// when the caller context was canceled during a subsequent DIYP alias request.
func TestCodex23ColdAndForcedXMLCancelDoesNotReturnPreload(t *testing.T) {
	for _, force := range []bool{false, true} {
		name := "cold"
		if force {
			name = "forced"
		}
		t.Run(name, func(t *testing.T) {
			now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var baseHits atomic.Int32
			xmlFinished := `<?xml version="1.0" encoding="UTF-8"?>` +
				`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
				`<programme start="20260103030000 +0000" stop="20260103040000 +0000" channel="c1"><title>Finished XMLTV</title></programme></tv>`
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				qCh := r.URL.Query().Get("ch")
				qDate := r.URL.Query().Get("date")
				if qCh == "" {
					if baseHits.Add(1) == 1 {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"channel_name":"Other","date":"2026-01-03","epg_data":[{"start":"00:00","end":"01:00","title":"Other"}]}`))
						return
					}
					w.Header().Set("Content-Type", "application/xml")
					_, _ = w.Write([]byte(xmlFinished))
					return
				}
				if qCh == "Primary" && qDate == "2026-01-03" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"channel_name":"Primary","date":"2026-01-03","epg_data":[{"start":"01:00","end":"02:00","title":"Expired Primary"}]}`))
					return
				}
				if qCh == "Primary" && qDate == "2026-01-02" {
					w.Header().Set("Content-Type", "application/xml")
					_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><tv></tv>`))
					return
				}
				if qCh == "Secondary" {
					cancel()
					<-r.Context().Done()
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(srv.Close)

			spec := SourceSpec{URL: srv.URL + "/guide.xml", ForceRefresh: force}
			ch := model.Channel{model.KeyTvgName: "Primary", model.KeyName: "Secondary"}
			m := NewManager("", time.Hour)

			res := m.Lookup(ctx, srv.Client(), ch, []SourceSpec{spec}, now)
			if len(res.Programs) != 0 {
				t.Fatalf("canceled lookup returned programs = %+v, want empty", res.Programs)
			}
			if len(res.Attempts) != 1 || res.Attempts[0].Success || res.Attempts[0].Error == "" {
				t.Fatalf("canceled lookup attempt = %+v, want failed canceled attempt", res.Attempts)
			}
		})
	}
}

// Codex Review #24 P3:
// Warm cache route validation (ValidateHops) that cancels the caller context
// must never return Success=true / FromCache=true or fall back to a later source.
func TestCodex24WarmCacheRouteValidationCancelStopsLookup(t *testing.T) {
	cases := []struct {
		name      string
		path      string
		wantDIYP  bool
		seedOther bool
	}{
		{name: "xmltv_xml", path: "/guide.xml", wantDIYP: false, seedOther: true},
		{name: "xmltv_extensionless", path: "/guide", wantDIYP: false, seedOther: false},
		{name: "diyp_xml", path: "/diyp.xml", wantDIYP: true, seedOther: false},
		{name: "diyp_extensionless", path: "/diyp", wantDIYP: true, seedOther: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
			xmlLive := `<?xml version="1.0" encoding="UTF-8"?>` +
				`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
				`<programme start="20260103110000 +0000" stop="20260103130000 +0000" channel="c1"><title>Live XMLTV</title></programme></tv>`
			var fallbackHits atomic.Int32
			var serveDIYPOnBase atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/fallback.xml" {
					fallbackHits.Add(1)
					w.Header().Set("Content-Type", "application/xml")
					_, _ = w.Write([]byte(xmlLive))
					return
				}
				qCh := r.URL.Query().Get("ch")
				if tc.wantDIYP {
					if qCh == "" {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"channel_name":"Primary","date":"2026-01-03","epg_data":[{"start":"11:00","end":"13:00","title":"Live DIYP"}]}`))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"channel_name":"` + qCh + `","date":"2026-01-03","epg_data":[{"start":"11:00","end":"13:00","title":"Live DIYP"}]}`))
					return
				}
				if qCh != "" {
					if qCh == "Other" {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"channel_name":"Other","date":"2026-01-03","epg_data":[{"start":"11:00","end":"13:00","title":"Other DIYP"}]}`))
						return
					}
					w.Header().Set("Content-Type", "application/xml")
					_, _ = w.Write([]byte(xmlLive))
					return
				}
				if serveDIYPOnBase.Load() {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"channel_name":"Other","date":"2026-01-03","epg_data":[{"start":"11:00","end":"13:00","title":"Other DIYP"}]}`))
					return
				}
				w.Header().Set("Content-Type", "application/xml")
				_, _ = w.Write([]byte(xmlLive))
			}))
			t.Cleanup(srv.Close)

			sourceURL := srv.URL + tc.path
			hops := map[string]string{sourceURL: "http://proxy.example:8080"}
			m := NewManager("", time.Hour)
			seedSpec := SourceSpec{
				URL:        sourceURL,
				NativeHops: func() map[string]string { return hops },
			}
			ch := model.Channel{model.KeyTvgName: "Primary"}

			// Warm cache.
			seedRes := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{seedSpec}, now)
			if len(seedRes.Programs) == 0 {
				t.Fatalf("seed lookup failed: %+v", seedRes.Attempts)
			}
			if tc.seedOther {
				// Seed an unrelated DIYP schedule so .xml takes the warm XMLTV fallback path.
				serveDIYPOnBase.Store(true)
				otherRes := m.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyTvgName: "Other"}, []SourceSpec{{
					URL:          sourceURL,
					ForceRefresh: true,
					NativeHops:   func() map[string]string { return hops },
				}}, now)
				serveDIYPOnBase.Store(false)
				if len(otherRes.Programs) == 0 || !otherRes.UsedDIYP {
					t.Fatalf("seed other DIYP failed: usedDIYP=%v attempts=%+v", otherRes.UsedDIYP, otherRes.Attempts)
				}
				// Re-warm XMLTV entry if ForceRefresh replaced it.
				rewarmRes := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{{
					URL:          sourceURL,
					ForceRefresh: true,
					NativeHops:   func() map[string]string { return hops },
				}}, now)
				if len(rewarmRes.Programs) == 0 || rewarmRes.UsedDIYP {
					t.Fatalf("rewarm XMLTV failed: usedDIYP=%v attempts=%+v", rewarmRes.UsedDIYP, rewarmRes.Attempts)
				}
			}

			// Lookup with ValidateHops cancelling ctx before returning true.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var validated atomic.Int32
			checkSpec := SourceSpec{
				URL: sourceURL,
				ValidateHops: func(got map[string]string) bool {
					validated.Add(1)
					cancel()
					return true
				},
			}
			fallbackSpec := SourceSpec{URL: srv.URL + "/fallback.xml"}
			res := m.Lookup(ctx, srv.Client(), ch, []SourceSpec{checkSpec, fallbackSpec}, now)
			if validated.Load() == 0 {
				t.Fatalf("expected ValidateHops to be called on warm cache lookup")
			}
			if len(res.Programs) != 0 {
				t.Fatalf("canceled warm lookup returned programs = %+v, want empty", res.Programs)
			}
			if len(res.Attempts) != 2 {
				t.Fatalf("attempts len = %d, want 2", len(res.Attempts))
			}
			a0 := res.Attempts[0]
			if a0.Success || a0.FromCache || a0.Error == "" {
				t.Fatalf("attempt[0] = %+v, want Success=false, FromCache=false, non-empty canceled Error", a0)
			}
			if res.Attempts[1].Attempted || fallbackHits.Load() != 0 {
				t.Fatalf("fallback source should not run after cancellation: attempt[1]=%+v fallbackHits=%d", res.Attempts[1], fallbackHits.Load())
			}
		})
	}
}

// Codex Review #25 P3 #1:
// Warm-cache validation must stop immediately when ValidateHops cancels ctx:
// DIYP must not run overnight or alternate-alias probes, and warm XMLTV must
// not invoke CacheValid after ValidateHops cancels.
func TestCodex25WarmCacheValidationStopsImmediatelyOnCancel(t *testing.T) {
	t.Run("diyp_no_overnight_or_alias_probes", func(t *testing.T) {
		for _, returnValid := range []bool{true, false} {
			name := "return_true"
			if !returnValid {
				name = "return_false"
			}
			t.Run(name, func(t *testing.T) {
				now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					qCh := r.URL.Query().Get("ch")
					qDate := r.URL.Query().Get("date")
					w.Header().Set("Content-Type", "application/json")
					// Start after midnight (02:00) so diypNeedsOvernightBackfill is true.
					if qDate == "2026-01-02" {
						_, _ = w.Write([]byte(`{"channel_name":"` + qCh + `","date":"2026-01-02","epg_data":[{"start":"23:00","end":"23:59","title":"Late"}]}`))
						return
					}
					_, _ = w.Write([]byte(`{"channel_name":"` + qCh + `","date":"2026-01-03","epg_data":[{"start":"02:00","end":"14:00","title":"AfterMidnight"}]}`))
				}))
				t.Cleanup(srv.Close)

				sourceURL := srv.URL + "/diyp"
				hops := map[string]string{sourceURL: "http://proxy.example:8080"}
				m := NewManager("", time.Hour)
				seedSpec := SourceSpec{
					URL:        sourceURL,
					NativeHops: func() map[string]string { return hops },
				}
				// Seed both Primary (today + yesterday) and Secondary (today).
				if r := m.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyTvgName: "Primary"}, []SourceSpec{seedSpec}, now); len(r.Programs) == 0 {
					t.Fatalf("seed Primary failed: %+v", r.Attempts)
				}
				if r := m.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyTvgName: "Secondary"}, []SourceSpec{seedSpec}, now); len(r.Programs) == 0 {
					t.Fatalf("seed Secondary failed: %+v", r.Attempts)
				}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var validateCalls atomic.Int32
				spec := SourceSpec{
					URL: sourceURL,
					ValidateHops: func(map[string]string) bool {
						validateCalls.Add(1)
						cancel()
						return returnValid
					},
				}
				ch := model.Channel{model.KeyTvgName: "Primary", model.KeyName: "Secondary"}
				res := m.Lookup(ctx, srv.Client(), ch, []SourceSpec{spec}, now)
				if got := validateCalls.Load(); got != 1 {
					t.Fatalf("ValidateHops calls = %d, want 1 (must stop before overnight/alias probes)", got)
				}
				if len(res.Programs) != 0 || res.Attempts[0].Success {
					t.Fatalf("canceled DIYP lookup = %+v, want empty failed result", res)
				}
			})
		}
	})

	t.Run("xmltv_skips_cacheValid_after_validateHops_cancel", func(t *testing.T) {
		for _, path := range []string{"/guide.xml", "/guide"} {
			t.Run(path, func(t *testing.T) {
				now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
				xmlLive := `<?xml version="1.0" encoding="UTF-8"?>` +
					`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
					`<programme start="20260103110000 +0000" stop="20260103130000 +0000" channel="c1"><title>Live</title></programme></tv>`
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/xml")
					_, _ = w.Write([]byte(xmlLive))
				}))
				t.Cleanup(srv.Close)

				sourceURL := srv.URL + path
				hops := map[string]string{sourceURL: "http://proxy.example:8080"}
				m := NewManager("", time.Hour)
				ch := model.Channel{model.KeyTvgName: "Primary"}
				if r := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{{
					URL:        sourceURL,
					NativeHops: func() map[string]string { return hops },
				}}, now); len(r.Programs) == 0 {
					t.Fatalf("seed XMLTV failed: %+v", r.Attempts)
				}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var validateCalled atomic.Bool
				var cacheValidAfterCancel atomic.Int32
				spec := SourceSpec{
					URL: sourceURL,
					CacheValid: func() bool {
						if validateCalled.Load() {
							cacheValidAfterCancel.Add(1)
						}
						return true
					},
					ValidateHops: func(map[string]string) bool {
						validateCalled.Store(true)
						cancel()
						return true
					},
				}
				res := m.Lookup(ctx, srv.Client(), ch, []SourceSpec{spec}, now)
				if !validateCalled.Load() {
					t.Fatalf("expected ValidateHops to be called")
				}
				if got := cacheValidAfterCancel.Load(); got != 0 {
					t.Fatalf("CacheValid called %d times after ValidateHops canceled ctx, want 0", got)
				}
				if len(res.Programs) != 0 || res.Attempts[0].Success {
					t.Fatalf("canceled XMLTV lookup = %+v, want empty failed result", res)
				}
			})
		}
	})
}

// Codex Review #25 P3 #2:
// A disk-backed .xml lookup whose sole caller cancels inside ValidateHops or
// CacheValid (returning false) must not invoke the HTTP transport.
func TestCodex25DiskBackedCancelNeverInvokesTransport(t *testing.T) {
	for _, via := range []string{"validateHops", "cacheValid"} {
		t.Run(via, func(t *testing.T) {
			now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
			xmlLive := `<?xml version="1.0" encoding="UTF-8"?>` +
				`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
				`<programme start="20260103110000 +0000" stop="20260103130000 +0000" channel="c1"><title>DiskLive</title></programme></tv>`
			var seedHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seedHits.Add(1)
				w.Header().Set("Content-Type", "application/xml")
				_, _ = w.Write([]byte(xmlLive))
			}))
			t.Cleanup(srv.Close)

			cacheDir := t.TempDir()
			sourceURL := srv.URL + "/guide.xml"
			hops := map[string]string{sourceURL: "http://proxy.example:8080"}
			ch := model.Channel{model.KeyTvgName: "Primary"}

			seeder := NewManager(cacheDir, time.Hour)
			if r := seeder.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{{
				URL:        sourceURL,
				NativeHops: func() map[string]string { return hops },
			}}, now); len(r.Programs) == 0 {
				t.Fatalf("seed disk guide failed: %+v", r.Attempts)
			}
			seeder.waitDiskWrites()

			for iter := 0; iter < 10; iter++ {
				m := NewManager(cacheDir, time.Hour)
				var transportCalls atomic.Int32
				client := &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						transportCalls.Add(1)
						return nil, errors.New("unexpected network request after sole caller canceled")
					}),
				}
				ctx, cancel := context.WithCancel(t.Context())
				var cacheValidCalls atomic.Int32
				spec := SourceSpec{URL: sourceURL}
				if via == "validateHops" {
					spec.ValidateHops = func(map[string]string) bool {
						cancel()
						return false
					}
				} else {
					spec.CacheValid = func() bool {
						// Let initial pre-flight checks pass so we hit the post-read CacheValid.
						if cacheValidCalls.Add(1) >= 3 {
							cancel()
							return false
						}
						return true
					}
				}
				res := m.Lookup(ctx, client, ch, []SourceSpec{spec}, now)
				cancel()
				if got := transportCalls.Load(); got != 0 {
					t.Fatalf("iter %d: transport invoked %d times after sole caller canceled in %s, want 0", iter, got, via)
				}
				if len(res.Programs) != 0 || res.Attempts[0].Success {
					t.Fatalf("iter %d: unexpected result = %+v", iter, res)
				}
			}
		})
	}
}

// Codex Review #25 P3 #3:
// Canceling on a second source must NOT return a provisional expired schedule
// retained from an earlier source.
func TestCodex25CancelDoesNotReturnEarlierProvisionalExpiredSchedule(t *testing.T) {
	now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
	xmlLive := `<?xml version="1.0" encoding="UTF-8"?>` +
		`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
		`<programme start="20260103110000 +0000" stop="20260103130000 +0000" channel="c1"><title>Source2</title></programme></tv>`
	var thirdHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/src1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"channel_name":"Primary","date":"2026-01-03","epg_data":[{"start":"01:00","end":"02:00","title":"ExpiredSrc1"}]}`))
		case "/src2.xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlLive))
		case "/src3.xml":
			thirdHits.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlLive))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	m := NewManager("", time.Hour)
	ch := model.Channel{model.KeyTvgName: "Primary"}
	src2URL := srv.URL + "/src2.xml"
	hops := map[string]string{src2URL: "http://proxy.example:8080"}
	if r := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{{
		URL:        src2URL,
		NativeHops: func() map[string]string { return hops },
	}}, now); len(r.Programs) == 0 {
		t.Fatalf("seed src2 failed: %+v", r.Attempts)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sources := []SourceSpec{
		{URL: srv.URL + "/src1"},
		{
			URL: src2URL,
			ValidateHops: func(map[string]string) bool {
				cancel()
				return true
			},
		},
		{URL: srv.URL + "/src3.xml"},
	}
	res := m.Lookup(ctx, srv.Client(), ch, sources, now)
	if len(res.Programs) != 0 || res.SourceURL != "" || res.MatchField != "" || res.MatchValue != "" || res.UsedDIYP {
		t.Fatalf("canceled lookup leaked provisional expired schedule: %+v", res)
	}
	if len(res.Attempts) != 3 || !res.Attempts[0].Success || res.Attempts[1].Success || res.Attempts[1].Error == "" || res.Attempts[2].Attempted || thirdHits.Load() != 0 {
		t.Fatalf("unexpected attempts = %+v thirdHits=%d", res.Attempts, thirdHits.Load())
	}
}

// Codex Review #26 P3 #1, #2, #3 regressions:
func TestCodex26DiskWarmupAndCancelRegressions(t *testing.T) {
	t.Run("disk_warmup_stops_callbacks_after_sole_waiter_cancels", func(t *testing.T) {
		for _, path := range []string{"/guide.xml", "/guide"} {
			for _, cancelIn := range []string{"validateHops", "postReadCacheValid"} {
				t.Run(path+"_"+cancelIn, func(t *testing.T) {
					now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
					xmlLive := `<?xml version="1.0" encoding="UTF-8"?>` +
						`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
						`<programme start="20260103110000 +0000" stop="20260103130000 +0000" channel="c1"><title>DiskLive</title></programme></tv>`
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/xml")
						_, _ = w.Write([]byte(xmlLive))
					}))
					t.Cleanup(srv.Close)

					cacheDir := t.TempDir()
					sourceURL := srv.URL + path
					hops := map[string]string{sourceURL: "http://proxy.example:8080"}
					ch := model.Channel{model.KeyTvgName: "Primary"}

					seeder := NewManager(cacheDir, time.Hour)
					if r := seeder.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{{
						URL:        sourceURL,
						NativeHops: func() map[string]string { return hops },
					}}, now); len(r.Programs) == 0 {
						t.Fatalf("seed disk guide failed: %+v", r.Attempts)
					}
					seeder.waitDiskWrites()

					m := NewManager(cacheDir, time.Hour)
					var transportCalls atomic.Int32
					client := &http.Client{
						Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
							transportCalls.Add(1)
							return nil, errors.New("unexpected network call")
						}),
					}
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					var canceled atomic.Bool
					var extraValidate atomic.Int32
					var extraCacheValid atomic.Int32
					var validateSaw atomic.Bool

					spec := SourceSpec{
						URL: sourceURL,
						ValidateHops: func(map[string]string) bool {
							if canceled.Load() {
								extraValidate.Add(1)
								return true
							}
							validateSaw.Store(true)
							if cancelIn == "validateHops" {
								canceled.Store(true)
								cancel()
							}
							return true
						},
						CacheValid: func() bool {
							if canceled.Load() {
								extraCacheValid.Add(1)
								return true
							}
							if cancelIn == "postReadCacheValid" && validateSaw.Load() {
								canceled.Store(true)
								cancel()
							}
							return true
						},
					}
					res := m.Lookup(ctx, client, ch, []SourceSpec{spec}, now)
					if !canceled.Load() {
						t.Fatalf("expected cancellation trigger in %s", cancelIn)
					}
					if got := extraValidate.Load(); got != 0 {
						t.Fatalf("ValidateHops called %d extra times after cancel, want 0", got)
					}
					if got := extraCacheValid.Load(); got != 0 {
						t.Fatalf("CacheValid called %d extra times after cancel, want 0", got)
					}
					if got := transportCalls.Load(); got != 0 {
						t.Fatalf("transport called %d times after cancel, want 0", got)
					}
					if len(res.Programs) != 0 || res.Attempts[0].Success {
						t.Fatalf("unexpected result = %+v", res)
					}
				})
			}
		}
	})

	t.Run("canceled_diyp_validator_does_not_evict_usable_schedule", func(t *testing.T) {
		now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"channel_name":"Primary","date":"2026-01-03","epg_data":[{"start":"11:00","end":"13:00","title":"LiveDIYP"}]}`))
		}))
		t.Cleanup(srv.Close)

		sourceURL := srv.URL + "/diyp"
		hops := map[string]string{sourceURL: "http://proxy.example:8080"}
		ch := model.Channel{model.KeyTvgName: "Primary"}
		m := NewManager("", time.Hour)
		if r := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{{
			URL:        sourceURL,
			NativeHops: func() map[string]string { return hops },
		}}, now); len(r.Programs) == 0 {
			t.Fatalf("seed DIYP failed: %+v", r.Attempts)
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		_ = m.Lookup(ctx, srv.Client(), ch, []SourceSpec{{
			URL: sourceURL,
			ValidateHops: func(map[string]string) bool {
				cancel()
				return false
			},
		}}, now)

		var netCalls atomic.Int32
		offlineClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				netCalls.Add(1)
				return nil, errors.New("offline")
			}),
		}
		res2 := m.Lookup(t.Context(), offlineClient, ch, []SourceSpec{{
			URL:          sourceURL,
			ValidateHops: func(map[string]string) bool { return true },
		}}, now)
		if len(res2.Programs) == 0 || !res2.Attempts[0].FromCache || netCalls.Load() != 0 {
			t.Fatalf("second lookup missed usable DIYP cache: progs=%d fromCache=%v netCalls=%d attempts=%+v",
				len(res2.Programs), res2.Attempts[0].FromCache, netCalls.Load(), res2.Attempts)
		}
	})

	t.Run("joining_xmltv_flight_skips_validateHops_after_nativeHops_cancel", func(t *testing.T) {
		now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
		xmlLive := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
			`<programme start="20260103110000 +0000" stop="20260103130000 +0000" channel="c1"><title>OwnerLive</title></programme></tv>`
		ownerStarted := make(chan struct{})
		releaseOwner := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(ownerStarted)
			<-releaseOwner
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlLive))
		}))
		t.Cleanup(srv.Close)

		sourceURL := srv.URL + "/guide.xml"
		ch := model.Channel{model.KeyTvgName: "Primary"}
		m := NewManager("", time.Hour)

		joinerInNativeHops := make(chan struct{})
		releaseNativeHops := make(chan struct{})
		var nativeCalls atomic.Int32
		ownerDone := make(chan LookupResult, 1)
		go func() {
			ownerDone <- m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{{
				URL: sourceURL,
				NativeHops: func() map[string]string {
					if nativeCalls.Add(1) == 1 {
						close(joinerInNativeHops)
						<-releaseNativeHops
					}
					return map[string]string{sourceURL: "http://proxy.example:8080"}
				},
			}}, now)
		}()

		<-ownerStarted
		joinCtx, joinCancel := context.WithCancel(t.Context())
		var joinValidateCalls atomic.Int32
		joinDone := make(chan LookupResult, 1)
		go func() {
			joinDone <- m.Lookup(joinCtx, srv.Client(), ch, []SourceSpec{{
				URL: sourceURL,
				ValidateHops: func(map[string]string) bool {
					joinValidateCalls.Add(1)
					return true
				},
			}}, now)
		}()

		<-joinerInNativeHops
		joinCancel()
		close(releaseNativeHops)
		joinRes := <-joinDone
		close(releaseOwner)
		ownerRes := <-ownerDone

		if got := joinValidateCalls.Load(); got != 0 {
			t.Fatalf("joining lookup called ValidateHops %d times after cancel, want 0", got)
		}
		if len(joinRes.Programs) != 0 || joinRes.Attempts[0].Success {
			t.Fatalf("canceled joining lookup = %+v, want empty failed result", joinRes)
		}
		if len(ownerRes.Programs) == 0 || !ownerRes.Attempts[0].Success {
			t.Fatalf("owner lookup failed: %+v", ownerRes)
		}
	})
}

// Codex Review #27 P3 #1, #2, #3 regressions:
func TestCodex27CancelAndDiskAdmissionRegressions(t *testing.T) {
	t.Run("canceled_owner_disk_reject_lets_live_waiter_recover_without_http", func(t *testing.T) {
		for _, path := range []string{"/guide.xml", "/guide"} {
			for _, cancelIn := range []string{"validateHops", "postReadCacheValid"} {
				t.Run(path+"_"+cancelIn, func(t *testing.T) {
					now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
					xmlLive := `<?xml version="1.0" encoding="UTF-8"?>` +
						`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
						`<programme start="20260103110000 +0000" stop="20260103130000 +0000" channel="c1"><title>DiskLive</title></programme></tv>`
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/xml")
						_, _ = w.Write([]byte(xmlLive))
					}))
					t.Cleanup(srv.Close)

					cacheDir := t.TempDir()
					sourceURL := srv.URL + path
					hops := map[string]string{sourceURL: "http://proxy.example:8080"}
					ch := model.Channel{model.KeyTvgName: "Primary"}

					seeder := NewManager(cacheDir, time.Hour)
					if r := seeder.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{{
						URL:        sourceURL,
						NativeHops: func() map[string]string { return hops },
					}}, now); len(r.Programs) == 0 {
						t.Fatalf("seed disk guide failed: %+v", r.Attempts)
					}
					seeder.waitDiskWrites()

					m := NewManager(cacheDir, time.Hour)
					var netCalls atomic.Int32
					offlineClient := &http.Client{
						Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
							netCalls.Add(1)
							return nil, errors.New("offline")
						}),
					}

					ownerPaused := make(chan struct{})
					releaseOwner := make(chan struct{})
					ownerCtx, ownerCancel := context.WithCancel(t.Context())
					defer ownerCancel()
					var ownerValidated atomic.Bool
					ownerSpec := SourceSpec{
						URL: sourceURL,
						ValidateHops: func(map[string]string) bool {
							ownerValidated.Store(true)
							if cancelIn == "validateHops" {
								close(ownerPaused)
								<-releaseOwner
								ownerCancel()
								return false
							}
							return true
						},
						CacheValid: func() bool {
							if cancelIn == "postReadCacheValid" && ownerValidated.Load() {
								close(ownerPaused)
								<-releaseOwner
								ownerCancel()
								return false
							}
							return true
						},
					}
					ownerDone := make(chan LookupResult, 1)
					go func() {
						ownerDone <- m.Lookup(ownerCtx, offlineClient, ch, []SourceSpec{ownerSpec}, now)
					}()
					<-ownerPaused

					waiterDone := make(chan LookupResult, 1)
					go func() {
						waiterDone <- m.Lookup(t.Context(), offlineClient, ch, []SourceSpec{{
							URL:          sourceURL,
							ValidateHops: func(map[string]string) bool { return true },
							CacheValid:   func() bool { return true },
						}}, now)
					}()
					// Give waiter a moment to join the shared warmup/flight before releasing owner.
					deadline := time.Now().Add(time.Second)
					for time.Now().Before(deadline) {
						m.mu.Lock()
						joined := false
						for _, f := range m.flights {
							if f.waiters >= 2 {
								joined = true
							}
						}
						for _, w := range m.warmups {
							if w.waiters >= 2 {
								joined = true
							}
						}
						m.mu.Unlock()
						if joined {
							break
						}
						time.Sleep(2 * time.Millisecond)
					}
					close(releaseOwner)

					<-ownerDone
					waiterRes := <-waiterDone
					if got := netCalls.Load(); got != 0 {
						t.Fatalf("live waiter triggered %d HTTP calls, want 0", got)
					}
					if len(waiterRes.Programs) == 0 || !waiterRes.Attempts[0].Success || !waiterRes.Attempts[0].FromCache {
						t.Fatalf("live waiter failed to recover disk guide: %+v", waiterRes)
					}
				})
			}
		}
	})

	t.Run("cached_flight_joiner_skips_validateHops_when_cacheValid_cancels_returning_true", func(t *testing.T) {
		now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
		xmlLive := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
			`<programme start="20260103110000 +0000" stop="20260103130000 +0000" channel="c1"><title>DiskLive</title></programme></tv>`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlLive))
		}))
		t.Cleanup(srv.Close)

		cacheDir := t.TempDir()
		sourceURL := srv.URL + "/guide.xml"
		hops := map[string]string{sourceURL: "http://proxy.example:8080"}
		ch := model.Channel{model.KeyTvgName: "Primary"}

		seeder := NewManager(cacheDir, time.Hour)
		if r := seeder.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{{
			URL:        sourceURL,
			NativeHops: func() map[string]string { return hops },
		}}, now); len(r.Programs) == 0 {
			t.Fatalf("seed disk guide failed: %+v", r.Attempts)
		}
		seeder.waitDiskWrites()

		m := NewManager(cacheDir, time.Hour)
		ownerPaused := make(chan struct{})
		releaseOwner := make(chan struct{})
		var pauseOnce atomic.Bool
		ownerDone := make(chan LookupResult, 1)
		go func() {
			ownerDone <- m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{{
				URL: sourceURL,
				ValidateHops: func(map[string]string) bool {
					if pauseOnce.CompareAndSwap(false, true) {
						close(ownerPaused)
						<-releaseOwner
					}
					return true
				},
			}}, now)
		}()
		<-ownerPaused

		joinCtx, joinCancel := context.WithCancel(t.Context())
		defer joinCancel()
		var cacheValidCalls atomic.Int32
		var joinValidateCalls atomic.Int32
		joinDone := make(chan LookupResult, 1)
		go func() {
			joinDone <- m.Lookup(joinCtx, srv.Client(), ch, []SourceSpec{{
				URL: sourceURL,
				CacheValid: func() bool {
					if cacheValidCalls.Add(1) >= 2 {
						joinCancel()
					}
					return true
				},
				ValidateHops: func(map[string]string) bool {
					joinValidateCalls.Add(1)
					return true
				},
			}}, now)
		}()
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			m.mu.Lock()
			joined := false
			for _, f := range m.flights {
				if f.waiters >= 2 {
					joined = true
				}
			}
			m.mu.Unlock()
			if joined {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		close(releaseOwner)

		ownerRes := <-ownerDone
		joinRes := <-joinDone
		if len(ownerRes.Programs) == 0 || !ownerRes.Attempts[0].Success {
			t.Fatalf("owner lookup failed: %+v", ownerRes)
		}
		if got := joinValidateCalls.Load(); got != 0 {
			t.Fatalf("joiner called ValidateHops %d times after completion CacheValid canceled ctx, want 0", got)
		}
		if len(joinRes.Programs) != 0 || joinRes.Attempts[0].Success {
			t.Fatalf("canceled joiner lookup = %+v, want empty failed result", joinRes)
		}
	})

	t.Run("cold_disk_sizing_stops_callbacks_after_sole_waiter_cancels", func(t *testing.T) {
		now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
		xmlLive := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
			`<programme start="20260103110000 +0000" stop="20260103130000 +0000" channel="c1"><title>ColdLive</title></programme></tv>`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlLive))
		}))
		t.Cleanup(srv.Close)

		cacheDir := t.TempDir()
		sourceURL := srv.URL + "/guide.xml"
		ch := model.Channel{model.KeyTvgName: "Primary"}
		m := NewManager(cacheDir, time.Hour)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var canceled atomic.Bool
		var nativeCallsAfterCancel atomic.Int32
		var validateCallsAfterCancel atomic.Int32

		res := m.Lookup(ctx, srv.Client(), ch, []SourceSpec{{
			URL: sourceURL,
			NativeHops: func() map[string]string {
				if canceled.Load() {
					nativeCallsAfterCancel.Add(1)
				}
				return map[string]string{sourceURL: "http://proxy.example:8080"}
			},
			ValidateHops: func(map[string]string) bool {
				if canceled.Load() {
					validateCallsAfterCancel.Add(1)
					return true
				}
				canceled.Store(true)
				cancel()
				return true
			},
		}}, now)
		if !canceled.Load() {
			t.Fatalf("expected disk sizing ValidateHops to run")
		}
		if got := validateCallsAfterCancel.Load(); got != 0 {
			t.Fatalf("ValidateHops called %d extra times after cancel, want 0", got)
		}
		if got := nativeCallsAfterCancel.Load(); got != 0 {
			t.Fatalf("NativeHops called %d extra times after cancel, want 0", got)
		}
		if len(res.Programs) != 0 || res.Attempts[0].Success {
			t.Fatalf("canceled cold lookup = %+v, want empty failed result", res)
		}
	})

	// Codex Review #28 + #29 P3s:
	//  - pre-warm CacheValid (callback #2, inside runLoad after flight registration),
	//    second ValidateHops, and post-second-validation CacheValid on an XMLTV
	//    flight must signal owner cancellation so a live joiner retries from disk
	//    with zero HTTP calls (and every subtest requires a confirmed flight join).
	//  - owner cancellation while queued on downloadSem must hand off without HTTP.
	//  - two consecutive canceled warmup owners must still let the live waiter
	//    recover from disk.
	t.Run("canceled_owner_xmltv_prewarm_and_postwarm_checks_let_live_waiter_recover_without_http", func(t *testing.T) {
		for _, cancelIn := range []string{"preWarmCacheValid", "secondValidateHops", "postSecondValidateCacheValid"} {
			t.Run(cancelIn, func(t *testing.T) {
				now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
				xmlLive := `<?xml version="1.0" encoding="UTF-8"?>` +
					`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
					`<programme start="20260103110000 +0000" stop="20260103130000 +0000" channel="c1"><title>DiskLive</title></programme></tv>`
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/xml")
					_, _ = w.Write([]byte(xmlLive))
				}))
				t.Cleanup(srv.Close)

				cacheDir := t.TempDir()
				sourceURL := srv.URL + "/guide.xml"
				hops := map[string]string{sourceURL: "http://proxy.example:8080"}
				ch := model.Channel{model.KeyTvgName: "Primary"}

				seeder := NewManager(cacheDir, time.Hour)
				if r := seeder.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{{
					URL:        sourceURL,
					NativeHops: func() map[string]string { return hops },
				}}, now); len(r.Programs) == 0 {
					t.Fatalf("seed disk guide failed: %+v", r.Attempts)
				}
				seeder.waitDiskWrites()

				m := NewManager(cacheDir, time.Hour)
				var netCalls atomic.Int32
				offlineClient := &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						netCalls.Add(1)
						return nil, errors.New("offline")
					}),
				}

				ownerPaused := make(chan struct{})
				releaseOwner := make(chan struct{})
				var pauseOnce atomic.Bool
				ownerCtx, ownerCancel := context.WithCancel(t.Context())
				defer ownerCancel()
				var validateCount atomic.Int32
				var cacheValidCount atomic.Int32

				ownerSpec := SourceSpec{
					URL: sourceURL,
					ValidateHops: func(map[string]string) bool {
						n := validateCount.Add(1)
						if (cancelIn == "secondValidateHops" || cancelIn == "postSecondValidateCacheValid") && n == 1 && pauseOnce.CompareAndSwap(false, true) {
							// Pause before runWarm publishes m.entries so the live waiter
							// must join the shared flight rather than hitting memory.
							close(ownerPaused)
							<-releaseOwner
							return true
						}
						if cancelIn == "secondValidateHops" && n == 2 {
							ownerCancel()
							return false
						}
						return true
					},
					CacheValid: func() bool {
						n := cacheValidCount.Add(1)
						// Call #1 is load's pre-flight cacheAllowed check; call #2 is
						// warmFromDiskWithLive's pre-warm check after flight registration.
						if cancelIn == "preWarmCacheValid" && n == 2 && pauseOnce.CompareAndSwap(false, true) {
							close(ownerPaused)
							<-releaseOwner
							ownerCancel()
							return false
						}
						if cancelIn == "postSecondValidateCacheValid" && validateCount.Load() >= 2 {
							ownerCancel()
							return false
						}
						return true
					},
				}

				ownerDone := make(chan LookupResult, 1)
				go func() {
					ownerDone <- m.Lookup(ownerCtx, offlineClient, ch, []SourceSpec{ownerSpec}, now)
				}()
				<-ownerPaused

				waiterDone := make(chan LookupResult, 1)
				go func() {
					waiterDone <- m.Lookup(t.Context(), offlineClient, ch, []SourceSpec{{
						URL:          sourceURL,
						ValidateHops: func(map[string]string) bool { return true },
						CacheValid:   func() bool { return true },
					}}, now)
				}()
				deadline := time.Now().Add(2 * time.Second)
				joined := false
				for time.Now().Before(deadline) {
					m.mu.Lock()
					for _, f := range m.flights {
						if f.waiters >= 2 {
							joined = true
						}
					}
					m.mu.Unlock()
					if joined {
						break
					}
					time.Sleep(2 * time.Millisecond)
				}
				close(releaseOwner)
				if !joined {
					t.Fatalf("live waiter never joined the shared flight for %s", cancelIn)
				}

				<-ownerDone
				waiterRes := <-waiterDone
				if got := netCalls.Load(); got != 0 {
					t.Fatalf("live waiter triggered %d HTTP calls, want 0", got)
				}
				if len(waiterRes.Programs) == 0 || !waiterRes.Attempts[0].Success || !waiterRes.Attempts[0].FromCache {
					t.Fatalf("live waiter failed to recover disk guide: %+v", waiterRes)
				}
			})
		}
	})

	t.Run("owner_canceled_while_queued_on_downloadSem_hands_off_without_http", func(t *testing.T) {
		now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
		xmlLive := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
			`<programme start="20260103110000 +0000" stop="20260103130000 +0000" channel="c1"><title>DiskLive</title></programme></tv>`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlLive))
		}))
		t.Cleanup(srv.Close)

		cacheDir := t.TempDir()
		sourceURL := srv.URL + "/guide.xml"
		hops := map[string]string{sourceURL: "http://proxy.example:8080"}
		ch := model.Channel{model.KeyTvgName: "Primary"}

		seeder := NewManager(cacheDir, time.Hour)
		if r := seeder.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{{
			URL:        sourceURL,
			NativeHops: func() map[string]string { return hops },
		}}, now); len(r.Programs) == 0 {
			t.Fatalf("seed disk guide failed: %+v", r.Attempts)
		}
		seeder.waitDiskWrites()

		m := NewManager(cacheDir, time.Hour)
		// Fill all downloadSem slots so the flight must queue before HTTP.
		slots := cap(m.downloadSem)
		for i := 0; i < slots; i++ {
			m.downloadSem <- struct{}{}
		}
		released := false
		releaseSem := func() {
			if released {
				return
			}
			released = true
			for i := 0; i < slots; i++ {
				<-m.downloadSem
			}
		}
		t.Cleanup(releaseSem)

		var netCalls atomic.Int32
		offlineClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				netCalls.Add(1)
				return nil, errors.New("offline")
			}),
		}

		ownerPaused := make(chan struct{})
		releaseOwner := make(chan struct{})
		reachedDownloadWait := make(chan struct{})
		var waitHookOnce atomic.Bool
		m.downloadWaitHook = func() {
			if waitHookOnce.CompareAndSwap(false, true) {
				close(reachedDownloadWait)
			}
		}
		var pauseOnce atomic.Bool
		ownerCtx, ownerCancel := context.WithCancel(t.Context())
		defer ownerCancel()

		ownerDone := make(chan LookupResult, 1)
		go func() {
			ownerDone <- m.Lookup(ownerCtx, offlineClient, ch, []SourceSpec{{
				URL: sourceURL,
				ValidateHops: func(map[string]string) bool {
					if pauseOnce.CompareAndSwap(false, true) {
						close(ownerPaused)
						<-releaseOwner
						return false
					}
					return false
				},
			}}, now)
		}()
		<-ownerPaused

		waiterDone := make(chan LookupResult, 1)
		go func() {
			waiterDone <- m.Lookup(t.Context(), offlineClient, ch, []SourceSpec{{
				URL:          sourceURL,
				ValidateHops: func(map[string]string) bool { return true },
			}}, now)
		}()

		deadline := time.Now().Add(2 * time.Second)
		joined := false
		for time.Now().Before(deadline) {
			m.mu.Lock()
			for _, f := range m.flights {
				if f.waiters >= 2 {
					joined = true
				}
			}
			m.mu.Unlock()
			if joined {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		close(releaseOwner)
		if !joined {
			t.Fatal("live waiter never joined the shared flight")
		}
		// Wait deterministically until runLoad has passed the post-disk check
		// and reached the downloadSem select before canceling the owner.
		select {
		case <-reachedDownloadWait:
		case <-time.After(2 * time.Second):
			t.Fatal("runLoad did not reach downloadSem select")
		}
		ownerCancel()

		select {
		case <-ownerDone:
		case <-time.After(2 * time.Second):
			t.Fatal("canceled owner did not exit while downloadSem remained full")
		}
		var waiterRes LookupResult
		select {
		case waiterRes = <-waiterDone:
		case <-time.After(2 * time.Second):
			t.Fatal("live waiter did not recover from disk while downloadSem remained full")
		}
		releaseSem()

		if got := netCalls.Load(); got != 0 {
			t.Fatalf("live waiter triggered %d HTTP calls after queued owner cancel, want 0", got)
		}
		if len(waiterRes.Programs) == 0 || !waiterRes.Attempts[0].Success || !waiterRes.Attempts[0].FromCache {
			t.Fatalf("live waiter failed to recover disk guide: %+v", waiterRes)
		}
	})

	t.Run("oversized_refresh_with_non_persistable_hops_preserves_prior_disk_entry", func(t *testing.T) {
		now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
		smallXML := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
			`<programme start="20260103110000 +0000" stop="20260103130000 +0000" channel="c1"><title>Small</title></programme></tv>`
		largeXML := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
			`<programme start="20260103110000 +0000" stop="20260103130000 +0000" channel="c1"><title>Large</title><desc>` +
			strings.Repeat("x", 2048) + `</desc></programme></tv>`

		var serveLarge atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			if serveLarge.Load() {
				_, _ = w.Write([]byte(largeXML))
				return
			}
			_, _ = w.Write([]byte(smallXML))
		}))
		t.Cleanup(srv.Close)

		cacheDir := t.TempDir()
		sourceURL := srv.URL + "/guide.xml"
		ch := model.Channel{model.KeyTvgName: "Primary"}

		m := NewManager(cacheDir, time.Hour)
		m.maxDiskBytes = 1024
		// Seed small guide with canonical hop under 1 KiB disk budget.
		r1 := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{{
			URL:        sourceURL,
			NativeHops: func() map[string]string { return map[string]string{sourceURL: "http://proxy.example:8080"} },
		}}, now)
		if len(r1.Programs) == 0 || r1.Programs[0].Title != "Small" {
			t.Fatalf("initial seed failed: %+v", r1)
		}
		m.waitDiskWrites()

		// Force-refresh with an oversized (>1 KiB) guide whose hop has a query
		// string (non-persistable under default policy) OR whose hop sidecar
		// exceeds maxEPGSidecarBytes — neither may delete the prior canonical disk entry.
		for _, tc := range []struct {
			name string
			hops map[string]string
		}{
			{"query_bearing_hop", map[string]string{sourceURL + "?token=secret": "http://proxy.example:8080"}},
			{"oversized_hop_sidecar", codex5OversizedEnvelopeHops(t)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				serveLarge.Store(true)
				r2 := m.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{{
					URL:          sourceURL,
					ForceRefresh: true,
					NativeHops:   func() map[string]string { return tc.hops },
				}}, now)
				if len(r2.Programs) == 0 || r2.Programs[0].Title != "Large" {
					t.Fatalf("oversized refresh (%s) failed in memory: %+v", tc.name, r2)
				}
				m.waitDiskWrites()

				offlineClient := &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						return nil, errors.New("offline")
					}),
				}
				// Review #33 P3: rejecting the memory-only refresh on the SAME
				// manager must evict only the memory entry and recover the
				// intact canonical disk guide with zero HTTP calls.
				var sameMgrNetCalls atomic.Int32
				sameMgrOffline := &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						sameMgrNetCalls.Add(1)
						return nil, errors.New("offline")
					}),
				}
				seedOnlyValidator := func(got map[string]string) bool {
					return len(got) == 1 && got[sourceURL] == "http://proxy.example:8080"
				}
				sameRes := m.Lookup(t.Context(), sameMgrOffline, ch, []SourceSpec{{
					URL:          sourceURL,
					ValidateHops: seedOnlyValidator,
				}}, now)
				if got := sameMgrNetCalls.Load(); got != 0 {
					t.Fatalf("same-manager offline lookup (%s) made %d HTTP calls, want 0", tc.name, got)
				}
				if len(sameRes.Programs) == 0 || sameRes.Programs[0].Title != "Small" || !sameRes.Attempts[0].FromCache {
					t.Fatalf("same-manager offline lookup (%s) failed to recover prior disk guide: %+v", tc.name, sameRes)
				}

				fresh := NewManager(cacheDir, time.Hour)
				fresh.maxDiskBytes = 1024
				r3 := fresh.Lookup(t.Context(), offlineClient, ch, []SourceSpec{{
					URL:          sourceURL,
					ValidateHops: func(map[string]string) bool { return true },
				}}, now)
				if len(r3.Programs) == 0 || r3.Programs[0].Title != "Small" || !r3.Attempts[0].FromCache {
					t.Fatalf("prior disk guide was deleted by non-persistable oversized refresh (%s): %+v", tc.name, r3)
				}
			})
		}
	})

	t.Run("two_consecutive_canceled_warmup_owners_still_let_live_waiter_recover", func(t *testing.T) {
		now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
		xmlLive := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv><channel id="c1"><display-name>Primary</display-name></channel>` +
			`<programme start="20260103110000 +0000" stop="20260103130000 +0000" channel="c1"><title>DiskLive</title></programme></tv>`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlLive))
		}))
		t.Cleanup(srv.Close)

		cacheDir := t.TempDir()
		sourceURL := srv.URL + "/guide"
		hops := map[string]string{sourceURL: "http://proxy.example:8080"}
		ch := model.Channel{model.KeyTvgName: "Primary"}

		seeder := NewManager(cacheDir, time.Hour)
		if r := seeder.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{{
			URL:        sourceURL,
			NativeHops: func() map[string]string { return hops },
		}}, now); len(r.Programs) == 0 {
			t.Fatalf("seed disk guide failed: %+v", r.Attempts)
		}
		seeder.waitDiskWrites()

		m := NewManager(cacheDir, time.Hour)
		key := guideCacheKey(SourceSpec{URL: sourceURL})

		// First canceled warmup owner.
		owner1Paused := make(chan struct{})
		releaseOwner1 := make(chan struct{})
		owner1Ctx, owner1Cancel := context.WithCancel(t.Context())
		defer owner1Cancel()
		owner1Done := make(chan struct{})
		go func() {
			defer close(owner1Done)
			_, _, _ = m.warmFromDiskWithLive(owner1Ctx, SourceSpec{
				URL: sourceURL,
				ValidateHops: func(map[string]string) bool {
					close(owner1Paused)
					<-releaseOwner1
					owner1Cancel()
					return false
				},
			}, key, owner1Ctx, func() bool { return owner1Ctx.Err() == nil })
		}()
		<-owner1Paused

		// Start live waiter that joins owner1's warmup, then when owner1 completes
		// we intercept via a second canceled warmup owner before the waiter wins.
		waiterDone := make(chan bool, 1)
		go func() {
			e, ok, _ := m.warmFromDiskWithLive(t.Context(), SourceSpec{
				URL:          sourceURL,
				ValidateHops: func(map[string]string) bool { return true },
			}, key, t.Context(), func() bool { return true })
			waiterDone <- ok && e != nil
		}()

		deadline := time.Now().Add(2 * time.Second)
		joined1 := false
		for time.Now().Before(deadline) {
			m.mu.Lock()
			if w := m.warmups[key]; w != nil && w.waiters >= 2 {
				joined1 = true
			}
			m.mu.Unlock()
			if joined1 {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		if !joined1 {
			close(releaseOwner1)
			t.Fatal("live waiter never joined warmup #1")
		}

		// Install a second canceled warmup under m.warmups[key] before releasing
		// owner1: because runWarm only deletes m.warmups[key] if it still points
		// to warm1, the retrying live waiter deterministically joins warm2 next.
		owner2DoneCh := make(chan struct{})
		owner2Ctx, owner2Cancel := context.WithCancel(t.Context())
		defer owner2Cancel()
		warm2 := &guideWarm{
			done:                owner2DoneCh,
			cancel:              func() {},
			ownerCtx:            owner2Ctx,
			waiterChecks:        make(map[uint64]func() bool),
			ownerCanceledReject: true,
		}
		owner2Cancel()

		m.mu.Lock()
		m.warmups[key] = warm2
		m.mu.Unlock()
		close(releaseOwner1)
		<-owner1Done

		deadline2 := time.Now().Add(2 * time.Second)
		joined2 := false
		for time.Now().Before(deadline2) {
			m.mu.Lock()
			if warm2.waiters >= 1 {
				joined2 = true
			}
			m.mu.Unlock()
			if joined2 {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		m.mu.Lock()
		if m.warmups[key] == warm2 {
			delete(m.warmups, key)
		}
		m.mu.Unlock()
		close(owner2DoneCh)
		if !joined2 {
			t.Fatal("live waiter never joined warmup #2")
		}

		if ok := <-waiterDone; !ok {
			t.Fatal("live waiter reported disk miss after two consecutive canceled warmup owners, want hit")
		}
	})
}
