package action

import (
	"reflect"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type CopyButtonProps struct {
	// Variant picks the surface, as ActionIcon's.
	Variant ActionIconVariant
	// Size sets the button and icon size, as ActionIcon's.
	Size theme.Size
	// Icon replaces the copy icon.
	Icon *ui.SVG
}

const copiedFor = 2 * time.Second

// CopyButton copies content to the clipboard when clicked, and shows a check and says "Copied"
// for two seconds after. content is read as the click happens, so a function, signal or memo of
// it copies what it holds then.
func CopyButton[L ui.StringValue](content L, p CopyButtonProps) ui.Element {
	c := ui.Current()
	read := stringReader(content)
	copied := ui.NewSignal(false)
	var cancel func()

	b := ui.ButtonBase()
	b.OnClick(func() {
		c.Clipboard().SetText(read())
		copied.Set(true)
		if cancel != nil {
			cancel()
		}
		cancel = c.After(copiedFor, func() {
			cancel = nil
			copied.Set(false)
		})
	})
	ui.OnCleanup(func() {
		if cancel != nil {
			cancel()
			cancel = nil
		}
	})

	icon := p.Icon
	if icon == nil {
		icon = lucide.Copy()
	}
	StyleActionIcon(b, icon, ActionIconProps{
		Variant:    p.Variant,
		Size:       p.Size,
		ActiveWhen: copied.Get,
		TitleText: func() string {
			if copied.Get() {
				return ""
			}
			return l10n.TextOf(c, "copy")
		},
		IconSource: func() *ui.SVG {
			if copied.Get() {
				return lucide.Check()
			}
			return icon
		},
	})
	b.Label(func() string {
		if copied.Get() {
			return l10n.TextOf(c, "copied")
		}
		return l10n.TextOf(c, "copy")
	})
	ui.Show(copied.Get, func() {
		ui.AttachTo(b, ui.Placement{Side: ui.SideTop, Align: s.Center, Offset: 6}, func(tip ui.Element) {
			tip.Role(ui.RoleTooltip).
				IgnoreInput(true).
				Style(
					s.Padding(4, 8),
					s.MaxWidth(320),
					motion.Toward(motion.Tooltip(), motion.Top).Attr(),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Of(
							s.Radius(tk.BorderRadiusSM),
							s.Background(tk.BgElevated),
							s.TextColor(tk.TextLabel),
							s.FontSize(tk.FontSizeSM),
						)
					}),
				)
			theme.Elevate(tip, theme.BoxShadowTertiary)
			ui.Text(l10n.Bind("copied"))
		})
	})
	return b
}

// stringReader reads any ui.StringValue, a named string type included, each time it is called.
func stringReader[V ui.StringValue](v V) func() string {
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
	panic("action: unsupported ui.StringValue")
}
