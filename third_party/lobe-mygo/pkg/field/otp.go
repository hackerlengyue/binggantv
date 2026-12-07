package field

import (
	"unicode"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type InputOTPProps struct {
	// Length is how many characters the code has: 6 when zero.
	Length int
	// Alphanumeric takes letters as well as digits.
	Alphanumeric bool
	// Variant picks the cells' surface, as Input's.
	Variant InputVariant
	// Size sets the cells' height (24, 32 or 40) and font size, as Input's.
	Size theme.Size
	// OnComplete runs with the code once all of its characters are in.
	OnComplete func(code string)
}

// InputOTP edits a one-time code in a row of cells, one character each, which typing fills from the
// first and Backspace empties from the last. It returns the text input behind the cells.
func InputOTP(value *ui.Signal[string], p InputOTPProps) *ui.TextInputElement {
	n := p.Length
	if n <= 0 {
		n = 6
	}
	clean := func(s string) string {
		out := make([]rune, 0, n)
		for _, r := range s {
			if len(out) < n && (unicode.IsDigit(r) || p.Alphanumeric && unicode.IsLetter(r)) {
				out = append(out, r)
			}
		}
		return string(out)
	}
	cells := func() []rune { return []rune(clean(value.Get())) }

	lastCompleted := ""
	if init := clean(value.Peek()); len([]rune(init)) == n {
		lastCompleted = init
	}
	first := true
	ui.Watch(value.Get, func(v, _ string) {
		if c := clean(v); c != v {
			value.Set(c)
			return
		}
		if first {
			first = false
			return
		}
		if len([]rune(v)) < n {
			lastCompleted = ""
			return
		}
		if v != lastCompleted {
			lastCompleted = v
			if p.OnComplete != nil {
				p.OnComplete(v)
			}
		}
	})

	var in *ui.TextInputElement
	root := ui.Row()
	root.Style(s.Gap(8), s.Align(s.Center), s.AlignSelf(s.Start), s.NoShrink(true))
	root.Children(func() {
		in = ui.TextInputBase(value)
		in.MaxLength(n)
		in.FocusRing(false)
		in.Style(
			s.Position(s.Absolute),
			s.Left(0),
			s.Top(0),
			s.Right(0),
			s.Bottom(0),
			s.Opacity(0),
		)
		for i := range n {
			cell := styleFieldRow(ui.Row(), p.Size, p.Variant, func() bool { return false }, activeCell(i, n, in, cells))
			cell.IgnoreInput(true)
			cell.Style(s.Width(32), s.PaddingX(0), s.Justify(s.Center))
			cell.Children(func() {
				ui.Text(func() string {
					runes := cells()
					if i < len(runes) {
						return string(runes[i])
					}
					return ""
				}).Style(s.FontFeatures("tnum"))
			})
		}
	})
	return in
}

// activeCell reports whether cell i shows the caret while the input has the focus: the cell of
// the next character, or the last one with the code full.
func activeCell(i, n int, in *ui.TextInputElement, cells func() []rune) func() bool {
	return func() bool {
		if !in.Focused() {
			return false
		}
		count := len(cells())
		return i == count || (i == n-1 && count == n)
	}
}
