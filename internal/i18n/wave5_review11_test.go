package i18n

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// TestReview11BidiPathIsolation pins Review #11 finding 1: a RTL directory name
// must not split a displayed basename such as "2026.json", and the isolation
// helper must stay compatible with the Arabic backup notice template.
func TestReview11BidiPathIsolation(t *testing.T) {
	stripBidiControls := func(s string) string {
		return strings.Map(func(r rune) rune {
			if r >= 0x2066 && r <= 0x2069 {
				return -1
			}
			return r
		}, s)
	}
	assertBalancedIsolates := func(t *testing.T, s string) {
		t.Helper()
		depth := 0
		for _, r := range s {
			switch r {
			case 0x2066, 0x2067, 0x2068:
				depth++
			case 0x2069:
				depth--
				if depth < 0 {
					t.Fatalf("unbalanced bidi isolate sequence %q: PDI without matching isolate", s)
				}
			}
		}
		if depth != 0 {
			t.Fatalf("unbalanced bidi isolate sequence %q: %d unclosed isolate(s)", s, depth)
		}
	}

	if got := IsolateDisplayPath(""); got != "" {
		t.Fatalf("IsolateDisplayPath(\"\") = %q, want empty", got)
	}

	cases := []struct {
		path        string
		mustContain []string
	}{
		{"/نسخ/2026.json", []string{"\u2068نسخ\u2069", "\u20682026.json\u2069"}},
		{`C:\نسخ\2026.json`, []string{"\u2068نسخ\u2069", "\u20682026.json\u2069"}},
		{"/Users/time/backup.json", []string{"\u2068Users\u2069", "\u2068time\u2069", "\u2068backup.json\u2069"}},
		{`C:\Users\中文\2026.json`, []string{"\u2068C:\u2069", "\u2068Users\u2069", "\u2068中文\u2069", "\u20682026.json\u2069"}},
	}
	for _, tc := range cases {
		got := IsolateDisplayPath(tc.path)
		if !strings.HasPrefix(got, "\u2066") || !strings.HasSuffix(got, "\u2069") {
			t.Errorf("IsolateDisplayPath(%q) = %q, want an outer LRI/PDI wrapper", tc.path, got)
		}
		if stripped := stripBidiControls(got); stripped != tc.path {
			t.Errorf("IsolateDisplayPath(%q) changed the underlying path to %q after removing bidi controls", tc.path, stripped)
		}
		for _, want := range tc.mustContain {
			if !strings.Contains(got, want) {
				t.Errorf("IsolateDisplayPath(%q) = %q, missing component isolate %q", tc.path, got, want)
			}
		}
		assertBalancedIsolates(t, got)
	}

	if got := IsolateDisplayPath("/"); got != "\u2066/\u2069" {
		t.Errorf("IsolateDisplayPath(%q) = %q, want %q", "/", got, "\u2066/\u2069")
	}

	// The backup notice already wraps %s in LRI/PDI; the helper's outer isolate
	// must nest legally and keep the path components intact.
	notice := TForLang(LangAr, "已导出备份到 %s")
	if !strings.Contains(notice, "\u2066%s\u2069") {
		t.Fatalf("Arabic backup notice %q no longer wraps the path in LRI/PDI", notice)
	}
	for _, path := range []string{"/نسخ/2026.json", `C:\نسخ\2026.json`, "/Users/time/backup.json"} {
		formatted := fmt.Sprintf(notice, IsolateDisplayPath(path))
		assertBalancedIsolates(t, formatted)
		if !strings.Contains(formatted, "\u20682026.json\u2069") && !strings.Contains(formatted, "\u2068backup.json\u2069") {
			t.Errorf("formatted Arabic backup notice %q lost the isolated basename for %q", formatted, path)
		}
	}

	fribidiPath, lookErr := exec.LookPath("fribidi")
	if lookErr != nil {
		t.Log("fribidi not on PATH; skipping visual bidi check")
		return
	}
	runFriBidi := func(t *testing.T, input string) string {
		t.Helper()
		cmd := exec.Command(fribidiPath, "--rtl", "--clean", "--nobreak", "--nopad")
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("fribidi failed: %v (%q)", err, string(out))
		}
		return string(out)
	}
	for _, path := range []string{"/نسخ/2026.json", `C:\نسخ\2026.json`} {
		formatted := fmt.Sprintf(notice, IsolateDisplayPath(path))
		visual := runFriBidi(t, formatted)
		if !strings.Contains(visual, "2026.json") {
			t.Errorf("fribidi visual output %q split the basename of %q away from .json", visual, path)
		}
		if strings.Contains(visual, "/2026/") || strings.Contains(visual, `\2026\`) {
			t.Errorf("fribidi visual output %q renders the directory and basename out of order for %q", visual, path)
		}
	}
}

// Review11TranslationScan parses one translation-scanner fixture and returns the
// discovered keys plus scan diagnostics.
func review11TranslationScan(t *testing.T, name, src string) (map[string][]string, []string) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	typeCheckTestFixture(t, fset, "sample", []*ast.File{file}, false)
	pkgBindings := make(map[string]pkgBindingDecl)
	collectPkgFileBindings(file, pkgBindings)
	found, _, scanErrs := scanTranslationKeysInFile(fset, file, name, pkgBindings)
	return found, scanErrs
}

// review11DuplicateScan parses one duplicate-key-scanner fixture and returns the
// reported duplicates.
func review11DuplicateScan(t *testing.T, name, src string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	typeCheckTestFixture(t, fset, "i18n", []*ast.File{file}, true)
	_, dups := scanDuplicateSourceDictionaryKeys(fset, []struct {
		name string
		file *ast.File
	}{{name: name, file: file}})
	return dups
}

func review11WantKeys(t *testing.T, found map[string][]string, want []string, unwanted []string) {
	t.Helper()
	for _, k := range want {
		if len(found[k]) == 0 {
			t.Errorf("expected key %q to be recorded, got %v", k, found)
		}
	}
	for _, k := range unwanted {
		if len(found[k]) > 0 {
			t.Errorf("expected key %q NOT to be recorded, got %v", k, found[k])
		}
	}
}

func TestReview11Regressions(t *testing.T) {
	t.Run("NestedFunctionStartsEmptyDeferStack", func(t *testing.T) {
		const src = `package sample

import "binggantv/internal/i18n"

func nestedDefer(lang string) string {
	k := "defer-nested-old-key"
	defer func() { k = "defer-nested-new-key" }()
	func() {}()
	return i18n.T(lang, k)
}
`
		found, scanErrs := review11TranslationScan(t, "nested_defer.go", src)
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		review11WantKeys(t, found, []string{"defer-nested-old-key"}, []string{"defer-nested-new-key"})
	})

	t.Run("DeferredFunctionValueKeepsBranchCalleeAndArgs", func(t *testing.T) {
		const src = `package sample

import "binggantv/internal/i18n"

func branchDeferValue(lang string, cond bool) string {
	f := func(s string) string { return i18n.T(lang, s) }
	k := "defer-branch-scan-key"
	if cond {
		f = func(s string) string { return s }
		k = "defer-branch-ignored-key"
	}
	defer f(k)
	return ""
}
`
		found, scanErrs := review11TranslationScan(t, "branch_defer_value.go", src)
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		review11WantKeys(t, found, []string{"defer-branch-scan-key"}, []string{"defer-branch-ignored-key"})
	})

	t.Run("DeferSiteKeepsLaterLoopRegistrations", func(t *testing.T) {
		const src = `package sample

import "binggantv/internal/i18n"

func loopDefer(lang string) string {
	k := "defer-loop-first-key"
	for i := 0; i < 2; i++ {
		defer func(s string) { _ = i18n.T(lang, s) }(k)
		k = "defer-loop-second-key"
	}
	return ""
}
`
		found, scanErrs := review11TranslationScan(t, "loop_defer.go", src)
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		review11WantKeys(t, found, []string{"defer-loop-first-key", "defer-loop-second-key"}, nil)
	})

	t.Run("DeferArgumentSideEffectsApplyToLivePath", func(t *testing.T) {
		const src = `package sample

import "binggantv/internal/i18n"

func sideEffectDefer(lang string) string {
	k := "defer-side-old-key"
	defer func(int) {}(func() int { k = "defer-side-new-key"; return 0 }())
	return i18n.T(lang, k)
}
`
		found, scanErrs := review11TranslationScan(t, "side_effect_defer.go", src)
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		review11WantKeys(t, found, []string{"defer-side-new-key"}, []string{"defer-side-old-key"})
	})

	t.Run("TupleAssignmentResolvesReceiverTypes", func(t *testing.T) {
		const src = `package sample

import "binggantv/internal/i18n"

type widget struct{}

func (widget) tr(s string) string { return i18n.T("en", s) }

func makeWidget() (widget, error) { return widget{}, nil }

func tupleAssign() string {
	w, err := makeWidget()
	if err != nil {
		return ""
	}
	return w.tr("tuple-receiver-key")
}
`
		found, scanErrs := review11TranslationScan(t, "tuple_assign.go", src)
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		review11WantKeys(t, found, []string{"tuple-receiver-key"}, nil)
	})

	t.Run("LocalFactoryShadowsPackageResultType", func(t *testing.T) {
		const src = `package sample

import "binggantv/internal/i18n"

type widget struct{}

func (widget) tr(s string) string { return i18n.T("en", s) }

type plain struct{}

func (plain) tr(s string) string { return s }

func makeWidget() widget { return widget{} }

func localFactory() string {
	makeWidget := func() plain { return plain{} }
	return makeWidget().tr("shadowed-factory-key")
}
`
		found, scanErrs := review11TranslationScan(t, "local_factory.go", src)
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		review11WantKeys(t, found, nil, []string{"shadowed-factory-key"})
	})

	t.Run("TypeAliasKeepsTranslatingMethods", func(t *testing.T) {
		const src = `package sample

import "binggantv/internal/i18n"

type widget struct{}

func (widget) tr(s string) string { return i18n.T("en", s) }

type alias = widget

func aliasUse(w alias) {
	_ = w.tr("alias-receiver-key")
}
`
		found, scanErrs := review11TranslationScan(t, "alias_receiver.go", src)
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		review11WantKeys(t, found, []string{"alias-receiver-key"}, nil)
	})

	t.Run("SupportedPlatformPairsAvoidDarwin386", func(t *testing.T) {
		fset := token.NewFileSet()
		const srcDarwin = `//go:build darwin

package sample

import "binggantv/internal/i18n"

func platformWrap(s string) string { return i18n.T("en", s) }
`
		const srcOther = `//go:build !darwin

package sample

func platformWrap(s string) string { return s }
`
		const srcCaller = `//go:build 386

package sample

func platformCall386() string { return platformWrap("unsupported-darwin-386-key") }
`
		fDarwin, err := parser.ParseFile(fset, "platform_darwin.go", srcDarwin, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse darwin wrapper: %v", err)
		}
		fOther, err := parser.ParseFile(fset, "platform_other.go", srcOther, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse other wrapper: %v", err)
		}
		fCaller, err := parser.ParseFile(fset, "platform_call_386.go", srcCaller, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse 386 caller: %v", err)
		}
		found, _, scanErrs := scanTranslationKeysInPackageFiles(fset, []parsedGoFile{
			{relPath: "platform_darwin.go", file: fDarwin, constraint: parseFileBuildConstraint(fDarwin, "platform_darwin.go")},
			{relPath: "platform_other.go", file: fOther, constraint: parseFileBuildConstraint(fOther, "platform_other.go")},
			{relPath: "platform_call_386.go", file: fCaller, constraint: parseFileBuildConstraint(fCaller, "platform_call_386.go")},
		})
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		review11WantKeys(t, found, nil, []string{"unsupported-darwin-386-key"})
	})

	t.Run("EquivalentBuildConstraintsShareOneSubset", func(t *testing.T) {
		fset := token.NewFileSet()
		const conjunction = "//go:build c01 && c02 && c03 && c04 && c05 && c06 && c07 && c08 && c09 && c10 && c11\n\npackage sample\n\n"
		var files []parsedGoFile
		for i := 0; i < 9; i++ {
			src := conjunction +
				"import \"binggantv/internal/i18n\"\n\n" +
				fmt.Sprintf("func wrap%d(s string) string { return i18n.T(\"en\", s) }\n", i)
			name := fmt.Sprintf("same_tags_%d.go", i)
			f, err := parser.ParseFile(fset, name, src, parser.ParseComments)
			if err != nil {
				t.Fatalf("parse %s: %v", name, err)
			}
			files = append(files, parsedGoFile{relPath: name, file: f, constraint: parseFileBuildConstraint(f, name)})
		}
		caller := conjunction + "func callAll() string {\n\treturn wrap0(\"same-tag-key\") + wrap1(\"same-tag-key\") + wrap2(\"same-tag-key\") + wrap3(\"same-tag-key\") + wrap4(\"same-tag-key\") + wrap5(\"same-tag-key\") + wrap6(\"same-tag-key\") + wrap7(\"same-tag-key\") + wrap8(\"same-tag-key\")\n}\n"
		fCaller, err := parser.ParseFile(fset, "same_tags_caller.go", caller, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse caller: %v", err)
		}
		files = append(files, parsedGoFile{relPath: "same_tags_caller.go", file: fCaller, constraint: parseFileBuildConstraint(fCaller, "same_tags_caller.go")})

		found, _, scanErrs := scanTranslationKeysInPackageFiles(fset, files)
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		review11WantKeys(t, found, []string{"same-tag-key"}, nil)
	})

	t.Run("FormatParityKeepsStarOwnership", func(t *testing.T) {
		a, errA := parseFormatArgSpec("%[1]*[3]s %[2]*[4]s")
		b, errB := parseFormatArgSpec("%[1]*[4]s %[2]*[3]s")
		reordered, errC := parseFormatArgSpec("%[2]*[4]s %[1]*[3]s")
		if errA != nil || errB != nil || errC != nil {
			t.Fatalf("unexpected parse errors: %v / %v / %v", errA, errB, errC)
		}
		if slices.Equal(a, b) {
			t.Fatalf("star ownership mismatch collapsed to one signature: %v", a)
		}
		if !slices.Equal(a, reordered) {
			t.Fatalf("reordering intact directives changed the signature: %v vs %v", a, reordered)
		}
		first := fmt.Sprintf("%[1]*[3]s %[2]*[4]s", 2, 3, "ab", "cd")
		second := fmt.Sprintf("%[1]*[4]s %[2]*[3]s", 2, 3, "ab", "cd")
		if strings.Contains(first, "%!") || strings.Contains(second, "%!") {
			t.Fatalf("fixture formats are not valid for Go fmt: %q / %q", first, second)
		}
		if first == second {
			t.Fatalf("expected the two star-ownership formats to render differently, both were %q", first)
		}
	})

	t.Run("DeferredMapArgumentReadsExitContents", func(t *testing.T) {
		const src = `package i18n

var dictEn = map[string]string{
	"defer-map-late-key": "orig",
}

func init() {
	frag := map[string]string{}
	defer func(m map[string]string) { mergeInto(dictEn, m) }(frag)
	alias := frag
	alias["defer-map-late-key"] = "late"
}
`
		dups := review11DuplicateScan(t, "dup_defer_map.go", src)
		if !strings.Contains(strings.Join(dups, "\n"), "defer-map-late-key") {
			t.Errorf("expected the deferred map argument to observe the alias write, got %v", dups)
		}
	})

	t.Run("IIFECapturedAliasWriteReachesCaller", func(t *testing.T) {
		const src = `package i18n

var dictEn = map[string]string{
	"iife-alias-key": "orig",
}

func init() {
	frag := map[string]string{}
	func() {
		alias := frag
		alias["iife-alias-key"] = "new"
	}()
	mergeInto(dictEn, frag)
}
`
		dups := review11DuplicateScan(t, "dup_iife_alias.go", src)
		if !strings.Contains(strings.Join(dups, "\n"), "iife-alias-key") {
			t.Errorf("expected the IIFE alias write to reach the caller map, got %v", dups)
		}
	})

	t.Run("NamedMapTypeMakeGetsAllocationIdentity", func(t *testing.T) {
		const src = `package i18n

var dictEn = map[string]string{
	"named-map-key": "orig",
}

type fragment map[string]string

func init() {
	frag := make(fragment)
	alias := frag
	alias["named-map-key"] = "new"
	mergeInto(dictEn, frag)
}
`
		dups := review11DuplicateScan(t, "dup_named_map.go", src)
		if !strings.Contains(strings.Join(dups, "\n"), "named-map-key") {
			t.Errorf("expected make(fragment) to track alias writes, got %v", dups)
		}
	})

	t.Run("BranchJoinKeepsDestinationCorrelation", func(t *testing.T) {
		const src = `package i18n

var dictEn = map[string]string{
	"branch-invent-key": "orig",
}

func pick() bool { return false }

func branchJoin() {
	dst := dictEn
	frag := map[string]string{}
	if pick() {
		frag["branch-invent-key"] = "then"
		dst = make(map[string]string)
	}
	mergeInto(dst, frag)
}
`
		dups := review11DuplicateScan(t, "dup_branch_join.go", src)
		if strings.Contains(strings.Join(dups, "\n"), "branch-invent-key") {
			t.Errorf("a write from a branch where dst was redirected must not be attributed to dictEn, got %v", dups)
		}
	})

	t.Run("BranchDeferOnlySeesItsRegistrationPath", func(t *testing.T) {
		const src = `package i18n

var dictEn = map[string]string{
	"branch-defer-other-key": "orig",
}

func pick() bool { return false }

func branchDefer() {
	k := "branch-defer-safe-key"
	if pick() {
		defer func() { dictEn[k] = "new" }()
	} else {
		k = "branch-defer-other-key"
	}
}
`
		dups := review11DuplicateScan(t, "dup_branch_defer.go", src)
		if strings.Contains(strings.Join(dups, "\n"), "branch-defer-other-key") {
			t.Errorf("a defer registered in one arm must not read the other arm's value, got %v", dups)
		}
	})

	t.Run("MapParameterReassignmentDoesNotLeakWrites", func(t *testing.T) {
		const src = `package i18n

var dictEn = map[string]string{
	"param-reassign-key": "orig",
}

func replaceMap(m map[string]string) {
	m = make(map[string]string)
	m["param-reassign-key"] = "new"
}

func init() {
	frag := map[string]string{}
	replaceMap(frag)
	mergeInto(dictEn, frag)
}
`
		dups := review11DuplicateScan(t, "dup_param_reassign.go", src)
		if strings.Contains(strings.Join(dups, "\n"), "param-reassign-key") {
			t.Errorf("writes to a reassigned map parameter must not reach the original argument, got %v", dups)
		}
	})
}
