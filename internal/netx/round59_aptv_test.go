package netx

import (
	"errors"
	"regexp"
	"testing"
)

// TestRound59DecimalRandomToken pins APTV Ch. 6.3: RANDOM generates decimal
// digits, not hexadecimal characters.
func TestRound59DecimalRandomToken(t *testing.T) {
	withLength := regexp.MustCompile(`^App/[0-9]{8}$`)
	for i := 0; i < 64; i++ {
		got, err := EvaluateUAExpr("App/RANDOM(8)", nil, DefaultMaxUAOutputLen)
		if err != nil {
			t.Fatalf("EvaluateUAExpr(RANDOM(8)) iter %d: %v", i, err)
		}
		if !withLength.MatchString(got) {
			t.Fatalf("RANDOM(8) iter %d = %q, want 8 decimal digits", i, got)
		}
	}

	standalone := regexp.MustCompile(`^[0-9]{8}$`)
	for i := 0; i < 64; i++ {
		got, err := EvaluateUAExpr("RANDOM", nil, DefaultMaxUAOutputLen)
		if err != nil {
			t.Fatalf("EvaluateUAExpr(RANDOM) iter %d: %v", i, err)
		}
		if !standalone.MatchString(got) {
			t.Fatalf("standalone RANDOM iter %d = %q, want 8 decimal digits", i, got)
		}
	}
}

// TestRound59LiteralParensSurviveExpressionExpansion pins APTV Ch. 6.3: browser
// UA parentheses are literal text; only a top-level '|' or a trailing quantifier
// makes "(...)" an expression group.
func TestRound59LiteralParensSurviveExpressionExpansion(t *testing.T) {
	const ua = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Chrome/[0-9]{2}"
	want := regexp.MustCompile(`^Mozilla/5\.0 \(Macintosh; Intel Mac OS X 10_15_7\) AppleWebKit/605\.1\.15 \(KHTML, like Gecko\) Chrome/[0-9]{2}$`)
	if !HasUAExpressionSyntax(ua) {
		t.Fatalf("expected HasUAExpressionSyntax(%q) == true", ua)
	}
	if err := ValidateUAExpr(ua); err != nil {
		t.Fatalf("ValidateUAExpr rejected a browser UA with a random suffix: %v", err)
	}
	for i := 0; i < 32; i++ {
		got, err := EvaluateUAExpr(ua, nil, DefaultMaxUAOutputLen)
		if err != nil {
			t.Fatalf("EvaluateUAExpr iter %d: %v", i, err)
		}
		if !want.MatchString(got) {
			t.Fatalf("iter %d = %q, want parentheses preserved: %s", i, got, want)
		}
	}

	// Nested literal parentheses are preserved as-is too.
	if got, err := EvaluateUAExpr("X (a (b) c) Y", nil, DefaultMaxUAOutputLen); err != nil || got != "X (a (b) c) Y" {
		t.Fatalf("nested literal parens = (%q, %v), want verbatim", got, err)
	}
	// A literal '(' without expression syntax still passes through untouched.
	if got, err := EvaluateUAExpr("CustomPlayer/2.0 (Linux; Android 14)", nil, DefaultMaxUAOutputLen); err != nil || got != "CustomPlayer/2.0 (Linux; Android 14)" {
		t.Fatalf("literal parens = (%q, %v), want verbatim", got, err)
	}
}

// TestRound59ParenExpressionGroupsStillWork keeps the APTV grouping forms
// working: a top-level alternative and a quantifier after the group.
func TestRound59ParenExpressionGroupsStillWork(t *testing.T) {
	for i := 0; i < 32; i++ {
		got, err := EvaluateUAExpr("Foo/(a|b)", nil, DefaultMaxUAOutputLen)
		if err != nil {
			t.Fatalf("EvaluateUAExpr(Foo/(a|b)) iter %d: %v", i, err)
		}
		if got != "Foo/a" && got != "Foo/b" {
			t.Fatalf("alternation group iter %d = %q, want Foo/a or Foo/b", i, got)
		}
		if got, err := EvaluateUAExpr("(ab){2}", nil, DefaultMaxUAOutputLen); err != nil || got != "abab" {
			t.Fatalf("quantified group = (%q, %v), want abab", got, err)
		}
	}

	// Unbalanced parentheses remain syntax errors (the historical behavior).
	for _, expr := range []string{"(unclosed", "a)"} {
		_, err := EvaluateUAExpr(expr, nil, DefaultMaxUAOutputLen)
		var ue *UAExprError
		if !errors.As(err, &ue) || ue.Kind != ErrUAInvalidSyntax {
			t.Fatalf("EvaluateUAExpr(%q) err = %v, want invalidSyntax", expr, err)
		}
	}
}
