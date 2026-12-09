package theme_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// The Lobe components read the theme around them through the theme package's
// scope API: theme.Style, theme.TokensReader and theme.ThemeReader while a
// view is made, and theme.TokensFor(p.Theme()) in Draw code. The guards below
// keep them from going back to latching ui.Context.Theme with theme.Of and
// theme.TokensOf, from posting theme probes of their own, and from keeping
// windows in package state.

const (
	themePkgPath   = "github.com/lobehub/lobe-mygo/pkg/theme"
	overlayPkgPath = "github.com/lobehub/lobe-mygo/pkg/overlay"
	uiPkgPath      = "github.com/egoist/mygo/ui"
)

type checkedPkg struct {
	importPath string
	relDir     string
	fset       *token.FileSet
	files      []*ast.File
	pkg        *types.Package
	info       *types.Info
}

type listPkg struct {
	ImportPath string
	Dir        string
	GoFiles    []string
	Export     string
	ImportMap  map[string]string
	DepOnly    bool
}

type mappedImporter struct {
	base      types.Importer
	importMap map[string]string
}

func (m mappedImporter) Import(path string) (*types.Package, error) {
	if mapped, ok := m.importMap[path]; ok {
		path = mapped
	}
	return m.base.Import(path)
}

var (
	loadOnce    sync.Once
	loadedPkgs  []checkedPkg
	loadedExps  map[string]string
	loadedErr   error
)

func loadModulePkgs(t *testing.T) ([]checkedPkg, map[string]string) {
	t.Helper()
	loadOnce.Do(func() {
		loadedPkgs, loadedExps, loadedErr = loadModulePkgsUncached()
	})
	if loadedErr != nil {
		t.Fatal(loadedErr)
	}
	return loadedPkgs, loadedExps
}

func loadModulePkgsUncached() ([]checkedPkg, map[string]string, error) {
	root, err := filepath.Abs("../..")
	if err != nil {
		return nil, nil, err
	}
	cmd := exec.Command("go", "list", "-export", "-json", "-deps", "./pkg/...")
	cmd.Dir = root
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, nil, fmt.Errorf("go list -export ./pkg/...: %w\n%s", err, stderr.String())
	}

	exports := map[string]string{}
	var targets []listPkg
	dec := json.NewDecoder(&stdout)
	for {
		var p listPkg
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			return nil, nil, fmt.Errorf("decode go list output: %w", err)
		}
		if p.Export != "" {
			exports[p.ImportPath] = p.Export
		}
		if !p.DepOnly {
			targets = append(targets, p)
		}
	}
	if len(targets) == 0 {
		return nil, nil, fmt.Errorf("found no packages under ./pkg/...")
	}

	fset := token.NewFileSet()
	baseImp := newExportImporter(fset, exports)

	var pkgs []checkedPkg
	for _, tp := range targets {
		var files []*ast.File
		for _, name := range tp.GoFiles {
			f, err := parser.ParseFile(fset, filepath.Join(tp.Dir, name), nil, 0)
			if err != nil {
				return nil, nil, err
			}
			files = append(files, f)
		}
		info := newTypesInfo()
		cfg := types.Config{
			Importer: mappedImporter{base: baseImp, importMap: tp.ImportMap},
		}
		pkg, err := cfg.Check(tp.ImportPath, fset, files, info)
		if err != nil {
			return nil, nil, fmt.Errorf("type-check %s: %w", tp.ImportPath, err)
		}
		rel, err := filepath.Rel(root, tp.Dir)
		if err != nil {
			return nil, nil, err
		}
		pkgs = append(pkgs, checkedPkg{
			importPath: tp.ImportPath,
			relDir:     filepath.ToSlash(rel),
			fset:       fset,
			files:      files,
			pkg:        pkg,
			info:       info,
		})
	}
	return pkgs, exports, nil
}

func newExportImporter(fset *token.FileSet, exports map[string]string) types.Importer {
	return importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		file, ok := exports[path]
		if !ok || file == "" {
			return nil, fmt.Errorf("no export data for %q", path)
		}
		return os.Open(file)
	})
}

func newTypesInfo() *types.Info {
	return &types.Info{
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
}

func checkNoContextThemeLatch(cp checkedPkg) []string {
	var errs []string
	for _, f := range cp.files {
		ast.Inspect(f, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			fn, ok := cp.info.Uses[id].(*types.Func)
			if !ok || fn.Pkg() == nil || fn.Pkg().Path() != themePkgPath {
				return true
			}
			sig, ok := fn.Type().(*types.Signature)
			if !ok || sig.Recv() != nil {
				return true
			}
			switch fn.Name() {
			case "Of", "TokensOf":
				errs = append(errs, fmt.Sprintf("%s: theme.%s latches the context's theme; use theme.Style, theme.TokensReader, or theme.ThemeReader",
					cp.fset.Position(id.Pos()), fn.Name()))
			}
			return true
		})
	}
	return errs
}

func checkNoOverlayThemeProbes(cp checkedPkg) []string {
	var errs []string
	for _, f := range cp.files {
		ast.Inspect(f, func(n ast.Node) bool {
			selExpr, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			sel := cp.info.Selections[selExpr]
			if sel == nil || !isUIContextPost(sel.Obj()) {
				return true
			}
			errs = append(errs, fmt.Sprintf("%s: overlay references (*ui.Context).Post; read the theme around the component with theme.ThemeReader or theme.TokensReader instead",
				cp.fset.Position(selExpr.Pos())))
			return true
		})
	}
	return errs
}

func isUIContextPost(obj types.Object) bool {
	fn, ok := obj.(*types.Func)
	if !ok || fn.Name() != "Post" {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return false
	}
	recv := types.Unalias(sig.Recv().Type())
	if ptr, ok := recv.(*types.Pointer); ok {
		recv = ptr.Elem()
	}
	return isUIContextType(recv)
}

func isUIContextType(t types.Type) bool {
	t = types.Unalias(t)
	named, ok := t.(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	return obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == uiPkgPath && obj.Name() == "Context"
}

func isWeakPointerType(t types.Type) bool {
	t = types.Unalias(t)
	named, ok := t.(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	return obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == "weak" && obj.Name() == "Pointer"
}

// retainsUIContext reports whether a value of type t can store a strong
// ui.Context or *ui.Context reference. weak.Pointer and func signatures do not
// retain a context by type alone.
func retainsUIContext(t types.Type, seen map[types.Type]bool) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if isWeakPointerType(t) {
		return false
	}
	if isUIContextType(t) {
		return true
	}
	if seen[t] {
		return false
	}
	seen[t] = true

	switch x := t.(type) {
	case *types.Named:
		return retainsUIContext(x.Underlying(), seen)
	case *types.Pointer:
		return retainsUIContext(x.Elem(), seen)
	case *types.Slice:
		return retainsUIContext(x.Elem(), seen)
	case *types.Array:
		return retainsUIContext(x.Elem(), seen)
	case *types.Map:
		return retainsUIContext(x.Key(), seen) || retainsUIContext(x.Elem(), seen)
	case *types.Chan:
		return retainsUIContext(x.Elem(), seen)
	case *types.Struct:
		for i := 0; i < x.NumFields(); i++ {
			if retainsUIContext(x.Field(i).Type(), seen) {
				return true
			}
		}
		return false
	case *types.Signature:
		return false
	default:
		return false
	}
}

func checkNoStrongContextGlobals(cp checkedPkg) []string {
	scope := cp.pkg.Scope()
	names := scope.Names()
	sort.Strings(names)
	var errs []string
	for _, name := range names {
		v, ok := scope.Lookup(name).(*types.Var)
		if !ok {
			continue
		}
		if retainsUIContext(v.Type(), map[types.Type]bool{}) {
			errs = append(errs, fmt.Sprintf("%s: package-level var %s (%s) retains a strong *ui.Context; hold windows weakly and drop them on cleanup",
				cp.fset.Position(v.Pos()), v.Name(), v.Type()))
		}
	}
	return errs
}

func TestComponentsDoNotLatchTheContextTheme(t *testing.T) {
	pkgs, _ := loadModulePkgs(t)
	for _, cp := range pkgs {
		if cp.importPath == themePkgPath {
			continue
		}
		for _, msg := range checkNoContextThemeLatch(cp) {
			t.Error(msg)
		}
	}
}

func TestOverlayPostsNoThemeProbes(t *testing.T) {
	pkgs, _ := loadModulePkgs(t)
	for _, cp := range pkgs {
		if cp.importPath != overlayPkgPath && !strings.HasPrefix(cp.relDir, "pkg/overlay/") {
			continue
		}
		for _, msg := range checkNoOverlayThemeProbes(cp) {
			t.Error(msg)
		}
	}
}

func TestNoPackageLevelStrongContextMaps(t *testing.T) {
	pkgs, _ := loadModulePkgs(t)
	for _, cp := range pkgs {
		if cp.importPath != themePkgPath && cp.importPath != overlayPkgPath &&
			!strings.HasPrefix(cp.relDir, "pkg/theme/") && !strings.HasPrefix(cp.relDir, "pkg/overlay/") {
			continue
		}
		for _, msg := range checkNoStrongContextGlobals(cp) {
			t.Error(msg)
		}
	}
}

func checkFixture(t *testing.T, importPath, src string) checkedPkg {
	t.Helper()
	_, exports := loadModulePkgs(t)
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "fixture.go", src, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	info := newTypesInfo()
	cfg := types.Config{Importer: newExportImporter(fset, exports)}
	pkg, err := cfg.Check(importPath, fset, []*ast.File{f}, info)
	if err != nil {
		t.Fatalf("type-check fixture: %v", err)
	}
	return checkedPkg{
		importPath: importPath,
		fset:       fset,
		files:      []*ast.File{f},
		pkg:        pkg,
		info:       info,
	}
}

func TestGuardThemeLatchSelfChecks(t *testing.T) {
	cases := []struct {
		name    string
		src     string
		wantErr bool
	}{
		{
			name: "direct Of call",
			src: `package p
import "github.com/lobehub/lobe-mygo/pkg/theme"
func f() { _ = theme.Of() }`,
			wantErr: true,
		},
		{
			name: "indirect TokensOf value",
			src: `package p
import (
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)
func f(c *ui.Context) {
	fn := theme.TokensOf
	_ = fn(c)
}`,
			wantErr: true,
		},
		{
			name: "dot import Light only is allowed",
			src: `package p
import . "github.com/lobehub/lobe-mygo/pkg/theme"
func f() { _ = Light() }`,
			wantErr: false,
		},
		{
			name: "dot import TokensOf is caught",
			src: `package p
import (
	"github.com/egoist/mygo/ui"
	. "github.com/lobehub/lobe-mygo/pkg/theme"
)
func f(c *ui.Context) { _ = TokensOf(c) }`,
			wantErr: true,
		},
		{
			name: "shadowed local variable named theme with Of method is allowed",
			src: `package p
import "github.com/lobehub/lobe-mygo/pkg/theme"
type local struct{}
func (local) Of() int { return 1 }
func f() {
	_ = theme.Light()
	theme := local{}
	_ = theme.Of()
}`,
			wantErr: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp := checkFixture(t, "example.com/fixture/p", tc.src)
			errs := checkNoContextThemeLatch(cp)
			if tc.wantErr && len(errs) == 0 {
				t.Fatalf("expected guard violation, got none")
			}
			if !tc.wantErr && len(errs) > 0 {
				t.Fatalf("expected no guard violation, got: %v", errs)
			}
		})
	}
}

func TestGuardOverlayPostSelfChecks(t *testing.T) {
	cases := []struct {
		name    string
		src     string
		wantErr bool
	}{
		{
			name: "direct c.Post call",
			src: `package overlay
import "github.com/egoist/mygo/ui"
func f(c *ui.Context) { c.Post(func() {}) }`,
			wantErr: true,
		},
		{
			name: "indirect method value c.Post",
			src: `package overlay
import "github.com/egoist/mygo/ui"
func f(c *ui.Context) {
	post := c.Post
	post(func() {})
}`,
			wantErr: true,
		},
		{
			name: "method expression (*ui.Context).Post",
			src: `package overlay
import "github.com/egoist/mygo/ui"
func f(c *ui.Context) {
	fn := (*ui.Context).Post
	fn(c, func() {})
}`,
			wantErr: true,
		},
		{
			name: "unrelated Post method is allowed",
			src: `package overlay
type poster struct{}
func (poster) Post(func()) {}
func f(p poster) { p.Post(func() {}) }`,
			wantErr: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp := checkFixture(t, overlayPkgPath, tc.src)
			errs := checkNoOverlayThemeProbes(cp)
			if tc.wantErr && len(errs) == 0 {
				t.Fatalf("expected guard violation, got none")
			}
			if !tc.wantErr && len(errs) > 0 {
				t.Fatalf("expected no guard violation, got: %v", errs)
			}
		})
	}
}

func TestGuardStrongContextGlobalSelfChecks(t *testing.T) {
	cases := []struct {
		name    string
		src     string
		wantErr bool
	}{
		{
			name: "map inside anonymous package-level struct",
			src: `package p
import "github.com/egoist/mygo/ui"
var state = struct{ m map[*ui.Context]int }{}`,
			wantErr: true,
		},
		{
			name: "map inside named package-level struct",
			src: `package p
import "github.com/egoist/mygo/ui"
type holder struct{ m map[string]*ui.Context }
var state holder`,
			wantErr: true,
		},
		{
			name: "make(namedMap) package-level var",
			src: `package p
import "github.com/egoist/mygo/ui"
type namedMap map[*ui.Context]int
var state = make(namedMap)`,
			wantErr: true,
		},
		{
			name: "callback map map[string]func(*ui.Context) is allowed",
			src: `package p
import "github.com/egoist/mygo/ui"
var callbacks = map[string]func(*ui.Context){}`,
			wantErr: false,
		},
		{
			name: "weak.Pointer[ui.Context] in package-level struct is allowed",
			src: `package p
import (
	"weak"
	"github.com/egoist/mygo/ui"
)
type entry struct{ c weak.Pointer[ui.Context] }
var registry struct{ entries []*entry }`,
			wantErr: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp := checkFixture(t, "example.com/fixture/p", tc.src)
			errs := checkNoStrongContextGlobals(cp)
			if tc.wantErr && len(errs) == 0 {
				t.Fatalf("expected guard violation, got none")
			}
			if !tc.wantErr && len(errs) > 0 {
				t.Fatalf("expected no guard violation, got: %v", errs)
			}
		})
	}
}
