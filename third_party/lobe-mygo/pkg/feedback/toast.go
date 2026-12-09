package feedback

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type ToastType int

const (
	ToastDefault ToastType = iota
	ToastInfo
	ToastSuccess
	ToastWarning
	ToastError
	ToastLoading
)

var toastTypeNames = []string{"", "info", "success", "warning", "error", "loading"}

type ToastProps struct {
	// ID names the toast: showing one with the ID of a toast on screen changes it. ShowToast makes
	// one up when it is empty.
	ID string
	// Title and Description are what the toast says; a toast with only a Description shows it in
	// primary text.
	Title, Description string
	// Type picks the icon and its color.
	Type ToastType
	// Timeout is how long the toast shows: 5 seconds when zero, until it is closed when negative.
	// The time stops while the pointer rests on the toasts.
	Timeout time.Duration
	// Action labels a button that runs OnAction and closes the toast, as Undo.
	Action   string
	OnAction func()
}

// ShowToast shows a toast in the ToastHost and returns its ID. Call it from a handler, or from a
// Watch's apply; a view body runs once and is not the place for it.
func ShowToast(o ToastProps) string {
	timeout := o.Timeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	// A Type outside the names, as one made from a number, is the default.
	typ := ""
	if o.Type >= 0 && int(o.Type) < len(toastTypeNames) {
		typ = toastTypeNames[o.Type]
	}
	return ui.Current().AddToast(ui.Toast{
		ID:          o.ID,
		Title:       o.Title,
		Description: o.Description,
		Type:        typ,
		Timeout:     timeout,
		Action:      o.Action,
		OnAction:    o.OnAction,
	})
}

type ToastPlacement int

const (
	ToastBottomRight ToastPlacement = iota
	ToastBottomLeft
	ToastBottom
	ToastTopRight
	ToastTopLeft
	ToastTop
)

type ToastHostProps struct {
	// Placement is the corner, or the middle of the edge, the toasts stack in.
	Placement ToastPlacement
}

const (
	toastWidth = 360
	toastGap   = 12
)

// ToastHost shows the toasts ShowToast adds; call it once in the view. The newest shows last,
// nearest the corner, and the pointer resting on them stops their time.
func ToastHost(p ToastHostProps) ui.Element {
	top := p.Placement >= ToastTopRight
	ui.ToastViewportBase(func(v ui.Element) {
		v.Style(s.Position(s.Absolute), s.MaxWidth(s.Percent(100)), s.Padding(0, 16), s.Gap(toastGap))
		switch p.Placement {
		case ToastBottomLeft, ToastTopLeft:
			v.Style(s.Left(0), s.Align(s.Start))
		case ToastBottom, ToastTop:
			v.Style(s.Left(0), s.Right(0), s.Align(s.Center))
		default:
			v.Style(s.Right(0), s.Align(s.End))
		}
		if top {
			v.Style(s.Top(16))
		} else {
			v.Style(s.Bottom(16))
		}
	}, func(t ui.ToastParts) {
		toast(t, top)
	})
	holder := ui.Box().IgnoreInput(true)
	holder.Style(s.Position(s.Absolute), s.Width(0), s.Height(0))
	return holder
}

// toast builds one of ToastHost's toasts.
func toast(t ui.ToastParts, top bool) {
	root := t.Root
	if t.Title == "" && t.Description != "" {
		// MyGo names the status by its title, which a toast showing only a
		// description lacks: name it by that.
		root.Label(t.Description)
	}
	root.Style(
		s.Width(toastWidth),
		s.MaxWidth(s.Percent(100)),
		s.NoShrink(true),
		s.Overflow(s.Clip),
		s.FontSize(14),
		motion.Toast(toastSide(top)).Attr(),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(
				s.Radius(tk.BorderRadiusLG),
				s.Background(tk.BgElevated),
				s.TextColor(tk.Text),
			)
		}),
	)
	theme.Elevate(root, theme.BoxShadowSecondary)
	root.Children(func() {
		ui.Row().Style(s.Gap(12), s.Padding(12, 16), s.Align(s.Start), s.NoShrink(true)).Children(func() {
			ui.Row().Style(s.Height(21), s.Align(s.Center), s.NoShrink(true)).Children(func() {
				glyph := ui.Icon(toastGlyph(t.Type)).Style(
					s.FontSize(18),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(toastTone(tk, t.Type)) }),
				)
				if t.Type == "loading" {
					// A loader that turns, resting as the desktop asks for less motion.
					turn := ui.Loop(time.Second, ui.Linear)
					glyph.Style(s.Rotate(func() float32 { return turn.Get() * 360 }))
				}
			})
			ui.Column().Style(s.Grow(1), s.MinWidth(0)).Children(func() {
				ui.Row().Style(s.Gap(8), s.Align(s.Start)).Children(func() {
					switch {
					case t.Title != "":
						ui.Text(t.Title).Style(s.FontWeight(s.Medium), s.LineHeight(1.5), s.Grow(1), s.Shrink(1), s.MinWidth(0))
					default:
						ui.Text(t.Description).Style(s.LineHeight(1.5), s.Grow(1), s.Shrink(1), s.MinWidth(0))
					}
					close := t.CloseButton()
					close.Label(l10n.Bind("close"))
					close.Style(
						s.Width(20),
						s.Height(20),
						s.NoShrink(true),
						s.Margin(1, 0, 0, 0),
						s.Cursor(s.CursorPointer),
						dialogCloseTransition,
						theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.Of(
								s.Radius(tk.BorderRadiusSM),
								s.TextColor(tk.TextSecondary),
								s.Hover(s.Background(tk.FillSecondary), s.TextColor(tk.Text)),
							)
						}),
					)
					close.Children(func() { ui.Icon(lucide.X()).Style(s.FontSize(14)) })
				})
				if t.Title != "" && t.Description != "" {
					ui.Text(t.Description).Style(
						s.FontSize(13),
						s.LineHeight(1.5),
						s.Margin(4, 0, 0, 0),
						s.MinWidth(0),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
					)
				}
				if t.Action != "" {
					ui.Row().Style(s.Justify(s.End), s.Margin(8, 0, 0, 0)).Children(func() {
						action := t.ActionButton()
						action.Style(
							s.Height(28),
							s.PaddingX(12),
							s.FontSize(12),
							s.FontWeight(s.Medium),
							s.Cursor(s.CursorPointer),
							dialogCloseTransition,
							theme.Style(func(tk *theme.Tokens) s.Attr {
								return s.Of(
									s.Radius(tk.BorderRadiusSM),
									s.Background(tk.Primary),
									s.TextColor(tk.PrimaryForeground),
									s.Hover(s.Background(tk.PrimaryHover)),
									s.Pressed(s.Background(tk.PrimaryActive)),
								)
							}),
						)
						action.Children(func() {
							ui.Text(t.Action).Style(s.SingleLine(true))
						})
					})
				}
			})
		})
	})
}

func toastSide(top bool) motion.Side {
	if top {
		return motion.Top
	}
	return motion.Bottom
}

func toastGlyph(typ string) *ui.SVG {
	switch typ {
	case "info":
		return lucide.Info()
	case "success":
		return lucide.CircleCheck()
	case "warning":
		return lucide.TriangleAlert()
	case "error":
		return lucide.CircleX()
	case "loading":
		return lucide.LoaderCircle()
	}
	return lucide.Info()
}

func toastTone(tk *theme.Tokens, typ string) s.Color {
	switch typ {
	case "info":
		return tk.Info
	case "success":
		return tk.Success
	case "warning":
		return tk.Warning
	case "error":
		return tk.Error
	case "loading":
		return tk.TextSecondary
	}
	return tk.Text
}
