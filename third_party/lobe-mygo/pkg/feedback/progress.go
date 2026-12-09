package feedback

import (
	"math"
	"reflect"
	"strconv"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type ProgressType int

const (
	ProgressLine ProgressType = iota
	ProgressCircle
)

type ProgressVariant int

const (
	ProgressBar ProgressVariant = iota
	ProgressSegments
	ProgressInset
)

type ProgressStatus int

const (
	ProgressNormal ProgressStatus = iota
	ProgressActive
	ProgressSuccess
	ProgressException
)

type ProgressProps struct {
	// Type draws a line or a circle.
	Type ProgressType
	// Variant draws the line as one bar, as Segments blocks, or as a filled pill beside the rest.
	Variant ProgressVariant
	// Status colors it: Active adds a moving shine, Success and Exception show a check and a cross
	// instead of the percent. StatusSource, when not nil, supplies it instead, following what it
	// reads.
	Status       ProgressStatus
	StatusSource func() ProgressStatus
	// Size sets the line's thickness (2, 4 or 6) and the circle's diameter (20, 40 or 72).
	Size theme.Size
	// ShowInfo shows the percent, or the status's icon.
	ShowInfo bool
	// Label shows above the line, on the start side.
	Label string
	// DescriptionText, when not nil, shows under the indicator, following what it reads.
	DescriptionText func() string
	// Format writes the percent: "40%" when nil.
	Format func(percent float32) string
	// Segments is how many blocks the Segments variant has: 20 when zero.
	Segments int
	// Color fills the progress instead of the status color.
	Color s.Color
}

var (
	progressMove  = ui.Animation{Duration: 300 * time.Millisecond, Ease: motion.CSSEase}
	progressShine = 1200 * time.Millisecond
)

// Progress shows how far along a task is, from 0 to 100 percent; the fill grows to a new percent
// over 300 ms. percent follows a function, signal or memo of a number.
func Progress[V ui.FloatValue](percent V, p ProgressProps) ui.Element {
	read, moving := float32Value(percent)
	pct := func() float32 { return clampFloat(read(), 0, 100) }
	var shown *ui.Animated
	if moving {
		shown = ui.AnimateTo(pct, progressMove)
	} else {
		shown = ui.NewAnimated(pct(), progressMove)
	}
	status := func() ProgressStatus {
		if p.StatusSource != nil {
			return p.StatusSource()
		}
		return p.Status
	}
	fill := func(tk *theme.Tokens) s.Color {
		if p.Color.IsSet() {
			return p.Color
		}
		switch status() {
		case ProgressActive:
			return tk.Info
		case ProgressSuccess:
			return tk.Success
		case ProgressException:
			return tk.Error
		}
		return tk.Primary
	}
	if p.Type == ProgressCircle {
		return progressCircle(pct, shown, fill, p)
	}
	thick := map[theme.Size]float32{theme.Small: 2, theme.Middle: 4, theme.Large: 6}[p.Size]
	block := map[theme.Size]float32{theme.Small: 4, theme.Middle: 8, theme.Large: 12}[p.Size]

	root := ui.Column().Role(ui.RoleProgress).Range(0, 100, func() float64 { return float64(pct()) })
	root.Style(s.Gap(6), s.Width(s.Fill))
	root.Children(func() {
		switch p.Variant {
		case ProgressSegments:
			ui.Row().Style(s.Gap(10), s.Align(s.Center), s.Width(s.Fill)).Children(func() {
				n := p.Segments
				if n <= 0 {
					n = 20
				}
				filled := func() int { return int(math.Round(float64(n) * float64(pct()) / 100)) }
				ui.Row().Style(s.Grow(1), s.MinWidth(0), s.Gap(2), s.Height(block)).Children(func() {
					for i := range n {
						ui.Box().Style(
							s.Grow(1),
							s.Basis(0),
							s.Height(block),
							s.Radius(1),
							theme.Style(func(tk *theme.Tokens) s.Attr {
								if i < filled() {
									return s.Background(fill(tk))
								}
								return s.Background(tk.FillTertiary)
							}),
						)
					}
				})
				if p.ShowInfo {
					progressInfoRow(fill, pct, status, 14, p)
				}
			})
		case ProgressInset:
			ui.Row().Style(s.Gap(10), s.Align(s.Center), s.Width(s.Fill)).Children(func() {
				ui.Row().Style(s.Grow(1), s.MinWidth(0), s.Gap(3), s.Height(block)).Children(func() {
					ui.Show(func() bool { return shown.Get() > 0 }, func() {
						ui.Box().Style(
							s.Grow(func() float32 { return shown.Get() / 100 }),
							s.Basis(0),
							s.MinWidth(block),
							s.Height(block),
							s.Radius(block/2),
							theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(fill(tk)) }),
						)
					})
					ui.Show(func() bool { return pct() < 100 }, func() {
						ui.Box().Style(
							s.Grow(func() float32 { return 1 - shown.Get()/100 }),
							s.Basis(0),
							s.Height(block),
							s.Radius(block/2),
							theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.FillSecondary) }),
						)
					})
				})
				if p.ShowInfo {
					progressInfoRow(fill, pct, status, 14, p)
				}
			})
		default:
			if p.Label != "" || p.ShowInfo {
				ui.Row().Style(
					s.Gap(12),
					s.Justify(s.SpaceBetween),
					s.FontSize(12),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
				).Children(func() {
					ui.Text(p.Label)
					if p.ShowInfo {
						ui.Row().Style(s.Font("monospace"), theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.TextColor(tk.Text)
						})).Children(func() { progressInfo(fill, pct, status, 14, p) })
					}
				})
			}
			track := ui.Box().Style(
				s.Width(s.Fill),
				s.Height(thick),
				s.Radius(thick/2),
				s.Overflow(s.Clip),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.FillTertiary) }),
			)
			track.Children(func() {
				bar := ui.Box().Style(
					s.Position(s.Absolute),
					s.Left(0),
					s.Top(0),
					s.Bottom(0),
					s.Width(func() s.Length { return s.Percent(shown.Get()) }),
					s.Radius(thick/2),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(fill(tk)) }),
				)
				ui.Show(func() bool { return status() == ProgressActive }, func() {
					shine := ui.Loop(progressShine, ui.Linear)
					bar.Style(s.Overflow(s.Clip))
					bar.Children(func() {
						ui.Box().IgnoreInput(true).Style(
							s.Position(s.Absolute),
							s.Top(0),
							s.Bottom(0),
							s.Width(80),
							s.Left(func() float32 {
								w := track.Size().Get().Width
								return -80 + (w+80)*shine.Get()
							}),
							ui.GradientFill(ui.LinearGradient{
								Angle: 90,
								Stops: []ui.GradientStop{
									{Color: s.RGBA(255, 255, 255, 0), At: 0},
									{Color: s.RGBA(255, 255, 255, 0.35), At: 0.5},
									{Color: s.RGBA(255, 255, 255, 0), At: 1},
								},
							}),
						)
					})
				})
			})
		}
		if p.DescriptionText != nil {
			ui.Text(p.DescriptionText).Style(
				s.FontSize(12),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
			)
		}
	})
	return root
}

// progressInfoRow shows the percent or the status's icon at the end of a row.
func progressInfoRow(fill func(*theme.Tokens) s.Color, pct func() float32, status func() ProgressStatus, size float32, p ProgressProps) {
	ui.Row().Style(
		s.Justify(s.End),
		s.MinWidth(32),
		s.FontSize(12),
		s.Font("monospace"),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
	).Children(func() { progressInfo(fill, pct, status, size, p) })
}

// progressInfo shows the percent as text, or a check or a cross for a finished status.
func progressInfo(fill func(*theme.Tokens) s.Color, pct func() float32, status func() ProgressStatus, size float32, p ProgressProps) {
	ui.Show(func() bool {
		st := status()
		return st == ProgressSuccess || st == ProgressException
	}, func() {
		ui.Icon(func() *ui.SVG {
			if status() == ProgressSuccess {
				return lucide.Check()
			}
			return lucide.X()
		}).Style(
			s.FontSize(size),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(fill(tk)) }),
		)
	}, func() {
		ui.Text(func() string { return progressText(p, pct()) }).
			Style(s.SingleLine(true), s.FontFeatures("tnum"))
	})
}

func progressText(p ProgressProps, pct float32) string {
	if p.Format != nil {
		return p.Format(pct)
	}
	return strconv.FormatFloat(float64(pct), 'f', -1, 32) + "%"
}

func progressCircle(pct func() float32, shown *ui.Animated, fill func(*theme.Tokens) s.Color, p ProgressProps) ui.Element {
	// The tokens of the theme around the circle, read live: a theme.Scope's as its status and
	// accent colors change, or the window's. The reader resolves the scope exactly even in a
	// window not drawn active, where TokensFor cannot tell the scope's dimmed copy from the
	// window's.
	tokens := theme.TokensReader()
	d := map[theme.Size]float32{theme.Small: 20, theme.Middle: 40, theme.Large: 72}[p.Size]
	stroke := map[theme.Size]float32{theme.Small: 2, theme.Middle: 3, theme.Large: 4}[p.Size]
	color := ui.NewMemo(func() s.Color { return fill(tokens.Get()) })
	buildCircle := func() ui.Element {
		root := ui.Row().Role(ui.RoleProgress).Range(0, 100, func() float64 {
			return float64(pct())
		})
		root.Style(
			s.Width(d),
			s.Height(d),
			s.Align(s.Center),
			s.Justify(s.Center),
			s.NoShrink(true),
			s.AlignSelf(s.Start),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
		)
		root.Draw(func(pt *ui.Painter, r ui.Rect) {
			tk := tokens.Peek()
			frac := shown.Peek() / 100
			cx, cy, rad := r.X+r.W/2, r.Y+r.H/2, d/2-stroke
			var ring ui.Path
			pt.StrokePath(ring.Circle(cx, cy, rad), stroke, tk.FillTertiary)
			if frac <= 0 {
				return
			}
			tint := fill(tk)
			var arc ui.Path
			steps := max(2, int(96*frac))
			for i := 0; i <= steps; i++ {
				a := float64(frac) * 2 * math.Pi * float64(i) / float64(steps)
				x, y := cx+rad*float32(math.Sin(a)), cy-rad*float32(math.Cos(a))
				if i == 0 {
					arc.MoveTo(x, y)
				} else {
					arc.LineTo(x, y)
				}
			}
			pt.StrokePath(arc.Cap(ui.RoundCap), stroke, tint)
		})
		ui.Effect(func() {
			_ = shown.Get()
			_ = color.Get()
			root.Repaint()
		})
		if p.ShowInfo && d >= 40 {
			font := float32(12)
			if d >= 72 {
				font = 17
			}
			root.Style(s.FontSize(font))
			root.Children(func() {
				ui.Show(func() bool {
					st := statusOf(p)
					return st == ProgressSuccess || st == ProgressException
				}, func() {
					ui.Icon(func() *ui.SVG {
						if statusOf(p) == ProgressSuccess {
							return lucide.Check()
						}
						return lucide.X()
					}).Style(s.FontSize(font+2), theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.TextColor(fill(tk))
					}))
				}, func() {
					ui.Text(func() string {
						text := strconv.FormatFloat(float64(pct()), 'f', -1, 32) + "%"
						if p.Format != nil {
							text = p.Format(pct())
						}
						return text
					}).Style(s.SingleLine(true), s.FontFeatures("tnum"))
				})
			})
		}
		return root
	}
	if p.DescriptionText == nil {
		return buildCircle()
	}
	wrap := ui.Column().Style(s.Gap(6), s.Align(s.Center), s.NoShrink(true), s.AlignSelf(s.Start))
	wrap.Children(func() {
		buildCircle().Style(s.AlignSelf(s.Center))
		ui.Text(p.DescriptionText).Style(
			s.FontSize(12),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
		)
	})
	return wrap
}

func statusOf(p ProgressProps) ProgressStatus {
	if p.StatusSource != nil {
		return p.StatusSource()
	}
	return p.Status
}

// float32Value reads any ui.FloatValue, a named number type included, each time it is called, and
// reports whether it changes.
func float32Value[V ui.FloatValue](v V) (func() float32, bool) {
	switch x := any(v).(type) {
	case float32:
		return func() float32 { return x }, false
	case float64:
		return func() float32 { return float32(x) }, false
	case int:
		return func() float32 { return float32(x) }, false
	case func() float64:
		return func() float32 { return float32(x()) }, true
	case *ui.Signal[float64]:
		return func() float32 { return float32(x.Get()) }, true
	case *ui.Memo[float64]:
		return func() float32 { return float32(x.Get()) }, true
	case *ui.Async[float64]:
		return func() float32 { return float32(x.Get()) }, true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Float32, reflect.Float64:
		f := float32(rv.Float())
		return func() float32 { return f }, false
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n := float32(rv.Int())
		return func() float32 { return n }, false
	}
	panic("feedback: Progress takes a number")
}
