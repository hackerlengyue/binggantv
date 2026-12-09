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

// One tip shows at a time in a window, so both the active tip and the warm window in which the
// next shows at once are kept per window, held weakly so keeping them here retains neither closed
// windows nor the elements of tips that are gone.
type tipHandle struct {
	deactivate func()
}

type windowTips struct {
	c      weak.Pointer[ui.Context]
	active weak.Pointer[tipHandle]
	lastAt time.Time
}

var tipRegistry struct {
	mu      sync.Mutex
	windows []*windowTips
}

func tipWindowLocked(c *ui.Context, create bool) *windowTips {
	var found *windowTips
	n := 0
	for _, w := range tipRegistry.windows {
		wc := w.c.Value()
		if wc == nil {
			continue
		}
		tipRegistry.windows[n] = w
		n++
		if wc == c {
			found = w
		}
	}
	clear(tipRegistry.windows[n:])
	tipRegistry.windows = tipRegistry.windows[:n]
	if found == nil && create {
		found = &windowTips{c: weak.Make(c)}
		tipRegistry.windows = append(tipRegistry.windows, found)
	}
	return found
}

func activateTip(c *ui.Context, h *tipHandle) {
	tipRegistry.mu.Lock()
	w := tipWindowLocked(c, true)
	var prev *tipHandle
	if cur := w.active.Value(); cur != h {
		prev = cur
	}
	w.active = weak.Make(h)
	tipRegistry.mu.Unlock()
	if prev != nil && prev.deactivate != nil {
		prev.deactivate()
	}
}

func deactivateTip(c *ui.Context, h *tipHandle, at time.Time) {
	tipRegistry.mu.Lock()
	if w := tipWindowLocked(c, false); w != nil && w.active.Value() == h {
		w.active = weak.Pointer[tipHandle]{}
		if !at.IsZero() {
			w.lastAt = at
		}
	}
	tipRegistry.mu.Unlock()
}

func tipWarmState(c *ui.Context, h *tipHandle) (otherActive bool, lastAt time.Time) {
	tipRegistry.mu.Lock()
	defer tipRegistry.mu.Unlock()
	if w := tipWindowLocked(c, false); w != nil {
		cur := w.active.Value()
		return cur != nil && cur != h, w.lastAt
	}
	return false, time.Time{}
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

	// The theme around the tooltip, read live: a theme.Scope's theme as the scope changes it, or
	// the window's as its appearance does, so a custom TooltipDelay survives scope switches and
	// light-to-dark-to-light round trips alike.
	themes := theme.ThemeReader()

	armed := ui.NewSignal(false)
	handedOff := ui.NewSignal(false)
	visible := ui.NewMemo(func() bool {
		return armed.Get() && read() != ""
	})

	var cancel func()
	var hoverSince time.Time
	hovering, focused, dismissed := false, false, false

	cancelTimer := func() {
		if cancel != nil {
			cancel()
			cancel = nil
		}
	}

	var handle *tipHandle
	handle = &tipHandle{
		deactivate: func() {
			cancelTimer()
			handedOff.Set(true)
			if armed.Peek() {
				armed.Set(false)
			}
		},
	}

	delayFor := func(th *ui.Theme) time.Duration {
		var d time.Duration
		if th != nil {
			d = th.TooltipDelay
		}
		switch {
		case d < 0:
			return 0
		case d == 0:
			return tipDelay
		}
		return d
	}
	delay := func() time.Duration {
		return delayFor(themes.Peek())
	}
	hide := func() {
		cancelTimer()
		if armed.Peek() {
			armed.Set(false)
		}
	}
	dismiss := func() {
		dismissed = true
		hide()
	}
	arm := func() {
		cancelTimer()
		handedOff.Set(false)
		if !armed.Peek() {
			armed.Set(true)
		}
	}
	schedule := func(d time.Duration) {
		cancelTimer()
		if d <= 0 {
			arm()
			return
		}
		cancel = c.After(d, func() {
			cancel = nil
			if hovering && !dismissed {
				arm()
			}
		})
	}
	warm := func() bool {
		if visible.Peek() {
			return true
		}
		other, at := tipWarmState(c, handle)
		if other {
			return true
		}
		return !at.IsZero() && c.Now().Sub(at) <= delay()*2/3
	}

	ui.Watch(visible.Get, func(on, _ bool) {
		if on {
			activateTip(c, handle)
		} else {
			deactivateTip(c, handle, c.Now())
		}
	})
	ui.Watch(func() time.Duration {
		return delayFor(themes.Get())
	}, func(d, _ time.Duration) {
		if !hovering || dismissed || armed.Peek() || cancel == nil {
			return
		}
		elapsed := c.Now().Sub(hoverSince)
		if elapsed < 0 {
			elapsed = 0
		}
		remaining := d - elapsed
		if d <= 0 || remaining <= 0 {
			arm()
			return
		}
		schedule(remaining)
	})

	ui.OnCleanup(func() {
		cancelTimer()
		deactivateTip(c, handle, time.Time{})
	})
	anchor.OnHover(func(in bool) {
		hovering = in
		if !in {
			hoverSince = time.Time{}
			// Always clear dismissed when the pointer leaves so re-entering can show the tip
			// again even if keyboard focus remained on the anchor after a click.
			dismissed = false
			if !focused {
				hide()
			}
			return
		}
		if dismissed {
			return
		}
		if warm() {
			arm()
			return
		}
		hoverSince = c.Now()
		schedule(delay())
	})
	anchor.OnFocus(func(on bool) {
		focused = on && anchor.FocusVisible()
		if on {
			if focused && !dismissed {
				arm()
			}
			return
		}
		if !hovering {
			dismissed = false
			hide()
		}
	})
	anchor.ObserveInput(func(ev ui.InputEvent) {
		switch ev.Kind {
		case ui.InputPointerDown:
			dismiss()
		case ui.InputKeyDown:
			if ev.Key == ui.KeyEnter || ev.Key == ui.KeySpace || ev.Key == ui.KeyEscape {
				dismiss()
			}
		}
	})

	ui.Show(visible.Get, func() {
		ui.AttachTo(anchor, p.Placement.place(tipGap), func(tip ui.Element) {
			tip.Role(ui.RoleTooltip).
				IgnoreInput(true).
				OverlayShortcut(0, ui.KeyEscape, dismiss).
				Style(
					s.Padding(4, 8),
					s.MaxWidth(320),
					s.Dynamic(func() s.Attr {
						if handedOff.Get() {
							return s.Attr{}
						}
						return motion.Toward(motion.Tooltip(), p.Placement.side()).Attr()
					}),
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
				if text == "" {
					return
				}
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
