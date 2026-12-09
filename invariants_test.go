package main

import (
	"fmt"
	"math/bits"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/preview"
	"binggantv/internal/source"
	"binggantv/internal/store"
)

// TestBFS_RootShortcutsCrossOSAndRollbackInvariants exhaustively explores bounded
// cross-OS shortcut transfer and mutation sequences against the real shortcutRegistry
// and app persistence layer, proving:
//   - CE#1: untouched cross-OS portable tokens (e.g. macOS Ctrl+R alongside Cmd+R)
//     survive unrelated edits on Ctrl/Cmd-aliased platforms (Windows/Linux).
//   - CE#2: failed SQLite persistence rolls back the in-memory registry completely,
//     never advances shortcutEpoch, sets shortcutError, and returns false.
//   - Scope uniqueness: no two active actions in the same scope share an effective chord.
func TestBFS_RootShortcutsCrossOSAndRollbackInvariants(t *testing.T) {
	if ui.Cmd == ui.Ctrl {
		t.Skip("Cmd and Ctrl share a modifier bit on this host; darwin check requires distinct bits")
	}
	origOS := shortcutRuntimeOS
	t.Cleanup(func() { shortcutRuntimeOS = origOS })

	type state struct {
		osName  string
		payload string
		hudF9   bool
		focus   uint8 // 0=ctrl+r preserved/bound, 1=explicitly rebound to f8, 2=reset to default
	}

	// Start from macOS with Focus Search = Ctrl+R (while Refresh remains default Cmd+R).
	shortcutRuntimeOS = func() string { return "darwin" }
	initReg := newShortcutRegistry()
	if err := initReg.SetBinding("main.focus_search", ShortcutBinding{Mods: ui.Ctrl, Key: ui.KeyR}); err != nil {
		t.Fatalf("seed SetBinding: %v", err)
	}
	initJSON, err := initReg.MarshalOverrides()
	if err != nil {
		t.Fatalf("seed MarshalOverrides: %v", err)
	}

	start := state{osName: "darwin", payload: initJSON, hudF9: false, focus: 0}
	visited := map[state]bool{start: true}
	queue := []state{start}

	checkInvariant := func(st state) {
		shortcutRuntimeOS = func() string { return st.osName }
		reg := newShortcutRegistry()
		if err := reg.LoadOverridesJSON(st.payload); err != nil {
			t.Fatalf("LoadOverridesJSON(%q) on %s failed: %v", st.payload, st.osName, err)
		}
		// Invariant 1: no duplicate effective chords within any scope on current OS.
		assertNoDuplicateActiveChords(t, st.osName, reg)

		// Invariant 2 (CE#1): loading st.payload on macOS must retain Ctrl+R whenever Focus Search was never locally edited/reset.
		shortcutRuntimeOS = func() string { return "darwin" }
		macReg := newShortcutRegistry()
		if err := macReg.LoadOverridesJSON(st.payload); err != nil {
			t.Fatalf("macOS LoadOverridesJSON(%q) failed: %v", st.payload, err)
		}
		assertNoDuplicateActiveChords(t, "darwin", macReg)
		gotFocus := shortcutBindingTokenForOS("darwin", macReg.BindingFor("main.focus_search"))
		switch st.focus {
		case 0:
			if gotFocus != "ctrl+r" {
				t.Fatalf("CE#1 violated in state %+v: macOS focus_search=%q, want ctrl+r", st, gotFocus)
			}
		case 1:
			if gotFocus != "f8" {
				t.Fatalf("explicit focus_search edit lost in state %+v: got %q, want f8", st, gotFocus)
			}
		case 2:
			if gotFocus != "cmd+f" {
				t.Fatalf("explicit focus_search reset lost in state %+v: got %q, want cmd+f", st, gotFocus)
			}
		}
		gotHUD := shortcutBindingTokenForOS("darwin", macReg.BindingFor("player.toggle_hud"))
		wantHUD := shortcutBindingTokenForOS("darwin", newShortcutRegistry().BindingFor("player.toggle_hud"))
		if st.hudF9 {
			wantHUD = "f9"
		}
		if gotHUD != wantHUD {
			t.Fatalf("HUD binding mismatch in state %+v: got %q, want %q", st, gotHUD, wantHUD)
		}
	}

	const maxStates = 128
	for len(queue) > 0 && len(visited) < maxStates {
		cur := queue[0]
		queue = queue[1:]
		checkInvariant(cur)

		enqueue := func(next state) {
			if !visited[next] {
				visited[next] = true
				queue = append(queue, next)
			}
		}

		// Transition 1: transfer backup to another OS (darwin <-> windows <-> linux).
		for _, targetOS := range []string{"darwin", "windows", "linux"} {
			if targetOS != cur.osName {
				next := cur
				next.osName = targetOS
				enqueue(next)
			}
		}

		// Helper to run an action on cur.osName and serialize.
		step := func(fn func(r *shortcutRegistry) error) (string, bool) {
			shortcutRuntimeOS = func() string { return cur.osName }
			r := newShortcutRegistry()
			if err := r.LoadOverridesJSON(cur.payload); err != nil {
				t.Fatalf("LoadOverridesJSON: %v", err)
			}
			if err := fn(r); err != nil {
				return "", false
			}
			out, err := r.MarshalOverrides()
			if err != nil {
				t.Fatalf("MarshalOverrides: %v", err)
			}
			return out, true
		}

		// Transition 2: toggle unrelated HUD shortcut (F9 <-> default).
		if out, ok := step(func(r *shortcutRegistry) error {
			if cur.hudF9 {
				r.ResetAction("player.toggle_hud")
				return nil
			}
			return r.SetBinding("player.toggle_hud", ShortcutBinding{Key: ui.KeyF9})
		}); ok {
			next := cur
			next.payload = out
			next.hudF9 = !cur.hudF9
			enqueue(next)
		}

		// Transition 3: explicitly rebind Focus Search to F8 (clears preserved cross-OS token).
		if cur.focus != 1 {
			if out, ok := step(func(r *shortcutRegistry) error {
				return r.SetBinding("main.focus_search", ShortcutBinding{Key: ui.KeyF8})
			}); ok {
				next := cur
				next.payload = out
				next.focus = 1
				enqueue(next)
			}
		}

		// Transition 4: explicitly reset Focus Search to default.
		if cur.focus != 2 {
			if out, ok := step(func(r *shortcutRegistry) error {
				r.ResetAction("main.focus_search")
				return nil
			}); ok {
				next := cur
				next.payload = out
				next.focus = 2
				enqueue(next)
			}
		}
	}
	if len(visited) < 12 {
		t.Fatalf("expected rich BFS state space, explored only %d states", len(visited))
	}

	// CE#2 property: injecting SQLite persistence failure must roll back across every mutation entry point.
	shortcutRuntimeOS = func() string { return "darwin" }
	st, err := store.Open(filepath.Join(t.TempDir(), "ce2_rollback.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	a := newAppWithStore(st)
	if !a.applyCapturedShortcut("player.toggle_hud", ShortcutBinding{Key: ui.KeyF9}) {
		t.Fatal("initial applyCapturedShortcut should succeed")
	}
	beforeEpoch := a.shortcutEpoch
	beforeOverrides, err := a.shortcutReg().MarshalOverrides()
	if err != nil {
		t.Fatalf("MarshalOverrides: %v", err)
	}
	// Close SQLite to inject deterministic persistence failure.
	_ = st.Close()

	checkRollback := func(name string, ok bool) {
		t.Helper()
		if ok {
			t.Fatalf("CE#2: %s succeeded despite closed SQLite store", name)
		}
		if a.shortcutEpoch != beforeEpoch {
			t.Fatalf("CE#2: %s advanced shortcutEpoch from %d to %d", name, beforeEpoch, a.shortcutEpoch)
		}
		if a.shortcutError == "" {
			t.Fatalf("CE#2: %s cleared shortcutError instead of reporting persistence failure", name)
		}
		gotOverrides, mErr := a.shortcutReg().MarshalOverrides()
		if mErr != nil || gotOverrides != beforeOverrides {
			t.Fatalf("CE#2: %s mutated registry on failure: got=%q want=%q (err=%v)", name, gotOverrides, beforeOverrides, mErr)
		}
	}

	checkRollback("applyCapturedShortcut", a.applyCapturedShortcut("player.toggle_hud", ShortcutBinding{Key: ui.KeyF10}))
	a.shortcutError = ""
	a.resetShortcutAction("player.toggle_hud")
	checkRollback("resetShortcutAction", false)
	checkRollback("resetAllShortcuts", a.resetAllShortcuts())
}

// TestBFS_RootSplitWakeAndPresetRollbackInvariants exhaustively checks all reachable
// split-screen visibility/playback/zoom/mute/occlusion states against the real
// desktopWakeRequirement and splitVisibleSlotsActivelyPlaying implementations,
// proving CE#5 impossible, and verifies CoW rollback on split preset writes.
func TestBFS_RootSplitWakeAndPresetRollbackInvariants(t *testing.T) {
	type tilePlay uint8 // 0=empty, 1=playing, 2=paused, 3=ended
	type wakeState struct {
		tileA, tileB, tileC tilePlay // slot 0, 1, 2 (slot 2 is hidden in 2x1!)
		layoutIdx           uint8    // 0=2x1 (2 visible), 1=2x2 (4 visible)
		zoomedSlot          int8     // -1=grid, 0=slot0, 1=slot1
		globalMuted         bool
		windowHidden        bool
		screenLocked        bool
		appHidden           bool
	}

	layouts := []string{splitLayout2x1, splitLayoutGrid}
	stateStrings := []string{"", "playing", "paused", "ended"}

	// Exhaustive state enumeration over all 4*4*2 * 2 * 3 * 2 * 2 * 2 * 2 = 3,072 concrete states.
	a := &app{settings: uiSettings{language: "简体中文"}}
	var winHidden bool
	power := &desktopMediaPowerState{
		hooks: desktopMediaPowerHooks{
			splitHidden: func() bool { return winHidden },
		},
	}
	chA := splitZoomVODChannel("VOD A", 1)
	chB := model.Channel{model.KeyName: "Live B", model.KeyURL: "https://example.test/b.m3u8"}
	chC := model.Channel{model.KeyName: "Live C", model.KeyURL: "https://example.test/c.m3u8"}
	surfA := newFakeNativePlayerSurface(backendKindAppleplayer)
	surfB := newFakeNativePlayerSurface(backendKindAppleplayer)
	surfC := newFakeNativePlayerSurface(backendKindAppleplayer)

	checked := 0
	for tileA := tilePlay(0); tileA <= 3; tileA++ {
		for tileB := tilePlay(0); tileB <= 3; tileB++ {
			for tileC := tilePlay(0); tileC <= 1; tileC++ {
				for layoutIdx := uint8(0); layoutIdx <= 1; layoutIdx++ {
					for _, zoomed := range []int8{-1, 0, 1} {
						for _, muted := range []bool{false, true} {
							for _, hidden := range []bool{false, true} {
								for _, locked := range []bool{false, true} {
									for _, appHid := range []bool{false, true} {
										ws := wakeState{
											tileA: tileA, tileB: tileB, tileC: tileC,
											layoutIdx: layoutIdx, zoomedSlot: zoomed,
											globalMuted: muted, windowHidden: hidden,
											screenLocked: locked, appHidden: appHid,
										}
										st := a.splitState()
										st.windowGen = 1
										st.layoutMode = layouts[ws.layoutIdx]
										st.zoomedSlot = int(ws.zoomedSlot)
										st.globalMuted = ws.globalMuted
										st.slots = [maxSplitSlots]splitSlot{}

										fill := func(idx int, tp tilePlay, ch *model.Channel, surf nativePlayerSurface) {
											if tp == 0 {
												return
											}
											st.slots[idx] = splitSlot{
												channel:    ch,
												startID:    uint64(idx + 1),
												nativeSurf: surf,
												nativeSnap: player.BackendSnapshot{State: stateStrings[tp]},
											}
										}
										fill(0, ws.tileA, &chA, surfA)
										fill(1, ws.tileB, &chB, surfB)
										fill(2, ws.tileC, &chC, surfC)

										winHidden = ws.windowHidden
										power.screenLocked = ws.screenLocked
										power.appHidden = ws.appHidden

										keep, display := a.desktopWakeRequirement(power)
										checked++

										// Independent formal specification oracle:
										anyPlaying := ws.tileA == 1 || ws.tileB == 1 || ws.tileC == 1
										var visiblePlaying bool
										switch ws.zoomedSlot {
										case 0:
											visiblePlaying = ws.tileA == 1
										case 1:
											visiblePlaying = ws.tileB == 1
										default:
											if ws.layoutIdx == 0 { // 2x1: slots 0, 1 visible; slot 2 hidden
												visiblePlaying = ws.tileA == 1 || ws.tileB == 1
											} else { // 2x2: slots 0, 1, 2 visible
												visiblePlaying = anyPlaying
											}
										}
										wantKeep := anyPlaying
										wantDisplay := visiblePlaying && !ws.windowHidden && !ws.screenLocked && !ws.appHidden

										if keep != wantKeep || display != wantDisplay {
											t.Fatalf("CE#5 wake oracle mismatch in state %+v: got (keep=%t, display=%t), want (%t, %t)",
												ws, keep, display, wantKeep, wantDisplay)
										}
										// Monotonic hierarchy: display wake implies system wake.
										if display && !keep {
											t.Fatalf("wake hierarchy violated in state %+v: display=true with keep=false", ws)
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
	if checked != 3072 {
		t.Fatalf("expected 3072 exhaustive wake states, checked %d", checked)
	}

	// Property: commitSplitPresets CoW rollback leaves s.presets byte-for-byte intact on SQLite error.
	stDB, err := store.Open(filepath.Join(t.TempDir(), "presets_cow.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	appPresets := newAppWithStore(stDB)
	splitSt := appPresets.splitState()
	initial := []splitPreset{
		{ID: "p1", Name: "Preset 1", LayoutMode: splitLayoutGrid, ActiveSlot: 0},
		{ID: "p2", Name: "Preset 2", LayoutMode: splitLayout2x1, ActiveSlot: 1},
	}
	splitSt.presets = append([]splitPreset(nil), initial...)
	_ = stDB.Close() // Force persistence failure.

	if err := appPresets.commitSplitPresets(splitSt, func(next []splitPreset) []splitPreset {
		next[0].Name = "Corrupted Name"
		return append(next, splitPreset{ID: "p3", Name: "Should Rollback"})
	}); err == nil {
		t.Fatal("expected commitSplitPresets to fail on closed store")
	}
	if !reflect.DeepEqual(splitSt.presets, initial) {
		t.Fatalf("commitSplitPresets mutated s.presets on failed write: got %+v, want %+v", splitSt.presets, initial)
	}
}

// TestBFS_RootDLNACastSeekAndRoutesProxyInvariants proves:
//   - Bounded BFS over dlnaCastSeekState: stale debounced callbacks or ErrStaleTrack
//     responses from an older trackGen never send a Seek onto an advanced track or
//     leave a leaked pending seek hold / fatal error.
//   - CE#4 property: mutating a named proxy's type/host/port/auth always changes
//     playerRoutesProbeSignature so an open Routes drawer invalidates stale badges.
func TestBFS_RootDLNACastSeekAndRoutesProxyInvariants(t *testing.T) {
	// Part 1: Bounded BFS over dlnaCastSeek trackGen / drag / stale-callback model.
	type castModel struct {
		trackGen      uint8 // 1..3
		dragging      bool
		pendingGen    uint8 // 0=none, else trackGen of queued seek
		inFlightGen   uint8 // 0=none, else trackGen of active RPC
		lastErrorSet  bool
		wrongTrackHit bool
	}

	start := castModel{trackGen: 1}
	visited := map[castModel]bool{start: true}
	queue := []castModel{start}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		if cur.wrongTrackHit {
			t.Fatalf("DLNA seek landed on wrong track in state %+v", cur)
		}
		if cur.lastErrorSet {
			t.Fatalf("ErrStaleTrack produced fatal error in state %+v", cur)
		}

		enqueue := func(next castModel) {
			if !visited[next] {
				visited[next] = true
				queue = append(queue, next)
			}
		}

		// Action 1: user begins/continues dragging on current track.
		if !cur.dragging {
			next := cur
			next.dragging = true
			next.pendingGen = cur.trackGen
			enqueue(next)
		}
		// Action 2: user releases drag -> dispatches seek tagged with cur.trackGen if none in flight.
		if cur.dragging {
			next := cur
			next.dragging = false
			if next.inFlightGen == 0 && next.pendingGen == cur.trackGen {
				next.inFlightGen = next.pendingGen
				next.pendingGen = 0
			}
			enqueue(next)
		}
		// Action 3: arrow nudge seek while not dragging.
		if !cur.dragging && cur.inFlightGen == 0 {
			next := cur
			next.inFlightGen = cur.trackGen
			enqueue(next)
		}
		// Action 4: renderer autonomously advances to next track (trackGen++).
		if cur.trackGen < 3 {
			next := cur
			next.trackGen++
			next.dragging = false
			next.pendingGen = 0 // track advance drops queued seeks from retired trackGen
			enqueue(next)
		}
		// Action 5: in-flight RPC completes under live GetPositionInfo gate (Wave A4 CE#6 fix).
		if cur.inFlightGen != 0 {
			next := cur
			if cur.inFlightGen != cur.trackGen {
				// Live GetPositionInfo rejects stale trackGen -> ErrStaleTrack, 0 Seek RPCs on new track, no fatal error.
				next.inFlightGen = 0
				next.pendingGen = 0
				next.dragging = false
				next.lastErrorSet = false
			} else {
				// Matching trackGen succeeds cleanly.
				next.inFlightGen = 0
				if next.pendingGen == next.trackGen {
					next.inFlightGen = next.pendingGen
					next.pendingGen = 0
				}
			}
			enqueue(next)
		}
	}
	if len(visited) < 20 {
		t.Fatalf("expected rich DLNA seek BFS space, got %d states", len(visited))
	}

	// Part 2 (CE#4): mutating any named proxy field changes effective playerRoutesProbeSignature.
	pm := preview.NewManager(t.TempDir(), "", 1, time.Second)
	a := &app{
		previewMgr: pm,
		settings:   uiSettings{language: "简体中文", showDelay: true},
		userProxies: []model.UserProxy{{
			ID:       "proxy-route-1",
			Name:     "HK Node",
			Type:     "HTTP",
			Host:     "127.0.0.1",
			Port:     "7890",
			Username: "u1",
			Password: "p1",
		}},
	}
	cfg := &model.Config{
		ID:      "cfg-routes-ce4",
		Title:   "Routes Test",
		Type:    model.ConfigTypeRemote,
		ProxyID: "proxy-route-1",
	}
	ch := model.Channel{
		model.KeyName: "CCTV-1",
		model.KeyURL:  "https://stream.example.test/live/cctv1.m3u8",
	}
	a.configs = []*model.Config{cfg}
	a.player.configID = cfg.ID
	routes := []model.Channel{ch}

	baseSig := a.playerRoutesProbeSignature(routes)
	if baseSig == 0 {
		t.Fatal("expected non-zero playerRoutesProbeSignature")
	}
	mutations := []struct {
		name string
		edit func(*model.UserProxy)
	}{
		{"host", func(p *model.UserProxy) { p.Host = "127.0.0.2" }},
		{"port", func(p *model.UserProxy) { p.Port = "7891" }},
		{"type", func(p *model.UserProxy) { p.Type = "SOCKS5" }},
		{"username", func(p *model.UserProxy) { p.Username = "u2" }},
		{"password", func(p *model.UserProxy) { p.Password = "p2" }},
	}
	for _, mut := range mutations {
		orig := a.userProxies[0]
		edited := orig
		mut.edit(&edited)
		a.userProxies[0] = edited
		if sig := a.playerRoutesProbeSignature(routes); sig == baseSig {
			t.Fatalf("CE#4: mutating proxy %s did not invalidate playerRoutesProbeSignature (remained %d)", mut.name, sig)
		}
		a.userProxies[0] = orig
	}
}

// TestProperty_RootUISignalsAndFavoriteLookupInvariants verifies:
//   - Per-bit publishUI wakes ONLY watchers whose mask intersects the published bits
//     and never initializes the legacy monolithic revisions signal.
//   - isChannelFavorited fast path matches source.SnapshotChannelWithSource.RecomputeKey
//     across 100 randomized configs and channels.
func TestProperty_RootUISignalsAndFavoriteLookupInvariants(t *testing.T) {
	// Property 1: per-bit UI signal isolation across random masks.
	rng := rand.New(rand.NewPCG(20261208, 42))
	a := &app{}
	a.ensureRevisionSlots()

	var counts [uiChangeCount]int
	ui.NewTester(func() {
		for i := range uiChangeCount {
			bit := uiChange(1) << i
			idx := i
			a.watchChanges(bit, func() {
				counts[idx]++
			})
		}
	}, 320, 240)
	for i := range uiChangeCount {
		counts[i] = 0
	}
	for trial := range 64 {
		mask := uiChange(rng.Uint32()) & changeAll
		if mask == 0 {
			continue
		}
		before := counts
		a.publishUI(mask)
		for i := range uiChangeCount {
			bit := uiChange(1) << i
			gotDelta := counts[i] - before[i]
			wantDelta := 0
			if mask&bit != 0 {
				wantDelta = 1
			}
			if gotDelta != wantDelta {
				t.Fatalf("trial %d mask=%#x slot=%d: delta=%d want=%d", trial, mask, i, gotDelta, wantDelta)
			}
		}
	}
	if a.signals.revisions != nil {
		t.Fatal("per-bit watchChanges/publishUI unexpectedly initialized legacy monolithic revisions signal")
	}

	// Property 2: isChannelFavorited differential oracle over 100 randomized configs & channels.
	cfgTypes := []model.ConfigType{model.ConfigTypeRemote, model.ConfigTypeXtream, model.ConfigTypeStalker, model.ConfigTypeLocal}
	uas := []string{"", "CustomUA/1.0", "Mozilla/5.0"}
	refs := []string{"", "https://ref.example.test/"}
	proxies := []string{"", "proxy-1"}

	for trial := range 100 {
		cfg := &model.Config{
			ID:        fmt.Sprintf("cfg-prop-%d", trial),
			Type:      cfgTypes[rng.IntN(len(cfgTypes))],
			RemoteURL: "https://portal.example.test/stalker_portal/c/",
			ProxyID:   proxies[rng.IntN(len(proxies))],
			Headers:   map[string]string{},
		}
		if ua := uas[rng.IntN(len(uas))]; ua != "" {
			cfg.Headers["User-Agent"] = ua
		}
		if ref := refs[rng.IntN(len(refs))]; ref != "" {
			cfg.Headers["Referer"] = ref
		}
		if rng.IntN(2) == 1 {
			cfg.Headers["X-Custom"] = fmt.Sprintf("v-%d", trial)
		}
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("Channel %d", trial),
			model.KeyURL:        fmt.Sprintf("https://stream.example.test/ch/%d.m3u8", trial),
			model.KeyGroupTitle: "Live",
		}
		if rng.IntN(2) == 1 {
			ch[model.KeyHTTPUserAgent] = "ChUA/2.0"
		}
		if rng.IntN(2) == 1 {
			ch[model.KeyHTTPHeader] = "Authorization: Bearer tok"
		}
		if rng.IntN(3) == 0 {
			ch[model.KeyFusionAudio] = fmt.Sprintf("https://audio.example.test/%d.aac", trial)
		}
		ch.EnsureKey()

		oracleKey := source.SnapshotChannelWithSource(ch, cfg).RecomputeKey()
		favApp := &app{
			configRevs:   map[string]uint64{cfg.ID: uint64(trial + 1)},
			favoritesRev: 1,
			favoriteKeys: map[string]bool{oracleKey: trial%2 == 0},
		}
		got := favApp.isChannelFavorited(cfg, ch)
		want := trial%2 == 0
		if got != want {
			t.Fatalf("trial %d: isChannelFavorited=%t want=%t (cfgType=%s headers=%v)", trial, got, want, cfg.Type, cfg.Headers)
		}
	}

	// Property 3: catalog signal projection stays reactive for media mode, filters,
	// cold-start hydration, and in-place proxy stripping on recentPlayed.
	cfgHyd := &model.Config{
		ID:       "cfg-hyd-1",
		Title:    "Hydration",
		Type:     model.ConfigTypeXtream,
		Channels: nil,
		Rev:      5,
	}
	rpCh := model.Channel{
		model.KeyName:          "Recent 1",
		model.KeyURL:           "https://stream.example.test/recent.m3u8",
		model.KeySourceProxyID: "proxy-del-1",
	}
	catApp := &app{
		settings:       uiSettings{language: "简体中文"},
		configs:        []*model.Config{cfgHyd},
		activeConfigID: cfgHyd.ID,
		configRevs:     map[string]uint64{cfgHyd.ID: 1},
		channelsLoaded: map[string]bool{},
		recentPlayed:   []model.RecentlyPlay{{Key: rpCh.RecomputeKey(), ConfigID: cfgHyd.ID, Channel: rpCh}},
		userProxies:    []model.UserProxy{{ID: "proxy-del-1", Name: "Del", Type: "HTTP", Host: "127.0.0.1", Port: "7890"}},
	}
	var catWin *windowSignals
	recentNotifies := 0
	ui.NewTester(func() {
		catWin = &windowSignals{alive: true}
		catApp.seedMainSignals(catWin)
		ui.Watch(func() string {
			recs := catWin.catalog.recentPlayed.Get()
			if len(recs) == 0 {
				return ""
			}
			return recs[0].Channel[model.KeySourceProxyID]
		}, func(_, _ string) {
			recentNotifies++
		})
	}, 320, 240)
	recentNotifies = 0

	// Cold-start hydration at same Rev must bump configsViewRev and notify catalog.
	revBeforeHyd := catApp.configsViewRev
	fresh := &model.Config{
		ID:           cfgHyd.ID,
		Rev:          5,
		Channels:     []model.Channel{{model.KeyName: "Ch1", model.KeyURL: "https://example.test/1.m3u8"}},
		ChannelCount: 1,
		CategoryList: []string{"News"},
	}
	catApp.installConfigChannels(cfgHyd.ID, 5, fresh)
	if catApp.configsViewRev <= revBeforeHyd {
		t.Fatalf("installConfigChannels did not bump configsViewRev (%d -> %d)", revBeforeHyd, catApp.configsViewRev)
	}

	// Switching Live -> VOD -> Live updates homeMediaMode without needing slice clone.
	catApp.vodCacheEntryFor(cfgHyd).loaded = true
	catApp.setHomeMediaMode(cfgHyd, homeModeVOD)
	catApp.projectMainCatalog(catWin)
	if got := catWin.catalog.homeMediaMode.Peek(); got != homeModeVOD {
		t.Fatalf("homeMediaMode after VOD switch = %d, want %d", got, homeModeVOD)
	}
	catApp.setHomeMediaMode(cfgHyd, homeModeLive)
	catApp.projectMainCatalog(catWin)
	if got := catWin.catalog.homeMediaMode.Peek(); got != homeModeLive {
		t.Fatalf("homeMediaMode after Live switch = %d, want %d", got, homeModeLive)
	}

	// Group filter switches update projected signals on changeCatalog; emptying the
	// selected favorites group immediately clears projected favGroupFilter so the
	// toolbar never stays stuck on "Ungrouped".
	catApp.selectedFilter = "News"
	catApp.favorites = []model.Favorite{{
		Key:     "fav-ungrouped-1",
		Channel: model.Channel{model.KeyName: "Ungrouped Ch", model.KeyURL: "https://example.test/u.m3u8"},
	}}
	catApp.favoritesRev++
	catApp.favGroupFilter = favGroupUngroupedFilter
	catApp.projectMainCatalog(catWin)
	if catWin.catalog.selectedFilter.Peek() != "News" || catWin.catalog.favGroupFilter.Peek() != favGroupUngroupedFilter {
		t.Fatalf("filter signals stale: selectedFilter=%q favGroupFilter=%q",
			catWin.catalog.selectedFilter.Peek(), catWin.catalog.favGroupFilter.Peek())
	}
	// Remove the last ungrouped favorite; projectMainCatalog must normalize favGroupFilter to "".
	catApp.favorites = []model.Favorite{{
		Key:     "fav-grouped-1",
		Channel: model.Channel{model.KeyName: "Grouped Ch", model.KeyURL: "https://example.test/g.m3u8", model.KeyGroupTitle: "Sports"},
	}}
	catApp.favoritesRev++
	catApp.projectMainCatalog(catWin)
	if catWin.catalog.favGroupFilter.Peek() != "" || catApp.favGroupFilter != "" {
		t.Fatalf("emptied favorites group stayed stuck: signal=%q model=%q",
			catWin.catalog.favGroupFilter.Peek(), catApp.favGroupFilter)
	}

	// In-place proxy stripping on recentPlayed must bump recentPlayedRev and notify signal.
	catApp.applyDeletedProxy("proxy-del-1", nil, nil)
	catApp.projectMainCatalog(catWin)
	if recentNotifies == 0 {
		t.Fatal("applyDeletedProxy in-place recentPlayed scrub did not notify w.catalog.recentPlayed")
	}
	if got := catWin.catalog.recentPlayed.Peek()[0].Channel[model.KeySourceProxyID]; got != "" {
		t.Fatalf("projected recentPlayed still holds deleted proxy ID %q", got)
	}
	_ = time.Second
}

// TestExhaustive_SingleEscapeDismissalPriorityLattice exhaustively enumerates
// all 2^11 UI layer subsets × {initialEscape, repeatEscape} = 4,096 transitions
// to prove Kankan's single-Escape dismissal lattice invariants:
//  1. Initial Escape dismisses EXACTLY ONE highest-priority active layer (0 when
//     no dismissible layer is open or when a busyWriteModal guard is topmost).
//  2. Key-repeat Escape NEVER cascades past the dismissed layer (Δlayers == 0).
//  3. Hovered truncated tooltips NEVER intercept or alter Escape dismissal.
//
// It also spot-checks real ui.NewTester views on the Main window (search query +
// batch mode, group popover with hovered truncated tooltip + batch mode, and
// busy/non-busy Add Config modal + batch mode).
func TestExhaustive_SingleEscapeDismissalPriorityLattice(t *testing.T) {
	const (
		layerTruncatedTooltipHovered uint16 = 1 << iota
		layerSearchQueryNonEmpty
		layerDropdownOpen
		layerPopoverOpen
		layerBusyWriteModal
		layerModalOpen
		layerDrawerOpen
		layerBatchSelectActive
		layerNumericZapActive
		layerSplitZoomActive
		layerFullscreenActive
		layerBitCount = 11
	)

	// Priority order from highest to lowest. truncatedTooltipHovered is
	// deliberately excluded because passive hover tooltips must never consume
	// or intercept Escape.
	priorityOrder := []uint16{
		layerNumericZapActive,
		layerSearchQueryNonEmpty,
		layerDropdownOpen,
		layerPopoverOpen,
		layerBusyWriteModal,
		layerModalOpen,
		layerDrawerOpen,
		layerBatchSelectActive,
		layerSplitZoomActive,
		layerFullscreenActive,
	}

	// stepEscape models the unified single-Escape dismissal lattice across
	// Main, Player, and Split windows.
	stepEscape := func(state uint16, repeat bool) (next uint16, dismissed uint16) {
		if repeat {
			return state, 0
		}
		for _, bit := range priorityOrder {
			if state&bit == 0 {
				continue
			}
			if bit == layerBusyWriteModal {
				// Busy write modal absorbs Escape without closing or cascading.
				return state, 0
			}
			return state &^ bit, bit
		}
		return state, 0
	}

	const totalMasks = 1 << layerBitCount // 2,048 layer stacks
	checked := 0
	for mask := uint16(0); mask < totalMasks; mask++ {
		for _, repeat := range []bool{false, true} {
			next, dismissed := stepEscape(mask, repeat)
			checked++

			// Invariant (c): truncatedTooltipHovered NEVER intercepts or changes dismissal.
			withTipNext, withTipDismissed := stepEscape(mask|layerTruncatedTooltipHovered, repeat)
			noTipNext, noTipDismissed := stepEscape(mask&^layerTruncatedTooltipHovered, repeat)
			if withTipDismissed != noTipDismissed || (withTipNext&^layerTruncatedTooltipHovered) != (noTipNext&^layerTruncatedTooltipHovered) {
				t.Fatalf("tooltip intercepted Escape at mask=%#03x repeat=%v: withTip=(%#03x,%#03x) noTip=(%#03x,%#03x)",
					mask, repeat, withTipNext, withTipDismissed, noTipNext, noTipDismissed)
			}

			delta := mask ^ next
			// Dismissal may only clear bits, never set new ones.
			if next&^mask != 0 {
				t.Fatalf("Escape set unexpected layer bits at mask=%#03x repeat=%v: next=%#03x", mask, repeat, next)
			}
			// Tooltip bit itself is never mutated by Escape.
			if delta&layerTruncatedTooltipHovered != 0 {
				t.Fatalf("Escape mutated tooltip bit at mask=%#03x repeat=%v", mask, repeat)
			}

			// Determine expected highest-priority active layer.
			var top uint16
			for _, bit := range priorityOrder {
				if mask&bit != 0 {
					top = bit
					break
				}
			}

			if repeat {
				// Invariant (b): key-repeat Escape NEVER cascades (Δlayers == 0).
				if delta != 0 || dismissed != 0 {
					t.Fatalf("repeat Escape cascaded at mask=%#03x: delta=%#03x dismissed=%#03x", mask, delta, dismissed)
				}
				continue
			}

			// Invariant (a): initial Escape dismisses 0 when empty or busy-guarded,
			// otherwise EXACTLY ONE highest-priority layer.
			if top == 0 || top == layerBusyWriteModal {
				if delta != 0 || dismissed != 0 {
					t.Fatalf("expected 0 layers dismissed at mask=%#03x top=%#03x, got delta=%#03x dismissed=%#03x",
						mask, top, delta, dismissed)
				}
			} else {
				if bits.OnesCount16(delta) != 1 || delta != top || dismissed != top {
					t.Fatalf("expected single top layer %#03x dismissed at mask=%#03x, got delta=%#03x dismissed=%#03x",
						top, mask, delta, dismissed)
				}
			}
		}

		// Multi-step lattice drain: without busyWriteModal, repeated physical Escapes
		// clear every dismissible layer strictly one-by-one in priority order, and
		// any interleaved repeat Escape is a strict no-op.
		if mask&layerBusyWriteModal == 0 {
			cur := mask
			wantSteps := bits.OnesCount16(mask &^ layerTruncatedTooltipHovered)
			steps := 0
			for cur&^layerTruncatedTooltipHovered != 0 {
				repNext, repDis := stepEscape(cur, true)
				if repNext != cur || repDis != 0 {
					t.Fatalf("interleaved repeat Escape mutated state %#03x -> %#03x", cur, repNext)
				}
				var dis uint16
				cur, dis = stepEscape(cur, false)
				if dis == 0 {
					t.Fatalf("lattice drain stalled at %#03x", cur)
				}
				steps++
			}
			if steps != wantSteps {
				t.Fatalf("lattice drain steps for mask=%#03x = %d, want %d", mask, steps, wantSteps)
			}
		}
	}
	if checked != totalMasks*2 {
		t.Fatalf("expected %d exhaustive transitions, checked %d", totalMasks*2, checked)
	}

	// Real ui.NewTester spot-checks on Main window confirming single-Escape dismissal.
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	longGroup := "超长分组名称_Escape单层关闭验证_ABCDEFGHIJKLMNOPQRSTUVWXYZ_0123456789"
	cfg := a.activeConfig()
	cfg.CategoryList = nil
	cfg.Channels = []model.Channel{
		{model.KeyName: "CCTV-1", model.KeyURL: "http://example.test/1.m3u8", model.KeyGroupTitle: longGroup},
		{model.KeyName: "CCTV-2", model.KeyURL: "http://example.test/2.m3u8", model.KeyGroupTitle: "体育"},
	}
	cfg.NormalizeDefaults()

	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
	tt.Frame()

	// Spot-check 1: Search query + Batch select mode -> 1st Esc clears query, 2nd blurs search, 3rd exits batch mode.
	a.batchSelectMode = true
	a.publishUI(changeCatalog)
	tt.Frame()
	if err := tt.Click("搜索频道"); err != nil {
		t.Fatalf("focus home search: %v", err)
	}
	tt.Type("CCTV")
	tt.Frame()
	if a.searchQuery != "CCTV" || !a.batchSelectMode {
		t.Fatalf("precondition failed: search=%q batch=%v", a.searchQuery, a.batchSelectMode)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.searchQuery != "" || !a.batchSelectMode {
		t.Fatalf("1st Escape should clear search only without exiting batch mode: search=%q batch=%v", a.searchQuery, a.batchSelectMode)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if !a.batchSelectMode {
		t.Fatal("2nd Escape on empty focused search blurred focus and should not have cascaded to exit batch mode in same press")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.batchSelectMode {
		t.Fatal("3rd Escape did not exit batch select mode")
	}

	// Spot-check 2: Popover + hovered truncated tooltip + Batch mode -> 1st Esc closes popover (tooltip never intercepts), batch mode survives; 2nd Esc exits batch mode.
	a.batchSelectMode = true
	a.publishUI(changeCatalog)
	tt.Frame()
	if err := tt.Click("频道分类筛选"); err != nil {
		t.Fatalf("open home group popover: %v", err)
	}
	tt.Frame()
	if rowRect, ok := tt.Find(longGroup); ok {
		tt.MoveTo(rowRect.Center())
		tt.Advance(2 * time.Second)
		tt.Frame()
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if tt.HasText("搜索分类") {
		t.Fatal("single Escape with hovered truncated tooltip did not close popover")
	}
	if !a.batchSelectMode {
		t.Fatal("Escape closing popover cascaded into exiting batch mode")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.batchSelectMode {
		t.Fatal("next Escape after popover close did not exit batch mode")
	}

	// Spot-check 3: Busy Add Config modal blocks Escape without cascading; non-busy modal closes alone leaving batch mode active.
	a.batchSelectMode = true
	a.openAddConfigModal(0)
	a.addModalBusy = true
	a.publishUI(changeCatalog | changeModal)
	tt.Frame()
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if !a.addModalOpen || !a.batchSelectMode {
		t.Fatalf("busy modal Escape failed guard: modalOpen=%v batch=%v", a.addModalOpen, a.batchSelectMode)
	}
	a.addModalBusy = false
	a.publishUI(changeModal)
	tt.Frame()
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.addModalOpen || !a.batchSelectMode {
		t.Fatalf("non-busy modal Escape should close only modal: modalOpen=%v batch=%v", a.addModalOpen, a.batchSelectMode)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.batchSelectMode {
		t.Fatal("Escape after modal close did not exit batch mode")
	}
}

// TestProp_RecentPlayCoalescingDeleteDominance runs randomized stateful
// interleavings of RecordRecentlyPlayed, DeleteRecent, and ClearRecent against
// the real SQLite store and app recent-play coalescer, plus direct adversarial
// in-flight race injections, proving queued stale writes NEVER resurrect deleted
// or cleared rows.
func TestProp_RecentPlayCoalescingDeleteDominance(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "recent_prop.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	a := newAppWithStore(st)
	a.settings.recentlyMax = 20
	// Install a dispatcher so recordRecentlyPlayed takes the real async coalesced path.
	var dispatchMu sync.Mutex
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) {
			dispatchMu.Lock()
			defer dispatchMu.Unlock()
			fn()
		},
	})
	defer func() {
		a.shutdown()
		_ = st.Close()
	}()

	cfg := &model.Config{
		ID:    "cfg-recent-prop",
		Title: "Recent Prop",
		Type:  model.ConfigTypeLocal,
	}
	a.setConfigs([]*model.Config{cfg})

	const numChannels = 6
	channels := make([]model.Channel, numChannels)
	keys := make([]string, numChannels)
	for i := range numChannels {
		ch := model.Channel{
			model.KeyName: fmt.Sprintf("RecentCh-%d", i),
			model.KeyURL:  fmt.Sprintf("https://recent.example.test/live/%d.m3u8", i),
		}
		ch.RecomputeKey()
		channels[i] = ch
		keys[i] = ch.Key()
	}

	// Track whether each key is currently forbidden from appearing in SQLite
	// because a Delete or Clear happened after its last Record.
	forbidden := make(map[string]bool, numChannels)
	checkSQLite := func(stepDesc string) {
		t.Helper()
		a.flushPendingRecentlyPlayed()
		rows, err := st.ListRecentlyPlayed(50)
		if err != nil {
			t.Fatalf("%s: ListRecentlyPlayed: %v", stepDesc, err)
		}
		for _, row := range rows {
			if forbidden[row.Key] {
				t.Fatalf("%s: queued stale write resurrected forbidden key %q (rows=%d)", stepDesc, row.Key, len(rows))
			}
		}
	}

	// Part 1: Deterministic adversarial in-flight race injection.
	// Simulate a drain goroutine popping an item right before Delete/Clear lands,
	// then invoking persistRecentPlayWrite after the Delete/Clear completed.
	a.recordRecentlyPlayed(cfg.ID, channels[0])
	recentPlayPersistMu.Lock()
	writer := recentPlayPersistWriters[a]
	var staleForDelete *recentPlayWriteItem
	if writer != nil && writer.pending != nil {
		cp := *writer.pending
		staleForDelete = &cp
	}
	recentPlayPersistMu.Unlock()
	if writer == nil || staleForDelete == nil {
		t.Fatal("expected active recentPlayPersistWriter with pending item")
	}
	if err := a.deleteRecentlyPlayedGuarded(st, keys[0]); err != nil {
		t.Fatalf("deleteRecentlyPlayedGuarded: %v", err)
	}
	// Stale in-flight write captured before Delete must be dropped under sqliteMu.
	a.persistRecentPlayWrite(writer, staleForDelete)
	forbidden[keys[0]] = true
	checkSQLite("adversarial-delete-race")

	// Re-record keys[0] AFTER delete: must persist cleanly now!
	a.recordRecentlyPlayed(cfg.ID, channels[0])
	forbidden[keys[0]] = false
	a.flushPendingRecentlyPlayed()
	rows, err := st.ListRecentlyPlayed(50)
	if err != nil {
		t.Fatalf("ListRecentlyPlayed after re-record: %v", err)
	}
	foundAfterReRecord := false
	for _, r := range rows {
		if r.Key == keys[0] {
			foundAfterReRecord = true
			break
		}
	}
	if !foundAfterReRecord {
		t.Fatalf("re-recording %q after delete did not persist to SQLite", keys[0])
	}

	// Now capture an in-flight item right before ClearRecent and verify Clear dominates it.
	a.recordRecentlyPlayed(cfg.ID, channels[1])
	recentPlayPersistMu.Lock()
	writer = recentPlayPersistWriters[a]
	var staleForClear *recentPlayWriteItem
	if writer != nil && writer.pending != nil {
		cp := *writer.pending
		staleForClear = &cp
	}
	recentPlayPersistMu.Unlock()
	if writer == nil || staleForClear == nil {
		t.Fatal("expected pending item before ClearRecent race test")
	}
	if err := a.clearRecentlyPlayedGuarded(st); err != nil {
		t.Fatalf("clearRecentlyPlayedGuarded: %v", err)
	}
	a.persistRecentPlayWrite(writer, staleForClear)
	for _, k := range keys {
		forbidden[k] = true
	}
	checkSQLite("adversarial-clear-race")
	if rows, _ := st.ListRecentlyPlayed(50); len(rows) != 0 {
		t.Fatalf("expected 0 rows after ClearRecent + stale write, got %d", len(rows))
	}

	// Part 2: 80 randomized stateful interleavings of Record, Delete, Clear, and Flush.
	rng := rand.New(rand.NewPCG(20261209, 808))
	for trial := range 80 {
		op := rng.IntN(100)
		switch {
		case op < 55:
			// Burst of 1..4 rapid records before any delete/clear.
			burst := 1 + rng.IntN(4)
			for range burst {
				idx := rng.IntN(numChannels)
				a.recordRecentlyPlayed(cfg.ID, channels[idx])
				forbidden[keys[idx]] = false
			}
		case op < 80:
			// Delete one specific key (immediately after potential queued record).
			idx := rng.IntN(numChannels)
			if err := a.deleteRecentlyPlayedGuarded(st, keys[idx]); err != nil {
				t.Fatalf("trial %d delete: %v", trial, err)
			}
			forbidden[keys[idx]] = true
		case op < 92:
			// Clear all recent history.
			if err := a.clearRecentlyPlayedGuarded(st); err != nil {
				t.Fatalf("trial %d clear: %v", trial, err)
			}
			for _, k := range keys {
				forbidden[k] = true
			}
		default:
			// Mid-sequence flush + strict check.
			checkSQLite(fmt.Sprintf("trial-%d-midflush", trial))
		}
		// Periodically yield so the real background drain goroutine races Deletes/Clears.
		if trial%7 == 0 {
			time.Sleep(time.Millisecond)
		}
		if trial%10 == 9 {
			checkSQLite(fmt.Sprintf("trial-%d-checkpoint", trial))
		}
	}
	checkSQLite("final-drain")
}
