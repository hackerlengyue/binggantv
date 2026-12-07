package feedback

import (
	"math"
	"slices"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type FloatingSheetProps struct {
	// Title shows in the header, beside HeaderActions.
	Title string
	// HeaderActions builds buttons at the end of the header; a drag starting on them does not
	// resize the sheet.
	HeaderActions func()
	// SnapPoints are the heights a drag settles at: up to 1 a fraction of the container's height,
	// above it DIPs. The sheet rests at the lowest; a quick flick goes to the next one.
	SnapPoints []float32
	// ActiveSnapPoint is the snap point the sheet rests at, one of SnapPoints, as
	// OnSnapPointChange reported it.
	ActiveSnapPoint float32
	// OnSnapPointChange gets the snap point a drag settled at.
	OnSnapPointChange func(snapPoint float32)
	// MinHeight is the least height a drag leaves: 200 DIPs when zero, a fraction of the
	// container's height up to 1.
	MinHeight float32
	// MaxHeight is the most: 0.8 of the container's height when zero.
	MaxHeight float32
	// RestingHeight is the height it opens at, between the two: MinHeight when zero.
	RestingHeight float32
	// CloseThreshold closes the sheet when a drag leaves it under this fraction of MinHeight, or of
	// the lowest snap point: 0.25 when zero.
	CloseThreshold float32
	// NoDismiss keeps a drag from closing it.
	NoDismiss bool
	// Inline puts the sheet in its container's flow under the content, which keeps the room it
	// rests at; dragged taller, it covers the content. Otherwise it floats over the content.
	Inline bool
	// Embedded draws a border instead of a shadow, for a sheet inside a panel.
	Embedded bool
	// Width is the sheet's width: the container's when zero.
	Width float32
}

type sheetDragState struct {
	pressing     bool
	startH, dist float32
	startY       float32
	startT       time.Time
}

const (
	sheetVelocity  = 0.4
	sheetFlickPart = 0.4
)

var sheetMotion = ui.Animation{Duration: 300 * time.Millisecond, Ease: ui.CubicBezier(0.32, 0.72, 0, 1)}

type sheetSizes struct {
	minH, maxH, resting, base float32
	snaps                     []float32
	resolve                   func(v float32) float32
}

func sheetSizesOf(p FloatingSheetProps, container float32) sheetSizes {
	resolve := func(v float32) float32 {
		if v > 0 && v <= 1 {
			return v * container
		}
		return v
	}
	s := sheetSizes{resolve: resolve, minH: resolve(orDefault(p.MinHeight, 200)), maxH: resolve(orDefault(p.MaxHeight, 0.8))}
	s.base = s.minH
	if p.RestingHeight > 0 {
		s.base = clampFloat(resolve(p.RestingHeight), s.minH, s.maxH)
	}
	for _, sp := range p.SnapPoints {
		h := clampFloat(resolve(sp), s.minH, s.maxH)
		if !slices.Contains(s.snaps, h) {
			s.snaps = append(s.snaps, h)
		}
	}
	slices.Sort(s.snaps)
	switch {
	case container <= 0:
		s.resting = s.base
	case len(s.snaps) > 0 && p.ActiveSnapPoint > 0:
		s.resting = clampFloat(resolve(p.ActiveSnapPoint), s.minH, s.maxH)
	case len(s.snaps) > 0:
		s.resting = s.snaps[0]
	default:
		s.resting = s.base
	}
	return s
}

func (s sheetSizes) closest(h float32) int {
	best := 0
	for i, v := range s.snaps {
		if abs32(v-h) < abs32(s.snaps[best]-h) {
			best = i
		}
	}
	return best
}

func (s sheetSizes) drag(h float32) float32 {
	if len(s.snaps) == 0 {
		return clampFloat(h, 0, s.maxH)
	}
	hi, lo := s.snaps[len(s.snaps)-1], s.snaps[0]
	switch {
	case h > hi:
		return hi + dampen(h-hi)
	case h < lo:
		return max(0, lo-dampen(lo-h))
	}
	return h
}

func dampen(v float32) float32 {
	return float32(8 * math.Log1p(float64(v)/8))
}

func abs32(v float32) float32 { return float32(math.Abs(float64(v))) }

// release returns the height a drag that ended at h settles at, or -1 to close the sheet.
func (s sheetSizes) release(start, dist, velocity float32, p FloatingSheetProps) float32 {
	threshold := orDefault(p.CloseThreshold, 0.25)
	h := start + dist
	if len(s.snaps) == 0 {
		if !p.NoDismiss && h < s.minH*threshold {
			return -1
		}
		return clampFloat(h, s.minH, s.maxH)
	}
	at := s.closest(start)
	last := len(s.snaps) - 1
	if velocity > sheetVelocity && abs32(dist) < s.snaps[at]*sheetFlickPart {
		switch {
		case dist > 0:
			return s.snaps[min(at+1, last)]
		case at > 0:
			return s.snaps[at-1]
		case !p.NoDismiss:
			return -1
		}
		return s.snaps[0]
	}
	if !p.NoDismiss && at == 0 && dist <= 0 && h < s.snaps[0]*threshold {
		return -1
	}
	return s.snaps[s.closest(h)]
}

// FloatingSheet is a bottom sheet inside its container, open while open is true: its header
// drags it taller or shorter, to its SnapPoints when given, and down to close.
func FloatingSheet(open *ui.Signal[bool], p FloatingSheetProps, content func()) ui.Element {
	if open == nil {
		return ui.Box()
	}
	probe := ui.Box().IgnoreInput(true)
	probe.Style(s.Position(s.Absolute), s.Left(0), s.Top(0), s.Bottom(0), s.Width(1))
	probeSize := probe.Size()
	container := ui.NewMemo(func() float32 { return probeSize.Get().Height })
	sizes := func() sheetSizes { return sheetSizesOf(p, container.Get()) }

	initial := float32(0)
	if open.Peek() {
		initial = sheetSizesOf(p, container.Peek()).resting
	}
	shown := ui.NewAnimated(initial, sheetMotion)
	pressing := ui.NewSignal(false)
	st := &sheetDragState{}
	ui.Watch(open.Get, func(is, _ bool) {
		if is {
			shown.Set(sizes().resting)
		} else {
			st.pressing = false
			pressing.Set(false)
			shown.Set(0)
		}
	})
	ui.Watch(func() float32 {
		if !open.Get() {
			return 0
		}
		return sizes().resting
	}, func(rest, prev float32) {
		if rest > 0 && rest != prev && !pressing.Peek() && open.Peek() {
			shown.Set(rest)
		}
	})

	root := ui.Column()
	root.Style(
		s.Overflow(s.Clip),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(
				s.Background(tk.BgContainer),
				s.TextColor(tk.Text),
				s.FontSize(tk.FontSize),
			)
		}),
	)
	if p.Inline {
		root.Style(s.NoShrink(true), s.Radius(12), s.ZIndex(1))
		root.Style(s.Dynamic(func() s.Attr {
			over := shown.Get() - sheetSizesOf(p, container.Get()).base
			if over > 0 && open.Get() {
				return s.Margin(-over, 0, 0, 0)
			}
			return s.Attr{}
		}))
	} else {
		root.Style(s.Position(s.Absolute), s.Left(0), s.Bottom(0), s.ZIndex(10), s.Radius(12, 12, 0, 0))
	}
	if p.Width > 0 {
		root.Style(s.Width(p.Width))
	} else {
		root.Style(s.AlignSelf(s.Stretch))
		if !p.Inline {
			root.Style(s.Right(0))
		}
	}
	if p.Embedded {
		root.Style(s.BorderWidth(1), theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.BorderColor(tk.BorderSecondary)
		}))
	} else {
		theme.Elevate(root, theme.BoxShadowSecondary)
	}
	mounted := func() bool { return open.Get() || shown.Get() > 0 }
	root.Hidden(func() bool { return !mounted() })
	root.Style(s.Height(func() float32 { return shown.Get() }))

	root.Children(func() {
		ui.Show(mounted, func() {
			sheetHeader(st, open, shown, container, pressing, p)
			ui.ScrollView().Style(s.Grow(1), s.Basis(0)).Children(content)
		})
	})
	return root
}

func sheetHeader(st *sheetDragState, open *ui.Signal[bool], shown *ui.Animated, container *ui.Memo[float32], pressing *ui.Signal[bool], p FloatingSheetProps) {
	header := ui.Column()
	header.Style(
		s.NoShrink(true),
		s.Padding(8, 16, 4, 16),
		s.Align(s.Center),
		s.Cursor(func() s.CursorShape {
			if pressing.Get() {
				return s.CursorGrabbing
			}
			return s.CursorGrab
		}),
	)
	header.OnPointer(func(ev ui.PointerEvent) {
		if ev.Button != 0 {
			return
		}
		now := ui.Current().Now()
		switch ev.Kind {
		case ui.PointerPress:
			st.pressing, st.startH, st.startY, st.dist, st.startT = true, shown.Peek(), ev.Window.Y, 0, now
			pressing.Set(true)
		case ui.PointerMove:
			if !st.pressing {
				return
			}
			st.dist = st.startY - ev.Window.Y
			sz := sheetSizesOf(p, container.Peek())
			shown.Jump(sz.drag(st.startH + st.dist))
		case ui.PointerCancel:
			if !st.pressing {
				return
			}
			st.pressing = false
			pressing.Set(false)
			if !open.Peek() {
				shown.Set(0)
				return
			}
			shown.Set(st.startH)
		case ui.PointerRelease:
			if !st.pressing {
				return
			}
			st.pressing = false
			pressing.Set(false)
			if !open.Peek() {
				shown.Set(0)
				return
			}
			sz := sheetSizesOf(p, container.Peek())
			elapsed := float32(now.Sub(st.startT).Milliseconds())
			velocity := float32(0)
			if elapsed > 0 {
				velocity = abs32(st.dist) / elapsed
			}
			h := sz.release(st.startH, st.dist, velocity, p)
			if h < 0 {
				open.Set(false)
				shown.Set(0)
				return
			}
			shown.Set(h)
			if p.OnSnapPointChange != nil {
				for _, sp := range p.SnapPoints {
					if sz.resolve(sp) == h || clampFloat(sz.resolve(sp), sz.minH, sz.maxH) == h {
						p.OnSnapPointChange(sp)
						break
					}
				}
			}
		}
	})
	header.Children(func() {
		ui.Box().IgnoreInput(true).Style(
			s.Width(32),
			s.Height(4),
			s.Radius(2),
			s.Margin(0, 0, 8, 0),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BorderSecondary) }),
		)
		ui.Row().Style(s.AlignSelf(s.Stretch), s.MinHeight(24), s.Align(s.Center), s.Justify(s.SpaceBetween)).Children(func() {
			ui.Text(p.Title).Style(s.Grow(1), s.Basis(0), s.SingleLine(true))
			if p.HeaderActions != nil {
				actions := ui.Row()
				actions.Style(s.NoShrink(true), s.Gap(4), s.Align(s.Center))
				actions.OnPointer(func(ui.PointerEvent) {})
				actions.Children(p.HeaderActions)
			}
		})
	})
}
