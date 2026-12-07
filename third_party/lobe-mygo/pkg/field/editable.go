package field

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type EditableTextProps struct {
	// NoEditIcon hides the edit button beside the text; editing then starts by setting editing.
	NoEditIcon bool
	// Variant picks the editing field's surface, as Input's.
	Variant InputVariant
	// Size sets the height (24, 32 or 40), as Input's.
	Size theme.Size
	// OnChangeEnd runs with the new text when an edit is saved.
	OnChangeEnd func(text string)
}

// EditableText shows value as text with an edit button; while editing it is a field holding a
// draft, which Enter or the save button writes to value and Escape drops. A changed draft shows
// buttons to reset and save it.
func EditableText(value *ui.Signal[string], editing *ui.Signal[bool], p EditableTextProps) ui.Element {
	height := float32(32)
	switch p.Size {
	case theme.Small:
		height = 24
	case theme.Large:
		height = 40
	}
	draft := ui.NewSignal(value.Peek())
	// An edit started from outside begins from the value it edits.
	ui.Watch(editing.Get, func(on, prev bool) {
		if on && !prev {
			draft.Set(value.Peek())
		}
	})

	save := func() {
		text := draft.Peek()
		value.Set(text)
		editing.Set(false)
		if p.OnChangeEnd != nil {
			p.OnChangeEnd(text)
		}
	}
	cancel := func() { editing.Set(false) }

	root := ui.Row()
	root.Style(s.Height(height), s.Gap(8), s.Align(s.Center), s.Width(s.Fill))
	root.Children(func() {
		ui.Show(editing.Get, func() {
			var in *ui.TextInputElement
			field := fieldRow(p.Size)
			field.Style(s.Height(height), s.Grow(1))
			field.Children(func() {
				in = ui.TextInputBase(draft)
				in.FocusRing(false)
				in.AutoFocus()
				in.OnSubmit(save)
				in.OnShortcut(0, ui.KeyEscape, cancel)
				if p.Size == theme.Small {
					in.Style(s.FontSize(14))
				}
				in.Style(s.Grow(1), s.MinWidth(0))
				field.Style(fieldSurface(p.Size, p.Variant, func() bool { return false }, in.Focused))
				ui.Show(func() bool { return draft.Get() != value.Get() }, func() {
					ui.Row().Style(s.Gap(2), s.Margin(0, -4, 0, 0)).Children(func() {
						action.ActionIcon(lucide.RotateCcw(), action.ActionIconProps{
							Size:      theme.Small,
							TitleText: func() string { return l10n.Text("reset") },
						}).OnClick(func() { draft.Set(value.Peek()) })
						action.ActionIcon(lucide.Save(), action.ActionIconProps{
							Size:      theme.Small,
							Variant:   action.ActionIconFilled,
							TitleText: func() string { return l10n.Text("submit") },
						}).OnClick(save)
					})
				})
			})
		}, func() {
			ui.Text(func() string { return value.Get() }).Style(s.SingleLine(true), s.MinWidth(0))
			if p.NoEditIcon {
				return
			}
			action.ActionIcon(lucide.PenLine(), action.ActionIconProps{
				Size:      theme.Small,
				TitleText: func() string { return l10n.Text("edit") },
			}).OnClick(func() {
				draft.Set(value.Peek())
				editing.Set(true)
			})
		})
	})
	return root
}
