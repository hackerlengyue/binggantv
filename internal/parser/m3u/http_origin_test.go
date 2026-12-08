package m3u

import (
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
)

func parseSingleChannel(t *testing.T, playlist string) model.Channel {
	t.Helper()
	res, err := ParseString(playlist)
	if err != nil {
		t.Fatalf("ParseString: %v\n%s", err, playlist)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("parsed %d channels, want 1\n%s", len(res.Channels), playlist)
	}
	return res.Channels[0]
}

// Every http-origin source must end up as one regular Origin request header in
// the channel's http-header field, never as a literal "http-origin:" line.
func TestM3UHTTPOriginMergesIntoHTTPHeader(t *testing.T) {
	cases := []struct {
		name     string
		playlist string
		want     string
	}{
		{
			name:     "EXTVLCOPT",
			playlist: "#EXTM3U\n#EXTVLCOPT:http-origin=https://vlc.example\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8\n",
			want:     "Origin: https://vlc.example",
		},
		{
			name:     "EXTINF",
			playlist: "#EXTM3U\n#EXTINF:-1 http-origin=\"https://entry.example\",Ch\nhttps://cdn.example/live.m3u8\n",
			want:     "Origin: https://entry.example",
		},
		{
			name:     "EXTM3U",
			playlist: "#EXTM3U http-origin=\"https://global.example\"\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8\n",
			want:     "Origin: https://global.example",
		},
		{
			name:     "pipe option",
			playlist: "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|http-origin=https://pipe.example\n",
			want:     "Origin: https://pipe.example",
		},
		{
			name:     "entry attribute wins over playlist default",
			playlist: "#EXTM3U http-origin=\"https://global.example\"\n#EXTINF:-1 http-origin=\"https://entry.example\",Ch\nhttps://cdn.example/live.m3u8\n",
			want:     "Origin: https://entry.example",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := parseSingleChannel(t, tc.playlist)
			got := ch[model.KeyHTTPHeader]
			if got != tc.want {
				t.Fatalf("http-header = %q, want %q", got, tc.want)
			}
			if strings.Contains(strings.ToLower(got), "http-origin") {
				t.Fatalf("literal http-origin option leaked into http-header: %q", got)
			}
			for key := range ch {
				if strings.EqualFold(key, "http-origin") {
					t.Fatalf("http-origin was retained as its own channel field")
				}
			}
		})
	}
}

// A dedicated Origin header is folded into http-header together with other
// headers from the same line.
func TestM3UHTTPOriginJoinsExistingHTTPHeader(t *testing.T) {
	ch := parseSingleChannel(t, "#EXTM3U\n#EXTINF:-1 http-origin=\"https://origin.example\" http-header=\"X-Token: abc\",Ch\nhttps://cdn.example/live.m3u8\n")
	got := ch[model.KeyHTTPHeader]
	if !strings.Contains(got, "X-Token: abc") || !strings.Contains(got, "Origin: https://origin.example") {
		t.Fatalf("http-header = %q, want both headers", got)
	}
}

// The |http-origin= pipe option is the same Origin source as the #EXTINF
// attribute: it must respect an already-assigned Origin header instead of
// appending a second line for the same header name.
func TestM3UHTTPOriginPipeFollowsHeaderPrecedence(t *testing.T) {
	cases := []struct {
		name     string
		playlist string
		want     string
	}{
		{
			name:     "existing header wins",
			playlist: "#EXTM3U\n#EXTINF:-1 http-header=\"oRiGiN: https://existing.example\",Ch\nhttps://cdn.example/live.m3u8|http-origin=https://pipe.example\n",
			want:     "oRiGiN: https://existing.example",
		},
		{
			name:     "entry attribute wins",
			playlist: "#EXTM3U\n#EXTINF:-1 http-origin=\"https://entry.example\",Ch\nhttps://cdn.example/live.m3u8|http-origin=https://pipe.example\n",
			want:     "Origin: https://entry.example",
		},
		{
			name:     "other headers are joined once",
			playlist: "#EXTM3U\n#EXTINF:-1 http-header=\"X-Token: abc\",Ch\nhttps://cdn.example/live.m3u8|http-origin=https://pipe.example\n",
			want:     "X-Token: abc\nOrigin: https://pipe.example",
		},
		{
			name:     "explicit pipe Origin wins",
			playlist: "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|Origin=https%3A%2F%2Fexplicit.example&http-origin=https://pipe.example\n",
			want:     "Origin: https://explicit.example",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := parseSingleChannel(t, tc.playlist)
			if got := ch[model.KeyHTTPHeader]; got != tc.want {
				t.Fatalf("http-header = %q, want %q", got, tc.want)
			}
		})
	}
}

// An empty, whitespace-only, or malformed http-origin is ignored for every
// source; a syntactically valid Origin or the RFC 6454 "null" origin is
// accepted exactly once.
func TestM3UHTTPOriginValidatesEverySource(t *testing.T) {
	invalid := []struct {
		name     string
		playlist string
	}{
		{"pipe empty", "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|http-origin=\n"},
		{"pipe whitespace", "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|http-origin=%20\n"},
		{"pipe malformed", "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|http-origin=not%20an%20origin\n"},
		{"pipe with path", "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|http-origin=https%3A%2F%2Fpipe.example%2Flive\n"},
		{"entry empty", "#EXTM3U\n#EXTINF:-1 http-origin=\"\",Ch\nhttps://cdn.example/live.m3u8\n"},
		{"entry whitespace", "#EXTM3U\n#EXTINF:-1 http-origin=\"  \",Ch\nhttps://cdn.example/live.m3u8\n"},
		{"entry malformed", "#EXTM3U\n#EXTINF:-1 http-origin=\"not an origin\",Ch\nhttps://cdn.example/live.m3u8\n"},
		{"entry credentials", "#EXTM3U\n#EXTINF:-1 http-origin=\"https://user:pass@origin.example\",Ch\nhttps://cdn.example/live.m3u8\n"},
		{"exthm3u malformed", "#EXTM3U http-origin=\"ftp://origin.example\"\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8\n"},
		{"exthm3u control", "#EXTM3U http-origin=\"https://origin.example&#10;X-Injected: 1\"\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8\n"},
		{"extvlcopt malformed", "#EXTM3U\n#EXTVLCOPT:http-origin=not%20an%20origin\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8\n"},
		{"extvlcopt with path", "#EXTM3U\n#EXTVLCOPT:http-origin=https://origin.example/live\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8\n"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			ch := parseSingleChannel(t, tc.playlist)
			if got := ch[model.KeyHTTPHeader]; got != "" {
				t.Fatalf("http-header = %q, want the invalid Origin dropped", got)
			}
		})
	}

	valid := []struct {
		name     string
		playlist string
		want     string
	}{
		{"exthm3u origin", "#EXTM3U http-origin=\"https://origin.example\"\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8\n", "Origin: https://origin.example"},
		{"origin with port", "#EXTM3U\n#EXTINF:-1 http-origin=\"http://origin.example:8080\",Ch\nhttps://cdn.example/live.m3u8\n", "Origin: http://origin.example:8080"},
		{"null origin", "#EXTM3U\n#EXTINF:-1 http-origin=\"null\",Ch\nhttps://cdn.example/live.m3u8\n", "Origin: null"},
		{"padded origin", "#EXTM3U\n#EXTINF:-1 http-origin=\" https://origin.example \",Ch\nhttps://cdn.example/live.m3u8\n", "Origin: https://origin.example"},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			ch := parseSingleChannel(t, tc.playlist)
			got := ch[model.KeyHTTPHeader]
			if got != tc.want {
				t.Fatalf("http-header = %q, want %q", got, tc.want)
			}
			if strings.Count(strings.ToLower(got), "origin:") != 1 {
				t.Fatalf("http-header carries more than one Origin: %q", got)
			}
		})
	}
}

// XML numeric character references are decoded before the control scrub, so a
// control byte cannot ride into the channel map as literal entity text.
func TestM3UNumericCharacterReferencesDecoded(t *testing.T) {
	ch := parseSingleChannel(t, "#EXTM3U\n#EXTINF:-1 group-title=\"A&#0;B&#x0b;C&#127;D\",Ch\nhttps://cdn.example/live.m3u8\n")
	if got := ch[model.KeyGroupTitle]; got != "ABCD" {
		t.Fatalf("group-title = %q, want control references stripped", got)
	}

	ch = parseSingleChannel(t, "#EXTM3U\n#EXTINF:-1 tvg-name=\"A&#x0a;B&#9;C\",Ch\nhttps://cdn.example/live.m3u8\n")
	if got := ch[model.KeyTvgName]; got != "A B C" {
		t.Fatalf("tvg-name = %q, want decoded controls folded to spaces", got)
	}

	ch = parseSingleChannel(t, "#EXTM3U\n#EXTINF:-1 x-kankan-name=\"Wrapped&#x0a;Title\",Wrapped Title\nhttps://cdn.example/live.m3u8\n")
	if got := ch[model.KeyName]; got != "Wrapped\nTitle" {
		t.Fatalf("wrapped name = %q, want the decoded line break preserved", got)
	}

	ch = parseSingleChannel(t, "#EXTM3U\n#EXTINF:-1 group-title=\"&#65;&#x42;&#67;\",Ch\nhttps://cdn.example/live.m3u8\n")
	if got := ch[model.KeyGroupTitle]; got != "ABC" {
		t.Fatalf("group-title = %q, want decimal/hex scalar references decoded", got)
	}

	// Invalid or out-of-range references stay literal rather than corrupting
	// the value or decoding to a replacement character.
	ch = parseSingleChannel(t, "#EXTM3U\n#EXTINF:-1 group-title=\"&#xzz;&#;&#x110000;&#xD800;\",Ch\nhttps://cdn.example/live.m3u8\n")
	if got := ch[model.KeyGroupTitle]; got != "&#xzz;&#;&#x110000;&#xD800;" {
		t.Fatalf("group-title = %q, want invalid references kept literal", got)
	}

	// Control references decoded inside a header line must drop that line
	// instead of leaving the literal entity text in place.
	ch = parseSingleChannel(t, "#EXTM3U\n#EXTINF:-1 http-header=\"X-A: a&#0;b\",Ch\nhttps://cdn.example/live.m3u8\n")
	if got := ch[model.KeyHTTPHeader]; strings.Contains(got, "X-A") || strings.Contains(got, "&#0;") {
		t.Fatalf("http-header = %q, want the poisoned line dropped", got)
	}
}

// XML character references are decoded after the physical line was read, so
// the single-line scrub must run on the decoded value: an entity-encoded CR/LF
// or NUL must not reach the channel map, while a multi-line http-header keeps
// its decoded line breaks.
func TestM3UEntityControlsStrippedFromSingleLineAttrs(t *testing.T) {
	ch := parseSingleChannel(t, "#EXTM3U\n#EXTINF:-1 group-title=\"News&#10;HD\" tvg-name=\"A&#13;B\" catchup-source=\"plugin://x&#10;y\" http-header=\"X-A: 1&#10;X-B: 2\",Ch\nhttps://cdn.example/live.m3u8\n")
	for _, key := range []string{model.KeyGroupTitle, model.KeyTvgName, model.KeyCatchupSource} {
		if value := ch[key]; strings.ContainsFunc(value, isASCIIControl) {
			t.Fatalf("%s retained a decoded control character: %q", key, value)
		}
	}
	if got := ch[model.KeyGroupTitle]; got != "News HD" {
		t.Fatalf("group-title = %q, want %q", got, "News HD")
	}
	if got := ch[model.KeyTvgName]; got != "A B" {
		t.Fatalf("tvg-name = %q, want %q", got, "A B")
	}
	if got := ch[model.KeyCatchupSource]; got != "plugin://x y" {
		t.Fatalf("catchup-source = %q, want %q", got, "plugin://x y")
	}
	if got := ch[model.KeyHTTPHeader]; got != "X-A: 1\nX-B: 2" {
		t.Fatalf("http-header = %q, want the decoded multiline header", got)
	}

	nul := parseSingleChannel(t, "#EXTM3U\n#EXTINF:-1 group-title=\"News\x00HD\",Ch\nhttps://cdn.example/live.m3u8\n")
	if got := nul[model.KeyGroupTitle]; got != "NewsHD" {
		t.Fatalf("group-title with NUL = %q, want %q", got, "NewsHD")
	}
}

// A bare '#'/'?' marker or an ASCII control byte makes an http-origin value
// malformed for every source. The raw value is inspected before any trimming,
// so a trailing tab or VT is never silently repaired into a valid origin.
func TestM3UHTTPOriginRejectsMarkersAndControlBytes(t *testing.T) {
	invalid := []struct {
		name     string
		playlist string
	}{
		{"EXTHM3U empty fragment", "#EXTM3U http-origin=\"https://origin.example#\"\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8\n"},
		{"EXTHM3U empty query", "#EXTM3U http-origin=\"https://origin.example?\"\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8\n"},
		{"EXTHM3U trailing tab", "#EXTM3U http-origin=\"https://origin.example\t\"\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8\n"},
		{"EXTINF trailing tab", "#EXTM3U\n#EXTINF:-1 http-origin=\"https://origin.example\t\",Ch\nhttps://cdn.example/live.m3u8\n"},
		{"EXTVLCOPT unquoted tab", "#EXTM3U\n#EXTVLCOPT:http-origin=https://origin.example\t\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8\n"},
		{"EXTVLCOPT unquoted VT", "#EXTM3U\n#EXTVLCOPT:http-origin=https://origin.example\v\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8\n"},
		{"pipe encoded tab", "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|http-origin=https%3A%2F%2Forigin.example%09\n"},
		{"EXTHM3U inner control", "#EXTM3U http-origin=\"https://origin.example&#9;x\"\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8\n"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			ch := parseSingleChannel(t, tc.playlist)
			if got := ch[model.KeyHTTPHeader]; got != "" {
				t.Fatalf("http-header = %q, want the malformed Origin dropped", got)
			}
			for key := range ch {
				if strings.EqualFold(key, "http-origin") {
					t.Fatalf("http-origin was retained as its own channel field")
				}
			}
		})
	}
}

// An explicit channel or pipe Origin header overrides every dedicated origin
// source, and the playlist-wide #EXTM3U fallback is applied last, so no
// combination may produce a second Origin line.
func TestM3UHTTPOriginExplicitHeaderWinsWithoutDuplicates(t *testing.T) {
	cases := []struct {
		name     string
		playlist string
		want     string
	}{
		{
			name:     "explicit pipe Origin overrides global",
			playlist: "#EXTM3U http-origin=\"https://global.example\"\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|oRiGiN=https://explicit.example\n",
			want:     "oRiGiN: https://explicit.example",
		},
		{
			name:     "pipe option overrides global",
			playlist: "#EXTM3U http-origin=\"https://global.example\"\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|http-origin=https://pipe.example\n",
			want:     "Origin: https://pipe.example",
		},
		{
			name:     "explicit pipe Origin overrides entry attribute",
			playlist: "#EXTM3U\n#EXTINF:-1 http-origin=\"https://entry.example\",Ch\nhttps://cdn.example/live.m3u8|Origin=https%3A%2F%2Fexplicit.example\n",
			want:     "Origin: https://explicit.example",
		},
		{
			name:     "explicit pipe Origin overrides EXTVLCOPT",
			playlist: "#EXTM3U\n#EXTVLCOPT:http-origin=https://vlc.example\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|Origin=https%3A%2F%2Fexplicit.example\n",
			want:     "Origin: https://explicit.example",
		},
		{
			name:     "entry attribute still beats pipe option",
			playlist: "#EXTM3U http-origin=\"https://global.example\"\n#EXTINF:-1 http-origin=\"https://entry.example\",Ch\nhttps://cdn.example/live.m3u8|http-origin=https://pipe.example\n",
			want:     "Origin: https://entry.example",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := parseSingleChannel(t, tc.playlist)
			got := ch[model.KeyHTTPHeader]
			if got != tc.want {
				t.Fatalf("http-header = %q, want %q", got, tc.want)
			}
			if strings.Count(strings.ToLower(got), "origin:") != 1 {
				t.Fatalf("http-header carries more than one Origin: %q", got)
			}
		})
	}
}

// XML 1.0 §4.1 permits any number of leading zeros in a numeric character
// reference. They add no value, so the same decoding and control scrub applies
// to zero-padded decimal and hex references.
func TestM3UNumericCharacterReferencesWithLeadingZeros(t *testing.T) {
	cases := []struct {
		name     string
		playlist string
		want     string
	}{
		{"decimal NUL", "#EXTM3U\n#EXTINF:-1 group-title=\"A&#0000000000000;B\",Ch\nhttps://cdn.example/live.m3u8\n", "AB"},
		{"decimal A", "#EXTM3U\n#EXTINF:-1 group-title=\"&#0000000000065;\",Ch\nhttps://cdn.example/live.m3u8\n", "A"},
		{"hex VT", "#EXTM3U\n#EXTINF:-1 group-title=\"A&#x0000000000000b;B\",Ch\nhttps://cdn.example/live.m3u8\n", "AB"},
		{"hex A", "#EXTM3U\n#EXTINF:-1 group-title=\"&#x0000000000041;\",Ch\nhttps://cdn.example/live.m3u8\n", "A"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := parseSingleChannel(t, tc.playlist)
			if got := ch[model.KeyGroupTitle]; got != tc.want {
				t.Fatalf("group-title = %q, want %q", got, tc.want)
			}
		})
	}

	// Excess leading zeros on an out-of-range value stay literal.
	ch := parseSingleChannel(t, "#EXTM3U\n#EXTINF:-1 group-title=\"&#0001114112;\",Ch\nhttps://cdn.example/live.m3u8\n")
	if got := ch[model.KeyGroupTitle]; got != "&#0001114112;" {
		t.Fatalf("group-title = %q, want the out-of-range reference kept literal", got)
	}
}

// A literal tab, VT, or other whitespace control at the very end of a physical
// URI line is part of the final pipe option value. The route parser must keep
// that raw byte for origin validation instead of letting TrimSpace repair it
// into a well-formed Origin header; plain trailing spaces stay acceptable
// padding because normalizePlaylistOrigin tolerates them.
func TestM3UHTTPOriginPipeTrailingLineWhitespace(t *testing.T) {
	invalid := []struct {
		name     string
		playlist string
	}{
		{"tab LF", "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|http-origin=https://origin.example\t\n"},
		{"VT LF", "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|http-origin=https://origin.example\v\n"},
		{"form feed LF", "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|http-origin=https://origin.example\f\n"},
		{"tab CRLF", "#EXTM3U\r\n#EXTINF:-1,Ch\r\nhttps://cdn.example/live.m3u8|http-origin=https://origin.example\t\r\n"},
		{"VT CRLF", "#EXTM3U\r\n#EXTINF:-1,Ch\r\nhttps://cdn.example/live.m3u8|http-origin=https://origin.example\v\r\n"},
		{"tab after plain spaces", "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|http-origin=https://origin.example\t  \n"},
		{"tab after another option", "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|http-user-agent=UA&http-origin=https://origin.example\t\n"},
		{"non-breaking space", "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|http-origin=https://origin.example \n"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			ch := parseSingleChannel(t, tc.playlist)
			if got := ch[model.KeyHTTPHeader]; got != "" {
				t.Fatalf("http-header = %q, want the trailing-whitespace Origin dropped", got)
			}
			if got := ch[model.KeyURL]; got != "https://cdn.example/live.m3u8" {
				t.Fatalf("url = %q, want the pipe options stripped", got)
			}
		})
	}

	valid := []struct {
		name     string
		playlist string
	}{
		{"plain trailing spaces", "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|http-origin=https://origin.example  \n"},
		{"leading spaces", "#EXTM3U\n#EXTINF:-1,Ch\n  https://cdn.example/live.m3u8|http-origin=https://origin.example\n"},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			ch := parseSingleChannel(t, tc.playlist)
			if got := ch[model.KeyHTTPHeader]; got != "Origin: https://origin.example" {
				t.Fatalf("http-header = %q, want the padded Origin accepted", got)
			}
		})
	}
}

// The playlist-wide http-origin fallback is charged to the 64 MiB parse budget
// only when mergePlaylistOriginHeader really appends its header line. An
// explicit Origin line on every route overrides the fallback, so a large but
// otherwise valid playlist must parse with and without the #EXTM3U attribute;
// a fallback that is actually applied must still trip the cap.
func TestM3UOverriddenGlobalOriginDoesNotChargeParseBudget(t *testing.T) {
	const (
		channels       = 8192
		explicitOrigin = "https://explicit.example"
	)
	build := func(header string, groupLen int, explicit bool) string {
		var b strings.Builder
		b.Grow(len(header) + len("#EXTGRP:") + groupLen + channels*(len("#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8\n")+len("|oRiGiN=")+len(explicitOrigin)))
		b.WriteString(header)
		b.WriteString("#EXTGRP:")
		b.WriteString(strings.Repeat("g", groupLen))
		b.WriteString("\n")
		for i := 0; i < channels; i++ {
			b.WriteString("#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8")
			if explicit {
				b.WriteString("|oRiGiN=")
				b.WriteString(explicitOrigin)
			}
			b.WriteString("\n")
		}
		return b.String()
	}
	const (
		plainHeader  = "#EXTM3U\n"
		globalHeader = "#EXTM3U http-origin=\"https://global.example\"\n"
	)

	// Every route assigns an Origin header, so the global fallback is never
	// merged and must not consume budget.
	for _, tc := range []struct{ name, header string }{
		{"without fallback", plainHeader},
		{"with overridden fallback", globalHeader},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ParseString(build(tc.header, 8090, true))
			if err != nil {
				t.Fatalf("ParseString: %v", err)
			}
			if len(res.Channels) != channels {
				t.Fatalf("parsed %d channels, want %d", len(res.Channels), channels)
			}
			last := res.Channels[channels-1]
			if got := last[model.KeyHTTPHeader]; got != "oRiGiN: "+explicitOrigin {
				t.Fatalf("http-header = %q, want the explicit pipe Origin", got)
			}
			if got := last[model.KeyGroupTitle]; got != strings.Repeat("g", 8090) {
				t.Fatalf("group-title has %d bytes, want the 8090-byte #EXTGRP", len(got))
			}
		})
	}

	// Without an explicit Origin the fallback is applied to every channel, and
	// its header bytes still count toward the cap: at this group size the
	// playlist only fits when the fallback is absent.
	if _, err := ParseString(build(globalHeader, 8140, false)); !errors.Is(err, ErrPlaylistTooLarge) {
		t.Fatalf("applied global Origin must count toward the parse budget, got %v", err)
	}
	if _, err := ParseString(build(plainHeader, 8140, false)); err != nil {
		t.Fatalf("same playlist without the fallback must fit: %v", err)
	}
}

// The physical line's trailing whitespace is re-attached to the final pipe
// option so a dedicated |http-origin= value is validated exactly as written.
// Every other pipe option keeps the historical TrimSpace cleanup, so the
// re-attached tab or VT never leaks into a user-agent, referrer, or custom
// header value (nor drops the option as malformed).
func TestM3UPipeOptionTrailingWhitespaceTrimsNonOriginOptions(t *testing.T) {
	cases := []struct {
		name string
		ws   string
		opt  string
		key  string
		want string
	}{
		{"user-agent tab", "\t", "user-agent=Foo", model.KeyHTTPUserAgent, "Foo"},
		{"user-agent VT", "\v", "user-agent=Foo", model.KeyHTTPUserAgent, "Foo"},
		{"http-user-agent tab", "\t", "http-user-agent=Foo", model.KeyHTTPUserAgent, "Foo"},
		{"http-user-agent VT", "\v", "http-user-agent=Foo", model.KeyHTTPUserAgent, "Foo"},
		{"referer tab", "\t", "referer=https://ref.example", model.KeyHTTPReferrer, "https://ref.example"},
		{"referer VT", "\v", "referer=https://ref.example", model.KeyHTTPReferrer, "https://ref.example"},
		{"custom header tab", "\t", "X-Custom=Bar", model.KeyHTTPHeader, "X-Custom: Bar"},
		{"custom header VT", "\v", "X-Custom=Bar", model.KeyHTTPHeader, "X-Custom: Bar"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			playlist := "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|" + tc.opt + tc.ws + "\n"
			ch := parseSingleChannel(t, playlist)
			if got := ch[tc.key]; got != tc.want {
				t.Fatalf("%s = %q, want %q", tc.key, got, tc.want)
			}
			if got := ch[model.KeyURL]; got != "https://cdn.example/live.m3u8" {
				t.Fatalf("url = %q, want the pipe options stripped", got)
			}
		})
	}

	// The same trailing whitespace must still refuse a dedicated Origin source.
	for _, ws := range []string{"\t", "\v"} {
		ch := parseSingleChannel(t, "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|http-origin=https://origin.example"+ws+"\n")
		if got := ch[model.KeyHTTPHeader]; got != "" {
			t.Fatalf("http-header with trailing %q = %q, want the Origin refused", ws, got)
		}
	}
}

// T3-R6 finding 1: the TXT parser used to pass 0 extra origin bytes to
// checkChannelBudget, so a TXT playlist at the 64 MiB boundary accepted every
// |http-origin= route while the equivalent |Origin= header was refused. Both
// forms must charge the Origin header they materialize.
func TestTXTHTTPOriginPipeOptionChargesParseBudget(t *testing.T) {
	const (
		channels       = 8192
		groupLen       = 8140
		explicitOrigin = "https://explicit.example"
	)
	build := func(suffix string) string {
		var b strings.Builder
		b.Grow(groupLen + len(",#genre#\n") + channels*(len("Ch,https://cdn.example/live.m3u8\n")+len(suffix)))
		b.WriteString(strings.Repeat("g", groupLen))
		b.WriteString(",#genre#\n")
		for i := 0; i < channels; i++ {
			b.WriteString("Ch,https://cdn.example/live.m3u8")
			b.WriteString(suffix)
			b.WriteString("\n")
		}
		return b.String()
	}

	// The explicit Origin header materializes the same bytes, so both suffixes
	// must exceed the cap at this group size.
	for _, suffix := range []string{"|Origin=" + explicitOrigin, "|http-origin=" + explicitOrigin} {
		if _, err := ParseString(build(suffix)); !errors.Is(err, ErrPlaylistTooLarge) {
			t.Fatalf("%q: err = %v, want ErrPlaylistTooLarge", suffix, err)
		}
	}
	if _, err := ParseString(build("")); err != nil {
		t.Fatalf("same playlist without an Origin must fit: %v", err)
	}
}

// T3-R6 finding 2: when the route already carries pipe headers,
// streamRoute.materializedBytes has charged the http-header map key, so
// routeOriginHeaderBytes must charge only the appended "\nOrigin: ..." line.
// The dedicated option previously charged len("http-header") a second time and
// refused playlists that the equivalent explicit |Origin= line accepted.
func TestM3UHTTPOriginPipeOptionWithExistingHeadersChargesParseBudgetOnce(t *testing.T) {
	const (
		channels        = 8192
		explicitOrigin  = "https://explicit.example"
		explicitSuffix  = "|X-A=b&Origin=" + explicitOrigin
		dedicatedSuffix = "|X-A=b&http-origin=" + explicitOrigin
		wantHeader      = "X-A: b\nOrigin: " + explicitOrigin
	)
	build := func(groupLen int, suffix string) string {
		var b strings.Builder
		b.Grow(len("#EXTM3U\n#EXTGRP:") + groupLen + channels*(len("#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8\n")+len(suffix)))
		b.WriteString("#EXTM3U\n#EXTGRP:")
		b.WriteString(strings.Repeat("g", groupLen))
		b.WriteString("\n")
		for i := 0; i < channels; i++ {
			b.WriteString("#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8")
			b.WriteString(suffix)
			b.WriteString("\n")
		}
		return b.String()
	}

	for _, suffix := range []string{explicitSuffix, dedicatedSuffix} {
		t.Run(suffix, func(t *testing.T) {
			res, err := ParseString(build(8090, suffix))
			if err != nil {
				t.Fatalf("ParseString: %v", err)
			}
			if len(res.Channels) != channels {
				t.Fatalf("parsed %d channels, want %d", len(res.Channels), channels)
			}
			last := res.Channels[channels-1]
			if got := last[model.KeyHTTPHeader]; got != wantHeader {
				t.Fatalf("http-header = %q, want %q", got, wantHeader)
			}
			if got := last[model.KeyGroupTitle]; got != strings.Repeat("g", 8090) {
				t.Fatalf("group-title has %d bytes, want the 8090-byte #EXTGRP", len(got))
			}
		})
	}

	// Identical accounting: neither form buys extra budget, so both are refused
	// at the same group size.
	for _, suffix := range []string{explicitSuffix, dedicatedSuffix} {
		if _, err := ParseString(build(8140, suffix)); !errors.Is(err, ErrPlaylistTooLarge) {
			t.Fatalf("%q: err = %v, want ErrPlaylistTooLarge", suffix, err)
		}
	}

	// Unit-level byte parity for a route with existing pipe headers, with and
	// without channel-level headers already present.
	dedicated := streamRoute{url: "https://cdn.example/live.m3u8", options: playlistRequestOptions{headers: "X-A: b"}}
	explicit := streamRoute{url: dedicated.url, options: playlistRequestOptions{headers: wantHeader}}
	for _, base := range []string{"", "X-Base: v"} {
		got := dedicated.materializedBytes() + routeOriginHeaderBytes(base, dedicated, "", "", explicitOrigin)
		if want := explicit.materializedBytes(); got != want {
			t.Fatalf("base %q: dedicated cost %d != explicit cost %d", base, got, want)
		}
	}
}

// T3-R6 finding 3: percent-decoding must happen after the physical line tail
// was trimmed, so an encoded CR/LF always reaches header validation and is
// refused instead of being trimmed into a plain value.
func TestM3UPipeOptionEncodedControlsRejected(t *testing.T) {
	rejected := []struct {
		name   string
		option string
		key    string
	}{
		{"custom header LF", "X-Custom=Bar%0A", model.KeyHTTPHeader},
		{"custom header CR", "X-Custom=Bar%0D", model.KeyHTTPHeader},
		{"user-agent LF", "user-agent=Foo%0A", model.KeyHTTPUserAgent},
		{"referer CR", "referer=https://ref.example%0D", model.KeyHTTPReferrer},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			ch := parseSingleChannel(t, "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|"+tc.option+"\n")
			if got := ch[tc.key]; got != "" {
				t.Fatalf("%s = %q, want the malformed option refused", tc.key, got)
			}
			if got := ch[model.KeyURL]; got != "https://cdn.example/live.m3u8" {
				t.Fatalf("url = %q, want the pipe options stripped", got)
			}
		})
	}

	trimmed := []struct {
		name   string
		option string
		key    string
		want   string
	}{
		{"custom header tab", "X-Custom=Bar\t", model.KeyHTTPHeader, "X-Custom: Bar"},
		{"custom header VT", "X-Custom=Bar\v", model.KeyHTTPHeader, "X-Custom: Bar"},
		{"user-agent tab", "user-agent=Foo\t", model.KeyHTTPUserAgent, "Foo"},
		{"http-user-agent VT", "http-user-agent=Foo\v", model.KeyHTTPUserAgent, "Foo"},
		{"referer tab", "referer=https://ref.example\t", model.KeyHTTPReferrer, "https://ref.example"},
	}
	for _, tc := range trimmed {
		t.Run(tc.name, func(t *testing.T) {
			ch := parseSingleChannel(t, "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|"+tc.option+"\n")
			if got := ch[tc.key]; got != tc.want {
				t.Fatalf("%s = %q, want %q", tc.key, got, tc.want)
			}
		})
	}

	// The dedicated Origin source keeps rejecting the raw physical tail.
	for _, ws := range []string{"\t", "\v"} {
		ch := parseSingleChannel(t, "#EXTM3U\n#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8|http-origin=https://origin.example"+ws+"\n")
		if got := ch[model.KeyHTTPHeader]; got != "" {
			t.Fatalf("http-header with trailing %q = %q, want the Origin refused", ws, got)
		}
	}
}

// The |http-origin= pipe option is charged to the 64 MiB parse budget exactly
// once, by routeOriginHeaderBytes. streamRoute.materializedBytes must not
// charge it again: a playlist that fits with the equivalent explicit |Origin=
// header must fit with |http-origin=, and a dedicated origin suppressed by an
// explicit Origin line must cost nothing at all.
func TestM3UHTTPOriginPipeOptionChargesParseBudgetOnce(t *testing.T) {
	const (
		channels       = 8192
		explicitOrigin = "https://explicit.example"
	)
	build := func(groupLen int, suffix string) string {
		var b strings.Builder
		b.Grow(len("#EXTM3U\n#EXTGRP:") + groupLen + channels*(len("#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8\n")+len(suffix)))
		b.WriteString("#EXTM3U\n#EXTGRP:")
		b.WriteString(strings.Repeat("g", groupLen))
		b.WriteString("\n")
		for i := 0; i < channels; i++ {
			b.WriteString("#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8")
			b.WriteString(suffix)
			b.WriteString("\n")
		}
		return b.String()
	}

	// 8090 bytes of #EXTGRP leave just enough budget for one applied Origin
	// header per channel. All three suffixes cost the same header bytes when
	// the origin is materialized, so all three must parse at this size.
	cases := []struct {
		name   string
		suffix string
		want   string
	}{
		{"explicit pipe header", "|Origin=https%3A%2F%2Fexplicit.example", "Origin: " + explicitOrigin},
		{"dedicated pipe option", "|http-origin=" + explicitOrigin, "Origin: " + explicitOrigin},
		{"suppressed dedicated pipe option", "|oRiGiN=https%3A%2F%2Fexplicit.example&http-origin=https://ignored.example", "oRiGiN: " + explicitOrigin},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ParseString(build(8090, tc.suffix))
			if err != nil {
				t.Fatalf("ParseString: %v", err)
			}
			if len(res.Channels) != channels {
				t.Fatalf("parsed %d channels, want %d", len(res.Channels), channels)
			}
			last := res.Channels[channels-1]
			if got := last[model.KeyHTTPHeader]; got != tc.want {
				t.Fatalf("http-header = %q, want %q", got, tc.want)
			}
			if got := last[model.KeyURL]; got != "https://cdn.example/live.m3u8" {
				t.Fatalf("url = %q, want the pipe options stripped", got)
			}
			if got := last[model.KeyGroupTitle]; got != strings.Repeat("g", 8090) {
				t.Fatalf("group-title has %d bytes, want the 8090-byte #EXTGRP", len(got))
			}
		})
	}

	// An applied pipe origin still counts toward the cap: at this group size
	// the playlist only fits when no Origin header is materialized.
	if _, err := ParseString(build(8140, "|http-origin="+explicitOrigin)); !errors.Is(err, ErrPlaylistTooLarge) {
		t.Fatalf("applied pipe Origin must count toward the parse budget, got %v", err)
	}
	if _, err := ParseString(build(8140, "")); err != nil {
		t.Fatalf("same playlist without an Origin must fit: %v", err)
	}
}

// T3-R7 finding 1: when the dedicated source creates the http-header map key,
// playlistOriginHeaderBytes charged one byte less than the explicit pipe header
// path (streamRoute.materializedBytes), so |http-origin= slipped under the
// 64 MiB cap at a playlist size where |Origin= was refused. Both syntaxes must
// materialize identical bytes in both M3U and TXT.
func TestPlaylistOriginPipeFormsChargeIdenticalParseBudget(t *testing.T) {
	const (
		channels       = 8192
		groupLen       = 8103
		explicitOrigin = "https://explicit.example"
	)
	group := strings.Repeat("g", groupLen)
	m3u := func(suffix string) string {
		var b strings.Builder
		b.Grow(len("#EXTM3U\n#EXTGRP:\n") + groupLen + channels*(len("#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8\n")+len(suffix)))
		b.WriteString("#EXTM3U\n#EXTGRP:")
		b.WriteString(group)
		b.WriteString("\n")
		for i := 0; i < channels; i++ {
			b.WriteString("#EXTINF:-1,Ch\nhttps://cdn.example/live.m3u8")
			b.WriteString(suffix)
			b.WriteString("\n")
		}
		return b.String()
	}
	txt := func(suffix string) string {
		var b strings.Builder
		b.Grow(groupLen + len(",#genre#\n") + channels*(len("Ch,https://cdn.example/live.m3u8\n")+len(suffix)))
		b.WriteString(group)
		b.WriteString(",#genre#\n")
		for i := 0; i < channels; i++ {
			b.WriteString("Ch,https://cdn.example/live.m3u8")
			b.WriteString(suffix)
			b.WriteString("\n")
		}
		return b.String()
	}

	for _, builder := range []struct {
		name  string
		build func(string) string
	}{{"M3U", m3u}, {"TXT", txt}} {
		t.Run(builder.name, func(t *testing.T) {
			// Baseline: the same playlist without an Origin header fits, so a
			// refusal below is attributable to the Origin byte charge.
			if _, err := ParseString(builder.build("")); err != nil {
				t.Fatalf("baseline without Origin: %v", err)
			}
			for _, suffix := range []string{"|Origin=" + explicitOrigin, "|http-origin=" + explicitOrigin} {
				if _, err := ParseString(builder.build(suffix)); !errors.Is(err, ErrPlaylistTooLarge) {
					t.Fatalf("%q: err = %v, want ErrPlaylistTooLarge", suffix, err)
				}
			}
		})
	}
}

// T3-R7 finding 2: the TXT parser trimmed the physical line before route and
// option parsing, so a trailing tab or VT on |http-origin= was silently
// repaired into a valid Origin header. The raw tail must reach option
// validation exactly as on the M3U URI line, for named, bare, and first-line
// TXT records, while every non-origin option keeps its TrimSpace cleanup.
func TestTXTHTTPOriginPipeTrailingLineWhitespace(t *testing.T) {
	rejected := []struct {
		name     string
		playlist string
	}{
		{"named tab", "Group,#genre#\nCh,https://cdn.example/live.m3u8|http-origin=https://explicit.example\t\n"},
		{"named VT", "Group,#genre#\nCh,https://cdn.example/live.m3u8|http-origin=https://explicit.example\v\n"},
		{"named tab CRLF", "Group,#genre#\r\nCh,https://cdn.example/live.m3u8|http-origin=https://explicit.example\t\r\n"},
		{"bare tab", "Group,#genre#\nhttps://cdn.example/live.m3u8|http-origin=https://explicit.example\t\n"},
		{"first line tab", "Ch,https://cdn.example/live.m3u8|http-origin=https://explicit.example\t\n"},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			ch := parseSingleChannel(t, tc.playlist)
			if got := ch[model.KeyHTTPHeader]; got != "" {
				t.Fatalf("http-header = %q, want the trailing-whitespace Origin dropped", got)
			}
			if got := ch[model.KeyURL]; got != "https://cdn.example/live.m3u8" {
				t.Fatalf("url = %q, want the pipe options stripped", got)
			}
		})
	}

	accepted := []struct {
		name     string
		playlist string
		key      string
		want     string
	}{
		{"user-agent tab", "Group,#genre#\nCh,https://cdn.example/live.m3u8|user-agent=Foo\t\n", model.KeyHTTPUserAgent, "Foo"},
		{"user-agent VT", "Group,#genre#\nCh,https://cdn.example/live.m3u8|user-agent=Foo\v\n", model.KeyHTTPUserAgent, "Foo"},
		{"custom header tab", "Group,#genre#\nCh,https://cdn.example/live.m3u8|X-Custom=Bar\t\n", model.KeyHTTPHeader, "X-Custom: Bar"},
	}
	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			ch := parseSingleChannel(t, tc.playlist)
			if got := ch[tc.key]; got != tc.want {
				t.Fatalf("%s = %q, want %q", tc.key, got, tc.want)
			}
			if got := ch[model.KeyURL]; got != "https://cdn.example/live.m3u8" {
				t.Fatalf("url = %q, want the pipe options stripped", got)
			}
		})
	}

	// Percent-decoded controls are not physical-line whitespace: they reach
	// header validation after decoding and are refused, never trimmed away.
	ch := parseSingleChannel(t, "Group,#genre#\nCh,https://cdn.example/live.m3u8|X-Custom=Bar%0A\n")
	if got := ch[model.KeyHTTPHeader]; got != "" {
		t.Fatalf("http-header = %q, want the encoded LF refused", got)
	}
}

// T3-R8 finding 1: with a channel-level http-header already materialized,
// routeOriginHeaderBytes treated the http-header map key as paid and skipped
// its len("http-header") charge, while an explicit |Origin= pipe header still
// paid that key in streamRoute.materializedBytes once per route. The dedicated
// form therefore bought 11 bytes per route and slipped under the 64 MiB cap at
// a playlist size where |Origin= was refused. Both forms must charge identical
// bytes for every combination of channel headers and route pipe headers.
func TestM3UHTTPOriginPipeFormChargesBudgetWithChannelHTTPHeader(t *testing.T) {
	const (
		channels       = 8192
		groupLen       = 8083
		explicitOrigin = "https://explicit.example"
	)
	build := func(suffix string) string {
		var b strings.Builder
		b.Grow(len("#EXTM3U\n#EXTGRP:") + groupLen +
			channels*(len("#EXTINF:-1 http-header=\"X-Base: v\",Ch\nhttps://cdn.example/live.m3u8\n")+len(suffix)))
		b.WriteString("#EXTM3U\n#EXTGRP:")
		b.WriteString(strings.Repeat("g", groupLen))
		b.WriteString("\n")
		for i := 0; i < channels; i++ {
			b.WriteString("#EXTINF:-1 http-header=\"X-Base: v\",Ch\nhttps://cdn.example/live.m3u8")
			b.WriteString(suffix)
			b.WriteString("\n")
		}
		return b.String()
	}

	// Baseline: the same playlist without an Origin header fits, so both
	// refusals below are attributable to the Origin byte charge.
	if _, err := ParseString(build("")); err != nil {
		t.Fatalf("baseline without Origin must fit: %v", err)
	}
	for _, suffix := range []string{"|Origin=" + explicitOrigin, "|http-origin=" + explicitOrigin} {
		if _, err := ParseString(build(suffix)); !errors.Is(err, ErrPlaylistTooLarge) {
			t.Fatalf("%q: err = %v, want ErrPlaylistTooLarge", suffix, err)
		}
	}

	// Unit-level byte parity across all four channel headers x route headers
	// combinations: the dedicated pipe option plus its origin charge must equal
	// the explicit |Origin= pipe header's own materialized cost.
	for _, base := range []string{"", "X-Base: v"} {
		for _, routeHeaders := range []string{"", "X-A: b"} {
			dedicated := streamRoute{
				url:     "https://cdn.example/live.m3u8",
				options: playlistRequestOptions{headers: routeHeaders, origin: explicitOrigin},
			}
			explicit := streamRoute{
				url:     dedicated.url,
				options: playlistRequestOptions{headers: joinPlaylistHeaders(routeHeaders, "Origin: "+explicitOrigin)},
			}
			got := dedicated.materializedBytes() + routeOriginHeaderBytes(base, dedicated, "", "", "")
			if want := explicit.materializedBytes(); got != want {
				t.Fatalf("base %q, route headers %q: dedicated cost %d != explicit cost %d", base, routeHeaders, got, want)
			}
		}
	}
}

// T3-R8 finding 2: the double-quoted TXT record branch read the quoted field's
// pipe options from the trimmed line, so a trailing tab or VT on |http-origin=
// was silently repaired into a valid Origin header. The physical line tail must
// reach option validation on quoted records exactly as on unquoted TXT and M3U
// URI routes, while every non-origin option keeps its TrimSpace cleanup.
func TestTXTQuotedHTTPOriginPipeTrailingLineWhitespace(t *testing.T) {
	rejected := []struct {
		name     string
		playlist string
	}{
		{"first line tab", "Ch,\"https://cdn.example/live.m3u8\"|http-origin=https://explicit.example\t\n"},
		{"first line VT", "Ch,\"https://cdn.example/live.m3u8\"|http-origin=https://explicit.example\v\n"},
		{"named tab", "Group,#genre#\nCh,\"https://cdn.example/live.m3u8\"|http-origin=https://explicit.example\t\n"},
		{"named VT", "Group,#genre#\nCh,\"https://cdn.example/live.m3u8\"|http-origin=https://explicit.example\v\n"},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			ch := parseSingleChannel(t, tc.playlist)
			if got := ch[model.KeyHTTPHeader]; got != "" {
				t.Fatalf("http-header = %q, want the trailing-whitespace Origin dropped", got)
			}
			if got := ch[model.KeyURL]; got != "https://cdn.example/live.m3u8" {
				t.Fatalf("url = %q, want the quoted path without pipe options", got)
			}
		})
	}

	accepted := []struct {
		name     string
		playlist string
		key      string
		want     string
	}{
		{"user-agent tab", "Group,#genre#\nCh,\"https://cdn.example/live.m3u8\"|user-agent=Foo\t\n", model.KeyHTTPUserAgent, "Foo"},
		{"user-agent VT first line", "Ch,\"https://cdn.example/live.m3u8\"|user-agent=Foo\v\n", model.KeyHTTPUserAgent, "Foo"},
		{"custom header tab", "Ch,\"https://cdn.example/live.m3u8\"|X-Custom=Bar\t\n", model.KeyHTTPHeader, "X-Custom: Bar"},
	}
	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			ch := parseSingleChannel(t, tc.playlist)
			if got := ch[tc.key]; got != tc.want {
				t.Fatalf("%s = %q, want %q", tc.key, got, tc.want)
			}
			if got := ch[model.KeyURL]; got != "https://cdn.example/live.m3u8" {
				t.Fatalf("url = %q, want the quoted path without pipe options", got)
			}
		})
	}

	// Plain padding after the quoted option keeps the Origin valid.
	ch := parseSingleChannel(t, "Ch,\"https://cdn.example/live.m3u8\"|http-origin=https://explicit.example  \n")
	if got := ch[model.KeyHTTPHeader]; got != "Origin: https://explicit.example" {
		t.Fatalf("http-header = %q, want the padded Origin accepted", got)
	}
}

// originTestFileInfo stands in for a regular file behind the link-free stat
// probe, which refuses symlinked ancestors such as a temp directory.
type originTestFileInfo struct{}

func (originTestFileInfo) Name() string       { return "probe" }
func (originTestFileInfo) Size() int64        { return 1 }
func (originTestFileInfo) Mode() os.FileMode  { return 0o600 }
func (originTestFileInfo) ModTime() time.Time { return time.Time{} }
func (originTestFileInfo) IsDir() bool        { return false }
func (originTestFileInfo) Sys() any           { return nil }

// T3-R8 finding 2 follow-up: the comma-probed relative local-file branch was
// the last TXT route builder that parsed its pipe options from the trimmed
// line, so the same trailing tab/VT bypass let |http-origin= materialize an
// Origin header there too. The physical tail must reach this branch exactly as
// on every other route, while non-origin options keep their TrimSpace cleanup.
func TestTXTProbedLocalFileHTTPOriginPipeTrailingLineWhitespace(t *testing.T) {
	oldStat, oldLocality := playlistStatFile, playlistLocalityCheck
	t.Cleanup(func() { playlistStatFile, playlistLocalityCheck = oldStat, oldLocality })
	playlistStatFile = func(string) (os.FileInfo, error) { return originTestFileInfo{}, nil }
	playlistLocalityCheck = func(string) (bool, bool) { return true, true }

	base := &url.URL{Scheme: "file", Path: "/playlists/base.m3u"}
	parse := func(t *testing.T, line string) model.Channel {
		t.Helper()
		res, err := ParseBytesWithBase([]byte("Group,#genre#\n"+line), base)
		if err != nil {
			t.Fatalf("ParseBytesWithBase: %v\n%s", err, line)
		}
		if len(res.Channels) != 1 {
			t.Fatalf("parsed %d channels, want 1\n%s", len(res.Channels), line)
		}
		return res.Channels[0]
	}

	for _, ws := range []string{"\t", "\v"} {
		ch := parse(t, "News, Local,clip.mp4|http-origin=https://explicit.example"+ws+"\n")
		if got := ch.Name(); got != "News" {
			t.Fatalf("name = %q, want the comma-probed local file to end the name", got)
		}
		if got := ch[model.KeyHTTPHeader]; got != "" {
			t.Fatalf("http-header with trailing %q = %q, want the Origin refused", ws, got)
		}
		if got := ch[model.KeyURL]; !strings.HasSuffix(got, "/Local,clip.mp4") {
			t.Fatalf("url = %q, want the probed local file", got)
		}
	}
	ch := parse(t, "News, Local,clip.mp4|http-origin=https://explicit.example\n")
	if got := ch[model.KeyHTTPHeader]; got != "Origin: https://explicit.example" {
		t.Fatalf("http-header = %q, want the untabbed Origin accepted", got)
	}
	ch = parse(t, "News, Local,clip.mp4|user-agent=Foo\t\n")
	if got := ch[model.KeyHTTPUserAgent]; got != "Foo" {
		t.Fatalf("http-user-agent = %q, want the tab trimmed", got)
	}
}
