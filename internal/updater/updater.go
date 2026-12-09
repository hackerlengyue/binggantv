// Package updater checks the project's public GitHub Releases feed for a newer
// version. It only reads release metadata: it never downloads or executes a
// binary, and the download button it feeds opens the verified release page in
// the user's browser.
package updater

import (
	"bytes"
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
	// DefaultEndpoint is the hard-pinned GitHub Releases endpoint for stable
	// releases. It is a package constant so a deep link, setting or config can
	// never redirect the update check to another repository.
	DefaultEndpoint = "https://api.github.com/repos/hackerlengyue/binggantv/releases/latest"
	// DefaultReleasesEndpoint is the hard-pinned GitHub Releases list endpoint
	// used when AllowPrerelease is enabled, because /releases/latest excludes
	// prereleases server-side.
	DefaultReleasesEndpoint = "https://api.github.com/repos/hackerlengyue/binggantv/releases?per_page=20"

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
	// ErrNoStableRelease means the endpoint has no eligible release to compare.
	ErrNoStableRelease = errors.New("no stable release available")
	// ErrRateLimited means GitHub temporarily refused further requests.
	ErrRateLimited = errors.New("release endpoint rate limited")
	// ErrResponseTooLarge means the release metadata exceeded maxResponseBytes.
	ErrResponseTooLarge = errors.New("release metadata too large")
	// ErrInvalidRelease means the metadata failed validation.
	ErrInvalidRelease = errors.New("invalid release metadata")
	// ErrTransport identifies failures while requesting or reading release metadata.
	ErrTransport = errors.New("update request transport failure")
)

// HTTPStatusError reports an unexpected response status from the release endpoint.
type HTTPStatusError struct {
	StatusCode int
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("updater: release endpoint returned HTTP %d", e.StatusCode)
}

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
	// testEndpointURL is a package-private loopback override used by tests.
	// Production code always leaves it empty so Check uses DefaultEndpoint.
	testEndpointURL string
	// CurrentVersion is the running build version, with or without a "v".
	CurrentVersion string
	// AllowPrerelease includes prereleases in the comparison when true.
	AllowPrerelease bool
}

// New returns a checker for currentVersion using client.
func New(client *http.Client, currentVersion string) *Checker {
	return &Checker{Client: client, CurrentVersion: currentVersion}
}

// SetLoopbackTestEndpoint configures a loopback-only test endpoint override.
// Non-loopback URLs are rejected so production code can never pivot the check
// away from DefaultEndpoint.
func (c *Checker) SetLoopbackTestEndpoint(raw string) error {
	if c == nil {
		return errors.New("updater: nil checker")
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		c.testEndpointURL = ""
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || !isLoopbackHost(u.Hostname()) {
		return errors.New("updater: test endpoint must be a loopback http(s) URL")
	}
	c.testEndpointURL = raw
	return nil
}

func (c *Checker) resolveEndpoint() string {
	if ep := strings.TrimSpace(c.testEndpointURL); ep != "" {
		return ep
	}
	if c.AllowPrerelease {
		return DefaultReleasesEndpoint
	}
	return DefaultEndpoint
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
	endpoint := c.resolveEndpoint()
	endpointURL, err := url.Parse(endpoint)
	if err != nil || endpointURL.Host == "" {
		return nil, errors.New("updater: invalid endpoint")
	}
	if endpoint != DefaultEndpoint && endpoint != DefaultReleasesEndpoint {
		if !isLoopbackHost(endpointURL.Hostname()) || (endpointURL.Scheme != "http" && endpointURL.Scheme != "https") {
			return nil, errors.New("updater: invalid endpoint")
		}
	} else if endpointURL.Scheme != "https" {
		return nil, errors.New("updater: endpoint must use https")
	}
	client, err := c.httpClient(endpointURL)
	if err != nil {
		return nil, err
	}
	if c.Client == nil || (!source.IsRestrictedDialGuarded(c.Client) && source.IsRestrictedDialGuarded(client)) {
		defer client.CloseIdleConnections()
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
		return nil, fmt.Errorf("%w: request release metadata: %w", ErrTransport, source.ScrubURLError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Drain a bounded amount so the connection can be reused without
		// trusting the origin's content length.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("updater: release endpoint returned HTTP %d: %w", resp.StatusCode, ErrNoStableRelease)
		}
		if resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode == http.StatusForbidden &&
			(resp.Header.Get("X-RateLimit-Remaining") == "0" || len(resp.Header.Values("Retry-After")) > 0)) {
			return nil, fmt.Errorf("updater: release endpoint returned HTTP %d: %w", resp.StatusCode, ErrRateLimited)
		}
		return nil, &HTTPStatusError{StatusCode: resp.StatusCode}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read release metadata: %w", ErrTransport, source.ScrubURLError(err))
	}
	if len(raw) > maxResponseBytes {
		return nil, ErrResponseTooLarge
	}
	trimmedRaw := bytes.TrimSpace(raw)
	var release Release
	if len(trimmedRaw) > 0 && trimmedRaw[0] == '[' {
		var rawItems []json.RawMessage
		if err := json.Unmarshal(trimmedRaw, &rawItems); err != nil {
			return nil, fmt.Errorf("%w: decode release metadata: %w", ErrInvalidRelease, err)
		}
		release, err = selectBestRelease(rawItems, c.AllowPrerelease)
		if err != nil {
			return nil, err
		}
	} else {
		var payload releasePayload
		if err := json.Unmarshal(trimmedRaw, &payload); err != nil {
			return nil, fmt.Errorf("%w: decode release metadata: %w", ErrInvalidRelease, err)
		}
		if payload.Draft || (payload.Prerelease && !c.AllowPrerelease) {
			return nil, ErrNoStableRelease
		}
		release, err = validateRelease(payload, c.AllowPrerelease)
		if err != nil {
			return nil, err
		}
	}
	cmp, err := CompareSemver(current, release.Version)
	if err != nil {
		return nil, err
	}
	return &Result{Current: current, Release: release, HasUpdate: cmp < 0}, nil
}

func selectBestRelease(rawItems []json.RawMessage, allowPrerelease bool) (Release, error) {
	var best Release
	found := false
	for _, raw := range rawItems {
		var p releasePayload
		if err := json.Unmarshal(raw, &p); err != nil {
			continue
		}
		if p.Draft || (p.Prerelease && !allowPrerelease) {
			continue
		}
		candidate, err := validateRelease(p, allowPrerelease)
		if err != nil {
			continue
		}
		if !found {
			best = candidate
			found = true
			continue
		}
		if cmp, err := CompareSemver(candidate.Version, best.Version); err == nil && cmp > 0 {
			best = candidate
		}
	}
	if !found {
		return Release{}, ErrNoStableRelease
	}
	return best, nil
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
	// the very address the test server listens on, and the package-private
	// override rejects any non-loopback URL.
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
	if endpoint == nil || !isLoopbackHost(endpoint.Hostname()) || !isLoopbackHost(host) ||
		!strings.EqualFold(host, endpoint.Hostname()) ||
		(target.Scheme != "http" && target.Scheme != "https") {
		return fmt.Errorf("updater: refused redirect to untrusted host %s", host)
	}
	// Loopback test servers serve over http/https; production GitHub hosts are handled above.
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

func validateRelease(p releasePayload, allowPrerelease bool) (Release, error) {
	version := strings.TrimSpace(p.TagName)
	if version == "" {
		return Release{}, fmt.Errorf("%w: missing tag_name", ErrInvalidRelease)
	}
	parsed, err := parseSemver(version)
	if err != nil {
		return Release{}, fmt.Errorf("%w: tag_name: %v", ErrInvalidRelease, err)
	}
	if !allowPrerelease && len(parsed.pre) > 0 {
		return Release{}, ErrNoStableRelease
	}
	if !IsAllowedReleaseURL(p.HTMLURL) {
		return Release{}, fmt.Errorf("%w: html_url is not this project's release page", ErrInvalidRelease)
	}
	release := Release{
		Version: version,
		Name:    sanitizeText(p.Name, maxReleaseNameBytes),
		HTMLURL: p.HTMLURL,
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
	if raw == "" || raw != strings.TrimSpace(raw) || containsControl(raw) || strings.ContainsAny(raw, "?#\\ ") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Opaque != "" ||
		!strings.EqualFold(u.Host, "github.com") ||
		u.User != nil || u.Port() != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	escaped := u.EscapedPath()
	if !strings.HasPrefix(escaped, "/") || strings.HasSuffix(escaped, "/") {
		return false
	}
	segments := strings.Split(escaped[1:], "/")
	if len(segments) != 5 || escaped != "/"+strings.Join(segments, "/") {
		return false
	}
	if !strings.EqualFold(segments[0], releaseOwner) ||
		!strings.EqualFold(segments[1], releaseRepo) ||
		segments[2] != "releases" || segments[3] != "tag" {
		return false
	}
	tag, err := url.PathUnescape(segments[4])
	if err != nil || tag == "" || tag == "." || tag == ".." ||
		strings.ContainsAny(tag, "/\\") || containsControl(tag) {
		return false
	}
	return true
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

const maxSemverLen = 128

func parseSemver(raw string) (semver, error) {
	if containsControl(raw) {
		return semver{}, fmt.Errorf("version %q contains control characters", raw)
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return semver{}, errors.New("empty version")
	}
	if len(s) > maxSemverLen {
		return semver{}, fmt.Errorf("version exceeds maximum length (%d)", maxSemverLen)
	}
	if s[0] == 'v' || s[0] == 'V' {
		s = s[1:]
	}
	base, build, hasBuild := strings.Cut(s, "+")
	if hasBuild {
		if build == "" {
			return semver{}, fmt.Errorf("version %q has empty build metadata", raw)
		}
		for _, id := range strings.Split(build, ".") {
			if id == "" || !isSemverIdent(id) {
				return semver{}, fmt.Errorf("version %q has an invalid build metadata identifier", raw)
			}
		}
	}
	core, pre, hasPre := strings.Cut(base, "-")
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
			if id == "" || !isSemverIdent(id) {
				return semver{}, fmt.Errorf("version %q has an invalid prerelease identifier", raw)
			}
		}
	}
	return out, nil
}

func isSemverIdent(id string) bool {
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '-') {
			return false
		}
	}
	return true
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
	aIsNum := isAllDigits(a)
	bIsNum := isAllDigits(b)
	switch {
	case aIsNum && bIsNum:
		return compareUnsignedDecimal(a, b)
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

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func compareUnsignedDecimal(a, b string) int {
	a = strings.TrimLeft(a, "0")
	b = strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		return cmpInt(len(a), len(b))
	}
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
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
