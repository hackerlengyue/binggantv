package feedback

import (
	"math"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type SpinVariant int

const (
	SpinDefault SpinVariant = iota
	SpinNetwork
)

type SpinProps struct {
	// Variant is a turning loader, or a network of pulsing nodes for work over a network, as an
	// agent's.
	Variant SpinVariant
	// Size is the indicator's size: 14, 20 or 32 DIPs.
	Size theme.Size
	// CustomSize, if set, is the indicator's size in DIPs instead.
	CustomSize float32
	// Percent, if set, shows a ring filled that far, from 0 to 100, instead of the loader.
	// PercentSource, when not nil, supplies it instead, following what it reads.
	Percent       *float32
	PercentSource func() float32
	// Tip shows under the indicator over content. TipText, when not nil, supplies it instead,
	// following what it reads.
	Tip     string
	TipText func() string
	// Spinning, if set, shows the indicator only while true; content shows either way.
	// SpinningSource, when not nil, supplies it instead, following what it reads.
	Spinning       *bool
	SpinningSource func() bool
}

// Spin shows that something is loading: an indicator alone, or over what content builds, dimmed.
// The indicator's animation stops while it is not spinning, and as it unmounts.
func Spin(p SpinProps, content func()) ui.Element {
	size := map[theme.Size]float32{theme.Small: 14, theme.Middle: 20, theme.Large: 32}[p.Size]
	if p.CustomSize > 0 {
		size = p.CustomSize
	}
	if content == nil {
		root := ui.Row().Role(ui.RoleStatus)
		root.Style(
			s.Align(s.Center),
			s.AlignSelf(s.Start),
			s.NoShrink(true),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
		)
		root.Children(func() {
			ui.Show(spinSpinning(p), func() { spinGlyph(p, size) })
		})
		return root
	}
	root := ui.Box()
	root.Children(func() {
		content()
		ui.Show(spinSpinning(p), func() {
			ui.Column().Role(ui.RoleStatus).Style(
				s.Position(s.Absolute),
				s.Width(s.Fill),
				s.Height(s.Fill),
				s.Gap(8),
				s.Align(s.Center),
				s.Justify(s.Center),
				theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.Of(
						s.Background(tk.BgContainer.Alpha(0.7)),
						s.TextColor(tk.TextSecondary),
					)
				}),
			).Children(func() {
				spinGlyph(p, size)
				if tip := spinTip(p); tip != nil {
					ui.Show(func() bool { return tip() != "" }, func() {
						ui.Text(tip).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.FontSize(tk.FontSizeSM)
						}))
					})
				}
			})
		})
	})
	return root
}

// spinSpinning reads whether the indicator shows.
func spinSpinning(p SpinProps) func() bool {
	if p.SpinningSource != nil {
		return p.SpinningSource
	}
	on := true
	if p.Spinning != nil {
		on = *p.Spinning
	}
	return func() bool { return on }
}

// spinTip reads the tip, or nil when there is none.
func spinTip(p SpinProps) func() string {
	if p.TipText != nil {
		return p.TipText
	}
	if p.Tip != "" {
		return func() string { return p.Tip }
	}
	return nil
}

func spinGlyph(p SpinProps, size float32) {
	switch {
	case p.Variant == SpinNetwork:
		networkGlyph(size)
	case spinPercent(p) != nil:
		percentRing(spinPercent(p), size)
	default:
		spin := ui.Loop(time.Second, ui.Linear)
		ui.Icon(lucide.LoaderCircle()).Style(
			s.FontSize(size),
			s.Rotate(func() float32 { return spin.Get() * 360 }),
		)
	}
}

// spinPercent reads the percent of a determinate ring, or nil without one.
func spinPercent(p SpinProps) func() float32 {
	if p.PercentSource != nil {
		return p.PercentSource
	}
	if p.Percent != nil {
		v := *p.Percent
		return func() float32 { return v }
	}
	return nil
}

func percentRing(read func() float32, size float32) {
	// The tokens of the theme around the ring, read live: a theme.Scope's as its
	// accent changes, or the window's. The reader resolves the scope exactly even
	// in a window not drawn active, where TokensFor cannot tell the scope's
	// dimmed copy from the window's.
	tokens := theme.TokensReader()
	frac := ui.NewMemo(func() float32 { return clampFloat(read(), 0, 100) / 100 })
	ring := ui.Box().IgnoreInput(true)
	ring.Style(s.Width(size), s.Height(size), s.NoShrink(true))
	ring.Draw(func(pt *ui.Painter, r ui.Rect) {
		tk := tokens.Peek()
		f := frac.Peek()
		k := r.W / 24
		cx, cy, rad := r.X+12*k, r.Y+12*k, 9*k
		var track ui.Path
		pt.StrokePath(track.Circle(cx, cy, rad), 2.5*k, tk.FillTertiary)
		if f <= 0 {
			return
		}
		var arc ui.Path
		steps := max(2, int(96*f))
		for i := 0; i <= steps; i++ {
			a := float64(f) * 2 * math.Pi * float64(i) / float64(steps)
			x, y := cx+rad*float32(math.Sin(a)), cy-rad*float32(math.Cos(a))
			if i == 0 {
				arc.MoveTo(x, y)
			} else {
				arc.LineTo(x, y)
			}
		}
		pt.StrokePath(arc.Cap(ui.RoundCap), 2.5*k, tk.Primary)
	})
	ui.Effect(func() {
		_ = frac.Get()
		_ = tokens.Get()
		ring.Repaint()
	})
}

const networkPeriod = 20 * time.Second

func networkGlyph(size float32) {
	// The tokens of the theme around the glyph, as percentRing reads them.
	tokens := theme.TokensReader()
	box := ui.Box().IgnoreInput(true)
	box.Style(s.Width(size), s.Height(size), s.NoShrink(true))
	progress := ui.Loop(networkPeriod, ui.Linear)
	box.Draw(func(pt *ui.Painter, r ui.Rect) {
		t := float64(progress.Peek()) * networkPeriod.Seconds()
		color := tokens.Peek().TextSecondary
		k := size / 100
		at := func(x, y float32) (float32, float32) { return r.X + x*k, r.Y + y*k }
		node := max(6, 2/k) * k / 2
		particle := max(3, 1.5/k) * k / 2
		for layer := range 2 {
			for from := range 3 {
				for to := range 3 {
					var line ui.Path
					x1, y1 := at(25+float32(layer)*25, 25+float32(from)*25)
					x2, y2 := at(50+float32(layer)*25, 25+float32(to)*25)
					pt.StrokePath(line.MoveTo(x1, y1).LineTo(x2, y2), 0.5*k, color.Alpha(0.3))
				}
			}
		}
		i := 0
		for layer := range 3 {
			for row := range 3 {
				a := keyframe(frac((t-0.2*float64(i))/2), 0.3, 1)
				x, y := at(25+float32(layer)*25, 25+float32(row)*25)
				var dot ui.Path
				pt.FillPath(dot.Circle(x, y, node), color.Alpha(a))
				i++
			}
		}
		for n := range 3 {
			ph := frac((t - 0.6*float64(n)) / 2)
			x, y := at(25+50*float32(motion.CSSEase(float32(ph))), 50)
			var dot ui.Path
			pt.FillPath(dot.Circle(x, y, particle), color.Alpha(keyframe(ph, 0.5, 1)))
		}
		ph := frac(t / 2)
		sz := keyframe(ph, 0.8, 1) * 6 * k
		cx, cy := at(50, 50)
		pt.Fill(ui.Rect{X: cx - sz/2, Y: cy - sz/2, W: sz, H: sz}, color.Alpha(keyframe(ph, 0.5, 1)), 0)
		var spinRing ui.Path
		turn := float32(t/networkPeriod.Seconds()) * 2 * math.Pi * 40 * k
		spinRing.Circle(cx, cy, 39.5*k).Dash(-turn, 3*k, 3*k)
		pt.StrokePath(&spinRing, k, color.Alpha(0.4))
	})
	ui.Effect(func() {
		_ = progress.Get()
		_ = tokens.Get()
		box.Repaint()
	})
}

func frac(x float64) float64 { return x - math.Floor(x) }

func keyframe(phase float64, rest, peak float32) float32 {
	if phase < 0.5 {
		return rest + (peak-rest)*motion.CSSEase(float32(phase*2))
	}
	return peak + (rest-peak)*motion.CSSEase(float32(phase*2-1))
}
