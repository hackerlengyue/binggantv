package i18n

import (
	"strings"
	"testing"
)

func containsBidiIsolateRune(s string) bool {
	return strings.ContainsRune(s, bidiLRI) ||
		strings.ContainsRune(s, bidiFSI) ||
		strings.ContainsRune(s, bidiPDI)
}

func stripBidiIsolateRunes(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == bidiLRI || r == bidiFSI || r == bidiPDI {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func TestIsolateDisplayPathForLocale(t *testing.T) {
	samples := []string{
		"/Users/alice/Videos/episode_01.srt",
		"/نسخ/2026.json",
		`C:\Users\alice\backup\2026.json`,
		"https://example.com/live/stream.m3u8",
		"episode_01.srt",
	}

	ltrLocales := []string{"zh-Hans", "en", "ja", "zh-Hant", "zh-HK", "de", "es", "pt", "ru", "th", "tr", "vi"}
	for _, lang := range ltrLocales {
		t.Run("LTR/"+lang, func(t *testing.T) {
			for _, p := range samples {
				got := IsolateDisplayPathForLocale(lang, p)
				if got != p {
					t.Errorf("IsolateDisplayPathForLocale(%q, %q) = %q, want unchanged %q", lang, p, got, p)
				}
				if containsBidiIsolateRune(got) {
					t.Errorf("IsolateDisplayPathForLocale(%q, %q) injected bidi isolate runes: %q", lang, p, got)
				}
			}
			if got := IsolateDisplayPathForLocale(lang, ""); got != "" {
				t.Errorf("IsolateDisplayPathForLocale(%q, \"\") = %q, want empty", lang, got)
			}
		})
	}

	rtlLocales := []string{"ar", "ar-SA", "العربية"}
	for _, lang := range rtlLocales {
		t.Run("RTL/"+lang, func(t *testing.T) {
			for _, p := range samples {
				got := IsolateDisplayPathForLocale(lang, p)
				want := IsolateDisplayPath(p)
				if got != want {
					t.Errorf("IsolateDisplayPathForLocale(%q, %q) = %q, want %q", lang, p, got, want)
				}
				if !strings.HasPrefix(got, string(bidiLRI)) || !strings.HasSuffix(got, string(bidiPDI)) {
					t.Errorf("IsolateDisplayPathForLocale(%q, %q) = %q, want outer LRI/PDI isolate", lang, p, got)
				}
				if !strings.ContainsRune(got, bidiFSI) {
					t.Errorf("IsolateDisplayPathForLocale(%q, %q) = %q, want FSI component isolate", lang, p, got)
				}
				if stripped := stripBidiIsolateRunes(got); stripped != p {
					t.Errorf("stripping isolate runes from %q yielded %q, want %q", got, stripped, p)
				}
			}
			if got := IsolateDisplayPathForLocale(lang, ""); got != "" {
				t.Errorf("IsolateDisplayPathForLocale(%q, \"\") = %q, want empty", lang, got)
			}
		})
	}
}

func TestIsolateDisplayPathMixedArabicComponents(t *testing.T) {
	got := IsolateDisplayPathForLocale("ar", "/نسخ/2026.json")
	want := "\u2066/\u2068نسخ\u2069/\u20682026.json\u2069\u2069"
	if got != want {
		t.Errorf("IsolateDisplayPathForLocale(\"ar\", \"/نسخ/2026.json\") = %q, want %q", got, want)
	}
}

func assertBalancedIsolatesNoOverrides(t *testing.T, label, s string) {
	t.Helper()
	openCount := 0
	closeCount := 0
	depth := 0
	for i, r := range s {
		if isExplicitBidiEmbeddingOrOverride(r) {
			t.Errorf("%s: found unescaped bidi embedding/override rune %U at byte %d in %q", label, r, i, s)
		}
		if isParagraphSeparator(r) {
			t.Errorf("%s: found paragraph separator rune %U at byte %d in %q", label, r, i, s)
		}
		if isDirectionalMark(r) {
			t.Errorf("%s: found directional mark rune %U at byte %d in %q", label, r, i, s)
		}
		switch r {
		case bidiLRI, bidiRLI, bidiFSI:
			openCount++
			depth++
		case bidiPDI:
			closeCount++
			depth--
			if depth < 0 {
				t.Errorf("%s: isolate depth dropped below 0 at byte %d in %q", label, i, s)
			}
		}
	}
	if openCount != closeCount || depth != 0 {
		t.Errorf("%s: unbalanced isolates open=%d close=%d depth=%d in %q", label, openCount, closeCount, depth, s)
	}
}

func TestIsolateDisplayStripsBidiEscapeControls(t *testing.T) {
	pathCases := []struct {
		input string
		want  string
	}{
		{
			input: "file\u2069.m3u",
			want:  "\u2066\u2068file.m3u\u2069\u2069",
		},
		{
			input: "\u2069\u2069\u202eclip.m3u",
			want:  "\u2066\u2068clip.m3u\u2069\u2069",
		},
		{
			input: "\u202eabc\u202c",
			want:  "\u2066\u2068abc\u2069\u2069",
		},
		{
			input: "/dir\u2066\u2067\u2068\u2069/\u202a\u202b\u202c\u202d\u202efile.m3u",
			want:  "\u2066/\u2068dir\u2069/\u2068file.m3u\u2069\u2069",
		},
		{
			input: "\u2029-200.m3u",
			want:  "\u2066\u2068-200.m3u\u2069\u2069",
		},
		{
			input: "\r\n-200.m3u",
			want:  "\u2066\u2068-200.m3u\u2069\u2069",
		},
		{
			input: "\u0085-200.m3u",
			want:  "\u2066\u2068-200.m3u\u2069\u2069",
		},
		{
			input: "\u001c\u001d\u001e-200.m3u",
			want:  "\u2066\u2068-200.m3u\u2069\u2069",
		},
		{
			input: "\u061c\u200f\u200e-200.m3u",
			want:  "\u2066\u2068-200.m3u\u2069\u2069",
		},
	}

	for _, tc := range pathCases {
		got := IsolateDisplayPathForLocale("ar", tc.input)
		if got != tc.want {
			t.Errorf("IsolateDisplayPathForLocale(\"ar\", %q) = %q, want %q", tc.input, got, tc.want)
		}
		assertBalancedIsolatesNoOverrides(t, "IsolateDisplayPathForLocale("+tc.input+")", got)
	}

	ltrCases := []struct {
		input string
		want  string
	}{
		{
			input: "file\u2069.m3u",
			want:  "\u2066file.m3u\u2069",
		},
		{
			input: "\u2069\u2069\u202eclip.m3u",
			want:  "\u2066clip.m3u\u2069",
		},
		{
			input: "\u202eabc\u202c",
			want:  "\u2066abc\u2069",
		},
		{
			input: "\u061c-200",
			want:  "\u2066-200\u2069",
		},
		{
			input: "\u200f-200",
			want:  "\u2066-200\u2069",
		},
		{
			input: "\u200e-200",
			want:  "\u2066-200\u2069",
		},
		{
			input: "\u2029\r\n\u0085\u001c\u001d\u001e-200",
			want:  "\u2066-200\u2069",
		},
	}

	for _, tc := range ltrCases {
		got := IsolateDisplayLTR(LangAr, tc.input)
		if got != tc.want {
			t.Errorf("IsolateDisplayLTR(LangAr, %q) = %q, want %q", tc.input, got, tc.want)
		}
		assertBalancedIsolatesNoOverrides(t, "IsolateDisplayLTR("+tc.input+")", got)
	}
}

func TestIsolateDisplayPreservesInvalidUTF8BytesVerbatim(t *testing.T) {
	const replacementUTF8 = "\xef\xbf\xbd"

	gotPath := IsolateDisplayPathForLocale("ar", "clip\xff.m3u")
	wantPath := "\u2066\u2068clip\xff.m3u\u2069\u2069"
	if gotPath != wantPath {
		t.Errorf("IsolateDisplayPathForLocale(\"ar\", \"clip\\xff.m3u\") = %q, want %q", gotPath, wantPath)
	}
	if !strings.Contains(gotPath, "\xff") {
		t.Errorf("IsolateDisplayPathForLocale dropped raw 0xFF byte: %q", gotPath)
	}
	if strings.Contains(gotPath, replacementUTF8) {
		t.Errorf("IsolateDisplayPathForLocale substituted U+FFFD for raw 0xFF byte: %q", gotPath)
	}

	gotLTR := IsolateDisplayLTR(LangAr, "\u200fclip\xff.m3u")
	wantLTR := "\u2066clip\xff.m3u\u2069"
	if gotLTR != wantLTR {
		t.Errorf("IsolateDisplayLTR(LangAr, \"\\u200fclip\\xff.m3u\") = %q, want %q", gotLTR, wantLTR)
	}
	if strings.Contains(gotLTR, replacementUTF8) {
		t.Errorf("IsolateDisplayLTR substituted U+FFFD for raw 0xFF byte: %q", gotLTR)
	}
}

func TestTfSanitizesIsolatedArabicTemplateArgs(t *testing.T) {
	// Line 859: preset loaded with unavailable channels.
	got859 := Tf("ar", "已加载预设「%s」（%d 个频道已失效）", "-200", 1)
	if !strings.Contains(got859, "«\u2068-200\u2069»") {
		t.Errorf("Tf line 859 did not isolate preset name: %q", got859)
	}
	assertBalancedIsolatesNoOverrides(t, "Tf line 859", got859)

	// Malicious args with unmatched PDIs, RLO override, paragraph separators, and
	// directional marks must not break out of lines 859, 860, or 861.
	malicious := "\u2069\u2069\u202e\u2029\u200fclip.m3u NEXT 42"
	cases := []struct {
		name string
		got  string
	}{
		{
			name: "line 859 malicious",
			got:  Tf("ar", "已加载预设「%s」（%d 个频道已失效）", malicious, 1),
		},
		{
			name: "line 860 malicious",
			got:  Tf("ar", "已加载预设「%s」（%d 个频道读取失败）", malicious, 2),
		},
		{
			name: "line 861 malicious",
			got:  Tf("ar", "已加载预设「%s」（%d 个频道读取失败，%d 个频道已失效）", malicious, 2, 1),
		},
		{
			name: "line 859 unclosed opener",
			got:  Tf("ar", "已加载预设「%s」（%d 个频道已失效）", "\u2066unclosed", 1),
		},
	}
	for _, tc := range cases {
		assertBalancedIsolatesNoOverrides(t, tc.name, tc.got)
		if strings.ContainsRune(tc.got, '\u202e') {
			t.Errorf("%s: RLO leaked into output: %q", tc.name, tc.got)
		}
	}

	// Legitimate balanced isolates (such as IsolateDisplayPath) must pass through
	// intact without being stripped.
	isolatedPath := IsolateDisplayPath("/نسخ/2026.json")
	gotNested := Tf("ar", "已加载预设「%s」（%d 个频道已失效）", isolatedPath, 1)
	if !strings.Contains(gotNested, isolatedPath) {
		t.Errorf("Tf stripped legitimate balanced IsolateDisplayPath: got %q, want substring %q", gotNested, isolatedPath)
	}
	assertBalancedIsolatesNoOverrides(t, "Tf nested IsolateDisplayPath", gotNested)

	// Invalid UTF-8 bytes in string args are preserved verbatim without U+FFFD.
	gotInvalid := Tf("ar", "已加载预设「%s」（%d 个频道已失效）", "\u2069clip\xff.m3u", 1)
	if !strings.Contains(gotInvalid, "clip\xff.m3u") {
		t.Errorf("Tf did not preserve raw 0xFF byte: %q", gotInvalid)
	}
	if strings.Contains(gotInvalid, "\xef\xbf\xbd") {
		t.Errorf("Tf substituted U+FFFD for raw 0xFF byte: %q", gotInvalid)
	}
	assertBalancedIsolatesNoOverrides(t, "Tf invalid UTF-8", gotInvalid)
}

func TestBidiSanitizersBlockRawByteSpliceAttacks(t *testing.T) {
	// Stripping a valid control rune sitting between raw invalid UTF-8 bytes
	// must iterate to a fixed point so the surrounding bytes cannot splice into
	// a newly formed paragraph separator (U+0085 / U+2029), directional mark
	// (U+061C / U+200E / U+200F), RLO (U+202E), or unmatched PDI (U+2069).
	splices := []struct {
		name string
		raw  string
	}{
		{"NEL U+0085 splice", "\xc2\u200e\x85-200.m3u"},
		{"PS U+2029 splice", "\xe2\u200e\x80\xa9-200.m3u"},
		{"nested PS U+2029 splice", "\xe2\u200e\x80\u200f\xa9-200.m3u"},
		{"ALM U+061C splice", "\xd8\u200e\x9c-200"},
		{"RLM U+200F splice", "\xe2\u200e\x80\x8f-200"},
		{"RLO U+202E splice", "\xe2\u200e\x80\xaeclip.m3u"},
		{"PDI U+2069 splice", "\xe2\u200e\x81\xa9\xe2\u200e\x80\xaeclip.m3u"},
	}
	for _, tc := range splices {
		pathOut := IsolateDisplayPathForLocale("ar", tc.raw) + " NEXT 42"
		assertBalancedIsolatesNoOverrides(t, "path "+tc.name, pathOut)
		if strings.ContainsAny(pathOut, "\u0085\u2029\u061c\u200e\u200f\u202e") {
			t.Errorf("path %s leaked spliced control: %q", tc.name, pathOut)
		}

		ltrOut := IsolateDisplayLTR(LangAr, tc.raw) + " NEXT 42"
		assertBalancedIsolatesNoOverrides(t, "ltr "+tc.name, ltrOut)
		if strings.ContainsAny(ltrOut, "\u0085\u2029\u061c\u200e\u200f\u202e") {
			t.Errorf("ltr %s leaked spliced control: %q", tc.name, ltrOut)
		}

		tfOut := Tf("ar", "已加载预设「%s」（%d 个频道已失效）", tc.raw, 1) + " NEXT 42"
		assertBalancedIsolatesNoOverrides(t, "tf "+tc.name, tfOut)
		if strings.ContainsAny(tfOut, "\u0085\u2029\u061c\u200e\u200f\u202e") {
			t.Errorf("tf %s leaked spliced control: %q", tc.name, tfOut)
		}
	}

	// Unclosed isolate opener formed via raw-byte splicing must also be balanced in Tf.
	splicedOpener := Tf("ar", "已加载预设「%s」（%d 个频道已失效）", "\xe2\x81\u200e\xa6unclosed", 1) + " NEXT 42"
	assertBalancedIsolatesNoOverrides(t, "tf spliced opener", splicedOpener)
}

func TestBidiSanitizersLinearTimeOnCascadingSpliceBomb(t *testing.T) {
	// Cascading splice input (24,587 bytes) that would trigger 8,192 passes
	// and ~100 MiB of allocations under a naive rescan loop must run in linear
	// O(N) time and bounded linear memory.
	bomb := strings.Repeat("\xe2", 8192) + "\u200e" + strings.Repeat("\x80\xa9", 8192) + "-200.m3u"

	pathOut := IsolateDisplayPathForLocale("ar", bomb)
	assertBalancedIsolatesNoOverrides(t, "path bomb", pathOut+" NEXT 42")
	if !strings.Contains(pathOut, "-200.m3u") || strings.ContainsRune(pathOut, '\u2029') {
		t.Fatalf("path bomb unexpected output: %q", pathOut)
	}

	ltrOut := IsolateDisplayLTR(LangAr, bomb)
	assertBalancedIsolatesNoOverrides(t, "ltr bomb", ltrOut+" NEXT 42")
	if !strings.Contains(ltrOut, "-200.m3u") || strings.ContainsRune(ltrOut, '\u2029') {
		t.Fatalf("ltr bomb unexpected output: %q", ltrOut)
	}

	tfOut := Tf("ar", "已加载预设「%s」（%d 个频道已失效）", bomb, 1)
	assertBalancedIsolatesNoOverrides(t, "tf bomb", tfOut+" NEXT 42")
	if !strings.Contains(tfOut, "-200.m3u") || strings.ContainsRune(tfOut, '\u2029') {
		t.Fatalf("tf bomb unexpected output: %q", tfOut)
	}

	// Verify linear allocation budget (well below 512 KiB per call, vs ~101 MiB quadratic).
	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = IsolateDisplayPathForLocale("ar", bomb)
			_ = IsolateDisplayLTR(LangAr, bomb)
			_ = Tf("ar", "已加载预设「%s」（%d 个频道已失效）", bomb, 1)
		}
	})
	if res.AllocedBytesPerOp() > 512*1024 {
		t.Fatalf("cascading splice bomb allocated %d B/op across all 3 entry points, want <= %d B/op (linear O(N))", res.AllocedBytesPerOp(), 512*1024)
	}

	// Closing thousands of unclosed isolate openers must allocate exact-sized
	// buffers with zero slice growths (1 alloc when clean, <= 2 allocs when also
	// stripping disallowed bytes or closing spliced openers).
	unclosedOnly := strings.Repeat("\u2066", 8192)
	gotUnclosed := sanitizeBidiArgForIsolatedTemplate(unclosedOnly)
	assertBalancedIsolatesNoOverrides(t, "unclosedOnly", gotUnclosed)
	if len(gotUnclosed) != len(unclosedOnly)*2 {
		t.Fatalf("unclosedOnly len = %d, want %d", len(gotUnclosed), len(unclosedOnly)*2)
	}
	resUnclosed := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = sanitizeBidiArgForIsolatedTemplate(unclosedOnly)
		}
	})
	if resUnclosed.AllocsPerOp() > 1 || resUnclosed.AllocedBytesPerOp() > int64(len(unclosedOnly)*2)+64 {
		t.Fatalf("unclosedOnly allocated %d allocs, %d B/op; want <= 1 alloc, <= %d B/op",
			resUnclosed.AllocsPerOp(), resUnclosed.AllocedBytesPerOp(), len(unclosedOnly)*2+64)
	}

	dirtyUnclosed := "\u200e" + unclosedOnly
	gotDirtyUnclosed := sanitizeBidiArgForIsolatedTemplate(dirtyUnclosed)
	assertBalancedIsolatesNoOverrides(t, "dirtyUnclosed", gotDirtyUnclosed)
	if gotDirtyUnclosed != gotUnclosed {
		t.Fatalf("dirtyUnclosed mismatch")
	}
	resDirtyUnclosed := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = sanitizeBidiArgForIsolatedTemplate(dirtyUnclosed)
		}
	})
	if resDirtyUnclosed.AllocsPerOp() > 2 || resDirtyUnclosed.AllocedBytesPerOp() > 96*1024 {
		t.Fatalf("dirtyUnclosed allocated %d allocs, %d B/op; want <= 2 allocs, <= %d B/op",
			resDirtyUnclosed.AllocsPerOp(), resDirtyUnclosed.AllocedBytesPerOp(), 96*1024)
	}

	splicedOpeners := strings.Repeat("\xe2\n\x81\xa6", 8192)
	gotSplicedOpeners := sanitizeBidiArgForIsolatedTemplate(splicedOpeners)
	assertBalancedIsolatesNoOverrides(t, "splicedOpeners", gotSplicedOpeners)
	if gotSplicedOpeners != gotUnclosed {
		t.Fatalf("splicedOpeners mismatch")
	}
	resSpliced := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = sanitizeBidiArgForIsolatedTemplate(splicedOpeners)
		}
	})
	if resSpliced.AllocsPerOp() > 2 || resSpliced.AllocedBytesPerOp() > 96*1024 {
		t.Fatalf("splicedOpeners allocated %d allocs, %d B/op; want <= 2 allocs, <= %d B/op",
			resSpliced.AllocsPerOp(), resSpliced.AllocedBytesPerOp(), 96*1024)
	}
}
