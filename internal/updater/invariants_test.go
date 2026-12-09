package updater

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"math/rand/v2"
	"net/url"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// TestProp_SemverStrictWeakOrderingAlgebra (U1) proves CompareSemver satisfies
// strict weak ordering axioms (reflexive, antisymmetric, transitive), build-
// metadata and v/V prefix invariance, prerelease < release, and exact big-int
// ordering on 40-digit numeric prerelease identifiers.
func TestProp_SemverStrictWeakOrderingAlgebra(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x0001, 0x5E37))

	genDigits := func(n int) string {
		b := make([]byte, n)
		b[0] = byte('1' + rng.IntN(9))
		for i := 1; i < n; i++ {
			b[i] = byte('0' + rng.IntN(10))
		}
		return string(b)
	}

	preTokens := []string{"alpha", "beta", "rc", "0", "1", "2", "10", "01", "a-1", "Z"}
	versions := make([]string, 0, 260)

	// Build a diverse randomized pool of valid SemVer strings (including 40-digit prereleases).
	for i := 0; i < 200; i++ {
		maj := rng.IntN(4)
		min := rng.IntN(4)
		pat := rng.IntN(4)
		prefix := ""
		switch rng.IntN(3) {
		case 1:
			prefix = "v"
		case 2:
			prefix = "V"
		}
		v := fmt.Sprintf("%s%d.%d.%d", prefix, maj, min, pat)
		if rng.IntN(3) != 0 {
			nPre := 1 + rng.IntN(3)
			parts := make([]string, nPre)
			for j := range parts {
				if rng.IntN(4) == 0 {
					parts[j] = genDigits(40)
				} else {
					parts[j] = preTokens[rng.IntN(len(preTokens))]
				}
			}
			v += "-" + strings.Join(parts, ".")
		}
		if rng.IntN(3) == 0 {
			v += fmt.Sprintf("+build.%d.sha%x", rng.IntN(100), rng.IntN(0xffff))
		}
		versions = append(versions, v)
	}

	// 1. Reflexivity, build-metadata invariance, v/V invariance, prerelease < release.
	for _, v := range versions {
		c, err := CompareSemver(v, v)
		if err != nil || c != 0 {
			t.Fatalf("reflexivity violated for %q: (%d, %v)", v, c, err)
		}
		baseNoBuild, _, _ := strings.Cut(v, "+")
		cMeta, err := CompareSemver(baseNoBuild+"+meta.1", baseNoBuild+"+other.999")
		if err != nil || cMeta != 0 {
			t.Fatalf("build metadata invariance violated for %q: (%d, %v)", v, cMeta, err)
		}
		stripped := strings.TrimLeft(baseNoBuild, "vV")
		if cPref, err := CompareSemver("v"+stripped, "V"+stripped); err != nil || cPref != 0 {
			t.Fatalf("v/V prefix invariance violated for %q: (%d, %v)", v, cPref, err)
		}
		if core, pre, hasPre := strings.Cut(stripped, "-"); hasPre && pre != "" {
			if cPre, err := CompareSemver(stripped, core); err != nil || cPre != -1 {
				t.Fatalf("prerelease < release violated: CompareSemver(%q, %q) = (%d, %v)", stripped, core, cPre, err)
			}
		}
	}

	// 2. Antisymmetry and transitivity across 1,500 randomized triples.
	for trial := 0; trial < 1500; trial++ {
		a := versions[rng.IntN(len(versions))]
		b := versions[rng.IntN(len(versions))]
		c := versions[rng.IntN(len(versions))]

		ab, err1 := CompareSemver(a, b)
		ba, err2 := CompareSemver(b, a)
		bc, err3 := CompareSemver(b, c)
		ac, err4 := CompareSemver(a, c)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
			t.Fatalf("trial %d unexpected parse error: %v %v %v %v", trial, err1, err2, err3, err4)
		}
		if ab != -ba {
			t.Fatalf("antisymmetry violated: cmp(%q,%q)=%d vs cmp(%q,%q)=%d", a, b, ab, b, a, ba)
		}
		if ab <= 0 && bc <= 0 && ac > 0 {
			t.Fatalf("transitivity (<=) violated: %q <= %q <= %q but cmp(a,c)=%d", a, b, c, ac)
		}
		if ((ab < 0 && bc <= 0) || (ab <= 0 && bc < 0)) && ac >= 0 {
			t.Fatalf("strict transitivity (<) violated: (%q,%q,%q) ab=%d bc=%d ac=%d", a, b, c, ab, bc, ac)
		}
		if ab == 0 && bc == 0 && ac != 0 {
			t.Fatalf("equivalence transitivity violated: %q == %q == %q but cmp(a,c)=%d", a, b, c, ac)
		}
	}

	// 3. 40-digit big-int numeric prereleases agree strictly with math/big.Int.Cmp.
	for trial := 0; trial < 200; trial++ {
		dA := genDigits(40)
		dB := genDigits(40)
		if trial%5 == 0 {
			// Same value with leading zeros.
			dB = "000" + dA
		}
		bigA, _ := new(big.Int).SetString(dA, 10)
		bigB, _ := new(big.Int).SetString(dB, 10)
		want := bigA.Cmp(bigB)
		got, err := CompareSemver("1.2.3-"+dA, "1.2.3-"+dB)
		if err != nil {
			t.Fatalf("40-digit prerelease parse error: %v", err)
		}
		if got != want {
			t.Fatalf("40-digit prerelease cmp(%s, %s) = %d, want %d", dA, dB, got, want)
		}
	}
}

// FuzzCompareSemver (U1) fuzzes CompareSemver on arbitrary strings to prove
// crash freedom, antisymmetry, reflexivity, and bounded output {-1,0,1}.
func FuzzCompareSemver(f *testing.F) {
	f.Add("1.0.0", "1.0.1")
	f.Add("v1.0.0-alpha.1", "V1.0.0-alpha.beta")
	f.Add("1.0.0+20130313144700", "1.0.0+exp.sha.5114f85")
	f.Add("1.0.0-9999999999999999999999999999999999999999", "1.0.0-10000000000000000000000000000000000000000")
	f.Add("invalid", "1.0.0")
	f.Add("1.2.3-", "1.2.3+")
	f.Add("", "")

	f.Fuzz(func(t *testing.T, a, b string) {
		ab, errAB := CompareSemver(a, b)
		ba, errBA := CompareSemver(b, a)
		if (errAB == nil) != (errBA == nil) {
			t.Fatalf("error asymmetry on (%q, %q): errAB=%v errBA=%v", a, b, errAB, errBA)
		}
		if errAB != nil {
			return
		}
		if ab < -1 || ab > 1 {
			t.Fatalf("CompareSemver(%q, %q) out of range: %d", a, b, ab)
		}
		if ab != -ba {
			t.Fatalf("antisymmetry violated on (%q, %q): ab=%d ba=%d", a, b, ab, ba)
		}
		if aa, errAA := CompareSemver(a, a); errAA != nil || aa != 0 {
			t.Fatalf("reflexivity violated on %q: (%d, %v)", a, aa, errAA)
		}
	})
}

// FuzzIsAllowedReleaseURL (U2) fuzzes IsAllowedReleaseURL proving every
// accepted URL is strictly pinned to https://github.com/<owner>/<repo>/releases/tag/<tag>
// with no query, fragment, userinfo, port, traversal, or control characters.
func FuzzIsAllowedReleaseURL(f *testing.F) {
	f.Add("https://github.com/hackerlengyue/binggantv/releases/tag/v1.2.3")
	f.Add("https://GITHUB.COM/HackerLengYue/BingGanTV/releases/tag/v1.2.3-rc.1")
	f.Add("http://github.com/hackerlengyue/binggantv/releases/tag/v1.2.3")
	f.Add("https://github.com:443/hackerlengyue/binggantv/releases/tag/v1.2.3")
	f.Add("https://user@github.com/hackerlengyue/binggantv/releases/tag/v1.2.3")
	f.Add("https://github.com/hackerlengyue/binggantv/releases/tag/..")
	f.Add("https://github.com/hackerlengyue/binggantv/releases/tag/v1%2F..%2Fevil")
	f.Add("https://github.com/hackerlengyue/binggantv/releases/tag/v1.2.3?q=1")
	f.Add("https://github.com/hackerlengyue/binggantv/releases/tag/v1.2.3#frag")
	f.Add("javascript:alert(1)")
	f.Add("file:///etc/passwd")

	f.Fuzz(func(t *testing.T, raw string) {
		if !IsAllowedReleaseURL(raw) {
			return
		}
		if raw != strings.TrimSpace(raw) || containsControl(raw) || strings.ContainsAny(raw, "?#\\ ") {
			t.Fatalf("IsAllowedReleaseURL accepted dirty URL %q", raw)
		}
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("IsAllowedReleaseURL accepted unparseable URL %q: %v", raw, err)
		}
		if u.Scheme != "https" || !strings.EqualFold(u.Host, "github.com") || u.User != nil || u.Port() != "" || u.RawQuery != "" || u.Fragment != "" {
			t.Fatalf("IsAllowedReleaseURL violated host/scheme pinning on %q: %+v", raw, u)
		}
		segs := strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
		if len(segs) != 5 || !strings.EqualFold(segs[0], releaseOwner) || !strings.EqualFold(segs[1], releaseRepo) || segs[2] != "releases" || segs[3] != "tag" {
			t.Fatalf("IsAllowedReleaseURL violated path pinning on %q: segs=%q", raw, segs)
		}
		tag, err := url.PathUnescape(segs[4])
		if err != nil || tag == "" || tag == "." || tag == ".." || strings.ContainsAny(tag, "/\\") {
			t.Fatalf("IsAllowedReleaseURL accepted unsafe tag %q in %q", tag, raw)
		}
	})
}

// TestProp_SelectBestReleasePermutationInvarianceAndSanitizeNotes (U2) verifies
// permutation invariance of selectBestRelease (10 random shuffles per trial)
// and control-character stripping, UTF-8 validity, byte capping, and idempotence
// of sanitizeNotes.
func TestProp_SelectBestReleasePermutationInvarianceAndSanitizeNotes(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x0002, 0xBEEF))

	// 1. Permutation-invariant selectBestRelease (50 trials × 10 random shuffles × both allowPrerelease modes).
	for trial := 0; trial < 50; trial++ {
		nItems := 5 + rng.IntN(10)
		items := make([]json.RawMessage, 0, nItems)
		usedTags := make(map[string]bool)

		for i := 0; i < nItems; i++ {
			kind := rng.IntN(6)
			if kind == 5 {
				items = append(items, json.RawMessage(`{invalid json`))
				continue
			}
			// Generate distinct SemVer tags so there are no SemVer ties with differing metadata.
			var tag string
			for {
				maj := rng.IntN(4)
				min := rng.IntN(6)
				pat := rng.IntN(10)
				tag = fmt.Sprintf("v%d.%d.%d", maj, min, pat)
				if kind == 1 || kind == 2 {
					tag += fmt.Sprintf("-rc.%d", 1+rng.IntN(5))
				}
				if !usedTags[tag] {
					usedTags[tag] = true
					break
				}
			}
			p := releasePayload{
				TagName:    tag,
				Name:       "Release " + tag,
				HTMLURL:    "https://github.com/hackerlengyue/binggantv/releases/tag/" + tag,
				Body:       "Notes for " + tag,
				Draft:      kind == 3,
				Prerelease: kind == 1,
			}
			if kind == 4 {
				p.HTMLURL = "https://evil.example.com/phish/" + tag
			}
			raw, _ := json.Marshal(p)
			items = append(items, raw)
		}

		for _, allowPre := range []bool{false, true} {
			baseline, baseErr := selectBestRelease(items, allowPre)
			for shuffle := 0; shuffle < 10; shuffle++ {
				perm := make([]json.RawMessage, len(items))
				copy(perm, items)
				rng.Shuffle(len(perm), func(i, j int) { perm[i], perm[j] = perm[j], perm[i] })

				got, gotErr := selectBestRelease(perm, allowPre)
				if (baseErr == nil) != (gotErr == nil) {
					t.Fatalf("trial %d allowPre=%v shuffle %d error mismatch: base=%v got=%v", trial, allowPre, shuffle, baseErr, gotErr)
				}
				if baseErr != nil {
					if !errors.Is(gotErr, ErrNoStableRelease) {
						t.Fatalf("trial %d allowPre=%v unexpected err=%v, want ErrNoStableRelease", trial, allowPre, gotErr)
					}
					continue
				}
				if got.Version != baseline.Version || got.HTMLURL != baseline.HTMLURL {
					t.Fatalf("trial %d allowPre=%v shuffle %d permutation broke invariance: got %q want %q",
						trial, allowPre, shuffle, got.Version, baseline.Version)
				}
				if !IsAllowedReleaseURL(got.HTMLURL) {
					t.Fatalf("trial %d selected disallowed URL %q", trial, got.HTMLURL)
				}
				if !allowPre {
					parsed, err := parseSemver(got.Version)
					if err != nil || len(parsed.pre) > 0 {
						t.Fatalf("trial %d allowPre=false selected prerelease %q", trial, got.Version)
					}
				}
			}
		}
	}

	// 2. sanitizeNotes control-character stripping, byte-cap, UTF-8 validity, and idempotence PBT.
	alphabet := []rune{
		'A', 'z', '0', ' ', '\n', '\r', '\t', '\x00', '\x07', '\x1b', '\x7f', '\u0085', '\u009f',
		'中', '文', 'ع', 'ر', '🚀', '🎬',
	}
	for trial := 0; trial < 200; trial++ {
		nRunes := rng.IntN(maxReleaseNotesBytes + 600)
		var sb strings.Builder
		for i := 0; i < nRunes; i++ {
			sb.WriteRune(alphabet[rng.IntN(len(alphabet))])
		}
		raw := sb.String()
		out := sanitizeNotes(raw)

		if len(out) > maxReleaseNotesBytes {
			t.Fatalf("trial %d sanitizeNotes exceeded byte cap: %d > %d", trial, len(out), maxReleaseNotesBytes)
		}
		if !utf8.ValidString(out) {
			t.Fatalf("trial %d sanitizeNotes produced invalid UTF-8", trial)
		}
		for _, r := range out {
			if r != '\n' && (r < 0x20 || r == 0x7f || unicode.IsControl(r)) {
				t.Fatalf("trial %d sanitizeNotes retained disallowed control rune U+%04X", trial, r)
			}
		}
		if again := sanitizeNotes(out); again != out {
			t.Fatalf("trial %d sanitizeNotes not idempotent", trial)
		}
	}
}
