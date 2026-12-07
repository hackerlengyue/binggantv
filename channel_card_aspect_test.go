package main

import (
	"fmt"
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/source"
)

// These tests pin the Fix 4 invariant: a grid card's thumbnail keeps its
// design aspect ratio at every window width. A GridView cell is Grow(1) and
// Basis(0), so a cell can be far wider than the 208/172 DIP minimum before a
// column is added; the card must cap its width at the size that fills the
// fixed row height instead of stretching with the cell.

const (
	channelThumbAspect = 16.0 / 9.0
	vodPosterAspect    = 2.0 / 3.0
)

// testerCard pairs the two boxes a rendered grid card exposes to the tester:
// the GridView cell (labeled with the item name) and the thumbnail/poster
// button (labeled by the card's play action).
type testerCard struct {
	name  string
	cell  ui.Rect
	media ui.Rect
}

func settleFrames(tt *ui.Tester, n int) {
	for range n {
		tt.Frame()
	}
}

// resizeTester resizes and renders enough frames for the grid to rebuild its
// rows at the new width (the column count and visible row range follow the
// previous frame's width).
func resizeTester(tt *ui.Tester, w, h int) {
	tt.SetSize(w, h)
	settleFrames(tt, 3)
}

func collectTesterCards(tt *ui.Tester, mediaPrefix string, names []string) []testerCard {
	cards := make([]testerCard, 0, len(names))
	for _, name := range names {
		cell, ok := tt.Find(name)
		if !ok {
			continue
		}
		media, ok := tt.Find(mediaPrefix + name)
		if !ok {
			continue
		}
		cards = append(cards, testerCard{name: name, cell: cell, media: media})
	}
	return cards
}

// cardsInRow returns the cards sharing the topmost (or bottommost) thumbnail
// edge. Rows at the scroll edges are fully visible, while rows in between can
// be clipped by the viewport and their measured rects would be shortened.
func cardsInRow(cards []testerCard, top bool) []testerCard {
	if len(cards) == 0 {
		return nil
	}
	y := cards[0].media.Y
	for _, c := range cards[1:] {
		if top {
			y = min(y, c.media.Y)
		} else {
			y = max(y, c.media.Y)
		}
	}
	var row []testerCard
	for _, c := range cards {
		if abs32(c.media.Y-y) <= 0.5 {
			row = append(row, c)
		}
	}
	return row
}

func checkChannelCardBox(t *testing.T, label string, c testerCard) {
	t.Helper()
	if abs32(c.cell.H-152) > 0.5 {
		t.Fatalf("%s: card %q cell height %.2f, want the fixed 152 DIP grid row (cell=%+v)", label, c.name, c.cell.H, c.cell)
	}
	if c.cell.W < 207.5 {
		t.Fatalf("%s: card %q cell width %.2f, want at least the 208 DIP GridView minimum", label, c.name, c.cell.W)
	}
	r := c.media
	if r.W <= 0 || r.H <= 0 {
		t.Fatalf("%s: card %q thumbnail has no visible area: %+v", label, c.name, r)
	}
	if ratio := r.W / r.H; abs32(ratio-float32(channelThumbAspect)) > 0.05 {
		t.Fatalf("%s: card %q thumbnail %.1fx%.1f has aspect %.3f, want 16:9 %.3f (±0.05): the card stretched with its cell",
			label, c.name, r.W, r.H, ratio, channelThumbAspect)
	}
	// The card fills the cell's content box (2 DIP border each side) until it
	// reaches the 16:9 width that fits the row, then stays there centered.
	innerW := c.cell.W - 4
	wantW := min(innerW, channelCardMaxWidth)
	if abs32(r.W-wantW) > 1 {
		t.Fatalf("%s: card %q thumbnail width %.2f, want %.2f (min(cell inner %.2f, cap %.2f))",
			label, c.name, r.W, wantW, innerW, channelCardMaxWidth)
	}
	if abs32((c.cell.X+c.cell.W/2)-(r.X+r.W/2)) > 1 {
		t.Fatalf("%s: card %q is not centered in its cell: cell center %.2f, card center %.2f",
			label, c.name, c.cell.X+c.cell.W/2, r.X+r.W/2)
	}
	if r.Y < c.cell.Y+1 || r.Y > c.cell.Y+2.5 {
		t.Fatalf("%s: card %q starts at y=%.2f, want the cell content top %.2f", label, c.name, r.Y, c.cell.Y+2)
	}
	// The 24 DIP title row after the 6 DIP gap must stay inside the cell: the
	// thumbnail can never grow tall enough to push the footer past the border.
	footerSpace := (c.cell.Y + c.cell.H - 2) - (r.Y + r.H + 6)
	if footerSpace < 24-0.75 {
		t.Fatalf("%s: card %q leaves %.2f DIP below the thumbnail, too little for the 6 DIP gap and 24 DIP title row",
			label, c.name, footerSpace)
	}
	if r.W >= channelCardMaxWidth-0.5 && abs32(footerSpace-24) > 0.75 {
		t.Fatalf("%s: capped card %q leaves %.2f DIP for the 24 DIP title row, want 24", label, c.name, footerSpace)
	}
}

func checkPosterCardBox(t *testing.T, label string, c testerCard) {
	t.Helper()
	if abs32(c.cell.H-256) > 0.5 {
		t.Fatalf("%s: card %q cell height %.2f, want the fixed 256 DIP grid row (cell=%+v)", label, c.name, c.cell.H, c.cell)
	}
	r := c.media
	if r.W <= 0 || r.H <= 0 {
		t.Fatalf("%s: card %q poster has no visible area: %+v", label, c.name, r)
	}
	if ratio := r.W / r.H; abs32(ratio-float32(vodPosterAspect)) > 0.05 {
		t.Fatalf("%s: card %q poster %.1fx%.1f has aspect %.3f, want 2:3 %.3f (±0.05): the poster stretched with its cell",
			label, c.name, r.W, r.H, ratio, vodPosterAspect)
	}
	innerW := c.cell.W - 4
	wantW := min(innerW, vodPosterCardMaxWidth)
	if abs32(r.W-wantW) > 1 {
		t.Fatalf("%s: card %q poster width %.2f, want %.2f (min(cell inner %.2f, cap %.2f))",
			label, c.name, r.W, wantW, innerW, vodPosterCardMaxWidth)
	}
	if abs32(r.H-224) > 1 {
		t.Fatalf("%s: card %q poster height %.2f, want the 224 DIP that fits the row", label, c.name, r.H)
	}
	if abs32((c.cell.X+c.cell.W/2)-(r.X+r.W/2)) > 1 {
		t.Fatalf("%s: card %q is not centered in its cell: cell center %.2f, card center %.2f",
			label, c.name, c.cell.X+c.cell.W/2, r.X+r.W/2)
	}
	if r.Y < c.cell.Y+1 || r.Y > c.cell.Y+2.5 {
		t.Fatalf("%s: card %q starts at y=%.2f, want the cell content top %.2f", label, c.name, r.Y, c.cell.Y+2)
	}
	footerSpace := (c.cell.Y + c.cell.H - 2) - (r.Y + r.H + 6)
	if footerSpace < 22-0.75 {
		t.Fatalf("%s: card %q leaves %.2f DIP below the poster, too little for the 6 DIP gap and 22 DIP title row",
			label, c.name, footerSpace)
	}
	if r.W >= vodPosterCardMaxWidth-0.5 && abs32(footerSpace-22) > 0.75 {
		t.Fatalf("%s: capped card %q leaves %.2f DIP for the 22 DIP title row, want 22", label, c.name, footerSpace)
	}
}

// TestChannelCardAspectRatioAcrossResize renders the real channel card grid
// focused at widths that cross several GridView column breakpoints and checks
// every visible card in the top and bottom rows.
func TestChannelCardAspectRatioAcrossResize(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"

	cfg := a.findConfigByID("cfg-3")
	// 47 is prime, so the last row is short at every multi-column width.
	channels := cfg.Channels[:47]
	proj := buildChannelProjection(channels, 1, false)
	names := make([]string, len(channels))
	for i, ch := range channels {
		names[i] = ch.Name()
	}

	var gs ui.GridState
	selected := ""
	tt := ui.NewTester(func(c *ui.Context) {
		a.renderChannelCardGridView(c, cfg.ID, &proj, "aspect", &gs, &selected, false, false)
	}, 900, 640)
	settleFrames(tt, 2)

	// 468 and 900 sit just past a column breakpoint, where a cell's content
	// box is still narrower than the 16:9 cap (the card fills the cell); the
	// others are wide enough for the cap to engage.
	for _, width := range []int{420, 468, 620, 660, 840, 900, 1050, 1280} {
		gs.ScrollTo(0, ui.Start)
		resizeTester(tt, width, 640)

		cards := collectTesterCards(tt, "播放 ", names)
		if len(cards) < 2 {
			t.Fatalf("width %d: only %d cards rendered (texts=%q)", width, len(cards), tt.Texts())
		}
		top := cardsInRow(cards, true)
		for _, c := range top {
			checkChannelCardBox(t, fmt.Sprintf("width %d top row", width), c)
		}
		topCount := len(top)

		// The short last row must hold its shape too.
		gs.ScrollTo(len(channels)-1, ui.End)
		settleFrames(tt, 3)
		cards = collectTesterCards(tt, "播放 ", names)
		last := cardsInRow(cards, false)
		if len(last) == 0 {
			t.Fatalf("width %d: no cards rendered after scrolling to the last row", width)
		}
		wantLast := len(channels) % topCount
		if wantLast == 0 {
			wantLast = topCount
		}
		if len(last) != wantLast {
			t.Fatalf("width %d: last row has %d cards, want %d (of %d items at %d columns)", width, len(last), wantLast, len(channels), topCount)
		}
		for _, c := range last {
			checkChannelCardBox(t, fmt.Sprintf("width %d last row", width), c)
		}
		t.Logf("width %d: %d columns, %d cards in the last row", width, topCount, len(last))
	}
}

// TestChannelCardAspectRatioFullHomeSidebarStates is the same invariant on
// the real home page, with the sidebar both expanded and collapsed, so the
// content pane itself supplies the widths that cross column breakpoints.
func TestChannelCardAspectRatioFullHomeSidebarStates(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	cfg := a.findConfigByID("cfg-3")
	names := make([]string, len(cfg.Channels))
	for i, ch := range cfg.Channels {
		names[i] = ch.Name()
	}

	tt := ui.NewTester(a.view, 1080, 680)
	settleFrames(tt, 2)

	for _, collapsed := range []bool{false, true} {
		a.setCollapsed(collapsed)
		settleFrames(tt, 2)
		for _, width := range []int{720, 960, 1280} {
			a.homeGridState.ScrollTo(0, ui.Start)
			resizeTester(tt, width, 640)
			label := fmt.Sprintf("home width %d collapsed=%v", width, collapsed)

			cards := collectTesterCards(tt, "播放 ", names)
			if len(cards) < 2 {
				t.Fatalf("%s: only %d cards rendered (texts=%q)", label, len(cards), tt.Texts())
			}
			top := cardsInRow(cards, true)
			for _, c := range top {
				checkChannelCardBox(t, label+" top row", c)
			}
			topCount := len(top)

			a.homeGridState.ScrollTo(len(names)-1, ui.End)
			settleFrames(tt, 3)
			cards = collectTesterCards(tt, "播放 ", names)
			last := cardsInRow(cards, false)
			if len(last) == 0 {
				t.Fatalf("%s: no cards rendered after scrolling to the last row", label)
			}
			wantLast := len(names) % topCount
			if wantLast == 0 {
				wantLast = topCount
			}
			if len(last) != wantLast {
				t.Fatalf("%s: last row has %d cards, want %d (of %d items at %d columns)", label, len(last), wantLast, len(names), topCount)
			}
			for _, c := range last {
				checkChannelCardBox(t, label+" last row", c)
			}
		}
	}
}

// TestChannelCardInteractionsAfterResize keeps click-to-play and 2D keyboard
// selection working once the card is narrower than its cell.
func TestChannelCardInteractionsAfterResize(t *testing.T) {
	a, cfg, names := newAspectTestChannelsApp(t, "点击")
	opened := 0
	a.setWindowHooks(windowHooks{openPlayer: func() { opened++ }})
	proj := buildChannelProjection(cfg.Channels, 1, false)

	var gs ui.GridState
	selected := ""
	tt := ui.NewTester(func(c *ui.Context) {
		a.renderChannelCardGridView(c, cfg.ID, &proj, "interact", &gs, &selected, false, true)
	}, 900, 640)
	// Two columns: the cell is far wider than the capped card.
	resizeTester(tt, 660, 640)

	if err := tt.Click("播放 " + names[1]); err != nil {
		t.Fatalf("click card 2 after resize: %v", err)
	}
	settleFrames(tt, 2)
	if opened != 1 || a.player.channel == nil || a.player.channel.Name() != names[1] {
		t.Fatalf("click after resize opened=%d channel=%v, want %q", opened, a.player.channel, names[1])
	}
	if selected != proj.itemIDs[1] {
		t.Fatalf("click after resize selected %q, want %q", selected, proj.itemIDs[1])
	}

	tt.Key(0, ui.KeyRight)
	settleFrames(tt, 2)
	if selected != proj.itemIDs[2] {
		t.Fatalf("Right after resize selected %q, want %q", selected, proj.itemIDs[2])
	}
}

// TestChannelCardDragReorderAfterResize drops a card on a wider cell's
// neighbor: MyGo's Reorder callback must still fire with the right indices.
func TestChannelCardDragReorderAfterResize(t *testing.T) {
	a, cfg, names := newAspectTestChannelsApp(t, "拖拽")
	proj := buildChannelProjection(cfg.Channels, 1, false)

	var gs ui.GridState
	selected := ""
	tt := ui.NewTester(func(c *ui.Context) {
		a.renderChannelCardGridView(c, cfg.ID, &proj, "reorder", &gs, &selected, false, true)
	}, 900, 640)
	resizeTester(tt, 900, 640)

	cards := collectTesterCards(tt, "播放 ", names)
	first := cardsInRow(cards, true)
	if len(first) < 3 {
		t.Fatalf("expected at least 3 cards in the first row, got %d", len(first))
	}
	from, to := first[0].media, first[2].media
	x0, y0 := from.X+from.W/2, from.Y+from.H/2
	x1, y1 := to.X+to.W/2, to.Y+to.H/2
	tt.Press(x0, y0)
	tt.Move(x1, y1)
	settleFrames(tt, 1)
	tt.Release(x1, y1)
	settleFrames(tt, 2)

	got := make([]string, len(cfg.Channels))
	for i, ch := range cfg.Channels {
		got[i] = ch.Name()
	}
	idx := slices.Index(got, names[0])
	if idx <= 0 {
		t.Fatalf("drag-reorder left %q at index %d, order=%v", names[0], idx, got)
	}
	// Nothing else may move: the drag moves the pressed item alone.
	var rest []string
	for _, name := range got {
		if name != names[0] {
			rest = append(rest, name)
		}
	}
	wantRest := slices.Clone(names[1:])
	if !slices.Equal(rest, wantRest) {
		t.Fatalf("drag-reorder disturbed other channels: got %v, want %v after moving %q", rest, wantRest, names[0])
	}
}

// TestChannelCardMarqueeAfterResize checks that batch-mode hit boxes follow
// the centered cards and that a drag box still selects them.
func TestChannelCardMarqueeAfterResize(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.batchSelectMode = true
	cfg := a.findConfigByID("cfg-3")

	tt := ui.NewTester(a.view, 1080, 680)
	settleFrames(tt, 2)
	// Resize until two columns make the cells much wider than the cards.
	resizeTester(tt, 840, 640)

	painted := a.pagesExtra().marqueePainted["home"]
	if len(painted) < 2 {
		t.Fatalf("marquee registered %d cards after resize, want at least 2", len(painted))
	}

	// The batch-mode checkbox lives in the same fixed 24 DIP footer row, so
	// the thumbnail must keep its 16:9 shape here too.
	names := make([]string, len(cfg.Channels))
	for i, ch := range cfg.Channels {
		names[i] = ch.Name()
	}
	cards := collectTesterCards(tt, "播放 ", names)
	if len(cards) < 2 {
		t.Fatalf("batch mode rendered %d cards after resize, want at least 2", len(cards))
	}
	for _, c := range cardsInRow(cards, true) {
		checkChannelCardBox(t, "batch mode", c)
	}

	byEID := make(map[string]string, len(cfg.Channels))
	for _, ch := range cfg.Channels {
		byEID[itemSelectionID(ch, false)] = ch.Name()
	}
	// Every registered hit box must cover the visible card exactly.
	checked := 0
	for eid, entry := range painted {
		if entry.card.H <= 0 || abs32(entry.card.H-148) > 0.5 {
			continue // clipped by the viewport; only whole cards can be measured
		}
		name, ok := byEID[eid]
		if !ok {
			continue
		}
		media, ok := tt.Find("播放 " + name)
		if !ok {
			continue
		}
		if abs32(entry.card.W-media.W) > 1 || abs32(entry.card.Y-media.Y) > 0.5 {
			t.Fatalf("card %q marquee box %+v does not match its thumbnail %+v", name, entry.card, media)
		}
		checked++
	}
	if checked == 0 {
		t.Fatalf("no complete marquee hit box matched a rendered card (painted=%d)", len(painted))
	}

	// Drag a box from one card to the neighbor in the same row.
	type paintedCard struct {
		eid string
		r   ui.Rect
	}
	var row []paintedCard
	for eid, entry := range painted {
		if entry.card.H > 0 && abs32(entry.card.H-148) <= 0.5 && entry.card.W > 0 {
			row = append(row, paintedCard{eid: eid, r: entry.card})
		}
	}
	slices.SortFunc(row, func(a, b paintedCard) int {
		if d := int(a.r.Y - b.r.Y); d != 0 {
			return d
		}
		return int(a.r.X - b.r.X)
	})
	var pair []paintedCard
	for i := 0; i+1 < len(row); i++ {
		if abs32(row[i].r.Y-row[i+1].r.Y) <= 0.5 && row[i+1].r.X > row[i].r.X {
			pair = row[i : i+2]
			break
		}
	}
	if len(pair) != 2 {
		t.Fatalf("no two side-by-side cards to marquee over (%d complete cards)", len(row))
	}
	x0, y0 := pair[0].r.X+pair[0].r.W/2, pair[0].r.Y+pair[0].r.H/2
	x1, y1 := pair[1].r.X+pair[1].r.W/2, pair[1].r.Y+pair[1].r.H/2
	tt.Press(x0, y0)
	tt.Move(x1, y1)
	settleFrames(tt, 1)
	tt.Release(x1, y1)
	settleFrames(tt, 2)
	if !a.batchSelected[pair[0].eid] || !a.batchSelected[pair[1].eid] {
		t.Fatalf("marquee drag after resize selected %d cards, want both %v", len(a.batchSelected), []string{pair[0].eid, pair[1].eid})
	}
}

// newAspectTestChannelsApp builds a writable local config whose channel names
// make the grid labels unique.
func newAspectTestChannelsApp(t *testing.T, prefix string) (*app, *model.Config, []string) {
	t.Helper()
	a := newApp()
	t.Cleanup(a.shutdown)
	a.settings.language = "简体中文"
	cfg := &model.Config{
		ID:       "cfg-aspect-" + prefix,
		Title:    prefix,
		Type:     model.ConfigTypeLocal,
		Selected: true,
	}
	cfg.Channels = make([]model.Channel, 8)
	names := make([]string, len(cfg.Channels))
	for i := range cfg.Channels {
		name := fmt.Sprintf("%s频道 %d", prefix, i+1)
		ch := model.Channel{
			model.KeyName:       name,
			model.KeyURL:        fmt.Sprintf("http://example.test/%s/%d.m3u8", prefix, i+1),
			model.KeyGroupTitle: "测试",
		}
		ch.EnsureEntryID(fmt.Sprintf("%s-entry-%d", prefix, i+1))
		cfg.Channels[i] = ch
		names[i] = name
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID
	a.markConfigChannelsLoaded(cfg.ID)
	return a, cfg, names
}

func newVODSeriesAspectApp(t *testing.T) (*app, *model.Config, []string, []string) {
	t.Helper()
	a := newApp()
	t.Cleanup(a.shutdown)
	a.settings.language = "简体中文"
	cfg := &model.Config{
		ID:        "cfg-aspect-vod",
		Title:     "点播测试",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "http://127.0.0.1:1/portal",
		Username:  "u",
		Password:  "p",
		Selected:  true,
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID
	a.markConfigChannelsLoaded(cfg.ID)

	// 29 items: the last row is short at every multi-column width.
	const n = 29
	vodNames := make([]string, n)
	vodItems := make([]model.Channel, n)
	for i := range vodItems {
		name := fmt.Sprintf("点播影片 %d", i+1)
		ch := model.Channel{
			model.KeyName:       name,
			model.KeyGroupTitle: "电影",
			model.KeyVODYear:    "2024",
		}
		ch.EnsureEntryID(fmt.Sprintf("aspect-vod-%d", i+1))
		vodItems[i] = ch
		vodNames[i] = name
	}
	vod := a.vodCacheEntryFor(cfg)
	vod.cats = []string{"电影"}
	vod.items = vodItems
	vod.loaded = true

	seriesNames := make([]string, n)
	seriesItems := make([]source.SeriesItem, n)
	for i := range seriesItems {
		name := fmt.Sprintf("剧集片名 %d", i+1)
		seriesItems[i] = source.SeriesItem{
			SeriesID:     fmt.Sprintf("aspect-series-%d", i+1),
			Name:         name,
			CategoryName: "剧集",
			ReleaseDate:  "2024-01-01",
		}
		seriesNames[i] = name
	}
	series := a.seriesCacheEntryFor(cfg)
	series.cats = []string{"剧集"}
	series.items = seriesItems
	series.loaded = true

	a.setHomeMediaMode(cfg, homeModeVOD)
	return a, cfg, vodNames, seriesNames
}

// TestVODSeriesPosterAspectRatioAcrossResize renders the VOD and Series
// catalog grids with the sidebar expanded and collapsed, checks the top and
// last rows at several widths, and keeps the 2:3 poster at the fixed row
// height.
func TestVODSeriesPosterAspectRatioAcrossResize(t *testing.T) {
	a, cfg, vodNames, seriesNames := newVODSeriesAspectApp(t)
	tt := ui.NewTester(a.view, 1080, 680)
	settleFrames(tt, 2)

	modes := []struct {
		name  string
		tab   int
		media string
		names []string
	}{
		{"vod", homeModeVOD, "播放 ", vodNames},
		{"series", homeModeSeries, "选择季和剧集 ", seriesNames},
	}

	for _, mode := range modes {
		a.setHomeMediaMode(cfg, mode.tab)
		settleFrames(tt, 2)
		for _, collapsed := range []bool{false, true} {
			a.setCollapsed(collapsed)
			settleFrames(tt, 2)
			for _, width := range []int{720, 960, 1280} {
				st := a.vodSeries()
				var gs *ui.GridState
				if mode.tab == homeModeVOD {
					gs = st.vodGridState
				} else {
					gs = st.seriesGridState
				}
				if gs == nil {
					t.Fatalf("%s: grid state missing before resize", mode.name)
				}
				gs.ScrollTo(0, ui.Start)
				resizeTester(tt, width, 640)

				label := fmt.Sprintf("%s width %d collapsed=%v", mode.name, width, collapsed)
				cards := collectTesterCards(tt, mode.media, mode.names)
				if len(cards) < 2 {
					t.Fatalf("%s: only %d cards rendered (texts=%q)", label, len(cards), tt.Texts())
				}
				top := cardsInRow(cards, true)
				for _, c := range top {
					checkPosterCardBox(t, label+" top row", c)
				}
				topCount := len(top)

				gs.ScrollTo(len(mode.names)-1, ui.End)
				settleFrames(tt, 3)
				cards = collectTesterCards(tt, mode.media, mode.names)
				last := cardsInRow(cards, false)
				if len(last) == 0 {
					t.Fatalf("%s: no cards rendered after scrolling to the last row", label)
				}
				wantLast := len(mode.names) % topCount
				if wantLast == 0 {
					wantLast = topCount
				}
				if len(last) != wantLast {
					t.Fatalf("%s: last row has %d cards, want %d (of %d items at %d columns)", label, len(last), wantLast, len(mode.names), topCount)
				}
				for _, c := range last {
					checkPosterCardBox(t, label+" last row", c)
				}
			}
		}
	}
}
