package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
	"kankan/internal/store"
)

// r56uxApp returns an app over an in-memory store whose repaint hook counts how often the app
// asks its other windows to repaint.
func r56uxApp(t *testing.T) (*app, *store.Store, *int) {
	t.Helper()
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	invalidations := new(int)
	a.setWindowHooks(windowHooks{invalidateAll: func() { *invalidations++ }})
	return a, st, invalidations
}

// r56uxSaveConfigs persists cfgs in order; the first non-archived one is applied.
func r56uxSaveConfigs(t *testing.T, a *app, cfgs ...*model.Config) {
	t.Helper()
	applied := false
	for _, cfg := range cfgs {
		activate := !applied && !cfg.Archive
		if err := a.saveAndActivateConfig(cfg, activate); err != nil {
			t.Fatalf("save %s: %v", cfg.ID, err)
		}
		applied = applied || activate
	}
}

func r56uxChannelNames(chs []model.Channel) string {
	names := make([]string, len(chs))
	for i, ch := range chs {
		names[i] = ch.Name()
	}
	return strings.Join(names, ",")
}

func r56uxConfigIDs(cfgs []*model.Config) string {
	ids := make([]string, len(cfgs))
	for i, cfg := range cfgs {
		ids[i] = cfg.ID
	}
	return strings.Join(ids, ",")
}

// r56uxWritePNGChunk appends one PNG chunk, with its CRC, to buf.
func r56uxWritePNGChunk(buf *bytes.Buffer, typ string, data []byte) {
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(data)))
	buf.Write(length[:])
	buf.WriteString(typ)
	buf.Write(data)
	crc := crc32.NewIEEE()
	_, _ = crc.Write([]byte(typ))
	_, _ = crc.Write(data)
	var sum [4]byte
	binary.BigEndian.PutUint32(sum[:], crc.Sum32())
	buf.Write(sum[:])
}

// r56uxHugeLogoPNG returns a PNG whose valid header declares w×h pixels and carries no pixel
// data, as a decompression bomb does: small on the wire, enormous once decoded.
func r56uxHugeLogoPNG(t *testing.T, w, h uint32) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("\x89PNG\r\n\x1a\n")
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 6 // color type: RGBA
	r56uxWritePNGChunk(&buf, "IHDR", ihdr)
	r56uxWritePNGChunk(&buf, "IEND", nil)
	return buf.Bytes()
}

// r56uxPNG returns a valid w×h PNG.
func r56uxPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 16), G: uint8(y * 16), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode %dx%d png: %v", w, h, err)
	}
	return buf.Bytes()
}

// Round 56: a remote tvg-logo was decoded straight from the wire after a byte limit only, so a
// small PNG header declaring enormous dimensions could make the decoder reserve gigabytes.
// The header is now bounded before image.Decode allocates the pixels.
func TestRound56PagesRemoteLogoRejectsDecompressionBomb(t *testing.T) {
	bomb := r56uxHugeLogoPNG(t, 16384, 16384)
	cfg, format, err := image.DecodeConfig(bytes.NewReader(bomb))
	if err != nil {
		t.Fatalf("the bomb's header must be readable for the test to mean anything: %v", err)
	}
	if cfg.Width != 16384 || cfg.Height != 16384 || format != "png" {
		t.Fatalf("bomb header = %dx%d %q, want 16384x16384 png", cfg.Width, cfg.Height, format)
	}
	if _, err := decodeRemoteLogo(bomb); !errors.Is(err, errRemoteLogoTooLarge) {
		t.Fatalf("decodeRemoteLogo(bomb) = %v, want errRemoteLogoTooLarge before pixel allocation", err)
	}

	// Edges within maxRemoteLogoDimension but more pixels than the budget are rejected too.
	if _, err := decodeRemoteLogo(r56uxHugeLogoPNG(t, 4000, 4000)); !errors.Is(err, errRemoteLogoTooLarge) {
		t.Fatalf("decodeRemoteLogo(4000x4000) = %v, want errRemoteLogoTooLarge", err)
	}

	// The body limit rejects an endless or oversized stream before decoding it.
	oversized := make([]byte, maxRemoteLogoBytes+1)
	if _, err := readRemoteLogoBody(bytes.NewReader(oversized)); !errors.Is(err, errRemoteLogoTooLarge) {
		t.Fatalf("readRemoteLogoBody(%d bytes) = %v, want errRemoteLogoTooLarge", len(oversized), err)
	}
	if _, err := decodeRemoteLogoResponse(&http.Response{Body: http.NoBody}); err == nil {
		t.Fatal("an empty body must not decode as a logo")
	}

	// Bounds: at most 4096 per edge and 8,000,000 pixels in all.
	bounds := []struct {
		w, h int
		ok   bool
	}{
		{1, 1, true},
		{4096, 1953, true},
		{4096, 1954, false},
		{4097, 1, false},
		{1, 4097, false},
		{0, 10, false},
		{-1, 5, false},
	}
	for _, tc := range bounds {
		if got := remoteLogoDimensionsOK(tc.w, tc.h); got != tc.ok {
			t.Fatalf("remoteLogoDimensionsOK(%d,%d) = %v, want %v", tc.w, tc.h, got, tc.ok)
		}
	}

	// A valid logo within the bounds still decodes.
	small, err := decodeRemoteLogo(r56uxPNG(t, 8, 6))
	if err != nil {
		t.Fatalf("decodeRemoteLogo(8x6): %v", err)
	}
	if b := small.Bounds(); b.Dx() != 8 || b.Dy() != 6 {
		t.Fatalf("decoded small logo bounds = %v, want 8x6", b)
	}

	// Garbage is a plain decode error, not a size refusal, so a transient truncation stays
	// retryable rather than pinned by the long size backoff.
	if _, err := decodeRemoteLogo([]byte("not an image")); err == nil || errors.Is(err, errRemoteLogoTooLarge) {
		t.Fatalf("decodeRemoteLogo(garbage) = %v, want a plain decode error", err)
	}
}

// Round 56: the fetch path itself must refuse a bomb served over HTTP and never cache a bitmap
// for it, while still caching a valid logo.
func TestRound56PagesRemoteLogoFetchRejectsBomb(t *testing.T) {
	bomb := r56uxHugeLogoPNG(t, 16384, 16384)
	hugePixels := r56uxHugeLogoPNG(t, 4000, 4000)
	oversized := make([]byte, maxRemoteLogoBytes+1)
	small := r56uxPNG(t, 8, 8)

	mux := http.NewServeMux()
	mux.HandleFunc("/small.png", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(small) })
	mux.HandleFunc("/bomb.png", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(bomb) })
	mux.HandleFunc("/huge.png", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(hugePixels) })
	mux.HandleFunc("/oversized.png", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(oversized) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	a := newAppWithStore(openMemoryStore(t))
	t.Cleanup(a.shutdown)
	a.httpClient = srv.Client()
	done := make(chan struct{}, 1)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) {
		fn()
		done <- struct{}{}
	}})
	fetch := func(name string) {
		t.Helper()
		a.getRemoteLogoBitmapWithContext(nil, nil, nil, srv.URL+"/"+name)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out fetching %s", name)
		}
	}

	fetch("small.png")
	fetch("bomb.png")
	fetch("huge.png")
	fetch("oversized.png")

	a.remoteLogoMu.Lock()
	defer a.remoteLogoMu.Unlock()
	if len(a.remoteLogoBitmaps) != 1 {
		t.Fatalf("cached logos = %d, want only the valid one", len(a.remoteLogoBitmaps))
	}
	for key := range a.remoteLogoBitmaps {
		if !strings.HasSuffix(key, "/small.png") {
			t.Fatalf("cached a refused logo under %q", key)
		}
	}
	if len(a.remoteLogoRetryAfter) != 3 {
		t.Fatalf("refused logos = %d, want 3 written off without retrying soon", len(a.remoteLogoRetryAfter))
	}
}

// Round 56: the decoded remote logo cache is bounded by entry count and by approximate RGBA
// footprint, so many large logos cannot grow memory without limit.
func TestRound56PagesRemoteLogoCacheBounded(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	t.Cleanup(a.shutdown)

	bm := ui.NewBitmap(image.NewRGBA(image.Rect(0, 0, 2, 3)))
	if got := remoteLogoBitmapBytes(bm); got != 24 {
		t.Fatalf("remoteLogoBitmapBytes(2x3) = %d, want 24", got)
	}

	// Adding a logo that still fits keeps every cached one.
	bitmaps := map[string]*ui.Bitmap{"only": bm}
	lastUsed := map[string]uint64{"only": 1}
	evictRemoteLogos(bitmaps, lastUsed, 24, 48) // 24 + 24 fits exactly.
	if len(bitmaps) != 1 {
		t.Fatalf("cache within budget evicted %d logos", 1-len(bitmaps))
	}
	// Past the byte budget, the least recently used logo goes first.
	bitmaps = map[string]*ui.Bitmap{"old": bm, "new": bm}
	lastUsed = map[string]uint64{"old": 1, "new": 2}
	evictRemoteLogos(bitmaps, lastUsed, 24, 48) // 48 + 24 is past the budget.
	if _, ok := bitmaps["old"]; ok {
		t.Fatal("the least recently used logo must be evicted to fit the byte budget")
	}
	if _, ok := bitmaps["new"]; !ok {
		t.Fatal("the most recently used logo must stay")
	}
	if _, ok := lastUsed["old"]; ok {
		t.Fatal("evicting a logo must drop its access stamp too")
	}

	// The entry count is bounded as well.
	bitmaps = make(map[string]*ui.Bitmap, maxRemoteLogoCache)
	lastUsed = make(map[string]uint64, maxRemoteLogoCache)
	for i := range maxRemoteLogoCache {
		key := fmt.Sprintf("k%04d", i)
		bitmaps[key] = bm
		lastUsed[key] = uint64(i + 1)
	}
	evictRemoteLogos(bitmaps, lastUsed, 0, 1<<40)
	if len(bitmaps) != maxRemoteLogoCache-1 {
		t.Fatalf("cache of %d logos = %d after eviction, want %d", maxRemoteLogoCache, len(bitmaps), maxRemoteLogoCache-1)
	}
	if _, ok := bitmaps["k0000"]; ok {
		t.Fatal("the least recently used logo must be evicted past the entry limit")
	}

	a.remoteLogoBitmaps = map[string]*ui.Bitmap{}
	a.remoteLogoLastUsed = map[string]uint64{}
	a.storeRemoteLogoLocked("k", bm)
	if a.remoteLogoBitmaps["k"] != bm || a.remoteLogoLastUsed["k"] != a.remoteLogoAccessSeq || a.remoteLogoAccessSeq == 0 {
		t.Fatalf("storeRemoteLogoLocked did not insert and stamp the logo: bitmaps=%v lastUsed=%v seq=%d",
			a.remoteLogoBitmaps, a.remoteLogoLastUsed, a.remoteLogoAccessSeq)
	}
}

func TestRound56PagesMoveIndicesBefore(t *testing.T) {
	list := []string{"A", "B", "C", "D", "E"}
	cases := []struct {
		name string
		from []int
		to   int
		want string
	}{
		{"single before start", []int{3}, 0, "D,A,B,C,E"},
		{"single to end", []int{0}, 5, "B,C,D,E,A"},
		{"single before itself", []int{2}, 2, "A,B,C,D,E"},
		{"single after itself", []int{2}, 3, "A,B,C,D,E"},
		{"single one step down", []int{1}, 3, "A,C,B,D,E"},
		{"single one step up", []int{3}, 2, "A,B,D,C,E"},
		{"block to end", []int{0, 2}, 5, "B,D,E,A,C"},
		{"block to start", []int{2, 4}, 0, "C,E,A,B,D"},
		{"block over itself", []int{1, 2}, 1, "A,B,C,D,E"},
		{"unsorted and duplicated", []int{4, 0, 4}, 3, "B,C,A,E,D"},
		{"out of range", []int{-1, 9}, 2, "A,B,C,D,E"},
		{"negative to", []int{4}, -3, "E,A,B,C,D"},
		{"to past end", []int{0}, 99, "B,C,D,E,A"},
		{"no indices", nil, 2, "A,B,C,D,E"},
		{"empty list", []int{0}, 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := []string(nil)
			if tc.name != "empty list" {
				in = slices.Clone(list)
			}
			got := strings.Join(moveIndicesBefore(in, tc.from, tc.to), ",")
			if got != tc.want {
				t.Fatalf("moveIndicesBefore(%v, %v, %d) = %q, want %q", list, tc.from, tc.to, got, tc.want)
			}
			if tc.name == "empty list" && len(moveIndicesBefore(in, tc.from, tc.to)) != 0 {
				t.Fatal("moving items in an empty list must keep it empty")
			}
		})
	}
}

// Round 56: dragging favorites reorders them and persists the new seq order; a drag that changes
// nothing, an out-of-range drag and a drag while the page is filtered change nothing and ask no
// other window to repaint.
func TestRound56PagesReorderFavorites(t *testing.T) {
	a, st, inv := r56uxApp(t)
	names := []string{"收藏甲", "收藏乙", "收藏丙", "收藏丁"}
	for i, name := range names {
		ch := model.Channel{
			model.KeyName:       name,
			model.KeyURL:        fmt.Sprintf("http://live.example/fav-%d.m3u8", i),
			model.KeyGroupTitle: "默认",
		}
		ch.EnsureKey()
		if err := st.UpsertFavorite(model.Favorite{Key: ch.Key(), Seq: i, Channel: ch}); err != nil {
			t.Fatalf("UpsertFavorite %s: %v", name, err)
		}
	}
	a.reloadFromStore()
	favoriteNames := func() string {
		favs := make([]model.Channel, len(a.favorites))
		for i, f := range a.favorites {
			favs[i] = f.Channel
		}
		return r56uxChannelNames(favs)
	}
	persisted := func() string {
		listed, err := st.ListFavorites()
		if err != nil {
			t.Fatalf("ListFavorites: %v", err)
		}
		favs := make([]model.Channel, len(listed))
		for i, f := range listed {
			favs[i] = f.Channel
			if f.Seq != i {
				t.Fatalf("SQLite favorite %s seq = %d, want %d", f.Channel.Name(), f.Seq, i)
			}
		}
		return r56uxChannelNames(favs)
	}
	listed := func() []model.Channel {
		favs := make([]model.Channel, len(a.favorites))
		for i, f := range a.favorites {
			favs[i] = f.Channel
		}
		return favs
	}

	before := *inv
	a.reorderListedFavorites(listed(), []int{3}, 0)
	if got := favoriteNames(); got != "收藏丁,收藏甲,收藏乙,收藏丙" {
		t.Fatalf("favorites = %q, want the dragged one first", got)
	}
	if got := persisted(); got != "收藏丁,收藏甲,收藏乙,收藏丙" {
		t.Fatalf("SQLite favorites = %q, want the dragged one first", got)
	}
	if *inv <= before {
		t.Fatal("a reorder must ask the other windows to repaint")
	}

	// A block drag keeps the block's order.
	before = *inv
	a.reorderListedFavorites(listed(), []int{0, 2}, 4)
	if got := favoriteNames(); got != "收藏甲,收藏丙,收藏丁,收藏乙" {
		t.Fatalf("favorites after a block drag = %q", got)
	}
	if got := persisted(); got != "收藏甲,收藏丙,收藏丁,收藏乙" {
		t.Fatalf("SQLite favorites after a block drag = %q", got)
	}
	if *inv <= before {
		t.Fatal("a block reorder must ask the other windows to repaint")
	}

	// No-ops: nothing to move, nothing to change, indices out of range.
	before = *inv
	current := listed()
	a.reorderListedFavorites(current, nil, 0)
	a.reorderListedFavorites(current, []int{0}, 1)
	a.reorderListedFavorites(current, []int{9}, 0)
	a.reorderListedFavorites(current, []int{0}, 99)
	a.reorderListedFavorites(current[:2], []int{1}, 0) // a search filtered page
	if got := favoriteNames(); got != "收藏甲,收藏丙,收藏丁,收藏乙" {
		t.Fatalf("favorites changed on a no-op drag: %q", got)
	}
	if *inv != before {
		t.Fatalf("no-op drags repainted the other windows %d times", *inv-before)
	}
}

// Round 56: dragging configs reorders a.configs and persists seq, stepping over configs the page
// hides, as 上移/下移 do.
func TestRound56PagesReorderConfigs(t *testing.T) {
	a, st, inv := r56uxApp(t)
	cfgs := []*model.Config{
		{ID: "cfg-a", Title: "甲", Type: model.ConfigTypeLocal},
		{ID: "cfg-b", Title: "乙", Type: model.ConfigTypeLocal},
		{ID: "cfg-c", Title: "丙", Type: model.ConfigTypeLocal},
		{ID: "cfg-d", Title: "丁", Type: model.ConfigTypeLocal},
	}
	r56uxSaveConfigs(t, a, cfgs...)
	assertOrder := func(step, want string) {
		t.Helper()
		if got := r56uxConfigIDs(a.configs); got != want {
			t.Fatalf("%s: a.configs = %q, want %q", step, got, want)
		}
		listed, err := st.ListConfigs()
		if err != nil {
			t.Fatalf("%s: ListConfigs: %v", step, err)
		}
		if got := r56uxConfigIDs(listed); got != want {
			t.Fatalf("%s: SQLite configs = %q, want %q", step, got, want)
		}
		for i, cfg := range listed {
			if cfg.Seq != i {
				t.Fatalf("%s: SQLite seq of %s = %d, want %d", step, cfg.ID, cfg.Seq, i)
			}
		}
	}
	assertOrder("initial", "cfg-a,cfg-b,cfg-c,cfg-d")

	before := *inv
	a.reorderListedConfigs(a.configs, []int{2, 3}, 0)
	assertOrder("block drag to the top", "cfg-c,cfg-d,cfg-a,cfg-b")
	if *inv <= before {
		t.Fatal("a config reorder must ask the other windows to repaint")
	}

	// A drag the page's search hid a config from: the hidden one keeps its place.
	before = *inv
	listed := []*model.Config{a.configs[0], a.configs[2]} // 丙 and 甲, 丁 hidden between them
	a.reorderListedConfigs(listed, []int{1}, 0)
	assertOrder("drag past a hidden config", "cfg-a,cfg-c,cfg-d,cfg-b")
	if *inv <= before {
		t.Fatal("a config reorder must ask the other windows to repaint")
	}

	// No-ops: nothing to move, nothing to change, indices out of range, unknown configs.
	before = *inv
	current := slices.Clone(a.configs)
	a.reorderListedConfigs(current, nil, 0)
	a.reorderListedConfigs(current, []int{0}, 1)
	a.reorderListedConfigs(current, []int{9}, 0)
	a.reorderListedConfigs(current, []int{0}, 99)
	a.reorderListedConfigs([]*model.Config{{ID: "no-such-config"}}, []int{0}, 0)
	assertOrder("no-op drags", "cfg-a,cfg-c,cfg-d,cfg-b")
	if *inv != before {
		t.Fatalf("no-op drags repainted the other windows %d times", *inv-before)
	}
}

// Round 56: dragging channels reorders them inside a writable config with CAS persistence,
// stepping over channels a banned category hides, and refuses a non-writable config.
func TestRound56PagesReorderChannels(t *testing.T) {
	a, st, inv := r56uxApp(t)
	cfg := &model.Config{
		ID:              "cfg-r56ux-channels",
		Title:           "频道拖拽",
		Type:            model.ConfigTypeLocal,
		BanCategoryList: []string{"隐藏"},
		Channels: []model.Channel{
			{model.KeyName: "隐藏甲", model.KeyURL: "http://live.example/1.m3u8", model.KeyGroupTitle: "隐藏"},
			{model.KeyName: "频道一", model.KeyURL: "http://live.example/2.m3u8", model.KeyGroupTitle: "可见"},
			{model.KeyName: "隐藏乙", model.KeyURL: "http://live.example/3.m3u8", model.KeyGroupTitle: "隐藏"},
			{model.KeyName: "频道二", model.KeyURL: "http://live.example/4.m3u8", model.KeyGroupTitle: "可见"},
			{model.KeyName: "频道三", model.KeyURL: "http://live.example/5.m3u8", model.KeyGroupTitle: "可见"},
		},
	}
	cfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save config: %v", err)
	}
	cur := a.findConfigByID(cfg.ID)
	listed := func() []model.Channel {
		var out []model.Channel
		for _, ch := range cur.Channels {
			if !slices.Contains(cur.BanCategoryList, ch.Group()) {
				out = append(out, ch)
			}
		}
		return out
	}
	assertOrder := func(step, want string) {
		t.Helper()
		if got := r56uxChannelNames(cur.Channels); got != want {
			t.Fatalf("%s: channels = %q, want %q", step, got, want)
		}
		saved, err := st.GetConfig(cur.ID)
		if err != nil {
			t.Fatalf("%s: GetConfig: %v", step, err)
		}
		if got := r56uxChannelNames(saved.Channels); got != want {
			t.Fatalf("%s: SQLite channels = %q, want %q", step, got, want)
		}
		if saved.Rev != cur.Rev {
			t.Fatalf("%s: rev drift, SQLite %d / in-memory %d", step, saved.Rev, cur.Rev)
		}
	}
	const initial = "隐藏甲,频道一,隐藏乙,频道二,频道三"
	assertOrder("initial", initial)

	before := *inv
	a.reorderListedChannels(cur.ID, listed(), []int{2}, 0)
	assertOrder("drag the last listed channel to the top", "隐藏甲,频道三,频道一,隐藏乙,频道二")
	if *inv <= before {
		t.Fatal("a channel reorder must ask the other windows to repaint")
	}

	// A block of listed channels, dropped past the last one, keeps its order and leaves the
	// hidden channels around it in theirs.
	before = *inv
	a.reorderListedChannels(cur.ID, listed(), []int{0, 2}, 3)
	assertOrder("drag a listed block to the end", "隐藏甲,频道一,隐藏乙,频道三,频道二")
	if *inv <= before {
		t.Fatal("a channel block reorder must ask the other windows to repaint")
	}

	// No-ops: nothing to move, nothing to change, indices out of range, unknown entries.
	before = *inv
	current := listed()
	a.reorderListedChannels(cur.ID, current, nil, 0)
	a.reorderListedChannels(cur.ID, current, []int{0}, 1)
	a.reorderListedChannels(cur.ID, current, []int{9}, 0)
	a.reorderListedChannels(cur.ID, current, []int{0}, 99)
	a.reorderListedChannels(cur.ID, []model.Channel{{model.KeyURL: "http://live.example/gone.m3u8"}}, []int{0}, 0)
	assertOrder("no-op drags", "隐藏甲,频道一,隐藏乙,频道三,频道二")
	if *inv != before {
		t.Fatalf("no-op drags repainted the other windows %d times", *inv-before)
	}

	// A remote config is read-only: no drag may reorder it.
	remote := &model.Config{
		ID:        "cfg-r56ux-remote",
		Title:     "远程只读",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://example.com/list.m3u",
		Channels:  slices.Clone(cur.Channels),
	}
	remote.NormalizeDefaults()
	if err := a.saveAndActivateConfig(remote, false); err != nil {
		t.Fatalf("save remote config: %v", err)
	}
	remoteCur := a.findConfigByID(remote.ID)
	before = *inv
	a.reorderListedChannels(remote.ID, remoteCur.Channels, []int{2}, 0)
	if got := r56uxChannelNames(remoteCur.Channels); got != "隐藏甲,频道一,隐藏乙,频道三,频道二" {
		t.Fatalf("a read-only config was reordered to %q", got)
	}
	if *inv != before {
		t.Fatalf("a refused reorder repainted the other windows %d times", *inv-before)
	}
}

// Round 56: drag reorder is wired only where the page lists the whole order it can persist: no
// search and no category filter on the channels page, no search on the favorites page, and a
// config the app may write.
func TestRound56PagesDragReorderWiringGuards(t *testing.T) {
	a, _, _ := r56uxApp(t)
	a.activeTab = "channels"
	a.settings.listStyle = "简洁"
	cfg := &model.Config{
		ID:    "cfg-r56ux-guards",
		Title: "拖拽开关",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "频道一", model.KeyURL: "http://live.example/1.m3u8", model.KeyGroupTitle: "央视"},
			{model.KeyName: "频道二", model.KeyURL: "http://live.example/2.m3u8", model.KeyGroupTitle: "卫视"},
		},
	}
	cfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save config: %v", err)
	}
	view := ui.NewTester(a.renderChannelsPage, 900, 600)

	if a.homeSimpleGridState.Reorder == nil {
		t.Fatal("a writable config listed whole must allow dragging channels")
	}
	a.searchQuery = "频道"
	view.Frame()
	if a.homeSimpleGridState.Reorder != nil {
		t.Fatal("a search hides channels, so dragging must be off")
	}
	a.searchQuery = ""
	a.selectedFilter = "央视"
	view.Frame()
	if a.homeSimpleGridState.Reorder != nil {
		t.Fatal("a category filter hides channels, so dragging must be off")
	}
	a.selectedFilter = ""

	remote := &model.Config{
		ID:        "cfg-r56ux-guards-remote",
		Title:     "只读",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://example.com/list.m3u",
		Channels: []model.Channel{
			{model.KeyName: "远程频道", model.KeyURL: "http://live.example/r.m3u8", model.KeyGroupTitle: "默认"},
		},
	}
	remote.NormalizeDefaults()
	if err := a.saveAndActivateConfig(remote, true); err != nil {
		t.Fatalf("save remote config: %v", err)
	}
	view.Frame()
	if a.homeSimpleGridState.Reorder != nil {
		t.Fatal("a read-only config must not allow dragging channels")
	}

	// Favorites: dragging is wired only while the favorites search box is empty.
	a.activeTab = "favorites"
	for i, name := range []string{"收藏甲", "收藏乙"} {
		ch := model.Channel{
			model.KeyName:       name,
			model.KeyURL:        fmt.Sprintf("http://live.example/f%d.m3u8", i),
			model.KeyGroupTitle: "默认",
		}
		ch.EnsureKey()
		if err := a.store.UpsertFavorite(model.Favorite{Key: ch.Key(), Seq: i, Channel: ch}); err != nil {
			t.Fatalf("UpsertFavorite: %v", err)
		}
	}
	a.reloadFromStore()
	favView := ui.NewTester(a.renderFavoritesPage, 900, 600)
	if a.favSimpleGridState.Reorder == nil {
		t.Fatal("the unfiltered favorites list must allow dragging")
	}
	a.favSearchQuery = "收藏甲"
	favView.Frame()
	if a.favSimpleGridState.Reorder != nil {
		t.Fatal("a favorites search must disable dragging")
	}
}

// Round 56: batch mode syncs the grid's multi-selection with a.batchSelected without losing the
// selections the page filters out.
func TestRound56PagesBatchGridSelectionSync(t *testing.T) {
	a, _, _ := r56uxApp(t)
	items := []model.Channel{
		{model.KeyName: "甲", model.KeyURL: "http://live.example/a.m3u8"},
		{model.KeyName: "乙", model.KeyURL: "http://live.example/b.m3u8"},
		{model.KeyName: "丙", model.KeyURL: "http://live.example/c.m3u8"},
	}
	hidden := "hidden-not-listed"
	a.batchSelected = map[string]bool{items[0].EntryID(): true, hidden: true}

	var gs ui.GridState
	gs.Key = func(i int) any { return "home:" + itemSelectionID(items[i], false) }
	sel := a.beginChannelGridSelection(&gs, items, false, true)
	if sel == nil || gs.Selection == nil {
		t.Fatal("batch mode must give the grid a Selection")
	}
	if !sel.Has("home:" + items[0].EntryID()) {
		t.Fatal("beginChannelGridSelection must preload a.batchSelected for the listed cells")
	}
	if sel.Has(hidden) {
		t.Fatal("a selection for a channel the grid does not list must not enter its Selection")
	}

	if !channelGridToggle(sel, &gs, 1) || !sel.Has("home:"+items[1].EntryID()) {
		t.Fatal("channelGridToggle must add an item")
	}
	if !channelGridToggle(sel, &gs, 0) || sel.Has("home:"+items[0].EntryID()) {
		t.Fatal("channelGridToggle must remove a chosen item")
	}
	a.applyChannelGridSelection(sel, &gs, items, false)
	if a.batchSelected[items[0].EntryID()] || !a.batchSelected[items[1].EntryID()] {
		t.Fatalf("selection sync = %v, want only 乙 chosen", a.batchSelected)
	}
	if !a.batchSelected[hidden] {
		t.Fatal("syncing the listed cells must leave a filtered-out selection alone")
	}

	a.setChannelGridSelection(sel, &gs, 2, items[2].EntryID(), true)
	a.applyChannelGridSelection(sel, &gs, items, false)
	if !a.batchSelected[items[2].EntryID()] {
		t.Fatal("setChannelGridSelection(true) must choose the cell")
	}
	a.setChannelGridSelection(sel, &gs, 2, items[2].EntryID(), false)
	a.applyChannelGridSelection(sel, &gs, items, false)
	if a.batchSelected[items[2].EntryID()] {
		t.Fatal("setChannelGridSelection(false) must unchoose the cell")
	}

	// Without a Selection the page falls back to a.batchSelected itself.
	sel = a.beginChannelGridSelection(&gs, items, false, false)
	if sel != nil || gs.Selection != nil {
		t.Fatal("batch mode off must leave the grid without a Selection")
	}
	if channelGridToggle(sel, &gs, 0) || channelGridSet(sel, &gs, 0, true) {
		t.Fatal("the grid helpers must report no Selection to toggle or set")
	}
	a.toggleChannelGridSelection(sel, &gs, 0, items[0].EntryID())
	a.setChannelGridSelection(sel, &gs, 1, items[1].EntryID(), false)
	if !a.batchSelected[items[0].EntryID()] || a.batchSelected[items[1].EntryID()] {
		t.Fatalf("the fallback did not update a.batchSelected: %v", a.batchSelected)
	}
}

// Round 56: on a channel card, Shift-click extends the batch selection from the last grid
// choice and Cmd-click toggles one cell, then Cmd+A chooses every listed channel.
func TestRound56PagesBatchShiftAndCmdClickExtendSelection(t *testing.T) {
	a, _, _ := r56uxApp(t)
	a.activeTab = "channels"
	a.settings.listStyle = "宫格"
	a.batchSelectMode = true
	a.batchSelected = make(map[string]bool)
	cfg := &model.Config{
		ID:    "cfg-r56ux-multiselect",
		Title: "多选",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "频道甲", model.KeyURL: "http://live.example/1.m3u8", model.KeyGroupTitle: "默认"},
			{model.KeyName: "频道乙", model.KeyURL: "http://live.example/2.m3u8", model.KeyGroupTitle: "默认"},
			{model.KeyName: "频道丙", model.KeyURL: "http://live.example/3.m3u8", model.KeyGroupTitle: "默认"},
		},
	}
	cfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save config: %v", err)
	}
	view := ui.NewTester(a.renderChannelsPage, 900, 700)

	// A play button click keeps its toggle behavior inside batch mode while setting pivot & focus.
	if err := view.Click("播放 频道甲"); err != nil {
		t.Fatalf("select 频道甲: %v", err)
	}
	if !view.HasText("已选 1 / 3 个频道") {
		t.Fatalf("expected 1 / 3 selected, texts=%q", view.Texts())
	}

	// Shift-clicking the last card's title chooses the range, through the grid's Selection,
	// from the grid's pivot (its first item, since no cell was chosen yet).
	if err := view.ClickWith(ui.Shift, "频道丙"); err != nil {
		t.Fatalf("shift-click 频道丙: %v", err)
	}
	if !view.HasText("已选 3 / 3 个频道") {
		t.Fatalf("shift-click must extend the selection to all three, texts=%q", view.Texts())
	}
	if a.player.sessionActive {
		t.Fatal("a shift-click on a card in batch mode must not start playback")
	}

	// Cmd-click toggles one chosen cell out.
	if err := view.ClickWith(ui.Cmd, "频道乙"); err != nil {
		t.Fatalf("cmd-click 频道乙: %v", err)
	}
	if !view.HasText("已选 2 / 3 个频道") {
		t.Fatalf("cmd-click must remove one item, texts=%q", view.Texts())
	}
	if !a.batchSelected[cfgChannelEntryID(t, a, cfg.ID, "频道甲")] ||
		a.batchSelected[cfgChannelEntryID(t, a, cfg.ID, "频道乙")] {
		t.Fatalf("unexpected selection after cmd-click: %v", a.batchSelected)
	}

	// Cmd+A chooses every listed channel while the grid has the focus.
	view.Key(ui.Cmd, ui.KeyA)
	view.Frame()
	if !view.HasText("已选 3 / 3 个频道") {
		t.Fatalf("Cmd+A must choose all listed channels, texts=%q", view.Texts())
	}
}

// cfgChannelEntryID returns the EntryID of the named channel in cfgID's config.
func cfgChannelEntryID(t *testing.T, a *app, cfgID, name string) string {
	t.Helper()
	cur := a.findConfigByID(cfgID)
	if cur == nil {
		t.Fatalf("config %s not found", cfgID)
	}
	i := slices.IndexFunc(cur.Channels, func(ch model.Channel) bool { return ch.Name() == name })
	if i < 0 {
		t.Fatalf("channel %q not found", name)
	}
	return cur.Channels[i].EntryID()
}

// Round 56 (Reviewer 29 P1 #1): persistence errors during drag reorder must leave in-memory
// slices, Seq numbers, favoritesRev, and other windows untouched while surfacing an error toast.
func TestRound56PagesReorderRollbackOnStoreError(t *testing.T) {
	t.Run("favorites", func(t *testing.T) {
		a, st, inv := r56uxApp(t)
		for i, name := range []string{"收藏一", "收藏二", "收藏三", "收藏四"} {
			ch := model.Channel{
				model.KeyName:       name,
				model.KeyURL:        fmt.Sprintf("http://live.example/rb-fav-%d.m3u8", i),
				model.KeyGroupTitle: "默认",
			}
			ch.EnsureKey()
			if err := st.UpsertFavorite(model.Favorite{Key: ch.Key(), Seq: i, Channel: ch}); err != nil {
				t.Fatalf("UpsertFavorite %s: %v", name, err)
			}
		}
		a.reloadFromStore()
		listed := make([]model.Channel, len(a.favorites))
		origKeys := make([]string, len(a.favorites))
		origSeqs := make([]int, len(a.favorites))
		for i, f := range a.favorites {
			listed[i] = f.Channel
			origKeys[i] = f.Key
			origSeqs[i] = f.Seq
		}
		origRev := a.favoritesRev
		beforeInv := *inv
		a.pendingToasts = nil

		if err := st.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}

		if ok := a.reorderListedFavorites(listed, []int{3}, 0); ok {
			t.Fatal("reorderListedFavorites must return false when SQLite fails")
		}
		for i, f := range a.favorites {
			if f.Key != origKeys[i] || f.Seq != origSeqs[i] {
				t.Fatalf("favorite[%d] mutated on error: got (%q, seq=%d), want (%q, seq=%d)",
					i, f.Key, f.Seq, origKeys[i], origSeqs[i])
			}
		}
		if a.favoritesRev != origRev {
			t.Fatalf("favoritesRev changed on error: got %d, want %d", a.favoritesRev, origRev)
		}
		if *inv != beforeInv {
			t.Fatalf("invalidateOtherWindows fired %d times on error, want 0", *inv-beforeInv)
		}
		if len(a.pendingToasts) == 0 || !strings.Contains(a.pendingToasts[len(a.pendingToasts)-1].Title, "保存收藏排序失败") {
			t.Fatalf("expected error toast for failed favorite reorder, got %+v", a.pendingToasts)
		}
	})

	t.Run("configs", func(t *testing.T) {
		a, st, inv := r56uxApp(t)
		cfgs := []*model.Config{
			{ID: "rb-cfg-a", Title: "甲", Type: model.ConfigTypeLocal},
			{ID: "rb-cfg-b", Title: "乙", Type: model.ConfigTypeLocal},
			{ID: "rb-cfg-c", Title: "丙", Type: model.ConfigTypeLocal},
			{ID: "rb-cfg-d", Title: "丁", Type: model.ConfigTypeLocal},
		}
		r56uxSaveConfigs(t, a, cfgs...)
		origOrder := r56uxConfigIDs(a.configs)
		origSeqs := make([]int, len(a.configs))
		for i, cfg := range a.configs {
			origSeqs[i] = cfg.Seq
		}
		beforeInv := *inv
		a.pendingToasts = nil

		if err := st.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}

		if ok := a.reorderListedConfigs(slices.Clone(a.configs), []int{3}, 0); ok {
			t.Fatal("reorderListedConfigs must return false when SQLite fails")
		}
		if got := r56uxConfigIDs(a.configs); got != origOrder {
			t.Fatalf("a.configs mutated on error: got %q, want %q", got, origOrder)
		}
		for i, cfg := range a.configs {
			if cfg.Seq != origSeqs[i] {
				t.Fatalf("cfg %s Seq mutated on error: got %d, want %d", cfg.ID, cfg.Seq, origSeqs[i])
			}
		}
		if *inv != beforeInv {
			t.Fatalf("invalidateOtherWindows fired %d times on error, want 0", *inv-beforeInv)
		}
		if len(a.pendingToasts) == 0 || !strings.Contains(a.pendingToasts[len(a.pendingToasts)-1].Title, "保存配置排序失败") {
			t.Fatalf("expected error toast for failed config reorder, got %+v", a.pendingToasts)
		}
	})
}

// Round 56 (Reviewer 29 P1 #2): batch-mode Shift-click range selection must honor a non-zero
// pivot (from both card/row clicks and checkbox clicks) and keep GridView focused across ALL
// three channel views (宫格, 单列表, 简洁).
func TestRound56PagesBatchNonZeroPivotAllViews(t *testing.T) {
	styles := []string{"宫格", "单列表", "简洁"}
	for _, style := range styles {
		t.Run(style, func(t *testing.T) {
			a, _, _ := r56uxApp(t)
			a.activeTab = "channels"
			a.settings.listStyle = style
			a.batchSelectMode = true
			a.batchSelected = make(map[string]bool)
			names := []string{"频道零", "频道一", "频道二", "频道三", "频道四"}
			chs := make([]model.Channel, len(names))
			for i, name := range names {
				chs[i] = model.Channel{
					model.KeyName:       name,
					model.KeyURL:        fmt.Sprintf("http://live.example/p-%d.m3u8", i),
					model.KeyGroupTitle: "默认",
				}
			}
			cfg := &model.Config{
				ID:       "cfg-r56ux-pivot-" + style,
				Title:    "范围选择",
				Type:     model.ConfigTypeLocal,
				Channels: chs,
			}
			cfg.NormalizeDefaults()
			if err := a.saveAndActivateConfig(cfg, true); err != nil {
				t.Fatalf("save config: %v", err)
			}
			view := ui.NewTester(a.renderChannelsPage, 1000, 760)
			idOf := func(idx int) string { return cfgChannelEntryID(t, a, cfg.ID, names[idx]) }

			// 1. Click index 2 via thumbnail/row button (non-zero pivot!), then Shift-click index 4 -> ONLY {2, 3, 4}.
			if err := view.Click("播放 " + names[2]); err != nil {
				t.Fatalf("%s: click play %s: %v", style, names[2], err)
			}
			if !view.HasText("已选 1 / 5 个频道") {
				t.Fatalf("%s: after clicking index 2, want 1 / 5, texts=%q", style, view.Texts())
			}
			if err := view.ClickWith(ui.Shift, "播放 "+names[4]); err != nil {
				t.Fatalf("%s: shift-click play %s: %v", style, names[4], err)
			}
			if !view.HasText("已选 3 / 5 个频道") {
				t.Fatalf("%s: shift-click 2->4 must select 3 / 5, texts=%q", style, view.Texts())
			}
			if a.batchSelected[idOf(0)] || a.batchSelected[idOf(1)] ||
				!a.batchSelected[idOf(2)] || !a.batchSelected[idOf(3)] || !a.batchSelected[idOf(4)] {
				t.Fatalf("%s: expected only indices 2,3,4 selected, got %v", style, a.batchSelected)
			}
			if a.player.sessionActive {
				t.Fatalf("%s: batch click/shift-click must not start playback", style)
			}

			// 2. Cmd-click index 3 toggles it out -> {2, 4}.
			if err := view.ClickWith(ui.Cmd, names[3]); err != nil {
				t.Fatalf("%s: cmd-click %s: %v", style, names[3], err)
			}
			if !view.HasText("已选 2 / 5 个频道") {
				t.Fatalf("%s: cmd-click must leave 2 / 5, texts=%q", style, view.Texts())
			}
			if a.batchSelected[idOf(3)] || !a.batchSelected[idOf(2)] || !a.batchSelected[idOf(4)] {
				t.Fatalf("%s: expected {2,4} after cmd-click, got %v", style, a.batchSelected)
			}

			// 3. Cmd+A selects all 5 because GridView holds keyboard focus.
			view.Key(ui.Cmd, ui.KeyA)
			view.Frame()
			if !view.HasText("已选 5 / 5 个频道") {
				t.Fatalf("%s: Cmd+A must select 5 / 5, texts=%q", style, view.Texts())
			}

			// 4. Checkbox pivot: clear selection, click checkbox at index 2, then Shift-click title index 4 -> ONLY {2, 3, 4}.
			clear(a.batchSelected)
			view.Frame()
			if err := view.Click("勾选 " + names[2]); err != nil {
				t.Fatalf("%s: click checkbox 2: %v", style, err)
			}
			if !view.HasText("已选 1 / 5 个频道") {
				t.Fatalf("%s: after checkbox 2, want 1 / 5, texts=%q", style, view.Texts())
			}
			if err := view.ClickWith(ui.Shift, names[4]); err != nil {
				t.Fatalf("%s: shift-click card 4 after checkbox 2: %v", style, err)
			}
			if !view.HasText("已选 3 / 5 个频道") {
				t.Fatalf("%s: checkbox 2 -> shift-click card 4 must select 3 / 5, texts=%q", style, view.Texts())
			}
			if a.batchSelected[idOf(0)] || a.batchSelected[idOf(1)] ||
				!a.batchSelected[idOf(2)] || !a.batchSelected[idOf(3)] || !a.batchSelected[idOf(4)] {
				t.Fatalf("%s: expected only {2,3,4} after checkbox-pivot shift-click, got %v", style, a.batchSelected)
			}
		})
	}
}

// Round 56 (Reviewer 29 P2 #4): oversized remote logos are downscaled off the UI thread to at
// most 256px on their longest edge (preserving aspect ratio) before ui.NewBitmap caches them.
func TestRound56PagesRemoteLogoDownscalesOversized(t *testing.T) {
	widePNG := r56uxPNG(t, 1024, 512)
	decoded, err := decodeRemoteLogo(widePNG)
	if err != nil {
		t.Fatalf("decodeRemoteLogo(1024x512): %v", err)
	}
	if b := decoded.Bounds(); b.Dx() != 256 || b.Dy() != 128 {
		t.Fatalf("downscaled 1024x512 = %dx%d, want 256x128", b.Dx(), b.Dy())
	}

	tallPNG := r56uxPNG(t, 512, 1024)
	decodedTall, err := decodeRemoteLogo(tallPNG)
	if err != nil {
		t.Fatalf("decodeRemoteLogo(512x1024): %v", err)
	}
	if b := decodedTall.Bounds(); b.Dx() != 128 || b.Dy() != 256 {
		t.Fatalf("downscaled 512x1024 = %dx%d, want 128x256", b.Dx(), b.Dy())
	}

	thinPNG := r56uxPNG(t, 1024, 2)
	decodedThin, err := decodeRemoteLogo(thinPNG)
	if err != nil {
		t.Fatalf("decodeRemoteLogo(1024x2): %v", err)
	}
	if b := decodedThin.Bounds(); b.Dx() != 256 || b.Dy() != 1 {
		t.Fatalf("downscaled 1024x2 = %dx%d, want 256x1", b.Dx(), b.Dy())
	}

	// End-to-end HTTP fetch caches the downscaled bitmap (<= 256px, 128 KiB instead of 2 MiB).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(widePNG)
	}))
	defer srv.Close()

	a := newAppWithStore(openMemoryStore(t))
	t.Cleanup(a.shutdown)
	a.httpClient = srv.Client()
	done := make(chan struct{}, 1)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) {
		fn()
		done <- struct{}{}
	}})
	a.getRemoteLogoBitmapWithContext(nil, nil, nil, srv.URL+"/wide.png")
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out fetching wide.png")
	}

	a.remoteLogoMu.Lock()
	defer a.remoteLogoMu.Unlock()
	if len(a.remoteLogoBitmaps) != 1 {
		t.Fatalf("cached logos = %d, want 1", len(a.remoteLogoBitmaps))
	}
	for _, bm := range a.remoteLogoBitmaps {
		w, h := bm.Size()
		if w != 256 || h != 128 {
			t.Fatalf("cached bitmap size = %dx%d, want 256x128", w, h)
		}
		if got := remoteLogoBitmapBytes(bm); got != 256*128*4 {
			t.Fatalf("cached bitmap bytes = %d, want %d", got, 256*128*4)
		}
	}
}

// Round 56 (Audit O P2 #2): Favorites supports batch selection & batch delete (without 移动分组),
// persisting via store.DeleteFavorites first so SQLite failure leaves memory untouched.
func TestRound56PagesFavoritesBatchDelete(t *testing.T) {
	a, st, inv := r56uxApp(t)
	names := []string{"收藏甲", "收藏乙", "收藏丙", "收藏丁"}
	for i, name := range names {
		ch := model.Channel{
			model.KeyName:       name,
			model.KeyURL:        fmt.Sprintf("http://live.example/fdel-%d.m3u8", i),
			model.KeyGroupTitle: "默认",
		}
		ch.EnsureKey()
		if err := st.UpsertFavorite(model.Favorite{Key: ch.Key(), Seq: i, Channel: ch}); err != nil {
			t.Fatalf("UpsertFavorite %s: %v", name, err)
		}
	}
	a.reloadFromStore()
	a.activeTab = "favorites"
	a.settings.listStyle = "宫格"
	a.batchSelectMode = true
	a.batchSelected = make(map[string]bool)

	view := ui.NewTester(a.renderFavoritesPage, 960, 700)
	if view.HasText("移动分组...") {
		t.Fatal("Favorites batch bar must not show 移动分组...")
	}

	// Select index 1 -> Shift-click index 2 -> deletes 收藏乙 and 收藏丙.
	if err := view.Click("收藏乙"); err != nil {
		t.Fatalf("click 收藏乙: %v", err)
	}
	if err := view.ClickWith(ui.Shift, "收藏丙"); err != nil {
		t.Fatalf("shift-click 收藏丙: %v", err)
	}
	if !view.HasText("已选 2 / 4 个频道") {
		t.Fatalf("want 2 / 4 selected on favorites, texts=%q", view.Texts())
	}

	revBefore := a.favoritesRev
	invBefore := *inv
	a.pendingToasts = nil
	if err := view.Click("删除选中"); err != nil {
		t.Fatalf("click 删除选中: %v", err)
	}
	// Round 58: 删除选中 asks first; one click never unfavorites a batch.
	view.Frame()
	if len(a.favorites) != 4 || !view.HasText("确认删除") {
		t.Fatalf("删除选中 must wait for confirmation, favorites=%d texts=%q", len(a.favorites), view.Texts())
	}
	if err := view.Click("确认删除"); err != nil {
		t.Fatalf("click 确认删除: %v", err)
	}

	if len(a.favorites) != 2 || a.favorites[0].Channel.Name() != "收藏甲" || a.favorites[1].Channel.Name() != "收藏丁" {
		t.Fatalf("surviving favorites = %+v, want [收藏甲, 收藏丁]", a.favorites)
	}
	if len(a.favoriteKeys) != 2 || !a.favoriteKeys[a.favorites[0].Key] || !a.favoriteKeys[a.favorites[1].Key] {
		t.Fatalf("favoriteKeys not rebuilt cleanly: %v", a.favoriteKeys)
	}
	if a.favoritesRev != revBefore+1 {
		t.Fatalf("favoritesRev = %d, want %d", a.favoritesRev, revBefore+1)
	}
	if len(a.batchSelected) != 0 {
		t.Fatalf("batchSelected must be cleared after batch delete, got %v", a.batchSelected)
	}
	if *inv <= invBefore {
		t.Fatal("batch delete on favorites must repaint other windows")
	}
	if len(a.pendingToasts) == 0 || !strings.Contains(a.pendingToasts[len(a.pendingToasts)-1].Title, "已取消收藏 2 个频道") {
		t.Fatalf("expected delete success toast, got %+v", a.pendingToasts)
	}
	persisted, err := st.ListFavorites()
	if err != nil {
		t.Fatalf("ListFavorites: %v", err)
	}
	if len(persisted) != 2 || persisted[0].Channel.Name() != "收藏甲" || persisted[1].Channel.Name() != "收藏丁" {
		t.Fatalf("SQLite surviving favorites = %+v, want [收藏甲, 收藏丁]", persisted)
	}

	// SQLite-closed rollback: memory, favoriteKeys, favoritesRev, batchSelected, and invalidations stay untouched.
	a.batchSelected[a.favorites[0].Key] = true
	origKey0, origKey1 := a.favorites[0].Key, a.favorites[1].Key
	revBefore = a.favoritesRev
	invBefore = *inv
	a.pendingToasts = nil
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if err := a.batchDeleteFavorites([]string{origKey0}); err == nil {
		t.Fatal("batchDeleteFavorites must fail when SQLite is closed")
	}
	if len(a.favorites) != 2 || a.favorites[0].Key != origKey0 || a.favorites[1].Key != origKey1 {
		t.Fatalf("a.favorites mutated on SQLite failure: %+v", a.favorites)
	}
	if !a.favoriteKeys[origKey0] || !a.favoriteKeys[origKey1] {
		t.Fatalf("a.favoriteKeys mutated on SQLite failure: %v", a.favoriteKeys)
	}
	if a.favoritesRev != revBefore {
		t.Fatalf("a.favoritesRev changed on SQLite failure: got %d, want %d", a.favoritesRev, revBefore)
	}
	if !a.batchSelected[origKey0] {
		t.Fatalf("a.batchSelected cleared on SQLite failure: %v", a.batchSelected)
	}
	if *inv != invBefore {
		t.Fatalf("invalidateOtherWindows fired %d times on SQLite failure, want 0", *inv-invBefore)
	}
	if len(a.pendingToasts) == 0 || !strings.Contains(a.pendingToasts[len(a.pendingToasts)-1].Title, "批量删除收藏失败") {
		t.Fatalf("expected error toast on SQLite failure, got %+v", a.pendingToasts)
	}
}

// Round 56 (Reviewer 14 P1 #1): Shift-click batch anchors are tracked by stable item ID and
// batch session, so filtering, deleting, reordering, or exiting/re-entering batch mode never
// extends from a stale numeric index or MyGo's leftover GridState pivot.
func TestRound56PagesBatchIDAnchorAcrossMutationsAndExit(t *testing.T) {
	styles := []string{"宫格", "单列表", "简洁"}
	for _, style := range styles {
		t.Run(style, func(t *testing.T) {
			a, _, _ := r56uxApp(t)
			a.activeTab = "channels"
			a.settings.listStyle = style
			a.batchSelectMode = true
			a.batchSelected = make(map[string]bool)
			names := []string{"频道零", "频道一", "频道二", "频道三", "频道四"}
			chs := make([]model.Channel, len(names))
			for i, name := range names {
				grp := "甲组"
				if i >= 3 {
					grp = "乙组"
				}
				chs[i] = model.Channel{
					model.KeyName:       name,
					model.KeyURL:        fmt.Sprintf("http://live.example/idanchor-%s-%d.m3u8", style, i),
					model.KeyGroupTitle: grp,
				}
			}
			cfg := &model.Config{
				ID:       "cfg-r56ux-idanchor-" + style,
				Title:    "ID锚点",
				Type:     model.ConfigTypeLocal,
				Channels: chs,
			}
			cfg.NormalizeDefaults()
			if err := a.saveAndActivateConfig(cfg, true); err != nil {
				t.Fatalf("save config: %v", err)
			}
			cur := a.findConfigByID(cfg.ID)
			idOf := func(name string) string { return cfgChannelEntryID(t, a, cfg.ID, name) }
			view := ui.NewTester(a.renderChannelsPage, 1000, 760)

			// (a) Reorder: anchor on 频道二 (idx 2), move 频道二 to idx 0, then Shift-click 频道一 (now idx 2).
			// Range must be [0..2] = {频道二, 频道零, 频道一}, NOT old idx 2 alone.
			if err := view.Click("播放 频道二"); err != nil {
				t.Fatalf("%s: click 频道二: %v", style, err)
			}
			if !a.reorderListedChannels(cur.ID, slices.Clone(cur.Channels), []int{2}, 0) {
				t.Fatalf("%s: reorder 频道二 -> 0 failed", style)
			}
			view.Frame()
			if err := view.ClickWith(ui.Shift, "播放 频道一"); err != nil {
				t.Fatalf("%s: shift-click 频道一 after reorder: %v", style, err)
			}
			if !a.batchSelected[idOf("频道二")] || !a.batchSelected[idOf("频道零")] || !a.batchSelected[idOf("频道一")] ||
				a.batchSelected[idOf("频道三")] || a.batchSelected[idOf("频道四")] {
				t.Fatalf("%s: after reorder expected {频道二,频道零,频道一}, got %v", style, a.batchSelected)
			}

			// (b) Filter hides the anchored item (频道二 is in 甲组; filter to 乙组 -> [频道三, 频道四]).
			// Shift-clicking 频道四 must treat 频道四 as fresh anchor and select ONLY 频道四 (not 频道三).
			a.selectedFilter = "乙组"
			view.Frame()
			if err := view.ClickWith(ui.Shift, "播放 频道四"); err != nil {
				t.Fatalf("%s: shift-click 频道四 after filter hid anchor: %v", style, err)
			}
			if a.batchSelected[idOf("频道三")] || !a.batchSelected[idOf("频道四")] {
				t.Fatalf("%s: expected only 频道四 selected when anchor filtered out, got %v", style, a.batchSelected)
			}
			// Subsequent Shift-click on 频道三 extends from the new anchor 频道四 -> {频道三, 频道四}.
			if err := view.ClickWith(ui.Shift, "播放 频道三"); err != nil {
				t.Fatalf("%s: shift-click 频道三 from new anchor: %v", style, err)
			}
			if !a.batchSelected[idOf("频道三")] || !a.batchSelected[idOf("频道四")] {
				t.Fatalf("%s: expected {频道三,频道四} from new anchor, got %v", style, a.batchSelected)
			}
			a.selectedFilter = ""
			clear(a.batchSelected)
			view.Frame()

			// (c) Delete the anchored item (频道零 at idx 1): Shift-clicking 频道三 must NOT reuse
			// numeric idx 1 (now 频道一); it must select ONLY 频道三.
			if err := view.Click("播放 频道零"); err != nil {
				t.Fatalf("%s: click 频道零: %v", style, err)
			}
			idZero := idOf("频道零")
			if err := a.batchDeleteChannelsFromConfig(cur.ID, map[string]bool{idZero: true}); err != nil {
				t.Fatalf("%s: delete 频道零: %v", style, err)
			}
			clear(a.batchSelected)
			view.Frame()
			if err := view.ClickWith(ui.Shift, "频道三"); err != nil {
				t.Fatalf("%s: shift-click 频道三 after deleting anchor: %v", style, err)
			}
			if a.batchSelected[idOf("频道二")] || a.batchSelected[idOf("频道一")] ||
				!a.batchSelected[idOf("频道三")] || a.batchSelected[idOf("频道四")] {
				t.Fatalf("%s: expected only 频道三 after deleting anchor, got %v", style, a.batchSelected)
			}

			// (d) Exit batch mode via 完成 and re-enter: direct cell Shift-click must NOT reuse
			// MyGo's leftover GridState pivot from the previous batch session.
			if err := view.Click("频道二"); err != nil {
				t.Fatalf("%s: direct click 频道二: %v", style, err)
			}
			if err := view.Click("完成"); err != nil {
				t.Fatalf("%s: click 完成: %v", style, err)
			}
			if a.batchSelectMode {
				t.Fatalf("%s: batchSelectMode must be false after 完成", style)
			}
			if a.homeGridState.Selection != nil || a.homeListGridState.Selection != nil || a.homeSimpleGridState.Selection != nil {
				t.Fatalf("%s: GridState.Selection must be cleared when exiting batch mode", style)
			}
			a.batchSelectMode = true
			view.Frame()
			if err := view.ClickWith(ui.Shift, "频道四"); err != nil {
				t.Fatalf("%s: direct shift-click 频道四 in fresh batch session: %v", style, err)
			}
			if a.batchSelected[idOf("频道二")] || a.batchSelected[idOf("频道一")] ||
				a.batchSelected[idOf("频道三")] || !a.batchSelected[idOf("频道四")] {
				t.Fatalf("%s: fresh batch session shift-click must select only 频道四, got %v", style, a.batchSelected)
			}
		})
	}
}

// Round 56 (Reviewer 14 P2 #2): Cmd-clicking the single last unselected cell (reaching N/N)
// must update the Shift-click anchor to that cell rather than misclassifying it as Cmd+A,
// while actual Cmd+A still preserves the existing anchor.
func TestRound56PagesCmdClickLastUnselectedUpdatesAnchor(t *testing.T) {
	styles := []string{"宫格", "单列表", "简洁"}
	for _, style := range styles {
		t.Run(style, func(t *testing.T) {
			a, _, _ := r56uxApp(t)
			a.activeTab = "channels"
			a.settings.listStyle = style
			a.batchSelectMode = true
			a.batchSelected = make(map[string]bool)
			names := []string{"频道A", "频道B", "频道C", "频道D"}
			chs := make([]model.Channel, len(names))
			for i, name := range names {
				chs[i] = model.Channel{
					model.KeyName:       name,
					model.KeyURL:        fmt.Sprintf("http://live.example/cmdlast-%s-%d.m3u8", style, i),
					model.KeyGroupTitle: "默认",
				}
			}
			cfg := &model.Config{
				ID:       "cfg-r56ux-cmdlast-" + style,
				Title:    "Cmd末项",
				Type:     model.ConfigTypeLocal,
				Channels: chs,
			}
			cfg.NormalizeDefaults()
			if err := a.saveAndActivateConfig(cfg, true); err != nil {
				t.Fatalf("save config: %v", err)
			}
			idOf := func(name string) string { return cfgChannelEntryID(t, a, cfg.ID, name) }
			view := ui.NewTester(a.renderChannelsPage, 1000, 760)

			// Select A (anchor=A), Shift-click C -> {A, B, C} (N-1 of N selected, anchor still A).
			if err := view.Click("频道A"); err != nil {
				t.Fatalf("%s: click 频道A: %v", style, err)
			}
			if err := view.ClickWith(ui.Shift, "频道C"); err != nil {
				t.Fatalf("%s: shift-click 频道C: %v", style, err)
			}
			if !view.HasText("已选 3 / 4 个频道") {
				t.Fatalf("%s: want 3 / 4 selected, texts=%q", style, view.Texts())
			}

			// Cmd-click the single last unselected cell D -> reaches 4/4 AND must move anchor to D!
			if err := view.ClickWith(ui.Cmd, "频道D"); err != nil {
				t.Fatalf("%s: cmd-click last unselected 频道D: %v", style, err)
			}
			if !view.HasText("已选 4 / 4 个频道") {
				t.Fatalf("%s: want 4 / 4 after cmd-clicking D, texts=%q", style, view.Texts())
			}

			// Shift-click B: must select [B..D] = {B, C, D} (NOT {A, B} from stale anchor A!).
			if err := view.ClickWith(ui.Shift, "频道B"); err != nil {
				t.Fatalf("%s: shift-click 频道B after cmd-click D: %v", style, err)
			}
			if a.batchSelected[idOf("频道A")] || !a.batchSelected[idOf("频道B")] ||
				!a.batchSelected[idOf("频道C")] || !a.batchSelected[idOf("频道D")] {
				t.Fatalf("%s: expected {B,C,D} anchored at D, got %v", style, a.batchSelected)
			}

			// Real Cmd+A still preserves the existing anchor: click A (anchor=A), Cmd+A (4/4),
			// then Shift-click B -> must select {A, B}.
			if err := view.Click("频道A"); err != nil {
				t.Fatalf("%s: click 频道A for Cmd+A check: %v", style, err)
			}
			view.Key(ui.Cmd, ui.KeyA)
			view.Frame()
			if !view.HasText("已选 4 / 4 个频道") {
				t.Fatalf("%s: Cmd+A must select 4 / 4, texts=%q", style, view.Texts())
			}
			if err := view.ClickWith(ui.Shift, "频道B"); err != nil {
				t.Fatalf("%s: shift-click 频道B after Cmd+A: %v", style, err)
			}
			if !a.batchSelected[idOf("频道A")] || !a.batchSelected[idOf("频道B")] ||
				a.batchSelected[idOf("频道C")] || a.batchSelected[idOf("频道D")] {
				t.Fatalf("%s: Cmd+A must preserve anchor A so shift-click B selects {A,B}, got %v", style, a.batchSelected)
			}
		})
	}
}

// Round 56 (Reviewer 14 P2 #3): a listing refresh/insertion/deletion mid-drag must cancel
// MyGo's index-based drop rather than reordering the wrong item in Channels, Favorites, and Configs,
// while a fresh drag after the refresh still works normally.
func TestRound56PagesMidDragRefreshCancelsStaleDrop(t *testing.T) {
	findRect := func(t *testing.T, view *ui.Tester, label string) ui.Rect {
		t.Helper()
		r, ok := view.Find(label)
		if !ok {
			t.Fatalf("element %q not found in texts=%q", label, view.Texts())
		}
		return r
	}

	t.Run("channels", func(t *testing.T) {
		a, _, inv := r56uxApp(t)
		a.activeTab = "channels"
		a.settings.listStyle = "简洁"
		cfg := &model.Config{
			ID:    "cfg-r56ux-middrag-ch",
			Title: "中途刷新频道",
			Type:  model.ConfigTypeLocal,
			Channels: []model.Channel{
				{model.KeyName: "频道甲", model.KeyURL: "http://live.example/md-a.m3u8", model.KeyGroupTitle: "默认"},
				{model.KeyName: "频道乙", model.KeyURL: "http://live.example/md-b.m3u8", model.KeyGroupTitle: "默认"},
				{model.KeyName: "频道丙", model.KeyURL: "http://live.example/md-c.m3u8", model.KeyGroupTitle: "默认"},
				{model.KeyName: "频道丁", model.KeyURL: "http://live.example/md-d.m3u8", model.KeyGroupTitle: "默认"},
			},
		}
		cfg.NormalizeDefaults()
		if err := a.saveAndActivateConfig(cfg, true); err != nil {
			t.Fatalf("save config: %v", err)
		}
		cur := a.findConfigByID(cfg.ID)
		view := ui.NewTester(a.renderChannelsPage, 1000, 600)

		src := findRect(t, view, "频道丙")
		dst := findRect(t, view, "频道甲")
		view.Press(src.X+src.W/2, src.Y+src.H/2)
		view.Move(src.X+src.W/2-12, src.Y+src.H/2)

		// Mid-drag insertion prepends 频道新 so index 2 is now 频道乙 instead of 频道丙.
		extra := model.Channel{model.KeyName: "频道新", model.KeyURL: "http://live.example/md-x.m3u8", model.KeyGroupTitle: "默认"}
		extra.EnsureKey()
		cur.Channels = append([]model.Channel{extra}, cur.Channels...)
		cur.NormalizeDefaults()
		view.Frame()

		beforeInv := *inv
		view.Move(dst.X+2, dst.Y+dst.H/2)
		view.Release(dst.X+2, dst.Y+dst.H/2)

		if got := r56uxChannelNames(cur.Channels); got != "频道新,频道甲,频道乙,频道丙,频道丁" {
			t.Fatalf("stale mid-drag channel drop mutated order to %q", got)
		}
		if *inv != beforeInv {
			t.Fatalf("cancelled stale channel drop invalidated %d times, want 0", *inv-beforeInv)
		}

		// A fresh drag after the refresh succeeds cleanly.
		src = findRect(t, view, "频道丁")
		dst = findRect(t, view, "频道新")
		view.Press(src.X+src.W/2, src.Y+src.H/2)
		view.Move(src.X+src.W/2-12, src.Y+src.H/2)
		view.Move(dst.X+2, dst.Y+dst.H/2)
		view.Release(dst.X+2, dst.Y+dst.H/2)
		if got := r56uxChannelNames(cur.Channels); got != "频道丁,频道新,频道甲,频道乙,频道丙" {
			t.Fatalf("fresh channel drag after refresh got %q, want 频道丁 first", got)
		}
	})

	t.Run("favorites", func(t *testing.T) {
		a, st, inv := r56uxApp(t)
		a.activeTab = "favorites"
		a.settings.listStyle = "简洁"
		for i, name := range []string{"收藏甲", "收藏乙", "收藏丙", "收藏丁"} {
			ch := model.Channel{
				model.KeyName:       name,
				model.KeyURL:        fmt.Sprintf("http://live.example/md-fav-%d.m3u8", i),
				model.KeyGroupTitle: "默认",
			}
			ch.EnsureKey()
			if err := st.UpsertFavorite(model.Favorite{Key: ch.Key(), Seq: i, Channel: ch}); err != nil {
				t.Fatalf("UpsertFavorite %s: %v", name, err)
			}
		}
		a.reloadFromStore()
		favNames := func() string {
			chs := make([]model.Channel, len(a.favorites))
			for i, f := range a.favorites {
				chs[i] = f.Channel
			}
			return r56uxChannelNames(chs)
		}
		view := ui.NewTester(a.renderFavoritesPage, 1000, 600)

		src := findRect(t, view, "收藏丙")
		dst := findRect(t, view, "收藏乙")
		view.Press(src.X+src.W/2, src.Y+src.H/2)
		view.Move(src.X+src.W/2-12, src.Y+src.H/2)

		// Mid-drag deletion drops 收藏甲 so index 2 is now 收藏丁 instead of 收藏丙.
		a.favorites = a.favorites[1:]
		a.rebuildFavoriteIndex()
		view.Frame()

		beforeInv := *inv
		view.Move(dst.X+2, dst.Y+dst.H/2)
		view.Release(dst.X+2, dst.Y+dst.H/2)
		if got := favNames(); got != "收藏乙,收藏丙,收藏丁" {
			t.Fatalf("stale mid-drag favorite drop mutated order to %q", got)
		}
		if *inv != beforeInv {
			t.Fatalf("cancelled stale favorite drop invalidated %d times, want 0", *inv-beforeInv)
		}

		// Equal-length stale listed slice with different key order is also refused by reorderListedFavorites.
		swapped := []model.Channel{a.favorites[1].Channel, a.favorites[0].Channel, a.favorites[2].Channel}
		if ok := a.reorderListedFavorites(swapped, []int{2}, 0); ok {
			t.Fatal("reorderListedFavorites must reject equal-length listing whose key order no longer matches a.favorites")
		}

		// A fresh drag after the refresh succeeds cleanly.
		src = findRect(t, view, "收藏丁")
		dst = findRect(t, view, "收藏乙")
		view.Press(src.X+src.W/2, src.Y+src.H/2)
		view.Move(src.X+src.W/2-12, src.Y+src.H/2)
		view.Move(dst.X+2, dst.Y+dst.H/2)
		view.Release(dst.X+2, dst.Y+dst.H/2)
		if got := favNames(); got != "收藏丁,收藏乙,收藏丙" {
			t.Fatalf("fresh favorite drag after refresh got %q, want 收藏丁 first", got)
		}
	})

	t.Run("configs", func(t *testing.T) {
		a, _, inv := r56uxApp(t)
		a.activeTab = "configs"
		cfgs := []*model.Config{
			{ID: "md-cfg-a", Title: "配置甲", Type: model.ConfigTypeLocal},
			{ID: "md-cfg-b", Title: "配置乙", Type: model.ConfigTypeLocal},
			{ID: "md-cfg-c", Title: "配置丙", Type: model.ConfigTypeLocal},
			{ID: "md-cfg-d", Title: "配置丁", Type: model.ConfigTypeLocal},
		}
		r56uxSaveConfigs(t, a, cfgs...)
		view := ui.NewTester(a.renderConfigsPage, 900, 700)

		src := findRect(t, view, "配置丙")
		dst := findRect(t, view, "配置甲")
		view.Press(src.X+src.W/2, src.Y+src.H/2)
		view.Move(src.X+src.W/2, src.Y+src.H/2-12)

		// Mid-drag insertion prepends 配置新 so index 2 is now 配置乙 instead of 配置丙.
		extra := &model.Config{ID: "md-cfg-x", Title: "配置新", Type: model.ConfigTypeLocal}
		extra.NormalizeDefaults()
		a.configs = append([]*model.Config{extra}, a.configs...)
		view.Frame()

		beforeInv := *inv
		view.Move(dst.X+dst.W/2, dst.Y+2)
		view.Release(dst.X+dst.W/2, dst.Y+2)
		if got := r56uxConfigIDs(a.configs); got != "md-cfg-x,md-cfg-a,md-cfg-b,md-cfg-c,md-cfg-d" {
			t.Fatalf("stale mid-drag config drop mutated order to %q", got)
		}
		if *inv != beforeInv {
			t.Fatalf("cancelled stale config drop invalidated %d times, want 0", *inv-beforeInv)
		}

		// A fresh drag after the refresh succeeds cleanly.
		src = findRect(t, view, "配置丁")
		dst = findRect(t, view, "配置新")
		view.Press(src.X+src.W/2, src.Y+src.H/2)
		view.Move(src.X+src.W/2, src.Y+src.H/2-12)
		view.Move(dst.X+dst.W/2, dst.Y+2)
		view.Release(dst.X+dst.W/2, dst.Y+2)
		if got := r56uxConfigIDs(a.configs); got != "md-cfg-d,md-cfg-x,md-cfg-a,md-cfg-b,md-cfg-c" {
			t.Fatalf("fresh config drag after refresh got %q, want md-cfg-d first", got)
		}
	})
}

// Round 56 (Reviewer 14 P2 #4): when a CAS conflict deletes the last visible drop anchor,
// reorderListedChannels must abort cleanly (never moving channels past hidden tail rows) and
// MUST still call invalidateOtherWindows() after reloading the fresher config from SQLite.
func TestRound56PagesChannelReorderCASAnchorDeletedAndInvalidates(t *testing.T) {
	a, st, inv := r56uxApp(t)
	cfg := &model.Config{
		ID:              "cfg-r56ux-cas-anchor",
		Title:           "CAS锚点",
		Type:            model.ConfigTypeLocal,
		BanCategoryList: []string{"隐藏"},
		Channels: []model.Channel{
			{model.KeyName: "可见一", model.KeyURL: "http://live.example/cas-1.m3u8", model.KeyGroupTitle: "可见"},
			{model.KeyName: "可见二", model.KeyURL: "http://live.example/cas-2.m3u8", model.KeyGroupTitle: "可见"},
			{model.KeyName: "可见三", model.KeyURL: "http://live.example/cas-3.m3u8", model.KeyGroupTitle: "可见"},
			{model.KeyName: "隐藏尾", model.KeyURL: "http://live.example/cas-h.m3u8", model.KeyGroupTitle: "隐藏"},
		},
	}
	cfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save config: %v", err)
	}
	cur := a.findConfigByID(cfg.ID)
	listed := []model.Channel{cur.Channels[0], cur.Channels[1], cur.Channels[2]} // 可见一, 可见二, 可见三

	// Concurrent writer deletes 可见三 (the last visible drop anchor!) directly in SQLite, bumping Rev.
	concurrent := cloneConfig(cur)
	concurrent.Channels = []model.Channel{cur.Channels[0], cur.Channels[1], cur.Channels[3]}
	concurrent.NormalizeDefaults()
	prep, err := store.PrepareConfigSaveNormalized(concurrent)
	if err != nil {
		t.Fatalf("prepare concurrent save: %v", err)
	}
	newRev, err := st.SavePreparedConfigCAS(prep, cur.Rev)
	if err != nil {
		t.Fatalf("concurrent CAS save: %v", err)
	}

	// Drag 可见一 (from=[0]) past the last visible channel 可见三 (to=3).
	beforeInv := *inv
	if ok := a.reorderListedChannels(cur.ID, listed, []int{0}, 3); ok {
		t.Fatal("reorderListedChannels must abort cleanly when the visible drop anchor disappeared on CAS reload")
	}
	// Reloaded order must stay 可见一,可见二,隐藏尾 (可见一 must NOT have crossed past 隐藏尾!).
	if got := r56uxChannelNames(cur.Channels); got != "可见一,可见二,隐藏尾" {
		t.Fatalf("in-memory channels = %q, want 可见一,可见二,隐藏尾", got)
	}
	saved, err := st.GetConfig(cur.ID)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if got := r56uxChannelNames(saved.Channels); got != "可见一,可见二,隐藏尾" {
		t.Fatalf("SQLite channels = %q, want 可见一,可见二,隐藏尾", got)
	}
	if cur.Rev != newRev {
		t.Fatalf("cur.Rev = %d, want reloaded rev %d", cur.Rev, newRev)
	}
	if *inv <= beforeInv {
		t.Fatal("CAS conflict reload must call invalidateOtherWindows even when the reorder aborts")
	}

	// Also verify conflict reload that discovers the config became read-only invalidates other windows.
	listed2 := []model.Channel{cur.Channels[0], cur.Channels[1]}
	ro := cloneConfig(cur)
	ro.Type = model.ConfigTypeRemote
	ro.RemoteURL = "https://example.com/readonly.m3u"
	ro.NormalizeDefaults()
	prepRO, err := store.PrepareConfigSaveNormalized(ro)
	if err != nil {
		t.Fatalf("prepare readonly save: %v", err)
	}
	roRev, err := st.SavePreparedConfigCAS(prepRO, cur.Rev)
	if err != nil {
		t.Fatalf("readonly CAS save: %v", err)
	}
	beforeInv = *inv
	if ok := a.reorderListedChannels(cur.ID, listed2, []int{1}, 0); ok {
		t.Fatal("reorderListedChannels must abort when CAS reload finds config became read-only")
	}
	if cur.Rev != roRev || cur.Type != model.ConfigTypeRemote {
		t.Fatalf("expected reloaded read-only config rev=%d, got rev=%d type=%v", roRev, cur.Rev, cur.Type)
	}
	if *inv <= beforeInv {
		t.Fatal("CAS conflict reload becoming read-only must still call invalidateOtherWindows")
	}
}

// Round 56 (Reviewer 14 P2 #5): batch-deleting the last remaining favorite must exit batch
// mode cleanly so the empty favorites view never strands the user without a 完成 button.
func TestRound56PagesBatchDeleteLastFavoriteExitsBatchMode(t *testing.T) {
	a, st, _ := r56uxApp(t)
	for i, name := range []string{"收藏独苗一", "收藏独苗二"} {
		ch := model.Channel{
			model.KeyName:       name,
			model.KeyURL:        fmt.Sprintf("http://live.example/lastfav-%d.m3u8", i),
			model.KeyGroupTitle: "默认",
		}
		ch.EnsureKey()
		if err := st.UpsertFavorite(model.Favorite{Key: ch.Key(), Seq: i, Channel: ch}); err != nil {
			t.Fatalf("UpsertFavorite %s: %v", name, err)
		}
	}
	a.reloadFromStore()
	a.activeTab = "favorites"
	a.settings.listStyle = "宫格"
	a.batchSelectMode = true
	a.batchSelected = make(map[string]bool)

	view := ui.NewTester(a.renderFavoritesPage, 960, 700)
	if err := view.Click("全选当前"); err != nil {
		t.Fatalf("click 全选当前: %v", err)
	}
	if err := view.Click("删除选中"); err != nil {
		t.Fatalf("click 删除选中: %v", err)
	}
	// Round 58: batch deletion needs the destructive confirmation.
	view.Frame()
	if len(a.favorites) != 2 || !view.HasText("确认删除") {
		t.Fatalf("删除选中 must wait for confirmation, favorites=%d texts=%q", len(a.favorites), view.Texts())
	}
	if err := view.Click("确认删除"); err != nil {
		t.Fatalf("click 确认删除: %v", err)
	}
	if len(a.favorites) != 0 {
		t.Fatalf("expected 0 favorites left, got %d", len(a.favorites))
	}
	if a.batchSelectMode {
		t.Fatal("batchSelectMode must become false after deleting the last favorite")
	}
	if len(a.batchSelected) != 0 {
		t.Fatalf("batchSelected must be empty, got %v", a.batchSelected)
	}
	if a.favGridState.Selection != nil {
		t.Fatal("favGridState.Selection must be cleared when favorites become empty")
	}
	if !view.HasText("右键频道可收藏") {
		t.Fatalf("expected empty favorites message, texts=%q", view.Texts())
	}

	// Defense-in-depth: even if batchSelectMode was somehow left true on an empty favorites page,
	// renderFavoritesPage clears it so the user is never stranded.
	a.batchSelectMode = true
	a.batchSelected["stale"] = true
	view.Frame()
	if a.batchSelectMode || len(a.batchSelected) != 0 {
		t.Fatalf("renderFavoritesPage empty state must clear stale batchSelectMode/batchSelected, got mode=%v sel=%v",
			a.batchSelectMode, a.batchSelected)
	}
}

// Round 56 (Reviewer 14 P2 #6): concurrent remote logo downloads/decodes/downscales are
// capped at maxConcurrentRemoteLogoFetches even under a large burst of cache misses, while
// every requested logo still completes and caches cleanly without permanent misses.
func TestRound56PagesRemoteLogoConcurrencyCapped(t *testing.T) {
	const burst = 18
	pngBytes := r56uxPNG(t, 32, 32)

	var inFlight atomic.Int32
	var maxSeen atomic.Int32
	arrived := make(chan struct{}, burst)
	gate := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxSeen.Load()
			if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
				break
			}
		}
		arrived <- struct{}{}
		<-gate
		inFlight.Add(-1)
		_, _ = w.Write(pngBytes)
	}))
	defer srv.Close()

	a := newAppWithStore(openMemoryStore(t))
	t.Cleanup(a.shutdown)
	a.httpClient = srv.Client()
	done := make(chan struct{}, burst)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) {
		fn()
		done <- struct{}{}
	}})

	for i := range burst {
		a.getRemoteLogoBitmapWithContext(nil, nil, nil, fmt.Sprintf("%s/logo-%d.png", srv.URL, i))
	}

	// Wait until the full worker cap has reached the server.
	for range maxConcurrentRemoteLogoFetches {
		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %d concurrent fetches to reach server (saw %d)",
				maxConcurrentRemoteLogoFetches, maxSeen.Load())
		}
	}
	// Hold the gate briefly to verify no additional goroutines bypass the cap.
	time.Sleep(60 * time.Millisecond)
	if cur := inFlight.Load(); cur != maxConcurrentRemoteLogoFetches {
		close(gate)
		t.Fatalf("concurrent in-flight fetches = %d, want exact cap %d", cur, maxConcurrentRemoteLogoFetches)
	}
	if peak := maxSeen.Load(); peak > maxConcurrentRemoteLogoFetches {
		close(gate)
		t.Fatalf("peak concurrent remote logo fetches = %d, exceeds cap %d", peak, maxConcurrentRemoteLogoFetches)
	}

	// Unblock and verify all burst logos complete and are cached.
	close(gate)
	for range burst {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for capped remote logo burst to finish")
		}
	}
	if peak := maxSeen.Load(); peak > maxConcurrentRemoteLogoFetches {
		t.Fatalf("peak concurrent remote logo fetches = %d, exceeds cap %d", peak, maxConcurrentRemoteLogoFetches)
	}
	a.remoteLogoMu.Lock()
	cached := len(a.remoteLogoBitmaps)
	pending := len(a.remoteLogoInFlight)
	a.remoteLogoMu.Unlock()
	if cached != burst || pending != 0 {
		t.Fatalf("after burst: cached=%d pending=%d, want cached=%d pending=0", cached, pending, burst)
	}
}
