package player

import "testing"

// TestSecEnginePolicyDropsInjectedUserAgentAndReferer covers SecAudit-11 P0-1 at
// the two top-level request fields: playlist- or portal-supplied values reach
// FFmpeg/AVPlayer verbatim, so a CRLF (response/request splitting) or NUL
// (truncation) must never survive planning.
func TestSecEnginePolicyDropsInjectedUserAgentAndReferer(t *testing.T) {
	injected := []string{
		"kankan/1.0\r\nX-Injected: 1",
		"kankan/1.0\nX-Injected: 1",
		"kankan/1.0\rX-Injected: 1",
		"kankan/1.0\x00hidden",
		"\r\nkankan/1.0",
		"kankan/1.0\r\n",
		"   ",
		"",
	}
	for _, in := range injected {
		t.Run("value", func(t *testing.T) {
			req := PlanNativeOpenRequest(NativeOpenConfig{UserAgent: in, Referer: in})
			if req.UserAgent != "" {
				t.Fatalf("UserAgent kept %q", req.UserAgent)
			}
			if req.Referer != "" {
				t.Fatalf("Referer kept %q", req.Referer)
			}
		})
	}

	t.Run("valid values survive trimmed", func(t *testing.T) {
		req := PlanNativeOpenRequest(NativeOpenConfig{
			UserAgent: "  kankan/1.0 (MAG250)  ",
			Referer:   "\thttp://portal.example/ \t",
		})
		if want := "kankan/1.0 (MAG250)"; req.UserAgent != want {
			t.Fatalf("UserAgent = %q, want %q", req.UserAgent, want)
		}
		if want := "http://portal.example/"; req.Referer != want {
			t.Fatalf("Referer = %q, want %q", req.Referer, want)
		}
	})

}

// TestSecEnginePolicyDropsInjectedHeaders covers the map half of the same fix.
func TestSecEnginePolicyDropsInjectedHeaders(t *testing.T) {
	req := PlanNativeOpenRequest(NativeOpenConfig{Headers: map[string]string{
		"X-Token":    "secret",
		"User-Agent": "binggantv/1.0",
		"Referer":    "http://portal.example/",
		"X-CRLF":     "secret\r\nX-Injected: 1",
		"X-LF":       "secret\nX-Injected: 1",
		"X-NUL":      "secret\x00tail",
		"X-Blank":    "   ",
	}})

	valid := map[string]string{
		"X-Token":    "secret",
		"User-Agent": "binggantv/1.0",
		"Referer":    "http://portal.example/",
	}
	for k, want := range valid {
		if got := req.Headers[k]; got != want {
			t.Fatalf("Headers[%q] = %q, want %q", k, got, want)
		}
	}
	for _, k := range []string{"X-CRLF", "X-LF", "X-NUL", "X-Blank"} {
		if got, ok := req.Headers[k]; ok {
			t.Fatalf("Headers[%q] = %q, want dropped", k, got)
		}
	}
	if len(req.Headers) != len(valid) {
		t.Fatalf("Headers = %#v, want only %d valid entries", req.Headers, len(valid))
	}
}

// TestSecEnginePolicyDropsBlockedHeaders verifies the second half of the map
// rule: framing, hop-by-hop and proxy headers belong to the HTTP stack, so an
// upstream playlist cannot set them, in any letter case.
func TestSecEnginePolicyDropsBlockedHeaders(t *testing.T) {
	blocked := []string{
		"Host", "host", "HOST",
		"Content-Length", "content-length",
		"Transfer-Encoding", "TRANSFER-ENCODING",
		"Connection", "connection",
		"Keep-Alive", "keep-alive",
		"Proxy-Connection", "Proxy-Authorization", "proxy-authorization", "Proxy-Authenticate",
		"TE", "te", "Trailer", "Upgrade", "upgrade",
	}
	headers := map[string]string{"X-Allowed": "ok"}
	for _, k := range blocked {
		headers[k] = "attacker"
	}
	req := PlanNativeOpenRequest(NativeOpenConfig{Headers: headers})

	if got := req.Headers["X-Allowed"]; got != "ok" {
		t.Fatalf("Headers[\"X-Allowed\"] = %q, want %q", got, "ok")
	}
	for _, k := range blocked {
		if _, ok := req.Headers[k]; ok {
			t.Fatalf("blocked header %q survived planning: %#v", k, req.Headers)
		}
	}
	if len(req.Headers) != 1 {
		t.Fatalf("Headers = %#v, want only X-Allowed", req.Headers)
	}
}

// TestSecEnginePolicyDropsMalformedHeaderNames makes sure an invalid field name
// is rejected before it can be spliced into a request line.
func TestSecEnginePolicyDropsMalformedHeaderNames(t *testing.T) {
	for _, k := range []string{"X-Bad Name", "X-Bad:Name", "X-Bad\r\nName", " X-Leading", "X-Trailing ", ""} {
		req := PlanNativeOpenRequest(NativeOpenConfig{Headers: map[string]string{
			k:         "value",
			"X-Good":  "value",
			"X-Good2": "value",
		}})
		if _, ok := req.Headers[k]; ok {
			t.Fatalf("malformed header name %q survived planning: %#v", k, req.Headers)
		}
		if req.Headers["X-Good"] != "value" || req.Headers["X-Good2"] != "value" {
			t.Fatalf("valid headers were dropped for key %q: %#v", k, req.Headers)
		}
	}
}

// TestSecEnginePolicyAllHeadersDroppedNormalizesToNil keeps the documented
// contract that an unusable header set is indistinguishable from none, so every
// backend takes its "no extra headers" path.
func TestSecEnginePolicyAllHeadersDroppedNormalizesToNil(t *testing.T) {
	req := PlanNativeOpenRequest(NativeOpenConfig{Headers: map[string]string{
		"Host":    "evil.example",
		"X-CRLF?": "a\r\nb",
		"X-Blank": "  ",
	}})
	if req.Headers != nil {
		t.Fatalf("Headers = %#v, want nil", req.Headers)
	}
}
