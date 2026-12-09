package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	stdjson "encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"maps"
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

// Config metadata keys carrying a Stalker session across refreshes.
const (
	stalkerMetaEndpointKey = "endpoint"
	stalkerMetaTokenKey    = "token"
)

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
	// seededVerified reports that a request on the seeded session returned usable
	// data, so an empty catalogue response is the portal's real state rather than
	// an expired persisted token.
	seededVerified bool
	// sessionGen is bumped on every successful session negotiation. Catalogue
	// loads snapshot it before their item pages so a renegotiation can be
	// detected even when the new endpoint issues the same token string.
	sessionGen    uint64
	maxMediaPages int
	guardedCache  guardedClientCache
}

// CloseIdleConnections releases any idle connections held by the client's
// cached dial-guarded HTTP transport and underlying HTTP client.
func (s *StalkerClient) CloseIdleConnections() {
	if s == nil {
		return
	}
	s.guardedCache.closeIdle()
	if s.Client != nil {
		s.Client.CloseIdleConnections()
	}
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
	defer s.guardedCache.closeIdle()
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
	genreMap, genreOrder, err := s.loadLiveGenres(ctx)
	if err != nil {
		return nil, downloadError("stalker", "", err)
	}

	catalogGen := s.sessionGen
	channels, genreIDs, usedCats, err := s.fetchLiveChannels(ctx, portalURL, mac, genreMap)
	if err == nil && s.sessionGen != catalogGen {
		// The channel pages renegotiated a stale seeded session, so the genre map
		// (and every channel group decoded with it) describes the old endpoint.
		// Reload the genres and regroup the already-recovered channels in memory
		// so they group under the fresh endpoint's categories, which the same
		// token string may have renamed. Re-reading the channel pages over the
		// network would risk discarding a catalogue that get_ordered_list just
		// recovered (the new endpoint's get_all_channels may be failing).
		genreMap, genreOrder, err = s.loadLiveGenres(ctx)
		if err == nil {
			usedCats = make(map[string]struct{}, len(channels))
			for i := range channels {
				gid := ""
				if i < len(genreIDs) {
					gid = genreIDs[i]
				}
				group := genreMap[gid]
				if group == "" {
					group = model.DefaultUncategorizedGroup
				}
				channels[i][model.KeyGroupTitle] = group
				usedCats[group] = struct{}{}
			}
		}
	}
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
	// A live catalogue served from the seeded token proves the persisted
	// session is still valid, so a later empty VOD/Series catalogue must not
	// trigger another handshake.
	if s.seededSession {
		s.seededVerified = true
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
	// genreIDs is aligned with the decoder's channel result so callers can
	// regroup a channel after reloading the genre map on a new session.
	genreIDs     []string
	entries      int
	bytes        int64
	totalItems   int64
	maxPageItems int64
	// explicitList records that the envelope carried Stalker's explicit
	// catalogue markers (total_items/max_page_items or a js.data list). A bare
	// {"js":[]} from a stale persisted token lacks them, so an empty page with
	// no markers is ambiguous while an explicit empty page is the portal's real
	// state.
	explicitList bool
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

// loadLiveGenres fetches the ITV genre map used to group live channels.
// Genres are optional metadata, so a portal that omits or rejects get_genres
// leaves every channel uncategorized; only a canceled or expired context aborts
// the live fetch, so a post-recovery reload can never complete half-way and be
// mistaken for a valid empty genre map.
func (s *StalkerClient) loadLiveGenres(ctx context.Context) (map[string]string, []string, error) {
	genreMap := make(map[string]string)
	genreOrder := make([]string, 0, 32)
	genreSeen := make(map[string]struct{})
	genreRaw, err := s.fetchSessionData(ctx, "?action=get_genres&type=itv&JsHttpRequest=1-xml")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, nil, ctxErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, err
		}
		return genreMap, genreOrder, nil
	}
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
	return genreMap, genreOrder, nil
}

// fetchLiveChannels loads the live catalogue. An unproven seeded session that
// answers get_all_channels with a bare {"js":[]} or a non-auth failure is first
// retried through get_ordered_list on the same session: an expired persisted
// token is likely, but a working fallback must never be sacrificed to a
// handshake that may not succeed. Only when both actions fail to produce a
// catalogue is the session renegotiated once, and a failed renegotiation
// restores the seeded session. genreIDs is aligned with channels so a caller
// can regroup them in memory after reloading genres under a new session.
func (s *StalkerClient) fetchLiveChannels(ctx context.Context, portalURL, mac string, genres map[string]string) ([]model.Channel, []string, map[string]struct{}, error) {
	channels, genreIDs, groups, stale, err := s.fetchLiveChannelsOnce(ctx, portalURL, mac, genres)
	if err != nil || !stale {
		return channels, genreIDs, groups, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, nil, nil, ctxErr
	}
	if err := s.renegotiate(ctx); err != nil {
		return nil, nil, nil, err
	}
	channels, genreIDs, groups, _, err = s.fetchLiveChannelsOnce(ctx, portalURL, mac, genres)
	return channels, genreIDs, groups, err
}

// fetchLiveChannelsOnce reads both live catalogue actions on the current
// session without renegotiating a seeded one. genreIDs is aligned with
// channels. stale reports that an unproven seeded session answered both
// get_all_channels and get_ordered_list with an ambiguous empty or failed
// page, so the caller may renegotiate once.
func (s *StalkerClient) fetchLiveChannelsOnce(ctx context.Context, portalURL, mac string, genres map[string]string) ([]model.Channel, []string, map[string]struct{}, bool, error) {
	return s.fetchLiveChannelsAttempt(ctx, portalURL, mac, genres, false)
}

// fetchLiveChannelsAttempt is fetchLiveChannelsOnce with one-shot restart
// tracking. A page request past page 1 that renegotiated the session means the
// channels collected so far (including get_all_channels) came from the old
// endpoint, so they are discarded and the whole catalogue is reloaded from the
// recovered session. restarted makes that recovery happen at most once.
func (s *StalkerClient) fetchLiveChannelsAttempt(ctx context.Context, portalURL, mac string, genres map[string]string, restarted bool) ([]model.Channel, []string, map[string]struct{}, bool, error) {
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
	// allAmbiguous records that get_all_channels produced neither a channel nor
	// an explicit empty catalogue (a bare page, a missing action, or a non-auth
	// failure): get_ordered_list is probed on the same session before any
	// renegotiation. A page that explicitly carries total_items/data is the
	// portal's real state.
	allAmbiguous := err == nil && len(channels) == 0 && !all.explicitList
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, nil, false, err
		}
		var sourceErr *model.SourceError
		isAuth := errors.As(err, &sourceErr) && sourceErr.Kind == model.ErrKindAuth
		if isAuth {
			// withSession already renegotiated and retried once; a surviving auth
			// error means the session cannot be recovered by another fallback.
			return nil, nil, nil, false, err
		}
		// A non-auth failure (HTTP 5xx, invalid page, timeout) leaves the
		// catalogue unproven on this session whether it was seeded or freshly
		// negotiated: get_ordered_list may still serve it.
		allAmbiguous = true
	}
	if err == nil && len(channels) > 0 && all.totalItems == 0 {
		genreIDs := make([]string, len(channels))
		for i := range channels {
			if i < len(all.genreIDs) {
				genreIDs[i] = all.genreIDs[i]
			}
		}
		return channels, genreIDs, groups, false, nil
	}
	if groups == nil {
		// A failed/missing get_all_channels still falls through to the
		// get_ordered_list probe, which records the groups it observes.
		groups = make(map[string]struct{})
	}
	id := func(ch model.Channel) string {
		if streamID := ch[model.KeyStreamID]; streamID != "" {
			return "id:" + streamID
		}
		return "cmd:" + ch[model.KeyStalkerCmd]
	}
	// genreIDByKey keeps each recovered channel's tv_genre_id so the caller can
	// regroup it after reloading genres on a new session without re-fetching.
	genreIDByKey := make(map[string]string, len(channels))
	for i, ch := range channels {
		if i < len(all.genreIDs) {
			genreIDByKey[id(ch)] = all.genreIDs[i]
		}
	}
	genreIDsOf := func() []string {
		ids := make([]string, len(channels))
		for i, ch := range channels {
			ids[i] = genreIDByKey[id(ch)]
		}
		return ids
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
		return channels, genreIDsOf(), groups, false, nil
	}
	const maxRepeatedStalkerPages = 2
	var pageSize int64
	var repeatedPages int
	for page := 1; ; page++ {
		if entriesLeft <= 0 || bytesLeft <= 0 {
			return nil, nil, nil, false, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 分页频道列表超过上限", Err: errPlaylistTooLarge}
		}
		beforeGen := s.sessionGen
		items, _, stats, err := fetchPage("get_ordered_list&p=" + strconv.Itoa(page))
		if page > 1 && s.sessionGen != beforeGen {
			// The page request renegotiated the session mid-pagination, so the
			// catalogue gathered so far (including get_all_channels) came from
			// the old endpoint while this page came from the new one, or failed
			// on it because the recovered catalogue is shorter and has no such
			// page. Discard the partial catalogue and reload it from the
			// recovered session once instead of stitching two endpoints.
			if ctx.Err() != nil {
				return nil, nil, nil, false, ctx.Err()
			}
			if restarted {
				return nil, nil, nil, false, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 频道列表在会话重建后仍不完整"}
			}
			return s.fetchLiveChannelsAttempt(ctx, portalURL, mac, genres, true)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, nil, false, err
			}
			if page == 1 && allAmbiguous && s.seededSession && !s.seededVerified {
				// The fallback also failed: report the seeded session as
				// unproven so the caller renegotiates once.
				return nil, nil, nil, true, nil
			}
			return nil, nil, nil, false, err
		}
		before := orderedCount
		recordFiltered(stats, true)
		for idx, ch := range items {
			key := id(ch)
			recordID(key, true)
			if _, exists := seen[key]; !exists {
				seen[key] = struct{}{}
				channels = append(channels, ch)
				groups[ch.Group()] = struct{}{}
				if idx < len(stats.genreIDs) {
					genreIDByKey[key] = stats.genreIDs[idx]
				}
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
			return channels, genreIDsOf(), groups, false, nil
		}
		if stats.entries == 0 || repeatedPages > maxRepeatedStalkerPages ||
			(total == 0 && pageSize > 0 && int64(stats.entries) < pageSize) {
			if total > 0 {
				return nil, nil, nil, false, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker",
					Detail: fmt.Sprintf("Stalker 分页频道列表不完整（收到 %d，预期 %d）", catalogSize(), total)}
			}
			if page == 1 && allAmbiguous && s.seededSession && !s.seededVerified && !stats.explicitList {
				// Both catalogue actions answered with an ambiguous empty
				// page, so the seeded token is likely expired. A page that
				// explicitly carries total_items/data confirmed an empty
				// catalogue, so it must not trigger a handshake.
				return nil, nil, nil, true, nil
			}
			return channels, genreIDsOf(), groups, false, nil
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
		s.resolvedEndpoint, s.token, s.seededSession, s.seededVerified = "", "", false, false
		return
	}
	s.resolvedEndpoint, s.token, s.seededSession, s.seededVerified = endpoint, token, true, false
}

// SessionMeta returns the currently active portal endpoint and session token.
// It waits for any in-flight operation so the pair is always consistent.
func (s *StalkerClient) SessionMeta() (endpoint, token string) {
	gate := s.opGate()
	gate <- struct{}{}
	defer func() { <-gate }()

	return s.resolvedEndpoint, s.token
}

// SyncConfigMeta writes the active endpoint and token into cfg.MetaData so a
// later fetch can seed the negotiated session. The map is replaced copy-on-write
// instead of mutated in place, so config structs that share a MetaData map can
// be synced concurrently without a data race. Nothing is written when the
// stored session already matches. It reports whether a session was available to
// store.
func (s *StalkerClient) SyncConfigMeta(cfg *model.Config) bool {
	if cfg == nil {
		return false
	}
	endpoint, token := s.SessionMeta()
	if endpoint == "" || token == "" {
		return false
	}
	if cfg.MetaData[stalkerMetaEndpointKey] == endpoint && cfg.MetaData[stalkerMetaTokenKey] == token {
		return true
	}
	next := maps.Clone(cfg.MetaData)
	if next == nil {
		next = make(map[string]string, 2)
	}
	next[stalkerMetaEndpointKey] = endpoint
	next[stalkerMetaTokenKey] = token
	cfg.MetaData = next
	return true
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

// CreateLink resolves a Stalker live ITV channel's internal cmd string into a playable stream URL.
func (s *StalkerClient) CreateLink(ctx context.Context, cmd string) (string, error) {
	return s.CreateLinkForMedia(ctx, cmd, "itv", "")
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

// withSession runs request against the current session and renegotiates at most
// once. A seeded session retries on any error when retrySeeded is set (a stale
// persisted token can surface as an HTTP 5xx or an ambiguous empty page);
// otherwise only explicit auth failures retry. When the renegotiation itself
// fails, the previous session state is restored: an optional endpoint must not
// destroy a working seeded token just because a handshake attempt failed.
func (s *StalkerClient) withSession(ctx context.Context, retrySeeded bool, request func(endpoint string) error) error {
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
	if ctx.Err() != nil {
		return err
	}
	if err := s.renegotiate(ctx); err != nil {
		return err
	}
	return request(s.resolvedEndpoint)
}

// renegotiate discards the current session and negotiates a fresh one. The
// previous (endpoint, token) pair is restored when negotiation fails, so a
// failed handshake never destroys a working session.
func (s *StalkerClient) renegotiate(ctx context.Context) error {
	prevEndpoint, prevToken := s.resolvedEndpoint, s.token
	prevSeeded, prevVerified := s.seededSession, s.seededVerified
	s.token = ""
	s.seededSession = false
	s.seededVerified = false
	if _, err := s.ensureSession(ctx); err != nil {
		s.resolvedEndpoint, s.token = prevEndpoint, prevToken
		s.seededSession, s.seededVerified = prevSeeded, prevVerified
		return err
	}
	return nil
}

func (s *StalkerClient) fetchSessionData(ctx context.Context, query string) ([]byte, error) {
	var raw []byte
	// Account/genre lookups are optional. Only an explicit auth failure retries
	// them; a 404/5xx from a portal that does not implement them must leave the
	// session and the required catalogue fetch untouched.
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
	return s.requestSessionDataWithToken(ctx, endpoint, query, s.token)
}

func (s *StalkerClient) requestSessionDataWithToken(ctx context.Context, endpoint, query, token string) ([]byte, error) {
	raw, err := s.doRequestWithToken(ctx, endpoint+query+"&token="+url.QueryEscape(token), token)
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

type stalkerPageDecodeOpts struct {
	itemLabel       string // "频道" or "媒体"
	apiLabel        string // "Stalker 频道接口" or "Stalker 接口"
	allowObjectData bool
	maxEntries      int
	maxBytes        int64
}

type stalkerPageEnvelopeMeta struct {
	blank        bool
	explicitList bool
	totalItems   int64
	maxPageItems int64
	entries      int
	bytes        int64
}

// decodeStalkerJSONPage incrementally streams a Stalker JSON envelope
// ({"js":{"data":[...]}}, {"js":{"data":{...}}}, or {"js":[...]}) while
// enforcing entry-count, cumulative parsed-byte, auth-error, and truncation bounds.
func decodeStalkerJSONPage(
	r io.Reader,
	opts stalkerPageDecodeOpts,
	onItem func(rawElem []byte) (int64, error),
) (meta stalkerPageEnvelopeMeta, err error) {
	maxEntries := opts.maxEntries
	if maxEntries <= 0 {
		maxEntries = maxCatalogEntries
	}
	maxBytes := opts.maxBytes
	if maxBytes <= 0 {
		maxBytes = maxCatalogParsedBytes
	}
	listLabel := "Stalker " + opts.itemLabel + "列表"
	lr := &catalogLimitReader{r: r, limit: maxBytes}
	br := newBOMStrippingReader(lr)
	dec := newCatalogJSONDecoder(br)

	classifyErr := func(parseErr error, detail string) error {
		if lr.exceeded {
			return &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: listLabel + "体积超过上限", Err: errPlaylistTooLarge}
		}
		if lr.err != nil {
			// A wrapped *url.Error from the body may still name the portal URL
			// (including ?token=); scrub it before attaching to the error.
			return &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "读取 " + listLabel + "失败", Err: scrubURLError(lr.err)}
		}
		return &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: detail, Err: parseErr}
	}

	var entries int
	var parsedBytes int64
	defer func() {
		meta.entries = entries
		meta.bytes = max(lr.read, parsedBytes)
	}()

	for {
		first, pErr := br.Peek(1)
		if errors.Is(pErr, io.EOF) {
			meta.blank = true
			return meta, nil
		}
		if pErr != nil {
			return meta, classifyErr(pErr, opts.apiLabel+"返回无效 JSON")
		}
		if first[0] == '{' {
			break
		}
		if strings.ContainsRune(" \t\r\n", rune(first[0])) {
			_, _ = br.Discard(1)
			continue
		}
		snippet, sErr := io.ReadAll(io.LimitReader(br, 256))
		if sErr == nil {
			// A quoted auth error ({"..."} payload or a bare JSON string body such as
			// `"Authorization failed."`) must read as text, not as raw JSON punctuation.
			if errText, ok := stalkerErrorText(snippet); ok && isStalkerAuthErrorText(errText) {
				return meta, &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker"}
			}
		}
		return meta, classifyErr(sErr, opts.apiLabel+"返回无效 JSON")
	}

	decodePageField := func(key string) error {
		meta.explicitList = true
		count, fErr := readCatalogIntField(dec)
		if fErr != nil {
			return fErr
		}
		if count > 0 {
			if key == "total_items" {
				meta.totalItems = count
			} else {
				meta.maxPageItems = count
			}
		}
		return nil
	}

	checkErrorString := func() error {
		if dec.PeekKind() == '"' {
			valTok, tErr := dec.ReadToken()
			if tErr != nil {
				return classifyErr(tErr, listLabel+" JSON 不完整或格式无效")
			}
			if isStalkerAuthErrorText(valTok.String()) {
				return &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker"}
			}
			return nil
		}
		if sErr := dec.SkipValue(); sErr != nil {
			return classifyErr(sErr, listLabel+" JSON 不完整或格式无效")
		}
		return nil
	}

	decodeItems := func(open jsontext.Kind) error {
		endKind := jsontext.Kind(']')
		if open == '{' {
			endKind = '}'
		}
		for dec.PeekKind() != endKind {
			entries++
			if entries > maxEntries {
				return &model.SourceError{
					Kind:   model.ErrKindInvalidContent,
					Stage:  "stalker",
					Detail: fmt.Sprintf("Stalker %s数量超过上限（最大 %d）", opts.itemLabel, maxEntries),
				}
			}
			if open == '{' {
				if _, kErr := dec.ReadToken(); kErr != nil {
					return classifyErr(kErr, listLabel+" JSON 不完整或格式无效")
				}
			}
			rawElem, vErr := dec.ReadValue()
			if vErr != nil {
				return classifyErr(vErr, listLabel+" JSON 不完整或格式无效")
			}
			parsedBytes += int64(len(rawElem))
			if parsedBytes > maxBytes || lr.exceeded {
				return &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: listLabel + "体积超过上限", Err: errPlaylistTooLarge}
			}
			extraBytes, cbErr := onItem(rawElem)
			if cbErr != nil {
				return cbErr
			}
			parsedBytes += extraBytes
			if parsedBytes > maxBytes {
				return &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: listLabel + "体积超过上限", Err: errPlaylistTooLarge}
			}
		}
		endTok, eErr := dec.ReadToken()
		if eErr != nil {
			return classifyErr(eErr, listLabel+" JSON 被截断")
		}
		if endTok.Kind() != endKind {
			return &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: listLabel + " JSON 缺少闭合符"}
		}
		return nil
	}

	tok, tErr := dec.ReadToken()
	if tErr != nil {
		return meta, classifyErr(tErr, opts.apiLabel+"返回无效 JSON")
	}
	if tok.Kind() != '{' {
		return meta, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: opts.apiLabel + "返回格式无效"}
	}

	for dec.PeekKind() != '}' {
		keyTok, kErr := dec.ReadToken()
		if kErr != nil {
			return meta, classifyErr(kErr, listLabel+" JSON 不完整或格式无效")
		}
		if keyTok.Kind() != '"' {
			return meta, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: opts.apiLabel + "返回无效字段名"}
		}
		switch key := keyTok.String(); key {
		case "total_items", "max_page_items":
			if fErr := decodePageField(key); fErr != nil {
				return meta, classifyErr(fErr, listLabel+" JSON 不完整或格式无效")
			}
		case "error", "message":
			if eErr := checkErrorString(); eErr != nil {
				return meta, eErr
			}
		case "js":
			switch dec.PeekKind() {
			case '"':
				if eErr := checkErrorString(); eErr != nil {
					return meta, eErr
				}
			case '[':
				if _, oErr := dec.ReadToken(); oErr != nil {
					return meta, classifyErr(oErr, listLabel+" JSON 不完整或格式无效")
				}
				if iErr := decodeItems('['); iErr != nil {
					return meta, iErr
				}
			case '{':
				if _, oErr := dec.ReadToken(); oErr != nil {
					return meta, classifyErr(oErr, listLabel+" JSON 不完整或格式无效")
				}
				for dec.PeekKind() != '}' {
					subKeyTok, skErr := dec.ReadToken()
					if skErr != nil {
						return meta, classifyErr(skErr, listLabel+" JSON 不完整或格式无效")
					}
					if subKeyTok.Kind() != '"' {
						return meta, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: opts.apiLabel + "返回无效字段名"}
					}
					switch subKey := subKeyTok.String(); subKey {
					case "total_items", "max_page_items":
						if fErr := decodePageField(subKey); fErr != nil {
							return meta, classifyErr(fErr, listLabel+" JSON 不完整或格式无效")
						}
					case "error", "message":
						if eErr := checkErrorString(); eErr != nil {
							return meta, eErr
						}
					case "data":
						meta.explicitList = true
						dataKind := dec.PeekKind()
						if dataKind == '[' || (opts.allowObjectData && dataKind == '{') {
							if _, oErr := dec.ReadToken(); oErr != nil {
								return meta, classifyErr(oErr, listLabel+" JSON 不完整或格式无效")
							}
							if iErr := decodeItems(dataKind); iErr != nil {
								return meta, iErr
							}
						} else if sErr := dec.SkipValue(); sErr != nil {
							return meta, classifyErr(sErr, listLabel+" JSON 不完整或格式无效")
						}
					default:
						if sErr := dec.SkipValue(); sErr != nil {
							return meta, classifyErr(sErr, listLabel+" JSON 不完整或格式无效")
						}
					}
				}
				endJS, eErr := dec.ReadToken()
				if eErr != nil {
					return meta, classifyErr(eErr, listLabel+" JSON 被截断")
				}
				if endJS.Kind() != '}' {
					return meta, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: listLabel + " JSON 缺少闭合符"}
				}
			default:
				if sErr := dec.SkipValue(); sErr != nil {
					return meta, classifyErr(sErr, listLabel+" JSON 不完整或格式无效")
				}
			}
		default:
			if sErr := dec.SkipValue(); sErr != nil {
				return meta, classifyErr(sErr, listLabel+" JSON 不完整或格式无效")
			}
		}
	}

	endObj, eErr := dec.ReadToken()
	if eErr != nil {
		return meta, classifyErr(eErr, listLabel+" JSON 被截断")
	}
	if endObj.Kind() != '}' {
		return meta, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: listLabel + " JSON 缺少闭合符"}
	}
	if _, eofErr := dec.ReadToken(); !errors.Is(eofErr, io.EOF) {
		return meta, classifyErr(eofErr, listLabel+"包含多余或截断数据")
	}
	if lr.exceeded {
		return meta, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: listLabel + "体积超过上限", Err: errPlaylistTooLarge}
	}
	if lr.err != nil {
		return meta, &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "读取 " + listLabel + "失败", Err: scrubURLError(lr.err)}
	}
	return meta, nil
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
	*stats = stalkerPageStats{}
	var channels []model.Channel
	usedCats := make(map[string]struct{})
	parsedLogoBase, hasLogoBase := portalLogoBaseURL(portalURL)
	var elemReader bytes.Reader
	elemDec := newCatalogJSONDecoder(&elemReader)

	meta, err := decodeStalkerJSONPage(r, stalkerPageDecodeOpts{
		itemLabel:  "频道",
		apiLabel:   "Stalker 频道接口",
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
	}, func(rawElem []byte) (int64, error) {
		var cmd, cid, name, gid, xmltvID, logoRaw string
		if len(rawElem) > 0 && rawElem[0] == '{' {
			elemReader.Reset(rawElem)
			elemDec.Reset(&elemReader, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
			if _, err := elemDec.ReadToken(); err == nil { // '{'
				for elemDec.PeekKind() != '}' {
					keyTok, err := elemDec.ReadToken()
					if err != nil {
						break
					}
					switch keyTok.String() {
					case "cmd":
						cmd, _ = readCatalogTextField(elemDec)
					case "id":
						cid, _ = readCatalogTextField(elemDec)
					case "name":
						name, _ = readCatalogTextField(elemDec)
					case "tv_genre_id":
						gid, _ = readCatalogTextField(elemDec)
					case "xmltv_id":
						xmltvID, _ = readCatalogTextField(elemDec)
					case "logo":
						logoRaw, _ = readCatalogTextField(elemDec)
					default:
						_ = elemDec.SkipValue()
					}
				}
			}
		}
		if cmd == "" {
			if cid != "" {
				stats.filteredIDs = append(stats.filteredIDs, cid)
			} else {
				stats.unidentified = append(stats.unidentified, sha256.Sum256(rawElem))
			}
			return 0, nil
		}
		if name == "" {
			name = model.DefaultUntitledChannel
		}
		group := genreMap[gid]
		if group == "" {
			group = model.DefaultUncategorizedGroup
		}
		usedCats[group] = struct{}{}

		// Exports can fall back to the catalog URL when create_link fails.
		listedURL := guardStalkerAbsoluteLink(stripStalkerCmdPrefix(cmd), portalURL)
		ch := make(model.Channel, 10)
		ch[model.KeyName] = name
		ch[model.KeyURL] = listedURL
		ch[model.KeyStalkerCmd] = cmd
		ch[model.KeyStalkerPortal] = portalURL
		ch[model.KeyStalkerMAC] = mac
		ch[model.KeyGroupTitle] = group
		if xmltvID != "" {
			ch[model.KeyTvgID] = xmltvID
		}
		if logo := resolvePortalLogoURLWithBase(parsedLogoBase, hasLogoBase, logoRaw); logo != "" {
			ch[model.KeyTvgLogo] = logo
		}
		if cid != "" {
			ch[model.KeyStreamID] = cid
		}
		ch.EnsureKey()
		channels = append(channels, ch)
		stats.genreIDs = append(stats.genreIDs, gid)
		return approxChannelBytes(ch), nil
	})
	stats.explicitList = meta.explicitList
	stats.totalItems = meta.totalItems
	stats.maxPageItems = meta.maxPageItems
	stats.entries = meta.entries
	stats.bytes = meta.bytes
	if err != nil {
		return nil, nil, err
	}
	if meta.blank {
		return nil, usedCats, nil
	}
	return channels, usedCats, nil
}

func (s *StalkerClient) ensureSession(ctx context.Context) (string, error) {
	if s.resolvedEndpoint != "" && s.token != "" {
		return s.resolvedEndpoint, nil
	}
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
		raw, err := s.doRequestWithToken(ctx, hsURL, "")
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
		// STB fingerprint already carried by the query below. Negotiation stays
		// local until the whole sequence succeeds so a canceled get_profile can
		// never publish a provisional token next to the old endpoint.
		profileURL := fmt.Sprintf("%s?metrics=%s&hd=1&video_out=hdmi&not_valid_token=0&JsHttpRequest=1-xml&action=get_profile&num_banks=2&auth_second_step=1&type=stb",
			ep, metricsEncoded)
		if tok != "" {
			profileURL += "&token=" + url.QueryEscape(tok)
		}
		profileTok := ""
		pRaw, pErr := s.doRequestWithToken(ctx, profileURL, tok)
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
			continue
		}

		switch {
		case tok == "":
			// Neither call produced a token: try the token-less handshake variant once.
			if raw2, err2 := s.doRequestWithToken(ctx, ep+"?token=&JsHttpRequest=1-xml&action=handshake&type=stb", ""); err2 == nil {
				tok = stalkerResponseToken(raw2)
			}
		case handshakeTok == "" && profileTok != "":
			// Profile-first portals authenticate the other way around: get_profile
			// returns the token and the handshake must carry it. openRequest only sends
			// Authorization: Bearer for the active token, so present the profile token
			// on the follow-up request. A successful handshake may omit the token.
			raw2, err2 := s.requestSessionDataWithToken(ctx, ep, "?action=handshake&type=stb&JsHttpRequest=1-xml", profileTok)
			if err2 != nil {
				tok = ""
			} else if hTok := stalkerResponseToken(raw2); hTok != "" {
				tok = hTok
			}
		}
		if tok != "" {
			s.resolvedEndpoint = ep
			s.token = tok
			s.seededSession = false
			s.seededVerified = false
			s.sessionGen++
			return ep, nil
		}
		// This candidate failed: it must not contribute a token to the next one.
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
	return s.openRequestWithToken(ctx, targetURL, s.token)
}

// openRequestWithToken issues a portal request presenting token as the Bearer
// header. Session negotiation uses it to try provisional tokens without
// mutating the active session.
func (s *StalkerClient) openRequestWithToken(ctx context.Context, targetURL, token string) (*http.Response, error) {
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
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	client := s.guardedCache.clientFor(s.Client, req.URL.Hostname())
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

func (s *StalkerClient) doRequestWithToken(ctx context.Context, targetURL, token string) ([]byte, error) {
	resp, err := s.openRequestWithToken(ctx, targetURL, token)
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
