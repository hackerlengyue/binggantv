package nav

import (
	"strconv"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type PaginationAlign int

const (
	AlignNone PaginationAlign = iota
	AlignStart
	AlignCenter
	AlignEnd
)

type PaginationProps struct {
	// Total is the number of items paged through.
	Total int
	// PageSize is how many items a page holds: 10 when zero.
	PageSize int
	// ShowLessItems shows one page on each side of the current page instead of two, and the
	// ellipses jump 3 pages instead of 5.
	ShowLessItems bool
	// ShowTotal, if set, gives the text before the pages from the total and the 1-based range of
	// items on the current page.
	ShowTotal func(total, from, to int) string
	// HideOnSinglePage hides the pager when every item fits on one page.
	HideOnSinglePage bool
	// Disabled dims the pager and keeps its pages from being chosen.
	Disabled bool
	// Size is Middle (28 DIP items) or Small (24).
	Size theme.Size
	// Align stretches the pager across its parent and puts it at the start, center or end.
	Align PaginationAlign
}

type pageItem int

const (
	ellipsisPrev pageItem = -1
	ellipsisNext pageItem = -2
)

func pageItems(current, count, buffer int) []pageItem {
	if count <= 1 {
		return []pageItem{1}
	}
	items := []pageItem{1}
	start, end := max(2, current-buffer), min(count-1, current+buffer)
	if start > 2 {
		items = append(items, ellipsisPrev)
	}
	for p := start; p <= end; p++ {
		items = append(items, pageItem(p))
	}
	if end < count-1 {
		items = append(items, ellipsisNext)
	}
	return append(items, pageItem(count))
}

var pageTransition = ui.Animate(&ui.Transition{
	Animation: ui.Animation{Duration: 150 * time.Millisecond, Ease: motion.EaseOut},
	Colors:    true,
})

// Pagination pages through p.Total items, of which *current is the 1-based page shown: previous and
// next buttons, the first and last pages, the pages around the current one, and ellipses between
// that jump several pages and show a double chevron under the pointer.
func Pagination(current *ui.Signal[int], p PaginationProps) ui.Element {
	size := p.PageSize
	if size <= 0 {
		size = 10
	}
	count := max(1, (p.Total+size-1)/size)
	buffer, jump := 2, 5
	if p.ShowLessItems {
		buffer, jump = 1, 3
	}
	side, fontSize := float32(28), float32(13)
	if p.Size == theme.Small {
		side, fontSize = 24, 12
	}

	root := ui.Row().Style(s.Gap(4), s.Align(s.Center))
	root.Label(func() string { return l10n.Text("pagination") })
	if p.HideOnSinglePage && count == 1 {
		return root
	}
	switch p.Align {
	case AlignStart:
		root.Style(s.AlignSelf(s.Stretch), s.Justify(s.Start))
	case AlignCenter:
		root.Style(s.AlignSelf(s.Stretch), s.Justify(s.Center))
	case AlignEnd:
		root.Style(s.AlignSelf(s.Stretch), s.Justify(s.End))
	}
	clamp := func(page int) int { return min(max(page, 1), count) }
	if current != nil {
		ui.Watch(current.Get, func(v, _ int) {
			if c := clamp(v); c != v {
				current.Set(c)
			}
		})
	}
	cur := func() int { return clamp(current.Get()) }
	curPeek := func() int { return clamp(current.Peek()) }
	goTo := func(page int) { current.Set(clamp(page)) }

	root.Children(func() {
		if p.ShowTotal != nil {
			ui.Text(func() string {
				page := cur()
				from, to := (page-1)*size+1, min(page*size, p.Total)
				if p.Total == 0 {
					from = 0
				}
				return p.ShowTotal(p.Total, from, to)
			}).Style(
				s.FontSize(12),
				s.Margin(0, 8, 0, 0),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
			)
		}
		prev := pagerButton(
			func() string { return l10n.Text("paginationPrevious") },
			func() bool { return p.Disabled || cur() <= 1 },
			func() bool { return false },
			side, fontSize,
			func() { goTo(curPeek() - 1) },
		)
		prev.Children(func() { ui.Icon(lucide.ChevronLeft()).Style(s.FontSize(fontSize + 3)) })

		ui.For(
			func() []pageItem { return pageItems(cur(), count, buffer) },
			func(it pageItem) pageItem { return it },
			func(it pageItem) {
				switch it {
				case ellipsisPrev, ellipsisNext:
					label, icon, delta := func() string {
						return l10n.Format("paginationNextPages", map[string]any{"count": jump})
					}, lucide.ChevronsRight, jump
					if it == ellipsisPrev {
						label, icon, delta = func() string {
							return l10n.Format("paginationPreviousPages", map[string]any{"count": jump})
						}, lucide.ChevronsLeft, -jump
					}
					e := pagerEllipsis(label, p.Disabled, side, func() { goTo(curPeek() + delta) })
					hover := ui.NewSignal(false)
					e.OnHover(hover.Set)
					e.Children(func() {
						ui.Show(hover.Get, func() {
							ui.Icon(icon()).Style(s.FontSize(14))
						}, func() {
							ui.Text("•••").Style(s.FontSize(8), s.LetterSpacing(2), s.Margin(0, 0, 0, 2))
						})
					})
				default:
					target := int(it)
					b := pagerButton(
						func() string { return strconv.Itoa(target) },
						func() bool { return p.Disabled },
						func() bool { return cur() == target },
						side, fontSize,
						func() { goTo(target) },
					)
					b.Children(func() {
						ui.Text(strconv.Itoa(target)).Style(s.FontFeatures("tnum"))
					})
				}
			},
		)

		next := pagerButton(
			func() string { return l10n.Text("paginationNext") },
			func() bool { return p.Disabled || cur() >= count },
			func() bool { return false },
			side, fontSize,
			func() { goTo(curPeek() + 1) },
		)
		next.Children(func() { ui.Icon(lucide.ChevronRight()).Style(s.FontSize(fontSize + 3)) })
	})
	return root
}

// pagerEllipsis makes the button between pages that jumps several at once: a muted square that
// shows a double chevron under the pointer.
func pagerEllipsis(label func() string, disabled bool, side float32, onClick func()) ui.Element {
	b := ui.ButtonBase()
	b.Label(label)
	b.Disabled(disabled)
	b.OnClick(onClick)
	b.Style(
		s.Width(side),
		s.Height(side),
		s.Justify(s.Center),
		s.Align(s.Center),
		pageTransition,
		theme.Style(func(tk *theme.Tokens) s.Attr {
			attrs := []s.Attr{s.Radius(tk.BorderRadius), s.TextColor(tk.TextQuaternary)}
			if disabled {
				attrs = append(attrs, s.Cursor(s.CursorDefault))
			} else {
				attrs = append(attrs, s.Cursor(s.CursorPointer), s.Hover(s.TextColor(tk.Text)))
			}
			return s.Of(attrs...)
		}),
	)
	return b
}

// pagerButton makes a page or arrow button with the Lobe look, named label.
func pagerButton(label func() string, disabled, selected func() bool, side, fontSize float32, onClick func()) ui.Element {
	b := ui.ButtonBase()
	b.Label(label)
	b.Disabled(disabled)
	b.OnClick(onClick)
	b.Style(
		s.Height(side),
		s.MinWidth(side),
		s.PaddingX(6),
		s.Justify(s.Center),
		s.Align(s.Center),
		s.FontSize(fontSize),
		pageTransition,
		theme.Style(func(tk *theme.Tokens) s.Attr {
			attrs := []s.Attr{s.Radius(tk.BorderRadius)}
			switch {
			case disabled():
				attrs = append(attrs,
					s.TextColor(tk.TextQuaternary),
					s.FontWeight(s.Medium),
					s.Cursor(s.CursorDefault),
				)
			case selected():
				attrs = append(attrs,
					s.TextColor(tk.Text),
					s.Background(tk.FillSecondary),
					s.FontWeight(s.Semibold),
					s.Cursor(s.CursorPointer),
					s.Hover(s.Background(tk.FillTertiary), s.TextColor(tk.Text)),
				)
			default:
				attrs = append(attrs,
					s.TextColor(tk.TextSecondary),
					s.FontWeight(s.Medium),
					s.Cursor(s.CursorPointer),
					s.Hover(s.Background(tk.FillTertiary), s.TextColor(tk.Text)),
				)
			}
			return s.Of(attrs...)
		}),
	)
	return b
}
