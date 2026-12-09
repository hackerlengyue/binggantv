package choice

import (
	"reflect"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type CheckboxShape int

const (
	CheckboxSquare CheckboxShape = iota
	CheckboxCircle
)

type CheckboxProps struct {
	// Indeterminate shows a dash instead of a check, for a box over a partly checked group.
	Indeterminate bool
	// IndeterminateWhen, when non-nil, dynamically controls the indeterminate state in place of Indeterminate.
	IndeterminateWhen func() bool
	// Shape rounds the box: CheckboxSquare has 4 DIP corners, CheckboxCircle is round.
	Shape CheckboxShape
	// Size is the box's side in DIPs; 0 is 16.
	Size float32
}

var (
	checkGlyph = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="3" stroke-linecap="round" stroke-linejoin="round"><path d="M20 6 9 17l-5-5"/></svg>`))
	dashGlyph  = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="3" stroke-linecap="round" stroke-linejoin="round"><path d="M5 12h14"/></svg>`))

	checkboxTransition = ui.Animate(&ui.Transition{
		Animation: ui.Animation{Duration: 150 * time.Millisecond, Ease: ui.CubicBezier(0.215, 0.61, 0.355, 1)},
		Colors:    true,
	})
)

// textReader reads a ui.StringValue as a function of its current text.
func textReader[V ui.StringValue](v V) func() string {
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.String {
		return rv.String
	}
	switch x := any(v).(type) {
	case func() string:
		return x
	case *ui.Signal[string]:
		return x.Get
	case *ui.Memo[string]:
		return x.Get
	case *ui.Async[string]:
		return x.Get
	}
	panic("choice: unsupported ui.StringValue")
}

// showText adds label as a single-line text while it has any text, following its reader.
func showText[V ui.StringValue](label V, read func() string) {
	ui.Show(func() bool { return read() != "" }, func() {
		ui.Text(label).Style(s.SingleLine(true))
	})
}

// Checkbox shows *checked as a box with a check, with a label that clicking also checks. Label
// follows what it reads, so a translated or changing label updates in place. Attach .OnChange to
// hear the user's own changes, not the app's.
func Checkbox[L ui.StringValue](checked *ui.Signal[bool], label L, p CheckboxProps) ui.Element {
	size := p.Size
	if size <= 0 {
		size = 16
	}
	read := textReader(label)

	mixed := func() bool {
		if p.IndeterminateWhen != nil {
			return p.IndeterminateWhen()
		}
		return p.Indeterminate
	}

	row := ui.CheckboxBase(checked)
	row.AccessMixed(mixed)
	if p.Indeterminate || p.IndeterminateWhen != nil {
		row.OnClick(func() {
			if ui.Untrack(mixed) {
				checked.Set(true)
			} else {
				checked.Set(!checked.Peek())
			}
			row.SetChanged()
		})
	}
	row.Style(
		s.Gap(8),
		s.Cursor(s.CursorPointer),
		s.Disabled(s.Cursor(s.CursorNotAllowed)),
	).Group().FocusRing(false)

	radius := float32(4)
	glyphScale := float32(0.75)
	if p.Shape == CheckboxCircle {
		radius, glyphScale = size/2, 0.66
	}

	filled := func() bool { return mixed() || checked.Get() }

	row.Children(func() {
		box := ui.Box().Style(
			s.Width(size),
			s.Height(size),
			s.Radius(radius),
			s.BorderWidth(1),
			s.Align(s.Center),
			s.Justify(s.Center),
			checkboxTransition,
			theme.Style(func(tk *theme.Tokens) s.Attr {
				if filled() {
					return s.Of(
						s.BorderColor(tk.Primary),
						s.Background(tk.Primary),
						s.TextColor(tk.PrimaryForeground),
					)
				}
				return s.Of(
					s.BorderColor(tk.BorderSecondary),
					s.Background(tk.BgContainer),
					s.TextColor(tk.PrimaryForeground),
					s.GroupHover(s.BorderColor(tk.Border)),
				)
			}),
		)
		box.Draw(func(pt *ui.Painter, r ui.Rect) {
			if row.FocusVisible() {
				pt.FocusRing(r, radius)
			}
		})
		ui.Effect(func() {
			row.FocusVisible()
			box.Repaint()
		})
		box.Children(func() {
			ui.Show(filled, func() {
				ui.Icon(func() *ui.SVG {
					if mixed() {
						return dashGlyph
					}
					return checkGlyph
				}).Style(s.FontSize(size * glyphScale))
			})
		})
		showText(label, read)
	})
	return row
}
