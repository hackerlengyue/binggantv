package action

import (
	"math"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type SegmentedVariant int

const (
	SegmentedFilled SegmentedVariant = iota
	SegmentedOutlined
)

type SegmentedProps struct {
	// Variant picks the track: Filled sits on the layout color with a faint border, Outlined
	// has only a border.
	Variant SegmentedVariant
	// Size sets the item height (26, 32 or 36), padding and font size.
	Size theme.Size
	// Block stretches the track across its parent and shares the width between the items.
	Block bool
	// LabelAt, when not nil, supplies the label shown for the option at an index in place of the
	// option itself.
	LabelAt func(int) string
}

const (
	segmentInset = float32(3)
	segmentGap   = float32(4)
)

var segmentPress = ui.Animation{Duration: 120 * time.Millisecond, Ease: motion.EaseOut}

var segmentSlide = ui.Animation{Duration: 240 * time.Millisecond, Ease: motion.EaseOut}

// Segmented shows a row of options of which selected holds the chosen index, and sets it as one
// is clicked or reached with the arrow keys.
func Segmented(selected *ui.Signal[int], options []string, p SegmentedProps) ui.Element {
	if selected == nil {
		// With no selection to write, the options still show: the choices go to a signal of
		// this control's own.
		selected = ui.NewSignal(0)
	}
	height, padding, fontSize := float32(32), float32(12), float32(13)
	switch p.Size {
	case theme.Small:
		height, padding, fontSize = 26, 10, 12
	case theme.Large:
		height, padding, fontSize = 36, 16, 14
	}

	if len(options) > 0 && selected != nil {
		clamp := func(v int) int { return min(max(v, 0), len(options)-1) }
		ui.Watch(selected.Get, func(v, _ int) {
			if c := clamp(v); c != v {
				selected.Set(c)
			}
		})
	}

	parts := ui.SegmentedBase(selected)
	track := parts.Group
	track.Style(
		s.Padding(segmentInset),
		s.Gap(segmentGap),
		s.Align(s.Center),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			attrs := []s.Attr{s.Radius(tk.BorderRadiusLG), s.BorderWidth(1)}
			if p.Variant == SegmentedOutlined {
				attrs = append(attrs, s.BorderColor(tk.BorderSecondary))
			} else {
				attrs = append(attrs, s.BorderColor(tk.FillQuaternary), s.Background(tk.BgLayout))
			}
			return s.Of(attrs...)
		}),
	)
	if p.Block {
		track.Style(
			s.NoShrink(false),
			s.Width(s.Fill),
			s.MinWidth(0),
			s.MaxWidth(s.Percent(100)),
			s.Shrink(1),
			s.Overflow(s.Clip),
		)
	} else {
		track.Style(s.NoShrink(true))
	}

	slides := ui.AnimateTo(func() float32 {
		return float32(segmentIndex(selected, len(options)))
	}, segmentSlide)

	segPadding := padding
	if p.Block {
		segPadding = min(padding, 4)
	}
	sizes := make([]ui.Reader[ui.Size], len(options))
	track.Children(func() {
		for i, option := range options {
			idx := i
			opt := option
			seg := parts.Segment()
			seg.Style(
				s.Height(height),
				s.PaddingX(segPadding),
				s.Align(s.Center),
				s.Justify(s.Center),
				s.FontSize(fontSize),
				s.FontWeight(s.Medium),
				s.Cursor(s.CursorPointer),
				s.Disabled(s.Cursor(s.CursorNotAllowed)),
				ui.Animate(&ui.Transition{Animation: segmentPress, Colors: true, Pose: true}),
				theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.Of(
						s.Radius(tk.BorderRadius),
						s.TextColor(tk.TextSecondary),
						s.Hover(s.TextColor(tk.Text)),
						s.Pressed(s.Scale(0.98)),
						s.Checked(s.TextColor(tk.Text)),
					)
				}),
			)
			if p.Block {
				seg.Style(s.Grow(1), s.Basis(0), s.MinWidth(0), s.Overflow(s.Clip))
			}
			seg.TooltipTruncated()
			sizes[i] = seg.Size()
			seg.Children(func() {
				if p.LabelAt != nil {
					ui.Text(func() string { return p.LabelAt(idx) }).Style(s.SingleLine(true), s.MinWidth(0))
					return
				}
				ui.Text(opt).Style(s.SingleLine(true), s.MinWidth(0))
			})
		}
		if len(options) > 0 {
			indicator := ui.Box()
			indicator.Style(
				s.Position(s.Absolute),
				s.Top(segmentInset),
				s.Height(height),
				s.ZIndex(-1),
				theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.Of(
						s.Radius(tk.BorderRadius),
						s.Background(segmentIndicator(tk, p.Variant)),
					)
				}),
				s.Dynamic(func() s.Attr { return segmentIndicatorAttrs(sizes, slides, len(options)) }),
			)
		}
	})
	return track
}

// segmentIndicator colors the background under the chosen option.
func segmentIndicator(tk *theme.Tokens, v SegmentedVariant) s.Color {
	if v == SegmentedOutlined {
		return tk.FillSecondary
	}
	return tk.BgElevated
}

// segmentIndicatorAttrs places the background under the chosen option, sliding between the
// options as the selection changes.
func segmentIndicatorAttrs(sizes []ui.Reader[ui.Size], slides *ui.Animated, n int) s.Attr {
	pos := min(max(slides.Get(), 0), float32(n-1))
	at := int(math.Floor(float64(pos)))
	next := min(at+1, n-1)
	frac := pos - float32(at)
	w0, w1 := sizes[at].Get().Width, sizes[next].Get().Width
	x0, x1 := segmentOffset(sizes, at), segmentOffset(sizes, next)
	if w0 <= 0 || w1 <= 0 {
		// The segments have not been measured yet; the sizes they report will run this again.
		return s.Of(s.InsetStart(segmentInset), s.Width(0))
	}
	return s.Of(s.InsetStart(x0+(x1-x0)*frac), s.Width(w0+(w1-w0)*frac))
}

// segmentOffset returns how far the option at i is from the track's padding edge.
func segmentOffset(sizes []ui.Reader[ui.Size], i int) float32 {
	x := segmentInset
	for k := range i {
		x += sizes[k].Get().Width + segmentGap
	}
	return x
}

// segmentIndex reads selected, kept within the options.
func segmentIndex(selected *ui.Signal[int], n int) int {
	if n == 0 || selected == nil {
		return 0
	}
	return min(max(selected.Get(), 0), n-1)
}
