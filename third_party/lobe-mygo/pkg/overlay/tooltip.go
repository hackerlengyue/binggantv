package overlay

import (
	"reflect"
	"sync"
	"time"
	"weak"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

// tipGap is how far the tip sits from its anchor.
const tipGap = 6

// tipDelay is how long the pointer rests on the anchor before the tip shows, unless the theme's
// TooltipDelay says otherwise; within two thirds of it after a tip went, the next shows at once.
const tipDelay = 600 * time.Millisecond

// tipContentTransition fades the tip's content in as it shows, over 120 ms.
var tipContentTransition = s.Of(
	ui.Animate(&ui.Transition{
		Animation: ui.Animation{Duration: 120 * time.Millisecond, Ease: motion.EaseOut},
		Opacity:   true,
	}),
	s.Enter(s.Opacity(0)),
)

// One tip shows at a time in a window, so the warm window in which the next shows at once is kept
// for the window, as MyGo's own tips keep it: the window is held weakly, so that keeping it here
// does not keep the window alive.
var tipWarmth struct {
	mu sync.Mutex
	c  weak.Pointer[ui.Context]
	at time.Time
}

func markTipHidden(c *ui.Context, at time.Time) {
	tipWarmth.mu.Lock()
	tipWarmth.c, tipWarmth.at = weak.Make(c), at
	tipWarmth.mu.Unlock()
}

func lastTipHidden(c *ui.Context) (time.Time, bool) {
	tipWarmth.mu.Lock()
	defer tipWarmth.mu.Unlock()
	if tipWarmth.c.Value() != c {
		return time.Time{}, false
	}
	return tipWarmth.at, true
}

type TooltipProps struct {
	// Placement is the side of the anchor the tip shows on.
	Placement Placement
	// Hotkey shows a key combination after the text, written as display.Hotkey takes it, as "mod+k".
	Hotkey string
}

// Tooltip shows text by anchor once the pointer rests on it, or the keyboard focus comes to it,
// and describes anchor to assistive technology.
func Tooltip[L ui.StringValue](anchor ui.Element, text L, p TooltipProps) {
	if anchor.ID() == 0 {
		return
	}
	anchor.Description(text)
	c := ui.Current()
	read := stringValue(text)
	open := ui.NewSignal(false)
	var cancel func()
	showing, hovering := false, false

	delay := func() time.Duration {
		d := c.Theme().TooltipDelay
		switch {
		case d < 0:
			return 0
		case d == 0:
			return tipDelay
		}
		return d
	}
	hide := func() {
		if cancel != nil {
			cancel()
			cancel = nil
		}
		if open.Peek() {
			open.Set(false)
			showing = false
			markTipHidden(c, c.Now())
		}
	}
	show := func() {
		if read() == "" {
			return
		}
		if cancel != nil {
			cancel()
			cancel = nil
		}
		if !open.Peek() {
			open.Set(true)
			showing = true
		}
	}
	warm := func() bool {
		if showing {
			return true
		}
		at, ok := lastTipHidden(c)
		return ok && c.Now().Sub(at) <= delay()*2/3
	}

	ui.OnCleanup(func() {
		if cancel != nil {
			cancel()
			cancel = nil
		}
	})
	anchor.OnHover(func(in bool) {
		hovering = in
		switch {
		case !in && !anchor.FocusVisible():
			hide()
		case in && (warm() || delay() == 0):
			show()
		case in:
			if cancel != nil {
				cancel()
				cancel = nil
			}
			cancel = c.After(delay(), func() {
				cancel = nil
				show()
			})
		}
	})
	anchor.OnFocus(func(on bool) {
		if on {
			if anchor.FocusVisible() {
				show()
			}
		} else if !hovering {
			hide()
		}
	})
	anchor.OnPress(func(down bool) {
		if down {
			hide()
		}
	})

	ui.Show(open.Get, func() {
		ui.AttachTo(anchor, p.Placement.place(tipGap), func(tip ui.Element) {
			tip.Role(ui.RoleTooltip).
				IgnoreInput(true).
				OverlayShortcut(0, ui.KeyEscape, hide).
				Style(
					s.Padding(4, 8),
					s.MaxWidth(320),
					motion.Toward(motion.Tooltip(), p.Placement.side()).Attr(),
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
			ui.DynamicOn(read, func(text string) {
				ui.Row().Style(s.Gap(6), tipContentTransition).Children(func() {
					ui.Text(text)
					if p.Hotkey != "" {
						display.Hotkey(p.Hotkey, display.HotkeyProps{Compact: true})
					}
				})
			})
		})
	})
}

// stringValue reads any ui.StringValue, a named string type included.
func stringValue[V ui.StringValue](v V) func() string {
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
	panic("overlay: unsupported ui.StringValue")
}
