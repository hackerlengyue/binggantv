package i18n

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

func TestResolveLanguageAndFallback(t *testing.T) {
	explicitCases := []struct {
		setting string
		want    Lang
	}{
		{"English", LangEn},
		{"en", LangEn},
		{" English ", LangEn},
		{"繁體中文", LangZhHant},
		{"zh-Hant", LangZhHant},
		{"zh-HK", LangZhHant},
		{"zh-TW", LangZhHant},
		{"简体中文", LangZhHans},
		{"zh-Hans", LangZhHans},
		{"zh-CN", LangZhHans},
	}
	for _, tc := range explicitCases {
		if got := ResolveLanguage(tc.setting); got != tc.want {
			t.Errorf("ResolveLanguage(%q) = %q, want %q", tc.setting, got, tc.want)
		}
	}

	envCases := []struct {
		lcAll string
		lang  string
		want  Lang
	}{
		{"en_US.UTF-8", "", LangEn},
		{"", "zh_TW.UTF-8", LangZhHant},
		{"zh_HK.UTF-8", "", LangZhHant},
		{"", "zh_CN.UTF-8", LangZhHans},
		{"C", "", LangZhHans},
	}
	for _, tc := range envCases {
		t.Run("system_"+tc.lcAll+"_"+tc.lang, func(t *testing.T) {
			t.Setenv("LC_ALL", tc.lcAll)
			t.Setenv("LANG", tc.lang)
			if got := ResolveLanguage("跟随系统"); got != tc.want {
				t.Errorf("ResolveLanguage(\"跟随系统\") with LC_ALL=%q LANG=%q = %q, want %q", tc.lcAll, tc.lang, got, tc.want)
			}
		})
	}

	// Desktop launches without LC_ALL/LANG/LC_MESSAGES/LANGUAGE resolve via platform locale.
	for _, tc := range []struct {
		platform string
		want     Lang
	}{
		{"en-US", LangEn},
		{"en_GB", LangEn},
		{"zh-Hant-TW", LangZhHant},
		{"zh-HK", LangZhHant},
		{"zh-Hans-CN", LangZhHans},
		{"", LangZhHans},
	} {
		t.Run("platform_"+tc.platform, func(t *testing.T) {
			t.Setenv("LC_ALL", "")
			t.Setenv("LC_MESSAGES", "")
			t.Setenv("LANGUAGE", "")
			t.Setenv("LANG", "")
			old := detectSystemLocale
			detectSystemLocale = func() string { return tc.platform }
			t.Cleanup(func() { detectSystemLocale = old })
			if got := ResolveLanguage("跟随系统"); got != tc.want {
				t.Errorf("ResolveLanguage(\"跟随系统\") with platform=%q = %q, want %q", tc.platform, got, tc.want)
			}
		})
	}

	if got := T("English", "进度"); got != "Progress" {
		t.Errorf("T(English, 进度) = %q, want %q", got, "Progress")
	}
	if got := T("繁體中文", "进度"); got != "進度" {
		t.Errorf("T(繁體中文, 进度) = %q, want %q", got, "進度")
	}
	if got := T("English", "EPG"); got != "EPG" {
		t.Errorf("T(English, EPG) = %q, want %q", got, "EPG")
	}
	if got := T("繁體中文", "EPG"); got != "EPG" {
		t.Errorf("T(繁體中文, EPG) = %q, want %q", got, "EPG")
	}
	if got := T("English", "__unknown_key__"); got != "__unknown_key__" {
		t.Errorf("T fallback = %q, want original key", got)
	}
}

func TestDictionariesParityAndNonEmpty(t *testing.T) {
	dicts := map[Lang]map[string]string{
		LangEn:     dictEn,
		LangZhHant: dictZhHant,
	}

	allKeys := make(map[string]struct{})
	for lang, dict := range dicts {
		for k, v := range dict {
			if strings.TrimSpace(k) == "" {
				t.Errorf("language %s has empty key", lang)
			}
			if strings.TrimSpace(v) == "" {
				t.Errorf("language %s has empty translation for key %q", lang, k)
			}
			allKeys[k] = struct{}{}
		}
	}

	keys := make([]string, 0, len(allKeys))
	for k := range allKeys {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		if got := T(string(LangZhHans), k); got != k {
			t.Errorf("T(%s, %q) = %q, want %q", LangZhHans, k, got, k)
		}
		for lang, dict := range dicts {
			v, ok := dict[k]
			if !ok {
				t.Errorf("key %q missing from %s dictionary", k, lang)
				continue
			}
			if got := T(string(lang), k); got != v {
				t.Errorf("T(%s, %q) = %q, want %q", lang, k, got, v)
			}
		}
	}
}

func TestAllCodebaseTranslationLiteralsCovered(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "go.mod")); err != nil {
		t.Fatalf("expected go.mod at repo root %q: %v", repoRoot, err)
	}

	fset := token.NewFileSet()
	found := make(map[string][]string) // key -> []"relpath:line"
	totalCallSites := 0

	err = filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "vendor" || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}

		file, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return fmt.Errorf("parse %s: %w", path, parseErr)
		}

		i18nAlias := ""
		for _, imp := range file.Imports {
			impPath, unqErr := strconv.Unquote(imp.Path.Value)
			if unqErr != nil {
				continue
			}
			if strings.HasSuffix(impPath, "/internal/i18n") || impPath == "internal/i18n" {
				if imp.Name != nil {
					i18nAlias = imp.Name.Name
				} else {
					i18nAlias = "i18n"
				}
				break
			}
		}
		if i18nAlias == "" {
			return nil
		}

		// Collect local helper identifiers that delegate to i18n.T (e.g. tr, tLang).
		wrappers := map[string]bool{
			"tr":    true,
			"tLang": true,
		}
		ast.Inspect(file, func(n ast.Node) bool {
			assign, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for i, rhs := range assign.Rhs {
				if i >= len(assign.Lhs) {
					break
				}
				ident, ok := assign.Lhs[i].(*ast.Ident)
				if !ok {
					continue
				}
				fnLit, ok := rhs.(*ast.FuncLit)
				if !ok {
					continue
				}
				if callsI18nT(fnLit.Body, i18nAlias) {
					wrappers[ident.Name] = true
				}
			}
			return true
		})

		relPath, _ := filepath.Rel(repoRoot, path)
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var litArg ast.Expr
			switch fn := call.Fun.(type) {
			case *ast.Ident:
				if wrappers[fn.Name] && len(call.Args) == 1 {
					litArg = call.Args[0]
				}
			case *ast.SelectorExpr:
				if pkgIdent, ok := fn.X.(*ast.Ident); ok && pkgIdent.Name == i18nAlias && fn.Sel.Name == "T" && len(call.Args) == 2 {
					litArg = call.Args[1]
				}
			}
			basicLit, ok := litArg.(*ast.BasicLit)
			if !ok || basicLit.Kind != token.STRING {
				return true
			}
			key, unqErr := strconv.Unquote(basicLit.Value)
			if unqErr != nil {
				t.Errorf("%s:%d: unquote %s: %v", relPath, fset.Position(basicLit.Pos()).Line, basicLit.Value, unqErr)
				return true
			}
			loc := fmt.Sprintf("%s:%d", filepath.ToSlash(relPath), fset.Position(call.Pos()).Line)
			found[key] = append(found[key], loc)
			totalCallSites++
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("scan codebase for translation calls: %v", err)
	}

	if totalCallSites == 0 || len(found) == 0 {
		t.Fatalf("expected to discover translation literals across codebase, got %d call sites / %d unique keys", totalCallSites, len(found))
	}

	keys := make([]string, 0, len(found))
	for k := range found {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	dicts := []struct {
		lang Lang
		dict map[string]string
	}{
		{LangEn, dictEn},
		{LangZhHant, dictZhHant},
	}

	for _, key := range keys {
		locs := strings.Join(found[key], ", ")
		if strings.TrimSpace(key) == "" {
			t.Errorf("empty translation literal at %s", locs)
			continue
		}
		if got := T(string(LangZhHans), key); strings.TrimSpace(got) == "" {
			t.Errorf("key %q (%s) returned empty %s translation", key, locs, LangZhHans)
		}
		for _, entry := range dicts {
			val, ok := entry.dict[key]
			if !ok {
				t.Errorf("key %q (%s) missing from %s dictionary", key, locs, entry.lang)
				continue
			}
			if strings.TrimSpace(val) == "" {
				t.Errorf("key %q (%s) has empty %s translation", key, locs, entry.lang)
				continue
			}
			if got := T(string(entry.lang), key); got != val {
				t.Errorf("T(%s, %q) = %q, want %q (%s)", entry.lang, key, got, val, locs)
			}
		}
	}
}

func callsI18nT(body *ast.BlockStmt, i18nAlias string) bool {
	if body == nil {
		return false
	}
	matched := false
	ast.Inspect(body, func(n ast.Node) bool {
		if matched {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if pkgIdent, ok := sel.X.(*ast.Ident); ok && pkgIdent.Name == i18nAlias && sel.Sel.Name == "T" {
			matched = true
			return false
		}
		return true
	})
	return matched
}
