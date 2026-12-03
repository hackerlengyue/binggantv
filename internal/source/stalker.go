package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"golang.org/x/net/http/httpguts"

	"binggantv/internal/model"
	"binggantv/internal/netx"
	"binggantv/internal/parser/m3u"
)

const stalkerMAG250UA = "Mozilla/5.0 (QtEmbedded; U; Linux; C) AppleWebKit/533.3 (KHTML, like Gecko) MAG200 stbapp ver: 2 rev: 250 Safari/533.3"

// StalkerClient emulates a MAG250 STB to talk to Stalker / Ministra portals.
type StalkerClient struct {
	PortalURL string
	MAC       string
	Headers   map[string]string
	Client    *http.Client

	// gate serializes the multi-request handshake/refresh sequences while letting queued
	// callers abort as soon as their context is done (see acquireOp).
	gateOnce         sync.Once
	gate             chan struct{}
	resolvedEndpoint string
	token            string
	seededSession    bool
}

func (s *StalkerClient) opGate() chan struct{} {
	s.gateOnce.Do(func() { s.gate = make(chan struct{}, 1) })
	return s.gate
}

// acquireOp waits for exclusive access to the client's session state. Unlike a mutex, the
// wait honors ctx so a caller queued behind a stalled handshake returns immediately on
// deadline/cancellation instead of blocking for the whole upstream timeout budget.
func (s *StalkerClient) acquireOp(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	gate := s.opGate()
	select {
	case gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *StalkerClient) releaseOp() { <-s.opGate() }

// FetchLive executes MAG250 get_profile + handshake, then loads genres and live channels.
func (s *StalkerClient) FetchLive(ctx context.Context) (*model.PlaylistResult, error) {
	ctx, cancel := playlistDownloadContext(ctx)
	defer cancel()
	if err := s.acquireOp(ctx); err != nil {
		return nil, downloadError("stalker", "Stalker 请求已取消", err)
	}
	defer s.releaseOp()
	portalURL := strings.TrimSpace(s.PortalURL)
	mac := normalizeMAC(s.MAC)
	if mac == "" {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Stage: "stalker", Detail: "请填写 MAC 地址（例如 00:1A:79:XX:XX:XX）"}
	}
	if _, err := s.ensureSession(ctx); err != nil {
		if isDownloadTimeout(err) || errors.Is(err, context.Canceled) {
			return nil, downloadError("stalker", "", err)
		}
		return nil, err
	}

	// Optional: fetch account info for expiration date.
	var expDate string
	if infoRaw, err := s.fetchSessionData(ctx, "?action=get_main_info&JsHttpRequest=1-xml&type=account_info"); err == nil {
		infoDoc := ojson.ParseBytes(infoRaw)
		expDate = xtreamText(infoDoc.Get("js.phone"))
	}

	// Fetch genres (categories).
	genreMap := make(map[string]string)
	genreOrder := make([]string, 0, 32)
	genreSeen := make(map[string]struct{})
	if genreRaw, err := s.fetchSessionData(ctx, "?action=get_genres&type=itv&JsHttpRequest=1-xml"); err == nil {
		genres := ojson.ParseBytes(genreRaw).Get("js")
		if genres.IsObject() {
			genres = genres.Get("data")
		}
		genres.ForEach(func(_, g ojson.Result) bool {
			gid := xtreamText(g.Get("id"))
			title := xtreamText(g.Get("title"))
			if gid != "" && title != "" {
				genreMap[gid] = title
				if _, dup := genreSeen[title]; !dup {
					genreSeen[title] = struct{}{}
					genreOrder = append(genreOrder, title)
				}
			}
			return true
		})
	}

	channels, usedCats, err := s.fetchLiveChannels(ctx, portalURL, mac, genreMap)
	if err != nil {
		if isDownloadTimeout(err) || errors.Is(err, context.Canceled) {
			return nil, downloadError("stalker", "", err)
		}
		var sourceErr *model.SourceError
		if errors.As(err, &sourceErr) {
			return nil, sourceErr
		}
		return nil, &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "连接 Stalker 服务失败", Err: err}
	}

	if len(channels) == 0 {
		return nil, &model.SourceError{Kind: model.ErrKindZeroChannels, Stage: "stalker"}
	}

	finalCats := make([]string, 0, len(usedCats))
	added := make(map[string]struct{}, len(usedCats))
	for _, g := range genreOrder {
		if _, dup := added[g]; dup {
			continue
		}
		if _, ok := usedCats[g]; ok {
			finalCats = append(finalCats, g)
			added[g] = struct{}{}
		}
	}
	for _, ch := range channels {
		g := ch.Group()
		if _, ok := added[g]; !ok {
			added[g] = struct{}{}
			finalCats = append(finalCats, g)
		}
	}

	return &model.PlaylistResult{
		Channels:   channels,
		Categories: finalCats,
		ExpDate:    expDate,
		MetaData: map[string]string{
			"endpoint": s.resolvedEndpoint,
			"token":    s.token,
		},
	}, nil
}

type stalkerPageStats struct {
	filteredIDs  []string
	unidentified [][sha256.Size]byte
	entries      int
	bytes        int64
	totalItems   int64
	maxPageItems int64
}

func unsupportedStalkerCatalogAction(err error) bool {
	var status *model.SourceError
	if !errors.As(err, &status) || status.Kind != model.ErrKindHTTPStatus {
		return false
	}
	switch status.StatusCode {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return true
	default:
		return false
	}
}

func (s *StalkerClient) fetchLiveChannels(ctx context.Context, portalURL, mac string, genres map[string]string) ([]model.Channel, map[string]struct{}, error) {
	catalogCtx := context.WithValue(ctx, stalkerCatalogContextKey{}, true)
	entriesLeft, bytesLeft := maxCatalogEntries, int64(maxCatalogParsedBytes)
	fetchPage := func(action string) ([]model.Channel, map[string]struct{}, stalkerPageStats, error) {
		var channels []model.Channel
		var groups map[string]struct{}
		var stats stalkerPageStats
		err := s.withSession(ctx, false, func(endpoint string) error {
			resp, err := s.openRequest(catalogCtx, endpoint+"?type=itv&action="+action+"&JsHttpRequest=1-xml&token="+url.QueryEscape(s.token))
			if err != nil {
				if action == "get_all_channels" && unsupportedStalkerCatalogAction(err) {
					groups = make(map[string]struct{})
					return nil
				}
				return err
			}
			defer func() { _ = resp.Body.Close() }()
			channels, groups, err = decodeStalkerChannelPage(resp.Body, portalURL, mac, genres, entriesLeft, bytesLeft, &stats)
			return err
		})
		entriesLeft -= stats.entries
		bytesLeft -= stats.bytes
		return channels, groups, stats, err
	}

	channels, groups, all, err := fetchPage("get_all_channels")
	if err != nil || (len(channels) > 0 && all.totalItems == 0) {
		return channels, groups, err
	}
	id := func(ch model.Channel) string {
		if streamID := ch[model.KeyStreamID]; streamID != "" {
			return "id:" + streamID
		}
		return "cmd:" + ch[model.KeyStalkerCmd]
	}
	seen := make(map[string]struct{}, len(channels))
	for _, ch := range channels {
		seen[id(ch)] = struct{}{}
	}
	// The bool records whether an entry has appeared in get_ordered_list.
	// Newly visited pages still count as progress when they happen to overlap
	// the partial get_all_channels result.
	catalog := make(map[string]bool, len(seen))
	for key := range seen {
		catalog[key] = false
	}
	unidentified := make(map[[sha256.Size]byte]bool)
	var orderedCount int
	recordID := func(key string, ordered bool) {
		if ordered && !catalog[key] {
			orderedCount++
		}
		catalog[key] = ordered
	}
	recordFiltered := func(stats stalkerPageStats, ordered bool) {
		for _, filteredID := range stats.filteredIDs {
			recordID("id:"+filteredID, ordered)
		}
		for _, digest := range stats.unidentified {
			if ordered && !unidentified[digest] {
				orderedCount++
			}
			unidentified[digest] = ordered
		}
	}
	recordFiltered(all, false)
	total := all.totalItems
	catalogSize := func() int64 { return int64(len(catalog) + len(unidentified)) }
	if len(channels) > 0 && catalogSize() >= total {
		return channels, groups, nil
	}
	const maxRepeatedStalkerPages = 2
	var pageSize int64
	var repeatedPages int
	for page := 1; ; page++ {
		if entriesLeft <= 0 || bytesLeft <= 0 {
			return nil, nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 分页频道列表超过上限", Err: errPlaylistTooLarge}
		}
		items, _, stats, err := fetchPage("get_ordered_list&p=" + strconv.Itoa(page))
		if err != nil {
			return nil, nil, err
		}
		before := orderedCount
		recordFiltered(stats, true)
		for _, ch := range items {
			key := id(ch)
			recordID(key, true)
			if _, exists := seen[key]; !exists {
				seen[key] = struct{}{}
				channels = append(channels, ch)
				groups[ch.Group()] = struct{}{}
			}
		}
		total = max(total, stats.totalItems)
		if stats.maxPageItems > 0 {
			pageSize = stats.maxPageItems
		}
		if orderedCount == before {
			repeatedPages++
		} else {
			repeatedPages = 0
		}
		if total > 0 && catalogSize() >= total {
			return channels, groups, nil
		}
		if stats.entries == 0 || repeatedPages > maxRepeatedStalkerPages ||
			(total == 0 && pageSize > 0 && int64(stats.entries) < pageSize) {
			if total > 0 {
				return nil, nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker",
					Detail: fmt.Sprintf("Stalker 分页频道列表不完整（收到 %d，预期 %d）", catalogSize(), total)}
			}
			return channels, groups, nil
		}
	}
}

// SeedSession initializes a previously obtained Stalker endpoint and token to skip redundant handshakes.
// It waits for any in-flight operation to finish so the seeded session is never interleaved
// with a concurrent handshake.
func (s *StalkerClient) SeedSession(endpoint, token string) {
	gate := s.opGate()
	gate <- struct{}{}
	defer func() { <-gate }()

	endpoint = strings.TrimSpace(endpoint)
	token = validStalkerToken(token)
	portalOrigin, _, err := normalizeHTTPServerURL(s.PortalURL)
	if err != nil || !m3u.IsValidHTTPURL(endpoint) || CanonicalOrigin(endpoint) != CanonicalOrigin(portalOrigin) || token == "" {
		s.resolvedEndpoint, s.token, s.seededSession = "", "", false
		return
	}
	s.resolvedEndpoint, s.token, s.seededSession = endpoint, token, true
}

func validStalkerToken(token string) string {
	if !httpguts.ValidHeaderFieldValue(token) || strings.IndexFunc(token, unicode.IsControl) >= 0 {
		return ""
	}
	return strings.TrimSpace(token)
}

func stalkerResponseToken(raw []byte) string {
	v := ojson.ParseBytes(raw).Get("js.token")
	if v.Type != ojson.String && v.Type != ojson.Number {
		return ""
	}
	return validStalkerToken(v.String())
}

// CreateLink resolves a Stalker channel's internal cmd string into a playable stream URL.
func (s *StalkerClient) CreateLink(ctx context.Context, cmd string) (string, error) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return "", &model.SourceError{Kind: model.ErrKindValidation, Stage: "stalker", Detail: "Stalker 频道缺少 cmd 参数"}
	}
	ctx, cancel := s.controlContext(ctx)
	defer cancel()
	if err := s.acquireOp(ctx); err != nil {
		return "", &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "Stalker 请求已取消", Err: err}
	}
	defer s.releaseOp()

	var resolved string
	err := s.withSession(ctx, true, func(endpoint string) error {
		raw, err := s.requestSessionData(ctx, endpoint, fmt.Sprintf("?action=create_link&type=itv&cmd=%s&JsHttpRequest=1-xml", url.QueryEscape(cmd)))
		if err != nil {
			return err
		}
		doc := ojson.ParseBytes(raw)
		js := doc.Get("js")
		link := xtreamText(js.Get("cmd"))
		if js.Type == ojson.String {
			link = xtreamText(js)
		}
		link = resolveStalkerLink(link, endpoint)
		if link == "" || !m3u.IsSupportedStreamURL(link) {
			return &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 未返回有效的网络播放地址"}
		}
		resolved = link
		return nil
	})
	if err != nil {
		var sourceErr *model.SourceError
		if !errors.As(err, &sourceErr) {
			err = &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "获取 Stalker 播放地址失败", Err: err}
		}
	}
	return resolved, err
}

func resolveStalkerLink(link, endpoint string) string {
	link = stripStalkerCmdPrefix(strings.TrimSpace(link))
	// Native URL consumers can interpret backslashes differently from net/url.
	if strings.Contains(link, "\\") {
		return ""
	}
	if !strings.HasPrefix(link, "/") {
		return guardStalkerAbsoluteLink(link, endpoint)
	}
	base, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	ref, err := url.Parse(link)
	if err != nil {
		return ""
	}
	if strings.HasPrefix(link, "//") {
		if ref.Hostname() == "" {
			return ""
		}
		return guardStalkerAbsoluteLink(base.ResolveReference(ref).String(), endpoint)
	}
	// MAG commands can refer to files in system and temporary directories.
	// Keep those paths out of the portal's HTTP URL space.
	clean := path.Clean(ref.Path)
	for _, dir := range []string{"/dev", "/etc", "/proc", "/sys", "/tmp", "/var/tmp", "/private/tmp"} {
		if clean == dir || strings.HasPrefix(clean, dir+"/") {
			return ""
		}
	}
	return base.ResolveReference(ref).String()
}

// guardStalkerAbsoluteLink rejects a portal-supplied absolute stream URL that points at a
// restricted host the portal does not already serve from. MAG commands return absolute URLs
// too, so guarding only the "//host/path" form would leave cloud metadata, loopback and LAN
// media addresses reachable from a portal response. Keeping the portal's own host exempt is
// what lets a LAN/loopback portal (and an httptest server) stream its own media.
func guardStalkerAbsoluteLink(link, endpoint string) string {
	link = strings.TrimSpace(link)
	if !m3u.IsSupportedStreamURL(link) || strings.Contains(link, "\\") {
		return ""
	}
	ref, err := url.Parse(link)
	if err != nil || ref.Hostname() == "" {
		return ""
	}
	host := normalizePortalMediaHost(ref.Hostname())
	if host == "" {
		return ""
	}
	if !isRestrictedPublicMediaHost(host) {
		return link
	}
	origin, _, err := normalizeHTTPServerURL(endpoint)
	if err != nil {
		return ""
	}
	base, err := url.Parse(origin)
	if err != nil {
		return ""
	}
	baseHost := normalizePortalMediaHost(base.Hostname())
	if baseHost == "" {
		return ""
	}
	requiresSameHost := isRestrictedNormalizedMediaHost(host)
	if sameHostName(host, baseHost) || (!requiresSameHost && isRestrictedPortalMediaHost(baseHost)) {
		return link
	}
	return ""
}

func (s *StalkerClient) withSession(ctx context.Context, retrySeeded bool, request func(endpoint string) error) error {
	for attempt := 0; ; attempt++ {
		endpoint, err := s.ensureSession(ctx)
		if err != nil {
			return err
		}
		err = request(endpoint)
		if err == nil {
			return nil
		}
		var sourceErr *model.SourceError
		authFailed := errors.As(err, &sourceErr) && sourceErr.Kind == model.ErrKindAuth
		if !authFailed && !(retrySeeded && s.seededSession) {
			return err
		}
		s.token = ""
		s.seededSession = false
		if attempt > 0 || ctx.Err() != nil {
			return err
		}
	}
}

func (s *StalkerClient) fetchSessionData(ctx context.Context, query string) ([]byte, error) {
	var raw []byte
	err := s.withSession(ctx, false, func(endpoint string) error {
		var err error
		raw, err = s.requestSessionData(ctx, endpoint, query)
		return err
	})
	return raw, err
}

func isStalkerAuthErrorText(raw string) bool {
	switch strings.ToLower(strings.TrimRight(strings.TrimSpace(raw), ".!")) {
	case "authorization failed", "authentication failed", "unauthorized", "not authorized",
		"invalid token", "not valid token", "expired token", "token expired":
		return true
	default:
		return false
	}
}

// stalkerErrorText extracts the plain text of a non-object response body so that
// JSON-quoted auth errors (`"Authorization failed."`) classify like bare ones.
func stalkerErrorText(raw []byte) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", false
	}
	if trimmed[0] == '"' {
		var unquoted string
		if err := stdjson.Unmarshal(trimmed, &unquoted); err == nil {
			return unquoted, true
		}
		return "", false
	}
	return string(trimmed), true
}

// stalkerBodyReportsAuthError reports whether a 200 response body carries an
// authorization failure. Ministra portals put these in error/message fields, in
// the nested js object, or return a bare JSON string such as "Invalid token".
func stalkerBodyReportsAuthError(raw []byte) bool {
	doc := ojson.ParseBytes(raw)
	if (!doc.Exists() && isStalkerAuthErrorText(string(bytes.TrimSpace(raw)))) ||
		(doc.Type == ojson.String && isStalkerAuthErrorText(doc.Str)) {
		return true
	}
	for _, field := range []string{"error", "message", "js.error", "js.message", "js"} {
		value := doc.Get(field)
		if value.Type != ojson.String {
			continue
		}
		if isStalkerAuthErrorText(value.Str) {
			return true
		}
	}
	return false
}

func (s *StalkerClient) requestSessionData(ctx context.Context, endpoint, query string) ([]byte, error) {
	raw, err := s.doRequest(ctx, endpoint+query+"&token="+url.QueryEscape(s.token))
	if err != nil {
		return nil, err
	}
	if stalkerBodyReportsAuthError(raw) {
		return nil, &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker"}
	}
	return raw, nil
}

func decodeStalkerChannels(r io.Reader, portalURL, mac string, genres map[string]string, maxEntries int, maxBytes int64) ([]model.Channel, map[string]struct{}, error) {
	return decodeStalkerChannelPage(r, portalURL, mac, genres, maxEntries, maxBytes, &stalkerPageStats{})
}

// decodeStalkerChannelPage incrementally decodes a Stalker channel-list JSON
// envelope (supporting both {"js":{"data":[...]}} and {"js":[...]}) while
// enforcing entry-count, cumulative parsed-byte, and clean truncation bounds.
func decodeStalkerChannelPage(
	r io.Reader,
	portalURL, mac string,
	genreMap map[string]string,
	maxEntries int,
	maxBytes int64,
	stats *stalkerPageStats,
) ([]model.Channel, map[string]struct{}, error) {
	if maxEntries <= 0 {
		maxEntries = maxCatalogEntries
	}
	if maxBytes <= 0 {
		maxBytes = maxCatalogParsedBytes
	}
	*stats = stalkerPageStats{}
	lr := &catalogLimitReader{r: r, limit: maxBytes}
	br := newBOMStrippingReader(lr)
	dec := stdjson.NewDecoder(br)
	dec.UseNumber()

	classifyErr := func(parseErr error, detail string) error {
		if lr.exceeded {
			return &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 频道列表体积超过上限", Err: errPlaylistTooLarge}
		}
		if lr.err != nil {
			// A wrapped *url.Error from the body may still name the portal URL
			// (including ?token=); scrub it before attaching to the error.
			return &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "读取 Stalker 频道列表失败", Err: scrubURLError(lr.err)}
		}
		return &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: detail, Err: parseErr}
	}

	var channels []model.Channel
	usedCats := make(map[string]struct{})
	entryCount := 0
	var parsedBytes int64
	defer func() {
		stats.entries = entryCount
		stats.bytes = max(lr.read, parsedBytes)
	}()

	for {
		first, err := br.Peek(1)
		if errors.Is(err, io.EOF) {
			return nil, usedCats, nil
		}
		if err != nil {
			return nil, nil, classifyErr(err, "Stalker 频道接口返回无效 JSON")
		}
		if first[0] == '{' {
			break
		}
		if strings.ContainsRune(" \t\r\n", rune(first[0])) {
			_, _ = br.Discard(1)
			continue
		}
		snippet, err := io.ReadAll(io.LimitReader(br, 256))
		if err == nil {
			// A quoted auth error ({"..."} payload or a bare JSON string body such as
			// `"Authorization failed."`) must read as text, not as raw JSON punctuation.
			if errText, ok := stalkerErrorText(snippet); ok && isStalkerAuthErrorText(errText) {
				return nil, nil, &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker"}
			}
		}
		return nil, nil, classifyErr(err, "Stalker 频道接口返回无效 JSON")
	}

	decodePageField := func(key string) error {
		value, err := dec.Token()
		if err != nil {
			return err
		}
		var count int64
		switch v := value.(type) {
		case stdjson.Number:
			count, err = v.Int64()
		case string:
			count, err = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		}
		if err == nil && count > 0 {
			if key == "total_items" {
				stats.totalItems = count
			} else {
				stats.maxPageItems = count
			}
		}
		return skipJSONAfterToken(dec, value)
	}

	var rawElem stdjson.RawMessage
	decodeArray := func() error {
		for dec.More() {
			entryCount++
			if entryCount > maxEntries {
				return &model.SourceError{
					Kind:   model.ErrKindInvalidContent,
					Stage:  "stalker",
					Detail: fmt.Sprintf("Stalker 频道数量超过上限（最大 %d）", maxEntries),
				}
			}
			if err := dec.Decode(&rawElem); err != nil {
				return classifyErr(err, "Stalker 频道列表 JSON 不完整或格式无效")
			}
			parsedBytes += int64(len(rawElem))
			if parsedBytes > maxBytes || lr.exceeded {
				return &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 频道列表体积超过上限", Err: errPlaylistTooLarge}
			}

			item := ojson.ParseBytes(rawElem)
			cmd := xtreamText(item.Get("cmd"))
			if cmd == "" {
				if cid := xtreamText(item.Get("id")); cid != "" {
					stats.filteredIDs = append(stats.filteredIDs, cid)
				} else {
					stats.unidentified = append(stats.unidentified, sha256.Sum256(rawElem))
				}
				if cap(rawElem) > 64<<10 {
					rawElem = nil
				}
				continue
			}
			if cap(rawElem) > 64<<10 {
				rawElem = nil
			}
			name := xtreamText(item.Get("name"))
			if name == "" {
				name = model.DefaultUntitledChannel
			}
			gid := xtreamText(item.Get("tv_genre_id"))
			group := genreMap[gid]
			if group == "" {
				group = model.DefaultUncategorizedGroup
			}
			usedCats[group] = struct{}{}

			// Exports can fall back to the catalog URL when create_link fails.
			listedURL := guardStalkerAbsoluteLink(stripStalkerCmdPrefix(cmd), portalURL)
			ch := model.Channel{
				model.KeyName:          name,
				model.KeyURL:           listedURL,
				model.KeyStalkerCmd:    cmd,
				model.KeyStalkerPortal: portalURL,
				model.KeyStalkerMAC:    mac,
				model.KeyGroupTitle:    group,
			}
			if xmltvID := xtreamText(item.Get("xmltv_id")); xmltvID != "" {
				ch[model.KeyTvgID] = xmltvID
			}
			if logo := resolvePortalLogoURL(portalURL, xtreamText(item.Get("logo"))); logo != "" {
				ch[model.KeyTvgLogo] = logo
			}
			if cid := xtreamText(item.Get("id")); cid != "" {
				ch[model.KeyStreamID] = cid
			}
			ch.EnsureKey()
			parsedBytes += approxChannelBytes(ch)
			if parsedBytes > maxBytes {
				return &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 频道列表体积超过上限", Err: errPlaylistTooLarge}
			}
			channels = append(channels, ch)
		}
		endTok, err := dec.Token()
		if err != nil {
			return classifyErr(err, "Stalker 频道列表 JSON 被截断")
		}
		if delim, ok := endTok.(stdjson.Delim); !ok || delim != ']' {
			return &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 频道列表 JSON 缺少闭合符"}
		}
		return nil
	}

	tok, err := dec.Token()
	if err != nil {
		return nil, nil, classifyErr(err, "Stalker 频道接口返回无效 JSON")
	}
	if delim, ok := tok.(stdjson.Delim); !ok || delim != '{' {
		return nil, nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 频道接口返回格式无效"}
	}

	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, nil, classifyErr(err, "Stalker 频道列表 JSON 不完整或格式无效")
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 频道接口返回无效字段名"}
		}
		switch key {
		case "total_items", "max_page_items":
			if err := decodePageField(key); err != nil {
				return nil, nil, classifyErr(err, "Stalker 频道列表 JSON 不完整或格式无效")
			}
		case "error", "message":
			valTok, err := dec.Token()
			if err != nil {
				return nil, nil, classifyErr(err, "Stalker 频道列表 JSON 不完整或格式无效")
			}
			if s, ok := valTok.(string); ok {
				if isStalkerAuthErrorText(s) {
					return nil, nil, &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker"}
				}
			} else if err := skipJSONAfterToken(dec, valTok); err != nil {
				return nil, nil, classifyErr(err, "Stalker 频道列表 JSON 不完整或格式无效")
			}
		case "js":
			jsTok, err := dec.Token()
			if err != nil {
				return nil, nil, classifyErr(err, "Stalker 频道列表 JSON 不完整或格式无效")
			}
			switch v := jsTok.(type) {
			case string:
				if isStalkerAuthErrorText(v) {
					return nil, nil, &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker"}
				}
			case stdjson.Delim:
				switch v {
				case '[':
					if err := decodeArray(); err != nil {
						return nil, nil, err
					}
				case '{':
					for dec.More() {
						subKeyTok, err := dec.Token()
						if err != nil {
							return nil, nil, classifyErr(err, "Stalker 频道列表 JSON 不完整或格式无效")
						}
						subKey, ok := subKeyTok.(string)
						if !ok {
							return nil, nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 频道接口返回无效字段名"}
						}
						switch subKey {
						case "total_items", "max_page_items":
							if err := decodePageField(subKey); err != nil {
								return nil, nil, classifyErr(err, "Stalker 频道列表 JSON 不完整或格式无效")
							}
						case "error", "message":
							subValTok, err := dec.Token()
							if err != nil {
								return nil, nil, classifyErr(err, "Stalker 频道列表 JSON 不完整或格式无效")
							}
							if s, ok := subValTok.(string); ok {
								if isStalkerAuthErrorText(s) {
									return nil, nil, &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker"}
								}
							} else if err := skipJSONAfterToken(dec, subValTok); err != nil {
								return nil, nil, classifyErr(err, "Stalker 频道列表 JSON 不完整或格式无效")
							}
						case "data":
							dataTok, err := dec.Token()
							if err != nil {
								return nil, nil, classifyErr(err, "Stalker 频道列表 JSON 不完整或格式无效")
							}
							if d, ok := dataTok.(stdjson.Delim); ok && d == '[' {
								if err := decodeArray(); err != nil {
									return nil, nil, err
								}
							} else if err := skipJSONAfterToken(dec, dataTok); err != nil {
								return nil, nil, classifyErr(err, "Stalker 频道列表 JSON 不完整或格式无效")
							}
						default:
							if err := skipJSONValue(dec); err != nil {
								return nil, nil, classifyErr(err, "Stalker 频道列表 JSON 不完整或格式无效")
							}
						}
					}
					endJS, err := dec.Token()
					if err != nil {
						return nil, nil, classifyErr(err, "Stalker 频道列表 JSON 被截断")
					}
					if d, ok := endJS.(stdjson.Delim); !ok || d != '}' {
						return nil, nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 频道列表 JSON 缺少闭合符"}
					}
				}
			}
		default:
			if err := skipJSONValue(dec); err != nil {
				return nil, nil, classifyErr(err, "Stalker 频道列表 JSON 不完整或格式无效")
			}
		}
	}

	endObj, err := dec.Token()
	if err != nil {
		return nil, nil, classifyErr(err, "Stalker 频道列表 JSON 被截断")
	}
	if d, ok := endObj.(stdjson.Delim); !ok || d != '}' {
		return nil, nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 频道列表 JSON 缺少闭合符"}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, nil, classifyErr(err, "Stalker 频道列表包含多余或截断数据")
	}
	if lr.exceeded {
		return nil, nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 频道列表体积超过上限", Err: errPlaylistTooLarge}
	}
	if lr.err != nil {
		return nil, nil, &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "读取 Stalker 频道列表失败", Err: scrubURLError(lr.err)}
	}
	return channels, usedCats, nil
}

func (s *StalkerClient) ensureSession(ctx context.Context) (string, error) {
	if s.resolvedEndpoint != "" && s.token != "" {
		return s.resolvedEndpoint, nil
	}
	s.token = ""
	if ctx == nil {
		ctx = context.Background()
	}
	// Each candidate request carries its own sourceRequestTimeout (doSourceRequest
	// installs one for a client without a Timeout). An enclosing deadline for the
	// whole candidate list would let a stalled first endpoint starve the fallback
	// endpoints, which is exactly what a portal mounted on /portal.php cannot
	// afford. Callers that need a total bound pass their own context deadline.
	candidates, err := stalkerEndpointCandidates(s.PortalURL)
	if err != nil {
		return "", &model.SourceError{Kind: model.ErrKindValidation, Stage: "stalker", Detail: "Stalker 服务地址格式不正确", Err: err}
	}

	metricsBytes, _ := json.Marshal(map[string]string{
		"mac":   normalizeMAC(s.MAC),
		"model": "MAG250",
		"type":  "STB",
	})
	metricsEncoded := url.QueryEscape(string(metricsBytes))

	var lastErr, timeoutErr error
	var authErr *model.SourceError
	for _, ep := range candidates {
		// Step 1: handshake to obtain a token (the legacy handshake -> get_profile order).
		hsURL := ep + "?action=handshake&type=stb&token=&JsHttpRequest=1-xml"
		raw, err := s.doRequest(ctx, hsURL)
		if err != nil {
			if ctx != nil && ctx.Err() != nil {
				return "", ctx.Err()
			}
			if isDownloadTimeout(err) {
				timeoutErr = err
			}
			var sourceErr *model.SourceError
			isAuth := errors.As(err, &sourceErr) && sourceErr.Kind == model.ErrKindAuth
			if authErr == nil && isAuth {
				authErr = sourceErr
			}
			lastErr = err
			if !isAuth || sourceErr.StatusCode != http.StatusUnauthorized {
				continue
			}
		}
		handshakeTok := stalkerResponseToken(raw)
		tok := handshakeTok

		// Step 2: get_profile with the MAG250 metrics fingerprint. APTV Ch. 4.7
		// sends video_out=hdmi alongside the hd/num_banks/auth_second_step
		// STB fingerprint already carried by the query below.
		profileURL := fmt.Sprintf("%s?metrics=%s&hd=1&video_out=hdmi&not_valid_token=0&JsHttpRequest=1-xml&action=get_profile&num_banks=2&auth_second_step=1&type=stb",
			ep, metricsEncoded)
		if tok != "" {
			s.token = tok
			profileURL += "&token=" + url.QueryEscape(tok)
		}
		profileTok := ""
		pRaw, pErr := s.doRequest(ctx, profileURL)
		profileAuth := false
		var profileErr *model.SourceError
		if pErr != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			profileAuth = errors.As(pErr, &profileErr) && profileErr.Kind == model.ErrKindAuth
		} else if stalkerBodyReportsAuthError(pRaw) {
			// A profile rejection can arrive as HTTP 200 with an auth message in
			// the body ({"js":{"error":"Authorization failed."}} or a bare
			// "Invalid token"); a handshake token alone must not accept it.
			profileErr = &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker"}
			profileAuth = true
		} else {
			profileTok = stalkerResponseToken(pRaw)
			if profileTok != "" {
				tok = profileTok
			}
		}
		if profileAuth {
			// Many Ministra portals issue a token on handshake regardless of
			// the MAC and reject a blocked MAC only on get_profile. A
			// rejected profile means this candidate must not produce a
			// session; the next candidate (or the caller) surfaces the
			// auth error instead of a bogus zero-channel catalogue. A
			// 404/500 from portals that omit get_profile is still ignored.
			if authErr == nil {
				authErr = profileErr
			}
			lastErr = profileErr
			s.token = ""
			continue
		}

		switch {
		case tok == "":
			// Neither call produced a token: try the token-less handshake variant once.
			if raw2, err2 := s.doRequest(ctx, ep+"?token=&JsHttpRequest=1-xml&action=handshake&type=stb"); err2 == nil {
				tok = stalkerResponseToken(raw2)
			}
		case handshakeTok == "" && profileTok != "":
			// Profile-first portals authenticate the other way around: get_profile
			// returns the token and the handshake must carry it. openRequest only sends
			// Authorization: Bearer for s.token, so seed it with the profile token
			// before the follow-up request. A successful handshake may omit the token.
			s.token = profileTok
			raw2, err2 := s.requestSessionData(ctx, ep, "?action=handshake&type=stb&JsHttpRequest=1-xml")
			if err2 != nil {
				tok = ""
			} else if hTok := stalkerResponseToken(raw2); hTok != "" {
				tok = hTok
			}
		}
		if tok != "" {
			s.resolvedEndpoint = ep
			s.token = tok
			return ep, nil
		}
		// This candidate failed: drop the token so the next candidate starts clean and
		// never presents a stale Bearer header.
		s.token = ""
		errAuth := &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker", Detail: "连接 Stalker 服务失败，请核对 MAC 地址"}
		if authErr == nil {
			authErr = errAuth
		}
		lastErr = errAuth
	}

	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	if authErr != nil {
		return "", authErr
	}
	if timeoutErr != nil {
		return "", timeoutErr
	}
	if lastErr != nil {
		var sourceErr *model.SourceError
		if errors.As(lastErr, &sourceErr) {
			return "", sourceErr
		}
		return "", &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "连接 Stalker 服务失败", Err: lastErr}
	}
	return "", &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker", Detail: "连接 Stalker 服务失败，请核对 MAC 地址"}
}

type stalkerCatalogContextKey struct{}

func (s *StalkerClient) controlContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Each endpoint candidate's request receives its own sourceRequestTimeout
	// from doSourceRequest. An overall deadline here would be shared by every
	// candidate, so a stalled first endpoint could starve the fallback (for
	// example a portal mounted on /portal.php after /server/load.php). A
	// caller-supplied deadline still applies because it travels on ctx.
	return ctx, func() {}
}

func (s *StalkerClient) openRequest(ctx context.Context, targetURL string) (*http.Response, error) {
	client := s.Client
	catalog := ctx != nil && ctx.Value(stalkerCatalogContextKey{}) == true
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, scrubURLError(err)
	}
	ApplyHeaders(req, s.Headers, stalkerMAG250UA)
	// Portal catalogs must arrive complete: drop any caller Range and let the
	// transport decode gzip so Content-Range is checked against the wire bytes.
	requestCompleteResponse(req)
	req.Header.Set("Cookie", mergeStalkerCookies(req.Header.Get("Cookie"), normalizeMAC(s.MAC)))
	if strings.TrimSpace(req.Header.Get("X-User-Agent")) == "" {
		req.Header.Set("X-User-Agent", "Model: MAG250; Link: WiFi")
	}
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}

	resp, err := doSourceRequest(client, req, catalog)
	if err != nil {
		// Portal URLs carry ?token=; scrub it before the error reaches SourceError text.
		return nil, scrubURLError(err)
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		_ = resp.Body.Close()
		return nil, &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker", StatusCode: resp.StatusCode}
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, &model.SourceError{Kind: model.ErrKindHTTPStatus, Stage: "stalker", StatusCode: resp.StatusCode}
	}
	if err := CheckCompleteResponseBody(resp); err != nil {
		_ = resp.Body.Close()
		// Invalid content, not auth: withSession must not discard the session and
		// retry, and RefreshConfig keeps the previously saved channels.
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: err.Error(), Err: err}
	}
	if err := netx.DecodeGzipResponse(resp); err != nil {
		_ = resp.Body.Close()
		return nil, scrubURLError(err)
	}
	return resp, nil
}

func (s *StalkerClient) doRequest(ctx context.Context, targetURL string) ([]byte, error) {
	resp, err := s.openRequest(ctx, targetURL)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := readLimitedStrict(resp.Body, maxPlaylistBytes)
	if err != nil {
		return stripUTF8BOM(raw), scrubURLError(err)
	}
	return stripUTF8BOM(raw), nil
}

func stalkerEndpointCandidates(rawPortal string) ([]string, error) {
	origin, rootPath, err := normalizeHTTPServerURL(rawPortal)
	if err != nil {
		return nil, err
	}
	lower := strings.ToLower(rootPath)
	if strings.HasSuffix(lower, "/load.php") || strings.HasSuffix(lower, "/portal.php") {
		return []string{origin + rootPath}, nil
	}
	// Remove the web entry pages to probe the portal API at the same installation root.
	for _, suffix := range []string{"/index.html", "/index.php", "/c"} {
		if strings.HasSuffix(lower, suffix) {
			rootPath = rootPath[:len(rootPath)-len(suffix)]
			lower = lower[:len(lower)-len(suffix)]
		}
	}
	root := origin + rootPath
	return []string{
		root + "/server/load.php",
		root + "/portal.php",
		root + "/stalker_portal/server/load.php",
	}, nil
}

func stripStalkerCmdPrefix(cmd string) string {
	const whitespace = " \t\n\r\v\f"
	s := strings.Trim(cmd, whitespace)
	i := strings.IndexAny(s, whitespace)
	if i < 0 {
		return s
	}
	switch strings.ToLower(s[:i]) {
	case "ffmpeg", "ffrt", "ffrt2", "ffrt3", "ffrt4", "auto", "solution", "gstb":
		for s = strings.TrimLeft(s[i:], whitespace); s != ""; s = strings.TrimLeft(s[i:], whitespace) {
			i = strings.IndexAny(s, whitespace)
			if i < 0 {
				return s
			}
			if token := s[:i]; strings.HasPrefix(token, "/") || m3u.IsSupportedStreamURL(token) {
				return token
			}
		}
		return ""
	default:
		return s[:i]
	}
}

func normalizeMAC(mac string) string {
	s := strings.ToUpper(strings.TrimSpace(mac))
	if len(s) == 12 {
		if _, err := strconv.ParseUint(s, 16, 48); err == nil {
			return s[:2] + ":" + s[2:4] + ":" + s[4:6] + ":" + s[6:8] + ":" + s[8:10] + ":" + s[10:]
		}
	}
	return strings.ReplaceAll(s, "-", ":")
}

// mergeStalkerCookies combines Stalker's required protocol cookies with any user-configured Cookie
// header so custom portal cookies (e.g. session/clearance tokens) are preserved alongside MAC auth.
func mergeStalkerCookies(existing, mac string) string {
	parts := []string{"mac=" + url.QueryEscape(mac)}
	hasLang := false
	hasTZ := false
	var extra []string
	for _, seg := range strings.Split(existing, ";") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		name, _, ok := strings.Cut(seg, "=")
		lowerName := strings.ToLower(strings.TrimSpace(name))
		if ok && lowerName == "mac" {
			// Protocol MAC cookie always uses the target STB MAC.
			continue
		}
		if ok && lowerName == "stb_lang" {
			hasLang = true
		}
		if ok && lowerName == "timezone" {
			hasTZ = true
		}
		extra = append(extra, seg)
	}
	if !hasLang {
		parts = append(parts, "stb_lang=en")
	}
	if !hasTZ {
		parts = append(parts, "timezone=UTC")
	}
	parts = append(parts, extra...)
	return strings.Join(parts, "; ")
}
