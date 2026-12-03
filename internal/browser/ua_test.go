package browser

import (
	"errors"
	"strings"
	"testing"
)

func TestUAPresetsCatalogAndAllowlist(t *testing.T) {
	presets := UAPresets()
	wantIDs := []string{
		UAPresetDefault,
		UAPresetDesktopChrome,
		UAPresetDesktopSafari,
		UAPresetMobileIOS,
		UAPresetMobileAndroid,
		UAPresetCustom,
	}
	if len(presets) != len(wantIDs) {
		t.Fatalf("UAPresets() len = %d, want %d", len(presets), len(wantIDs))
	}
	for i, want := range wantIDs {
		if presets[i].ID != want {
			t.Errorf("presets[%d].ID = %q, want %q", i, presets[i].ID, want)
		}
		if presets[i].LabelKey == "" {
			t.Errorf("preset %q missing LabelKey", want)
		}
		if want != UAPresetDefault && want != UAPresetCustom {
			if presets[i].UserAgent == "" {
				t.Errorf("built-in preset %q has empty UserAgent", want)
			}
			if HasUAControlChar(presets[i].UserAgent) {
				t.Errorf("built-in preset %q contains control chars", want)
			}
		}
	}
	// Returned slice must be a defensive copy.
	presets[0].ID = "mutated"
	if UAPresets()[0].ID != UAPresetDefault {
		t.Fatal("UAPresets() exposed internal slice")
	}

	if got := NormalizeUAPreset("  mobile_ios "); got != UAPresetMobileIOS {
		t.Fatalf("NormalizeUAPreset(mobile_ios) = %q", got)
	}
	if got := NormalizeUAPreset("evil_preset"); got != UAPresetDefault {
		t.Fatalf("NormalizeUAPreset(unknown) = %q, want %q", got, UAPresetDefault)
	}
}

func TestValidateCustomUALiteralAndControlGuards(t *testing.T) {
	// Valid literal UA with brackets/parens must remain literal (never evaluated as random UA expr).
	literal := "  MyBrowser/1.0 (Test [0-9] (a|b))  "
	cleaned, err := ValidateCustomUA(literal)
	if err != nil {
		t.Fatalf("ValidateCustomUA(valid) unexpected error: %v", err)
	}
	if cleaned != "MyBrowser/1.0 (Test [0-9] (a|b))" {
		t.Fatalf("ValidateCustomUA(valid) = %q", cleaned)
	}

	// Exact 512-byte boundary succeeds; 513 bytes rejected.
	maxUA := strings.Repeat("A", MaxCustomUALen)
	if got, err := ValidateCustomUA(maxUA); err != nil || len(got) != MaxCustomUALen {
		t.Fatalf("ValidateCustomUA(512 bytes) = (%d, %v)", len(got), err)
	}
	if _, err := ValidateCustomUA(strings.Repeat("A", MaxCustomUALen+1)); !errors.Is(err, ErrCustomUATooLong) {
		t.Fatalf("ValidateCustomUA(513 bytes) err = %v, want ErrCustomUATooLong", err)
	}

	// Empty and spaces-only rejected.
	for _, raw := range []string{"", "   ", "\u00a0\u3000"} {
		if _, err := ValidateCustomUA(raw); !errors.Is(err, ErrCustomUAEmpty) {
			t.Fatalf("ValidateCustomUA(%q) err = %v, want ErrCustomUAEmpty", raw, err)
		}
	}

	// ASCII & Unicode control characters rejected before trimming.
	badInputs := []string{
		"UA\r\nX-Injected: 1",
		"\nMozilla/5.0",
		"Mozilla/5.0\x00Tail",
		"Mozilla\t5.0",
		"Mozilla\x7f/5.0",
		"Mozilla\u0085/5.0",
		"Mozilla\u009b/5.0",
		"Mozilla\u2028/5.0",
		"Mozilla\u2029/5.0",
	}
	for _, raw := range badInputs {
		if _, err := ValidateCustomUA(raw); !errors.Is(err, ErrCustomUAControlChar) {
			t.Errorf("ValidateCustomUA(%q) err = %v, want ErrCustomUAControlChar", raw, err)
		}
	}
}

func TestResolveUAAndConfigJSONRoundTrip(t *testing.T) {
	if ua, p := ResolveUA(UAPresetDefault, "ignored"); ua != "" || p != UAPresetDefault {
		t.Fatalf("ResolveUA(default) = (%q, %q)", ua, p)
	}
	if ua, p := ResolveUA(UAPresetMobileIOS, ""); p != UAPresetMobileIOS || !strings.Contains(ua, "iPhone") {
		t.Fatalf("ResolveUA(mobile_ios) = (%q, %q)", ua, p)
	}
	if ua, p := ResolveUA(UAPresetCustom, "CustomAgent/2.0"); p != UAPresetCustom || ua != "CustomAgent/2.0" {
		t.Fatalf("ResolveUA(custom valid) = (%q, %q)", ua, p)
	}
	// Invalid custom UA safely falls back to default.
	if ua, p := ResolveUA(UAPresetCustom, "Bad\r\nAgent"); p != UAPresetDefault || ua != "" {
		t.Fatalf("ResolveUA(custom invalid) = (%q, %q)", ua, p)
	}

	encoded, err := MarshalUAConfigJSON(UAConfig{
		Preset: UAPresetCustom,
		Custom: "  DemoUA/3.1  ",
	})
	if err != nil {
		t.Fatalf("MarshalUAConfigJSON: %v", err)
	}
	decoded := ParseUAConfigJSON(encoded)
	if decoded.Preset != UAPresetCustom || decoded.Custom != "DemoUA/3.1" {
		t.Fatalf("ParseUAConfigJSON roundtrip = %+v", decoded)
	}

	// Corrupt JSON and malicious persisted fields degrade safely.
	if cfg := ParseUAConfigJSON("{not-json"); cfg.Preset != UAPresetDefault || cfg.Custom != "" {
		t.Fatalf("ParseUAConfigJSON(corrupt) = %+v", cfg)
	}
	if cfg := ParseUAConfigJSON(`{"preset":"custom","custom":"bad\nua"}`); cfg.Preset != UAPresetDefault || cfg.Custom != "" {
		t.Fatalf("ParseUAConfigJSON(control) = %+v", cfg)
	}
}
