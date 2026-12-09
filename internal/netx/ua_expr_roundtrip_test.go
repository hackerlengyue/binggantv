package netx

import (
	"math/rand/v2"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

func TestEscapeUATemplateAndSessionResolveRoundTrip(t *testing.T) {
	cases := []string{
		"Player (Mac|Win) [HD]",
		"Player (Mac|Win) [HD] {2}",
		"App RANDOM",
		"App RANDOM(6)",
		"RANDOM",
		"RANDOM(12)",
		"123RANDOM456",
		"FooRANDOM",
		"RANDOMBar",
		"RANDOMRANDOM",
		"SHUFFLE",
		"SHUFFLE(a,b)",
		"App SHUFFLE(1|2)",
		"SHUFFLESHUFFLE(xyz)",
		"SHUFFLERANDOM(8)",
		`Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15`,
		`Mozilla/5.0 [FBAN/FBIOS;FBAV/430.0.0.36.117;FBBV/123]`,
		`C:\Program Files\Player\1.0 (x64|arm64) [0-9]{3}`,
		`\`,
		`\\`,
		`\\\`,
		`\RANDOM\SHUFFLE(a|b)[0-9]{2}`,
		`[unclosed (a|b) {2} RANDOM`,
		`PlainAgent/1.0`,
	}

	rng := rand.New(rand.NewPCG(11, 22))
	sess := NewUASession()
	for _, raw := range cases {
		escaped := EscapeUATemplate(raw)
		if err := ValidateUAExpr(escaped); err != nil {
			t.Fatalf("ValidateUAExpr(EscapeUATemplate(%q)) = %v (escaped=%q)", raw, err, escaped)
		}
		gotEval, err := EvaluateUAExpr(escaped, rng, DefaultMaxUAOutputLen)
		if err != nil {
			t.Fatalf("EvaluateUAExpr(EscapeUATemplate(%q)) error: %v (escaped=%q)", raw, err, escaped)
		}
		if gotEval != raw {
			t.Fatalf("EvaluateUAExpr(EscapeUATemplate(%q)) = %q, want %q (escaped=%q)", raw, gotEval, raw, escaped)
		}
		gotResolve := sess.Resolve(escaped)
		if gotResolve != raw {
			t.Fatalf("UASession.Resolve(EscapeUATemplate(%q)) = %q, want %q (escaped=%q)", raw, gotResolve, raw, escaped)
		}
	}

	// Specifically pin that escaped metacharacters trigger HasUAExpressionSyntax.
	for _, expr := range []string{
		EscapeUATemplate("Player (Mac|Win) [HD]"),
		EscapeUATemplate("Mozilla/5.0 (Macintosh)"),
		EscapeUATemplate(`App\1.0`),
		EscapeUATemplate("App RANDOM(6)"),
		EscapeUATemplate("App SHUFFLE(a,b)"),
		`Player \(Mac\)`,
		`Player \[HD\]`,
		`Player \{1\}`,
		`Player a\|b`,
		`Player \\1.0`,
	} {
		if !HasUAExpressionSyntax(expr) {
			t.Fatalf("HasUAExpressionSyntax(%q) = false, want true", expr)
		}
	}

	// Plain unescaped browser UAs without operators or escapes still bypass evaluation.
	for _, plain := range []string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36",
		"Mozilla/5.0 [FBAN/FBIOS;FBAV/430.0.0.36.117]",
	} {
		if HasUAExpressionSyntax(plain) {
			t.Fatalf("HasUAExpressionSyntax(%q) = true, want false", plain)
		}
	}

	// Safe composition when embedded next to live operators.
	composed := EscapeUATemplate("SHUFFLE") + "(Alpha|Beta)-" + EscapeUATemplate("RANDOM") + "(1|2)"
	out, err := EvaluateUAExpr(composed, rng, DefaultMaxUAOutputLen)
	if err != nil {
		t.Fatalf("EvaluateUAExpr(composed) error: %v", err)
	}
	if !strings.HasPrefix(out, "SHUFFLE") || (!strings.Contains(out, "Alpha-RANDOM") && !strings.Contains(out, "Beta-RANDOM")) {
		t.Fatalf("composed template evaluated unexpectedly: %q (composed=%q)", out, composed)
	}
}

func TestPropertyEscapeUATemplateRoundTrip(t *testing.T) {
	tokens := []string{
		`\`, `\\`, `(`, `)`, `[`, `]`, `{`, `}`, `|`,
		"RANDOM", "RANDOM(6)", "RANDOM(1)", "SHUFFLE", "SHUFFLE(abc)", "SHUFFLE(a|b)",
		"0-9", "a-z", "1,2", "/", ";", ":", "=", ",", " ", "Player", "看电视", "v1.2",
	}
	rng := rand.New(rand.NewPCG(2026, 1209))
	sess := NewUASession()

	for trial := range 1000 {
		var b strings.Builder
		partCount := 1 + rng.IntN(10)
		for range partCount {
			tok := tokens[rng.IntN(len(tokens))]
			if b.Len()+len(tok) > 180 {
				break
			}
			b.WriteString(tok)
		}
		s := strings.TrimSpace(b.String())
		if s == "" {
			continue
		}
		escaped := EscapeUATemplate(s)
		if err := ValidateUAExpr(escaped); err != nil {
			t.Fatalf("trial %d ValidateUAExpr(%q -> %q): %v", trial, s, escaped, err)
		}
		evalOut, err := EvaluateUAExpr(escaped, rng, DefaultMaxUAOutputLen)
		if err != nil {
			t.Fatalf("trial %d EvaluateUAExpr(%q -> %q): %v", trial, s, escaped, err)
		}
		if evalOut != s {
			t.Fatalf("trial %d EvaluateUAExpr(%q -> %q) = %q", trial, s, escaped, evalOut)
		}
		resOut := sess.Resolve(escaped)
		if resOut != s {
			t.Fatalf("trial %d UASession.Resolve(%q -> %q) = %q", trial, s, escaped, resOut)
		}
	}
}

func FuzzEscapeUATemplateRoundTrip(f *testing.F) {
	seeds := []string{
		"Player (Mac|Win) [HD]",
		"App RANDOM(6)",
		"App RANDOM",
		"SHUFFLE(a,b)",
		`a\b(c|d)[e-f]{2}RANDOMSHUFFLE(x)`,
		`\\\(((|||)))[[[{{{}}}]]]`,
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if !utf8.ValidString(raw) || strings.ContainsFunc(raw, isUAControlRune) {
			return
		}
		s := strings.TrimFunc(raw, unicode.IsSpace)
		if s == "" || len(s) > DefaultMaxUAOutputLen {
			return
		}
		escaped := EscapeUATemplate(s)
		if len(escaped) > maxUAExprInputBytes {
			return
		}
		got, err := EvaluateUAExpr(escaped, rand.New(rand.NewPCG(1, 2)), DefaultMaxUAOutputLen)
		if err != nil {
			t.Fatalf("EvaluateUAExpr(EscapeUATemplate(%q)) error: %v", s, err)
		}
		if got != s {
			t.Fatalf("EvaluateUAExpr(EscapeUATemplate(%q)) = %q", s, got)
		}
		if resolved := NewUASession().Resolve(escaped); resolved != s {
			t.Fatalf("UASession.Resolve(EscapeUATemplate(%q)) = %q", s, resolved)
		}
	})
}
