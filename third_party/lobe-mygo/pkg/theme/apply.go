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

// sameUndimmedFields reports whether a and b agree on every exported *ui.Theme
// field that MyGo's dimmed() leaves untouched.
func sameUndimmedFields(a, b *ui.Theme) bool {
	return a.Dark == b.Dark &&
		a.DisableAutoDimming == b.DisableAutoDimming &&
		a.Background == b.Background &&
		a.Surface == b.Surface &&
		a.SurfaceHover == b.SurfaceHover &&
		a.SurfacePressed == b.SurfacePressed &&
		a.Border == b.Border &&
		a.Text == b.Text &&
		a.TextMuted == b.TextMuted &&
		a.AccentText == b.AccentText &&
		a.InactiveAccent == b.InactiveAccent &&
		a.Danger == b.Danger &&
		a.Warning == b.Warning &&
		a.Success == b.Success &&
		a.Focus == b.Focus &&
		a.FocusRingWidth == b.FocusRingWidth &&
		a.FocusRingOffset == b.FocusRingOffset &&
		a.Scrollbar == b.Scrollbar &&
		a.ScrollbarWidth == b.ScrollbarWidth &&
		a.ScrollbarStyle == b.ScrollbarStyle &&
		a.BorderStrong == b.BorderStrong &&
		a.Inverse == b.Inverse &&
		a.InverseText == b.InverseText &&
		a.Radius == b.Radius &&
		a.FontSize == b.FontSize &&
		a.Font == b.Font &&
		a.Spacing == b.Spacing &&
		a.TooltipDelay == b.TooltipDelay
}

// sameNativeTheme reports whether a and b have identical exported *ui.Theme fields.
func sameNativeTheme(a, b *ui.Theme) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Accent == b.Accent &&
		a.AccentHover == b.AccentHover &&
		a.AccentPressed == b.AccentPressed &&
		a.Selection == b.Selection &&
		sameUndimmedFields(a, b)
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
	return sameUndimmedFields(dimmed, orig)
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

// dimmedTokens returns the tokens of the registered theme th is the dimmed copy
// of, nil when none or genuinely ambiguous.
//
// Provenance rules prevent cross-window pollution: a token-only DeriveTheme
// (identical native *ui.Theme fields, custom Lobe tokens) or an unmounted
// derived theme in Window A never makes Window B's unique Config root theme
// lookup ambiguous, while two distinct Configs (or a live Scope whose mutated
// native accent became indistinguishable after dimming) still fall back cleanly
// to Lobe UI defaults rather than guessing.
func dimmedTokens(th *ui.Theme) *Tokens {
	var (
		configUnique    *Tokens
		configAmbiguous bool

		liveScopedUnique    *Tokens
		liveScopedAmbiguous bool

		otherUnique    *Tokens
		otherAmbiguous bool
	)
	record := func(unique **Tokens, ambiguous *bool, tk *Tokens) {
		if *ambiguous {
			return
		}
		if *unique == nil {
			*unique = tk
		} else if **unique != *tk {
			*ambiguous = true
		}
	}
	themes.Range(func(k, v any) bool {
		orig := k.(weak.Pointer[ui.Theme]).Value()
		if orig == nil || !isDimmedCopyOf(th, orig) {
			return true
		}
		e := v.(themeEntry)
		if e.origin == themeOriginScoped {
			sc := e.scope.Value()
			if sc == nil {
				return true
			}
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
		switch e.origin {
		case themeOriginConfig:
			record(&configUnique, &configAmbiguous, tk)
		case themeOriginScoped:
			if !e.nativeUnchanged {
				record(&liveScopedUnique, &liveScopedAmbiguous, tk)
			}
			record(&otherUnique, &otherAmbiguous, tk)
		default:
			record(&otherUnique, &otherAmbiguous, tk)
		}
		return true
	})
	if configAmbiguous {
		return nil
	}
	if configUnique != nil {
		if liveScopedAmbiguous || (liveScopedUnique != nil && *liveScopedUnique != *configUnique) {
			return nil
		}
		return copyTokens(configUnique)
	}
	if otherUnique == nil || otherAmbiguous {
		return nil
	}
	return copyTokens(otherUnique)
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
		windowFlipped bool
		disposed      bool
	)
	pinned := ui.NewSignal(false)
	first := true
	ui.Watch(func() *ui.Theme {
		if pinned.Get() {
			return mount
		}
		return c.Theme()
	}, func(cur, _ *ui.Theme) {
		if first {
			first = false
			mount = cur
			return
		}
		if !pinned.Peek() {
			windowFlipped = true
		}
	})
	ui.OnCleanup(func() { disposed = true })
	th := ui.NewMemo(func() *ui.Theme {
		if pinned.Get() {
			return mount
		}
		return c.Theme()
	})
	c.Post(func() {
		if disposed || mount == nil || pinned.Peek() || windowFlipped {
			return
		}
		if ui.Untrack(func() *ui.Theme { return c.Theme() }) != mount {
			pinned.Set(true)
		}
	})
	return ambientReader{
		pinned: pinned,
		mount:  mount,
		memo:   th,
	}
}

type ambientReader struct {
	pinned *ui.Signal[bool]
	mount  *ui.Theme
	memo   *ui.Memo[*ui.Theme]
}

func (r ambientReader) Get() *ui.Theme {
	if r.pinned.Get() {
		return r.mount
	}
	return r.memo.Get()
}

func (r ambientReader) Peek() *ui.Theme {
	if r.pinned.Peek() {
		return r.mount
	}
	return r.memo.Peek()
}
