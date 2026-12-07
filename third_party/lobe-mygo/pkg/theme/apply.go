package theme

import (
	"sync"
	"sync/atomic"
	"time"
	"weak"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// Config is a light and a dark set of tokens that a window uses in place of
// Lobe UI's defaults, such as tokens generated from an app's own brand. Make it
// once with NewConfig and apply it at the top of each view; the components
// inside then draw with its tokens.
type Config struct {
	light, dark           Tokens
	lightTheme, darkTheme *ui.Theme
}

var (
	// configs maps each theme a Config made to the tokens it came from, so
	// TokensFor/TokensOf resolves exact brand tokens.
	configs sync.Map // *ui.Theme -> *Tokens

	nextConfigTag atomic.Int64

	defaults = NewConfig(lightTokens, darkTokens)
)

const defaultTooltipDelay = 600 * time.Millisecond

func withAlpha(c s.Color, a uint8) s.Color {
	c.A = a
	return c
}

// isDimmedCopyOf reports whether dimmed is the inactive-window shallow copy
// MyGo's dimmed(orig) produces (same fields as *orig, with Accent, AccentHover,
// AccentPressed and Selection faded to InactiveAccent).
func isDimmedCopyOf(dimmed, orig *ui.Theme) bool {
	if dimmed == nil || orig == nil || !orig.InactiveAccent.IsSet() {
		return false
	}
	a := orig.Resolve(orig.InactiveAccent)
	sel := withAlpha(a, orig.Resolve(orig.Selection).A)
	if dimmed.Accent != a || dimmed.AccentHover != a || dimmed.AccentPressed != a || dimmed.Selection != sel {
		return false
	}
	return dimmed.Dark == orig.Dark &&
		dimmed.DisableAutoDimming == orig.DisableAutoDimming &&
		dimmed.Background == orig.Background &&
		dimmed.Surface == orig.Surface &&
		dimmed.SurfaceHover == orig.SurfaceHover &&
		dimmed.SurfacePressed == orig.SurfacePressed &&
		dimmed.Border == orig.Border &&
		dimmed.Text == orig.Text &&
		dimmed.TextMuted == orig.TextMuted &&
		dimmed.AccentText == orig.AccentText &&
		dimmed.InactiveAccent == orig.InactiveAccent &&
		dimmed.Danger == orig.Danger &&
		dimmed.Warning == orig.Warning &&
		dimmed.Success == orig.Success &&
		dimmed.Focus == orig.Focus &&
		dimmed.FocusRingWidth == orig.FocusRingWidth &&
		dimmed.FocusRingOffset == orig.FocusRingOffset &&
		dimmed.Scrollbar == orig.Scrollbar &&
		dimmed.ScrollbarWidth == orig.ScrollbarWidth &&
		dimmed.ScrollbarStyle == orig.ScrollbarStyle &&
		dimmed.BorderStrong == orig.BorderStrong &&
		dimmed.Inverse == orig.Inverse &&
		dimmed.InverseText == orig.InverseText &&
		dimmed.Radius == orig.Radius &&
		dimmed.FontSize == orig.FontSize &&
		dimmed.Font == orig.Font &&
		dimmed.Spacing == orig.Spacing &&
		dimmed.TooltipDelay == orig.TooltipDelay
}

// NewConfig makes a Config from a light and a dark set of tokens. Their Dark
// fields are set to match. Keep the Config for the life of the app rather than
// making one for each frame: every Config is remembered.
func NewConfig(light, dark Tokens) *Config {
	light.Dark, dark.Dark = false, true
	cfg := &Config{light: light, dark: dark}
	cfg.lightTheme, cfg.darkTheme = cfg.light.Theme(), cfg.dark.Theme()
	// Tag each Config theme with a unique nanosecond offset below MyGo's 600ms
	// default TooltipDelay so MyGo's dimmed(*ui.Theme) shallow copy stays
	// distinguishable between Configs that differ only in accent fields.
	// Because isDimmedCopyOf reads live fields on *orig, callers may still
	// customize TooltipDelay afterward.
	cfg.lightTheme.TooltipDelay = defaultTooltipDelay - time.Duration(nextConfigTag.Add(1))
	cfg.darkTheme.TooltipDelay = defaultTooltipDelay - time.Duration(nextConfigTag.Add(1))
	configs.Store(cfg.lightTheme, &cfg.light)
	configs.Store(cfg.darkTheme, &cfg.dark)
	return cfg
}

// Apply makes the window follow the system's appearance with the Config's
// light and dark themes. Call it while a view is made, or from a handler.
func (cfg *Config) Apply() {
	ui.Current().SetThemes(cfg.lightTheme, cfg.darkTheme)
}

// Theme returns the Config's dark or light theme, for a Themed subtree or
// Context.SetTheme.
func (cfg *Config) Theme(dark bool) *ui.Theme {
	if dark {
		return cfg.darkTheme
	}
	return cfg.lightTheme
}

// Tokens returns a copy of the Config's dark or light tokens.
func (cfg *Config) Tokens(dark bool) *Tokens {
	t := cfg.light
	if dark {
		t = cfg.dark
	}
	return &t
}

// Default returns the Config of Lobe UI's own tokens, which Apply uses.
func Default() *Config { return defaults }

// Apply makes the window follow the system's appearance with Lobe UI's light
// and dark themes. Call it while a view is made, or from a handler.
func Apply() { defaults.Apply() }

func tryCurrentContext() (c *ui.Context) {
	defer func() {
		if recover() != nil {
			c = nil
		}
	}()
	return ui.Current()
}

func tryCurrentLitTheme() (th *ui.Theme) {
	c := tryCurrentContext()
	if c == nil {
		return nil
	}
	return ui.Untrack(c.Theme)
}

// TokensFor returns a copy of the tokens registered for th, or Lobe UI's light
// or dark defaults for any other theme. When MyGo hands Painter.Theme() an
// inactive-window dimmed copy of a registered Config theme, TokensFor resolves
// the matching Config's tokens.
func TokensFor(th *ui.Theme) *Tokens {
	if th == nil {
		return defaults.Tokens(false)
	}
	if tk, ok := configs.Load(th); ok {
		t := *tk.(*Tokens)
		return &t
	}
	if lit := tryCurrentLitTheme(); isDimmedCopyOf(th, lit) {
		if tk, ok := configs.Load(lit); ok {
			t := *tk.(*Tokens)
			return &t
		}
	}
	var unique *Tokens
	ambiguous := false
	configs.Range(func(k, v any) bool {
		orig := k.(*ui.Theme)
		if !isDimmedCopyOf(th, orig) {
			return true
		}
		tk := v.(*Tokens)
		if unique == nil {
			unique = tk
		} else if *unique != *tk {
			ambiguous = true
		}
		return true
	})
	if unique != nil && !ambiguous {
		t := *unique
		return &t
	}
	return defaults.Tokens(th.Dark)
}

// TokensOf returns a copy of the tokens of c.Theme(). Matching MyGo's
// Context.Theme() contract, this reads an enclosing ui.Themed during view
// construction and tracks the window's theme in bindings and effects. For
// reactive styles inside a ui.Themed subtree, use style.Palette,
// style.LightDark, or TokensFor(p.Theme()) inside Draw.
func TokensOf(c *ui.Context) *Tokens {
	return TokensFor(c.Theme())
}

// Of returns a copy of the tokens of ui.Current().Theme().
func Of() *Tokens {
	return TokensOf(ui.Current())
}

type styleScopeProbe struct {
	mountTheme   *ui.Theme
	themeFlipped *bool
	isScoped     *bool
}

var (
	styleScopeMu      sync.Mutex
	styleScopePending = map[*ui.Context][]styleScopeProbe{}
)

func scheduleStyleScopeProbe(c *ui.Context, probe styleScopeProbe) {
	styleScopeMu.Lock()
	_, queued := styleScopePending[c]
	styleScopePending[c] = append(styleScopePending[c], probe)
	styleScopeMu.Unlock()
	if queued {
		return
	}
	// One Post per context per mount batch; the map entry is removed on run so
	// no *ui.Context is retained beyond the current frame flush.
	c.Post(func() {
		styleScopeMu.Lock()
		probes := styleScopePending[c]
		delete(styleScopePending, c)
		styleScopeMu.Unlock()
		winTheme := ui.Untrack(c.Theme)
		for _, p := range probes {
			if !*p.themeFlipped && winTheme != p.mountTheme {
				*p.isScoped = true
			}
		}
	})
}

// Style builds a reactive style.Dynamic attribute bound to the calling
// window's Lobe tokens (capturing ui.Current() when called inside a view so
// multiple windows sharing a signal stay isolated). If called outside a window
// before mount, it binds lazily to the first window that evaluates it; for
// package-level multi-window styles, use style.Palette or style.LightDark.
func Style(fn func(*Tokens) s.Attr) s.Attr {
	if bound := tryCurrentContext(); bound != nil {
		var mountTheme *ui.Theme
		themeRuns := 0
		themeFlipped := false
		isScoped := false
		th := ui.NewMemo(func() *ui.Theme {
			cur := bound.Theme()
			themeRuns++
			if themeRuns == 1 {
				mountTheme = cur
				scheduleStyleScopeProbe(bound, styleScopeProbe{
					mountTheme:   mountTheme,
					themeFlipped: &themeFlipped,
					isScoped:     &isScoped,
				})
			} else {
				themeFlipped = true
			}
			return cur
		})
		return s.Dynamic(func() s.Attr {
			if isScoped {
				return fn(TokensFor(mountTheme))
			}
			cur := th.Get()
			if isScoped {
				return fn(TokensFor(mountTheme))
			}
			return fn(TokensFor(cur))
		})
	}
	var last weak.Pointer[ui.Context]
	return s.Dynamic(func() s.Attr {
		if c := tryCurrentContext(); c != nil {
			last = weak.Make(c)
			return fn(TokensOf(c))
		}
		if c := last.Value(); c != nil {
			return fn(TokensOf(c))
		}
		return fn(Of())
	})
}
