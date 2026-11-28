package source

import (
	"container/list"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	hlsDefineTag                = "#EXT-X-DEFINE:"
	maxHLSProxyTargets          = 4096
	MaxExpandedHLSPlaylistBytes = 16 << 20
	MaxHLSResolvedURILen        = 64 << 10
	maxHLSProxyRegistryBytes    = 16 << 20
)

// ErrHLSPlaylistTooLarge is returned when EXT-X-DEFINE variable expansion or playlist
// rewriting would exceed the configured cumulative output byte budget.
var ErrHLSPlaylistTooLarge = errors.New("expanded HLS playlist exceeds size limit")

var (
	hlsQuotedAttribute = regexp.MustCompile(`(^|[, \t]+)[A-Z0-9-]+[ \t]*=[ \t]*"[^"]*"`)
	hlsVariableName    = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	hlsVariableRef     = regexp.MustCompile(`\{\$[a-zA-Z0-9_-]+\}`)
)

// HLSVariables is an immutable snapshot of a playlist's resolved EXT-X-DEFINE values.
type HLSVariables struct {
	values      map[string]string
	definitions string
}

// Definitions serializes the resolved values as EXT-X-DEFINE tags for a synthetic master.
func (v HLSVariables) Definitions() string { return v.definitions }

type hlsProxyTarget struct {
	url       string
	inherited HLSVariables
	recent    *list.Element
}

type hlsProxyTargetKey struct {
	url         string
	definitions string
}

// HLSProxyTargets maps opaque capabilities to upstream URLs and their inherited variables.
// Its zero value is ready to use.
type HLSProxyTargets struct {
	mu         sync.Mutex
	targets    map[string]hlsProxyTarget
	tokens     map[hlsProxyTargetKey]string
	recent     list.List
	rootToken  string
	totalBytes int
}

func (a *HLSProxyTargets) Register(rawURL string, inherited HLSVariables) string {
	return a.register(rawURL, inherited, false)
}

// RegisterRoot keeps the published entry point available for the lifetime of the proxy.
func (a *HLSProxyTargets) RegisterRoot(rawURL string, inherited HLSVariables) string {
	return a.register(rawURL, inherited, true)
}

func (a *HLSProxyTargets) register(rawURL string, inherited HLSVariables, root bool) string {
	key := hlsProxyTargetKey{url: rawURL, definitions: inherited.definitions}
	a.mu.Lock()
	defer a.mu.Unlock()
	if token, ok := a.tokens[key]; ok {
		a.recent.MoveToFront(a.targets[token].recent)
		if root {
			a.rootToken = token
		}
		return token
	}
	if a.targets == nil {
		a.targets = make(map[string]hlsProxyTarget, 16)
		a.tokens = make(map[hlsProxyTargetKey]string, 16)
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	token := hex.EncodeToString(b[:])
	a.targets[token] = hlsProxyTarget{url: rawURL, inherited: inherited, recent: a.recent.PushFront(token)}
	a.tokens[key] = token
	a.totalBytes += len(rawURL) + len(inherited.definitions)
	if root {
		a.rootToken = token
	}
	for len(a.targets) > maxHLSProxyTargets || (a.totalBytes > maxHLSProxyRegistryBytes && len(a.targets) > 1) {
		oldest := a.recent.Back()
		if oldest == nil {
			break
		}
		if oldest.Value == a.rootToken {
			oldest = oldest.Prev()
		}
		if oldest == nil {
			break
		}
		oldToken := oldest.Value.(string)
		oldTarget := a.targets[oldToken]
		a.recent.Remove(oldest)
		delete(a.targets, oldToken)
		delete(a.tokens, hlsProxyTargetKey{url: oldTarget.url, definitions: oldTarget.inherited.definitions})
		a.totalBytes -= len(oldTarget.url) + len(oldTarget.inherited.definitions)
	}
	return token
}

func (a *HLSProxyTargets) Lookup(token string) (string, HLSVariables, bool) {
	a.mu.Lock()
	target, ok := a.targets[token]
	if ok {
		a.recent.MoveToFront(target.recent)
	}
	a.mu.Unlock()
	return target.url, target.inherited, ok
}

// Clear releases all registered targets.
func (a *HLSProxyTargets) Clear() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.targets = nil
	a.tokens = nil
	a.recent.Init()
	a.rootToken = ""
	a.totalBytes = 0
}

var hlsDeliveryDirectives = [...]string{"_HLS_msn", "_HLS_part", "_HLS_skip"}

// ForwardHLSDeliveryDirectives replaces stale reload controls on an allowlisted
// target, preserving the raw encoding and ordering of other query fields.
// It reports whether the incoming request asks for a blocking reload.
func ForwardHLSDeliveryDirectives(target *url.URL, incoming url.Values) bool {
	directives := url.Values{}
	for _, name := range hlsDeliveryDirectives {
		if incoming.Has(name) {
			directives.Set(name, incoming.Get(name))
		}
	}
	var fields []string
	if target.RawQuery != "" {
		for field := range strings.SplitSeq(target.RawQuery, "&") {
			key, _, _ := strings.Cut(field, "=")
			name, err := url.PathUnescape(key)
			if err != nil || !slices.Contains(hlsDeliveryDirectives[:], name) {
				fields = append(fields, field)
			}
		}
	}
	if len(directives) > 0 {
		fields = append(fields, directives.Encode())
	}
	target.RawQuery = strings.Join(fields, "&")
	return directives.Has("_HLS_msn") || directives.Has("_HLS_part")
}

// HLSBlockingReloadClient prepares a reusable client for blocking playlist reloads.
// Keep the base client's connection setup, proxy and redirect policies.
func HLSBlockingReloadClient(base *http.Client) *http.Client {
	const minimum = 20 * time.Second
	client := *base
	if client.Timeout > 0 && client.Timeout < minimum {
		client.Timeout = minimum
	}
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	if tr, ok := transport.(*http.Transport); ok && tr != nil &&
		tr.ResponseHeaderTimeout > 0 && tr.ResponseHeaderTimeout < minimum {
		clone := tr.Clone()
		clone.ResponseHeaderTimeout = minimum
		client.Transport = clone
		return &client
	}
	if client.Timeout == base.Timeout {
		return base
	}
	return &client
}

// ExpandHLSPlaylistURIs substitutes variables in URI lines and quoted attributes.
// Imported names are read from the parent scope, when supplied.
func ExpandHLSPlaylistURIs(text string, baseURL *url.URL, parent ...HLSVariables) string {
	var inherited HLSVariables
	if len(parent) > 0 {
		inherited = parent[0]
	}
	expanded, _ := ExpandHLSPlaylistWithVariables(text, baseURL, inherited)
	return expanded
}

// ExpandHLSPlaylistWithVariables also returns the resolved definitions for child playlists.
func ExpandHLSPlaylistWithVariables(text string, baseURL *url.URL, inherited HLSVariables) (string, HLSVariables) {
	expanded, vars, err := ExpandHLSPlaylistWithVariablesBounded(text, baseURL, inherited, MaxExpandedHLSPlaylistBytes)
	if err != nil {
		return "", HLSVariables{}
	}
	return expanded, vars
}

// ExpandHLSPlaylistWithVariablesBounded expands EXT-X-DEFINE variables while enforcing a
// cumulative output byte budget so repeated references to large values cannot exhaust memory.
func ExpandHLSPlaylistWithVariablesBounded(text string, baseURL *url.URL, inherited HLSVariables, maxBytes int) (string, HLSVariables, error) {
	if maxBytes <= 0 {
		maxBytes = MaxExpandedHLSPlaylistBytes
	}
	text = strings.TrimPrefix(text, "\uFEFF")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if len(text) > maxBytes {
		return "", HLSVariables{}, ErrHLSPlaylistTooLarge
	}
	if !strings.Contains(text, hlsDefineTag) {
		return text, HLSVariables{}, nil
	}
	lines := strings.Split(text, "\n")
	values := make(map[string]string)
	for _, line := range lines {
		definition, ok := strings.CutPrefix(strings.TrimSpace(line), hlsDefineTag)
		if !ok {
			continue
		}
		attrs := ParseHLSAttrList(definition)
		name := attrs["NAME"]
		value, found := attrs["VALUE"]
		if param := attrs["QUERYPARAM"]; param != "" {
			name = param
			value, found = hlsQueryParam(baseURL, param)
		} else if imported := attrs["IMPORT"]; imported != "" {
			name = imported
			value, found = inherited.values[name]
		}
		if found && hlsVariableName.MatchString(name) && !strings.ContainsAny(value, "\"\r\n") {
			values[name] = value
		}
	}

	var definitions strings.Builder
	for _, name := range slices.Sorted(maps.Keys(values)) {
		entry := hlsDefineTag + `NAME="` + name + `",VALUE="` + values[name] + "\"\n"
		if definitions.Len()+len(entry) > maxBytes {
			return "", HLSVariables{}, ErrHLSPlaylistTooLarge
		}
		definitions.WriteString(entry)
	}

	usedBytes := 0
	account := func(n int) error {
		if n < 0 || usedBytes+n > maxBytes {
			return ErrHLSPlaylistTooLarge
		}
		usedBytes += n
		return nil
	}

	expand := func(raw string) (string, error) {
		matches := hlsVariableRef.FindAllStringIndex(raw, -1)
		if len(matches) == 0 {
			if err := account(len(raw)); err != nil {
				return "", err
			}
			return raw, nil
		}
		// Compute expanded size before allocating so malicious expansions fail fast.
		outLen := len(raw)
		for _, m := range matches {
			ref := raw[m[0]:m[1]]
			if val, ok := values[ref[2:len(ref)-1]]; ok {
				outLen += len(val) - len(ref)
				if usedBytes+outLen > maxBytes {
					return "", ErrHLSPlaylistTooLarge
				}
			}
		}
		if err := account(outLen); err != nil {
			return "", err
		}
		var b strings.Builder
		b.Grow(outLen)
		last := 0
		for _, m := range matches {
			b.WriteString(raw[last:m[0]])
			ref := raw[m[0]:m[1]]
			if val, ok := values[ref[2:len(ref)-1]]; ok {
				b.WriteString(val)
			} else {
				b.WriteString(ref)
			}
			last = m[1]
		}
		b.WriteString(raw[last:])
		return b.String(), nil
	}

	for i, line := range lines {
		if i > 0 {
			if err := account(1); err != nil {
				return "", HLSVariables{}, err
			}
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, hlsDefineTag) {
			if err := account(len(line)); err != nil {
				return "", HLSVariables{}, err
			}
			continue
		}
		if !strings.HasPrefix(trimmed, "#") {
			exp, err := expand(trimmed)
			if err != nil {
				return "", HLSVariables{}, err
			}
			lines[i] = exp
		} else if tag, attrs, ok := strings.Cut(trimmed, ":"); ok && strings.HasPrefix(tag, "#EXT") && tag != "#EXTINF" {
			if err := account(len(tag) + 1); err != nil {
				return "", HLSVariables{}, err
			}
			expAttrs, err := rewriteHLSQuotedAttributesErr(attrs, func(_, value string) (string, error) {
				return expand(value)
			}, account)
			if err != nil {
				return "", HLSVariables{}, err
			}
			lines[i] = tag + ":" + expAttrs
		} else {
			if err := account(len(line)); err != nil {
				return "", HLSVariables{}, err
			}
		}
	}
	return strings.Join(lines, "\n"), HLSVariables{values: values, definitions: definitions.String()}, nil
}

func rewriteHLSQuotedAttributesErr(attrs string, rewrite func(name, value string) (string, error), account func(int) error) (string, error) {
	matches := hlsQuotedAttribute.FindAllStringIndex(attrs, -1)
	if len(matches) == 0 {
		if err := account(len(attrs)); err != nil {
			return "", err
		}
		return attrs, nil
	}
	var b strings.Builder
	last := 0
	for _, m := range matches {
		gap := attrs[last:m[0]]
		if err := account(len(gap)); err != nil {
			return "", err
		}
		b.WriteString(gap)
		attr := attrs[m[0]:m[1]]
		name, _, _ := strings.Cut(strings.TrimLeft(attr, ", \t"), "=")
		quote := strings.IndexByte(attr, '"')
		prefix := attr[:quote+1]
		if err := account(len(prefix) + 1); err != nil {
			return "", err
		}
		val, err := rewrite(strings.TrimSpace(name), attr[quote+1:len(attr)-1])
		if err != nil {
			return "", err
		}
		b.WriteString(prefix)
		b.WriteString(val)
		b.WriteByte('"')
		last = m[1]
	}
	tail := attrs[last:]
	if err := account(len(tail)); err != nil {
		return "", err
	}
	b.WriteString(tail)
	return b.String(), nil
}

func hlsQueryParam(baseURL *url.URL, name string) (string, bool) {
	if baseURL == nil {
		return "", false
	}
	for field := range strings.SplitSeq(baseURL.RawQuery, "&") {
		key, value, _ := strings.Cut(field, "=")
		decodedKey, err := url.PathUnescape(key)
		if err == nil && decodedKey == name {
			if decoded, err := url.PathUnescape(value); err == nil {
				return decoded, true
			}
		}
	}
	return "", false
}

func rewriteHLSURIAttributesErr(attrs string, rewrite func(string) (string, error)) (string, error) {
	matches := hlsQuotedAttribute.FindAllStringIndex(attrs, -1)
	if len(matches) == 0 {
		return attrs, nil
	}
	var b strings.Builder
	last := 0
	for _, m := range matches {
		b.WriteString(attrs[last:m[0]])
		attr := attrs[m[0]:m[1]]
		name, _, _ := strings.Cut(strings.TrimLeft(attr, ", \t"), "=")
		quote := strings.IndexByte(attr, '"')
		val := attr[quote+1 : len(attr)-1]
		trimmedName := strings.TrimSpace(name)
		if val != "" && (trimmedName == "URI" || trimmedName == "SERVER-URI") {
			rewritten, err := rewrite(val)
			if err != nil {
				return "", err
			}
			val = rewritten
		}
		b.WriteString(attr[:quote+1])
		b.WriteString(val)
		b.WriteByte('"')
		last = m[1]
	}
	b.WriteString(attrs[last:])
	return b.String(), nil
}

func resolveHLSHTTPReference(baseURL *url.URL, raw string) (*url.URL, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, false
	}
	if u.Scheme == "" && baseURL != nil {
		u = baseURL.ResolveReference(u)
	}
	return u, u.Scheme == "" || u.Scheme == "https" || u.Scheme == "http"
}

// ResolveHLSURIAttributes makes the HTTP(S) URI attributes in a playlist tag absolute.
func ResolveHLSURIAttributes(line string, baseURL *url.URL) string {
	out, err := ResolveHLSURIAttributesBounded(line, baseURL, MaxExpandedHLSPlaylistBytes)
	if err != nil {
		return line
	}
	return out
}

// ResolveHLSURIAttributesBounded resolves HTTP(S) URI attributes while enforcing per-URI
// and line byte budgets so long base URL paths cannot expand into unbounded strings.
func ResolveHLSURIAttributesBounded(line string, baseURL *url.URL, maxLineBytes int) (string, error) {
	if maxLineBytes <= 0 {
		maxLineBytes = MaxExpandedHLSPlaylistBytes
	}
	tag, attrs, ok := strings.Cut(line, ":")
	if !ok || baseURL == nil {
		if len(line) > maxLineBytes {
			return "", ErrHLSPlaylistTooLarge
		}
		return line, nil
	}
	used := len(tag) + 1
	rewritten, err := rewriteHLSURIAttributesErr(attrs, func(raw string) (string, error) {
		if u, ok := resolveHLSHTTPReference(baseURL, raw); ok {
			abs := u.String()
			if len(abs) > MaxHLSResolvedURILen || used+len(abs) > maxLineBytes {
				return "", ErrHLSPlaylistTooLarge
			}
			used += len(abs)
			return abs, nil
		}
		return raw, nil
	})
	if err != nil {
		return "", err
	}
	out := tag + ":" + rewritten
	if len(out) > maxLineBytes {
		return "", ErrHLSPlaylistTooLarge
	}
	return out, nil
}

// RewriteProxyHLSPlaylist resolves playlist references and passes each upstream URL and
// its local filename extension to the proxy that will serve it.
func RewriteProxyHLSPlaylist(text string, baseURL *url.URL, proxyURI func(absURL, ext string) string) string {
	return RewriteProxyHLSPlaylistWithVariables(text, baseURL, HLSVariables{}, func(absURL, ext string, _ HLSVariables) string {
		return proxyURI(absURL, ext)
	})
}

// RewriteProxyHLSPlaylistWithVariables propagates a snapshot of the master variables
// alongside each child playlist URL. Media playlists opt in to those values with IMPORT.
func RewriteProxyHLSPlaylistWithVariables(text string, baseURL *url.URL, inherited HLSVariables, proxyURI func(absURL, ext string, vars HLSVariables) string) string {
	out, err := RewriteProxyHLSPlaylistWithVariablesBounded(text, baseURL, inherited, MaxExpandedHLSPlaylistBytes, proxyURI)
	if err != nil {
		return ""
	}
	return out
}

// RewriteProxyHLSPlaylistWithVariablesBounded expands variables and rewrites playlist URIs
// within maxBytes, returning ErrHLSPlaylistTooLarge if expanded output or cumulative resolved
// upstream URIs exceed the configured budget.
func RewriteProxyHLSPlaylistWithVariablesBounded(text string, baseURL *url.URL, inherited HLSVariables, maxBytes int, proxyURI func(absURL, ext string, vars HLSVariables) string) (string, error) {
	if maxBytes <= 0 {
		maxBytes = MaxExpandedHLSPlaylistBytes
	}
	resolvedBytes := 0
	rewrite := func(raw string, playlist bool, defaultExt string, vars HLSVariables) (string, error) {
		u, ok := resolveHLSHTTPReference(baseURL, raw)
		if !ok {
			return raw, nil
		}
		abs := u.String()
		if len(abs) > MaxHLSResolvedURILen || resolvedBytes+len(abs) > maxBytes {
			return "", ErrHLSPlaylistTooLarge
		}
		resolvedBytes += len(abs)
		ext := proxyHLSExtension(path.Ext(u.Path), defaultExt)
		if playlist || isKnownPlaylistPath(u.Path) {
			ext = ".m3u8"
		}
		return proxyURI(abs, ext, vars), nil
	}

	expanded, variables, err := ExpandHLSPlaylistWithVariablesBounded(text, baseURL, inherited, maxBytes)
	if err != nil {
		return "", err
	}
	lines := strings.Split(expanded, "\n")
	segmentExt := ".ts"
	if slices.ContainsFunc(lines, func(line string) bool {
		return strings.HasPrefix(strings.TrimSpace(line), "#EXT-X-MAP:")
	}) {
		segmentExt = ".m4s"
	}
	// Native players may still need definitions for reference types handled
	// downstream, such as variables in hexadecimal attributes.
	var downstreamDefinitions string
	if variables.definitions != "" && slices.ContainsFunc(lines, func(line string) bool {
		line = strings.TrimSpace(line)
		return !strings.HasPrefix(line, hlsDefineTag) && hlsVariableRef.MatchString(line)
	}) {
		downstreamDefinitions = strings.TrimSuffix(variables.definitions, "\n")
	}
	var out strings.Builder
	out.Grow(min(len(expanded)+128, maxBytes))
	writeChunk := func(s string) error {
		if out.Len()+len(s) > maxBytes {
			return ErrHLSPlaylistTooLarge
		}
		out.WriteString(s)
		return nil
	}
	nextIsVariant := false
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if i > 0 {
			if out.Len()+1 > maxBytes {
				return "", ErrHLSPlaylistTooLarge
			}
			out.WriteByte('\n')
		}
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "#") {
			var vars HLSVariables
			if nextIsVariant {
				vars = variables
			}
			rewritten, err := rewrite(line, nextIsVariant, segmentExt, vars)
			if err != nil {
				return "", err
			}
			if err := writeChunk(rewritten); err != nil {
				return "", err
			}
			nextIsVariant = false
			continue
		}
		if strings.HasPrefix(line, hlsDefineTag) {
			// Drop upstream-only IMPORT and QUERYPARAM declarations from the
			// loopback response, using literal definitions if still needed.
			if err := writeChunk(downstreamDefinitions); err != nil {
				return "", err
			}
			downstreamDefinitions = ""
			continue
		}
		tag, rawAttrs, ok := strings.Cut(line, ":")
		if tag == "#EXT-X-STREAM-INF" || (tag == "#EXT-X-I-FRAME-STREAM-INF" && ParseHLSAttrList(rawAttrs)["URI"] == "") {
			nextIsVariant = true
		}
		if ok && strings.HasPrefix(tag, "#EXT") && tag != "#EXTINF" {
			var vars HLSVariables
			playlist := false
			defaultExt := ".ts"
			switch tag {
			case "#EXT-X-MEDIA", "#EXT-X-I-FRAME-STREAM-INF":
				playlist, vars = true, variables
			case "#EXT-X-RENDITION-REPORT":
				playlist, vars = true, inherited
			case "#EXT-X-MAP":
				defaultExt = ".mp4"
			case "#EXT-X-PART":
				defaultExt = segmentExt
			case "#EXT-X-PRELOAD-HINT":
				switch ParseHLSAttrList(rawAttrs)["TYPE"] {
				case "MAP":
					defaultExt = ".mp4"
				case "PART":
					defaultExt = segmentExt
				}
			}
			rewrittenAttrs, err := rewriteHLSURIAttributesErr(rawAttrs, func(value string) (string, error) {
				return rewrite(value, playlist, defaultExt, vars)
			})
			if err != nil {
				return "", err
			}
			line = tag + ":" + rewrittenAttrs
		}
		if err := writeChunk(line); err != nil {
			return "", err
		}
	}
	return out.String(), nil
}

func proxyHLSExtension(ext, defaultExt string) string {
	ext = strings.ToLower(ext)
	// Keep only extensions accepted by both FFmpeg 9.1 HLS allowlists.
	switch ext {
	case ".3gp", ".aac", ".avi", ".ac3", ".eac3", ".flac", ".mkv", ".m3u8", ".m4a", ".m4s", ".m4v", ".mpg", ".mov",
		".mp2", ".mp3", ".mp4", ".mpeg", ".mpegts", ".ogg", ".ogv", ".oga", ".ts", ".vob", ".vtt", ".wav", ".webvtt",
		".cmfv", ".cmfa", ".ec3", ".fmp4":
		return ext
	default:
		return defaultExt
	}
}

// ParseHLSAttrList parses a comma-separated HLS attribute list.
func ParseHLSAttrList(s string) map[string]string {
	out := make(map[string]string)
	i := 0
	n := len(s)
	for i < n {
		for i < n && (s[i] == ',' || s[i] == ' ' || s[i] == '\t') {
			i++
		}
		kStart := i
		for i < n && s[i] != '=' && s[i] != ',' {
			i++
		}
		if i >= n || s[i] != '=' {
			break
		}
		key := strings.ToUpper(strings.TrimSpace(s[kStart:i]))
		i++ // skip '='
		if i >= n {
			break
		}
		var val string
		if s[i] == '"' {
			i++
			vStart := i
			for i < n && s[i] != '"' {
				i++
			}
			val = s[vStart:i]
			if i < n && s[i] == '"' {
				i++
			}
		} else {
			vStart := i
			for i < n && s[i] != ',' {
				i++
			}
			val = strings.TrimSpace(s[vStart:i])
		}
		if key != "" {
			out[key] = val
		}
	}
	return out
}
