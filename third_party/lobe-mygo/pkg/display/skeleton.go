package display

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type SkeletonAnimation int

const (
	SkeletonFade SkeletonAnimation = iota
	SkeletonSweep
	SkeletonStatic
)

type SkeletonProps struct {
	// Width is the width, the full width when zero; Height the height, the font size when zero.
	Width, Height float32
	// Circle makes the block round.
	Circle bool
	// Animation pulses the block's opacity, sweeps a highlight across it, or keeps it still.
	Animation SkeletonAnimation
}

// Skeleton holds the place of content that is loading.
func Skeleton(p SkeletonProps) ui.Element {
	c := ui.Current()
	tokens := func() *theme.Tokens { return theme.TokensOf(c) }
	e := ui.Box()
	e.Style(s.NoShrink(true))
	e.Unselectable()
	e.Style(theme.Style(func(tk *theme.Tokens) s.Attr {
		return s.Of(s.Background(tk.FillContent), s.Radius(tk.BorderRadius))
	}))
	if p.Width > 0 {
		e.Style(s.Width(p.Width))
	} else {
		e.Style(s.Width(s.Fill))
	}
	if p.Height == 0 {
		e.Style(s.Height(func() float32 { return tokens().FontSize }))
	} else {
		e.Style(s.Height(p.Height))
	}
	if p.Circle {
		e.Style(s.Radius(func() float32 {
			h := p.Height
			if h == 0 {
				h = tokens().FontSize
			}
			return h / 2
		}))
	}
	switch p.Animation {
	case SkeletonFade:
		fade := ui.Loop(1600*time.Millisecond, ui.Bounce(ui.EaseInOut))
		e.Style(s.Opacity(func() float32 { return 1 - 0.5*fade.Get() }))
	case SkeletonSweep:
		e.Style(s.Overflow(s.Clip))
		e.Children(func() {
			at := ui.Loop(1400*time.Millisecond, motion.CSSEase)
			ui.Box().Style(
				s.Position(s.Absolute),
				s.Width(s.Fill),
				s.Height(s.Fill),
				ui.Transforms(func() []s.Transform {
					return []s.Transform{{XPercent: 200*at.Get() - 100}}
				}),
				theme.Style(func(tk *theme.Tokens) s.Attr {
					return ui.GradientFill(ui.LinearGradient{Angle: 90, Stops: []ui.GradientStop{
						{Color: s.Transparent, At: 0}, {Color: tk.Fill, At: 0.5}, {Color: s.Transparent, At: 1},
					}})
				}),
			)
		})
	}
	return e
}

type SkeletonTextProps struct {
	// Rows is how many lines show: one when zero. The last of several is 66% wide.
	Rows int
	// FontSize sizes the lines as text of that size: the theme's when zero.
	FontSize float32
	// Animation pulses, sweeps or keeps the lines still, as Skeleton's does.
	Animation SkeletonAnimation
}

// SkeletonText holds the place of a paragraph that is loading: lines as tall as its text.
func SkeletonText(p SkeletonTextProps) ui.Element {
	c := ui.Current()
	tokens := func() *theme.Tokens { return theme.TokensOf(c) }
	font := func() float32 {
		if p.FontSize > 0 {
			return p.FontSize
		}
		return tokens().FontSize
	}
	rows := max(p.Rows, 1)
	col := ui.Column().Style(s.Width(s.Fill))
	col.Children(func() {
		for i := range rows {
			line := ui.Column()
			line.Style(s.PaddingY(func() float32 { return float32(int(font()*0.15 + 0.5)) }))
			if rows > 1 && i == rows-1 {
				line.Style(s.Width(s.Percent(66)))
			} else {
				line.Style(s.Width(s.Fill))
			}
			line.Children(func() {
				e := Skeleton(SkeletonProps{Animation: p.Animation})
				e.Style(s.Height(func() float32 { return float32(int(font()*1.3 + 0.5)) }))
			})
		}
	})
	return col
}

// SkeletonAvatar holds the place of an Avatar: 40 DIPs when Size is zero.
func SkeletonAvatar(size float32, shape AvatarShape, a SkeletonAnimation) ui.Element {
	if size == 0 {
		size = 40
	}
	e := Skeleton(SkeletonProps{Width: size, Height: size, Circle: shape == AvatarCircle, Animation: a})
	if shape == AvatarSquare {
		e.Style(s.Radius(max(size/6, 2)))
	}
	return e
}
