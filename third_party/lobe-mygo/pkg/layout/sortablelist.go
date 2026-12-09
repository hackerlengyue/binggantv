package layout

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type SortableVariant int

const (
	SortableBorderless SortableVariant = iota
	SortableFilled
	SortableOutlined
)

type SortableListProps struct {
	// Gap is the space between rows: 8 DIPs when zero.
	Gap float32
	// Variant gives each row a surface: Filled tints it and Outlined borders it, both padded.
	Variant SortableVariant
	// Overlay builds what follows the pointer for the row at index while it is dragged: the row
	// itself when nil.
	Overlay func(index int)
	// OnReorder runs after the items were reordered, with the positions the row moved from and to.
	OnReorder func(from, to int)
}

var (
	sortShift = ui.Animation{Duration: 250 * time.Millisecond, Ease: motion.EaseOut}
)

// sortRowRef is a row of a SortableList: its element, which the item keys, and the shift it moves
// by while another row is dragged past it.
type sortRowRef struct {
	el    ui.Element
	shift *ui.Animated
}

// SortableList shows items as rows that drag into a new order by the handle each row builds: row
// gets an item and a func building its handle where it goes. key names an item for as long as it
// lives. The handle reorders from the keyboard too: Space picks the row up and drops it, the arrow
// keys move it, Escape puts it back.
func SortableList[T any](items *ui.Signal[[]T], key func(T) string, p SortableListProps, row func(item T, handle func())) ui.Element {
	gap := p.Gap
	if gap <= 0 {
		gap = 8
	}
	list := ui.Column().Style(s.Gap(gap), s.AlignSelf(s.Stretch))

	active := ui.NewSignal(-1)
	over := ui.NewSignal(-1)
	keyboard := ui.NewSignal(false)
	dy := ui.NewSignal(float32(0))
	dropping := ui.NewSignal("")
	dropTop := ui.NewSignal(float32(0))

	// bounds are the rows' boxes as the drag started, in the window, and pressY where the pointer
	// pressed its handle.
	var bounds []ui.Rect
	var dropRect ui.Rect
	var pressY float32
	var pressKey string
	rows := map[string]sortRowRef{}

	indexOf := func(k string) int {
		for i, it := range items.Get() {
			if key(it) == k {
				return i
			}
		}
		return -1
	}
	slotTop := func() float32 {
		a, o := active.Get(), over.Get()
		if a < 0 || o < 0 || a >= len(bounds) || o >= len(bounds) {
			return 0
		}
		if o > a {
			return bounds[o].Y + bounds[o].H - bounds[a].H
		}
		return bounds[o].Y
	}
	captureBounds := func() []ui.Rect {
		all := items.Peek()
		out := make([]ui.Rect, len(all))
		for i, it := range all {
			if r, ok := rows[key(it)]; ok && r.el.Valid() {
				out[i] = r.el.LayoutBounds()
			}
		}
		return out
	}
	nearest := func(offset float32) int {
		a := active.Peek()
		if a < 0 || a >= len(bounds) {
			return -1
		}
		center := bounds[a].Y + bounds[a].H/2 + offset
		best := a
		for i, b := range bounds {
			if abs(b.Y+b.H/2-center) < abs(bounds[best].Y+bounds[best].H/2-center) {
				best = i
			}
		}
		return best
	}

	// overlayTop is where the row's copy shows: under the pointer while it drags, gliding to the
	// slot the row drops into as it is let go.
	overlayTop := ui.AnimateTo(func() float32 {
		if dropping.Get() != "" {
			return dropTop.Get()
		}
		a := active.Get()
		if a < 0 || a >= len(bounds) {
			return 0
		}
		if keyboard.Get() {
			return slotTop()
		}
		return bounds[a].Y + dy.Get()
	}, sortShift)
	ui.Watch(overlayTop.Settled, func(settled, _ bool) {
		if settled && dropping.Peek() != "" {
			dropping.Set("")
		}
	})

	pick := func(i int, lifted bool) {
		bounds = captureBounds()
		pressKey = key(items.Peek()[i])
		active.Set(i)
		over.Set(i)
		keyboard.Set(lifted)
		dy.Set(0)
		if i < len(bounds) {
			overlayTop.Jump(bounds[i].Y)
		}
	}
	cancel := func() {
		active.Set(-1)
		over.Set(-1)
		keyboard.Set(false)
		dy.Set(0)
		dropping.Set("")
		dropRect = ui.Rect{}
		pressKey = ""
	}
	ui.Watch(func() bool {
		return active.Get() >= 0 && indexOf(pressKey) < 0
	}, func(missing, _ bool) {
		if missing {
			cancel()
		}
	})
	drop := func() {
		from, to := active.Peek(), over.Peek()
		all := items.Peek()
		if from < 0 || from >= len(all) {
			cancel()
			return
		}
		if from < len(bounds) {
			dropRect = bounds[from]
		} else {
			dropRect = ui.Rect{}
		}
		target := overlayTop.Peek()
		if len(bounds) > max(from, to) {
			target = slotTop()
			dropTop.Set(target)
		}
		if abs(overlayTop.Peek()-target) > 0.5 && !ui.Current().Preferences().ReduceMotion {
			dropping.Set(key(all[from]))
		} else {
			dropping.Set("")
		}
		// Rows snap to their new places rather than gliding there too: the list is reordered as
		// the copy glides to the slot.
		for _, it := range all {
			if r, ok := rows[key(it)]; ok && r.el.Valid() {
				r.shift.Jump(0)
			}
		}
		active.Set(-1)
		keyboard.Set(false)
		dy.Set(0)
		pressKey = ""
		if from == to || to < 0 || to >= len(all) {
			return
		}
		moved := all[from]
		next := make([]T, 0, len(all))
		next = append(next, all[:from]...)
		next = append(next, all[from+1:]...)
		next = append(next[:to], append([]T{moved}, next[to:]...)...)
		items.Set(next)
		if p.OnReorder != nil {
			p.OnReorder(from, to)
		}
	}

	list.Children(func() {
		ui.For(items, key, func(it T) {
			k := key(it)
			r := sortRow(p.Variant)
			shift := ui.AnimateTo(func() float32 {
				i := indexOf(k)
				a, o := active.Get(), over.Get()
				if a < 0 || i < 0 || len(bounds) <= max(a, o, i) {
					return 0
				}
				room := bounds[a].H + gap
				switch {
				case i == a:
					return slotTop() - bounds[a].Y
				case a < i && i <= o:
					return -room
				case o <= i && i < a:
					return room
				}
				return 0
			}, sortShift)
			rows[k] = sortRowRef{el: r, shift: shift}
			ui.OnCleanup(func() { delete(rows, k) })
			r.Style(s.Dynamic(func() s.Attr { return s.Translate(0, shift.Get()) }))
			r.Style(s.Dynamic(func() s.Attr {
				i := indexOf(k)
				if i >= 0 && (i == active.Get() || k == dropping.Get()) {
					return s.Opacity(0.4)
				}
				return s.Opacity(1)
			}))
			r.Children(func() {
				row(it, func() {
					handle := sortHandle()
					pointerDragging := false
					handle.OnPointer(func(ev ui.PointerEvent) {
						switch ev.Kind {
						case ui.PointerPress:
							if ev.Button != 0 {
								return
							}
							if i := indexOf(k); i >= 0 {
								pointerDragging = true
								pressY = ev.Window.Y
								pick(i, false)
							}
						case ui.PointerMove:
							if !pointerDragging {
								return
							}
							a := active.Peek()
							if a < 0 || keyboard.Peek() || a >= len(bounds) {
								return
							}
							d := ev.Window.Y - pressY
							dy.Set(d)
							over.Set(nearest(d))
							overlayTop.Jump(max(0, bounds[a].Y+d))
						case ui.PointerRelease:
							if ev.Button != 0 || !pointerDragging {
								return
							}
							pointerDragging = false
							if active.Peek() >= 0 && !keyboard.Peek() {
								drop()
							}
						case ui.PointerCancel:
							if !pointerDragging {
								return
							}
							pointerDragging = false
							if active.Peek() >= 0 && !keyboard.Peek() {
								cancel()
							}
						}
					})
					handle.OnKey(func(ev ui.KeyEvent) bool {
						i := indexOf(k)
						if i < 0 {
							return false
						}
						lifted := keyboard.Peek() && pressKey == k && active.Peek() >= 0
						switch {
						case ev.Key == ui.KeySpace || ev.Key == ui.KeyEnter:
							if lifted && active.Peek() == i {
								drop()
								return true
							}
							if active.Peek() < 0 {
								pick(i, true)
								return true
							}
						case lifted && ev.Key == ui.KeyDown:
							over.Set(min(over.Peek()+1, len(items.Peek())-1))
							return true
						case lifted && ev.Key == ui.KeyUp:
							over.Set(max(over.Peek()-1, 0))
							return true
						case lifted && ev.Key == ui.KeyEscape:
							cancel()
							return true
						}
						return false
					})
				})
			})
		})
	})

	overlayIndex := func() int {
		if a := active.Get(); a >= 0 {
			return a
		}
		d := dropping.Get()
		if d == "" {
			return -1
		}
		return indexOf(d)
	}
	list.Children(func() {
		ui.Show(func() bool { return overlayIndex() >= 0 }, func() {
			ui.Overlay(func() {
				ui.Dynamic(func() {
					idx := overlayIndex()
					if idx < 0 {
						return
					}
					var b ui.Rect
					if dropping.Get() != "" {
						b = dropRect
					} else if idx < len(bounds) {
						b = bounds[idx]
					}
					if b.W <= 0 {
						return
					}
					c := sortRow(p.Variant)
					c.Style(
						s.Position(s.Absolute),
						s.Left(b.X),
						s.Width(b.W),
						s.Top(func() float32 { return overlayTop.Get() }),
					).IgnoreInput(true)
					if b.H > 0 {
						c.Style(s.Height(b.H))
					}
					c.Children(func() {
						if p.Overlay != nil {
							p.Overlay(idx)
							return
						}
						all := items.Peek()
						if idx >= len(all) {
							return
						}
						row(all[idx], func() { sortHandle() })
					})
				})
			})
		})
	})
	return list
}

// sortRow is the box of a row, which a dragged row and its copy share.
func sortRow(v SortableVariant) ui.Element {
	return ui.Row().Style(
		s.Gap(4),
		s.Align(s.Center),
		s.Overflow(s.Clip),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			attrs := []s.Attr{s.Radius(tk.BorderRadius)}
			switch v {
			case SortableFilled:
				attrs = append(attrs, s.Background(tk.FillTertiary), s.Padding(4, 16, 4, 4))
			case SortableOutlined:
				attrs = append(attrs,
					s.BorderWidth(1),
					s.BorderColor(tk.BorderSecondary),
					s.Background(tk.BgContainer),
					s.Padding(4, 16, 4, 4))
			}
			return s.Of(attrs...)
		}),
	)
}

// sortHandle is the grip a row drags by.
func sortHandle() ui.Element {
	h := action.ActionIcon(lucide.GripVertical(), action.ActionIconProps{Size: theme.Small})
	h.Label(l10n.Bind("sortReorder"))
	h.Style(s.Cursor(s.CursorGrab))
	return h
}

func abs(v float32) float32 {
	if v < 0 {
		return -v
	}
	return v
}
