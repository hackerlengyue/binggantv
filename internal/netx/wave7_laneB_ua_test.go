package netx

import (
	"regexp"
	"testing"
)

func TestUAExpressionsRejectASCIIControlCharacters(t *testing.T) {
	for _, raw := range []string{"plain\r\n\x00UA", "\rplain UA\n", "RANDOM(3)\r\nUA", "RANDOM(\t3)", "[a\x00]", "[~-\u0080]"} {
		t.Run(raw, func(t *testing.T) {
			if err := ValidateUAExpr(raw); err == nil {
				t.Error("validation accepted a control character")
			}
			if _, err := ParseUAExpr(raw); err == nil {
				t.Error("parser accepted a control character")
			}
			if got, err := EvaluateUAExpr(raw, nil, 512); err == nil || got != "" {
				t.Errorf("evaluation returned %q, %v", got, err)
			}
		})
	}
	for r := rune(0); r <= 0x7f; r++ {
		if (r < 0x20 || r == 0x7f) && NewUASession().Resolve("UA"+string(r)) != "" {
			t.Errorf("session resolution accepted U+%04X", r)
		}
	}
	const valid = "播放器/é-RANDOM(4)-[一-丁]"
	if err := ValidateUAExpr(valid); err != nil {
		t.Fatal(err)
	}
	got, err := EvaluateUAExpr(valid, nil, 512)
	if err != nil || !regexp.MustCompile(`^播放器/é-[0-9]{4}-[一丁]$`).MatchString(got) {
		t.Errorf("valid UTF-8 template returned %q, %v", got, err)
	}
}
