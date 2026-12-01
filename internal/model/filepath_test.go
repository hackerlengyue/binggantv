package model

import (
	"net/url"
	"strings"
	"testing"
)

func TestLocalFileReference(t *testing.T) {
	drive := &url.URL{Scheme: "file", Path: "/C:/TV lists/base.txt"}
	share := &url.URL{Scheme: "file", Host: "nas", Path: "/TV/lists/base.m3u"}
	for _, tc := range []struct {
		input string
		base  *url.URL
		want  string
	}{
		{`C:\TV\100% #1.mp4`, nil, "file:///C:/TV/100%25%20%231.mp4"},
		{`\\nas\TV\Café.mp4`, nil, "file://nas/TV/Caf%C3%A9.mp4"},
		{"file:///C:/TV/A%2520B.mp4", nil, "file:///C:/TV/A%2520B.mp4"},
		{`..\..\clip.mp4`, drive, "file:///C:/clip.mp4"},
		{`\clip.mp4`, drive, "file:///C:/clip.mp4"},
		{"../../../clip.mp4", share, "file://nas/TV/clip.mp4"},
		{"shows/First%20Show%231.mp4", drive, "file:///C:/TV%20lists/shows/First%20Show%231.mp4"},
		{`shows\literal%20.ts`, drive, "file:///C:/TV%20lists/shows/literal%2520.ts"},
		{"file://localhost/C:/clip.mp4", nil, "file:///C:/clip.mp4"},
		{"file://nas/TV/clip.mp4", drive, "file://nas/TV/clip.mp4"},
		{`C:clip.mp4`, drive, ""},
		{`\\.\pipe\feed`, drive, ""},
		{"file://nas/pipe/feed", nil, ""},
		{"file:///C:/NUL.txt", nil, ""},
		{"file:///C:/file.ts%3Adata", nil, ""},
		{"file:///C:/name.", nil, ""},
		{"file:///C:/name%20", nil, ""},
		{"file:///C:/bad%00", nil, ""},
		{"file://user@nas/share/file.mp4", nil, ""},
		{"file:///a?query=x", nil, ""},
		{"file:///a#fragment", nil, ""},
	} {
		u, ok := LocalFileURL(tc.input, tc.base)
		if ok != (tc.want != "") || (ok && u.String() != tc.want) {
			t.Errorf("LocalFileURL(%q, %v) = %v, %v; want %q", tc.input, tc.base, u, ok, tc.want)
		}
	}
}

func TestWindowsFilenameComponents(t *testing.T) {
	for _, name := range []string{
		"", ".", "..", strings.Repeat("a", 256), strings.Repeat("😀", 128), "\xff",
		"con", "Nul.txt", "prn .mp4", "AUX", "lpt9", "com1.a", "COM¹", "CONOUT$",
		"com0", "LPT0.db", "COM0", "lpt0.sqlite",
		"trailing.", "trailing ", "a:b", "a<", "a>", "a|", "a*", "a?", `a\b`, "a/b", `a"b`, "a\x00b",
	} {
		if IsWindowsFilename(name) {
			t.Errorf("accepted %q", name)
		}
	}
	for _, name := range []string{strings.Repeat("a", 255), strings.Repeat("😀", 127) + "a", "console.txt", "COM10", ".playlist", "节目 #100%.mp4"} {
		if !IsWindowsFilename(name) {
			t.Errorf("rejected %q", name)
		}
	}
}
