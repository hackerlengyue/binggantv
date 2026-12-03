package m3u

import (
	"net/url"
	"slices"
	"strings"
	"testing"

	"binggantv/internal/model"
)

// TestReview13TXTPrimaryPreservedAcrossAlternatesAfterProbeExhaustion covers
// Codex Review #13 P2: once the primary span validates before '#', its separator
// stays pinned across every alternate span (even with commas in alternate
// option values, malformed alternates, queryless primaries, or path commas).
func TestReview13TXTPrimaryPreservedAcrossAlternatesAfterProbeExhaustion(t *testing.T) {
	base, err := url.Parse("https://playlist.example/list.txt")
	if err != nil {
		t.Fatalf("parse base: %v", err)
	}
	decoys := strings.Repeat("https://d.test,", 64)
	cases := []struct {
		name        string
		line        string
		wantPrimary string
		wantAlts    []string
	}{
		{
			name:        "alternate_referer_with_comma_and_amp_option",
			line:        "N," + decoys + "https://s.test/p?x=1,https://n.test/p#https://b.test/p|Referer=https://r.test/p,https://q.test/p?k=v&User-Agent=Foo",
			wantPrimary: "https://s.test/p?x=1,https://n.test/p",
			wantAlts:    []string{"https://b.test/p"},
		},
		{
			name:        "malformed_alternate_followed_by_url_comma_field",
			line:        "N," + decoys + "https://s.test/p?x=1,https://n.test/p#https://bad,https://q.test/p",
			wantPrimary: "https://s.test/p?x=1,https://n.test/p",
		},
		{
			name:        "queryless_primary_followed_by_comma_bearing_alternate",
			line:        "N," + decoys + "https://s.test/p#https://b.test/p,https://q.test/p",
			wantPrimary: "https://s.test/p",
			wantAlts:    []string{"https://b.test/p,https://q.test/p"},
		},
		{
			name:        "comma_in_primary_path_followed_by_alternate",
			line:        "N," + decoys + "https://s.test/p,1#https://b.test/p,https://q.test/p",
			wantPrimary: "https://s.test/p,1",
			wantAlts:    []string{"https://b.test/p,https://q.test/p"},
		},
		{
			name:        "malformed_quoted_alternate_after_probe_exhaustion",
			line:        "News," + decoys + `https://s.test/p?x=1,https://n.test/p#https://bad,"http://[bad#https://["`,
			wantPrimary: "https://s.test/p?x=1,https://n.test/p",
		},
		{
			name:        "malformed_quoted_alternate_with_trailing_comma_after_probe_exhaustion",
			line:        "News," + decoys + `https://s.test/p?x=1,https://n.test/p#https://bad,"http://[bad#https://[",`,
			wantPrimary: "https://s.test/p?x=1,https://n.test/p",
		},
		{
			name:        "query_embedded_url_with_option_pipe_after_probe_exhaustion",
			line:        "News," + decoys + "https://stream.test/live.m3u8?next=1,https://nested.test/p,2|User-Agent=Foo",
			wantPrimary: "https://stream.test/live.m3u8?next=1,https://nested.test/p,2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pl, err := ParseBytesWithBase([]byte(tc.line+"\n"), base)
			if err != nil {
				t.Fatalf("ParseBytesWithBase error: %v", err)
			}
			if len(pl.Channels) != 1 {
				t.Fatalf("channels len = %d, want 1 (%+v)", len(pl.Channels), pl.Channels)
			}
			ch := pl.Channels[0]
			if got := ch[model.KeyURL]; got != tc.wantPrimary {
				t.Fatalf("primary URL = %q, want %q", got, tc.wantPrimary)
			}
			if tc.wantAlts != nil {
				alts := ch.SubChannels()
				var gotAlts []string
				for _, alt := range alts {
					gotAlts = append(gotAlts, alt.URL())
				}
				if !slices.Equal(gotAlts, tc.wantAlts) {
					t.Fatalf("alternate URLs = %v, want %v", gotAlts, tc.wantAlts)
				}
			}
		})
	}
}

// TestReview13ExtensionlessSpacedNativeEPGPathsSplit covers Codex Review #13 P3:
// extensionless absolute native paths containing spaces (POSIX and Windows) must
// split on spaced commas for both url-tvg and x-tvg-url.
func TestReview13ExtensionlessSpacedNativeEPGPathsSplit(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want []string
	}{
		{
			name: "posix_spaced_extensionless_pair",
			raw:  "/TV Guides/east ,/TV Guides/west",
			want: []string{"/TV Guides/east", "/TV Guides/west"},
		},
		{
			name: "windows_spaced_extensionless_pair",
			raw:  `C:\Program Files\east ,C:\Program Files\west`,
			want: []string{`C:\Program Files\east`, `C:\Program Files\west`},
		},
		{
			name: "posix_spaced_extensionless_then_relative_xml",
			raw:  "/TV Guides/east ,guides/west.xml",
			want: []string{"/TV Guides/east", "guides/west.xml"},
		},
		{
			name: "windows_spaced_extensionless_then_relative_xml",
			raw:  `C:\Program Files\east ,guides/west.xml`,
			want: []string{`C:\Program Files\east`, "guides/west.xml"},
		},
		{
			name: "valid_scheme_relative_on_right_splits",
			raw:  "/TV Guides/east, //guide.test/west",
			want: []string{"/TV Guides/east", "//guide.test/west"},
		},
		{
			name: "invalid_scheme_relative_with_space_on_right_does_not_split",
			raw:  "/TV Guides/east, //host space/path",
			want: []string{"/TV Guides/east, //host space/path"},
		},
		{
			name: "invalid_scheme_relative_empty_host_on_right_does_not_split",
			raw:  "/TV Guides/east, ///path/to/file",
			want: []string{"/TV Guides/east, ///path/to/file"},
		},
		{
			name: "control_byte_in_right_path_does_not_split",
			raw:  "/TV Guides/east, /TV Guides/we\x01st",
			want: []string{"/TV Guides/east, /TV Guides/we\x01st"},
		},
		{
			name: "entity_lf_in_scheme_relative_on_right_does_not_split",
			raw:  "/TV Guides/east, //host&#10; space/path",
			want: []string{"/TV Guides/east, //host\n space/path"},
		},
		{
			name: "entity_cr_in_native_path_on_right_does_not_split",
			raw:  "/TV Guides/east, /TV Guides/west&#13;more",
			want: []string{"/TV Guides/east, /TV Guides/west\rmore"},
		},
		{
			name: "space_and_control_in_relative_on_right_does_not_split",
			raw:  "/TV Guides/east, guides/west.xml \x01path",
			want: []string{"/TV Guides/east, guides/west.xml \x01path"},
		},
		{
			name: "uri_scheme_with_entity_lf_on_right_does_not_split",
			raw:  "/TV Guides/east.xml, https://guide.test/west&#10; rest",
			want: []string{"/TV Guides/east.xml, https://guide.test/west\n rest"},
		},
		{
			name: "uri_scheme_with_del_on_right_does_not_split",
			raw:  "/TV Guides/east.xml, https://guide.test/west\x7f rest",
			want: []string{"/TV Guides/east.xml, https://guide.test/west\x7f rest"},
		},
		{
			name: "doubled_comma_with_entity_lf_on_right_does_not_split",
			raw:  "/TV Guides/east.xml,, guides/west.xml&#10; rest",
			want: []string{"/TV Guides/east.xml,, guides/west.xml\n rest"},
		},
		{
			name: "scheme_relative_with_literal_percent_in_query_splits",
			raw:  "first.xml, //guide.test/g.xml?label=50%",
			want: []string{"first.xml", "//guide.test/g.xml?label=50%"},
		},
		{
			name: "malformed_bracketed_hostname_does_not_split",
			raw:  "first.xml, //[example]/g.xml",
			want: []string{"first.xml, //[example]/g.xml"},
		},
		{
			name: "malformed_bracketed_ipv4_does_not_split",
			raw:  "first.xml, //[192.0.2.1]/g.xml",
			want: []string{"first.xml, //[192.0.2.1]/g.xml"},
		},
		{
			name: "malformed_ascii_percent_host_does_not_split",
			raw:  "first.xml, //%41.test/g.xml",
			want: []string{"first.xml, //%41.test/g.xml"},
		},
		{
			name: "malformed_userinfo_pipe_does_not_split",
			raw:  "first.xml, //us|er@host/g.xml",
			want: []string{"first.xml, //us|er@host/g.xml"},
		},
		{
			name: "long_escaped_authority_over_256_bytes_splits",
			raw:  "first.xml, //" + strings.Repeat("a", 260) + `\,@guide.test/g.xml`,
			want: []string{"first.xml", "//" + strings.Repeat("a", 260) + ",@guide.test/g.xml"},
		},
		{
			name: "long_ipv6_zone_over_128_bytes_splits",
			raw:  "first.xml, //[fe80::1%25" + strings.Repeat("a", 140) + "]/g.xml",
			want: []string{"first.xml", "//[fe80::1%25" + strings.Repeat("a", 140) + "]/g.xml"},
		},
	}

	for _, attr := range []string{"url-tvg", "x-tvg-url"} {
		for _, tc := range cases {
			t.Run(attr+"/"+tc.name, func(t *testing.T) {
				input := "#EXTM3U " + attr + `="` + tc.raw + "\"\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n"
				pl, err := ParseString(input)
				if err != nil {
					t.Fatalf("ParseString error: %v", err)
				}
				if !slices.Equal(pl.URLTvgs, tc.want) {
					t.Fatalf("URLTvgs = %q, want %q", pl.URLTvgs, tc.want)
				}
			})
		}
	}

	t.Run("scheme_relative_validator_matches_url_parse", func(t *testing.T) {
		samples := []string{
			"//guide.test/g.xml",
			"//guide.test:8080/g.xml",
			"//guide.test/g.xml?label=50%",
			"//guide.test/g.xml?a=1#frag",
			"//guide.test/g.xml?label=50%#frag%ZZ",
			"//guide.test/g%ZZ.xml",
			"//[::1]/g.xml",
			"//[::1]:8080/g.xml",
			"//[::ffff:192.0.2.1]/g.xml",
			"//[fe80::1%25eth0]/g.xml",
			"//[fe80::1%25]/g.xml",
			"//[fe80::1%25" + strings.Repeat("a", 140) + "]/g.xml",
			"//[fe80::1%25en%200]/g.xml",
			"//[fe80::1%25bad%0A]/g.xml",
			"//[example]/g.xml",
			"//[192.0.2.1]/g.xml",
			"//[::1/g.xml",
			"//a[::1]/g.xml",
			"//%41.test/g.xml",
			"//%C3%A9.test/g.xml",
			"//%ZZ.test/g.xml",
			"//us|er@host/g.xml",
			"//user:pass@host/g.xml",
			"//user%41@host/g.xml",
			"//user%ZZ@host/g.xml",
			"//user@:80/g.xml",
			"///path/to/file.xml",
			"//host:abc/g.xml",
			"//例え.test/g.xml",
		}
		for _, sample := range samples {
			u, err := url.Parse(sample)
			want := err == nil && u.Scheme == "" && u.Hostname() != ""
			got := epgValidSchemeRelativeRef(sample)
			if got != want {
				t.Errorf("epgValidSchemeRelativeRef(%q) = %v, want %v (url.Parse err=%v host=%q)", sample, got, want, err, func() string {
					if u == nil {
						return ""
					}
					return u.Hostname()
				}())
			}
		}
	})
}
