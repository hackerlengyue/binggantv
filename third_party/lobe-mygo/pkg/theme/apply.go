package theme

import (
	"runtime"
	"weak"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// Config is a light and a dark set of tokens that a window uses in place of
// Lobe UI's defaults, such as tokens generated from an app's own brand. Make it
// once with NewConfig and apply it at the top of each view; the components
// inside then draw with its tokens. To show a subtree in a theme of its own,
// make a Scope of Config.Theme.
type Config struct {
	light, dark           Tokens
	lightTheme, darkTheme *ui.Theme
}

// defaults is the Config of Lobe UI's own tokens.
var defaults = NewConfig(lightTokens, darkTokens)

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
// making one for each frame: its themes stay registered while they are used.
// NewConfig leaves the themes' TooltipDelay as the tokens set it (zero is
// MyGo's 0.6 s default), so callers may set a delay of their own afterward.
func NewConfig(light, dark Tokens) *Config {
	light.Dark, dark.Dark = false, true
	cfg := &Config{light: light, dark: dark}
	cfg.lightTheme, cfg.darkTheme = cfg.light.Theme(), cfg.dark.Theme()
	// The registry holds copies of the tokens, not the Config: a Config the
	// app drops is collected, and its themes' entries go with them (see
	// registerTokens).
	lightCopy, darkCopy := cfg.light, cfg.dark
	registerTokens(cfg.lightTheme, &lightCopy)
	registerTokens(cfg.darkTheme, &darkCopy)
	return cfg
}

// Apply makes the window follow the system's appearance with the Config's
// light and dark themes. Call it while a view is made, or from a handler.
func (cfg *Config) Apply() {
	ui.Current().SetThemes(cfg.lightTheme, cfg.darkTheme)
}

// Theme returns the Config's dark or light theme, for a Scope, a ui.Themed
// subtree or Context.SetTheme.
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

// TokensFor returns a copy of the tokens registered for th, or Lobe UI's light
// or dark defaults for any other theme. Every theme a Config made, the scope
// of every theme.Scope and every DeriveTheme's result is registered, so those
// resolve their exact tokens. When MyGo hands Painter.Theme() an
// inactive-window dimmed copy of a registered theme, TokensFor resolves the
// matching theme's tokens when one registered theme matches its fields
// uniquely; a copy two themes could have made (such as a Config or derived
// Scope differing from the window only in fields MyGo dims when inactive) falls
// back to Lobe UI's defaults rather than guessing. Custom Draw code inside a
// Scope that needs the scope's exact tokens even when inactive should capture
// TokensReader() during view construction.
func TokensFor(th *ui.Theme) *Tokens {
	if th == nil {
		return defaults.Tokens(false)
	}
	tk := tokensFor(th)
	runtime.KeepAlive(th)
	return tk
}

// tokensFor is TokensFor with its theme kept alive by the caller. It inspects
// only the thread-safe weak registry, never ambient UI thread state.
func tokensFor(th *ui.Theme) *Tokens {
	if e, ok := lookupTheme(th); ok {
		if tk := tokensOfEntry(e); tk != nil {
			return copyTokens(tk)
		}
	}
	if tk := dimmedTokens(th); tk != nil {
		return tk
	}
	return defaults.Tokens(th.Dark)
}

// dimmedTokens returns the tokens of the one registered theme th is the
// dimmed copy of, nil when none or more than one match with different tokens.
func dimmedTokens(th *ui.Theme) *Tokens {
	var unique *Tokens
	ambiguous := false
	themes.Range(func(k, v any) bool {
		orig := k.(weak.Pointer[ui.Theme]).Value()
		if orig == nil || !isDimmedCopyOf(th, orig) {
			return true
		}
		e := v.(themeEntry)
		if sc := e.scope.Value(); sc != nil {
			if latest := sc.latest.Load(); latest != nil && e.tokens != latest.tokens {
				// A version a newer one replaced: only the current one tells
				// what the window draws the scope in.
				return true
			}
		}
		tk := tokensOfEntry(e)
		if tk == nil {
			return true
		}
		if unique == nil {
			unique = tk
		} else if *unique != *tk {
			ambiguous = true
			return false
		}
		return true
	})
	if unique == nil || ambiguous {
		return nil
	}
	return copyTokens(unique)
}

// TokensOf returns a copy of the tokens of c.Theme(). Matching MyGo's
// Context.Theme() contract, this reads an enclosing Scope or ui.Themed during
// view construction and tracks the window's theme in bindings and effects. For
// reactive styles inside a Scope, use style.Palette, style.LightDark,
// TokensReader, or TokensFor(p.Theme()) inside Draw.
func TokensOf(c *ui.Context) *Tokens {
	return TokensFor(c.Theme())
}

// Of returns a copy of the tokens of ui.Current().Theme().
func Of() *Tokens {
	return TokensOf(ui.Current())
}

// StyleRule is what Style takes: the attributes an element draws with in the
// given tokens.
type StyleRule = func(*Tokens) s.Attr

// Style builds a reactive style.Dynamic attribute bound to the Lobe tokens of
// the scope or window the element is made in. Call it while the view is made,
// as one of the attributes of the element itself, or inside an enclosing
// Show, For, Dynamic or overlay body: it captures that element's own theme
// there, so windows sharing a rule stay isolated.
//
// Inside a Scope it follows the scope's tokens, which change with the scope's
// theme; outside a Scope it follows the window's theme, with best-effort
// pinning for a distinct bare static ui.Themed whose window theme does not flip
// before the first frame (use theme.Scope for guaranteed pinning or dynamic
// subtrees). An attribute made outside a window has no element of its own: give
// each element its own Style(rule) instead, which this form cannot isolate
// between live windows.
func Style(rule StyleRule) s.Attr {
	c := tryCurrentContext()
	if c == nil {
		// Made outside a window. Resolve what is around each element it lands
		// on as it is bound; it holds no window of its own, so a window that
		// goes leaves nothing behind.
		return s.Dynamic(func() s.Attr {
			cur := tryCurrentContext()
			if cur == nil {
				return rule(defaults.Tokens(false))
			}
			return rule(TokensFor(cur.Theme()))
		})
	}
	if sc := enclosingScope(c); sc != nil {
		return s.Dynamic(func() s.Attr { return rule(sc.tokens()) })
	}
	ambient := ambientThemeReader(c)
	return s.Dynamic(func() s.Attr {
		return rule(TokensFor(ambient.Get()))
	})
}

// ambientThemeReader tracks the theme around c outside any theme.Scope: either
// the window's live theme, or a bare static ui.Themed parent whose theme
// differs from the window's at mount time and remains stable until the first
// frame (Context.Post). MyGo exposes no public pre-paint API to distinguish a
// bare ui.Themed from the window when their theme pointers initially match or
// when SetTheme overwrites the window's theme before Post runs; callers
// needing guaranteed pinning or dynamic subtrees must use theme.Scope.
//
// An eager ui.Watch subscribes to c.Theme immediately so a window-level
// SetTheme call before the reader's first Get/Peek flips windowFlipped before
// the Context.Post probe runs and never gets misclassified as a bare ui.Themed
// subtree.
func ambientThemeReader(c *ui.Context) ui.Reader[*ui.Theme] {
	var (
		mount         *ui.Theme
		pinned        bool
		windowFlipped bool
	)
	first := true
	ui.Watch(c.Theme, func(cur, _ *ui.Theme) {
		if first {
			first = false
			mount = cur
			return
		}
		windowFlipped = true
	})
	th := ui.NewMemo(func() *ui.Theme {
		return c.Theme()
	})
	c.Post(func() {
		if mount == nil || pinned || windowFlipped {
			return
		}
		if ui.Untrack(func() *ui.Theme { return c.Theme() }) != mount {
			pinned = true
		}
	})
	return ambientReader{
		memo: th,
		resolve: func(cur *ui.Theme) *ui.Theme {
			if pinned {
				return mount
			}
			return cur
		},
	}
}

type ambientReader struct {
	memo    *ui.Memo[*ui.Theme]
	resolve func(*ui.Theme) *ui.Theme
}

func (r ambientReader) Get() *ui.Theme  { return r.resolve(r.memo.Get()) }
func (r ambientReader) Peek() *ui.Theme { return r.resolve(r.memo.Peek()) }
