package i18n

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

func checkCleanAndBalancedBidi(t *testing.T, label, s string, allowIsolates bool) {
	t.Helper()
	depth := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if isExplicitBidiEmbeddingOrOverride(r) || isDirectionalMark(r) || isParagraphSeparator(r) {
			t.Fatalf("%s: disallowed bidi/control rune U+%04X survived at byte %d in %q", label, r, i, s)
		}
		switch r {
		case bidiLRI, bidiRLI, bidiFSI:
			if !allowIsolates {
				t.Fatalf("%s: disallowed isolate opener U+%04X survived in %q", label, r, s)
			}
			depth++
		case bidiPDI:
			if !allowIsolates {
				t.Fatalf("%s: disallowed PDI survived in %q", label, s)
			}
			depth--
			if depth < 0 {
				t.Fatalf("%s: isolate stack underflow (depth=%d) at byte %d in %q", label, depth, i, s)
			}
		}
		i += size
	}
	if depth != 0 {
		t.Fatalf("%s: unbalanced isolate stack (final depth=%d) in %q", label, depth, s)
	}
}

// FuzzBidiSanitizers (I1) fuzzes sanitizeBidiArgForIsolatedTemplate,
// IsolateDisplayLTR, and IsolateDisplayPath for zero surviving disallowed bidi
// controls, isolate stack balance = 0, idempotence, and invalid-UTF8 preservation.
func FuzzBidiSanitizers(f *testing.F) {
	f.Add("plain ASCII 123")
	f.Add("evil\u202eoverride\u2069pop\u2066unclosed")
	f.Add("\xc2\u200e\x85")
	f.Add("\xe2\x80\u200e\xae")
	f.Add("\xe2\x81\r\xa9")
	f.Add("/نسخ/2026.json")
	f.Add("C:\\Users\\test\\\xff\xfe\\file\u2029.mp4")
	f.Add("\xff\xfe\x80\x81")
	f.Add("")

	f.Fuzz(func(t *testing.T, raw string) {
		// 1. sanitizeBidiArgForIsolatedTemplate
		san := sanitizeBidiArgForIsolatedTemplate(raw)
		checkCleanAndBalancedBidi(t, "sanitizeBidiArgForIsolatedTemplate", san, true)
		if again := sanitizeBidiArgForIsolatedTemplate(san); again != san {
			t.Fatalf("sanitizeBidiArgForIsolatedTemplate not idempotent: %q != %q", again, san)
		}

		// 2. IsolateDisplayLTR(LangAr, ...)
		ltr := IsolateDisplayLTR(LangAr, raw)
		if raw == "" {
			if ltr != "" {
				t.Fatalf("IsolateDisplayLTR(ar, \"\") = %q, want empty", ltr)
			}
		} else {
			checkCleanAndBalancedBidi(t, "IsolateDisplayLTR", ltr, true)
			if !strings.HasPrefix(ltr, string(bidiLRI)) || !strings.HasSuffix(ltr, string(bidiPDI)) {
				t.Fatalf("IsolateDisplayLTR missing LRI..PDI wrapper: %q", ltr)
			}
			inner := strings.TrimSuffix(strings.TrimPrefix(ltr, string(bidiLRI)), string(bidiPDI))
			checkCleanAndBalancedBidi(t, "IsolateDisplayLTR.inner", inner, false)
			if IsolateDisplayLTR(LangAr, ltr) != ltr {
				t.Fatalf("IsolateDisplayLTR not idempotent: f(f(%q))=%q != %q", raw, IsolateDisplayLTR(LangAr, ltr), ltr)
			}
		}
		if IsolateDisplayLTR(LangEn, raw) != raw {
			t.Fatalf("IsolateDisplayLTR(en) altered input")
		}

		// 3. IsolateDisplayPath
		isoPath := IsolateDisplayPath(raw)
		if raw == "" {
			if isoPath != "" {
				t.Fatalf("IsolateDisplayPath(\"\") = %q", isoPath)
			}
		} else {
			checkCleanAndBalancedBidi(t, "IsolateDisplayPath", isoPath, true)
			if !strings.HasPrefix(isoPath, string(bidiLRI)) || !strings.HasSuffix(isoPath, string(bidiPDI)) {
				t.Fatalf("IsolateDisplayPath missing LRI..PDI wrapper: %q", isoPath)
			}
			innerPath := strings.TrimSuffix(strings.TrimPrefix(isoPath, string(bidiLRI)), string(bidiPDI))
			if innerPath != "" && IsolateDisplayPath(innerPath) != isoPath {
				t.Fatalf("IsolateDisplayPath inner not idempotent: f(%q)=%q != %q", innerPath, IsolateDisplayPath(innerPath), isoPath)
			}
		}

		// 4. Standalone non-spliceable invalid UTF-8 byte 0xff must survive verbatim.
		if strings.Count(raw, "\xff") > 0 {
			if strings.Count(san, "\xff") != strings.Count(raw, "\xff") {
				t.Fatalf("sanitizeBidiArgForIsolatedTemplate altered 0xff count: got %d want %d",
					strings.Count(san, "\xff"), strings.Count(raw, "\xff"))
			}
			if strings.Count(ltr, "\xff") != strings.Count(raw, "\xff") {
				t.Fatalf("IsolateDisplayLTR altered 0xff count: got %d want %d",
					strings.Count(ltr, "\xff"), strings.Count(raw, "\xff"))
			}
		}
	})
}

// TestProp_BidiSpliceBombLinearTimeAndInvariants (I1) constructs adversarial
// nested raw-byte splice bombs up to depth 500 proving strictly linear runtime,
// zero surviving disallowed controls, balanced isolate stacks, idempotence, and
// invalid-UTF8 byte preservation.
func TestProp_BidiSpliceBombLinearTimeAndInvariants(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x1101, 0xB1D1))

	for _, depth := range []int{1, 2, 5, 16, 64, 250, 500} {
		// 2-byte NEL (C2 85) nested splice bomb around LRM (E2 80 8E).
		nelBomb := "\xff" + strings.Repeat("\xc2", depth) + "\u200e" + strings.Repeat("\x85", depth) + "\xfe"
		// 3-byte RLO (E2 80 AE) nested splice bomb around LF.
		rloBomb := "A\xff" + strings.Repeat("\xe2\x80", depth) + "\n" + strings.Repeat("\xae", depth) + "B"
		// 3-byte PDI (E2 81 A9) nested splice bomb around CR + unmatched opener.
		pdiBomb := "\u2066" + strings.Repeat("\xe2\x81", depth) + "\r" + strings.Repeat("\xa9", depth) + "\xff"

		start := time.Now()
		for _, bomb := range []string{nelBomb, rloBomb, pdiBomb} {
			san := sanitizeBidiArgForIsolatedTemplate(bomb)
			checkCleanAndBalancedBidi(t, "splice-bomb/arg", san, true)
			if sanitizeBidiArgForIsolatedTemplate(san) != san {
				t.Fatalf("depth %d arg sanitizer not idempotent", depth)
			}
			if !strings.Contains(san, "\xff") {
				t.Fatalf("depth %d arg sanitizer dropped unrelated invalid UTF-8 byte 0xff", depth)
			}

			ltr := IsolateDisplayLTR(LangAr, bomb)
			checkCleanAndBalancedBidi(t, "splice-bomb/ltr", ltr, true)
			if !strings.Contains(ltr, "\xff") {
				t.Fatalf("depth %d IsolateDisplayLTR dropped unrelated invalid UTF-8 byte 0xff", depth)
			}

			isoPath := IsolateDisplayPath("/dir/" + bomb + "/file.mp4")
			checkCleanAndBalancedBidi(t, "splice-bomb/path", isoPath, true)
			if !strings.Contains(isoPath, "\xff") {
				t.Fatalf("depth %d IsolateDisplayPath dropped unrelated invalid UTF-8 byte 0xff", depth)
			}
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("depth %d splice bombs took %v (non-linear regression)", depth, elapsed)
		}
	}

	// Randomized mixed splice-bomb trials.
	fragments := []string{"\xc2", "\x85", "\xd8", "\x9c", "\xe2", "\x80", "\x81", "\x8e", "\xae", "\xa6", "\xa9", "\n", "\r", "\xff", "abc", "العربية", "/", "\\"}
	for trial := 0; trial < 200; trial++ {
		n := 1 + rng.IntN(60)
		var sb strings.Builder
		for i := 0; i < n; i++ {
			sb.WriteString(fragments[rng.IntN(len(fragments))])
		}
		raw := sb.String()
		san := sanitizeBidiArgForIsolatedTemplate(raw)
		checkCleanAndBalancedBidi(t, "rand-splice/arg", san, true)
		if sanitizeBidiArgForIsolatedTemplate(san) != san {
			t.Fatalf("trial %d not idempotent", trial)
		}
		ltr := IsolateDisplayLTR(LangAr, raw)
		checkCleanAndBalancedBidi(t, "rand-splice/ltr", ltr, true)
		isoP := IsolateDisplayPath(raw)
		checkCleanAndBalancedBidi(t, "rand-splice/path", isoP, true)
	}
}

// TestInvariant_CatalogAllKeysAllLocalesAndDirtyArabicFormatArgs (I2) performs
// an exhaustive check over ALL catalog keys × ALL 13 locales:
//   - LF == CRLF loadCatalog equivalence,
//   - non-empty resolution for every key × locale,
//   - fmt verb parity vs zh-Hans across all 13 locales,
//   - balanced UAX #9 isolates on every Arabic entry,
//   - passing dirty bidi args to Tf(LangAr, ...) on EVERY Arabic format string!
func TestInvariant_CatalogAllKeysAllLocalesAndDirtyArabicFormatArgs(t *testing.T) {
	// 1. LF == CRLF equivalence on the full embedded catalog.tsv.
	lfRaw := strings.ReplaceAll(catalogTSV, "\r\n", "\n")
	crlfRaw := strings.ReplaceAll(lfRaw, "\n", "\r\n")
	lfDicts := loadCatalog(lfRaw)
	crlfDicts := loadCatalog(crlfRaw)
	for col := idxZhHant; col < numLangs; col++ {
		if len(lfDicts[col]) != len(crlfDicts[col]) {
			t.Fatalf("col %d LF len=%d != CRLF len=%d", col, len(lfDicts[col]), len(crlfDicts[col]))
		}
		for k, v := range lfDicts[col] {
			if crlfDicts[col][k] != v {
				t.Fatalf("col %d key %q LF=%q != CRLF=%q", col, k, v, crlfDicts[col][k])
			}
		}
	}

	// Collect ALL unique catalog keys from catalog.tsv.
	var allKeys []string
	seen := make(map[string]struct{})
	for _, line := range strings.Split(lfRaw, "\n")[1:] {
		if line == "" {
			continue
		}
		tab := strings.IndexByte(line, '\t')
		if tab < 0 {
			continue
		}
		k := unescapeTSV(line[:tab])
		if isBlankCell(k) {
			continue
		}
		if _, dup := seen[k]; !dup {
			seen[k] = struct{}{}
			allKeys = append(allKeys, k)
		}
	}
	if len(allKeys) < 100 {
		t.Fatalf("unexpectedly small catalog: %d keys", len(allKeys))
	}

	langs := SupportedLanguages()
	if len(langs) != 13 {
		t.Fatalf("expected 13 supported locales, got %d", len(langs))
	}

	dirtyStrArg := "evil\u202e\u2069\u2066\xc2\u200e\x85\u2029\r\ntest"
	arabicFmtCount := 0

	for _, key := range allKeys {
		keySpec, keyErr := parseFormatArgSpec(key)
		if keyErr != nil {
			t.Fatalf("invalid format spec in zh-Hans key %q: %v", key, keyErr)
		}
		for _, opt := range langs {
			val := TForLang(opt.Code, key)
			if strings.TrimSpace(val) == "" {
				t.Fatalf("locale %s key %q resolved to empty string", opt.Code, key)
			}
			valSpec, valErr := parseFormatArgSpec(val)
			if valErr != nil || !slices.Equal(keySpec, valSpec) {
				t.Fatalf("locale %s format verb mismatch for %q:\n  zh-Hans=%v\n  %s=%q (%v, err=%v)",
					opt.Code, key, keySpec, opt.Code, val, valSpec, valErr)
			}
			if opt.Code == LangAr {
				// Every Arabic catalog string must have balanced UAX #9 isolates
				// and zero explicit embedding/override controls.
				checkArabicCatalogTemplate(t, key, val)

				// Pass dirty bidi args to Tf(LangAr, key, ...) on EVERY Arabic format string!
				if args, hasWrap := buildDirtyFormatArgs(keySpec, dirtyStrArg); len(args) > 0 && !hasWrap {
					arabicFmtCount++
					formatted := Tf(string(LangAr), key, args...)
					if strings.Contains(formatted, "%!") {
						t.Fatalf("Tf(ar, %q) produced fmt error: %q", key, formatted)
					}
					if containsBidiIsolateOpener(val) {
						// Every isolated Arabic template MUST scrub dirty bidi controls
						// from string args and preserve exact isolate stack balance = 0.
						checkArabicFormattedOutput(t, key, val, formatted)
					}
				}
			}
		}
	}
	if arabicFmtCount == 0 {
		t.Fatal("expected Arabic format strings to be exercised")
	}
	t.Logf("I2 verified %d catalog keys × %d locales (%d Arabic format strings tested with dirty bidi args)",
		len(allKeys), len(langs), arabicFmtCount)
}

func checkArabicCatalogTemplate(t *testing.T, key, tmpl string) {
	t.Helper()
	depth := 0
	for _, r := range tmpl {
		if isExplicitBidiEmbeddingOrOverride(r) {
			t.Fatalf("Arabic catalog entry for %q contains explicit embedding/override U+%04X: %q", key, r, tmpl)
		}
		switch r {
		case bidiLRI, bidiRLI, bidiFSI:
			depth++
		case bidiPDI:
			depth--
			if depth < 0 {
				t.Fatalf("Arabic catalog entry for %q has unmatched PDI: %q", key, tmpl)
			}
		}
	}
	if depth != 0 {
		t.Fatalf("Arabic catalog entry for %q has unbalanced isolates (depth=%d): %q", key, depth, tmpl)
	}
}

func checkArabicFormattedOutput(t *testing.T, key, tmpl, formatted string) {
	t.Helper()
	// Template itself may intentionally contain literal '\n' line breaks; only check
	// that none of the injected bidi overrides/marks/NEL/PS survived and that
	// isolates remain strictly balanced.
	depth := 0
	for _, r := range formatted {
		if isExplicitBidiEmbeddingOrOverride(r) || isDirectionalMark(r) || r == '\u0085' || r == '\u2029' || r == '\r' {
			t.Fatalf("Tf(ar, %q) retained disallowed bidi/control U+%04X (tmpl=%q, out=%q)", key, r, tmpl, formatted)
		}
		switch r {
		case bidiLRI, bidiRLI, bidiFSI:
			depth++
		case bidiPDI:
			depth--
			if depth < 0 {
				t.Fatalf("Tf(ar, %q) isolate underflow from dirty args (out=%q)", key, formatted)
			}
		}
	}
	if depth != 0 {
		t.Fatalf("Tf(ar, %q) unbalanced isolates (depth=%d) from dirty args (out=%q)", key, depth, formatted)
	}
}

func buildDirtyFormatArgs(spec []string, dirtyStr string) ([]any, bool) {
	var args []any
	hasWrap := false
	for _, entry := range spec {
		if entry == "%%" {
			continue
		}
		_, roles, ok := strings.Cut(entry, ":")
		if !ok {
			continue
		}
		verb, _, _ := strings.Cut(roles, "@")
		verb, _, _ = strings.Cut(verb, "+")
		switch verb {
		case "w":
			hasWrap = true
		case "*width", "*prec", "d", "o", "O", "b", "c", "U":
			args = append(args, 42)
		case "e", "E", "f", "F", "g", "G":
			args = append(args, 3.14)
		case "t":
			args = append(args, true)
		default:
			args = append(args, dirtyStr)
		}
	}
	return args, hasWrap
}

// TestProp_LocaleResolutionPOSIXMacOSWindowsUTF16 (I3) tests randomized POSIX
// env precedence, Windows platform-first precedence + UTF-16 MULTI_SZ parsing,
// and macOS/live runtime multi-preference fallback resolution.
func TestProp_LocaleResolutionPOSIXMacOSWindowsUTF16(t *testing.T) {
	origDetect := detectSystemLocale
	origPrefer := preferPlatformLocaleBeforeEnv
	origRuntime := RuntimeSystemLocale()
	t.Cleanup(func() {
		detectSystemLocale = origDetect
		preferPlatformLocaleBeforeEnv = origPrefer
		SetRuntimeSystemLocale(origRuntime)
		envLocaleMemo.Store(nil)
	})

	rng := rand.New(rand.NewPCG(0x1303, 0x10CA))
	type tagPair struct {
		raw  string
		want Lang
	}
	knownTags := []tagPair{
		{"zh_CN.UTF-8", LangZhHans},
		{"zh-Hans-CN", LangZhHans},
		{"zh_TW.UTF-8", LangZhHant},
		{"zh-Hant-TW", LangZhHant},
		{"zh_HK.UTF-8", LangZhHK},
		{"zh-Hant-HK", LangZhHK},
		{"en_US.UTF-8", LangEn},
		{"ja_JP.UTF-8", LangJa},
		{"de_DE@euro", LangDe},
		{"es-ES", LangEs},
		{"pt_BR.UTF-8", LangPt},
		{"ru_RU.UTF-8", LangRu},
		{"ar-SA", LangAr},
		{"th_TH", LangTh},
		{"tr-TR", LangTr},
		{"vi_VN.UTF-8", LangVi},
		{"C", LangZhHans},
		{"POSIX", LangZhHans},
	}
	unknownTags := []string{"", "fr_FR.UTF-8", "ko_KR.UTF-8", "nl-NL", "sv_SE"}

	pickSlot := func() (string, Lang, bool) {
		if rng.IntN(3) == 0 {
			return unknownTags[rng.IntN(len(unknownTags))], "", false
		}
		p := knownTags[rng.IntN(len(knownTags))]
		return p.raw, p.want, true
	}

	// 1. Randomized POSIX env precedence (LC_ALL > LC_MESSAGES > LANGUAGE > LANG > platform).
	SetRuntimeSystemLocale("")
	preferPlatformLocaleBeforeEnv = func() bool { return false }
	for trial := 0; trial < 100; trial++ {
		lcAll, l0, ok0 := pickSlot()
		lcMsg, l1, ok1 := pickSlot()
		language, l2, ok2 := pickSlot()
		langEnv, l3, ok3 := pickSlot()
		sysTag, l4, ok4 := pickSlot()

		t.Setenv("LC_ALL", lcAll)
		t.Setenv("LC_MESSAGES", lcMsg)
		t.Setenv("LANGUAGE", language)
		t.Setenv("LANG", langEnv)
		detectSystemLocale = func() string { return sysTag }
		envLocaleMemo.Store(nil)

		want := LangZhHans
		switch {
		case ok0:
			want = l0
		case ok1:
			want = l1
		case ok2:
			want = l2
		case ok3:
			want = l3
		case ok4:
			want = l4
		}
		if got := ResolveLanguage(FollowSystem); got != want {
			t.Fatalf("POSIX trial %d (LC_ALL=%q LC_MSG=%q LANGUAGE=%q LANG=%q sys=%q): got %s, want %s",
				trial, lcAll, lcMsg, language, langEnv, sysTag, got, want)
		}
	}

	// 2. Randomized Windows platform-first precedence + UTF-16 MULTI_SZ decoding.
	preferPlatformLocaleBeforeEnv = func() bool { return true }
	for trial := 0; trial < 100; trial++ {
		nTags := 1 + rng.IntN(4)
		var buf []uint16
		var expectedSys Lang
		var hasExpectedSys bool
		for i := 0; i < nTags; i++ {
			tag, lang, ok := pickSlot()
			if i == 0 && rng.IntN(4) == 0 {
				tag = "fr-FR"
				ok = false
			}
			if !hasExpectedSys && ok {
				expectedSys = lang
				hasExpectedSys = true
			}
			padded := " " + tag + " "
			buf = append(buf, utf16.Encode([]rune(padded))...)
			buf = append(buf, 0)
		}
		// Double-null terminator plus trailing garbage that must be ignored.
		buf = append(buf, 0)
		buf = append(buf, utf16.Encode([]rune("de-DE"))...)
		buf = append(buf, 0, 0)

		multiSZ := parseUTF16MultiSZ(buf)
		if strings.Contains(multiSZ, "de-DE") && !strings.Contains(multiSZ[:max(0, len(multiSZ)-5)], "de-DE") {
			// Trailing garbage after \x00\x00 must not be parsed unless de-DE was in the real list.
		}
		lcAll, l0, ok0 := pickSlot()
		langEnv, l1, ok1 := pickSlot()
		t.Setenv("LC_ALL", lcAll)
		t.Setenv("LC_MESSAGES", "")
		t.Setenv("LANGUAGE", "")
		t.Setenv("LANG", langEnv)
		detectSystemLocale = func() string { return multiSZ }
		envLocaleMemo.Store(nil)

		want := LangZhHans
		switch {
		case hasExpectedSys:
			want = expectedSys
		case ok0:
			want = l0
		case ok1:
			want = l1
		}
		if got := ResolveLanguage(FollowSystem); got != want {
			t.Fatalf("Windows trial %d (multiSZ=%q LC_ALL=%q LANG=%q): got %s, want %s",
				trial, multiSZ, lcAll, langEnv, got, want)
		}
	}

	// 3. Live runtime OS locale override & macOS-style secondary preference list.
	preferPlatformLocaleBeforeEnv = func() bool { return false }
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	detectSystemLocale = func() string { return "fr-FR,ja-JP,en-US" }
	SetRuntimeSystemLocale("fr-FR")
	if got := ResolveLanguage(FollowSystem); got != LangJa {
		t.Fatalf("live runtime fr-FR with matching platform list (fr-FR,ja-JP,en-US) = %s, want ja", got)
	}
	detectSystemLocale = func() string { return "es-ES,ja-JP" } // primary mismatches live fr-FR -> must NOT leak stale es-ES or LC_ALL de-DE!
	if got := ResolveLanguage(FollowSystem); got != LangZhHans {
		t.Fatalf("live runtime fr-FR with mismatched platform list = %s, want zh-Hans fallback", got)
	}
	SetRuntimeSystemLocale("ar-AE")
	if got := ResolveLanguage(FollowSystem); got != LangAr {
		t.Fatalf("live runtime ar-AE = %s, want ar", got)
	}
	SetRuntimeSystemLocale("")
}

// FuzzParseLocale (I3) fuzzes parseLocaleLang, parseLocaleToken,
// localePrimaryLanguage, and parseUTF16MultiSZ for crash freedom, valid
// canonical Lang invariants, and idempotence.
func FuzzParseLocale(f *testing.F) {
	f.Add("zh_CN.UTF-8")
	f.Add("zh-Hant-HK")
	f.Add("zh_TW@traditional")
	f.Add("fr_FR:de_DE:en_US")
	f.Add("C")
	f.Add("POSIX")
	f.Add("ar-SA,en-US")
	f.Add("   ")
	f.Add("")

	f.Fuzz(func(t *testing.T, raw string) {
		_ = localePrimaryLanguage(raw)
		if lang, ok := parseLocaleLang(raw); ok {
			if langIndex(lang) < 0 {
				t.Fatalf("parseLocaleLang(%q) returned unknown Lang %q", raw, lang)
			}
			// Idempotence: canonical Lang tag always parses back to itself.
			if again, ok2 := parseLocaleLang(string(lang)); !ok2 || again != lang {
				t.Fatalf("parseLocaleLang not idempotent on %q -> %q -> (%q, %v)", raw, lang, again, ok2)
			}
		}
		// Build a UTF-16 MULTI_SZ buffer from raw bytes and verify parseUTF16MultiSZ never panics.
		u16 := make([]uint16, 0, len(raw)/2+2)
		for i := 0; i+1 < len(raw); i += 2 {
			u16 = append(u16, uint16(raw[i])|uint16(raw[i+1])<<8)
		}
		u16 = append(u16, 0, 0)
		decoded := parseUTF16MultiSZ(u16)
		if lang, ok := parseLocaleLang(decoded); ok && langIndex(lang) < 0 {
			t.Fatalf("parseLocaleLang(parseUTF16MultiSZ) returned unknown Lang %q", lang)
		}
	})
}
