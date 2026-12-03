package model

import "testing"

// TestWave5Review7DedicatedHeaderFieldsUseResolverTrim covers Review #7 finding 4. The playback
// resolver ignores a dedicated http-user-agent/http-referrer that is blank under
// strings.TrimSpace. The channel fingerprint must apply the same rule: an NBSP-only dedicated
// User-Agent must not override the raw in-header User-Agent, or two routes whose raw agents
// differ would acquire one key and adding the second favorite would remove the first. Raw header
// parsing keeps the request parser's ASCII-only padding rules.
func TestWave5Review7DedicatedHeaderFieldsUseResolverTrim(t *testing.T) {
	base := Channel{KeyName: "Review 7", KeyURL: "https://review7.example/live.m3u8"}
	withRawAgent := func(agent string) Channel {
		ch := base.Clone()
		ch[KeyHTTPHeader] = "User-Agent: " + agent
		ch[KeyHTTPUserAgent] = " " // NBSP only: the resolver treats this as unset.
		return ch
	}
	agentA := withRawAgent("Agent-A")
	agentB := withRawAgent("Agent-B")

	if got := agentA.RequestHeaderIdentity(); got != "hdr:user-agent: Agent-A" {
		t.Fatalf("agent A identity = %q, want the raw User-Agent preserved", got)
	}
	if agentA.RequestHeaderIdentity() == agentB.RequestHeaderIdentity() {
		t.Fatalf("NBSP-only dedicated User-Agent collapsed distinct raw agents onto %q",
			agentA.RequestHeaderIdentity())
	}
	if agentA.Key() == agentB.Key() {
		t.Fatal("channels with distinct raw User-Agent values share a key")
	}

	// A dedicated Referer holding only NBSP is likewise unset for both the resolver and the key.
	withRawReferer := func(referer string) Channel {
		ch := base.Clone()
		ch[KeyHTTPHeader] = "Referer: " + referer
		ch[KeyHTTPReferrer] = " "
		return ch
	}
	refA := withRawReferer("https://a.example/")
	refB := withRawReferer("https://b.example/")
	if refA.RequestHeaderIdentity() == refB.RequestHeaderIdentity() {
		t.Fatalf("NBSP-only dedicated Referer collapsed distinct raw referers onto %q",
			refA.RequestHeaderIdentity())
	}

	// A channel whose only dedicated header values are blank has no header identity at all.
	blankOnly := base.Clone()
	blankOnly[KeyHTTPUserAgent] = " "
	blankOnly[KeyHTTPReferrer] = "   "
	if got := blankOnly.RequestHeaderIdentity(); got != "" {
		t.Fatalf("blank dedicated fields produced identity %q, want none", got)
	}

	// ASCII padding around a real dedicated value is still insignificant.
	padded := base.Clone()
	padded[KeyHTTPUserAgent] = " \tAgent-A \t "
	trimmed := base.Clone()
	trimmed[KeyHTTPUserAgent] = "Agent-A"
	if padded.RequestHeaderIdentity() != trimmed.RequestHeaderIdentity() {
		t.Fatalf("dedicated User-Agent padding changed the identity: %q vs %q",
			padded.RequestHeaderIdentity(), trimmed.RequestHeaderIdentity())
	}
}
