package browser

import (
	"strings"
	"testing"
)

// TestRound58CollectorStripsControlBytesFromContext ensures page-controlled Referer, UA and
// title values cannot carry CRLF/NUL/DEL injection bytes into collected streams.
func TestRound58CollectorStripsControlBytesFromContext(t *testing.T) {
	c := NewStreamCollector()
	added := c.Add(SniffedStream{
		URL:       "https://cdn.example.com/live/index.m3u8",
		Referer:   "https://page.example/\r\nX-Injected: 1",
		UserAgent: "Evil/1.0\x00\r\nX: y",
		PageTitle: "Title\r\nSet-Cookie: x=1\x7f",
		Format:    "hls",
		Kind:      StreamPrimary,
	})
	if !added {
		t.Fatal("Add should collect the stream")
	}
	list := c.List()
	if len(list) != 1 {
		t.Fatalf("collected %d streams, want 1", len(list))
	}
	got := list[0]
	if want := "https://page.example/X-Injected: 1"; got.Referer != want {
		t.Errorf("Referer = %q, want %q", got.Referer, want)
	}
	if want := "Evil/1.0X: y"; got.UserAgent != want {
		t.Errorf("UserAgent = %q, want %q", got.UserAgent, want)
	}
	if want := "TitleSet-Cookie: x=1"; got.PageTitle != want {
		t.Errorf("PageTitle = %q, want %q", got.PageTitle, want)
	}
	for name, value := range map[string]string{
		"Referer":   got.Referer,
		"UserAgent": got.UserAgent,
		"PageTitle": got.PageTitle,
	} {
		if strings.ContainsAny(value, "\r\n\x00\x7f") {
			t.Errorf("%s still carries control bytes: %q", name, value)
		}
	}
}

// TestRound58ParseSniffedJSONStripsContextControlBytes covers the Go-side context values fed
// to ParseSniffedJSON (page URL, title, UA), which also originate from the untrusted page.
func TestRound58ParseSniffedJSONStripsContextControlBytes(t *testing.T) {
	streams := ParseSniffedJSON(
		`[{"url":"https://cdn.example.com/live/index.m3u8"}]`,
		"https://page.example/watch\r\nX-Injected: 1",
		"T\x00itle\r\nSet-Cookie: a=b",
		"UA/1.0\r\nX-Injected: 1\x7f",
	)
	if len(streams) != 1 {
		t.Fatalf("parsed %d streams, want 1", len(streams))
	}
	got := streams[0]
	if want := "https://page.example/watchX-Injected: 1"; got.Referer != want {
		t.Errorf("Referer = %q, want %q", got.Referer, want)
	}
	if want := "TitleSet-Cookie: a=b"; got.PageTitle != want {
		t.Errorf("PageTitle = %q, want %q", got.PageTitle, want)
	}
	if want := "UA/1.0X-Injected: 1"; got.UserAgent != want {
		t.Errorf("UserAgent = %q, want %q", got.UserAgent, want)
	}
}

// TestRound58ParseSniffedJSONRejectsOversizedInput proves the 512 KiB guard runs before
// json.Unmarshal: a syntactically valid but oversized capture yields nothing.
func TestRound58ParseSniffedJSONRejectsOversizedInput(t *testing.T) {
	padding := strings.Repeat(" ", 512<<10)
	huge := "[" + padding + `{"url":"https://cdn.example.com/live/index.m3u8"}` + padding + "]"
	if len(huge) <= 512<<10 {
		t.Fatalf("test input is only %d bytes, need > %d", len(huge), 512<<10)
	}
	if got := ParseSniffedJSON(huge, "https://page.example/", "t", "ua"); len(got) != 0 {
		t.Fatalf("oversized JSON produced %d streams, want none", len(got))
	}

	// A payload just under the cap still parses, so the guard does not truncate normal use.
	small := `[{"url":"https://cdn.example.com/live/index.m3u8"}]`
	if got := ParseSniffedJSON(small, "https://page.example/", "t", "ua"); len(got) != 1 {
		t.Fatalf("small JSON produced %d streams, want 1", len(got))
	}
}

// TestRound58DrainSniffedJSBounded pins both JS-side caps: at most 128 items are copied and
// the serialized payload stops growing at ~256 KiB before it reaches the Go backend.
func TestRound58DrainSniffedJSBounded(t *testing.T) {
	drain := DrainSniffedJS()
	for _, marker := range []string{
		"__kankanSniffed",
		"slice(0, 128)",
		"MAX_CHARS",
		"262144",
		"JSON.stringify",
	} {
		if !strings.Contains(drain, marker) {
			t.Errorf("drain script missing bound marker %q", marker)
		}
	}
	if strings.Contains(drain, "</script") {
		t.Fatal("drain script must not contain a closing script tag")
	}
}

// TestRound58PreloadObserverAvoidsFullDOMScans verifies attribute mutations inspect their
// target directly and childList mutations skip non-element nodes before scanning.
func TestRound58PreloadObserverAvoidsFullDOMScans(t *testing.T) {
	preload := SnifferPreloadScript()
	for _, marker := range []string{
		"reportMediaElement(mutation.target)",
		"node.nodeType !== 1",
		"function reportMediaElement",
	} {
		if !strings.Contains(preload, marker) {
			t.Errorf("preload script missing mutation guard %q", marker)
		}
	}
	// The attributes branch must not fall back to a subtree-wide querySelectorAll (the
	// comment above it may mention the API, so look for an actual call).
	attributesBranch := preload[strings.Index(preload, `mutation.type === "attributes"`):]
	if idx := strings.Index(attributesBranch, "continue;"); idx >= 0 {
		attributesBranch = attributesBranch[:idx]
	}
	if strings.Contains(attributesBranch, ".querySelectorAll(") {
		t.Error("attributes branch still runs querySelectorAll on each mutation")
	}
}
