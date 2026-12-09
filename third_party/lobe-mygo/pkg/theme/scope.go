package theme

import (
	"runtime"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/egoist/mygo/ui"
)

// Scope begins a themed subtree, as ui.Themed does, that also names the Lobe
// tokens of its theme: the components inside draw with the tokens of the
// theme the subtree shows, and follow it as it changes, while the window and
// what is outside keep their own. It takes a *ui.Theme, a function returning
// one, or a signal, memo or Async of one, as ui.Themed does; a nil theme takes
// the theme around it, and a function returning nil does so while it does.
//
// Unlike ui.Themed alone, a Scope knows its own theme even when it starts on
// the window's, and keeps following its source as the source, not the window,
// changes. The tokens come from the theme's origin: a Config's theme, a
// DeriveTheme result, or another Scope's theme resolve the tokens registered
// with it, and any other theme takes Lobe UI's light or dark tokens. Derive
// themes whose tokens must differ from Lobe UI's with DeriveTheme, or make
// them with Scope(DeriveTheme(...)).
//
//	ui.Current().SetThemes(cfg.Theme(false), cfg.Theme(true))
//	sidebar := theme.Scope(func() *ui.Theme {
//		if collapsed.Get() {
//			return theme.DeriveTheme(cfg.Theme(dark.Get()), func(th *ui.Theme, tk *theme.Tokens) {
//				tk.BgLayout = tk.BgContainerSecondary
//				th.Background = tk.BgLayout
//			})
//		}
//		return cfg.Theme(dark.Get())
//	})
//	sidebar.Style(s.Width(240)).Children(func() {
//		// Components here draw with the scope's tokens.
//	})
func Scope[V ui.ThemeValue](t V) ui.Element {
	c := ui.Current()
	sc := newScope(c, themeSource(t))
	// The one memo drives both: MyGo draws the subtree in the theme it holds
	// (a theme of the scope's own, so descendants see it in Context.Theme and
	// Painter.Theme even when its fields equal the window's), and styles and
	// readers take its tokens.
	return ui.Themed(func() *ui.Theme { return sc.memo.Get().native })
}

// Inherit begins a scope that takes the theme around it: the enclosing
// Scope's, or else the window's, following it as it changes. It is a scope so
// that styles and readers inside resolve that theme's Lobe tokens.
func Inherit() ui.Element { return Scope((*ui.Theme)(nil)) }

// ScopeReader is Scope following r, a signal, memo or Async of a theme, for
// code keeping the theme's reader rather than the value. A nil reader takes
// the theme around it, as Inherit.
func ScopeReader(r ui.Reader[*ui.Theme]) ui.Element {
	if r == nil {
		return Inherit()
	}
	return Scope(r.Get)
}

// themeSource turns a Scope's theme value into a function of it.
func themeSource[V ui.ThemeValue](t V) func() *ui.Theme {
	switch x := any(t).(type) {
	case *ui.Theme:
		if x == nil {
			return nil
		}
		return func() *ui.Theme { return x }
	case func() *ui.Theme:
		return x
	case *ui.Signal[*ui.Theme]:
		if x == nil {
			return nil
		}
		return x.Get
	case *ui.Memo[*ui.Theme]:
		if x == nil {
			return nil
		}
		return x.Get
	case *ui.Async[*ui.Theme]:
		if x == nil {
			return nil
		}
		return x.Get
	}
	panic("theme.Scope: unsupported theme value")
}

// scope is one theme.Scope's reactive theme: the theme its source gives, the
// scope's own copy of it that the subtree draws in, and the tokens of it.
type scope struct {
	// source returns the theme the scope follows, nil while it inherits.
	source func() *ui.Theme
	// parent is the innermost Scope around it, nil for none.
	parent *scope
	// ambient reads the enclosing bare ui.Themed or window theme when there is
	// no parent Scope.
	ambient ui.Reader[*ui.Theme]
	// memo computes the scope's current state, which lasts as long as the
	// element or component making the Scope.
	memo *ui.Memo[*scopeState]
	// latest is the last state computed, updated atomically so dimmedTokens
	// scanning the global weak registry from any goroutine is race-free.
	latest atomic.Pointer[scopeState]
}

// scopeState is one version of a Scope's theme: its source theme (nil while
// inheriting), the theme it inherited from, the scope's own copy of it that
// the subtree draws in, and the tokens of it.
type scopeState struct {
	source        *ui.Theme
	inheritedFrom *ui.Theme
	native        *ui.Theme
	shown         *ui.Theme
	tokens        *Tokens
}

func newScope(c *ui.Context, source func() *ui.Theme) *scope {
	sc := &scope{source: source}
	sc.parent = enclosingScope(c)
	if sc.parent == nil {
		// Read the enclosing theme outside any Scope (best-effort pinned for a
		// distinct bare static ui.Themed when the window theme does not flip
		// before the first frame; otherwise follows window appearance flips).
		sc.ambient = ambientThemeReader(c)
	}
	sc.memo = ui.NewMemoFunc(func() *scopeState { return sc.compute() }, nil)
	return sc
}

// compute makes the scope's state of what its source gives now: a copy of the
// theme drawn in the subtree, or the theme it inherits.
func (sc *scope) compute() *scopeState {
	if sc.source != nil {
		if base := sc.source(); base != nil {
			tokens := TokensFor(base)
			if prev := sc.latest.Load(); prev != nil && prev.source == base && *prev.tokens == *tokens {
				// The same theme and tokens: keep the version, so the theme
				// the subtree draws in stays the same pointer too.
				return prev
			}
			return sc.publish(base, nil, tokens)
		}
	}
	return sc.inherit()
}

// inherit makes the state of the theme around the scope.
func (sc *scope) inherit() *scopeState {
	var shown *ui.Theme
	var tokens *Tokens
	if sc.parent != nil {
		st := sc.parent.memo.Get()
		shown, tokens = st.shown, copyTokens(st.tokens)
	} else {
		shown = sc.ambient.Get()
		tokens = TokensFor(shown)
	}
	if prev := sc.latest.Load(); prev != nil && prev.source == nil && prev.inheritedFrom == shown && *prev.tokens == *tokens {
		return prev
	}
	return sc.publish(nil, shown, tokens)
}

// publish makes and registers the state of source (or inheritedFrom when
// inheriting): a theme of the scope's own, a copy of the resolved theme, so
// that descendants calling Context.Theme always resolve this scope — even when
// a dynamic Scope starts returning nil and later switches to a theme of its
// own, or when its theme matches the window's — and so that every change gives
// a fresh pointer for MyGo to draw the subtree anew. A state before keeps its
// registration while MyGo may still hand its pointer out, as while a themed
// element draws it; dimmedTokens skips a version a newer one replaced, and the
// theme's cleanup forgets it once it is collected.
func (sc *scope) publish(source, inheritedFrom *ui.Theme, tokens *Tokens) *scopeState {
	if tokens == nil {
		tokens = defaults.Tokens(false)
	}
	st := &scopeState{source: source, inheritedFrom: inheritedFrom, tokens: tokens}
	base := source
	if base == nil {
		base = inheritedFrom
	}
	nativeUnchanged := false
	if base != nil {
		if e, ok := lookupTheme(base); ok {
			nativeUnchanged = e.nativeUnchanged
		}
	} else {
		// Even when both the scope's source and enclosing theme resolve to nil,
		// allocate a distinct scoped *ui.Theme identity and register it so
		// enclosingScope(c) always binds descendants to sc and later dynamic
		// transitions (nil -> Dark -> Light -> Derived -> nil) stay reactive.
		if tokens.Dark {
			base = ui.DarkTheme()
		} else {
			base = ui.LightTheme()
		}
	}
	native := *base
	st.native = &native
	st.shown = st.native
	registerScoped(st.native, sc, st, nativeUnchanged)
	sc.latest.Store(st)
	return st
}

// tokens returns a copy of the scope's current tokens.
func (sc *scope) tokens() *Tokens {
	return copyTokens(sc.memo.Get().tokens)
}

// enclosingScope returns the innermost Scope the elements around c are in,
// nil for none: the registry says whether c.Theme is a scope's own theme.
func enclosingScope(c *ui.Context) *scope {
	th := ui.Untrack(func() *ui.Theme { return c.Theme() })
	if th == nil {
		return nil
	}
	e, ok := lookupTheme(th)
	if !ok {
		return nil
	}
	return e.scope.Value()
}

// TokensReader returns a reader of the Lobe tokens of the theme around the
// elements being made: the enclosing Scope's, the window's, or (best-effort) a
// distinct bare static ui.Themed's when the window's theme does not flip before
// the first frame. Call it while a view is made, as Of; the reader follows the
// theme as it changes, and each Get or Peek returns a fresh copy. Use
// theme.Scope (not bare ui.Themed) for any themed subtree that must stay pinned
// across arbitrary SetTheme timing, start on the window's theme, or change
// dynamically.
func TokensReader() ui.Reader[*Tokens] {
	c := ui.Current()
	if sc := enclosingScope(c); sc != nil {
		return tokensOfScope{sc}
	}
	return tokensOfThemeReader{ambientThemeReader(c)}
}

// ThemeReader returns a reader of the theme around the elements being made:
// the theme an enclosing Scope shows, the window's, or (best-effort) a distinct
// bare static ui.Themed's when the window's theme does not flip before the
// first frame. Call it while a view is made, as Of; the reader follows the
// theme as it changes. Use theme.Scope (not bare ui.Themed) for any themed
// subtree that must stay pinned across arbitrary SetTheme timing, start on the
// window's theme, or change dynamically.
func ThemeReader() ui.Reader[*ui.Theme] {
	c := ui.Current()
	if sc := enclosingScope(c); sc != nil {
		return themeOfScope{sc}
	}
	return ambientThemeReader(c)
}

type tokensOfScope struct{ sc *scope }

func (r tokensOfScope) Get() *Tokens { return r.sc.tokens() }

func (r tokensOfScope) Peek() *Tokens { return copyTokens(r.sc.memo.Peek().tokens) }

type tokensOfThemeReader struct{ r ui.Reader[*ui.Theme] }

func (r tokensOfThemeReader) Get() *Tokens { return TokensFor(r.r.Get()) }

func (r tokensOfThemeReader) Peek() *Tokens { return TokensFor(r.r.Peek()) }

type themeOfScope struct{ sc *scope }

func (r themeOfScope) Get() *ui.Theme { return r.sc.memo.Get().shown }

func (r themeOfScope) Peek() *ui.Theme { return r.sc.memo.Peek().shown }

// DeriveTheme returns a copy of base with mutate applied to the copy and to a
// copy of its Lobe tokens, registered so that TokensFor, Scope and the themes
// drawn in the copy resolve those tokens: a window's theme with its accent
// turned transparent, a sidebar's with other fills, while the brand's tokens
// stay the app's. base's tokens come from its origin, as TokensFor tells;
// base's fields mutate changes without giving tokens of its own.
//
// Make the derived theme once, as a Config once, rather than for each frame:
// its registration lasts while the theme is used.
func DeriveTheme(base *ui.Theme, mutate func(*ui.Theme, *Tokens)) *ui.Theme {
	if base == nil {
		base = ui.LightTheme()
	}
	tokens := TokensFor(base)
	orig := *base
	th := orig
	if mutate != nil {
		mutate(&th, tokens)
	}
	nativeUnchanged := sameNativeTheme(&th, &orig)
	if nativeUnchanged {
		if e, ok := lookupTheme(base); ok && e.origin != themeOriginConfig && !e.nativeUnchanged {
			nativeUnchanged = false
		}
	}
	registerDerivedTokens(&th, tokens, nativeUnchanged)
	return &th
}

type themeOrigin uint8

const (
	themeOriginConfig themeOrigin = iota
	themeOriginDerived
	themeOriginScoped
)

// themeEntry is a registered theme's Lobe tokens: the copy of the tokens the
// theme version was made for, its provenance (Config vs DeriveTheme vs Scope),
// and for a theme.Scope's theme, the scope that resolves its live tokens. The
// scope is weak: an entry keeps neither the theme nor its Scope alive, and the
// theme's cleanup forgets it.
type themeEntry struct {
	scope           weak.Pointer[scope]
	tokens          *Tokens
	origin          themeOrigin
	nativeUnchanged bool
}

// themes maps every registered theme, weakly, to its tokens. A theme that only
// this map refers to is collected, and forgetTheme drops the entry.
var themes sync.Map // weak.Pointer[ui.Theme] -> themeEntry

// registerTokens registers th, a theme a Config made, with a copy of its
// tokens, which the entry keeps until th is collected.
func registerTokens(th *ui.Theme, tokens *Tokens) {
	w := weak.Make(th)
	themes.Store(w, themeEntry{tokens: tokens, origin: themeOriginConfig})
	runtime.AddCleanup(th, forgetTheme, w)
}

// registerDerivedTokens registers th, a DeriveTheme result, with its tokens and
// whether its native *ui.Theme fields stayed identical to its Config base.
func registerDerivedTokens(th *ui.Theme, tokens *Tokens, nativeUnchanged bool) {
	w := weak.Make(th)
	themes.Store(w, themeEntry{
		tokens:          tokens,
		origin:          themeOriginDerived,
		nativeUnchanged: nativeUnchanged,
	})
	runtime.AddCleanup(th, forgetTheme, w)
}

// registerScoped registers th, a Scope's own theme version, with the tokens it
// was made for and the scope that resolves its live tokens.
func registerScoped(th *ui.Theme, sc *scope, st *scopeState, nativeUnchanged bool) {
	w := weak.Make(th)
	themes.Store(w, themeEntry{
		scope:           weak.Make(sc),
		tokens:          st.tokens,
		origin:          themeOriginScoped,
		nativeUnchanged: nativeUnchanged,
	})
	runtime.AddCleanup(th, forgetTheme, w)
}

// forgetTheme drops the entry of the theme w points to, once it is collected.
func forgetTheme(w weak.Pointer[ui.Theme]) {
	themes.Delete(w)
}

// lookupTheme returns the entry registered for th.
func lookupTheme(th *ui.Theme) (themeEntry, bool) {
	v, ok := themes.Load(weak.Make(th))
	if !ok {
		return themeEntry{}, false
	}
	return v.(themeEntry), true
}

// tokensOfEntry returns the tokens of the entry's theme version, nil when the
// entry has none.
func tokensOfEntry(e themeEntry) *Tokens {
	return e.tokens
}

func copyTokens(t *Tokens) *Tokens {
	c := *t
	return &c
}
