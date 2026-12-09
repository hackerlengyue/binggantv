package theme

import (
	"runtime"
	"testing"
	"weak"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func invConfig(lightBg, darkBg, primary s.Color) *Config {
	l, d := *Light(), *Dark()
	l.BgLayout, d.BgLayout = lightBg, darkBg
	l.Primary, d.Primary = primary, primary
	return NewConfig(l, d)
}

func invPixelAt(tt *ui.Tester, width, x, y float32) s.Color {
	img := tt.Image()
	scale := float32(img.Bounds().Dx()) / width
	p := img.RGBAAt(int(x*scale), int(y*scale))
	return s.RGBA(p.R, p.G, p.B, float32(p.A)/255)
}

func dimmedCopy(th *ui.Theme) *ui.Theme {
	d := *th
	a := th.Resolve(th.InactiveAccent)
	d.Accent, d.AccentHover, d.AccentPressed = a, a, a
	d.Selection = withAlpha(a, th.Resolve(th.Selection).A)
	return &d
}

// TestBFS_ThemeScopeInheritanceAndLifecycle proves CE-5.2, CE-5.3, BFS-5B, and LM1:
//   - CE-5.2: Scope whose initial resolved theme is nil (both sig==nil and ambient==nil)
//     still allocates & registers a scoped native theme so enclosingScope(c) stays attached
//     across nil -> Dark -> Light -> Derived -> nil transitions.
//   - BFS-5B: Exhaustive BFS across all 32 states and 224 single-step transitions of a
//     3-level (Window -> ParentScope -> ChildScope/Inherit/Style/Readers) tree.
//   - CE-5.3: ambientThemeReader uses reactive pinning (pre-Post readers converge and
//     post-pin window flips cause zero spurious wakeups) and dimmedTokens preserves
//     root-vs-derived provenance across windows.
//   - LM1: Post-unmount and window-drop zero-leak GC proof via weak.Pointer.
func TestBFS_ThemeScopeInheritanceAndLifecycle(t *testing.T) {
	t.Run("CE5_2_InitialNilScopeStaysAttached", func(t *testing.T) {
		darkBrand := invConfig(s.RGB(20, 40, 60), s.RGB(180, 30, 60), s.RGB(210, 40, 80))
		lightBrand := invConfig(s.RGB(40, 180, 90), s.RGB(20, 80, 40), s.RGB(30, 160, 80))
		derivedBg := s.RGB(130, 70, 210)
		derived := DeriveTheme(darkBrand.Theme(true), func(th *ui.Theme, tk *Tokens) {
			tk.BgLayout = derivedBg
			th.Background = derivedBg
		})

		ambientSig := ui.NewSignal[*ui.Theme](nil)
		sourceSig := ui.NewSignal[*ui.Theme](nil)

		var (
			sc            *scope
			resolvedScope *scope
			tkReader      ui.Reader[*Tokens]
			thReader      ui.Reader[*ui.Theme]
			inhTkReader   ui.Reader[*Tokens]
		)

		tt := ui.NewTester(func() {
			c := ui.Current()
			// Construct a scope whose initial source AND initial ambient theme
			// both resolve to nil (reproducing the exact CE-5.2 counterexample).
			sc = &scope{
				source:  sourceSig.Get,
				ambient: ambientSig,
			}
			sc.memo = ui.NewMemoFunc(func() *scopeState { return sc.compute() }, nil)
			ui.Themed(func() *ui.Theme { return sc.memo.Get().native }).
				Style(s.Width(80), s.Height(40)).
				Children(func() {
					resolvedScope = enclosingScope(c)
					tkReader = TokensReader()
					thReader = ThemeReader()
					ui.Row().Style(s.Width(80), s.Height(40)).Children(func() {
						ui.Box().Style(s.Width(40), s.Height(40), Style(func(tk *Tokens) s.Attr {
							return s.Background(tk.BgLayout)
						}))
						Inherit().Style(s.Width(40), s.Height(40)).Children(func() {
							inhTkReader = TokensReader()
							ui.Box().Style(s.Width(40), s.Height(40), Style(func(tk *Tokens) s.Attr {
								return s.Background(tk.BgLayout)
							}))
						})
					})
				})
		}, 80, 40)

		if resolvedScope != sc {
			t.Fatalf("CE-5.2: enclosingScope(c) = %p, want sc %p when initial theme is nil", resolvedScope, sc)
		}
		if thReader.Get() == nil {
			t.Fatal("CE-5.2: ThemeReader().Get() returned nil on initial nil scope")
		}

		checkAll := func(step string, wantBg s.Color, wantDark bool) {
			t.Helper()
			if got := invPixelAt(tt, 80, 10, 20); got != wantBg {
				t.Fatalf("%s: Style pixel = %+v, want %+v", step, got, wantBg)
			}
			if got := invPixelAt(tt, 80, 60, 20); got != wantBg {
				t.Fatalf("%s: Inherit pixel = %+v, want %+v", step, got, wantBg)
			}
			if got := tkReader.Get(); got.BgLayout != wantBg || got.Dark != wantDark {
				t.Fatalf("%s: TokensReader = {Bg:%+v Dark:%v}, want {Bg:%+v Dark:%v}", step, got.BgLayout, got.Dark, wantBg, wantDark)
			}
			if got := inhTkReader.Get(); got.BgLayout != wantBg || got.Dark != wantDark {
				t.Fatalf("%s: Inherit TokensReader = {Bg:%+v Dark:%v}, want {Bg:%+v Dark:%v}", step, got.BgLayout, got.Dark, wantBg, wantDark)
			}
			if got := thReader.Get(); got == nil || got.Dark != wantDark {
				t.Fatalf("%s: ThemeReader = %v, want non-nil Dark=%v", step, got, wantDark)
			}
		}

		// Initial: both nil -> Lobe light defaults.
		checkAll("initial nil/nil", Light().BgLayout, false)

		// nil -> Dark -> Light -> Derived -> nil (ambient still nil -> Light) -> ambient Dark -> Derived -> nil.
		sourceSig.Set(darkBrand.Theme(true))
		tt.Frame()
		checkAll("nil -> Dark", darkBrand.Tokens(true).BgLayout, true)

		sourceSig.Set(lightBrand.Theme(false))
		tt.Frame()
		checkAll("Dark -> Light", lightBrand.Tokens(false).BgLayout, false)

		sourceSig.Set(derived)
		tt.Frame()
		checkAll("Light -> Derived", derivedBg, true)

		sourceSig.Set(nil)
		tt.Frame()
		checkAll("Derived -> nil (ambient nil)", Light().BgLayout, false)

		ambientSig.Set(darkBrand.Theme(true))
		tt.Frame()
		checkAll("nil with ambient Dark", darkBrand.Tokens(true).BgLayout, true)

		sourceSig.Set(derived)
		tt.Frame()
		checkAll("nil -> Derived again", derivedBg, true)

		sourceSig.Set(nil)
		tt.Frame()
		checkAll("Derived -> nil (ambient Dark)", darkBrand.Tokens(true).BgLayout, true)
	})

	t.Run("BFS5B_ThreeLevelScopeTree", func(t *testing.T) {
		winCfg := invConfig(s.RGB(10, 20, 30), s.RGB(11, 21, 31), s.RGB(200, 10, 10))
		pCfg := invConfig(s.RGB(40, 50, 60), s.RGB(41, 51, 61), s.RGB(10, 200, 10))
		cCfg := invConfig(s.RGB(70, 80, 90), s.RGB(71, 81, 91), s.RGB(10, 10, 200))

		pDerivedBg := s.RGB(140, 50, 160)
		pDerived := DeriveTheme(pCfg.Theme(false), func(th *ui.Theme, tk *Tokens) {
			tk.BgLayout = pDerivedBg
			th.Background = pDerivedBg
		})
		cDerivedBg := s.RGB(170, 180, 40)
		cDerived := DeriveTheme(cCfg.Theme(true), func(th *ui.Theme, tk *Tokens) {
			tk.BgLayout = cDerivedBg
			th.Background = cDerivedBg
		})

		type state struct {
			winDark bool
			parent  uint8 // 0=nil, 1=Light, 2=Dark, 3=Derived
			child   uint8 // 0=nil, 1=Light, 2=Dark, 3=Derived
		}
		themeFor := func(kind uint8, cfg *Config, derived *ui.Theme) *ui.Theme {
			switch kind {
			case 1:
				return cfg.Theme(false)
			case 2:
				return cfg.Theme(true)
			case 3:
				return derived
			default:
				return nil
			}
		}
		expectedWin := func(st state) *Tokens { return winCfg.Tokens(st.winDark) }
		expectedParent := func(st state) *Tokens {
			if th := themeFor(st.parent, pCfg, pDerived); th != nil {
				return TokensFor(th)
			}
			return expectedWin(st)
		}
		expectedChild := func(st state) *Tokens {
			if th := themeFor(st.child, cCfg, cDerived); th != nil {
				return TokensFor(th)
			}
			return expectedParent(st)
		}

		parentSig := ui.NewSignal[*ui.Theme](nil)
		childSig := ui.NewSignal[*ui.Theme](nil)
		deferredShow := ui.NewSignal(false)

		var (
			winTkR, parentTkR, childTkR, inhTkR, defTkR ui.Reader[*Tokens]
			parentThR, childThR, inhThR                 ui.Reader[*ui.Theme]
		)

		tt := ui.NewTester(func() {
			winCfg.Apply()
			ui.Row().Style(s.Width(160), s.Height(40)).Children(func() {
				winTkR = TokensReader()
				ui.Box().Style(s.Width(40), s.Height(40), Style(func(tk *Tokens) s.Attr {
					return s.Background(tk.BgLayout)
				}))
				Scope(parentSig).Style(s.Width(120), s.Height(40)).Children(func() {
					parentTkR = TokensReader()
					parentThR = ThemeReader()
					ui.Row().Style(s.Width(120), s.Height(40)).Children(func() {
						ui.Box().Style(s.Width(40), s.Height(40), Style(func(tk *Tokens) s.Attr {
							return s.Background(tk.BgLayout)
						}))
						Scope(childSig).Style(s.Width(40), s.Height(40)).Children(func() {
							childTkR = TokensReader()
							childThR = ThemeReader()
							ui.Box().Style(s.Width(40), s.Height(40), Style(func(tk *Tokens) s.Attr {
								return s.Background(tk.BgLayout)
							}))
							ui.Show(deferredShow, func() {
								defTkR = TokensReader()
							})
						})
						Inherit().Style(s.Width(40), s.Height(40)).Children(func() {
							inhTkR = TokensReader()
							inhThR = ThemeReader()
							ui.Box().Style(s.Width(40), s.Height(40), Style(func(tk *Tokens) s.Attr {
								return s.Background(tk.BgLayout)
							}))
						})
					})
				})
			})
		}, 160, 40)

		applyState := func(st state) {
			tt.SetDark(st.winDark)
			parentSig.Set(themeFor(st.parent, pCfg, pDerived))
			childSig.Set(themeFor(st.child, cCfg, cDerived))
			tt.Frame()
		}
		verifyState := func(st state, edge string) {
			t.Helper()
			wExp, pExp, cExp := expectedWin(st), expectedParent(st), expectedChild(st)
			if got := invPixelAt(tt, 160, 20, 20); got != wExp.BgLayout {
				t.Fatalf("%s %+v: win pixel = %+v, want %+v", edge, st, got, wExp.BgLayout)
			}
			if got := invPixelAt(tt, 160, 60, 20); got != pExp.BgLayout {
				t.Fatalf("%s %+v: parent pixel = %+v, want %+v", edge, st, got, pExp.BgLayout)
			}
			if got := invPixelAt(tt, 160, 100, 20); got != cExp.BgLayout {
				t.Fatalf("%s %+v: child pixel = %+v, want %+v", edge, st, got, cExp.BgLayout)
			}
			if got := invPixelAt(tt, 160, 140, 20); got != pExp.BgLayout {
				t.Fatalf("%s %+v: inherit pixel = %+v, want %+v", edge, st, got, pExp.BgLayout)
			}
			if *winTkR.Get() != *wExp || *winTkR.Peek() != *wExp {
				t.Fatalf("%s %+v: win TokensReader mismatch", edge, st)
			}
			if *parentTkR.Get() != *pExp || *parentTkR.Peek() != *pExp {
				t.Fatalf("%s %+v: parent TokensReader mismatch", edge, st)
			}
			if *childTkR.Get() != *cExp || *childTkR.Peek() != *cExp {
				t.Fatalf("%s %+v: child TokensReader mismatch", edge, st)
			}
			if *inhTkR.Get() != *pExp || *inhTkR.Peek() != *pExp {
				t.Fatalf("%s %+v: inherit TokensReader mismatch", edge, st)
			}
			if parentThR.Get() == nil || parentThR.Get().Dark != pExp.Dark {
				t.Fatalf("%s %+v: parent ThemeReader Dark mismatch", edge, st)
			}
			if childThR.Get() == nil || childThR.Get().Dark != cExp.Dark {
				t.Fatalf("%s %+v: child ThemeReader Dark mismatch", edge, st)
			}
			if inhThR.Get() == nil || inhThR.Get().Dark != pExp.Dark {
				t.Fatalf("%s %+v: inherit ThemeReader Dark mismatch", edge, st)
			}
			// Defensive copy check on child reader.
			cp := childTkR.Get()
			cp.BgLayout = s.RGB(255, 0, 255)
			if childTkR.Get().BgLayout != cExp.BgLayout {
				t.Fatalf("%s %+v: mutating TokensReader copy leaked", edge, st)
			}
		}

		// Exhaustive BFS over all 32 states and every single-step transition (224 edges).
		start := state{winDark: false, parent: 0, child: 0}
		visited := map[state]bool{start: true}
		queue := []state{start}
		edgeCount := 0

		verifyState(start, "init")
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]

			var neighbors []state
			neighbors = append(neighbors, state{winDark: !cur.winDark, parent: cur.parent, child: cur.child})
			for p := uint8(0); p < 4; p++ {
				if p != cur.parent {
					neighbors = append(neighbors, state{winDark: cur.winDark, parent: p, child: cur.child})
				}
			}
			for ch := uint8(0); ch < 4; ch++ {
				if ch != cur.child {
					neighbors = append(neighbors, state{winDark: cur.winDark, parent: cur.parent, child: ch})
				}
			}
			for _, next := range neighbors {
				applyState(cur)
				applyState(next)
				edgeCount++
				verifyState(next, "edge")
				if !visited[next] {
					visited[next] = true
					queue = append(queue, next)
				}
			}
		}

		// Mount deferred branch while in a non-trivial state and confirm live tracking.
		target := state{winDark: true, parent: 3, child: 3}
		applyState(target)
		deferredShow.Set(true)
		tt.Frame()
		if defTkR == nil || *defTkR.Get() != *expectedChild(target) {
			t.Fatalf("deferred child TokensReader = %+v, want %+v", defTkR, expectedChild(target))
		}
		applyState(state{winDark: false, parent: 1, child: 0})
		if *defTkR.Get() != *pCfg.Tokens(false) {
			t.Fatalf("deferred child did not track transition back to parent Light: got %+v", defTkR.Get().BgLayout)
		}

		if len(visited) != 32 || edgeCount != 224 {
			t.Fatalf("BFS coverage = %d states / %d edges, want 32 / 224", len(visited), edgeCount)
		}
		t.Logf("BFS-5B verified %d unique states and %d single-step transitions", len(visited), edgeCount)
	})

	t.Run("CE5_3_AmbientThemeReaderReactivePinningAndZeroWakeups", func(t *testing.T) {
		winCfg := invConfig(s.RGB(15, 25, 35), s.RGB(215, 225, 235), s.RGB(20, 80, 180))
		fixedCfg := invConfig(s.RGB(95, 105, 115), s.RGB(195, 205, 215), s.RGB(180, 80, 20))

		bump := ui.NewSignal(0)
		var (
			thReader ui.Reader[*ui.Theme]
			tkReader ui.Reader[*Tokens]
			lastTh   *ui.Theme
			lastBg   s.Color
			evals    int
		)
		tt := ui.NewTester(func() {
			winCfg.Apply()
			ui.Themed(fixedCfg.Theme(false)).Style(s.Width(40), s.Height(40)).Children(func() {
				thReader = ThemeReader()
				tkReader = TokensReader()
				ui.Effect(func() {
					_ = bump.Get()
					evals++
					lastTh = thReader.Get()
					lastBg = tkReader.Get().BgLayout
				})
			})
			// Force the Effect to re-evaluate AFTER Children() returned (so c.parent == 0)
			// and BEFORE c.Post runs, reproducing the stale pre-Post evaluation bug.
			bump.Set(1)
		}, 40, 40)
		tt.Frame()

		if lastTh != fixedCfg.Theme(false) {
			t.Fatalf("CE-5.3: pre-Post Effect stayed stale at %p, want pinned fixed %p", lastTh, fixedCfg.Theme(false))
		}
		if lastBg != fixedCfg.Tokens(false).BgLayout {
			t.Fatalf("CE-5.3: pre-Post TokensReader stayed stale at %+v, want fixed %+v", lastBg, fixedCfg.Tokens(false).BgLayout)
		}

		// After pinning, window light<->dark flips must NOT wake pinned readers/effects.
		evalsAfterPin := evals
		for i := range 6 {
			tt.SetDark(i%2 == 0)
			if lastTh != fixedCfg.Theme(false) || thReader.Get() != fixedCfg.Theme(false) {
				t.Fatalf("flip %d: pinned ThemeReader drifted to %p", i, thReader.Get())
			}
			if tkReader.Get().BgLayout != fixedCfg.Tokens(false).BgLayout {
				t.Fatalf("flip %d: pinned TokensReader drifted to %+v", i, tkReader.Get().BgLayout)
			}
		}
		if evals != evalsAfterPin {
			t.Fatalf("CE-5.3: window flips woke pinned Effect %d times (evals %d -> %d), want 0", evals-evalsAfterPin, evalsAfterPin, evals)
		}
	})

	t.Run("CE5_3_CrossWindowDimmedTokensIsolation", func(t *testing.T) {
		cfgL, cfgD := *Light(), *Dark()
		cfgL.BgLayout, cfgD.BgLayout = s.RGB(23, 33, 43), s.RGB(43, 33, 23)
		cfgL.Primary, cfgD.Primary = s.RGB(185, 45, 55), s.RGB(55, 145, 225)
		cfg := NewConfig(cfgL, cfgD)

		// Window A derives a token-only variant (identical *ui.Theme fields, custom Lobe tokens)
		// and mounts it inside a live Scope + nested Inherit.
		customElevated := s.RGB(99, 88, 77)
		tokenOnlyDerived := DeriveTheme(cfg.Theme(true), func(_ *ui.Theme, tk *Tokens) {
			tk.BgElevated = customElevated
		})
		// Also create an unmounted Accent-mutated DeriveTheme (e.g. cached pair).
		unmountedDerived := DeriveTheme(cfg.Theme(true), func(th *ui.Theme, tk *Tokens) {
			tk.Primary = s.RGB(12, 234, 123)
			th.Accent = s.RGB(12, 234, 123)
		})

		var winAReaderElevated, winAInheritElevated s.Color
		ttA := ui.NewTester(func() {
			cfg.Apply()
			Scope(tokenOnlyDerived).Style(s.Width(40), s.Height(40)).Children(func() {
				r := TokensReader()
				ui.Box().Style(s.Width(20), s.Height(20)).Draw(func(_ *ui.Painter, _ ui.Rect) {
					winAReaderElevated = r.Get().BgElevated
				})
				Inherit().Style(s.Width(20), s.Height(20)).Children(func() {
					ir := TokensReader()
					ui.Box().Style(s.Width(20), s.Height(20)).Draw(func(_ *ui.Painter, _ ui.Rect) {
						winAInheritElevated = ir.Get().BgElevated
					})
				})
			})
		}, 40, 40)
		ttA.SetDark(true)
		ttA.SetWindowActive(false)

		// Window B uses cfg directly (dark, inactive) and reads TokensFor(p.Theme()).
		var winBInactiveTokens *Tokens
		ttB := ui.NewTester(func() {
			cfg.Apply()
			ui.Box().Style(s.Width(40), s.Height(40)).Draw(func(p *ui.Painter, _ ui.Rect) {
				winBInactiveTokens = TokensFor(p.Theme())
			})
		}, 40, 40)
		ttB.SetDark(true)
		ttB.SetWindowActive(false)

		if winBInactiveTokens == nil || *winBInactiveTokens != *cfg.Tokens(true) {
			t.Fatalf("CE-5.3: Window B inactive TokensFor(p.Theme()) = Primary %+v BgLayout %+v, want cfg dark Primary %+v BgLayout %+v",
				winBInactiveTokens.Primary, winBInactiveTokens.BgLayout, cfg.Tokens(true).Primary, cfg.Tokens(true).BgLayout)
		}
		if got := TokensFor(dimmedCopy(cfg.Theme(true))); *got != *cfg.Tokens(true) {
			t.Fatalf("CE-5.3: standalone TokensFor(dimmed(cfg.darkTheme)) = Primary %+v, want cfg dark %+v", got.Primary, cfg.Tokens(true).Primary)
		}
		if winAReaderElevated != customElevated || winAInheritElevated != customElevated {
			t.Fatalf("Window A inactive scoped readers = (%+v, %+v), want custom %+v", winAReaderElevated, winAInheritElevated, customElevated)
		}

		// Keep all derived references alive until after assertions.
		runtime.KeepAlive(tokenOnlyDerived)
		runtime.KeepAlive(unmountedDerived)
		runtime.KeepAlive(ttA)
		runtime.KeepAlive(ttB)
	})

	t.Run("LM1_PostUnmountZeroLeakGCProof", func(t *testing.T) {
		gc := func() {
			runtime.GC()
			runtime.GC()
		}

		// 1. Dynamic 3-level scope subtree unmounted from a live window must leak zero scopes/themes.
		shown := ui.NewSignal(true)
		var (
			pScopeWeak  weak.Pointer[scope]
			cScopeWeak  weak.Pointer[scope]
			pThemeWeak  weak.Pointer[ui.Theme]
			cThemeWeak  weak.Pointer[ui.Theme]
			nilThemeWk  weak.Pointer[ui.Theme]
		)
		tt := ui.NewTester(func() {
			Apply()
			ui.Show(shown, func() {
				parentCfg := invConfig(s.RGB(101, 102, 103), s.RGB(103, 102, 101), s.RGB(200, 50, 50))
				Scope(parentCfg.Theme(false)).Children(func() {
					c := ui.Current()
					pScopeWeak = weak.Make(enclosingScope(c))
					pThemeWeak = weak.Make(c.Theme())
					nilSig := ui.NewSignal[*ui.Theme](nil)
					Scope(nilSig).Children(func() {
						c2 := ui.Current()
						cScopeWeak = weak.Make(enclosingScope(c2))
						nilThemeWk = weak.Make(c2.Theme())
						Inherit().Children(func() {
							cThemeWeak = weak.Make(ui.Current().Theme())
							ui.Box().Style(s.Width(10), s.Height(10), Style(func(tk *Tokens) s.Attr {
								return s.Background(tk.BgLayout)
							}))
						})
					})
				})
			})
		}, 40, 40)

		if pScopeWeak.Value() == nil || cScopeWeak.Value() == nil {
			t.Fatal("scopes collected while still mounted")
		}
		shown.Set(false)
		tt.Frame()
		gc()
		if pScopeWeak.Value() != nil || cScopeWeak.Value() != nil {
			t.Fatalf("unmounted scope leaked: parent=%v child=%v", pScopeWeak.Value() != nil, cScopeWeak.Value() != nil)
		}
		if pThemeWeak.Value() != nil || cThemeWeak.Value() != nil || nilThemeWk.Value() != nil {
			t.Fatalf("unmounted scoped *ui.Theme leaked: parent=%v child=%v nilScope=%v",
				pThemeWeak.Value() != nil, cThemeWeak.Value() != nil, nilThemeWk.Value() != nil)
		}

		// 2. Dropped window with bare ui.Themed ambientThemeReader and DeriveTheme lets context & themes go.
		var (
			ctxWeak     weak.Pointer[ui.Context]
			derivedWeak weak.Pointer[ui.Theme]
		)
		func() {
			cfg := invConfig(s.RGB(111, 112, 113), s.RGB(113, 112, 111), s.RGB(50, 200, 50))
			d := DeriveTheme(cfg.Theme(false), func(_ *ui.Theme, tk *Tokens) {
				tk.BgElevated = s.RGB(77, 66, 55)
			})
			derivedWeak = weak.Make(d)
			w := ui.NewTester(func() {
				cfg.Apply()
				ctxWeak = weak.Make(ui.Current())
				ui.Themed(d).Children(func() {
					ui.Box().Style(s.Width(20), s.Height(20), Style(func(tk *Tokens) s.Attr {
						return s.Background(tk.BgElevated)
					}))
				})
			}, 40, 40)
			w.Frame()
		}()
		gc()
		if ctxWeak.Value() != nil {
			t.Fatal("LM1: *ui.Context leaked after window drop")
		}
		if derivedWeak.Value() != nil {
			t.Fatal("LM1: derived *ui.Theme leaked after window drop")
		}
	})
}
