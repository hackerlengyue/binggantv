package field

import (
	"strconv"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type CalendarProps struct {
	// DisabledDate reports the days that cannot be chosen.
	DisabledDate func(day time.Time) bool
	// WeekStart is the first day of each week: Sunday when zero.
	WeekStart time.Weekday
	// NoToday hides the footer's Today button.
	NoToday bool
}

type calendarMode int

const (
	modeDate calendarMode = iota
	modeMonth
	modeYear
)

const (
	calendarWidth = 288
	calendarBody  = calendarWidth - 24
)

type calendarMoveKey struct {
	day   string
	epoch int
}

// Calendar chooses a day into value from a month of days, with buttons that turn the months and
// years and views to choose a month and a year. The arrows, Page Up and Page Down move between
// days while a day has the focus, and Enter chooses one.
func Calendar(value *ui.Signal[time.Time], p CalendarProps) ui.Element {
	c := ui.Current()
	todayNow := func() time.Time { return dateOf(c.Now()) }
	at := todayNow()
	if v := value.Peek(); !v.IsZero() {
		at = dateOf(v)
	}
	view := ui.NewSignal(monthOf(at))
	cursor := ui.NewSignal(at)
	mode := ui.NewSignal(modeDate)
	epoch := ui.NewSignal(0)
	cells := map[string]ui.Element{}
	ui.OnCleanup(func() { clear(cells) })

	// The calendar follows the value the app sets, as it follows the day chosen.
	ui.Watch(value.Get, func(v, _ time.Time) {
		next := todayNow()
		if !v.IsZero() {
			next = dateOf(v)
		}
		view.Set(monthOf(next))
		cursor.Set(next)
	})

	disabled := func(d time.Time) bool { return p.DisabledDate != nil && p.DisabledDate(d) }
	choose := func(d time.Time) {
		value.Set(d)
		cursor.Set(d)
		view.Set(monthOf(d))
	}
	shift := func(years, months int) { view.Set(view.Peek().AddDate(years, months, 0)) }
	// move moves the cursor by days and months, brings the view to it, and asks its day to take
	// the focus once it shows.
	move := func(days, months int) {
		d := cursor.Peek()
		if days != 0 {
			d = d.AddDate(0, 0, days)
		}
		if months != 0 {
			d = d.AddDate(0, months, 0)
		}
		cursor.Set(d)
		view.Set(monthOf(d))
		epoch.Set(epoch.Peek() + 1)
	}
	ui.Watch(func() calendarMoveKey {
		if epoch.Get() == 0 {
			return calendarMoveKey{}
		}
		return calendarMoveKey{day: cursor.Get().Format("2006-01-02"), epoch: epoch.Get()}
	}, func(k, _ calendarMoveKey) {
		if k.day == "" {
			return
		}
		if el, ok := cells[k.day]; ok {
			el.Focus()
		}
	})

	root := ui.Column()
	root.Style(
		s.Width(calendarWidth),
		s.NoShrink(true),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
	)
	root.Children(func() {
		calendarHeader(c, view, mode, shift)
		body := ui.Column()
		body.Style(s.Padding(4, 12, 12, 12))
		body.Children(func() {
			ui.Dynamic(func() {
				modeNow := mode.Get()
				v := view.Get()
				clear(cells)
				switch modeNow {
				case modeMonth:
					pickGrid(3, 12, func(i int) (func() string, bool, bool) {
						m := time.Month(i + 1)
						return func() string { return monthName(c, m) }, true, v.Month() == m
					}, func(i int) {
						view.Set(time.Date(view.Peek().Year(), time.Month(i+1), 1, 0, 0, 0, 0, time.Local))
						mode.Set(modeDate)
					})
				case modeYear:
					start := v.Year()/10*10 - 1
					pickGrid(3, 12, func(i int) (func() string, bool, bool) {
						y := start + i
						return func() string { return strconv.Itoa(y) }, i > 0 && i < 11, v.Year() == y
					}, func(i int) {
						view.Set(time.Date(start+i, view.Peek().Month(), 1, 0, 0, 0, 0, time.Local))
						mode.Set(modeDate)
					})
				default:
					dayGrid(c, value, p, todayNow, v, cells, disabled, choose, move)
				}
			})
		})
		ui.Show(func() bool { return !p.NoToday && mode.Get() == modeDate }, func() {
			ui.Row().Style(s.Justify(s.Center), s.Padding(8, 12), s.Width(s.Fill)).Children(func() {
				ui.Box().Style(
					s.Position(s.Absolute),
					s.Top(0),
					s.Left(0),
					s.Right(0),
					s.Height(1),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.FillSecondary) }),
				)
				b := ui.ButtonBase()
				b.Label(l10n.Bind("calendarToday"))
				b.Style(
					s.Padding(2, 8),
					s.Radius(6),
					s.FontSize(13),
					s.Cursor(s.CursorPointer),
					optionTransition,
					theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Hover(s.Background(tk.FillTertiary))
					}),
				)
				if disabled(todayNow()) {
					b.Disabled(true).DimDisabled(false)
					b.Style(s.Opacity(0.3), s.Cursor(s.CursorNotAllowed))
				}
				b.OnClick(func() {
					td := todayNow()
					if !disabled(td) {
						choose(td)
					}
				})
				b.Children(func() { ui.Text(l10n.Bind("calendarToday")) })
			})
		})
	})
	return root
}

func calendarHeader(c *ui.Context, view *ui.Signal[time.Time], mode *ui.Signal[calendarMode], shift func(years, months int)) {
	ui.Dynamic(func() {
		m := mode.Get()
		row := ui.Row()
		row.Style(s.Gap(2), s.Align(s.Center), s.Padding(12, 12, 4, 12))
		row.Children(func() {
			switch m {
			case modeYear:
				headerButton(lucide.ChevronsLeft(), "calendarPreviousDecade", func() { shift(-10, 0) })
			default:
				headerButton(lucide.ChevronsLeft(), "calendarPreviousYear", func() { shift(-1, 0) })
			}
			if m == modeDate {
				headerButton(lucide.ChevronLeft(), "calendarPreviousMonth", func() { shift(0, -1) })
			}
			ui.Row().Style(
				s.Grow(1),
				s.MinWidth(0),
				s.Gap(4),
				s.Justify(s.Center),
				s.FontWeight(s.Semibold),
				s.FontSize(14),
			).Children(func() {
				switch m {
				case modeDate:
					month := func() {
						viewButton(func() string { return monthName(c, view.Get().Month()) }, func() { mode.Set(modeMonth) })
					}
					year := func() {
						viewButton(func() string { return yearName(c, view.Get().Year()) }, func() { mode.Set(modeYear) })
					}
					ui.Dynamic(func() {
						if l10n.TextOf(c, "calendarMonthFirst") == "true" {
							month()
							year()
							return
						}
						year()
						month()
					})
				case modeMonth:
					viewButton(func() string { return yearName(c, view.Get().Year()) }, func() { mode.Set(modeYear) })
				case modeYear:
					ui.Text(func() string {
						start := view.Get().Year() / 10 * 10
						return strconv.Itoa(start) + "-" + strconv.Itoa(start+9)
					}).Style(s.Padding(2, 4))
				}
			})
			if m == modeDate {
				headerButton(lucide.ChevronRight(), "calendarNextMonth", func() { shift(0, 1) })
			}
			switch m {
			case modeYear:
				headerButton(lucide.ChevronsRight(), "calendarNextDecade", func() { shift(10, 0) })
			default:
				headerButton(lucide.ChevronsRight(), "calendarNextYear", func() { shift(1, 0) })
			}
		})
	})
}

func dayGrid(c *ui.Context, value *ui.Signal[time.Time], p CalendarProps, todayNow func() time.Time, v time.Time, cells map[string]ui.Element, disabled func(time.Time) bool, choose func(time.Time), move func(days, months int)) {
	cell := float32(calendarBody) / 7
	start := v.AddDate(0, 0, -int((v.Weekday()-p.WeekStart+7)%7))
	grid := ui.Column()
	grid.OnShortcut(0, ui.KeyLeft, func() { move(-1, 0) })
	grid.OnShortcut(0, ui.KeyRight, func() { move(1, 0) })
	grid.OnShortcut(0, ui.KeyUp, func() { move(-7, 0) })
	grid.OnShortcut(0, ui.KeyDown, func() { move(7, 0) })
	grid.OnShortcut(0, ui.KeyPageUp, func() { move(0, -1) })
	grid.OnShortcut(0, ui.KeyPageDown, func() { move(0, 1) })
	grid.Children(func() {
		ui.Row().Children(func() {
			for i := range 7 {
				corner := (int(p.WeekStart) + i) % 7
				ui.Text(func() string {
					return l10n.FormatOf(c, "calendarWeekday", map[string]any{"day": strconv.Itoa(corner)})
				}).Style(
					s.Width(cell),
					s.Height(28),
					s.TextAlign(s.Center),
					s.FontSize(12),
					s.LineHeight(28.0/12),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
				)
			}
		})
		for w := range 6 {
			ui.Row().Children(func() {
				for i := range 7 {
					d := start.AddDate(0, 0, w*7+i)
					b := dayCell(d, cell, d.Month() == v.Month(), value, todayNow, disabled(d), choose)
					cells[d.Format("2006-01-02")] = b
				}
			})
		}
	})
}

func dayCell(d time.Time, width float32, inView bool, value *ui.Signal[time.Time], todayNow func() time.Time, off bool, choose func(time.Time)) ui.Element {
	b := ui.ButtonBase()
	b.Label(d.Format("2006-01-02"))
	b.Group()
	b.FocusRing(false)
	b.Style(
		s.Width(width),
		s.Height(36),
		s.Align(s.Center),
		s.Justify(s.Center),
		s.Cursor(s.CursorPointer),
	)
	if off {
		b.Disabled(true).DimDisabled(false)
		b.Style(s.Cursor(s.CursorNotAllowed))
	}
	b.Checked(func() bool { return !value.Get().IsZero() && sameDay(d, value.Get()) })
	b.OnClick(func() { choose(d) })
	b.Children(func() {
		ui.Row().Style(
			s.Width(32),
			s.Height(32),
			s.Radius(16),
			s.Align(s.Center),
			s.Justify(s.Center),
			s.FontSize(13),
			s.FontFeatures("tnum"),
			optionTransition,
			theme.Style(func(tk *theme.Tokens) s.Attr {
				chosen := !value.Get().IsZero() && sameDay(d, value.Get())
				fg, bg := tk.TextQuaternary, s.Transparent
				switch {
				case chosen && inView:
					fg, bg = tk.BgContainer, tk.Text
				case inView:
					fg = tk.Text
				}
				weight := s.Regular
				if inView && sameDay(d, todayNow()) || chosen && inView {
					weight = s.Semibold
				}
				attrs := []s.Attr{s.Background(bg), s.TextColor(fg), s.FontWeight(weight)}
				if b.Focused() && !chosen {
					attrs = append(attrs, s.Shadow(s.BoxShadow{Spread: 1, Color: tk.Text, Inset: true}))
				}
				if !chosen {
					attrs = append(attrs, s.Hover(s.Background(tk.FillTertiary)))
					if !inView {
						attrs = append(attrs, s.Hover(s.Background(tk.FillTertiary), s.TextColor(tk.TextQuaternary)))
					}
				}
				return s.Of(attrs...)
			}),
		).Children(func() { ui.Text(strconv.Itoa(d.Day())) })
	})
	return b
}

func pickGrid(cols, n int, cellOf func(i int) (func() string, bool, bool), pick func(i int)) {
	width := float32(calendarBody) / float32(cols)
	for r := range (n + cols - 1) / cols {
		ui.Row().Children(func() {
			for k := range cols {
				i := r*cols + k
				label, inView, chosen := cellOf(i)
				b := ui.ButtonBase()
				b.Label(label)
				b.Style(
					s.Width(width),
					s.Height(52),
					s.Align(s.Center),
					s.Justify(s.Center),
					s.Cursor(s.CursorPointer),
				)
				b.OnClick(func() { pick(i) })
				b.Children(func() {
					ui.Row().Style(
						s.MinWidth(64),
						s.Height(36),
						s.PaddingX(8),
						s.Radius(18),
						s.Align(s.Center),
						s.Justify(s.Center),
						s.FontSize(14),
						optionTransition,
						theme.Style(func(tk *theme.Tokens) s.Attr {
							fg := tk.Text
							if !inView {
								fg = tk.TextQuaternary
							}
							if chosen {
								return s.Of(
									s.Background(tk.Text),
									s.TextColor(tk.BgContainer),
									s.FontWeight(s.Semibold),
								)
							}
							return s.Of(
								s.Background(s.Transparent),
								s.TextColor(fg),
								s.FontWeight(s.Regular),
								s.Hover(s.Background(tk.FillTertiary)),
							)
						}),
					).Children(func() { ui.Text(label) })
				})
			}
		})
	}
}

func headerButton(glyph *ui.SVG, labelKey string, do func()) {
	b := ui.ButtonBase()
	b.Label(l10n.Bind(labelKey))
	b.Style(
		s.Width(28),
		s.Height(28),
		s.Radius(14),
		s.Align(s.Center),
		s.Justify(s.Center),
		s.NoShrink(true),
		s.Cursor(s.CursorPointer),
		optionTransition,
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(
				s.TextColor(tk.TextSecondary),
				s.Hover(s.Background(tk.FillTertiary), s.TextColor(tk.Text)),
			)
		}),
	)
	b.OnClick(do)
	b.Children(func() { ui.Icon(glyph).Style(s.FontSize(16)) })
}

func viewButton(label func() string, do func()) {
	b := ui.ButtonBase()
	b.Label(label)
	b.Style(
		s.Padding(2, 4),
		s.Radius(6),
		s.Cursor(s.CursorPointer),
		optionTransition,
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.Hover(s.TextColor(tk.Primary)) }),
	)
	b.OnClick(do)
	b.Children(func() { ui.Text(label) })
}

func monthName(c *ui.Context, m time.Month) string {
	return l10n.FormatOf(c, "calendarMonth", map[string]any{"month": strconv.Itoa(int(m))})
}

func yearName(c *ui.Context, y int) string {
	return l10n.FormatOf(c, "calendarYear", map[string]any{"year": strconv.Itoa(y)})
}

func dateOf(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.Local)
}

func monthOf(t time.Time) time.Time { return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.Local) }

func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}
