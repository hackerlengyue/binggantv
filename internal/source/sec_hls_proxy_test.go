package source

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSecSameOriginProxyRetriesIncompleteManifestRange(t *testing.T) {
	const mpd = "<MPD><Period/></MPD>"
	for _, tc := range []struct {
		name          string
		prefix        string
		rangeHeader   string
		contentRange  string
		retryBody     string
		retryEncoding string
		retryStatus   int
		wantStatus    int
	}{
		{"XML declaration", "<?xm", "bytes=0-3", "bytes 0-3/64", `<?xml version="1.0"?>` + mpd, "", http.StatusOK, http.StatusBadGateway},
		{"XML comment", "<!--", "bytes=0-3", "bytes 0-3/64", "<!-- comment -->" + mpd, "", http.StatusOK, http.StatusBadGateway},
		{"SDP version", "v=", "bytes=0-1", "bytes 0-1/64", "v=0\r\ns=stream\r\n", "", http.StatusOK, http.StatusBadGateway},
		{"retry still partial", "<!--", "bytes=0-3", "bytes 0-3/64", "<!--", "", http.StatusPartialContent, http.StatusBadGateway},
		{"retry still incomplete", "<?xm", "bytes=0-3", "bytes 0-3/64", "<?xm", "", http.StatusOK, http.StatusBadGateway},
		{"retry encoded", "<!--", "bytes=0-3", "bytes 0-3/64", "opaque", "br", http.StatusOK, http.StatusBadGateway},
		{"retry confirms binary", "v=", "bytes=0-1", "bytes 0-1/64", "v=\x00\xff", "", http.StatusOK, http.StatusOK},
		{"midstream binary", "<?xm", "bytes=16-19", "bytes 16-19/64", "", "", 0, http.StatusPartialContent},
		{"midstream SDP fragment", "v=0", "bytes=16-18", "bytes 16-18/64", "", "", 0, http.StatusPartialContent},
		{"unsolicited partial", "<!--", "", "bytes 0-3/64", "", "", 0, http.StatusBadGateway},
		{"tiny full binary", "v=0", "", "", "", "", 0, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var retries atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				if r.Header.Get("Range") == "" && tc.rangeHeader != "" {
					retries.Add(1)
					if tc.retryStatus == 0 {
						t.Error("unexpected unranged retry")
						w.WriteHeader(http.StatusBadGateway)
						return
					}
					if tc.retryStatus == http.StatusPartialContent {
						w.Header().Set("Content-Range", tc.contentRange)
					}
					if tc.retryEncoding != "" {
						w.Header().Set("Content-Encoding", tc.retryEncoding)
					}
					w.WriteHeader(tc.retryStatus)
					_, _ = io.WriteString(w, tc.retryBody)
					return
				}
				if tc.contentRange != "" {
					w.Header().Set("Content-Range", tc.contentRange)
					w.WriteHeader(http.StatusPartialContent)
				}
				_, _ = io.WriteString(w, tc.prefix)
			}))
			defer upstream.Close()

			local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), upstream.URL+"/live", SameOriginProxyOptions{DisableSystemProxy: true})
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			req := secProxyRequest(t, local)
			if tc.rangeHeader != "" {
				req.Header.Set("Range", tc.rangeHeader)
			}
			resp, err := upstream.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("HTTP %d %q, want %d", resp.StatusCode, body, tc.wantStatus)
			}
			if tc.retryStatus != 0 && retries.Load() != 1 {
				t.Fatalf("unranged requests = %d, want 1", retries.Load())
			}
			switch tc.wantStatus {
			case http.StatusOK:
				want := tc.prefix
				if tc.retryStatus != 0 {
					want = tc.retryBody
				}
				if string(body) != want {
					t.Fatalf("full binary body = %q, want %q", body, want)
				}
			case http.StatusPartialContent:
				if string(body) != tc.prefix || resp.Header.Get("Content-Range") != tc.contentRange {
					t.Fatalf("partial binary body = %q, headers %v", body, resp.Header)
				}
			}
		})
	}
}

func TestSecPlaylistSniffReadsSplitSDPVersionLine(t *testing.T) {
	const version = "v=0\r\n"
	prelude := strings.Repeat(" ", 64)
	for split := 1; split <= len("v=0"); split++ {
		t.Run(fmt.Sprintf("after %q", version[:split]), func(t *testing.T) {
			// MultiReader puts the prelude and each piece of the version line
			// in separate reads, independent of TCP packet coalescing.
			reader := io.MultiReader(strings.NewReader(prelude), strings.NewReader(version[:split]), strings.NewReader(version[split:]))
			prefix, _, _, err := readPlaylistSniffPrefix(reader, make([]byte, 512), 16)
			if err != nil && err != io.EOF {
				t.Fatal(err)
			}
			if string(prefix) != prelude+version || !unsupportedSameOriginManifest(nil, "application/octet-stream", prefix) {
				t.Fatalf("SDP sniff stopped at %q", prefix)
			}
		})
	}
}

func TestSecHLSProxyURISchemePolicy(t *testing.T) {
	base, err := url.Parse("https://media.example.test/live/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	metadata := []string{"#EXT-X-KEY", "#EXT-X-SESSION-KEY", "#EXT-X-MAP", "#EXT-X-MEDIA"}
	type uriLocation struct {
		name   string
		prefix string
		suffix string
		opaque bool
	}
	locations := []uriLocation{
		{name: "segment", prefix: "#EXTINF:2,\n"},
		{name: "variant", prefix: "#EXT-X-STREAM-INF:BANDWIDTH=1000\n"},
		{name: "iframe", prefix: "#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=1000,URI=\"", suffix: "\""},
		{name: "content steering", prefix: "#EXT-X-CONTENT-STEERING:SERVER-URI=\"", suffix: "\""},
	}
	for _, tag := range metadata {
		locations = append(locations, uriLocation{name: tag, prefix: tag + `:URI="`, suffix: `"`, opaque: true})
	}
	for _, location := range locations {
		t.Run(location.name, func(t *testing.T) {
			for _, scheme := range []string{"file", "subfile", "concat", "pipe", "fd", "lavfi", "cache", "crypto", "rtsp", "skd", "urn", "blob", "data", "https"} {
				t.Run(scheme, func(t *testing.T) {
					ref := scheme + ":fixture"
					switch scheme {
					case "file":
						ref = "file:///fixture.ts"
					case "https":
						ref = "https://media.example.test/sample"
					}
					calls := 0
					out, err := RewriteProxyHLSPlaylistWithVariablesBounded("#EXTM3U\n"+location.prefix+ref+location.suffix+"\n",
						base, HLSVariables{}, MaxExpandedHLSPlaylistBytes, func(_, ext string, _ HLSVariables) string {
							calls++
							return "/p/fixture" + ext
						})
					switch {
					case scheme == "https":
						if err != nil || calls != 1 || !strings.Contains(out, "/p/fixture") {
							t.Fatalf("HTTP rewrite returned %q, %v, calls=%d", out, err, calls)
						}
					case location.opaque && slices.Contains([]string{"skd", "urn", "blob", "data"}, scheme):
						if err != nil || calls != 0 || !strings.Contains(out, ref) {
							t.Fatalf("opaque metadata returned %q, %v, calls=%d", out, err, calls)
						}
					default:
						if !errors.Is(err, ErrHLSDisallowedURI) || out != "" || calls != 0 {
							t.Fatalf("URI validation returned %q, %v, calls=%d", out, err, calls)
						}
					}
				})
			}
		})
	}
	t.Run("malformed URI attribute", func(t *testing.T) {
		const manifest = "#EXTM3U\n#EXT-X-KEY:URI=https://media.example.test/key\n"
		_, err := RewriteProxyHLSPlaylistWithVariablesBounded(manifest, base, HLSVariables{}, MaxExpandedHLSPlaylistBytes,
			func(_, _ string, _ HLSVariables) string {
				t.Fatal("malformed URI reached registration")
				return ""
			})
		if !errors.Is(err, ErrHLSDisallowedURI) {
			t.Fatalf("unquoted URI error = %v", err)
		}
	})
	t.Run("attribute hidden behind a control separator", func(t *testing.T) {
		// Each manifest hides a URI attribute the parser must still see as its own
		// attribute: a lone CR is a line break to a player, and NUL / VT / FF are
		// terminators to several parsers that a raw manifest never legitimately carries.
		for _, tc := range []struct {
			name     string
			manifest string
		}{
			{"lone CR", "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\"\rURI=\"file:///etc/passwd\"\n"},
			{"vertical tab", "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\"\vSERVER-URI=\"subfile,,:,/etc/passwd\"\n"},
			{"form feed", "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\"\fSERVER-URI=\"subfile,,:,/etc/passwd\"\n"},
			{"NUL", "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\"\x00SERVER-URI=\"subfile,,:,/etc/passwd\"\n"},
			{"lone CR before segment line", "#EXTM3U\n#EXTINF:2,\rfile:///etc/passwd\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				calls := 0
				out, err := RewriteProxyHLSPlaylistWithVariablesBounded(tc.manifest, base, HLSVariables{}, MaxExpandedHLSPlaylistBytes,
					func(_, _ string, _ HLSVariables) string {
						calls++
						return "/p/fixture"
					})
				if !errors.Is(err, ErrHLSDisallowedURI) || out != "" || calls != 0 {
					t.Fatalf("manifest %q returned %q, %v, calls=%d", tc.manifest, out, err, calls)
				}
			})
		}
	})
	t.Run("control separator rejected by the expander too", func(t *testing.T) {
		for _, tc := range []struct{ name, manifest string }{
			{"vertical tab", "#EXTM3U\n#EXT-X-DEFINE:NAME=\"a\",VALUE=\"b\"\n#EXT-X-MEDIA:GROUP-ID=\"x\"\vURI=\"file:///etc/passwd\"\n"},
			{"form feed", "#EXTM3U\n#EXT-X-DEFINE:NAME=\"a\",VALUE=\"b\"\n#EXT-X-MEDIA:GROUP-ID=\"x\"\fURI=\"file:///etc/passwd\"\n"},
			{"NUL", "#EXTM3U\n#EXT-X-DEFINE:NAME=\"a\",VALUE=\"b\"\n#EXT-X-MEDIA:GROUP-ID=\"x\"\x00URI=\"file:///etc/passwd\"\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if out, _, err := ExpandHLSPlaylistWithVariablesBounded(tc.manifest, base, HLSVariables{}, MaxExpandedHLSPlaylistBytes); !errors.Is(err, ErrHLSDisallowedURI) || out != "" {
					t.Fatalf("expander returned %q, %v", out, err)
				}
			})
		}
	})
	t.Run("lone CR is a real line break", func(t *testing.T) {
		// The expander must split a bare CR into its own line, so a URI on the far side of
		// it is never expanded as an attribute of the line before.
		const manifest = "#EXTM3U\n#EXT-X-DEFINE:NAME=\"a\",VALUE=\"file:///etc/passwd\"\n#EXT-X-MEDIA:GROUP-ID=\"x\"\r{$a}\n"
		out, _, err := ExpandHLSPlaylistWithVariablesBounded(manifest, base, HLSVariables{}, MaxExpandedHLSPlaylistBytes)
		if err != nil || !strings.Contains(out, "GROUP-ID=\"x\"\nfile:///etc/passwd") {
			t.Fatalf("expander returned %q, %v", out, err)
		}
	})
	t.Run("legal attribute list still rewrites", func(t *testing.T) {
		// The widened anchor must not reclassify a well-formed manifest.
		const manifest = "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",URI=\"audio.m3u8\"\n"
		out, err := RewriteProxyHLSPlaylistWithVariablesBounded(manifest, base, HLSVariables{}, MaxExpandedHLSPlaylistBytes,
			func(_, ext string, _ HLSVariables) string { return "/p/fixture" + ext })
		if err != nil || !strings.Contains(out, `URI="/p/fixture.m3u8"`) || !strings.Contains(out, `GROUP-ID="a"`) {
			t.Fatalf("manifest rewrite = %q, %v", out, err)
		}
	})
}

func TestSecHLSProxyQueryCredentialScope(t *testing.T) {
	const marker = "query-fixture"
	base, err := url.Parse("https://media.example.test/live/master.m3u8?token=" + marker)
	if err != nil {
		t.Fatal(err)
	}
	const manifest = `#EXTM3U
#EXT-X-DEFINE:QUERYPARAM="token"
#EXT-X-DEFINE:NAME="label",VALUE="0x1234"
#EXT-X-DEFINE:NAME="alternate",VALUE="https://cdn.example.test/live/variant.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,NAME="{$token}",URI="audio.m3u8?token={$token}"
#EXT-X-STREAM-INF:BANDWIDTH=1000
https://media.example.test:443/live/variant.m3u8?token={$token}
#EXT-X-STREAM-INF:BANDWIDTH=2000
https://cdn.example.test/live/variant.m3u8?token={$token}
#EXT-X-STREAM-INF:BANDWIDTH=3000
{$alternate}?token={$token}
#EXT-X-STREAM-INF:BANDWIDTH=4000
https://cdn.example.test/live/alternate.m3u8
#EXT-X-KEY:METHOD=AES-128,IV={$label},URI="key.bin"
`
	var targets []string
	var local, foreign HLSVariables
	rewritten, err := RewriteProxyHLSPlaylistWithVariablesBounded(manifest, base, HLSVariables{}, MaxExpandedHLSPlaylistBytes,
		func(upstream, ext string, inherited HLSVariables) string {
			targets = append(targets, upstream)
			switch {
			case strings.HasSuffix(upstream, "variant.m3u8?token="+marker):
				local = inherited
			case strings.HasSuffix(upstream, "alternate.m3u8"):
				foreign = inherited
			}
			return "/p/fixture" + ext
		})
	want := []string{
		"https://media.example.test/live/audio.m3u8?token=" + marker,
		"https://media.example.test:443/live/variant.m3u8?token=" + marker,
		"https://cdn.example.test/live/alternate.m3u8",
		"https://media.example.test/live/key.bin",
	}
	if err != nil || !slices.Equal(targets, want) {
		t.Fatalf("upstream targets = %q, %v, want %q", targets, err, want)
	}
	const static = `#EXT-X-DEFINE:NAME="label",VALUE="0x1234"`
	if strings.Contains(rewritten, marker) || !strings.Contains(rewritten, "IV=0x1234") {
		t.Fatalf("incorrect downstream playlist: %q", rewritten)
	}
	for _, definitions := range []string{local.Definitions(), local.staticDefinitions, foreign.Definitions()} {
		if strings.Contains(definitions, marker) || !strings.Contains(definitions, static) {
			t.Fatalf("incorrect downstream definitions: %q", definitions)
		}
	}
	const queryDeclaration = `#EXT-X-DEFINE:QUERYPARAM="token"`
	if !strings.Contains(local.Definitions(), queryDeclaration) || strings.Contains(foreign.Definitions(), queryDeclaration) {
		t.Fatal("query declaration lost its origin scope")
	}
	segment := "#EXTM3U\n#EXT-X-DEFINE:IMPORT=\"token\"\nsegment.ts?token={$token}\n"
	if got := ExpandHLSPlaylistURIs(segment, base, local); !strings.Contains(got, "segment.ts?token="+marker) {
		t.Fatalf("same-origin IMPORT = %q", got)
	}
	other, err := url.Parse("https://cdn.example.test/live/alternate.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	for _, inherited := range []HLSVariables{local, foreign} {
		if got := ExpandHLSPlaylistURIs(segment, other, inherited); strings.Contains(got, marker) {
			t.Fatalf("cross-origin IMPORT published a query value: %q", got)
		}
	}

	mini := "#EXTM3U\n" + local.Definitions() + "#EXT-X-STREAM-INF:BANDWIDTH=1000\nvariant.m3u8\n"
	var rehydrated HLSVariables
	miniRewritten, err := RewriteProxyHLSPlaylistWithVariablesBounded(mini, base, HLSVariables{}, MaxExpandedHLSPlaylistBytes,
		func(_, ext string, vars HLSVariables) string {
			rehydrated = vars
			return "/p/fixture" + ext
		})
	if err != nil || strings.Contains(miniRewritten, queryDeclaration) || strings.Contains(miniRewritten, marker) ||
		!strings.Contains(ExpandHLSPlaylistURIs(segment, base, rehydrated), "segment.ts?token="+marker) {
		t.Fatalf("proxy rewrite did not preserve scoped imports: %q, %v", miniRewritten, err)
	}
}

func TestSecHLSProxyStagesWithinRegistryByteBudget(t *testing.T) {
	var targets HLSProxyTargets
	const root = "https://media.example.test/root.m3u8"
	const child = "https://media.example.test/child.m3u8"
	rootToken := targets.RegisterRoot(root, HLSVariables{})
	batch := targets.NewBatch()
	vars := HLSVariables{definitions: strings.Repeat("z", maxHLSProxyRegistryBytes-len(root)-len(child))}
	token, err := batch.Register(child, vars)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := targets.Lookup(token); ok {
		t.Fatal("staged target published before Commit")
	}
	if _, err := batch.Register(child+"/extra", HLSVariables{}); !errors.Is(err, ErrHLSProxyBudgetExceeded) {
		t.Fatalf("Register across byte limit = %v", err)
	}
	if err := batch.stage(hlsBatchEntry{size: 1}); !errors.Is(err, ErrHLSProxyBudgetExceeded) {
		t.Fatalf("stage across byte limit = %v", err)
	}
	if len(batch.entries) != 1 || batch.usedBytes != maxHLSProxyRegistryBytes-len(root) {
		t.Fatalf("rejected stage changed the batch: entries=%d bytes=%d", len(batch.entries), batch.usedBytes)
	}
	if err := batch.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []struct{ token, url string }{{rootToken, root}, {token, child}} {
		if got, _, ok := targets.Lookup(expected.token); !ok || got != expected.url {
			t.Fatalf("Lookup = %q, %t, want %q", got, ok, expected.url)
		}
	}
}

func TestHLSVariableRefSpans(t *testing.T) {
	raw := "x{$dir}/{$}/{$bad!{$GOOD_2-}}/{$with space}/{$next}{$last}"
	var refs []string
	for start, end := range hlsVariableRefs(raw) {
		refs = append(refs, raw[start:end])
	}
	if want := []string{"{$dir}", "{$GOOD_2-}", "{$next}", "{$last}"}; !slices.Equal(refs, want) {
		t.Fatalf("references = %q, want %q", refs, want)
	}
}

func TestParseHLSAttrListSkipsWhitespaceAfterEquals(t *testing.T) {
	got := ParseHLSAttrList(`BANDWIDTH= 1280000, CODECS= "avc1.4d401f,mp4a.40.2", RESOLUTION=	1280x720`)
	want := map[string]string{
		"BANDWIDTH":  "1280000",
		"CODECS":     "avc1.4d401f,mp4a.40.2",
		"RESOLUTION": "1280x720",
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %q, want %q (all: %v)", key, got[key], value, got)
		}
	}
}

// TestParseHLSAttrListKeepsEscapedQuoteInsideQuotedValue is the P3-2
// regression: a backslash-escaped quote inside a quoted attribute value must
// not terminate the value, and the attributes after it must survive.
func TestParseHLSAttrListKeepsEscapedQuoteInsideQuotedValue(t *testing.T) {
	got := ParseHLSAttrList(`X = "a\"b,c", Y = yes`)
	if got["X"] != `a\"b,c` {
		t.Fatalf("X = %q, want the full escaped value", got["X"])
	}
	if got["Y"] != "yes" {
		t.Fatalf("Y = %q, want yes", got["Y"])
	}
	got = ParseHLSAttrList(`A = "one\\two", B = "three"`)
	if got["A"] != `one\\two` || got["B"] != "three" {
		t.Fatalf("escaped backslash attrs = %#v", got)
	}
}
