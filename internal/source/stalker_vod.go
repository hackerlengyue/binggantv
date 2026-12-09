package source

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	stdjson "encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"

	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
)

const (
	defaultMaxStalkerMediaPages = 50
	maxStalkerSeriesSeasons     = 50
)

// NewStalkerClientForConfig builds a StalkerClient from a saved Stalker config,
// seeding its previously negotiated endpoint and session token when valid.
func NewStalkerClientForConfig(client *http.Client, cfg *model.Config) (*StalkerClient, error) {
	if cfg == nil || cfg.Type != model.ConfigTypeStalker {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Stage: "stalker", Detail: "无效的 Stalker 配置"}
	}
	sc := &StalkerClient{
		PortalURL: cfg.RemoteURL,
		MAC:       cfg.Password,
		Headers:   cfg.Headers,
		Client:    client,
	}
	if cfg.MetaData != nil {
		ep := strings.TrimSpace(cfg.MetaData[stalkerMetaEndpointKey])
		tok := strings.TrimSpace(cfg.MetaData[stalkerMetaTokenKey])
		if ep != "" && tok != "" {
			sc.SeedSession(ep, tok)
		}
	}
	return sc, nil
}

// FetchStalkerVOD fetches VOD categories and movies for a Stalker config.
// A successfully renegotiated session endpoint/token is written back into
// cfg.MetaData; a failed or canceled fetch leaves the stored metadata untouched.
func FetchStalkerVOD(ctx context.Context, client *http.Client, cfg *model.Config) (*MediaCatalogResult, error) {
	sc, err := NewStalkerClientForConfig(client, cfg)
	if err != nil {
		return nil, err
	}
	defer sc.guardedCache.closeIdle()
	res, err := sc.FetchVOD(ctx)
	if err == nil {
		sc.SyncConfigMeta(cfg)
	}
	return res, err
}

// FetchStalkerSeries fetches Series categories and TV show items for a Stalker config.
// A successfully renegotiated session endpoint/token is written back into
// cfg.MetaData; a failed or canceled fetch leaves the stored metadata untouched.
func FetchStalkerSeries(ctx context.Context, client *http.Client, cfg *model.Config) (*SeriesCatalogResult, error) {
	sc, err := NewStalkerClientForConfig(client, cfg)
	if err != nil {
		return nil, err
	}
	defer sc.guardedCache.closeIdle()
	res, err := sc.FetchSeries(ctx)
	if err == nil {
		sc.SyncConfigMeta(cfg)
	}
	return res, err
}

// FetchStalkerSeriesInfo fetches on-demand seasons and playable episodes for one Stalker series.
// A successfully renegotiated session endpoint/token is written back into
// cfg.MetaData; a failed or canceled fetch leaves the stored metadata untouched.
func FetchStalkerSeriesInfo(ctx context.Context, client *http.Client, cfg *model.Config, item SeriesItem) (*SeriesInfoResult, error) {
	sc, err := NewStalkerClientForConfig(client, cfg)
	if err != nil {
		return nil, err
	}
	defer sc.guardedCache.closeIdle()
	res, err := sc.FetchSeriesInfo(ctx, item)
	if err == nil {
		sc.SyncConfigMeta(cfg)
	}
	return res, err
}

func normalizeStalkerMediaType(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "vod":
		return "vod"
	case "series":
		return "series"
	default:
		return "itv"
	}
}

// CreateLinkForMedia resolves a Stalker cmd string into a playable stream URL for
// live ITV ("itv"), VOD movies ("vod"), or Series episodes ("series" with optional seriesEpisode).
func (s *StalkerClient) CreateLinkForMedia(ctx context.Context, cmd, mediaType, seriesEpisode string) (string, error) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return "", &model.SourceError{Kind: model.ErrKindValidation, Stage: "stalker", Detail: "Stalker 频道缺少 cmd 参数"}
	}
	stalkerType := normalizeStalkerMediaType(mediaType)
	seriesEpisode = strings.TrimSpace(seriesEpisode)

	ctx, cancel := s.controlContext(ctx)
	defer cancel()
	if err := s.acquireOp(ctx); err != nil {
		return "", &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "Stalker 请求已取消", Err: err}
	}
	defer s.releaseOp()
	defer s.guardedCache.closeIdle()

	requestLink := func(endpoint, reqType string) (string, error) {
		query := fmt.Sprintf("?action=create_link&type=%s&cmd=%s&JsHttpRequest=1-xml", reqType, url.QueryEscape(cmd))
		if seriesEpisode != "" {
			query += "&series=" + url.QueryEscape(seriesEpisode)
		}
		raw, err := s.requestSessionData(ctx, endpoint, query)
		if err != nil {
			return "", err
		}
		doc := ojson.ParseBytes(raw)
		js := doc.Get("js")
		link := xtreamText(js.Get("cmd"))
		if js.Type == ojson.String {
			link = xtreamText(js)
		}
		link = resolveStalkerLink(link, endpoint)
		if link == "" || !m3u.IsSupportedStreamURL(link) {
			return "", &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 未返回有效的网络播放地址"}
		}
		return link, nil
	}

	var resolved string
	err := s.withSession(ctx, true, func(endpoint string) error {
		link, err := requestLink(endpoint, stalkerType)
		if err == nil {
			resolved = link
			return nil
		}
		// Some Ministra/Stalker portals resolve series episodes under type=vod with &series=<n>.
		// Preserve auth errors so withSession can renegotiate the token cleanly.
		var sourceErr *model.SourceError
		isAuth := errors.As(err, &sourceErr) && sourceErr.Kind == model.ErrKindAuth
		if stalkerType == "series" && !isAuth && ctx.Err() == nil {
			fallbackLink, fbErr := requestLink(endpoint, "vod")
			if fbErr == nil {
				resolved = fallbackLink
				return nil
			}
			// The fallback itself can be the request that reveals an expired token.
			// Return that auth error instead of the original non-auth series failure,
			// so withSession renegotiates the session rather than surfacing a dead link.
			var fbSourceErr *model.SourceError
			if errors.As(fbErr, &fbSourceErr) && fbSourceErr.Kind == model.ErrKindAuth {
				err = fbErr
			}
		}
		return err
	})
	if err != nil {
		var sourceErr *model.SourceError
		if !errors.As(err, &sourceErr) {
			err = &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "获取 Stalker 播放地址失败", Err: scrubURLError(err)}
		}
	}
	// A resolved playback link proves the seeded token is live; a later empty
	// catalogue on this client is then real rather than an expiry signature.
	if err == nil && resolved != "" && s.seededSession {
		s.seededVerified = true
	}
	return resolved, err
}

func (s *StalkerClient) mediaPageLimit() int {
	if s.maxMediaPages > 0 {
		return s.maxMediaPages
	}
	return defaultMaxStalkerMediaPages
}

// fetchStalkerCategories loads the optional category map for one media type.
// Group names are not required for the catalogue itself, so a portal that
// rejects or omits get_categories yields an empty map. A canceled or expired
// context is propagated instead: swallowing it would let a half-finished fetch
// return success and persist a session it never fully used.
func (s *StalkerClient) fetchStalkerCategories(ctx context.Context, mediaType string) (map[string]string, []string, error) {
	query := fmt.Sprintf("?type=%s&action=get_categories&JsHttpRequest=1-xml", mediaType)
	var catMap map[string]string
	var catOrder []string
	// Categories are optional for grouping only: an empty {"js":[]} may be a
	// stale persisted token or a genuinely empty catalogue, so it must not on
	// its own discard the seeded session. The required media page decides
	// staleness and re-fetches the categories after a renegotiation.
	err := s.withSession(ctx, false, func(endpoint string) error {
		raw, err := s.requestSessionData(ctx, endpoint, query)
		if err != nil {
			return err
		}
		cats := ojson.ParseBytes(raw).Get("js")
		if cats.IsObject() && cats.Get("data").Exists() {
			cats = cats.Get("data")
		}
		parsedMap := make(map[string]string)
		parsedOrder := make([]string, 0, 32)
		parsedSeen := make(map[string]struct{})
		cats.ForEach(func(_, c ojson.Result) bool {
			cid := xtreamText(c.Get("id"))
			title := xtreamText(c.Get("title"))
			if cid == "" || cid == "*" || title == "" {
				return true
			}
			parsedMap[cid] = title
			if _, dup := parsedSeen[title]; !dup {
				parsedSeen[title] = struct{}{}
				parsedOrder = append(parsedOrder, title)
			}
			return true
		})
		catMap, catOrder = parsedMap, parsedOrder
		return nil
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, nil, ctxErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, err
		}
		return make(map[string]string), make([]string, 0, 32), nil
	}
	return catMap, catOrder, nil
}

type stalkerRawPage struct {
	items        []stdjson.RawMessage
	usableItems  int
	entries      int
	bytes        int64
	totalItems   int64
	maxPageItems int64
	blank        bool
	// explicitList records that the envelope carried Stalker's explicit
	// catalogue markers (total_items/max_page_items or a js.data list). A bare
	// {"js":[]} from a stale persisted token lacks them, so an empty page with
	// no markers is ambiguous while an explicit empty page is the portal's real
	// state.
	explicitList bool
}

// stalkerRawItemUsable reports whether a raw list entry is a JSON object; a
// null (or scalar) entry from a stale portal page must not count as catalogue
// data that proves the session valid.
func stalkerRawItemUsable(raw stdjson.RawMessage) bool {
	for _, b := range raw {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		case '{':
			return true
		default:
			return false
		}
	}
	return false
}

// decodeStalkerRawPage incrementally decodes a Stalker JSON envelope
// ({"js":{"data":[...]}} or {"js":[...]}) into raw JSON items with strict entry
// and byte caps. The returned page reports the bytes consumed by this page so
// callers can carry one cumulative budget across every page and nested request.
func decodeStalkerRawPage(r io.Reader, maxEntries int, maxBytes int64) (page stalkerRawPage, err error) {
	if maxEntries <= 0 {
		maxEntries = maxCatalogEntries
	}
	if maxBytes <= 0 {
		maxBytes = maxCatalogParsedBytes
	}
	lr := &catalogLimitReader{r: r, limit: maxBytes}
	br := newBOMStrippingReader(lr)
	dec := newCatalogJSONDecoder(br)

	classifyErr := func(parseErr error, detail string) error {
		if lr.exceeded {
			return &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 媒体列表体积超过上限", Err: errPlaylistTooLarge}
		}
		if lr.err != nil {
			return &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "读取 Stalker 媒体列表失败", Err: scrubURLError(lr.err)}
		}
		return &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: detail, Err: parseErr}
	}

	var entries int
	var parsedBytes int64
	defer func() {
		// Keep usage even when decoding returns an empty page on error.
		page.entries = entries
		page.bytes = max(lr.read, parsedBytes)
	}()

	for {
		first, err := br.Peek(1)
		if errors.Is(err, io.EOF) {
			page.blank = true
			return page, nil
		}
		if err != nil {
			return stalkerRawPage{}, classifyErr(err, "Stalker 接口返回无效 JSON")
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
			if errText, ok := stalkerErrorText(snippet); ok && isStalkerAuthErrorText(errText) {
				return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker"}
			}
		}
		return stalkerRawPage{}, classifyErr(err, "Stalker 接口返回无效 JSON")
	}

	decodePageField := func(key string) error {
		page.explicitList = true
		count, err := readCatalogIntField(dec)
		if err != nil {
			return err
		}
		if count > 0 {
			if key == "total_items" {
				page.totalItems = count
			} else {
				page.maxPageItems = count
			}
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
					Detail: fmt.Sprintf("Stalker 媒体数量超过上限（最大 %d）", maxEntries),
				}
			}
			if open == '{' {
				if _, err := dec.ReadToken(); err != nil {
					return classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
				}
			}
			val, err := dec.ReadValue()
			if err != nil {
				return classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
			}
			rawElem := stdjson.RawMessage(bytes.Clone(val))
			parsedBytes += int64(len(rawElem))
			if parsedBytes > maxBytes || lr.exceeded {
				return &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 媒体列表体积超过上限", Err: errPlaylistTooLarge}
			}
			if stalkerRawItemUsable(rawElem) {
				page.usableItems++
			}
			page.items = append(page.items, rawElem)
		}
		endTok, err := dec.ReadToken()
		if err != nil {
			return classifyErr(err, "Stalker 媒体列表 JSON 被截断")
		}
		if endTok.Kind() != endKind {
			return &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 媒体列表 JSON 缺少闭合符"}
		}
		return nil
	}

	tok, err := dec.ReadToken()
	if err != nil {
		return stalkerRawPage{}, classifyErr(err, "Stalker 接口返回无效 JSON")
	}
	if tok.Kind() != '{' {
		return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 接口返回格式无效"}
	}

	for dec.PeekKind() != '}' {
		keyTok, err := dec.ReadToken()
		if err != nil {
			return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
		}
		if keyTok.Kind() != '"' {
			return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 接口返回无效字段名"}
		}
		switch key := keyTok.String(); key {
		case "total_items", "max_page_items":
			if err := decodePageField(key); err != nil {
				return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
			}
		case "error", "message":
			if dec.PeekKind() == '"' {
				valTok, err := dec.ReadToken()
				if err != nil {
					return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
				}
				if isStalkerAuthErrorText(valTok.String()) {
					return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker"}
				}
			} else if err := dec.SkipValue(); err != nil {
				return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
			}
		case "js":
			switch dec.PeekKind() {
			case '"':
				valTok, err := dec.ReadToken()
				if err != nil {
					return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
				}
				if isStalkerAuthErrorText(valTok.String()) {
					return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker"}
				}
			case '[':
				if _, err := dec.ReadToken(); err != nil {
					return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
				}
				if err := decodeItems('['); err != nil {
					return stalkerRawPage{}, err
				}
			case '{':
				if _, err := dec.ReadToken(); err != nil {
					return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
				}
				for dec.PeekKind() != '}' {
					subKeyTok, err := dec.ReadToken()
					if err != nil {
						return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
					}
					if subKeyTok.Kind() != '"' {
						return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 接口返回无效字段名"}
					}
					switch subKey := subKeyTok.String(); subKey {
					case "total_items", "max_page_items":
						if err := decodePageField(subKey); err != nil {
							return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
						}
					case "error", "message":
						if dec.PeekKind() == '"' {
							subValTok, err := dec.ReadToken()
							if err != nil {
								return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
							}
							if isStalkerAuthErrorText(subValTok.String()) {
								return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker"}
							}
						} else if err := dec.SkipValue(); err != nil {
							return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
						}
					case "data":
						page.explicitList = true
						switch dataKind := dec.PeekKind(); dataKind {
						case '[', '{':
							if _, err := dec.ReadToken(); err != nil {
								return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
							}
							if err := decodeItems(dataKind); err != nil {
								return stalkerRawPage{}, err
							}
						default:
							if err := dec.SkipValue(); err != nil {
								return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
							}
						}
					default:
						if err := dec.SkipValue(); err != nil {
							return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
						}
					}
				}
				endJS, err := dec.ReadToken()
				if err != nil {
					return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 被截断")
				}
				if endJS.Kind() != '}' {
					return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 媒体列表 JSON 缺少闭合符"}
				}
			default:
				if err := dec.SkipValue(); err != nil {
					return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
				}
			}
		default:
			if err := dec.SkipValue(); err != nil {
				return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
			}
		}
	}

	endObj, err := dec.ReadToken()
	if err != nil {
		return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 被截断")
	}
	if endObj.Kind() != '}' {
		return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 媒体列表 JSON 缺少闭合符"}
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表包含多余或截断数据")
	}
	if lr.exceeded {
		return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 媒体列表体积超过上限", Err: errPlaylistTooLarge}
	}
	if lr.err != nil {
		return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "读取 Stalker 媒体列表失败", Err: scrubURLError(lr.err)}
	}
	return page, nil
}

// stalkerMediaBudget is one cumulative entry/byte allowance shared by every
// catalog page and nested season/episode request in a single logical fetch.
// Splitting it per request would let a nested season walk reset the cap the
// discovery pages already consumed.
type stalkerMediaBudget struct {
	entriesLeft int
	bytesLeft   int64
}

func newStalkerMediaBudget() *stalkerMediaBudget {
	return &stalkerMediaBudget{entriesLeft: maxCatalogEntries, bytesLeft: maxCatalogParsedBytes}
}

func (b *stalkerMediaBudget) exhausted() bool {
	return b.entriesLeft <= 0 || b.bytesLeft <= 0
}

type stalkerPaginatedMedia struct {
	items      []stdjson.RawMessage
	incomplete bool
	totalCount int
}

// fetchPaginatedMediaRaw pages through a Stalker ordered list. Every page draws
// from budget, which callers may share across related requests (series details
// fetch both the season list and each nested season); a nil budget starts a
// fresh per-call allowance.
func (s *StalkerClient) fetchPaginatedMediaRaw(ctx context.Context, queryPrefix string, maxPages int, budget *stalkerMediaBudget) (stalkerPaginatedMedia, error) {
	catalogCtx := context.WithValue(ctx, stalkerCatalogContextKey{}, true)
	if budget == nil {
		budget = newStalkerMediaBudget()
	}
	if maxPages <= 0 {
		maxPages = s.mediaPageLimit()
	}

	const maxRepeatedPages = 2
	seenDigests := make(map[[sha256.Size]byte]struct{})
	seenIDs := make(map[string]struct{})
	var all []stdjson.RawMessage
	var total, pageSize int64
	var repeatedPages int
	restarted := false
	completed := false

	for pageNum := 1; pageNum <= maxPages; pageNum++ {
		if budget.exhausted() {
			break
		}
		var page stalkerRawPage
		var decodeErr error
		beforeGen := s.sessionGen
		err := s.withSession(ctx, true, func(endpoint string) error {
			// The previous attempt may have exhausted the budget before an auth retry.
			if budget.exhausted() {
				return decodeErr
			}
			resp, err := s.openRequest(catalogCtx, endpoint+queryPrefix+"&p="+strconv.Itoa(pageNum)+"&JsHttpRequest=1-xml&token="+url.QueryEscape(s.token))
			if err != nil {
				return err
			}
			defer func() { _ = resp.Body.Close() }()
			page, decodeErr = decodeStalkerRawPage(resp.Body, budget.entriesLeft, budget.bytesLeft)
			budget.entriesLeft -= page.entries
			budget.bytesLeft -= page.bytes
			if decodeErr == nil {
				if pageNum == 1 && s.seededSession && !s.seededVerified &&
					page.usableItems == 0 && !page.explicitList {
					// An expired persisted token commonly answers page 1 with a bare
					// {"js":[]} instead of an auth error. A page that explicitly
					// carries total_items/data is the portal's real (possibly empty)
					// state and must keep the seeded session; only the ambiguous
					// bare-empty page renegotiates.
					decodeErr = &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker"}
				}
			}
			if decodeErr == nil && page.blank && (pageNum == 1 || (total > 0 && int64(len(all)) < total)) {
				decodeErr = &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 媒体列表接口返回空响应"}
			}
			return decodeErr
		})
		if ctx.Err() != nil {
			// A canceled/deadline-bound context must surface as such instead of
			// restarting pagination on whatever session the retry left behind.
			return stalkerPaginatedMedia{}, ctx.Err()
		}
		if pageNum > 1 && s.sessionGen != beforeGen {
			// The page request renegotiated the session mid-pagination, so the
			// earlier pages came from the old endpoint while this page came from
			// the new one (or failed on it because the recovered catalogue is
			// shorter and has no such page). Stitching them would mix catalogues
			// (for example [101, 202]); discard the partial result and page the
			// recovered session from the start, once.
			if restarted {
				return stalkerPaginatedMedia{}, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 媒体列表在会话重建后仍不完整"}
			}
			restarted = true
			all = nil
			seenDigests = make(map[[sha256.Size]byte]struct{})
			seenIDs = make(map[string]struct{})
			total, pageSize, repeatedPages = 0, 0, 0
			pageNum = 0 // restart at page 1 on the recovered session
			continue
		}
		if err != nil {
			return stalkerPaginatedMedia{}, err
		}

		addedOnPage := 0
		var idReader bytes.Reader
		idDec := newCatalogJSONDecoder(&idReader)
		for _, raw := range page.items {
			id := extractJSONObjectTextField(&idReader, idDec, raw, "id")
			if id != "" {
				if _, dup := seenIDs[id]; dup {
					continue
				}
				seenIDs[id] = struct{}{}
			} else {
				digest := sha256.Sum256(raw)
				if _, dup := seenDigests[digest]; dup {
					continue
				}
				seenDigests[digest] = struct{}{}
			}
			all = append(all, raw)
			addedOnPage++
		}

		total = max(total, page.totalItems)
		if page.maxPageItems > 0 {
			pageSize = page.maxPageItems
		}
		if addedOnPage == 0 {
			repeatedPages++
		} else {
			repeatedPages = 0
		}

		if total > 0 && int64(len(all)) >= total {
			completed = true
			break
		}
		if page.entries == 0 || (pageSize > 0 && int64(page.entries) < pageSize) {
			completed = total == 0 || int64(len(all)) >= total
			break
		}
		if repeatedPages > maxRepeatedPages {
			completed = total == 0 || int64(len(all)) >= total
			break
		}
	}
	var totalCount int
	if total > 0 && total <= int64(int(^uint(0)>>1)) {
		totalCount = int(total)
	}
	return stalkerPaginatedMedia{
		items:      all,
		incomplete: !completed,
		totalCount: totalCount,
	}, nil
}

func extractJSONObjectTextField(r *bytes.Reader, dec *jsontext.Decoder, raw []byte, field string) string {
	if len(raw) == 0 || raw[0] != '{' {
		return ""
	}
	r.Reset(raw)
	dec.Reset(r, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	if _, err := dec.ReadToken(); err != nil {
		return ""
	}
	for dec.PeekKind() != '}' {
		keyTok, err := dec.ReadToken()
		if err != nil {
			return ""
		}
		if keyTok.String() == field {
			v, _ := readCatalogTextField(dec)
			return v
		}
		if err := dec.SkipValue(); err != nil {
			return ""
		}
	}
	return ""
}

type stalkerMediaItemFields struct {
	id              string
	cmd             string
	name            string
	oName           string
	catID           string
	screenshotURI   string
	logo            string
	pic             string
	description     string
	actors          string
	genresStr       string
	year            string
	added           string
	ratingIMDB      string
	ratingKinopoisk string
	rating          string
	durationMin     int64
}

func decodeStalkerMediaItem(r *bytes.Reader, dec *jsontext.Decoder, raw []byte) stalkerMediaItemFields {
	var f stalkerMediaItemFields
	if len(raw) == 0 || raw[0] != '{' {
		return f
	}
	r.Reset(raw)
	dec.Reset(r, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	if _, err := dec.ReadToken(); err != nil {
		return f
	}
	for dec.PeekKind() != '}' {
		keyTok, err := dec.ReadToken()
		if err != nil {
			break
		}
		switch keyTok.String() {
		case "id":
			f.id, _ = readCatalogTextField(dec)
		case "cmd":
			f.cmd, _ = readCatalogTextField(dec)
		case "name":
			f.name, _ = readCatalogTextField(dec)
		case "o_name":
			f.oName, _ = readCatalogTextField(dec)
		case "category_id":
			f.catID, _ = readCatalogTextField(dec)
		case "screenshot_uri":
			f.screenshotURI, _ = readCatalogTextField(dec)
		case "logo":
			f.logo, _ = readCatalogTextField(dec)
		case "pic":
			f.pic, _ = readCatalogTextField(dec)
		case "description":
			f.description, _ = readCatalogTextField(dec)
		case "actors":
			f.actors, _ = readCatalogTextField(dec)
		case "genres_str":
			f.genresStr, _ = readCatalogTextField(dec)
		case "year":
			f.year, _ = readCatalogTextField(dec)
		case "added":
			f.added, _ = readCatalogTextField(dec)
		case "rating_imdb":
			f.ratingIMDB, _ = readCatalogTextField(dec)
		case "rating_kinopoisk":
			f.ratingKinopoisk, _ = readCatalogTextField(dec)
		case "rating":
			f.rating, _ = readCatalogTextField(dec)
		case "time":
			f.durationMin, _ = readCatalogIntField(dec)
		default:
			_ = dec.SkipValue()
		}
	}
	return f
}

// fetchStalkerMediaCatalog handles the shared Stalker session setup, category fetch,
// paginated raw-item fetch, and post-renegotiation category reload for VOD and Series.
func (s *StalkerClient) fetchStalkerMediaCatalog(ctx context.Context, mediaType, failDetail string) (portalURL, mac string, catMap map[string]string, catOrder []string, paged stalkerPaginatedMedia, err error) {
	portalURL = strings.TrimSpace(s.PortalURL)
	mac = normalizeMAC(s.MAC)
	if mac == "" {
		return "", "", nil, nil, stalkerPaginatedMedia{}, &model.SourceError{Kind: model.ErrKindValidation, Stage: "stalker", Detail: "请填写 MAC 地址（例如 00:1A:79:XX:XX:XX）"}
	}
	if _, err := s.ensureSession(ctx); err != nil {
		if isDownloadTimeout(err) || errors.Is(err, context.Canceled) {
			return "", "", nil, nil, stalkerPaginatedMedia{}, downloadError("stalker", "", err)
		}
		return "", "", nil, nil, stalkerPaginatedMedia{}, err
	}

	catMap, catOrder, err = s.fetchStalkerCategories(ctx, mediaType)
	if err != nil {
		return "", "", nil, nil, stalkerPaginatedMedia{}, downloadError("stalker", "", err)
	}
	catalogGen := s.sessionGen
	paged, err = s.fetchPaginatedMediaRaw(ctx, "?type="+mediaType+"&action=get_ordered_list&category=*&sortby=added", s.mediaPageLimit(), nil)
	if err != nil {
		if isDownloadTimeout(err) || errors.Is(err, context.Canceled) {
			return "", "", nil, nil, stalkerPaginatedMedia{}, downloadError("stalker", "", err)
		}
		var sourceErr *model.SourceError
		if errors.As(err, &sourceErr) {
			return "", "", nil, nil, stalkerPaginatedMedia{}, sourceErr
		}
		return "", "", nil, nil, stalkerPaginatedMedia{}, &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: failDetail, Err: scrubURLError(err)}
	}
	if s.sessionGen != catalogGen {
		// The item pages detected a stale seeded session and renegotiated it, so
		// reload the categories before grouping items under the previous session's names.
		catMap, catOrder, err = s.fetchStalkerCategories(ctx, mediaType)
		if err != nil {
			return "", "", nil, nil, stalkerPaginatedMedia{}, downloadError("stalker", "", err)
		}
	}
	return portalURL, mac, catMap, catOrder, paged, nil
}

// FetchVOD fetches VOD categories and movies from a Stalker / Ministra portal.
func (s *StalkerClient) FetchVOD(ctx context.Context) (*MediaCatalogResult, error) {
	ctx, cancel := playlistDownloadContext(ctx)
	defer cancel()
	if err := s.acquireOp(ctx); err != nil {
		return nil, downloadError("stalker", "Stalker 请求已取消", err)
	}
	defer s.releaseOp()
	defer s.guardedCache.closeIdle()

	portalURL, mac, catMap, catOrder, paged, err := s.fetchStalkerMediaCatalog(ctx, "vod", "获取 Stalker 点播列表失败")
	if err != nil {
		return nil, err
	}
	rawItems := paged.items

	items := make([]model.Channel, 0, len(rawItems))
	usedCats := make(map[string]struct{})
	fallbackGroups := make([]string, 0, len(rawItems))
	parsedLogoBase, hasLogoBase := portalLogoBaseURL(portalURL)
	var itemReader bytes.Reader
	itemDec := newCatalogJSONDecoder(&itemReader)

	for _, raw := range rawItems {
		f := decodeStalkerMediaItem(&itemReader, itemDec, raw)
		if f.cmd == "" {
			continue
		}
		name := firstNonEmptyXtream(f.name, f.oName, model.DefaultUntitledChannel)
		group := catMap[f.catID]
		if group == "" {
			group = model.DefaultUncategorizedGroup
		}
		usedCats[group] = struct{}{}
		fallbackGroups = append(fallbackGroups, group)

		listedURL := guardStalkerAbsoluteLink(stripStalkerCmdPrefix(f.cmd), portalURL)
		poster := resolvePortalLogoURLWithBase(parsedLogoBase, hasLogoBase, firstNonEmptyXtream(f.screenshotURI, f.logo, f.pic))
		year := extractVODYear(f.year, f.added)
		rating := firstNonEmptyXtream(f.ratingIMDB, f.ratingKinopoisk, f.rating)

		ch := make(model.Channel, 14)
		ch[model.KeyName] = name
		ch[model.KeyURL] = listedURL
		ch[model.KeyStalkerCmd] = f.cmd
		ch[model.KeyStalkerPortal] = portalURL
		ch[model.KeyStalkerMAC] = mac
		ch[model.KeyStalkerMediaType] = "vod"
		ch[model.KeyGroupTitle] = group
		ch[model.KeyMediaMode] = "vod"
		if f.id != "" {
			ch[model.KeyStreamID] = f.id
		}
		if poster != "" {
			ch[model.KeyTvgLogo] = poster
		}
		if f.description != "" {
			ch[model.KeyVODPlot] = model.LimitVODMetadata(f.description)
		}
		if year != "" {
			ch[model.KeyVODYear] = year
		}
		if rating != "" {
			ch[model.KeyVODRating] = model.LimitVODMetadata(rating)
		}
		if f.added != "" {
			ch[model.KeyVODAdded] = model.LimitVODMetadata(f.added)
		}
		if f.durationMin > 0 && f.durationMin <= maxPanelDurationSec/60 {
			ch[model.KeyMediaDurationSec] = strconv.FormatInt(f.durationMin*60, 10)
		}
		ch.EnsureKey()
		items = append(items, ch)
	}
	model.AssignPlaylistEntryIDs(items)

	return &MediaCatalogResult{
		Items:      items,
		Categories: orderUsedCategories(catOrder, usedCats, fallbackGroups),
		Incomplete: paged.incomplete,
		TotalCount: paged.totalCount,
	}, nil
}

// FetchSeries fetches Series categories and TV show catalog entries from a Stalker / Ministra portal.
func (s *StalkerClient) FetchSeries(ctx context.Context) (*SeriesCatalogResult, error) {
	ctx, cancel := playlistDownloadContext(ctx)
	defer cancel()
	if err := s.acquireOp(ctx); err != nil {
		return nil, downloadError("stalker", "Stalker 请求已取消", err)
	}
	defer s.releaseOp()
	defer s.guardedCache.closeIdle()

	portalURL, mac, catMap, catOrder, paged, err := s.fetchStalkerMediaCatalog(ctx, "series", "获取 Stalker 剧集列表失败")
	if err != nil {
		return nil, err
	}
	rawItems := paged.items

	items := make([]SeriesItem, 0, len(rawItems))
	usedCats := make(map[string]struct{})
	fallbackGroups := make([]string, 0, len(rawItems))
	parsedLogoBase, hasLogoBase := portalLogoBaseURL(portalURL)
	var itemReader bytes.Reader
	itemDec := newCatalogJSONDecoder(&itemReader)

	for _, raw := range rawItems {
		f := decodeStalkerMediaItem(&itemReader, itemDec, raw)
		if f.id == "" {
			continue
		}
		name := firstNonEmptyXtream(f.name, f.oName, model.DefaultUntitledChannel)
		group := catMap[f.catID]
		if group == "" {
			group = model.DefaultUncategorizedGroup
		}
		usedCats[group] = struct{}{}
		fallbackGroups = append(fallbackGroups, group)

		cover := resolvePortalLogoURLWithBase(parsedLogoBase, hasLogoBase, firstNonEmptyXtream(f.screenshotURI, f.logo, f.pic))
		items = append(items, SeriesItem{
			SeriesID:      f.id,
			Name:          name,
			Cover:         cover,
			Plot:          model.LimitVODMetadata(f.description),
			Cast:          f.actors,
			Genre:         firstNonEmptyXtream(f.genresStr, group),
			ReleaseDate:   extractVODYear(f.year, f.added),
			Rating:        model.LimitVODMetadata(firstNonEmptyXtream(f.ratingIMDB, f.ratingKinopoisk, f.rating)),
			CategoryName:  group,
			StalkerPortal: portalURL,
			StalkerMAC:    mac,
			StalkerCmd:    f.cmd,
		})
	}

	return &SeriesCatalogResult{
		Items:      items,
		Categories: orderUsedCategories(catOrder, usedCats, fallbackGroups),
		Incomplete: paged.incomplete,
		TotalCount: paged.totalCount,
	}, nil
}

// FetchSeriesInfo resolves seasons and episodes on demand for a Stalker series.
// Supports both Ministra's embedded `series: [1,2,...]` season arrays and
// nested `movie_id` + `season_id` episode queries.
func (s *StalkerClient) FetchSeriesInfo(ctx context.Context, item SeriesItem) (*SeriesInfoResult, error) {
	// One cumulative budget covers the season list and all nested episode requests.
	return s.fetchSeriesInfo(ctx, item, newStalkerMediaBudget())
}

func (s *StalkerClient) fetchSeriesInfo(ctx context.Context, item SeriesItem, budget *stalkerMediaBudget) (*SeriesInfoResult, error) {
	seriesID := strings.TrimSpace(item.SeriesID)
	if seriesID == "" {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Stage: "stalker", Detail: "缺少剧集 ID"}
	}
	ctx, cancel := playlistDownloadContext(ctx)
	defer cancel()
	if err := s.acquireOp(ctx); err != nil {
		return nil, downloadError("stalker", "Stalker 请求已取消", err)
	}
	defer s.releaseOp()
	defer s.guardedCache.closeIdle()

	portalURL := strings.TrimSpace(s.PortalURL)
	if portalURL == "" {
		portalURL = strings.TrimSpace(item.StalkerPortal)
	}
	mac := normalizeMAC(s.MAC)
	if mac == "" {
		mac = normalizeMAC(item.StalkerMAC)
	}
	if mac == "" {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Stage: "stalker", Detail: "请填写 MAC 地址（例如 00:1A:79:XX:XX:XX）"}
	}
	if _, err := s.ensureSession(ctx); err != nil {
		if isDownloadTimeout(err) || errors.Is(err, context.Canceled) {
			return nil, downloadError("stalker", "", err)
		}
		return nil, err
	}

	seasonQuery := fmt.Sprintf("?type=series&action=get_ordered_list&movie_id=%s", url.QueryEscape(seriesID))
	topPaged, err := s.fetchPaginatedMediaRaw(ctx, seasonQuery, min(s.mediaPageLimit(), 10), budget)
	if err != nil {
		if isDownloadTimeout(err) || errors.Is(err, context.Canceled) {
			return nil, downloadError("stalker", "", err)
		}
		var sourceErr *model.SourceError
		if errors.As(err, &sourceErr) {
			return nil, sourceErr
		}
		return nil, &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "获取 Stalker 剧集详情失败", Err: scrubURLError(err)}
	}
	rawTop := topPaged.items
	seriesIncomplete := topPaged.incomplete
	seasonsIncomplete := topPaged.incomplete
	seriesTotalCount := topPaged.totalCount

	item.Name = model.LimitVODMetadata(item.Name)
	buildEpisode := func(seasonNum, epNum int, epID, title, cmd, seriesArg, cover, plot string, durationMin int64) SeriesEpisode {
		if title == "" {
			if item.Name != "" {
				title = fmt.Sprintf("%s S%02dE%02d", item.Name, seasonNum, epNum)
			} else {
				title = fmt.Sprintf("S%02dE%02d", seasonNum, epNum)
			}
		}
		if cover == "" {
			cover = item.Cover
		}
		if plot == "" {
			plot = item.Plot
		}
		listedURL := guardStalkerAbsoluteLink(stripStalkerCmdPrefix(cmd), portalURL)
		ch := model.Channel{
			model.KeyName:             title,
			model.KeyURL:              listedURL,
			model.KeyStalkerCmd:       cmd,
			model.KeyStalkerPortal:    portalURL,
			model.KeyStalkerMAC:       mac,
			model.KeyStalkerMediaType: "series",
			model.KeyGroupTitle:       firstNonEmptyXtream(item.Name, item.CategoryName, model.DefaultUncategorizedGroup),
			model.KeyMediaMode:        "vod",
		}
		if seriesArg != "" {
			ch[model.KeyStalkerSeries] = seriesArg
		}
		streamID := epID
		if streamID == "" {
			streamID = fmt.Sprintf("%s:s%d:e%d", seriesID, seasonNum, epNum)
		}
		ch[model.KeyStreamID] = streamID
		if cover != "" {
			ch[model.KeyTvgLogo] = cover
		}
		if plot != "" {
			ch[model.KeyVODPlot] = model.LimitVODMetadata(plot)
		}
		var durText string
		if durationMin > 0 && durationMin <= maxPanelDurationSec/60 {
			ch[model.KeyMediaDurationSec] = strconv.FormatInt(durationMin*60, 10)
			durText = fmt.Sprintf("%d min", durationMin)
		}
		ch.EnsureKey()
		ch.EnsureEntryID(fmt.Sprintf("sep:%s:s%d:e%d:%s", seriesID, seasonNum, epNum, streamID))
		return SeriesEpisode{
			ID:         streamID,
			Season:     seasonNum,
			EpisodeNum: epNum,
			Title:      title,
			Duration:   durText,
			Plot:       model.LimitVODMetadata(plot),
			Cover:      cover,
			Channel:    ch,
		}
	}

	seasonsMap := make(map[int]*SeriesSeason)
	ensureSeason := func(num int, name, cover string) *SeriesSeason {
		if num <= 0 {
			num = 1
		}
		sObj, ok := seasonsMap[num]
		if !ok {
			sObj = &SeriesSeason{
				SeasonNumber: num,
				Name:         name,
				Cover:        firstNonEmptyXtream(cover, item.Cover),
			}
			seasonsMap[num] = sObj
		} else {
			if sObj.Name == "" && name != "" {
				sObj.Name = name
			}
			if sObj.Cover == "" && cover != "" {
				sObj.Cover = cover
			}
		}
		return sObj
	}

	tooLarge := &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 媒体列表体积超过上限", Err: errPlaylistTooLarge}
	appendEpisode := func(season *SeriesSeason, ep SeriesEpisode) bool {
		budget.entriesLeft--
		budget.bytesLeft -= approxChannelBytes(ep.Channel)
		if budget.exhausted() {
			return false
		}
		season.Episodes = append(season.Episodes, ep)
		return true
	}

	nestedFetches := 0
	sawSeasonNode := false
	flatSeasons := make(map[int]*SeriesSeason)
	var firstSeasonErr error
	for idx, raw := range rawTop {
		node := ojson.ParseBytes(raw)
		nodeID := xtreamText(node.Get("id"))
		nodeName := xtreamText(node.Get("name"))
		nodeCmd := xtreamText(node.Get("cmd"))
		nodeCover := resolvePortalLogoURL(portalURL, firstNonEmptyXtream(
			xtreamText(node.Get("screenshot_uri")),
			xtreamText(node.Get("logo")),
		))
		nodePlot := xtreamText(node.Get("description"))
		durMin := xtreamInteger(node.Get("time"))

		// Pattern A1: Season object carries an embedded `series: [1, 2, 3, ...]` episode array.
		seriesArr := node.Get("series")
		if hasStalkerEpisodeList(seriesArr) {
			sawSeasonNode = true
			seasonNum := parseStalkerSeasonNumber(node, idx+1)
			season := ensureSeason(seasonNum, nodeName, nodeCover)
			cmd := firstNonEmptyXtream(nodeCmd, item.StalkerCmd)
			if cmd == "" {
				continue
			}
			seriesArr.ForEach(func(_, epVal ojson.Result) bool {
				epNum := int(xtreamInteger(epVal))
				if epNum <= 0 {
					return true
				}
				return appendEpisode(season, buildEpisode(seasonNum, epNum, "", "", cmd, strconv.Itoa(epNum), nodeCover, nodePlot, durMin))
			})
			if budget.exhausted() {
				return nil, tooLarge
			}
			continue
		}

		// Pattern A2: Season container requiring a nested `season_id` fetch.
		isSeason := isTruthyStalkerFlag(node.Get("is_season")) || (nodeCmd == "" && nodeID != "")
		if isSeason && nodeID != "" {
			sawSeasonNode = true
			if nestedFetches >= maxStalkerSeriesSeasons || budget.exhausted() {
				seasonNum := parseStalkerSeasonNumber(node, idx+1)
				if seasonNum <= 0 {
					seasonNum = 1
				}
				if existing, ok := seasonsMap[seasonNum]; ok && len(existing.Episodes) > 0 {
					existing.Incomplete = true
				} else {
					seasonsIncomplete = true
				}
				seriesIncomplete = true
				continue
			}
			nestedFetches++
			seasonNum := parseStalkerSeasonNumber(node, idx+1)
			season := ensureSeason(seasonNum, nodeName, nodeCover)
			epQuery := fmt.Sprintf("?type=series&action=get_ordered_list&movie_id=%s&season_id=%s",
				url.QueryEscape(seriesID), url.QueryEscape(nodeID))
			epPaged, epErr := s.fetchPaginatedMediaRaw(ctx, epQuery, min(s.mediaPageLimit(), 10), budget)
			if epErr != nil {
				if ctx.Err() != nil || isDownloadTimeout(epErr) || errors.Is(epErr, context.Canceled) {
					if ctx.Err() != nil {
						return nil, downloadError("stalker", "Stalker 请求已取消", ctx.Err())
					}
					return nil, downloadError("stalker", "", epErr)
				}
				if firstSeasonErr == nil {
					firstSeasonErr = epErr
				}
				season.Incomplete = true
				seriesIncomplete = true
				continue
			}
			if epPaged.incomplete {
				season.Incomplete = true
				seriesIncomplete = true
			}
			if epPaged.totalCount > season.TotalCount {
				season.TotalCount = epPaged.totalCount
			}
			for epIdx, rawEp := range epPaged.items {
				epNode := ojson.ParseBytes(rawEp)
				epCmd := firstNonEmptyXtream(xtreamText(epNode.Get("cmd")), nodeCmd, item.StalkerCmd)
				if epCmd == "" {
					continue
				}
				epCover := resolvePortalLogoURL(portalURL, firstNonEmptyXtream(
					xtreamText(epNode.Get("screenshot_uri")),
					xtreamText(epNode.Get("logo")),
				))
				if epCover == "" {
					epCover = nodeCover
				}
				epPlot := firstNonEmptyXtream(xtreamText(epNode.Get("description")), nodePlot)
				epDur := xtreamInteger(epNode.Get("time"))
				if epDur <= 0 {
					epDur = durMin
				}
				epSeriesArr := epNode.Get("series")
				if hasStalkerEpisodeList(epSeriesArr) {
					epSeriesArr.ForEach(func(_, epVal ojson.Result) bool {
						epNum := int(xtreamInteger(epVal))
						if epNum <= 0 {
							return true
						}
						return appendEpisode(season, buildEpisode(seasonNum, epNum, "", "", epCmd, strconv.Itoa(epNum), epCover, epPlot, epDur))
					})
					if budget.exhausted() {
						return nil, tooLarge
					}
					continue
				}
				epNum := parseStalkerEpisodeNumber(epNode, epIdx+1)
				epStr := xtreamText(epNode.Get("series_number"))
				if epStr == "" {
					epStr = strconv.Itoa(epNum)
				}
				epTitle := xtreamText(epNode.Get("name"))
				epID := xtreamText(epNode.Get("id"))
				if !appendEpisode(season, buildEpisode(seasonNum, epNum, epID, epTitle, epCmd, epStr, epCover, epPlot, epDur)) {
					return nil, tooLarge
				}
			}
			continue
		}

		// Pattern B: Flat episode entries directly inside the movie_id response.
		if nodeCmd != "" {
			seasonNum := parseStalkerSeasonNumber(node, 1)
			season := ensureSeason(seasonNum, "", nodeCover)
			flatSeasons[season.SeasonNumber] = season
			epNum := parseStalkerEpisodeNumber(node, len(season.Episodes)+1)
			epStr := xtreamText(node.Get("series_number"))
			if epStr == "" {
				epStr = strconv.Itoa(epNum)
			}
			if !appendEpisode(season, buildEpisode(seasonNum, epNum, nodeID, nodeName, nodeCmd, epStr, nodeCover, nodePlot, durMin)) {
				return nil, tooLarge
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, downloadError("stalker", "Stalker 请求已取消", err)
	}
	if topPaged.incomplete && len(flatSeasons) > 0 {
		for _, flatSeason := range flatSeasons {
			flatSeason.Incomplete = true
		}
		if !sawSeasonNode {
			seasonsIncomplete = false
		}
	}
	seasonNums := make([]int, 0, len(seasonsMap))
	for num, sObj := range seasonsMap {
		if len(sObj.Episodes) == 0 {
			if sObj.Incomplete {
				seasonsIncomplete = true
			}
			continue
		}
		seasonNums = append(seasonNums, num)
	}
	if seriesIncomplete && len(seasonNums) == 0 {
		seasonsIncomplete = true
	}
	if len(seasonNums) == 0 && firstSeasonErr != nil {
		var sourceErr *model.SourceError
		if errors.As(firstSeasonErr, &sourceErr) {
			return nil, sourceErr
		}
		return nil, &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "获取 Stalker 剧集详情失败", Err: scrubURLError(firstSeasonErr)}
	}
	slices.Sort(seasonNums)

	seasons := make([]SeriesSeason, 0, len(seasonNums))
	for _, num := range seasonNums {
		sObj := seasonsMap[num]
		slices.SortFunc(sObj.Episodes, func(a, b SeriesEpisode) int {
			if c := cmp.Compare(a.EpisodeNum, b.EpisodeNum); c != 0 {
				return c
			}
			if c := cmp.Compare(a.ID, b.ID); c != 0 {
				return c
			}
			return cmp.Compare(a.Title, b.Title)
		})
		seasons = append(seasons, *sObj)
	}

	return &SeriesInfoResult{
		Series:            item,
		Seasons:           seasons,
		Incomplete:        seriesIncomplete,
		SeasonsIncomplete: seasonsIncomplete,
		TotalCount:        seriesTotalCount,
	}, nil
}

func isTruthyStalkerFlag(v ojson.Result) bool {
	if !v.Exists() {
		return false
	}
	switch v.Type {
	case ojson.True:
		return true
	case ojson.Number:
		return v.Int() > 0
	case ojson.String:
		s := strings.ToLower(strings.TrimSpace(v.Str))
		return s == "1" || s == "true" || s == "yes"
	default:
		return false
	}
}

func hasStalkerEpisodeList(node ojson.Result) bool {
	if !node.IsArray() && !node.IsObject() {
		return false
	}
	hasEpisode := false
	node.ForEach(func(_, _ ojson.Result) bool {
		hasEpisode = true
		return false
	})
	return hasEpisode
}

func parseStalkerSeasonNumber(node ojson.Result, fallback int) int {
	for _, field := range []string{"season_number", "number"} {
		if n := int(xtreamInteger(node.Get(field))); n > 0 {
			return n
		}
	}
	if id := xtreamText(node.Get("id")); id != "" {
		if _, after, ok := strings.Cut(id, ":"); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(after)); err == nil && n > 0 {
				return n
			}
		}
	}
	if name := xtreamText(node.Get("name")); name != "" {
		if n := firstPositiveIntInString(name); n > 0 {
			return n
		}
	}
	if n := int(xtreamInteger(node.Get("season_id"))); n > 0 {
		return n
	}
	return fallback
}

func parseStalkerEpisodeNumber(node ojson.Result, fallback int) int {
	for _, field := range []string{"series_number", "episode_num", "episode_number", "number"} {
		if n := int(xtreamInteger(node.Get(field))); n > 0 {
			return n
		}
	}
	if name := xtreamText(node.Get("name")); name != "" {
		if n := firstPositiveIntInString(name); n > 0 {
			return n
		}
	}
	return fallback
}

func firstPositiveIntInString(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			continue
		}
		j := i
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		if n, err := strconv.Atoi(s[i:j]); err == nil && n > 0 {
			return n
		}
		i = j
	}
	return 0
}
