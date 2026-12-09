package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func parseRootNonTestGoFiles(t *testing.T) (*token.FileSet, []*ast.File) {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read workspace dir: %v", err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Clean(name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		t.Fatal("expected at least one root non-test .go file")
	}
	return fset, files
}

type importBinding struct {
	aliases map[string]bool
	dot     bool
}

// importBindingFor returns the exact import aliases and dot-import status for
// targetPath in f. Unlike a name-based fallback, it returns empty when f does
// not import targetPath, avoiding false positives on local variables named
// "theme" or "ui".
func importBindingFor(f *ast.File, targetPath, defaultName string) importBinding {
	var b importBinding
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || p != targetPath {
			continue
		}
		if imp.Name == nil {
			if b.aliases == nil {
				b.aliases = map[string]bool{}
			}
			b.aliases[defaultName] = true
			continue
		}
		switch imp.Name.Name {
		case "_":
		case ".":
			b.dot = true
		default:
			if b.aliases == nil {
				b.aliases = map[string]bool{}
			}
			b.aliases[imp.Name.Name] = true
		}
	}
	return b
}

// unwrapGeneric strips generic instantiation wrappers (f[T], f[K, V]) around
// a function expression.
func unwrapGeneric(e ast.Expr) ast.Expr {
	for {
		switch x := e.(type) {
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.ParenExpr:
			e = x.X
		default:
			return e
		}
	}
}

// checkForbiddenRootThemeCalls enforces root-app theme invariants across calls,
// generic instantiations, function values, and dot imports:
//  1. No lobeTokens declarations or references (mount-time snapshot hazard D-12 / A3).
//  2. No theme.Of or theme.TokensOf calls or function values.
//  3. No raw ui.Themed calls or function values (must use theme.Scope / Inherit / ScopeReader).
func checkForbiddenRootThemeCalls(fset *token.FileSet, files []*ast.File) []string {
	var violations []string
	for _, f := range files {
		themeImp := importBindingFor(f, "github.com/lobehub/lobe-mygo/pkg/theme", "theme")
		uiImp := importBindingFor(f, "github.com/egoist/mygo/ui", "ui")
		var walk func(n ast.Node, shadowed map[string]bool)
		walk = func(n ast.Node, shadowed map[string]bool) {
			if n == nil {
				return
			}
			switch node := n.(type) {
			case *ast.FuncDecl:
				if node.Recv == nil && node.Name.Name == "lobeTokens" {
					pos := fset.Position(node.Pos())
					violations = append(violations, fmt.Sprintf("%s:%d: forbidden declaration func lobeTokens()", pos.Filename, pos.Line))
				}
				next := cloneShadow(shadowed)
				addFieldListNames(next, node.Recv)
				if node.Type != nil {
					addFieldListNames(next, node.Type.Params)
					addFieldListNames(next, node.Type.Results)
				}
				walk(node.Body, next)
				return
			case *ast.FuncLit:
				next := cloneShadow(shadowed)
				if node.Type != nil {
					addFieldListNames(next, node.Type.Params)
					addFieldListNames(next, node.Type.Results)
				}
				walk(node.Body, next)
				return
			case *ast.BlockStmt:
				next := cloneShadow(shadowed)
				for _, stmt := range node.List {
					// In Go, RHS of short var decl / var decl is evaluated BEFORE
					// the LHS identifier enters scope (e.g. `theme := theme.Of()`).
					walk(stmt, next)
					collectLocalShadows(stmt, next)
				}
				return
			case *ast.SelectorExpr:
				if pkg, ok := node.X.(*ast.Ident); ok && !shadowed[pkg.Name] {
					if themeImp.aliases[pkg.Name] && (node.Sel.Name == "Of" || node.Sel.Name == "TokensOf") {
						pos := fset.Position(node.Pos())
						violations = append(violations, fmt.Sprintf("%s:%d: forbidden reference %s.%s", pos.Filename, pos.Line, pkg.Name, node.Sel.Name))
						return
					}
					if uiImp.aliases[pkg.Name] && node.Sel.Name == "Themed" {
						pos := fset.Position(node.Pos())
						violations = append(violations, fmt.Sprintf("%s:%d: forbidden raw %s.Themed; use theme.Scope / theme.Inherit / theme.ScopeReader", pos.Filename, pos.Line, pkg.Name))
						return
					}
				}
				// Walk X only (Sel is a field/method name, not a standalone identifier).
				walk(node.X, shadowed)
				return
			case *ast.KeyValueExpr:
				// Do not treat struct field keys as value references.
				walk(node.Value, shadowed)
				return
			case *ast.Ident:
				if shadowed[node.Name] {
					return
				}
				if node.Name == "lobeTokens" {
					pos := fset.Position(node.Pos())
					violations = append(violations, fmt.Sprintf("%s:%d: forbidden reference lobeTokens", pos.Filename, pos.Line))
					return
				}
				if themeImp.dot && (node.Name == "Of" || node.Name == "TokensOf") {
					pos := fset.Position(node.Pos())
					violations = append(violations, fmt.Sprintf("%s:%d: forbidden dot-imported theme.%s", pos.Filename, pos.Line, node.Name))
					return
				}
				if uiImp.dot && node.Name == "Themed" {
					pos := fset.Position(node.Pos())
					violations = append(violations, fmt.Sprintf("%s:%d: forbidden dot-imported ui.Themed", pos.Filename, pos.Line))
					return
				}
				return
			}
			ast.Inspect(n, func(child ast.Node) bool {
				if child == nil || child == n {
					return true
				}
				walk(child, shadowed)
				return false
			})
		}
		walk(f, map[string]bool{})
	}
	return violations
}

func cloneShadow(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func addFieldListNames(dst map[string]bool, fl *ast.FieldList) {
	if fl == nil {
		return
	}
	for _, field := range fl.List {
		for _, name := range field.Names {
			if name != nil && name.Name != "_" {
				dst[name.Name] = true
			}
		}
	}
}

func collectLocalShadows(stmt ast.Stmt, dst map[string]bool) {
	switch s := stmt.(type) {
	case *ast.AssignStmt:
		if s.Tok == token.DEFINE {
			for _, lhs := range s.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
					dst[id.Name] = true
				}
			}
		}
	case *ast.DeclStmt:
		if gd, ok := s.Decl.(*ast.GenDecl); ok && (gd.Tok == token.VAR || gd.Tok == token.CONST) {
			for _, spec := range gd.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					for _, name := range vs.Names {
						if name != nil && name.Name != "_" {
							dst[name.Name] = true
						}
					}
				}
			}
		}
	}
}

// checkApplyAPTVThemeOutsideWatch forbids calling applyAPTVTheme inside
// watchWindowUI, ui.Watch, or ui.Effect callbacks (including generic
// ui.Watch[T], dot imports, package-level & local aliases of applyAPTVTheme,
// saved callback variables, local helper functions, and saved
// watchWindowUI/ui.Watch/ui.Effect function/method values).
func checkApplyAPTVThemeOutsideWatch(fset *token.FileSet, files []*ast.File) []string {
	var violations []string
	// Collect top-level functions/methods and package-level var aliases/closures
	// that reference or call applyAPTVTheme (transitively via fixed-point) so
	// passing or calling an alias inside watchWindowUI / ui.Watch / ui.Effect is caught.
	funcsCallingApply := map[string]bool{"applyAPTVTheme": true}
	exprCallsApply := func(n ast.Node) bool {
		found := false
		ast.Inspect(n, func(child ast.Node) bool {
			if found {
				return false
			}
			call, ok := child.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fn := unwrapGeneric(call.Fun).(type) {
			case *ast.Ident:
				if funcsCallingApply[fn.Name] {
					found = true
					return false
				}
			case *ast.SelectorExpr:
				if funcsCallingApply[fn.Sel.Name] {
					found = true
					return false
				}
			}
			return true
		})
		return found
	}
	exprRefsApply := func(e ast.Expr) bool {
		if exprCallsApply(e) {
			return true
		}
		switch rhs := unwrapGeneric(e).(type) {
		case *ast.Ident:
			return funcsCallingApply[rhs.Name]
		case *ast.SelectorExpr:
			return funcsCallingApply[rhs.Sel.Name]
		}
		return false
	}
	for changed := true; changed; {
		changed = false
		for _, f := range files {
			for _, decl := range f.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					if d.Body != nil && d.Name.Name != "applyAPTVTheme" && !funcsCallingApply[d.Name.Name] && exprCallsApply(d.Body) {
						funcsCallingApply[d.Name.Name] = true
						changed = true
					}
				case *ast.GenDecl:
					if d.Tok != token.VAR {
						continue
					}
					for _, spec := range d.Specs {
						vs, ok := spec.(*ast.ValueSpec)
						if !ok || len(vs.Names) != len(vs.Values) {
							continue
						}
						for i, name := range vs.Names {
							if name.Name != "_" && !funcsCallingApply[name.Name] && exprRefsApply(vs.Values[i]) {
								funcsCallingApply[name.Name] = true
								changed = true
							}
						}
					}
				}
			}
		}
	}

	for _, f := range files {
		uiImp := importBindingFor(f, "github.com/egoist/mygo/ui", "ui")
		isWatchExpr := func(e ast.Expr, watchVars map[string]string) (string, bool) {
			switch fn := unwrapGeneric(e).(type) {
			case *ast.SelectorExpr:
				if fn.Sel.Name == "watchWindowUI" {
					return "watchWindowUI", true
				}
				if pkg, ok := fn.X.(*ast.Ident); ok && uiImp.aliases[pkg.Name] && (fn.Sel.Name == "Watch" || fn.Sel.Name == "Effect") {
					return pkg.Name + "." + fn.Sel.Name, true
				}
			case *ast.Ident:
				if fn.Name == "watchWindowUI" {
					return "watchWindowUI", true
				}
				if uiImp.dot && (fn.Name == "Watch" || fn.Name == "Effect") {
					return "ui." + fn.Name, true
				}
				if owner, ok := watchVars[fn.Name]; ok {
					return owner, true
				}
			}
			return "", false
		}

		// Collect package-level watch/effect aliases (e.g. `var watchAlias = ui.Watch`).
		pkgWatchVars := map[string]string{}
		for changed := true; changed; {
			changed = false
			for _, decl := range f.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.VAR {
					continue
				}
				for _, spec := range gd.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok || len(vs.Names) != len(vs.Values) {
						continue
					}
					for i, name := range vs.Names {
						if name.Name == "_" {
							continue
						}
						if _, exists := pkgWatchVars[name.Name]; exists {
							continue
						}
						if owner, isW := isWatchExpr(vs.Values[i], pkgWatchVars); isW {
							pkgWatchVars[name.Name] = owner
							changed = true
						}
					}
				}
			}
		}

		var walk func(n ast.Node, watchOwner string, cbCallingApply map[string]bool, watchVars map[string]string)
		walk = func(n ast.Node, watchOwner string, cbCallingApply map[string]bool, watchVars map[string]string) {
			if n == nil {
				return
			}
			switch node := n.(type) {
			case *ast.BlockStmt:
				nextCB := cloneShadow(cbCallingApply)
				nextWatch := make(map[string]string, len(watchVars))
				for k, v := range watchVars {
					nextWatch[k] = v
				}
				for _, stmt := range node.List {
					if as, ok := stmt.(*ast.AssignStmt); ok && len(as.Lhs) == len(as.Rhs) {
						for i, lhs := range as.Lhs {
							id, ok := lhs.(*ast.Ident)
							if !ok || id.Name == "_" {
								continue
							}
							rhs := as.Rhs[i]
							if owner, isW := isWatchExpr(rhs, nextWatch); isW {
								nextWatch[id.Name] = owner
							}
							if exprCallsApply(rhs) {
								nextCB[id.Name] = true
							} else if rhsID, ok := unwrapGeneric(rhs).(*ast.Ident); ok && (rhsID.Name == "applyAPTVTheme" || nextCB[rhsID.Name] || funcsCallingApply[rhsID.Name]) {
								nextCB[id.Name] = true
							} else if rhsSel, ok := unwrapGeneric(rhs).(*ast.SelectorExpr); ok && (rhsSel.Sel.Name == "applyAPTVTheme" || funcsCallingApply[rhsSel.Sel.Name]) {
								nextCB[id.Name] = true
							}
						}
					}
					if ds, ok := stmt.(*ast.DeclStmt); ok {
						if gd, ok := ds.Decl.(*ast.GenDecl); ok && gd.Tok == token.VAR {
							for _, spec := range gd.Specs {
								vs, ok := spec.(*ast.ValueSpec)
								if !ok || len(vs.Names) != len(vs.Values) {
									continue
								}
								for i, name := range vs.Names {
									rhs := vs.Values[i]
									if owner, isW := isWatchExpr(rhs, nextWatch); isW {
										nextWatch[name.Name] = owner
									}
									if exprCallsApply(rhs) {
										nextCB[name.Name] = true
									} else if rhsID, ok := unwrapGeneric(rhs).(*ast.Ident); ok && (rhsID.Name == "applyAPTVTheme" || nextCB[rhsID.Name] || funcsCallingApply[rhsID.Name]) {
										nextCB[name.Name] = true
									} else if rhsSel, ok := unwrapGeneric(rhs).(*ast.SelectorExpr); ok && (rhsSel.Sel.Name == "applyAPTVTheme" || funcsCallingApply[rhsSel.Sel.Name]) {
										nextCB[name.Name] = true
									}
								}
							}
						}
					}
					walk(stmt, watchOwner, nextCB, nextWatch)
				}
				return
			case *ast.CallExpr:
				if watchOwner != "" {
					switch callee := unwrapGeneric(node.Fun).(type) {
					case *ast.Ident:
						if callee.Name == "applyAPTVTheme" || cbCallingApply[callee.Name] || funcsCallingApply[callee.Name] {
							pos := fset.Position(node.Pos())
							violations = append(violations, fmt.Sprintf("%s:%d: %s() calling applyAPTVTheme invoked inside %s callback", pos.Filename, pos.Line, callee.Name, watchOwner))
						}
					case *ast.SelectorExpr:
						if callee.Sel.Name == "applyAPTVTheme" || funcsCallingApply[callee.Sel.Name] {
							pos := fset.Position(node.Pos())
							violations = append(violations, fmt.Sprintf("%s:%d: %s() calling applyAPTVTheme invoked inside %s callback", pos.Filename, pos.Line, callee.Sel.Name, watchOwner))
						}
					}
				}
				if owner, isWatch := isWatchExpr(node.Fun, watchVars); isWatch {
					for _, arg := range node.Args {
						switch a := unwrapGeneric(arg).(type) {
						case *ast.Ident:
							if cbCallingApply[a.Name] || funcsCallingApply[a.Name] {
								pos := fset.Position(arg.Pos())
								violations = append(violations, fmt.Sprintf("%s:%d: callback %q calling applyAPTVTheme passed to %s", pos.Filename, pos.Line, a.Name, owner))
							}
						case *ast.SelectorExpr:
							if funcsCallingApply[a.Sel.Name] {
								pos := fset.Position(arg.Pos())
								violations = append(violations, fmt.Sprintf("%s:%d: method %q calling applyAPTVTheme passed to %s", pos.Filename, pos.Line, a.Sel.Name, owner))
							}
						default:
							walk(arg, owner, cbCallingApply, watchVars)
						}
					}
					return
				}
			}
			ast.Inspect(n, func(child ast.Node) bool {
				if child == nil || child == n {
					return true
				}
				walk(child, watchOwner, cbCallingApply, watchVars)
				return false
			})
		}
		walk(f, "", map[string]bool{}, pkgWatchVars)
	}
	return violations
}

// checkWindowMountsStyleRoot enforces two invariants:
//  1. Every mountWindowUI(kind, handler) callsite (inline closure or named
//     method) applies the app theme via applyAPTVTheme (directly or through a
//     delegated mount helper) AND styles the window root directly (non-empty
//     Root().Style(...), local rootVar.Style(...) where rootVar := *.Root(),
//     player-root with explicit Background(...), or a known root helper).
//  2. Every other function/closure that calls applyAPTVTheme directly also
//     styles the window root directly (not inside an uncalled nested closure,
//     and never via an empty Style() call).
func checkWindowMountsStyleRoot(fset *token.FileSet, files []*ast.File) []string {
	knownRootHelpers := map[string]bool{
		"mountSplitWindow":         true,
		"applyModalRootBackground": true,
	}
	// Index all package-level functions and methods by name so mountWindowUI
	// handlers (e.g. a.mountMain) and 1-hop delegates (e.g. mountPlayerCompanionWindow)
	// can be inspected directly.
	declByName := map[string]*ast.FuncDecl{}
	for _, f := range files {
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				declByName[fd.Name.Name] = fd
			}
		}
	}

	isRootCallExpr := func(e ast.Expr) bool {
		c, ok := unwrapGeneric(e).(*ast.CallExpr)
		if !ok {
			return false
		}
		sel, ok := unwrapGeneric(c.Fun).(*ast.SelectorExpr)
		return ok && sel.Sel.Name == "Root"
	}

	// exprChainHasKeyAndBg checks a fluent builder chain like
	// ui.Box().Key("player-root").Style(..., s.Background(...)) so removing
	// s.Background(...) fails the guard even if .Key("player-root") remains.
	exprHasBackgroundArg := func(args []ast.Expr) bool {
		found := false
		for _, arg := range args {
			ast.Inspect(arg, func(n ast.Node) bool {
				if found {
					return false
				}
				if c, ok := n.(*ast.CallExpr); ok {
					if sel, ok := unwrapGeneric(c.Fun).(*ast.SelectorExpr); ok && sel.Sel.Name == "Background" && len(c.Args) > 0 {
						found = true
						return false
					}
				}
				return true
			})
		}
		return found
	}

	isPlayerRootStyled := func(call *ast.CallExpr) bool {
		sel, ok := unwrapGeneric(call.Fun).(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Style" || len(call.Args) == 0 || !exprHasBackgroundArg(call.Args) {
			return false
		}
		// Walk down receiver chain looking for .Key("player-root").
		cur := sel.X
		for cur != nil {
			c, ok := unwrapGeneric(cur).(*ast.CallExpr)
			if !ok {
				break
			}
			s2, ok := unwrapGeneric(c.Fun).(*ast.SelectorExpr)
			if !ok {
				break
			}
			if s2.Sel.Name == "Key" && len(c.Args) == 1 {
				if lit, ok := c.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING && lit.Value == `"player-root"` {
					return true
				}
			}
			cur = s2.X
		}
		return false
	}

	// directInspect visits all nodes inside body WITHOUT descending into nested
	// *ast.FuncLit nodes (so an uncalled nested closure cannot satisfy root styling).
	directInspect := func(body *ast.BlockStmt, visit func(ast.Node) bool) {
		if body == nil {
			return
		}
		ast.Inspect(body, func(n ast.Node) bool {
			if n == nil {
				return false
			}
			if _, isLit := n.(*ast.FuncLit); isLit {
				return false
			}
			return visit(n)
		})
	}

	blockCallsApplyAPTVTheme := func(body *ast.BlockStmt) (*ast.CallExpr, bool) {
		var found *ast.CallExpr
		directInspect(body, func(n ast.Node) bool {
			if found != nil {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if id, ok := unwrapGeneric(call.Fun).(*ast.Ident); ok && id.Name == "applyAPTVTheme" {
				found = call
				return false
			}
			return true
		})
		return found, found != nil
	}

	bodyStylesRoot := func(body *ast.BlockStmt) bool {
		// Collect local variables assigned from <expr>.Root() directly in body.
		rootVars := map[string]bool{}
		directInspect(body, func(n ast.Node) bool {
			switch st := n.(type) {
			case *ast.AssignStmt:
				if len(st.Lhs) == len(st.Rhs) {
					for i, lhs := range st.Lhs {
						if id, ok := lhs.(*ast.Ident); ok && isRootCallExpr(st.Rhs[i]) {
							rootVars[id.Name] = true
						}
					}
				}
			case *ast.ValueSpec:
				if len(st.Names) == len(st.Values) {
					for i, name := range st.Names {
						if isRootCallExpr(st.Values[i]) {
							rootVars[name.Name] = true
						}
					}
				}
			}
			return true
		})

		styled := false
		directInspect(body, func(n ast.Node) bool {
			if styled {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if isPlayerRootStyled(call) {
				styled = true
				return false
			}
			switch fn := unwrapGeneric(call.Fun).(type) {
			case *ast.SelectorExpr:
				if fn.Sel.Name == "Style" && len(call.Args) > 0 {
					if isRootCallExpr(fn.X) {
						styled = true
						return false
					}
					if id, ok := unwrapGeneric(fn.X).(*ast.Ident); ok && rootVars[id.Name] {
						styled = true
						return false
					}
				}
				if knownRootHelpers[fn.Sel.Name] {
					styled = true
					return false
				}
			case *ast.Ident:
				if knownRootHelpers[fn.Name] {
					styled = true
					return false
				}
			}
			return true
		})
		return styled
	}

	// bodyCallsApplyOrDelegate checks direct calls and 1-hop delegated mount
	// functions (e.g. player_window.go -> mountPlayerCompanionWindow or mountSplitWindow).
	var bodyMeetsWindowMountContract func(body *ast.BlockStmt, depth int) (hasApply, hasRoot bool)
	bodyMeetsWindowMountContract = func(body *ast.BlockStmt, depth int) (bool, bool) {
		_, hasApply := blockCallsApplyAPTVTheme(body)
		hasRoot := bodyStylesRoot(body)
		if (hasApply && hasRoot) || depth >= 2 {
			return hasApply, hasRoot
		}
		directInspect(body, func(n ast.Node) bool {
			if hasApply && hasRoot {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var calleeName string
			switch fn := unwrapGeneric(call.Fun).(type) {
			case *ast.Ident:
				calleeName = fn.Name
			case *ast.SelectorExpr:
				calleeName = fn.Sel.Name
			}
			if calleeName == "" || calleeName == "applyAPTVTheme" {
				return true
			}
			if target := declByName[calleeName]; target != nil {
				subApply, subRoot := bodyMeetsWindowMountContract(target.Body, depth+1)
				hasApply = hasApply || subApply
				hasRoot = hasRoot || subRoot
			}
			return true
		})
		return hasApply, hasRoot
	}

	var violations []string
	// Collect package-level saved handler vars (e.g. `var h = func(...) { ... }`
	// or `var h = mountBroken`) and package-level aliases of `*.mountWindowUI`
	// (including method values, method expressions, closures, and struct fields).
	pkgHandlers := make(map[string]*ast.BlockStmt)
	pkgMountAliases := make(map[string]int)
	pkgFieldMountAliases := make(map[string]int)

	cloneMountAliases := func(in map[string]int) map[string]int {
		out := make(map[string]int, len(in))
		for k, v := range in {
			out[k] = v
		}
		return out
	}
	funcParamIndex := func(params *ast.FieldList, targetName string) (int, bool) {
		if params == nil || targetName == "" {
			return -1, false
		}
		idx := 0
		for _, field := range params.List {
			if len(field.Names) == 0 {
				idx++
				continue
			}
			for _, name := range field.Names {
				if name != nil && name.Name == targetName {
					return idx, true
				}
				idx++
			}
		}
		return -1, false
	}

	var mountWindowUIHandlerParamIdx func(expr ast.Expr, mountAliases, fieldAliases map[string]int) (int, bool)
	wrapperHandlerParamIdx := func(params *ast.FieldList, body *ast.BlockStmt, mountAliases, fieldAliases map[string]int) (int, bool) {
		if body == nil || params == nil {
			return -1, false
		}
		foundIdx, found := -1, false
		ast.Inspect(body, func(n ast.Node) bool {
			if found {
				return false
			}
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			innerIdx, ok := mountWindowUIHandlerParamIdx(c.Fun, mountAliases, fieldAliases)
			if !ok {
				return true
			}
			candidates := []int{innerIdx}
			if innerIdx == 1 && len(c.Args) >= 3 {
				candidates = append(candidates, 2)
			}
			for _, argIdx := range candidates {
				if argIdx < 0 || argIdx >= len(c.Args) {
					continue
				}
				if id, ok := unwrapGeneric(c.Args[argIdx]).(*ast.Ident); ok {
					if outerIdx, ok := funcParamIndex(params, id.Name); ok {
						foundIdx, found = outerIdx, true
						return false
					}
				}
			}
			return true
		})
		return foundIdx, found
	}
	mountWindowUIHandlerParamIdx = func(expr ast.Expr, mountAliases, fieldAliases map[string]int) (int, bool) {
		switch e := unwrapGeneric(expr).(type) {
		case *ast.SelectorExpr:
			if e.Sel.Name == "mountWindowUI" {
				return 1, true
			}
			if idx, ok := fieldAliases[e.Sel.Name]; ok {
				return idx, true
			}
		case *ast.Ident:
			if e.Name == "mountWindowUI" {
				return 1, true
			}
			if idx, ok := mountAliases[e.Name]; ok {
				return idx, true
			}
		case *ast.FuncLit:
			if e.Type != nil {
				return wrapperHandlerParamIdx(e.Type.Params, e.Body, mountAliases, fieldAliases)
			}
		}
		return -1, false
	}
	collectStructFieldMountAliases := func(expr ast.Expr, mountAliases, fieldAliases map[string]int) {
		ast.Inspect(expr, func(n ast.Node) bool {
			kv, ok := n.(*ast.KeyValueExpr)
			if !ok {
				return true
			}
			if keyID, ok := kv.Key.(*ast.Ident); ok {
				if idx, ok := mountWindowUIHandlerParamIdx(kv.Value, mountAliases, fieldAliases); ok {
					fieldAliases[keyID.Name] = idx
				}
			}
			return true
		})
	}
	resolveHandlerExpr := func(expr ast.Expr, locals map[string]*ast.BlockStmt) (*ast.BlockStmt, string) {
		switch h := unwrapGeneric(expr).(type) {
		case *ast.FuncLit:
			return h.Body, "mountWindowUI closure"
		case *ast.SelectorExpr:
			if d := declByName[h.Sel.Name]; d != nil {
				return d.Body, h.Sel.Name
			}
		case *ast.Ident:
			if b := locals[h.Name]; b != nil {
				return b, h.Name
			}
			if b := pkgHandlers[h.Name]; b != nil {
				return b, h.Name
			}
			if d := declByName[h.Name]; d != nil {
				return d.Body, h.Name
			}
		}
		return nil, ""
	}
	for changed := true; changed; {
		changed = false
		for _, f := range files {
			for _, decl := range f.Decls {
				if fd, ok := decl.(*ast.FuncDecl); ok && fd.Body != nil && fd.Type != nil && fd.Name.Name != "mountWindowUI" {
					if idx, ok := wrapperHandlerParamIdx(fd.Type.Params, fd.Body, pkgMountAliases, pkgFieldMountAliases); ok {
						if fd.Recv == nil {
							if prev, exists := pkgMountAliases[fd.Name.Name]; !exists || prev != idx {
								pkgMountAliases[fd.Name.Name] = idx
								changed = true
							}
						} else {
							if prev, exists := pkgFieldMountAliases[fd.Name.Name]; !exists || prev != idx {
								pkgFieldMountAliases[fd.Name.Name] = idx
								changed = true
							}
						}
					}
				}
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.VAR {
					continue
				}
				for _, spec := range gd.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok || len(vs.Names) != len(vs.Values) {
						continue
					}
					for i, name := range vs.Names {
						if name.Name == "_" {
							continue
						}
						collectStructFieldMountAliases(vs.Values[i], pkgMountAliases, pkgFieldMountAliases)
						if idx, ok := mountWindowUIHandlerParamIdx(vs.Values[i], pkgMountAliases, pkgFieldMountAliases); ok {
							if prev, exists := pkgMountAliases[name.Name]; !exists || prev != idx {
								pkgMountAliases[name.Name] = idx
								changed = true
							}
						}
						if pkgHandlers[name.Name] == nil {
							if body, _ := resolveHandlerExpr(vs.Values[i], nil); body != nil {
								pkgHandlers[name.Name] = body
								changed = true
							}
						}
					}
				}
			}
		}
	}
	var walkMounts func(n ast.Node, locals map[string]*ast.BlockStmt, mountAliases, fieldAliases map[string]int)
	walkMounts = func(n ast.Node, locals map[string]*ast.BlockStmt, mountAliases, fieldAliases map[string]int) {
		if n == nil {
			return
		}
		switch fn := n.(type) {
		case *ast.FuncDecl:
			if fn.Body == nil || (fn.Recv == nil && fn.Name.Name == "applyAPTVTheme") {
				return
			}
			if call, ok := blockCallsApplyAPTVTheme(fn.Body); ok && !bodyStylesRoot(fn.Body) {
				pos := fset.Position(call.Pos())
				violations = append(violations, fmt.Sprintf("%s:%d: %s calls applyAPTVTheme without styling Root().Style(...) directly or via known root helper", pos.Filename, pos.Line, fn.Name.Name))
			}
			walkMounts(fn.Body, map[string]*ast.BlockStmt{}, cloneMountAliases(pkgMountAliases), cloneMountAliases(pkgFieldMountAliases))
			return
		case *ast.FuncLit:
			if fn.Body == nil {
				return
			}
			if call, ok := blockCallsApplyAPTVTheme(fn.Body); ok && !bodyStylesRoot(fn.Body) {
				pos := fset.Position(call.Pos())
				violations = append(violations, fmt.Sprintf("%s:%d: closure calls applyAPTVTheme without styling Root().Style(...) directly or via known root helper", pos.Filename, pos.Line))
			}
			next := make(map[string]*ast.BlockStmt, len(locals))
			for k, v := range locals {
				next[k] = v
			}
			walkMounts(fn.Body, next, cloneMountAliases(mountAliases), cloneMountAliases(fieldAliases))
			return
		case *ast.BlockStmt:
			next := make(map[string]*ast.BlockStmt, len(locals))
			for k, v := range locals {
				next[k] = v
			}
			nextMount := cloneMountAliases(mountAliases)
			nextField := cloneMountAliases(fieldAliases)
			for _, stmt := range fn.List {
				if as, ok := stmt.(*ast.AssignStmt); ok && len(as.Lhs) == len(as.Rhs) {
					for i, lhs := range as.Lhs {
						collectStructFieldMountAliases(as.Rhs[i], nextMount, nextField)
						if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
							if idx, ok := mountWindowUIHandlerParamIdx(as.Rhs[i], nextMount, nextField); ok {
								nextMount[id.Name] = idx
							}
							if body, _ := resolveHandlerExpr(as.Rhs[i], next); body != nil {
								next[id.Name] = body
							}
						} else if sel, ok := lhs.(*ast.SelectorExpr); ok {
							if idx, ok := mountWindowUIHandlerParamIdx(as.Rhs[i], nextMount, nextField); ok {
								nextField[sel.Sel.Name] = idx
							}
						}
					}
				}
				if ds, ok := stmt.(*ast.DeclStmt); ok {
					if gd, ok := ds.Decl.(*ast.GenDecl); ok && gd.Tok == token.VAR {
						for _, spec := range gd.Specs {
							vs, ok := spec.(*ast.ValueSpec)
							if !ok || len(vs.Names) != len(vs.Values) {
								continue
							}
							for i, name := range vs.Names {
								collectStructFieldMountAliases(vs.Values[i], nextMount, nextField)
								if name.Name != "_" {
									if idx, ok := mountWindowUIHandlerParamIdx(vs.Values[i], nextMount, nextField); ok {
										nextMount[name.Name] = idx
									}
									if body, _ := resolveHandlerExpr(vs.Values[i], next); body != nil {
										next[name.Name] = body
									}
								}
							}
						}
					}
				}
				walkMounts(stmt, next, nextMount, nextField)
			}
			return
		case *ast.CallExpr:
			// Every mountWindowUI(kind, handler) callsite — direct OR via a saved
			// method value, method expression, wrapper closure/function, or struct
			// field alias — MUST both applyAPTVTheme and style its window root.
			if handlerIdx, ok := mountWindowUIHandlerParamIdx(fn.Fun, mountAliases, fieldAliases); ok && handlerIdx >= 0 && handlerIdx < len(fn.Args) {
				targetBody, targetName := resolveHandlerExpr(fn.Args[handlerIdx], locals)
				if targetBody == nil && handlerIdx == 1 && len(fn.Args) >= 3 {
					targetBody, targetName = resolveHandlerExpr(fn.Args[2], locals)
				}
				if targetBody != nil {
					hasApply, hasRoot := bodyMeetsWindowMountContract(targetBody, 0)
					if !hasApply || !hasRoot {
						pos := fset.Position(fn.Pos())
						violations = append(violations, fmt.Sprintf("%s:%d: %s mounted via mountWindowUI missing applyAPTVTheme=%v or root styling=%v", pos.Filename, pos.Line, targetName, !hasApply, !hasRoot))
					}
				}
			}
		}
		ast.Inspect(n, func(child ast.Node) bool {
			if child == n || child == nil {
				return true
			}
			switch child.(type) {
			case *ast.FuncDecl, *ast.FuncLit, *ast.BlockStmt, *ast.CallExpr:
				walkMounts(child, locals, mountAliases, fieldAliases)
				return false
			}
			return true
		})
	}
	for _, f := range files {
		walkMounts(f, nil, pkgMountAliases, pkgFieldMountAliases)
	}
	return violations
}

func TestLobeThemeASTGuards(t *testing.T) {
	fset, files := parseRootNonTestGoFiles(t)

	if v := checkForbiddenRootThemeCalls(fset, files); len(v) > 0 {
		t.Errorf("forbidden root theme calls:\n%s", strings.Join(v, "\n"))
	}
	if v := checkApplyAPTVThemeOutsideWatch(fset, files); len(v) > 0 {
		t.Errorf("applyAPTVTheme inside watch callback:\n%s", strings.Join(v, "\n"))
	}
	if v := checkWindowMountsStyleRoot(fset, files); len(v) > 0 {
		t.Errorf("window mounts missing applyAPTVTheme or Root().Style(...):\n%s", strings.Join(v, "\n"))
	}
	if v := checkCachedDerivedThemePairs(fset, files); len(v) > 0 {
		t.Errorf("cached derived theme pairs missing DeriveTheme constructor:\n%s", strings.Join(v, "\n"))
	}
}

// checkCachedDerivedThemePairs verifies that every cached kankanDerivedThemePair
// global in lobe_theme.go (sidebar and transparent-selection pairs) is built via
// its theme.DeriveTheme-backed constructor, AND inspects each constructor body
// to reject constructors that mutate or return shared base *ui.Theme pointers
// directly or use plain shallow struct copies instead of theme.DeriveTheme.
func checkCachedDerivedThemePairs(fset *token.FileSet, files []*ast.File) []string {
	wantPairs := map[string]struct {
		ctor    string
		baseArg string
	}{
		"kankanSidebarLobeTheme":                   {ctor: "buildKankanSidebarThemePair", baseArg: "kankanLobeTheme"},
		"kankanSidebarLobeThemeWinZhHant":          {ctor: "buildKankanSidebarThemePair", baseArg: "kankanLobeThemeWinZhHant"},
		"kankanTransparentSelectionTheme":          {ctor: "buildKankanTransparentSelectionThemePair", baseArg: "kankanLobeTheme"},
		"kankanTransparentSelectionThemeWinZhHant": {ctor: "buildKankanTransparentSelectionThemePair", baseArg: "kankanLobeThemeWinZhHant"},
	}
	seen := make(map[string]bool, len(wantPairs))
	ctors := make(map[string]struct {
		fd   *ast.FuncDecl
		file *ast.File
	})
	var violations []string
	for _, f := range files {
		for _, decl := range f.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Body != nil {
				if fd.Name.Name == "buildKankanSidebarThemePair" || fd.Name.Name == "buildKankanTransparentSelectionThemePair" {
					ctors[fd.Name.Name] = struct {
						fd   *ast.FuncDecl
						file *ast.File
					}{fd: fd, file: f}
				}
			}
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range vs.Names {
					want, tracked := wantPairs[name.Name]
					if !tracked {
						continue
					}
					seen[name.Name] = true
					if i >= len(vs.Values) {
						pos := fset.Position(name.Pos())
						violations = append(violations, fmt.Sprintf("%s:%d: %s must be initialized via %s(%s)", pos.Filename, pos.Line, name.Name, want.ctor, want.baseArg))
						continue
					}
					call, ok := vs.Values[i].(*ast.CallExpr)
					id, idOK := (*ast.Ident)(nil), false
					if ok {
						id, idOK = unwrapGeneric(call.Fun).(*ast.Ident)
					}
					if !ok || !idOK || id.Name != want.ctor {
						pos := fset.Position(name.Pos())
						violations = append(violations, fmt.Sprintf("%s:%d: %s must be initialized via %s(%s), not a plain copy", pos.Filename, pos.Line, name.Name, want.ctor, want.baseArg))
						continue
					}
					argID, argOK := (*ast.Ident)(nil), false
					if len(call.Args) == 1 {
						argID, argOK = unwrapGeneric(call.Args[0]).(*ast.Ident)
					}
					if !argOK || argID.Name != want.baseArg {
						pos := fset.Position(name.Pos())
						violations = append(violations, fmt.Sprintf("%s:%d: %s must pass base %s to %s(...)", pos.Filename, pos.Line, name.Name, want.baseArg, want.ctor))
					}
				}
			}
		}
	}
	for name, want := range wantPairs {
		if !seen[name] {
			violations = append(violations, fmt.Sprintf("missing expected cached derived theme pair %s (initialized via %s(%s))", name, want.ctor, want.baseArg))
		}
	}

	// Verify each constructor body actually derives BOTH light and dark themes
	// via theme.DeriveTheme(...) and never mutates or returns base.Theme(...) directly.
	checkedCtors := map[string]bool{}
	for _, want := range wantPairs {
		ctorName := want.ctor
		if checkedCtors[ctorName] {
			continue
		}
		checkedCtors[ctorName] = true
		entry, ok := ctors[ctorName]
		if !ok {
			violations = append(violations, fmt.Sprintf("missing derived theme pair constructor %s", ctorName))
			continue
		}
		themeImp := importBindingFor(entry.file, "github.com/lobehub/lobe-mygo/pkg/theme", "theme")
		isDeriveThemeCall := func(e ast.Expr) bool {
			c, ok := unwrapGeneric(e).(*ast.CallExpr)
			if !ok {
				return false
			}
			switch fn := unwrapGeneric(c.Fun).(type) {
			case *ast.SelectorExpr:
				if pkg, ok := fn.X.(*ast.Ident); ok && themeImp.aliases[pkg.Name] && fn.Sel.Name == "DeriveTheme" {
					return true
				}
			case *ast.Ident:
				if themeImp.dot && fn.Name == "DeriveTheme" {
					return true
				}
			}
			return false
		}
		isBaseThemeExpr := func(e ast.Expr, baseThemeVars map[string]bool) bool {
			switch x := unwrapGeneric(e).(type) {
			case *ast.CallExpr:
				if sel, ok := unwrapGeneric(x.Fun).(*ast.SelectorExpr); ok && sel.Sel.Name == "Theme" {
					return true
				}
			case *ast.Ident:
				return baseThemeVars[x.Name]
			}
			return false
		}
		bodyReturnsOnlyDeriveTheme := func(body *ast.BlockStmt) bool {
			if body == nil {
				return false
			}
			returns := 0
			allDerive := true
			ast.Inspect(body, func(n ast.Node) bool {
				ret, ok := n.(*ast.ReturnStmt)
				if !ok {
					return true
				}
				returns++
				if len(ret.Results) != 1 || !isDeriveThemeCall(ret.Results[0]) {
					allDerive = false
				}
				return false
			})
			return returns > 0 && allDerive
		}

		deriveHelpers := map[string]bool{}
		baseThemeVars := map[string]bool{}
		deriveCalls := 0
		returnedPairCount := 0
		ast.Inspect(entry.fd.Body, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.ValueSpec:
				if len(node.Names) == len(node.Values) {
					for i, name := range node.Names {
						if name == nil || name.Name == "_" {
							continue
						}
						if lit, ok := node.Values[i].(*ast.FuncLit); ok && bodyReturnsOnlyDeriveTheme(lit.Body) {
							deriveHelpers[name.Name] = true
						}
						if isBaseThemeExpr(node.Values[i], baseThemeVars) {
							baseThemeVars[name.Name] = true
						}
					}
				}
			case *ast.AssignStmt:
				if len(node.Lhs) == len(node.Rhs) {
					for i, lhs := range node.Lhs {
						// Reject mutating base.Theme(...).Field = ... or baseVar.Field = ...
						if sel, ok := lhs.(*ast.SelectorExpr); ok && isBaseThemeExpr(sel.X, baseThemeVars) {
							pos := fset.Position(node.Pos())
							violations = append(violations, fmt.Sprintf("%s:%d: %s mutates base *ui.Theme pointer in place", pos.Filename, pos.Line, ctorName))
						}
						if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
							if lit, ok := node.Rhs[i].(*ast.FuncLit); ok && bodyReturnsOnlyDeriveTheme(lit.Body) {
								deriveHelpers[id.Name] = true
							}
							if isBaseThemeExpr(node.Rhs[i], baseThemeVars) {
								baseThemeVars[id.Name] = true
							}
						}
					}
				}
			case *ast.CallExpr:
				if isDeriveThemeCall(node) {
					deriveCalls++
				}
			case *ast.CompositeLit:
				if id, ok := node.Type.(*ast.Ident); ok && id.Name == "kankanDerivedThemePair" {
					returnedPairCount++
					fieldOK := map[string]bool{}
					for _, elt := range node.Elts {
						kv, ok := elt.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						key, ok := kv.Key.(*ast.Ident)
						if !ok || (key.Name != "light" && key.Name != "dark") {
							continue
						}
						valOK := isDeriveThemeCall(kv.Value)
						if !valOK {
							if c, ok := unwrapGeneric(kv.Value).(*ast.CallExpr); ok {
								if fnID, ok := unwrapGeneric(c.Fun).(*ast.Ident); ok && deriveHelpers[fnID.Name] {
									valOK = true
								}
							}
						}
						if !valOK {
							pos := fset.Position(kv.Pos())
							violations = append(violations, fmt.Sprintf("%s:%d: %s.%s must be constructed via theme.DeriveTheme(...), not a base pointer or shallow copy", pos.Filename, pos.Line, ctorName, key.Name))
						} else {
							fieldOK[key.Name] = true
						}
					}
					if !fieldOK["light"] || !fieldOK["dark"] {
						pos := fset.Position(node.Pos())
						violations = append(violations, fmt.Sprintf("%s:%d: %s must initialize both light and dark via theme.DeriveTheme(...)", pos.Filename, pos.Line, ctorName))
					}
				}
			}
			return true
		})
		if deriveCalls == 0 || returnedPairCount == 0 {
			pos := fset.Position(entry.fd.Pos())
			violations = append(violations, fmt.Sprintf("%s:%d: %s must build kankanDerivedThemePair via theme.DeriveTheme(...)", pos.Filename, pos.Line, ctorName))
		}
	}
	return violations
}

func TestLobeThemeASTGuardsDetectViolations(t *testing.T) {
	parseSnippet := func(src string) (*token.FileSet, []*ast.File) {
		t.Helper()
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "synthetic.go", src, 0)
		if err != nil {
			t.Fatalf("parse synthetic snippet: %v", err)
		}
		return fset, []*ast.File{f}
	}

	badCases := []struct {
		name  string
		src   string
		check func(*token.FileSet, []*ast.File) []string
	}{
		{
			name:  "forbids_lobeTokens_call",
			src:   `package main; func f() { _ = lobeTokens() }`,
			check: checkForbiddenRootThemeCalls,
		},
		{
			name:  "forbids_lobeTokens_decl",
			src:   `package main; func lobeTokens() any { return nil }`,
			check: checkForbiddenRootThemeCalls,
		},
		{
			name:  "forbids_theme_Of_call",
			src:   `package main; import "github.com/lobehub/lobe-mygo/pkg/theme"; func f() { _ = theme.Of() }`,
			check: checkForbiddenRootThemeCalls,
		},
		{
			name:  "forbids_theme_Of_func_value",
			src:   `package main; import "github.com/lobehub/lobe-mygo/pkg/theme"; func f() { fn := theme.Of; _ = fn }`,
			check: checkForbiddenRootThemeCalls,
		},
		{
			name:  "forbids_theme_Of_dot_import",
			src:   `package main; import . "github.com/lobehub/lobe-mygo/pkg/theme"; func f() { _ = Of() }`,
			check: checkForbiddenRootThemeCalls,
		},
		{
			name:  "forbids_theme_TokensOf",
			src:   `package main; import "github.com/lobehub/lobe-mygo/pkg/theme"; func f() { _ = theme.TokensOf(nil) }`,
			check: checkForbiddenRootThemeCalls,
		},
		{
			name:  "forbids_raw_ui_Themed_generic_and_value",
			src:   `package main; import "github.com/egoist/mygo/ui"; func f() { fn := ui.Themed[*ui.Theme]; _ = fn }`,
			check: checkForbiddenRootThemeCalls,
		},
		{
			name:  "forbids_raw_ui_Themed_dot_import",
			src:   `package main; import . "github.com/egoist/mygo/ui"; func f() { Themed(nil) }`,
			check: checkForbiddenRootThemeCalls,
		},
		{
			name:  "forbids_applyAPTVTheme_in_watchWindowUI",
			src:   `package main; func f(a *app, w *windowSignals) { a.watchWindowUI(w, 1, func() { applyAPTVTheme(w, false) }) }`,
			check: checkApplyAPTVThemeOutsideWatch,
		},
		{
			name:  "forbids_applyAPTVTheme_via_saved_callback_and_method_value",
			src:   `package main; func f(a *app, w *windowSignals) { cb := func() { applyAPTVTheme(w, false) }; watch := a.watchWindowUI; watch(w, 1, cb) }`,
			check: checkApplyAPTVThemeOutsideWatch,
		},
		{
			name:  "forbids_applyAPTVTheme_in_generic_ui_Watch",
			src:   `package main; import "github.com/egoist/mygo/ui"; func f(w *windowSignals) { ui.Watch[int](func() int { return 0 }, func(_, _ int) { applyAPTVTheme(w, false) }) }`,
			check: checkApplyAPTVThemeOutsideWatch,
		},
		{
			name:  "requires_root_style_on_window_mount",
			src:   `package main; func mountBroken(w *windowSignals) { applyAPTVTheme(w, false) }`,
			check: checkWindowMountsStyleRoot,
		},
		{
			name:  "rejects_empty_root_style_call",
			src:   `package main; func mountBroken(w *windowSignals) { applyAPTVTheme(w, false); c.Root().Style() }`,
			check: checkWindowMountsStyleRoot,
		},
		{
			name:  "rejects_root_style_inside_uncalled_closure",
			src:   `package main; func mountBroken(w *windowSignals) { applyAPTVTheme(w, false); _ = func() { c.Root().Style(bg) } }`,
			check: checkWindowMountsStyleRoot,
		},
		{
			name:  "rejects_player_root_without_background",
			src:   `package main; func mountBroken(w *windowSignals) { applyAPTVTheme(w, false); ui.Box().Key("player-root").Style(s.Width(s.Fill)) }`,
			check: checkWindowMountsStyleRoot,
		},
		{
			name:  "rejects_mountWindowUI_handler_missing_applyAPTVTheme",
			src:   `package main; func (a *app) mountMain(w *windowSignals) { c.Root().Style(bg) }; func (a *app) view() { a.mountWindowUI(windowMain, a.mountMain)() }`,
			check: checkWindowMountsStyleRoot,
		},
		{
			name:  "forbids_self_shadowing_theme_Of",
			src:   `package main; import "github.com/lobehub/lobe-mygo/pkg/theme"; func f() { theme := theme.Of(); _ = theme }`,
			check: checkForbiddenRootThemeCalls,
		},
		{
			name:  "forbids_saved_method_value_watcher_callback",
			src:   `package main; func (a *app) helper(w *windowSignals) { applyAPTVTheme(w, false) }; func f(a *app, w *windowSignals) { cb := a.helper; a.watchWindowUI(w, 1, cb) }`,
			check: checkApplyAPTVThemeOutsideWatch,
		},
		{
			name:  "forbids_saved_applyAPTVTheme_called_in_ui_Watch",
			src:   `package main; import "github.com/egoist/mygo/ui"; func f(w *windowSignals) { fn := applyAPTVTheme; ui.Watch(func() int { return 0 }, func(_, _ int) { fn(w, false) }) }`,
			check: checkApplyAPTVThemeOutsideWatch,
		},
		{
			name:  "rejects_saved_mountWindowUI_handler_missing_applyAPTVTheme",
			src:   `package main; func (a *app) view() { h := func(w *windowSignals) { c.Root().Style(bg) }; a.mountWindowUI(windowMain, h)() }`,
			check: checkWindowMountsStyleRoot,
		},
		{
			name:  "forbids_pkg_level_applyAPTVTheme_alias_passed_to_ui_Watch",
			src:   `package main; import "github.com/egoist/mygo/ui"; var applyAlias = applyAPTVTheme; func f() { ui.Watch(func() int { return 0 }, applyAlias) }`,
			check: checkApplyAPTVThemeOutsideWatch,
		},
		{
			name:  "forbids_pkg_level_applyAPTVTheme_alias_called_in_ui_Watch",
			src:   `package main; import "github.com/egoist/mygo/ui"; var applyAlias = applyAPTVTheme; func f(w *windowSignals) { ui.Watch(func() int { return 0 }, func(_, _ int) { applyAlias(w, false) }) }`,
			check: checkApplyAPTVThemeOutsideWatch,
		},
		{
			name:  "forbids_pkg_level_applyAPTVTheme_alias_called_in_ui_Effect",
			src:   `package main; import "github.com/egoist/mygo/ui"; var applyAlias = applyAPTVTheme; func f(w *windowSignals) { ui.Effect(func() { applyAlias(w, false) }) }`,
			check: checkApplyAPTVThemeOutsideWatch,
		},
		{
			name:  "rejects_saved_mountWindowUI_method_value_missing_applyAPTVTheme",
			src:   `package main; func (a *app) mountMain(w *windowSignals) { c.Root().Style(bg) }; func (a *app) view() { mount := a.mountWindowUI; mount(windowMain, a.mountMain)() }`,
			check: checkWindowMountsStyleRoot,
		},
		{
			name:  "rejects_var_mountWindowUI_method_value_missing_applyAPTVTheme",
			src:   `package main; func (a *app) mountMain(w *windowSignals) { c.Root().Style(bg) }; func (a *app) view() { var mount = a.mountWindowUI; mount(windowMain, a.mountMain)() }`,
			check: checkWindowMountsStyleRoot,
		},
		{
			name:  "rejects_struct_field_mountWindowUI_alias_missing_applyAPTVTheme",
			src:   `package main; func (a *app) mountMain(w *windowSignals) { c.Root().Style(bg) }; func (a *app) view() { box := struct{ mount func(int, func(*windowSignals)) func() }{mount: a.mountWindowUI}; box.mount(windowMain, a.mountMain)() }`,
			check: checkWindowMountsStyleRoot,
		},
		{
			name:  "wrapper_closure_binding_window_kind_missing_applyAPTVTheme",
			src:   `package main; func (a *app) mountMain(w *windowSignals) { c.Root().Style(bg) }; func (a *app) view() { wrap := func(handler func(*windowSignals)) func() { return a.mountWindowUI(windowMain, handler) }; wrap(a.mountMain)() }`,
			check: checkWindowMountsStyleRoot,
		},
		{
			name: "derived_theme_ctor_mutates_base_via_var_alias",
			src: `package main
import "github.com/lobehub/lobe-mygo/pkg/theme"
var (
	kankanSidebarLobeTheme                  = buildKankanSidebarThemePair(kankanLobeTheme)
	kankanSidebarLobeThemeWinZhHant         = buildKankanSidebarThemePair(kankanLobeThemeWinZhHant)
	kankanTransparentSelectionTheme         = buildKankanTransparentSelectionThemePair(kankanLobeTheme)
	kankanTransparentSelectionThemeWinZhHant = buildKankanTransparentSelectionThemePair(kankanLobeThemeWinZhHant)
)
func buildKankanSidebarThemePair(base *theme.Config) kankanDerivedThemePair {
	var light = base.Theme(false)
	light.Selection = s.Transparent
	return kankanDerivedThemePair{
		light: theme.DeriveTheme(base.Theme(false), mutateSidebar),
		dark:  theme.DeriveTheme(base.Theme(true), mutateSidebar),
	}
}
func buildKankanTransparentSelectionThemePair(base *theme.Config) kankanDerivedThemePair {
	return kankanDerivedThemePair{
		light: theme.DeriveTheme(base.Theme(false), mutateTransparentSelectionTheme),
		dark:  theme.DeriveTheme(base.Theme(true), mutateTransparentSelectionTheme),
	}
}`,
			check: checkCachedDerivedThemePairs,
		},
		{
			name: "win_zh_hant_sidebar_cache_wrong_base_arg",
			src: `package main
import "github.com/lobehub/lobe-mygo/pkg/theme"
var (
	kankanSidebarLobeTheme                  = buildKankanSidebarThemePair(kankanLobeTheme)
	kankanSidebarLobeThemeWinZhHant         = buildKankanSidebarThemePair(kankanLobeTheme)
	kankanTransparentSelectionTheme         = buildKankanTransparentSelectionThemePair(kankanLobeTheme)
	kankanTransparentSelectionThemeWinZhHant = buildKankanTransparentSelectionThemePair(kankanLobeThemeWinZhHant)
)
func buildKankanSidebarThemePair(base *theme.Config) kankanDerivedThemePair {
	return kankanDerivedThemePair{
		light: theme.DeriveTheme(base.Theme(false), mutateSidebar),
		dark:  theme.DeriveTheme(base.Theme(true), mutateSidebar),
	}
}
func buildKankanTransparentSelectionThemePair(base *theme.Config) kankanDerivedThemePair {
	return kankanDerivedThemePair{
		light: theme.DeriveTheme(base.Theme(false), mutateTransparentSelectionTheme),
		dark:  theme.DeriveTheme(base.Theme(true), mutateTransparentSelectionTheme),
	}
}`,
			check: checkCachedDerivedThemePairs,
		},
		{
			name: "rejects_derived_theme_ctor_returning_mutated_base_pointers",
			src: `package main
import "github.com/lobehub/lobe-mygo/pkg/theme"
var (
	kankanSidebarLobeTheme                  = buildKankanSidebarThemePair(kankanLobeTheme)
	kankanSidebarLobeThemeWinZhHant         = buildKankanSidebarThemePair(kankanLobeThemeWinZhHant)
	kankanTransparentSelectionTheme         = buildKankanTransparentSelectionThemePair(kankanLobeTheme)
	kankanTransparentSelectionThemeWinZhHant = buildKankanTransparentSelectionThemePair(kankanLobeThemeWinZhHant)
)
func buildKankanSidebarThemePair(base *theme.Config) kankanDerivedThemePair {
	base.Theme(false).Accent = s.Transparent
	return kankanDerivedThemePair{light: base.Theme(false), dark: base.Theme(true)}
}
func buildKankanTransparentSelectionThemePair(base *theme.Config) kankanDerivedThemePair {
	return kankanDerivedThemePair{
		light: theme.DeriveTheme(base.Theme(false), mutateTransparentSelectionTheme),
		dark:  theme.DeriveTheme(base.Theme(true), mutateTransparentSelectionTheme),
	}
}`,
			check: checkCachedDerivedThemePairs,
		},
		{
			name: "rejects_derived_theme_ctor_shallow_struct_copy",
			src: `package main
import "github.com/lobehub/lobe-mygo/pkg/theme"
var (
	kankanSidebarLobeTheme                  = buildKankanSidebarThemePair(kankanLobeTheme)
	kankanSidebarLobeThemeWinZhHant         = buildKankanSidebarThemePair(kankanLobeThemeWinZhHant)
	kankanTransparentSelectionTheme         = buildKankanTransparentSelectionThemePair(kankanLobeTheme)
	kankanTransparentSelectionThemeWinZhHant = buildKankanTransparentSelectionThemePair(kankanLobeThemeWinZhHant)
)
func buildKankanSidebarThemePair(base *theme.Config) kankanDerivedThemePair {
	l := *base.Theme(false)
	d := *base.Theme(true)
	return kankanDerivedThemePair{light: &l, dark: &d}
}
func buildKankanTransparentSelectionThemePair(base *theme.Config) kankanDerivedThemePair {
	return kankanDerivedThemePair{
		light: theme.DeriveTheme(base.Theme(false), mutateTransparentSelectionTheme),
		dark:  theme.DeriveTheme(base.Theme(true), mutateTransparentSelectionTheme),
	}
}`,
			check: checkCachedDerivedThemePairs,
		},
	}

	for _, tc := range badCases {
		t.Run("rejects_"+tc.name, func(t *testing.T) {
			fset, files := parseSnippet(tc.src)
			if v := tc.check(fset, files); len(v) == 0 {
				t.Fatalf("expected AST guard %s to report a violation, got none", tc.name)
			}
		})
	}

	goodCases := []struct {
		name  string
		src   string
		check func(*token.FileSet, []*ast.File) []string
	}{
		{
			name:  "allows_local_var_named_theme_without_import",
			src:   `package main; type localT struct{}; func (localT) Of() int { return 1 }; func f() { theme := localT{}; _ = theme.Of() }`,
			check: checkForbiddenRootThemeCalls,
		},
		{
			name:  "allows_local_root_var_styling",
			src:   `package main; func mountOK(w *windowSignals) { applyAPTVTheme(w, false); root := c.Root(); root.Style(s.Background(bg)) }`,
			check: checkWindowMountsStyleRoot,
		},
		{
			name:  "allows_player_root_with_background",
			src:   `package main; func mountOK(w *windowSignals) { applyAPTVTheme(w, false); ui.Box().Key("player-root").Style(s.Width(s.Fill), s.Background(s.Hex("#000000"))) }`,
			check: checkWindowMountsStyleRoot,
		},
	}

	for _, tc := range goodCases {
		t.Run("allows_"+tc.name, func(t *testing.T) {
			fset, files := parseSnippet(tc.src)
			if v := tc.check(fset, files); len(v) > 0 {
				t.Fatalf("unexpected AST guard violation in %s: %v", tc.name, v)
			}
		})
	}
}

func TestLobeThemeTransparentSelectionScopeReactivity(t *testing.T) {
	// Use a custom non-stock Config so provenance checks cannot pass via default
	// fallback if DeriveTheme is replaced by an unregistered plain struct copy.
	customL, customD := *theme.Light(), *theme.Dark()
	customL.Primary, customD.Primary = s.RGB(210, 40, 90), s.RGB(40, 190, 220)
	customL.BgContainer, customD.BgContainer = s.RGB(244, 241, 236), s.RGB(23, 27, 36)
	customCfg := theme.NewConfig(customL, customD)

	var (
		outerThemeReader ui.Reader[*ui.Theme]
		outerTokenReader ui.Reader[*theme.Tokens]
		innerThemeReader ui.Reader[*ui.Theme]
		innerTokenReader ui.Reader[*theme.Tokens]
		seenCardBg       s.Color
	)

	view := func() {
		c := ui.Current()
		c.SetThemes(customCfg.Theme(false), customCfg.Theme(true))
		mountTransparentSelectionTheme(nil, true, func(wrapItem func(body func())) {
			outerThemeReader = theme.ThemeReader()
			outerTokenReader = theme.TokensReader()
			wrapItem(func() {
				innerThemeReader = theme.ThemeReader()
				innerTokenReader = theme.TokensReader()
				ui.Box().Key("card-probe").Style(
					s.Width(40), s.Height(40),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						seenCardBg = tk.BgContainer
						return s.Background(tk.BgContainer)
					}),
				)
			})
		})
	}

	tt := newUITester(t, view, 240, 160)
	tt.SetDark(false)
	tt.Frame()

	// Light mode checks: outer scope has transparent chrome & custom Light tokens;
	// inner wrapped item restores real Light theme & custom Light tokens.
	lightTk := customCfg.Tokens(false)
	if th := outerThemeReader.Peek(); th == nil || th.Accent != s.Transparent || th.SurfaceHover != s.Transparent || th.Border != s.Transparent {
		t.Fatalf("light outer theme = %+v, want transparent selection/hover/border chrome", th)
	}
	if tk := outerTokenReader.Peek(); *tk != *lightTk {
		t.Fatalf("light outer scope lost custom token provenance: got Primary=%v BgContainer=%v, want %v %v",
			tk.Primary, tk.BgContainer, lightTk.Primary, lightTk.BgContainer)
	}
	if th := innerThemeReader.Peek(); th == nil || th.Dark || th.Accent != customCfg.Theme(false).Accent {
		t.Fatalf("light inner wrapped theme = %+v, want real Light theme accent", th)
	}
	if tk := innerTokenReader.Peek(); *tk != *lightTk || seenCardBg != lightTk.BgContainer {
		t.Fatalf("light inner card bg = %v, want %v", seenCardBg, lightTk.BgContainer)
	}

	// Live flip Light -> Dark: both scopes follow reactively without remount.
	tt.SetDark(true)
	tt.Frame()
	darkTk := customCfg.Tokens(true)
	if th := outerThemeReader.Peek(); th == nil || !th.Dark || th.Accent != s.Transparent {
		t.Fatalf("dark outer theme = %+v, want dark transparent selection chrome", th)
	}
	if tk := outerTokenReader.Peek(); *tk != *darkTk {
		t.Fatalf("dark outer scope did not flip to custom Dark tokens: got Primary=%v, want %v", tk.Primary, darkTk.Primary)
	}
	if th := innerThemeReader.Peek(); th == nil || !th.Dark || th.Accent != customCfg.Theme(true).Accent {
		t.Fatalf("dark inner wrapped theme = %+v, want real Dark theme accent", th)
	}
	if tk := innerTokenReader.Peek(); *tk != *darkTk || seenCardBg != darkTk.BgContainer {
		t.Fatalf("dark inner card bg = %v, want %v", seenCardBg, darkTk.BgContainer)
	}

	// Live flip Dark -> Light: both scopes flip back cleanly.
	tt.SetDark(false)
	tt.Frame()
	if tk := innerTokenReader.Peek(); *tk != *lightTk || seenCardBg != lightTk.BgContainer {
		t.Fatalf("restored light inner card bg = %v, want %v", seenCardBg, lightTk.BgContainer)
	}

	// Verify both the constructor (used to build every cached pair, enforced by
	// checkCachedDerivedThemePairs) and the custom-theme fallback preserve exact
	// non-stock token provenance via theme.DeriveTheme.
	customGridPair := buildKankanTransparentSelectionThemePair(customCfg)
	for _, dark := range []bool{false, true} {
		derived := kankanTransparentSelectionThemeFor(customCfg.Theme(dark))
		if gotTk := theme.TokensFor(derived); *gotTk != *customCfg.Tokens(dark) {
			t.Fatalf("dark=%v kankanTransparentSelectionThemeFor lost custom provenance: got Primary=%v, want %v",
				dark, gotTk.Primary, customCfg.Tokens(dark).Primary)
		}
		if gotTk := theme.TokensFor(customGridPair.theme(dark)); *gotTk != *customCfg.Tokens(dark) {
			t.Fatalf("dark=%v buildKankanTransparentSelectionThemePair lost custom provenance: got Primary=%v, want %v",
				dark, gotTk.Primary, customCfg.Tokens(dark).Primary)
		}
		if th := kankanTransparentSelectionTheme.theme(dark); th == nil || th.Accent != s.Transparent || th.Dark != dark {
			t.Fatalf("dark=%v cached kankanTransparentSelectionTheme = %+v, want transparent accent & dark=%v", dark, th, dark)
		}
		if th := kankanTransparentSelectionThemeWinZhHant.theme(dark); th == nil || th.Accent != s.Transparent || th.Dark != dark {
			t.Fatalf("dark=%v cached kankanTransparentSelectionThemeWinZhHant = %+v, want transparent accent & dark=%v", dark, th, dark)
		}
	}
}

func TestLobeThemeDerivedPairIdentityAndImmutability(t *testing.T) {
	uiLight := ui.LightTheme()
	uiDark := ui.DarkTheme()
	uiLightSnap := struct{ Accent, InactiveAccent, Selection, Background s.Color }{
		uiLight.Accent, uiLight.InactiveAccent, uiLight.Selection, uiLight.Background,
	}
	uiDarkSnap := struct{ Accent, InactiveAccent, Selection, Background s.Color }{
		uiDark.Accent, uiDark.InactiveAccent, uiDark.Selection, uiDark.Background,
	}

	// Compare every package-level base theme Config (light & dark) against a
	// freshly constructed reference Config so any init()-time mutation of a base
	// *ui.Theme (e.g. overwriting Selection with s.Transparent) is caught.
	refLightTokens := *theme.Light()
	refDarkTokens := *theme.Dark()
	refStockCfg := theme.NewConfig(refLightTokens, refDarkTokens)
	wantBaseSelection := map[bool]s.Color{
		false: refLightTokens.Info.Alpha(0.24),
		true:  refDarkTokens.Info.Alpha(0.38),
	}
	baseConfigs := []struct {
		name     string
		cfg      *theme.Config
		wantFont string
	}{
		{"kankanLobeTheme", kankanLobeTheme, ""},
		{"kankanLobeThemeWinZhHant", kankanLobeThemeWinZhHant, kankanWindowsTraditionalChineseFont},
	}
	for _, bc := range baseConfigs {
		for _, dark := range []bool{false, true} {
			got := bc.cfg.Theme(dark)
			ref := refStockCfg.Theme(dark)
			wantSel := wantBaseSelection[dark]
			if got.Selection == s.Transparent || got.Selection.A == 0 || got.Selection != wantSel {
				t.Fatalf("%s dark=%v: base Selection = %+v, want non-transparent %+v", bc.name, dark, got.Selection, wantSel)
			}
			if got.Accent != ref.Accent || got.InactiveAccent != ref.InactiveAccent ||
				got.Background != ref.Background || got.Text != ref.Text {
				t.Fatalf("%s dark=%v: base theme drifted from fresh reference: got {Accent:%+v InactiveAccent:%+v Background:%+v Text:%+v}, want {Accent:%+v InactiveAccent:%+v Background:%+v Text:%+v}",
					bc.name, dark, got.Accent, got.InactiveAccent, got.Background, got.Text,
					ref.Accent, ref.InactiveAccent, ref.Background, ref.Text)
			}
			if got.Font != bc.wantFont {
				t.Fatalf("%s dark=%v: base Font = %q, want %q", bc.name, dark, got.Font, bc.wantFont)
			}
		}
	}

	// Verify all cached pairs have strictly distinct light vs dark pointers and
	// never alias their base Config's *ui.Theme pointers or ui.LightTheme/DarkTheme.
	cachedPairs := []struct {
		name string
		pair kankanDerivedThemePair
		base *theme.Config
	}{
		{"sidebar-default", kankanSidebarLobeTheme, kankanLobeTheme},
		{"sidebar-win-zh-hant", kankanSidebarLobeThemeWinZhHant, kankanLobeThemeWinZhHant},
		{"transparent-default", kankanTransparentSelectionTheme, kankanLobeTheme},
		{"transparent-win-zh-hant", kankanTransparentSelectionThemeWinZhHant, kankanLobeThemeWinZhHant},
	}
	for _, cp := range cachedPairs {
		if cp.pair.light == nil || cp.pair.dark == nil {
			t.Fatalf("%s: nil derived theme pointer (light=%p dark=%p)", cp.name, cp.pair.light, cp.pair.dark)
		}
		if cp.pair.light == cp.pair.dark {
			t.Fatalf("%s: light and dark derived pointers must be distinct (%p)", cp.name, cp.pair.light)
		}
		for _, dark := range []bool{false, true} {
			got := cp.pair.theme(dark)
			base := cp.base.Theme(dark)
			if got == base {
				t.Fatalf("%s dark=%v: derived theme aliases base *ui.Theme pointer (%p)", cp.name, dark, got)
			}
			if got == uiLight || got == uiDark {
				t.Fatalf("%s dark=%v: derived theme aliases stock ui.LightTheme/DarkTheme pointer (%p)", cp.name, dark, got)
			}
			if got.Dark != dark {
				t.Fatalf("%s dark=%v: got.Dark = %v", cp.name, dark, got.Dark)
			}
			if gotTk := theme.TokensFor(got); *gotTk != *cp.base.Tokens(dark) {
				t.Fatalf("%s dark=%v: lost token provenance (got Primary=%v, want %v)", cp.name, dark, gotTk.Primary, cp.base.Tokens(dark).Primary)
			}
			if got.Font != base.Font {
				t.Fatalf("%s dark=%v: derived Font = %q, want base Font %q", cp.name, dark, got.Font, base.Font)
			}
		}
	}

	// Iterate over every supported locale across both macOS (darwin) and Windows
	// font-selection paths and verify sidebar + transparent-selection derived
	// caches return distinct pointers, preserve base.Font, and never mutate base theme fields.
	locales := []string{
		"zh-Hans", "zh-Hant", "zh-HK", "zh-TW", "en", "ja", "ar",
		"简体中文", "繁體中文", "繁體中文（香港）", "English", "日本語", "العربية",
	}
	for _, goos := range []string{"darwin", "windows"} {
		for _, locale := range locales {
			cfg := kankanLobeTheme
			wantFont := ""
			if shouldUseWindowsTraditionalChineseFont(goos, "", locale) {
				cfg = kankanLobeThemeWinZhHant
				wantFont = kankanWindowsTraditionalChineseFont
			}
			for _, dark := range []bool{false, true} {
				base := cfg.Theme(dark)
				if base.Font != wantFont {
					t.Fatalf("goos=%s locale=%s dark=%v: base.Font = %q, want %q", goos, locale, dark, base.Font, wantFont)
				}
				before := struct{ Accent, InactiveAccent, Selection, Background s.Color }{
					base.Accent, base.InactiveAccent, base.Selection, base.Background,
				}
				sidebar := kankanSidebarThemeFor(base)
				trans := kankanTransparentSelectionThemeFor(base)

				if sidebar == nil || sidebar == base || sidebar == uiLight || sidebar == uiDark {
					t.Fatalf("goos=%s locale=%s dark=%v: sidebar theme (%p) must be distinct from base (%p) and stock themes", goos, locale, dark, sidebar, base)
				}
				if trans == nil || trans == base || trans == uiLight || trans == uiDark {
					t.Fatalf("goos=%s locale=%s dark=%v: transparent theme (%p) must be distinct from base (%p) and stock themes", goos, locale, dark, trans, base)
				}
				if sidebar.Font != base.Font || sidebar.Font != wantFont {
					t.Fatalf("goos=%s locale=%s dark=%v: sidebar.Font = %q, want %q (base=%q)", goos, locale, dark, sidebar.Font, wantFont, base.Font)
				}
				if trans.Font != base.Font || trans.Font != wantFont {
					t.Fatalf("goos=%s locale=%s dark=%v: trans.Font = %q, want %q (base=%q)", goos, locale, dark, trans.Font, wantFont, base.Font)
				}
				if sidebar == trans {
					t.Fatalf("goos=%s locale=%s dark=%v: sidebar and transparent derived themes must be distinct (%p)", goos, locale, dark, sidebar)
				}
				if sidebar.Accent == sidebar.InactiveAccent {
					t.Fatalf("goos=%s locale=%s dark=%v: sidebar Accent (%+v) must differ from InactiveAccent (%+v)", goos, locale, dark, sidebar.Accent, sidebar.InactiveAccent)
				}
				if sidebar.Accent == base.Accent {
					t.Fatalf("goos=%s locale=%s dark=%v: sidebar Accent (%+v) must differ from base Accent (%+v)", goos, locale, dark, sidebar.Accent, base.Accent)
				}
				if trans.Accent != s.Transparent || trans.Accent == base.Accent {
					t.Fatalf("goos=%s locale=%s dark=%v: transparent Accent = %+v (base=%+v), want Transparent", goos, locale, dark, trans.Accent, base.Accent)
				}
				if base.Accent != before.Accent || base.InactiveAccent != before.InactiveAccent ||
					base.Selection != before.Selection || base.Background != before.Background {
					t.Fatalf("goos=%s locale=%s dark=%v: base theme mutated in place: before=%+v after={%+v %+v %+v %+v}",
						goos, locale, dark, before, base.Accent, base.InactiveAccent, base.Selection, base.Background)
				}
			}
		}
	}

	// Build fresh derived pairs on a brand-new theme.Config and verify neither
	// constructor mutates its base Config's light/dark Accent, InactiveAccent,
	// Selection, or Background in place.
	freshCfg := theme.NewConfig(*theme.Light(), *theme.Dark())
	freshLightBefore := struct{ Accent, InactiveAccent, Selection, Background s.Color }{
		freshCfg.Theme(false).Accent, freshCfg.Theme(false).InactiveAccent, freshCfg.Theme(false).Selection, freshCfg.Theme(false).Background,
	}
	freshDarkBefore := struct{ Accent, InactiveAccent, Selection, Background s.Color }{
		freshCfg.Theme(true).Accent, freshCfg.Theme(true).InactiveAccent, freshCfg.Theme(true).Selection, freshCfg.Theme(true).Background,
	}
	freshSidebar := buildKankanSidebarThemePair(freshCfg)
	freshTrans := buildKankanTransparentSelectionThemePair(freshCfg)
	for _, pair := range []kankanDerivedThemePair{freshSidebar, freshTrans} {
		if pair.light == pair.dark ||
			pair.light == freshCfg.Theme(false) || pair.dark == freshCfg.Theme(true) ||
			pair.light == uiLight || pair.dark == uiDark {
			t.Fatalf("fresh derived pair aliased base or stock theme pointer: light=%p dark=%p", pair.light, pair.dark)
		}
	}
	if fl := freshCfg.Theme(false); fl.Accent != freshLightBefore.Accent || fl.InactiveAccent != freshLightBefore.InactiveAccent ||
		fl.Selection != freshLightBefore.Selection || fl.Background != freshLightBefore.Background {
		t.Fatalf("fresh base light theme mutated in place: before=%+v after={%+v %+v %+v %+v}",
			freshLightBefore, fl.Accent, fl.InactiveAccent, fl.Selection, fl.Background)
	}
	if fd := freshCfg.Theme(true); fd.Accent != freshDarkBefore.Accent || fd.InactiveAccent != freshDarkBefore.InactiveAccent ||
		fd.Selection != freshDarkBefore.Selection || fd.Background != freshDarkBefore.Background {
		t.Fatalf("fresh base dark theme mutated in place: before=%+v after={%+v %+v %+v %+v}",
			freshDarkBefore, fd.Accent, fd.InactiveAccent, fd.Selection, fd.Background)
	}
	if uiLight.Accent != uiLightSnap.Accent || uiLight.InactiveAccent != uiLightSnap.InactiveAccent ||
		uiLight.Selection != uiLightSnap.Selection || uiLight.Background != uiLightSnap.Background {
		t.Fatalf("stock ui.LightTheme() mutated in place")
	}
	if uiDark.Accent != uiDarkSnap.Accent || uiDark.InactiveAccent != uiDarkSnap.InactiveAccent ||
		uiDark.Selection != uiDarkSnap.Selection || uiDark.Background != uiDarkSnap.Background {
		t.Fatalf("stock ui.DarkTheme() mutated in place")
	}
}
