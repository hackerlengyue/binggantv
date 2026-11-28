package netx

import (
	"regexp"
	"strings"
	"testing"
)

func TestRound54RealWorldBracketedUAPassesThroughVerbatim(t *testing.T) {
	// Real-world Facebook iOS in-app User-Agent (~240 bytes) with bracketed [FBAN/...] metadata.
	fbIOSUA := "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 [FBAN/FBIOS;FBAV/430.0.0.36.117;FBBV/508294270;FBDV/iPhone15,2;FBMD/iPhone;FBSN/iOS;FBSV/17.0;FBSS/3;FBID/phone;FBLC/en_US;FBOP/5]"
	fbAndroidUA := "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/120.0.0.0 Mobile Safari/537.36 [FB_IAB/FB4A;FBAV/430.0.0.23.113;]"
	ipv6BotUA := "MyBot/1.0 (+http://[2001:db8::1]/bot)"
	spacedBracketUA := "CustomPlayer/2.0 (Linux; Android 14) [Build 2026]"
	unclosedBracketUA := "CustomPlayer/2.0 [beta"

	sess := NewUASession()
	for _, tc := range []struct {
		name string
		ua   string
	}{
		{name: "facebook_ios", ua: fbIOSUA},
		{name: "facebook_android", ua: fbAndroidUA},
		{name: "ipv6_bot", ua: ipv6BotUA},
		{name: "spaced_bracket", ua: spacedBracketUA},
		{name: "unclosed_bracket", ua: unclosedBracketUA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if HasUAExpressionSyntax(tc.ua) {
				t.Fatalf("expected HasUAExpressionSyntax == false for literal UA %q", tc.ua)
			}
			if got := sess.Resolve(tc.ua); got != tc.ua {
				t.Fatalf("UASession.Resolve altered literal UA:\ngot:  %q (len=%d)\nwant: %q (len=%d)", got, len(got), tc.ua, len(tc.ua))
			}
			if err := ValidateUAExpr(tc.ua); err != nil {
				t.Fatalf("ValidateUAExpr rejected literal UA: %v", err)
			}
		})
	}
}

func TestRound54UAExpressionsStillEvaluate(t *testing.T) {
	sess := NewUASession()

	cases := []struct {
		expr    string
		pattern *regexp.Regexp
	}{
		{expr: `[0-9]{4}`, pattern: regexp.MustCompile(`^[0-9]{4}$`)},
		{expr: `[a-f]{3}`, pattern: regexp.MustCompile(`^[a-f]{3}$`)},
		{expr: `[a-f0-9]{8}`, pattern: regexp.MustCompile(`^[a-f0-9]{8}$`)},
		{expr: `[A-Za-z]`, pattern: regexp.MustCompile(`^[A-Za-z]$`)},
		{expr: `Foo/(a|b)`, pattern: regexp.MustCompile(`^Foo/(a|b)$`)},
		{expr: `App/RANDOM(6)`, pattern: regexp.MustCompile(`^App/[0-9a-f]{6}$`)},
		{expr: `App/SHUFFLE(abc)`, pattern: regexp.MustCompile(`^App/[abc]{3}$`)},
	}

	for _, tc := range cases {
		t.Run(tc.expr, func(t *testing.T) {
			if !HasUAExpressionSyntax(tc.expr) {
				t.Fatalf("expected HasUAExpressionSyntax(%q) == true", tc.expr)
			}
			if err := ValidateUAExpr(tc.expr); err != nil {
				t.Fatalf("ValidateUAExpr(%q) failed: %v", tc.expr, err)
			}
			got := sess.Resolve(tc.expr)
			if got == tc.expr && !strings.HasPrefix(tc.expr, "Foo/") {
				t.Fatalf("expected expression %q to expand, got verbatim %q", tc.expr, got)
			}
			if !tc.pattern.MatchString(got) {
				t.Fatalf("resolved %q -> %q does not match %s", tc.expr, got, tc.pattern)
			}
			if again := sess.Resolve(tc.expr); again != got {
				t.Fatalf("UASession.Resolve not stable: first=%q second=%q", got, again)
			}
		})
	}

	// Keyword detection still triggers for RANDOM(...) forms as well.
	if !HasUAExpressionSyntax("RANDOM(1,9)") {
		t.Fatal("expected HasUAExpressionSyntax(\"RANDOM(1,9)\") == true")
	}
	if !HasUAExpressionSyntax("[]") {
		t.Fatal("expected HasUAExpressionSyntax(\"[]\") == true")
	}
	if err := ValidateUAExpr("[]"); err == nil {
		t.Fatal("expected ValidateUAExpr(\"[]\") to report empty character class error")
	}
}

func TestRound54MixedLiteralBracketsAndCharClassExpression(t *testing.T) {
	expr := "Player/1.0 [APP/1.0;OS/2.0] Build/[0-9]{2}"
	if !HasUAExpressionSyntax(expr) {
		t.Fatalf("expected HasUAExpressionSyntax(%q) == true", expr)
	}
	if err := ValidateUAExpr(expr); err != nil {
		t.Fatalf("ValidateUAExpr(%q) failed: %v", expr, err)
	}

	const wantPrefix = "Player/1.0 [APP/1.0;OS/2.0] Build/"
	wantPattern := regexp.MustCompile(`^Player/1\.0 \[APP/1\.0;OS/2\.0\] Build/[0-9]{2}$`)

	sess := NewUASession()
	resolved := sess.Resolve(expr)
	if !strings.HasPrefix(resolved, wantPrefix) || !wantPattern.MatchString(resolved) {
		t.Fatalf("UASession.Resolve(%q) = %q, want prefix %q + 2 digits", expr, resolved, wantPrefix)
	}
	if again := sess.Resolve(expr); again != resolved {
		t.Fatalf("UASession.Resolve not stable: first=%q second=%q", resolved, again)
	}

	// Verify repeated direct evaluations preserve literal brackets while randomizing the suffix.
	for i := 0; i < 10; i++ {
		got, err := EvaluateUAExpr(expr, nil, DefaultMaxUAOutputLen)
		if err != nil {
			t.Fatalf("EvaluateUAExpr(%q) iter %d error: %v", expr, i, err)
		}
		if !wantPattern.MatchString(got) {
			t.Fatalf("EvaluateUAExpr(%q) iter %d = %q, want match %s", expr, i, got, wantPattern)
		}
	}

	// Trailing unclosed literal bracket alongside a valid char class expression.
	unclosedExpr := "Build/[0-9]{2} [beta"
	unclosedPattern := regexp.MustCompile(`^Build/[0-9]{2} \[beta$`)
	if got, err := EvaluateUAExpr(unclosedExpr, nil, DefaultMaxUAOutputLen); err != nil || !unclosedPattern.MatchString(got) {
		t.Fatalf("EvaluateUAExpr(%q) = (%q, %v), want match %s", unclosedExpr, got, err, unclosedPattern)
	}
}
