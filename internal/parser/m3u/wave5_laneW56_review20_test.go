package m3u

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// review20GoSchemeRelativeRef is the net/url.Parse oracle that
// epgValidSchemeRelativeRef mirrors: url.Parse succeeds with no scheme and a
// non-empty hostname.
func review20GoSchemeRelativeRef(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "" && u.Hostname() != ""
}

// TestReview20IPv6AddressEscapeRejected covers Codex Review #20 finding 1: a
// percent escape in the address part of a bracketed host ("%80".."%FF")
// decodes to a non-ASCII byte under net/url, so url.Parse rejects the
// reference. Only the literal "%25" escape is allowed, and it starts the zone,
// so any '%' before it can never be part of a valid IPv6 address. Parsing the
// still-escaped text used to misread a raw "%80" as a zone specifier and
// accept "//[fe80::1%80]/g.xml".
func TestReview20IPv6AddressEscapeRejected(t *testing.T) {
	for _, tc := range []struct {
		ref  string
		want bool
	}{
		{"//[fe80::1%80]/g.xml", false},
		{"//[fe80::1%FF]/g.xml", false},
		{"//[fe80::1%80%25eth0]/g.xml", false},
		{"//[fe80::1%2525%25eth0]/g.xml", true},
		{"//[::1%00]/g.xml", false},
		{"//[::1%25]/g.xml", false},
		{"//[fe80::1%25eth0]/g.xml", true},
		{"//[fe80::1%25eth0]:8080/g.xml", true},
		{"//[fe80::1%2525]/g.xml", true},
		{"//[fe80::1%25eth%200]/g.xml", true},
		{"//[::1]/g.xml", true},
		{"//[::ffff:192.0.2.1]/g.xml", true},
	} {
		if got := epgValidSchemeRelativeRef(tc.ref); got != tc.want {
			t.Errorf("epgValidSchemeRelativeRef(%q) = %v, want %v", tc.ref, got, tc.want)
		}
		if want := review20GoSchemeRelativeRef(tc.ref); epgValidSchemeRelativeRef(tc.ref) != want {
			t.Errorf("epgValidSchemeRelativeRef(%q) = %v, url.Parse parity wants %v", tc.ref, !want, want)
		}
	}

	// End to end through the splitter: the rejected reference stays inside the
	// previous entry, while a zoned IPv6 authority still splits.
	for _, tc := range []struct {
		name string
		raw  string
		want []string
	}{
		{
			name: "raw_percent_escape_does_not_split",
			raw:  "first.xml, //[fe80::1%80]/g.xml",
			want: []string{"first.xml, //[fe80::1%80]/g.xml"},
		},
		{
			name: "raw_percent_escape_then_zone_does_not_split",
			raw:  "first.xml, //[fe80::1%80%25eth0]/g.xml",
			want: []string{"first.xml, //[fe80::1%80%25eth0]/g.xml"},
		},
		{
			name: "zoned_ipv6_authority_splits",
			raw:  "first.xml, //[fe80::1%25eth0]/g.xml",
			want: []string{"first.xml", "//[fe80::1%25eth0]/g.xml"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseURLTvgHeader(t, tc.raw); !slices.Equal(got, tc.want) {
				t.Fatalf("url-tvg %q parsed as %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

// TestReview20SchemeRelativeRefURLParseParity covers Codex Review #20 finding 1
// exhaustively: every generated candidate must agree with net/url.Parse's
// "Scheme == \"\" && Hostname() != \"\"" condition, byte for byte. It exercises
// IPv6 escapes and zones, userinfo, ports, multiple colons, bracketed and empty
// hosts, control bytes, and percent escapes in the host, zone, path, query and
// fragment.
func TestReview20SchemeRelativeRefURLParseParity(t *testing.T) {
	mismatches := 0
	cases := 0
	check := func(s string) {
		cases++
		want := review20GoSchemeRelativeRef(s)
		got := epgValidSchemeRelativeRef(s)
		if got == want {
			return
		}
		mismatches++
		if mismatches <= 40 {
			u, err := url.Parse(s)
			host := ""
			if u != nil {
				host = u.Hostname()
			}
			t.Errorf("epgValidSchemeRelativeRef(%q) = %v, url.Parse wants %v (err=%v host=%q)", s, got, want, err, host)
		}
	}

	hosts := []string{
		// reg-name, IPv4, non-ASCII and empty hosts.
		"guide.test", "h", "127.0.0.1", "例え.test", "a_b-c.d~e", "a b", "a\tb",
		"", ":", ":80", ":abc", "a:80", "a:", "a::80", "a:b", "a:b:80", "a:80:90",
		"a:80:90:100", "a%25:b:80", "%25:80", "%25:", "a%3Ab", "a%3a80", "a%80b",
		"a%41b", "%C3%A9.test", "%ZZ.test", "%2", "host%25a", "host%25%25",
		"host%", "host%2", "host%zz", "]", "host]", "[::1]", "[::]", "[::1]:80",
		"[::1]:", "[::1]:abc", "[::1]x", "[::1]]", "[[::1]]", "a[::1]", "[]", "[]:",
		"[::1", "[example]", "[192.0.2.1]", "[::ffff:192.0.2.1]",
		"[fe80::1%25eth0]", "[fe80::1%25]", "[fe80::1%25eth0]:8080",
		"[fe80::1%25eth%200]", "[fe80::1%25en%20x]", "[fe80::1%25%C3%A9]",
		"[fe80::1%25%80]", "[fe80::1%25%7f]", "[fe80::1%25%01]", "[fe80::1%25%2F]",
		"[fe80::1%25%3A]", "[fe80::1%25%7E]", "[fe80::1%25%25]", "[fe80::1%25%2525]",
		"[fe80::1%25eth0%25]", "[fe80::1%25eth0:]", "[fe80::1%80]",
		"[fe80::1%80%25eth0]", "[fe80::1%25eth0%80]", "fe80::1", "::1",
		"2001:db8::1", "2001:db8::1%25eth0", "[::1%25eth0]",
		// userinfo forms.
		"user@host", "user:pass@host", "@host", "user@@host", "user:@host",
		"user%41@host", "user%ZZ@host", "user|@host", "user @host", "user@",
		"user@:", "user@:80", "user@[::1]", "user@[::1]:80", "u[er@host",
		"user@host]", "@", "a@b@c", "user%25@host", "user%2@host", "例@host",
		"user@h[ost",
	}
	paths := []string{
		"", "/", "/g.xml", "/g", "/a,b", "/a b", "/g%41.xml", "/g%ZZ.xml", "/g%",
		"/g%2", "/%80", "/例", "/g\x01.xml", "/g\x7f", "/g\t", "//", "///", "/g#f",
		"/g?q", "/a,,b", "/a,b/c",
	}
	queries := []string{
		"", "?", "??", "?q", "?q=1", "?a?b", "?a#b", "?label=50%", "?q=%ZZ",
		"?q=\x01", "?q=\x7f", "?q=例", "?a b", "?q=%25", "??a?b",
	}
	fragments := []string{
		"", "#", "#f", "##f", "#f?g", "#f g", "#%41", "#%ZZ", "#%2", "#\x01",
		"#\x7f", "#f\x01g", "#f\x7fg", "#例",
	}
	for _, host := range hosts {
		for _, path := range paths {
			for _, query := range queries {
				for _, fragment := range fragments {
					check("//" + host + path + query + fragment)
				}
			}
		}
	}

	// Byte-exhaustive singletons in every component, including raw non-ASCII
	// bytes and controls.
	for c := 0; c < 256; c++ {
		b := string([]byte{byte(c)})
		check("//h" + b + "x/g.xml")
		check("//h/g" + b + ".xml")
		check("//h/g.xml?q=" + b)
		check("//h/g.xml#f" + b)
		check("//h/g.xml#f" + b + "g")
		check("//u" + b + "x@h/g.xml")
		check("//[::1%25a" + b + "b]/g.xml")
		check("//[::1%25a%25b]/g.xml")
		check("//[::1%25" + b + "]/g.xml")
		check("//[::1" + b + "]/g.xml")
		check("//[::" + b + "::1]/g.xml")
		check("//[fe80::1%25e%25" + b + "]/g.xml")
		check("//[fe80::1%25e%" + b + "0]/g.xml")
		check("//h" + b + ":80/g.xml")
		check("//h:80" + b + "/g.xml")
		check("//h:" + b + "/g.xml")
		check("//h/" + b + "/g.xml")
	}

	// Every percent-escape byte value in the host, zone, address, userinfo,
	// path, query and fragment positions.
	for v := 0; v < 256; v++ {
		hex := fmt.Sprintf("%%%02X", v)
		check("//h" + hex + "x/g.xml")
		check("//[::1%25a" + hex + "b]/g.xml")
		check("//[::1" + hex + "]/g.xml")
		check("//u" + hex + "@h/g.xml")
		check("//h/g" + hex + ".xml")
		check("//h/g.xml?q=" + hex)
		check("//h/g.xml#f" + hex)
		check("//[fe80::1%25e%" + fmt.Sprintf("%x%x", v>>4, v&15) + "]/g.xml")
	}

	// Repeated zone escapes, colon runs and bracket variants.
	for _, zone := range []string{
		"%25", "%2525", "%252525", "%25%25", "%25eth0%25", "%25e%20x",
		"%25e%C3%A9", "%25%80", "%80", "%25%41", "%2541",
	} {
		for _, s := range []string{
			"//[::1" + zone + "]/g.xml",
			"//[::1" + zone + "x]/g.xml",
			"//[fe80::1" + zone + "]/g.xml",
			"//[fe80::1" + zone + "]:8080/g.xml",
			"//h" + zone + "/g.xml",
		} {
			check(s)
		}
	}
	for _, colons := range []string{
		":", "::", ":::", "a:", ":80", ":80:", ":80:90", ":0", ":00",
		":999999999999999999999",
	} {
		check("//h" + colons + "/g.xml")
		check("//h" + colons + "x/g.xml")
		check("//" + colons + "/g.xml")
		check("//" + colons + "@h/g.xml")
	}

	// Query/fragment split ordering quirks.
	for _, s := range []string{
		"//ho?st/path", "//ho#st/path", "//ho?st#frag/path", "//ho#st?frag/path",
		"//h/p?q#f#g", "//h/p#f?q", "//h/p?#f", "//h/p#?", "//h?#", "//?#",
		"//h#", "//h?", "//h/?#", "//h/#", "//[::1]?q", "//[::1]#f",
		"//u@?q", "//u@#f", "//@?", "//@#", "//%25?", "//%25#",
		"//[fe80::1%25eth0]?q", "//[fe80::1%25eth0]#f",
	} {
		check(s)
	}

	// Inputs that are not scheme-relative must never validate.
	for _, s := range []string{
		"", "/", "///h/p", "http://h/p", "a://h", "guide.test/g.xml", "/g.xml",
		"//", "///", "?", "#",
	} {
		check(s)
	}

	t.Logf("scheme-relative parity matrix: %d cases, %d mismatches", cases, mismatches)
	if mismatches != 0 {
		t.Fatalf("%d mismatches over %d cases", mismatches, cases)
	}
}

// TestReview20SchemeRelativeRefControlBytes covers Codex Review #20 finding 2:
// the helper itself must reject ASCII controls in the path and query, matching
// net/url.Parse's own control-byte scan, even before the splitter's candidate
// filters run. net/url.Parse cuts off the fragment before that scan, so a
// control byte inside the fragment stays accepted there; the parity matrix
// above pins that difference as well.
func TestReview20SchemeRelativeRefControlBytes(t *testing.T) {
	for _, ref := range []string{
		"//guide.test/g\x01.xml",
		"//guide.test/g.xml?q=\x7f",
		"//guide.test/g\x1f.xml",
		"//guide.test/g.xml?q=\x00",
		"//gu\x01ide.test/g.xml",
		"//u\x01ser@guide.test/g.xml",
		"//[::1%25eth\x01]/g.xml",
		"//[fe80::1%25eth0]\x01/g.xml",
	} {
		if epgValidSchemeRelativeRef(ref) {
			t.Errorf("epgValidSchemeRelativeRef(%q) = true, want false", ref)
		}
		if review20GoSchemeRelativeRef(ref) {
			t.Errorf("oracle accepted %q; the control-byte predicate is wrong", ref)
		}
	}
	// Every control byte and DEL is rejected in the path and query.
	for c := 0; c < 0x20; c++ {
		b := string([]byte{byte(c)})
		for _, ref := range []string{
			"//guide.test/g" + b + ".xml",
			"//guide.test/g.xml?q=" + b,
		} {
			if epgValidSchemeRelativeRef(ref) {
				t.Errorf("epgValidSchemeRelativeRef(%q) = true, want false", ref)
			}
		}
	}
	if epgValidSchemeRelativeRef("//guide.test/g\x7f.xml") {
		t.Error("DEL in the path was accepted")
	}
	// url.Parse rejects DEL in the query as a control byte too.
	if epgValidSchemeRelativeRef("//guide.test/g.xml?q=\x7f") {
		t.Error("DEL in the query was accepted")
	}
	// A control byte inside the fragment is accepted by url.Parse, so the
	// helper matches it (the splitter never reaches it with a control byte).
	if !review20GoSchemeRelativeRef("//guide.test/g.xml#f\x01") {
		t.Fatal("oracle rejected a fragment control byte; parity assumption broke")
	}
	if !epgValidSchemeRelativeRef("//guide.test/g.xml#f\x01") {
		t.Error("fragment control byte diverged from url.Parse")
	}
}

// TestReview20ExtensionlessEmptyFieldSplit covers Codex Review #20 finding 3:
// an empty field between two commas is delimiter evidence, so an extensionless
// relative guide on the left splits there like base 3625505e, while a
// scheme-bearing URL keeps the run (its path may contain ",,") and a control
// byte after the run keeps the whole list merged.
func TestReview20ExtensionlessEmptyFieldSplit(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want []string
	}{
		{
			name: "doubled_comma_relative_guides",
			raw:  "guides/east,,guides/west",
			want: []string{"guides/east", "guides/west"},
		},
		{
			name: "spaced_doubled_comma_relative_guides",
			raw:  "guides/east, ,guides/west",
			want: []string{"guides/east", "guides/west"},
		},
		{
			name: "space_after_doubled_comma",
			raw:  "guides/east,, guides/west",
			want: []string{"guides/east", "guides/west"},
		},
		{
			name: "space_before_doubled_comma",
			raw:  "guides/east ,,guides/west",
			want: []string{"guides/east", "guides/west"},
		},
		{
			name: "doubled_comma_relative_guide_document",
			raw:  "guides/east,,guides/west.xml",
			want: []string{"guides/east", "guides/west.xml"},
		},
		{
			name: "trailing_doubled_comma_extensionless",
			raw:  "guides/east,,",
			want: []string{"guides/east"},
		},
		{
			name: "doubled_comma_before_scheme_reference",
			raw:  "guides/east,,https://guide.test/west.xml",
			want: []string{"guides/east", "https://guide.test/west.xml"},
		},
		{
			name: "control_byte_after_doubled_comma_stays_merged",
			raw:  "guides/east,,guides/west.xml&#10; rest",
			want: []string{"guides/east,,guides/west.xml\n rest"},
		},
		{
			name: "control_byte_after_complete_guide_stays_merged",
			raw:  "guides/east.xml,, guides/west.xml&#10; rest",
			want: []string{"guides/east.xml,, guides/west.xml\n rest"},
		},
		{
			name: "scheme_url_path_comma_run_stays_merged",
			raw:  "https://guide.test/a,,b.xml",
			want: []string{"https://guide.test/a,,b.xml"},
		},
		{
			name: "query_comma_run_stays_merged",
			raw:  "https://guide.test/epg?channels=a,,b",
			want: []string{"https://guide.test/epg?channels=a,,b"},
		},
		{
			name: "complete_guide_then_doubled_comma",
			raw:  "first.xml,,guides/west",
			want: []string{"first.xml", "guides/west"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseURLTvgHeader(t, tc.raw); !slices.Equal(got, tc.want) {
				t.Fatalf("url-tvg %q parsed as %q, want %q", tc.raw, got, tc.want)
			}
			for _, attr := range []string{"url-tvg", "x-tvg-url"} {
				input := "#EXTM3U " + attr + `="` + tc.raw + "\"\n#EXTINF:-1,Ch\nhttps://example.test/live.m3u8\n"
				res, err := ParseString(input)
				if err != nil {
					t.Fatalf("%s %q parse: %v", attr, tc.raw, err)
				}
				if !slices.Equal(res.URLTvgs, tc.want) {
					t.Fatalf("%s %q parsed as %q, want %q", attr, tc.raw, res.URLTvgs, tc.want)
				}
			}
		})
	}

	// The splitter rejects a literal control byte after the empty field too.
	if got := epgListEntries("guides/east,,guides/west.xml\n rest"); !slices.Equal(got, []string{"guides/east,,guides/west.xml\n rest"}) {
		t.Fatalf("literal newline after empty field split as %q", got)
	}
}

// TestReview20CappedTailZeroAlloc pins the zero-allocation cap on every EPG
// lookahead tail shape, including the newly rejected IPv6 address escape: the
// scan must stop at guide 64 without walking the tail or x-tvg-url, keeping the
// allocation count identical to a list with no tail at all.
func TestReview20CappedTailZeroAlloc(t *testing.T) {
	var distinct64 strings.Builder
	for i := range maxPlaylistEPGURLs {
		if i > 0 {
			distinct64.WriteByte(',')
		}
		fmt.Fprintf(&distinct64, "https://epg.example.test/%d.xml", i)
	}
	attrsNoTail := map[string]string{"url-tvg": distinct64.String()}
	baseAllocs := testing.AllocsPerRun(5, func() { _ = parseHeaderEPGURLs(attrsNoTail) })
	t.Logf("capped EPG lookahead baseline: %.0f allocations for %d guides with no tail", baseAllocs, maxPlaylistEPGURLs)

	for _, tc := range []struct {
		name string
		tail string
	}{
		{"escaped_relative_tail", `,guides/` + strings.Repeat(`west\,`, 30_000) + `extra.xml`},
		{"escaped_scheme_relative_tail", `,//guide.test/` + strings.Repeat(`west\,`, 30_000) + `extra.xml`},
		{"escaped_scheme_relative_literal_percent_query_tail", `,//guide.test/` + strings.Repeat(`west\,`, 30_000) + `extra.xml?label=50%`},
		{"escaped_authority_tail", `,//west\,east@guide.test/extra.xml`},
		{"zoned_ipv6_authority_tail", `,//[fe80::1%25eth0]/extra.xml`},
		{"rejected_ipv6_escape_tail", `,//[fe80::1%80]/extra.xml`},
		{"empty_field_tail", `,guides/east,,guides/west`},
	} {
		attrs := map[string]string{
			"url-tvg":   distinct64.String() + tc.tail,
			"x-tvg-url": `https://alias.example.test/guide.xml?q=` + strings.Repeat(`c\,d,`, 40_000),
		}
		if got := parseHeaderEPGURLs(attrs); len(got) != maxPlaylistEPGURLs {
			t.Fatalf("%s returned %d guides, want %d", tc.name, len(got), maxPlaylistEPGURLs)
		}
		allocs := testing.AllocsPerRun(5, func() { _ = parseHeaderEPGURLs(attrs) })
		if allocs > baseAllocs {
			t.Fatalf("%s allocated more (%.0f vs %.0f) on the discarded tail after the cap", tc.name, allocs, baseAllocs)
		}
	}

	// The validator itself is allocation-free on every accepted and rejected
	// shape, including long authorities with no length cap.
	longZone := "//[fe80::1%25" + strings.Repeat("a", 300) + "]/g.xml"
	longAuthority := "//" + strings.Repeat("a", 300) + ":80/g.xml"
	for _, ref := range []string{
		"//guide.test/g.xml",
		"//guide.test/g.xml?label=50%",
		"//[::1]/g.xml",
		"//[fe80::1%25eth0]/g.xml",
		longZone,
		"//guide.test/g\x01.xml",
		longAuthority,
	} {
		if allocs := testing.AllocsPerRun(20, func() { _ = epgValidSchemeRelativeRef(ref) }); allocs != 0 {
			t.Fatalf("epgValidSchemeRelativeRef allocated %.1f times for %q", allocs, ref)
		}
	}
}
