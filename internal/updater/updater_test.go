package updater

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func releaseJSON(tag, htmlURL, body string) string {
	payload, _ := json.Marshal(map[string]any{
		"tag_name":     tag,
		"name":         "Cookie TV " + tag,
		"html_url":     htmlURL,
		"body":         body,
		"draft":        false,
		"prerelease":   false,
		"published_at": "2026-12-01T10:00:00Z",
		"assets":       []any{},
	})
	return string(payload)
}

func newReleaseServer(t *testing.T, status int, payload string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept"); got != "application/vnd.github+json" {
			t.Errorf("Accept header = %q", got)
		}
		if got := r.Header.Get("User-Agent"); got != "binggantv/0.1.4" {
			t.Errorf("User-Agent header = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(payload))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestCheckReportsNewerRelease(t *testing.T) {
	const htmlURL = "https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0"
	srv := newReleaseServer(t, http.StatusOK, releaseJSON("v0.2.0", htmlURL, "## Changes\n- Faster startup\n"))

	checker := New(srv.Client(), "0.1.4")
	checker.testEndpointURL = srv.URL
	res, err := checker.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !res.HasUpdate || res.Release.Version != "v0.2.0" || res.Release.HTMLURL != htmlURL {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !strings.Contains(res.Release.Body, "Faster startup") {
		t.Fatalf("release notes were not kept: %q", res.Release.Body)
	}
	if res.Release.PublishedAt.IsZero() {
		t.Fatalf("published_at was not parsed")
	}
}

func TestCheckSameOrOlderReleaseHasNoUpdate(t *testing.T) {
	for _, tag := range []string{"v0.1.4", "0.1.4", "v0.1.3"} {
		t.Run(tag, func(t *testing.T) {
			srv := newReleaseServer(t, http.StatusOK,
				releaseJSON(tag, "https://github.com/hackerlengyue/binggantv/releases/tag/"+tag, ""))
			checker := New(srv.Client(), "v0.1.4")
			checker.testEndpointURL = srv.URL
			res, err := checker.Check(context.Background())
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			if res.HasUpdate {
				t.Fatalf("%s incorrectly reported an update", tag)
			}
		})
	}
}

func TestCheckIgnoresDraftAndPrerelease(t *testing.T) {
	for _, tc := range []struct {
		name       string
		draft      bool
		prerelease bool
	}{
		{"draft", true, false},
		{"prerelease", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := fmt.Sprintf(`{
				"tag_name": "v0.2.0",
				"html_url": "https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0",
				"draft": %t,
				"prerelease": %t
			}`, tc.draft, tc.prerelease)
			srv := newReleaseServer(t, http.StatusOK, payload)
			checker := New(srv.Client(), "0.1.4")
			checker.testEndpointURL = srv.URL
			if _, err := checker.Check(context.Background()); !errors.Is(err, ErrNoStableRelease) {
				t.Fatalf("Check error = %v, want ErrNoStableRelease", err)
			}
		})
	}

	t.Run("draft without a tag", func(t *testing.T) {
		srv := newReleaseServer(t, http.StatusOK, `{"draft":true,"tag_name":""}`)
		checker := New(srv.Client(), "0.1.4")
		checker.testEndpointURL = srv.URL
		checker.AllowPrerelease = true
		if _, err := checker.Check(context.Background()); !errors.Is(err, ErrNoStableRelease) {
			t.Fatalf("Check error = %v, want ErrNoStableRelease", err)
		}
	})

	t.Run("prerelease tag with stable metadata", func(t *testing.T) {
		const tag = "v0.2.0-rc.1"
		srv := newReleaseServer(t, http.StatusOK, releaseJSON(tag, "https://github.com/hackerlengyue/binggantv/releases/tag/"+tag, ""))
		checker := New(srv.Client(), "0.1.4")
		checker.testEndpointURL = srv.URL
		if _, err := checker.Check(context.Background()); !errors.Is(err, ErrNoStableRelease) {
			t.Fatalf("Check error = %v, want ErrNoStableRelease", err)
		}
		checker.AllowPrerelease = true
		if res, err := checker.Check(context.Background()); err != nil || !res.HasUpdate || res.Release.Version != tag {
			t.Fatalf("Check = %+v, %v, want prerelease %s", res, err, tag)
		}
	})

	t.Run("prerelease allowed", func(t *testing.T) {
		payload := `{
			"tag_name": "v0.2.0-beta.1",
			"html_url": "https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0-beta.1",
			"prerelease": true
		}`
		srv := newReleaseServer(t, http.StatusOK, payload)
		checker := New(srv.Client(), "0.1.4")
		checker.testEndpointURL = srv.URL
		checker.AllowPrerelease = true
		res, err := checker.Check(context.Background())
		if err != nil || !res.HasUpdate {
			t.Fatalf("Check = %+v, %v; want a prerelease update", res, err)
		}
	})
}

func TestCheckRejectsUntrustedReleaseURL(t *testing.T) {
	for _, raw := range []string{
		"javascript:alert(1)",
		"file:///etc/passwd",
		"https://evil.example/hackerlengyue/binggantv/releases/tag/v0.2.0",
		"http://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0",
		"https://github.com/other/repo/releases/tag/v0.2.0",
		"https://github.com/hackerlengyue/binggantv/releases/download/v0.2.0/app.zip",
		"https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0?redirect=https://evil.example",
		"https://github.com@evil.example/hackerlengyue/binggantv/releases/tag/v0.2.0",
		"https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0/../../../../attacker/malware/releases/latest",
		"https://github.com/hackerlengyue/binggantv/releases/tag/%2e%2e",
		"https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0%2f..%2f..%2fattacker",
	} {
		t.Run(raw, func(t *testing.T) {
			payload := fmt.Sprintf(`{"tag_name":"v0.2.0","html_url":%q}`, raw)
			srv := newReleaseServer(t, http.StatusOK, payload)
			checker := New(srv.Client(), "0.1.4")
			checker.testEndpointURL = srv.URL
			if _, err := checker.Check(context.Background()); !errors.Is(err, ErrInvalidRelease) {
				t.Fatalf("Check error = %v, want ErrInvalidRelease", err)
			}
		})
	}
}

func TestCheckRejectsOversizedResponse(t *testing.T) {
	srv := newReleaseServer(t, http.StatusOK, strings.Repeat(" ", maxResponseBytes+1))
	checker := New(srv.Client(), "0.1.4")
	checker.testEndpointURL = srv.URL
	if _, err := checker.Check(context.Background()); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("Check error = %v, want ErrResponseTooLarge", err)
	}
}

func TestCheckRejectsRedirectToUntrustedHost(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example/hackerlengyue/binggantv/releases/tag/v0.2.0", http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	checker := New(srv.Client(), "0.1.4")
	checker.testEndpointURL = srv.URL
	if _, err := checker.Check(context.Background()); err == nil {
		t.Fatal("Check followed a redirect to an untrusted host")
	}
}

func TestCheckAndRedirectEnforceLoopbackAndHTTPS(t *testing.T) {
	checker := New(nil, "0.1.4")
	for _, bad := range []string{
		"http://api.github.com/repos/hackerlengyue/binggantv/releases/latest",
		"https://evil.example/releases/latest",
		"http://evil.example/releases/latest",
		"ftp://127.0.0.1/releases",
	} {
		if err := checker.SetLoopbackTestEndpoint(bad); err == nil {
			t.Errorf("SetLoopbackTestEndpoint(%q) = nil, want error", bad)
		}
		checker.testEndpointURL = bad
		if _, err := checker.Check(context.Background()); err == nil {
			t.Errorf("Check with endpoint %q succeeded, want error", bad)
		}
	}
	if err := checker.SetLoopbackTestEndpoint("http://127.0.0.1:8080/releases"); err != nil {
		t.Fatalf("SetLoopbackTestEndpoint(loopback) = %v", err)
	}

	// Non-loopback endpoints must never allow HTTP redirects even to their own hostname.
	nonLoopbackEndpoint, _ := url.Parse("https://custom.example/releases/latest")
	httpTarget, _ := url.Parse("http://custom.example/releases/latest")
	if err := validateRedirectTarget(httpTarget, nonLoopbackEndpoint); err == nil {
		t.Fatal("validateRedirectTarget allowed non-loopback HTTP redirect")
	}
	githubHTTP, _ := url.Parse("http://github.com/hackerlengyue/binggantv/releases/latest")
	defaultEP, _ := url.Parse(DefaultEndpoint)
	if err := validateRedirectTarget(githubHTTP, defaultEP); err == nil {
		t.Fatal("validateRedirectTarget allowed http redirect to github.com")
	}
	githubHTTPS, _ := url.Parse("https://github.com/hackerlengyue/binggantv/releases/latest")
	if err := validateRedirectTarget(githubHTTPS, defaultEP); err != nil {
		t.Fatalf("validateRedirectTarget rejected https github.com redirect: %v", err)
	}
}

func TestCheckRejectsHTTPError(t *testing.T) {
	srv := newReleaseServer(t, http.StatusForbidden, `{"message":"rate limited"}`)
	checker := New(srv.Client(), "0.1.4")
	checker.testEndpointURL = srv.URL
	if _, err := checker.Check(context.Background()); err == nil || !strings.Contains(err.Error(), "HTTP 403") || errors.Is(err, ErrRateLimited) {
		t.Fatalf("Check error = %v, want a generic HTTP 403 error", err)
	}
}

func TestCheckClassifiesGitHubHTTPStatuses(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		header   string
		value    string
		sentinel error
	}{
		{"no release", http.StatusNotFound, "", "", ErrNoStableRelease},
		{"rate limit status", http.StatusTooManyRequests, "", "", ErrRateLimited},
		{"primary rate limit", http.StatusForbidden, "X-RateLimit-Remaining", "0", ErrRateLimited},
		{"secondary rate limit", http.StatusForbidden, "Retry-After", "60", ErrRateLimited},
		{"empty retry header", http.StatusForbidden, "Retry-After", "", ErrRateLimited},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.header != "" {
					w.Header().Set(tc.header, tc.value)
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			checker := New(srv.Client(), "0.1.4")
			checker.testEndpointURL = srv.URL + "/releases/latest"
			_, err := checker.Check(context.Background())
			if !errors.Is(err, tc.sentinel) || !strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", tc.status)) {
				t.Fatalf("Check error = %v, want %v with HTTP %d", err, tc.sentinel, tc.status)
			}
		})
	}
}

func TestCheckRejectsInvalidCurrentVersion(t *testing.T) {
	checker := New(nil, "dev")
	checker.testEndpointURL = "http://127.0.0.1:1"
	if _, err := checker.Check(context.Background()); err == nil {
		t.Fatal("Check accepted a non-semver current version")
	}
}

func TestCheckSanitizesReleaseNotes(t *testing.T) {
	payload := releaseJSON("v0.2.0", "https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0",
		"line1\r\nline2\x00\x07\tend")
	srv := newReleaseServer(t, http.StatusOK, payload)
	checker := New(srv.Client(), "0.1.4")
	checker.testEndpointURL = srv.URL
	res, err := checker.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	body := res.Release.Body
	if strings.ContainsAny(body, "\x00\x07\r") {
		t.Fatalf("release notes kept control bytes: %q", body)
	}
	if !strings.Contains(body, "line1") || !strings.Contains(body, "\n") || !strings.Contains(body, "end") {
		t.Fatalf("release notes lost content: %q", body)
	}

	payload = releaseJSON("v0.2.0", "https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0",
		strings.Repeat("a", maxReleaseNotesBytes+100))
	srv = newReleaseServer(t, http.StatusOK, payload)
	checker = New(srv.Client(), "0.1.4")
	checker.testEndpointURL = srv.URL
	res, err = checker.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if len(res.Release.Body) > maxReleaseNotesBytes {
		t.Fatalf("release notes length = %d, want <= %d", len(res.Release.Body), maxReleaseNotesBytes)
	}
}

func TestCompareSemver(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"0.1.4", "0.1.4", 0},
		{"v0.1.4", "0.1.4", 0},
		{"V0.1.4", "0.1.4", 0},
		{"0.1.4+build.9-rc1", "v0.1.4", 0},
		{"0.1.3", "0.1.4", -1},
		{"0.2.0", "0.1.9", 1},
		{"1.0.0", "0.99.99", 1},
		{"0.1.4-beta.1", "0.1.4", -1},
		{"0.1.4", "0.1.4-rc.1", 1},
		{"0.1.4-beta.1", "0.1.4-beta.2", -1},
		{"0.1.4-beta.10", "0.1.4-beta.2", 1},
		{"0.1.4-beta.2", "0.1.4-beta.beta", -1},
		{"0.1.4-alpha", "0.1.4-alpha.1", -1},
		{"0.1.4-1", "0.1.4-alpha", -1},
		// >19-digit numeric prerelease identifiers must not overflow int64.
		{"0.1.4-99999999999999999999999999", "0.1.4-1", 1},
		{"0.1.4-99999999999999999999999998", "0.1.4-99999999999999999999999999", -1},
		{"0.1.4-00099999999999999999999999999", "0.1.4-99999999999999999999999999", 0},
	}
	for _, tc := range tests {
		got, err := CompareSemver(tc.a, tc.b)
		if err != nil {
			t.Errorf("CompareSemver(%q, %q): %v", tc.a, tc.b, err)
			continue
		}
		if got != tc.want {
			t.Errorf("CompareSemver(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
	for _, bad := range []string{
		"", "v", "1.2", "1.2.3.4", "1.2.x", "1..3", "1.2.3-",
		// Invalid / unsanitized / oversized build metadata (P1 #3).
		"1.2.3+",
		"1.2.3+a..b",
		"1.2.3+.a",
		"1.2.3+a.",
		"1.2.3+bad/char",
		"v0.2.0+\x00\x1b[31mred",
		"v0.2.0\n",
		"v0.2.0+" + strings.Repeat("a", 200),
	} {
		if _, err := CompareSemver(bad, "1.2.3"); err == nil {
			t.Errorf("CompareSemver accepted invalid version %q", bad)
		}
	}
}

func TestIsAllowedReleaseURL(t *testing.T) {
	valid := []string{
		"https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0",
		"https://github.com/HackerLengYue/BingGanTV/releases/tag/v0.2.0",
		"https://github.com/hackerlengyue/binggantv/releases/tag/V0.2.0-rc.1",
	}
	for _, raw := range valid {
		if !IsAllowedReleaseURL(raw) {
			t.Errorf("IsAllowedReleaseURL(%q) = false", raw)
		}
	}
	invalid := []string{
		"",
		"github.com/hackerlengyue/binggantv/releases/tag/v0.2.0",
		"https://github.com/hackerlengyue/binggantv/releases",
		"https://github.com/hackerlengyue/binggantv/releases/tag/",
		"https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0/",
		"https://github.com/hackerlengyue/binggantv/releases//tag/v0.2.0",
		"https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0/extra",
		"https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0/../../../../attacker/malware/releases/latest",
		"https://github.com/hackerlengyue/binggantv/releases/tag/.",
		"https://github.com/hackerlengyue/binggantv/releases/tag/..",
		"https://github.com/hackerlengyue/binggantv/releases/tag/%2e",
		"https://github.com/hackerlengyue/binggantv/releases/tag/%2e%2e",
		"https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0%2f..%2fother",
		"https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0%5cother",
		"https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0%00",
		"https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0?",
		"https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0#",
		"https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0\\evil",
		" https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0",
		"https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0 ",
		"https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0\n",
		"https:github.com/hackerlengyue/binggantv/releases/tag/v0.2.0",
		"https://github.com.evil.example/hackerlengyue/binggantv/releases/tag/v0.2.0",
	}
	for _, raw := range invalid {
		if IsAllowedReleaseURL(raw) {
			t.Errorf("IsAllowedReleaseURL(%q) = true", raw)
		}
	}
}

func TestCheckerEndpointSelection(t *testing.T) {
	stable := New(nil, "0.1.4")
	if got := stable.resolveEndpoint(); got != DefaultEndpoint {
		t.Fatalf("stable resolveEndpoint() = %q, want %q", got, DefaultEndpoint)
	}

	pre := New(nil, "0.1.4")
	pre.AllowPrerelease = true
	if got := pre.resolveEndpoint(); got != DefaultReleasesEndpoint {
		t.Fatalf("prerelease resolveEndpoint() = %q, want %q", got, DefaultReleasesEndpoint)
	}

	pre.testEndpointURL = "http://127.0.0.1:8080/releases"
	if got := pre.resolveEndpoint(); got != "http://127.0.0.1:8080/releases" {
		t.Fatalf("override resolveEndpoint() = %q", got)
	}
}

func TestCheckReleaseArraySelection(t *testing.T) {
	releasesArray := `[
		{
			"tag_name": "v9.0.0",
			"name": "Draft Future",
			"html_url": "https://github.com/hackerlengyue/binggantv/releases/tag/v9.0.0",
			"draft": true,
			"prerelease": false
		},
		{
			"tag_name": "not-a-semver",
			"name": "Bad Tag",
			"html_url": "https://github.com/hackerlengyue/binggantv/releases/tag/not-a-semver",
			"draft": false,
			"prerelease": false
		},
		{
			"tag_name": "v99.0.0",
			"name": "Untrusted URL",
			"html_url": "https://evil.example/hackerlengyue/binggantv/releases/tag/v99.0.0",
			"draft": false,
			"prerelease": false
		},
		{
			"tag_name": "v0.3.0-beta.1",
			"name": "Beta 1",
			"html_url": "https://github.com/hackerlengyue/binggantv/releases/tag/v0.3.0-beta.1",
			"draft": false,
			"prerelease": true
		},
		{
			"tag_name": "v0.2.0",
			"name": "Stable 0.2.0",
			"html_url": "https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0",
			"draft": false,
			"prerelease": false
		},
		{
			"tag_name": "v0.3.0-beta.2",
			"name": "Beta 2",
			"html_url": "https://github.com/hackerlengyue/binggantv/releases/tag/v0.3.0-beta.2",
			"draft": false,
			"prerelease": true
		}
	]`

	t.Run("AllowPrerelease picks highest semver across stable and prerelease", func(t *testing.T) {
		srv := newReleaseServer(t, http.StatusOK, releasesArray)
		checker := New(srv.Client(), "0.1.4")
		checker.testEndpointURL = srv.URL
		checker.AllowPrerelease = true
		res, err := checker.Check(context.Background())
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if !res.HasUpdate || res.Release.Version != "v0.3.0-beta.2" {
			t.Fatalf("got %+v, want v0.3.0-beta.2 with HasUpdate=true", res)
		}
	})

	t.Run("stable-only ignores prereleases in array", func(t *testing.T) {
		srv := newReleaseServer(t, http.StatusOK, releasesArray)
		checker := New(srv.Client(), "0.1.4")
		checker.testEndpointURL = srv.URL
		checker.AllowPrerelease = false
		res, err := checker.Check(context.Background())
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if !res.HasUpdate || res.Release.Version != "v0.2.0" {
			t.Fatalf("got %+v, want v0.2.0 with HasUpdate=true", res)
		}
	})

	t.Run("empty array returns ErrNoStableRelease", func(t *testing.T) {
		srv := newReleaseServer(t, http.StatusOK, `[]`)
		checker := New(srv.Client(), "0.1.4")
		checker.testEndpointURL = srv.URL
		checker.AllowPrerelease = true
		if _, err := checker.Check(context.Background()); !errors.Is(err, ErrNoStableRelease) {
			t.Fatalf("Check error = %v, want ErrNoStableRelease", err)
		}
	})

	t.Run("array with only prereleases returns ErrNoStableRelease when disallowed", func(t *testing.T) {
		onlyPre := `[{"tag_name":"v0.3.0-rc.1","html_url":"https://github.com/hackerlengyue/binggantv/releases/tag/v0.3.0-rc.1","prerelease":true}]`
		srv := newReleaseServer(t, http.StatusOK, onlyPre)
		checker := New(srv.Client(), "0.1.4")
		checker.testEndpointURL = srv.URL
		checker.AllowPrerelease = false
		if _, err := checker.Check(context.Background()); !errors.Is(err, ErrNoStableRelease) {
			t.Fatalf("Check error = %v, want ErrNoStableRelease", err)
		}
	})

	t.Run("skips malformed array element and selects subsequent valid release", func(t *testing.T) {
		mixed := `[
			{"tag_name": 7},
			{
				"tag_name": "v0.2.0-beta.1",
				"name": "Beta 1",
				"html_url": "https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0-beta.1",
				"draft": false,
				"prerelease": true
			}
		]`
		srv := newReleaseServer(t, http.StatusOK, mixed)
		checker := New(srv.Client(), "0.1.4")
		checker.testEndpointURL = srv.URL
		checker.AllowPrerelease = true
		res, err := checker.Check(context.Background())
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if !res.HasUpdate || res.Release.Version != "v0.2.0-beta.1" {
			t.Fatalf("got %+v, want v0.2.0-beta.1 with HasUpdate=true", res)
		}
	})
}

type closeIdleSpyTransport struct {
	base            http.RoundTripper
	closeIdleCalled int
}

func (s *closeIdleSpyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return s.base.RoundTrip(req)
}

func (s *closeIdleSpyTransport) CloseIdleConnections() {
	s.closeIdleCalled++
}

func TestCheckDoesNotCloseCallerSharedClientIdleConnections(t *testing.T) {
	srv := newReleaseServer(t, http.StatusOK,
		releaseJSON("v0.2.0", "https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0", ""))
	spy := &closeIdleSpyTransport{base: srv.Client().Transport}
	sharedClient := &http.Client{Transport: spy}

	checker := New(sharedClient, "0.1.4")
	checker.testEndpointURL = srv.URL
	res, err := checker.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !res.HasUpdate {
		t.Fatalf("expected HasUpdate=true, got %+v", res)
	}
	if spy.closeIdleCalled != 0 {
		t.Fatalf("CloseIdleConnections called %d times on caller-supplied client, want 0", spy.closeIdleCalled)
	}
}
