// Package updater checks the project's public GitHub Releases feed for a newer
// version. It only reads release metadata: it never downloads or executes a
// binary, and the download button it feeds opens the verified release page in
// the user's browser.
package updater

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"binggantv/internal/source"
)

const (
	// DefaultEndpoint is the hard-pinned GitHub Releases endpoint. It is a
	// package constant so a deep link, setting or config can never redirect the
	// update check to another repository.
	DefaultEndpoint = "https://api.github.com/repos/hackerlengyue/binggantv/releases/latest"

	releaseOwner = "hackerlengyue"
	releaseRepo  = "binggantv"

	// maxResponseBytes caps the release metadata this package will read. The
	// real payload is a few KiB; the cap stops a compromised or misconfigured
	// origin from streaming an unbounded body into memory.
	maxResponseBytes = 512 << 10
	// maxReleaseNotesBytes caps the release body kept for the UI.
	maxReleaseNotesBytes = 8 << 10
	maxReleaseNameBytes  = 256
	maxRedirects         = 3
	requestTimeout       = 10 * time.Second
)

var (
	// ErrNoStableRelease means the endpoint answered with a draft or (when not
	// requested) a prerelease, so there is no public version to compare.
	ErrNoStableRelease = errors.New("no stable release available")
	// ErrResponseTooLarge means the release metadata exceeded maxResponseBytes.
	ErrResponseTooLarge = errors.New("release metadata too large")
	// ErrInvalidRelease means the metadata failed validation.
	ErrInvalidRelease = errors.New("invalid release metadata")
)

// Release is the validated subset of a GitHub release payload.
type Release struct {
	Version     string
	Name        string
	HTMLURL     string
	Body        string
	PublishedAt time.Time
}

// Result is the outcome of one update check.
type Result struct {
	Current   string
	Release   Release
	HasUpdate bool
}

// Checker performs one read-only release check.
type Checker struct {
	// Client performs the request. When nil, Check builds a client with the
	// system proxy policy.
	Client *http.Client
	// Endpoint defaults to DefaultEndpoint. Tests may point it at an httptest
	// server; production code always leaves it empty.
	Endpoint string
	// CurrentVersion is the running build version, with or without a "v".
	CurrentVersion string
	// AllowPrerelease includes prereleases in the comparison when true.
	AllowPrerelease bool
}

// New returns a checker for currentVersion using client.
func New(client *http.Client, currentVersion string) *Checker {
	return &Checker{Client: client, CurrentVersion: currentVersion}
}

// Check fetches and validates the latest release and compares it with the
// running version. The request is bounded by ctx and by the client timeout.
func (c *Checker) Check(ctx context.Context) (*Result, error) {
	if c == nil {
		return nil, errors.New("updater: nil checker")
	}
	current := strings.TrimSpace(c.CurrentVersion)
	if _, err := parseSemver(current); err != nil {
		return nil, fmt.Errorf("updater: current version: %w", err)
	}
	endpoint := strings.TrimSpace(c.Endpoint)
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	endpointURL, err := url.Parse(endpoint)
	if err != nil || endpointURL.Host == "" {
		return nil, errors.New("updater: invalid endpoint")
	}
	client, err := c.httpClient(endpointURL)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("updater: build request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", userAgent(current))
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("updater: request release metadata: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Drain a bounded amount so the connection can be reused without
		// trusting the origin's content length.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("updater: release endpoint returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("updater: read release metadata: %w", err)
	}
	if len(raw) > maxResponseBytes {
		return nil, ErrResponseTooLarge
	}
	var payload releasePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("updater: decode release metadata: %w", err)
	}
	release, err := validateRelease(payload)
	if err != nil {
		return nil, err
	}
	if payload.Draft || (payload.Prerelease && !c.AllowPrerelease) {
		return nil, ErrNoStableRelease
	}
	cmp, err := CompareSemver(current, release.Version)
	if err != nil {
		return nil, err
	}
	return &Result{Current: current, Release: release, HasUpdate: cmp < 0}, nil
}

func (c *Checker) httpClient(endpoint *url.URL) (*http.Client, error) {
	client := c.Client
	if client == nil {
		var err error
		client, err = source.NewHTTPClient(requestTimeout, source.ProxyConfig{UseSystemProxy: true})
		if err != nil {
			return nil, fmt.Errorf("updater: build http client: %w", err)
		}
	}
	// The guard applies on every redirect hop as well as the first request.
	// Cloning the client leaves the caller's redirect policy and timeout alone.
	// A loopback endpoint is the unit-test/httptest case: the guard would block
	// the very address the test server listens on, and nothing but the pinned
	// production endpoint or a test can set Endpoint.
	guarded := client
	if !isLoopbackHost(endpoint.Hostname()) {
		guarded = source.WithRestrictedDialGuard(client)
	}
	clone := *guarded
	if clone.Timeout <= 0 {
		clone.Timeout = requestTimeout
	}
	clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return errors.New("updater: too many redirects")
		}
		return validateRedirectTarget(req.URL, endpoint)
	}
	return &clone, nil
}

// validateRedirectTarget keeps every redirect on an allowed GitHub host over
// HTTPS. A test endpoint may redirect within its own loopback host.
func validateRedirectTarget(target, endpoint *url.URL) error {
	if target == nil {
		return errors.New("updater: empty redirect target")
	}
	host := strings.ToLower(target.Hostname())
	if host == "" {
		return errors.New("updater: redirect without host")
	}
	switch host {
	case "api.github.com", "github.com":
		if target.Scheme != "https" {
			return fmt.Errorf("updater: refused non-https redirect to %s", host)
		}
		return nil
	}
	if !strings.EqualFold(host, endpoint.Hostname()) {
		return fmt.Errorf("updater: refused redirect to untrusted host %s", host)
	}
	// Test servers serve over http; production GitHub hosts are handled above.
	return nil
}

type releasePayload struct {
	TagName     string `json:"tag_name"`
	Name        string `json:"name"`
	HTMLURL     string `json:"html_url"`
	Body        string `json:"body"`
	Draft       bool   `json:"draft"`
	Prerelease  bool   `json:"prerelease"`
	PublishedAt string `json:"published_at"`
}

func validateRelease(p releasePayload) (Release, error) {
	version := strings.TrimSpace(p.TagName)
	if version == "" {
		return Release{}, fmt.Errorf("%w: missing tag_name", ErrInvalidRelease)
	}
	if _, err := parseSemver(version); err != nil {
		return Release{}, fmt.Errorf("%w: tag_name: %v", ErrInvalidRelease, err)
	}
	if !IsAllowedReleaseURL(p.HTMLURL) {
		return Release{}, fmt.Errorf("%w: html_url is not this project's release page", ErrInvalidRelease)
	}
	release := Release{
		Version: version,
		Name:    sanitizeText(p.Name, maxReleaseNameBytes),
		HTMLURL: strings.TrimSpace(p.HTMLURL),
		Body:    sanitizeNotes(p.Body),
	}
	if ts := strings.TrimSpace(p.PublishedAt); ts != "" {
		if t, err := time.Parse(time.RFC3339, ts); err == nil {
			release.PublishedAt = t
		}
	}
	return release, nil
}

// IsAllowedReleaseURL reports whether raw is an HTTPS page under this
// project's GitHub releases/tag path. Callers must apply it to every URL
// before opening a browser, so a compromised API response cannot turn the
// download button into a javascript:, file: or arbitrary-site launcher.
func IsAllowedReleaseURL(raw string) bool {
	if raw == "" || containsControl(raw) {
		return false
	}
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "github.com") ||
		u.User != nil || u.Port() != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	segments := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	if len(segments) < 5 {
		return false
	}
	return strings.EqualFold(segments[0], releaseOwner) &&
		strings.EqualFold(segments[1], releaseRepo) &&
		segments[2] == "releases" && segments[3] == "tag" &&
		segments[4] != "" && segments[4] != "." && segments[4] != ".."
}

func sanitizeNotes(raw string) string {
	return sanitizeTextWithNewlines(raw, maxReleaseNotesBytes)
}

func sanitizeText(raw string, limit int) string {
	return sanitizeTextWithNewlines(strings.Join(strings.Fields(raw), " "), limit)
}

// sanitizeTextWithNewlines drops control runes except '\n' (tabs and carriage
// returns become spaces) and bounds the UTF-8 result by bytes.
func sanitizeTextWithNewlines(raw string, limit int) string {
	var b strings.Builder
	for _, r := range raw {
		switch {
		case r == '\n':
			b.WriteRune(r)
		case r == '\t' || r == '\r':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f || unicode.IsControl(r):
			// Drop the rune entirely; it has no meaning in release notes.
		default:
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) <= limit {
		return out
	}
	// Cut on a rune boundary so the UI never receives invalid UTF-8.
	cut := limit
	for cut > 0 && !utf8.RuneStart(out[cut]) {
		cut--
	}
	return out[:cut]
}

func containsControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func userAgent(version string) string {
	return "binggantv/" + strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(version), "v"), "V")
}

// CompareSemver compares two version strings. A leading v/V and build metadata
// are ignored; the core must be Major.Minor.Patch. Pre-release precedence is
// semantic: 0.1.4-beta.1 < 0.1.4-beta.2 < 0.1.4.
func CompareSemver(a, b string) (int, error) {
	va, err := parseSemver(a)
	if err != nil {
		return 0, err
	}
	vb, err := parseSemver(b)
	if err != nil {
		return 0, err
	}
	return va.compare(vb), nil
}

type semver struct {
	major, minor, patch int
	pre                 []string
}

func parseSemver(raw string) (semver, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return semver{}, errors.New("empty version")
	}
	if s[0] == 'v' || s[0] == 'V' {
		s = s[1:]
	}
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	core, pre, hasPre := strings.Cut(s, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return semver{}, fmt.Errorf("version %q must be Major.Minor.Patch", raw)
	}
	var out semver
	dst := []*int{&out.major, &out.minor, &out.patch}
	for i, part := range parts {
		if part == "" || len(part) > 9 {
			return semver{}, fmt.Errorf("version %q has an invalid numeric segment", raw)
		}
		n := 0
		for j := 0; j < len(part); j++ {
			c := part[j]
			if c < '0' || c > '9' {
				return semver{}, fmt.Errorf("version %q has an invalid numeric segment", raw)
			}
			n = n*10 + int(c-'0')
		}
		*dst[i] = n
	}
	if hasPre {
		if pre == "" {
			return semver{}, fmt.Errorf("version %q has an empty prerelease", raw)
		}
		out.pre = strings.Split(pre, ".")
		for _, id := range out.pre {
			if id == "" {
				return semver{}, fmt.Errorf("version %q has an empty prerelease identifier", raw)
			}
			for j := 0; j < len(id); j++ {
				c := id[j]
				if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '-') {
					return semver{}, fmt.Errorf("version %q has an invalid prerelease identifier", raw)
				}
			}
		}
	}
	return out, nil
}

func (v semver) compare(other semver) int {
	switch {
	case v.major != other.major:
		return cmpInt(v.major, other.major)
	case v.minor != other.minor:
		return cmpInt(v.minor, other.minor)
	case v.patch != other.patch:
		return cmpInt(v.patch, other.patch)
	}
	// A release outranks any prerelease of the same core.
	switch {
	case len(v.pre) == 0 && len(other.pre) == 0:
		return 0
	case len(v.pre) == 0:
		return 1
	case len(other.pre) == 0:
		return -1
	}
	for i := 0; i < len(v.pre) && i < len(other.pre); i++ {
		if c := comparePrereleaseID(v.pre[i], other.pre[i]); c != 0 {
			return c
		}
	}
	return cmpInt(len(v.pre), len(other.pre))
}

func comparePrereleaseID(a, b string) int {
	aNum, aIsNum := numericID(a)
	bNum, bIsNum := numericID(b)
	switch {
	case aIsNum && bIsNum:
		return cmpInt(aNum, bNum)
	case aIsNum:
		return -1
	case bIsNum:
		return 1
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func numericID(s string) (int, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n := 0
	for i := 0; i < len(s); i++ {
		n = n*10 + int(s[i]-'0')
	}
	return n, true
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}
