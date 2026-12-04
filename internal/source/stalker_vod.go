package source

import (
	"cmp"
	"context"
	"crypto/sha256"
	stdjson "encoding/json"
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
		ep := strings.TrimSpace(cfg.MetaData["endpoint"])
		tok := strings.TrimSpace(cfg.MetaData["token"])
		if ep != "" && tok != "" {
			sc.SeedSession(ep, tok)
		}
	}
	return sc, nil
}

// FetchStalkerVOD fetches VOD categories and movies for a Stalker config.
func FetchStalkerVOD(ctx context.Context, client *http.Client, cfg *model.Config) (*MediaCatalogResult, error) {
	sc, err := NewStalkerClientForConfig(client, cfg)
	if err != nil {
		return nil, err
	}
	return sc.FetchVOD(ctx)
}

// FetchStalkerSeries fetches Series categories and TV show items for a Stalker config.
func FetchStalkerSeries(ctx context.Context, client *http.Client, cfg *model.Config) (*SeriesCatalogResult, error) {
	sc, err := NewStalkerClientForConfig(client, cfg)
	if err != nil {
		return nil, err
	}
	return sc.FetchSeries(ctx)
}

// FetchStalkerSeriesInfo fetches on-demand seasons and playable episodes for one Stalker series.
func FetchStalkerSeriesInfo(ctx context.Context, client *http.Client, cfg *model.Config, item SeriesItem) (*SeriesInfoResult, error) {
	sc, err := NewStalkerClientForConfig(client, cfg)
	if err != nil {
		return nil, err
	}
	return sc.FetchSeriesInfo(ctx, item)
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
	return resolved, err
}

func (s *StalkerClient) mediaPageLimit() int {
	if s.maxMediaPages > 0 {
		return s.maxMediaPages
	}
	return defaultMaxStalkerMediaPages
}

func (s *StalkerClient) fetchStalkerCategories(ctx context.Context, mediaType string) (map[string]string, []string) {
	catMap := make(map[string]string)
	catOrder := make([]string, 0, 32)
	catSeen := make(map[string]struct{})
	raw, err := s.fetchSessionData(ctx, fmt.Sprintf("?type=%s&action=get_categories&JsHttpRequest=1-xml", mediaType))
	if err != nil {
		return catMap, catOrder
	}
	cats := ojson.ParseBytes(raw).Get("js")
	if cats.IsObject() && cats.Get("data").Exists() {
		cats = cats.Get("data")
	}
	cats.ForEach(func(_, c ojson.Result) bool {
		cid := xtreamText(c.Get("id"))
		title := xtreamText(c.Get("title"))
		if cid == "" || cid == "*" || title == "" {
			return true
		}
		catMap[cid] = title
		if _, dup := catSeen[title]; !dup {
			catSeen[title] = struct{}{}
			catOrder = append(catOrder, title)
		}
		return true
	})
	return catMap, catOrder
}

type stalkerRawPage struct {
	items        []stdjson.RawMessage
	entries      int
	bytes        int64
	totalItems   int64
	maxPageItems int64
	blank        bool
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
	dec := stdjson.NewDecoder(br)
	dec.UseNumber()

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
				page.totalItems = count
			} else {
				page.maxPageItems = count
			}
		}
		return skipJSONAfterToken(dec, value)
	}

	decodeItems := func(open stdjson.Delim) error {
		for dec.More() {
			entries++
			if entries > maxEntries {
				return &model.SourceError{
					Kind:   model.ErrKindInvalidContent,
					Stage:  "stalker",
					Detail: fmt.Sprintf("Stalker 媒体数量超过上限（最大 %d）", maxEntries),
				}
			}
			if open == '{' {
				if _, err := dec.Token(); err != nil {
					return classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
				}
			}
			var rawElem stdjson.RawMessage
			if err := dec.Decode(&rawElem); err != nil {
				return classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
			}
			parsedBytes += int64(len(rawElem))
			if parsedBytes > maxBytes || lr.exceeded {
				return &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 媒体列表体积超过上限", Err: errPlaylistTooLarge}
			}
			page.items = append(page.items, rawElem)
		}
		endTok, err := dec.Token()
		if err != nil {
			return classifyErr(err, "Stalker 媒体列表 JSON 被截断")
		}
		if endTok != stdjson.Delim(']') && endTok != stdjson.Delim('}') {
			return &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 媒体列表 JSON 缺少闭合符"}
		}
		return nil
	}

	tok, err := dec.Token()
	if err != nil {
		return stalkerRawPage{}, classifyErr(err, "Stalker 接口返回无效 JSON")
	}
	if delim, ok := tok.(stdjson.Delim); !ok || delim != '{' {
		return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 接口返回格式无效"}
	}

	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
		}
		key, ok := keyTok.(string)
		if !ok {
			return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 接口返回无效字段名"}
		}
		switch key {
		case "total_items", "max_page_items":
			if err := decodePageField(key); err != nil {
				return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
			}
		case "error", "message":
			valTok, err := dec.Token()
			if err != nil {
				return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
			}
			if str, ok := valTok.(string); ok {
				if isStalkerAuthErrorText(str) {
					return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker"}
				}
			} else if err := skipJSONAfterToken(dec, valTok); err != nil {
				return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
			}
		case "js":
			jsTok, err := dec.Token()
			if err != nil {
				return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
			}
			switch v := jsTok.(type) {
			case string:
				if isStalkerAuthErrorText(v) {
					return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker"}
				}
			case stdjson.Delim:
				switch v {
				case '[':
					if err := decodeItems(v); err != nil {
						return stalkerRawPage{}, err
					}
				case '{':
					for dec.More() {
						subKeyTok, err := dec.Token()
						if err != nil {
							return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
						}
						subKey, ok := subKeyTok.(string)
						if !ok {
							return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 接口返回无效字段名"}
						}
						switch subKey {
						case "total_items", "max_page_items":
							if err := decodePageField(subKey); err != nil {
								return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
							}
						case "error", "message":
							subValTok, err := dec.Token()
							if err != nil {
								return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
							}
							if str, ok := subValTok.(string); ok {
								if isStalkerAuthErrorText(str) {
									return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker"}
								}
							} else if err := skipJSONAfterToken(dec, subValTok); err != nil {
								return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
							}
						case "data":
							dataTok, err := dec.Token()
							if err != nil {
								return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
							}
							if d, ok := dataTok.(stdjson.Delim); ok && (d == '[' || d == '{') {
								if err := decodeItems(d); err != nil {
									return stalkerRawPage{}, err
								}
							} else if err := skipJSONAfterToken(dec, dataTok); err != nil {
								return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
							}
						default:
							if err := skipJSONValue(dec); err != nil {
								return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
							}
						}
					}
					endJS, err := dec.Token()
					if err != nil {
						return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 被截断")
					}
					if d, ok := endJS.(stdjson.Delim); !ok || d != '}' {
						return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 媒体列表 JSON 缺少闭合符"}
					}
				}
			}
		default:
			if err := skipJSONValue(dec); err != nil {
				return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 不完整或格式无效")
			}
		}
	}

	endObj, err := dec.Token()
	if err != nil {
		return stalkerRawPage{}, classifyErr(err, "Stalker 媒体列表 JSON 被截断")
	}
	if d, ok := endObj.(stdjson.Delim); !ok || d != '}' {
		return stalkerRawPage{}, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 媒体列表 JSON 缺少闭合符"}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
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

// fetchPaginatedMediaRaw pages through a Stalker ordered list. Every page draws
// from budget, which callers may share across related requests (series details
// fetch both the season list and each nested season); a nil budget starts a
// fresh per-call allowance.
func (s *StalkerClient) fetchPaginatedMediaRaw(ctx context.Context, queryPrefix string, maxPages int, budget *stalkerMediaBudget) ([]stdjson.RawMessage, error) {
	return s.fetchPaginatedMediaRawMode(ctx, queryPrefix, maxPages, budget, false)
}

func (s *StalkerClient) fetchPaginatedMediaRawMode(ctx context.Context, queryPrefix string, maxPages int, budget *stalkerMediaBudget, rejectBlank bool) ([]stdjson.RawMessage, error) {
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

	for pageNum := 1; pageNum <= maxPages; pageNum++ {
		if budget.exhausted() {
			break
		}
		var page stalkerRawPage
		var decodeErr error
		err := s.withSession(ctx, false, func(endpoint string) error {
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
			if decodeErr == nil && rejectBlank && page.blank && pageNum == 1 {
				decodeErr = &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 剧集接口返回空响应"}
			}
			return decodeErr
		})
		if err != nil {
			return nil, err
		}

		addedOnPage := 0
		for _, raw := range page.items {
			item := ojson.ParseBytes(raw)
			if id := xtreamText(item.Get("id")); id != "" {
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
			break
		}
		if page.entries == 0 || repeatedPages > maxRepeatedPages ||
			(total == 0 && pageSize > 0 && int64(page.entries) < pageSize) {
			break
		}
	}
	return all, nil
}

// FetchVOD fetches VOD categories and movies from a Stalker / Ministra portal.
func (s *StalkerClient) FetchVOD(ctx context.Context) (*MediaCatalogResult, error) {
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

	catMap, catOrder := s.fetchStalkerCategories(ctx, "vod")
	rawItems, err := s.fetchPaginatedMediaRaw(ctx, "?type=vod&action=get_ordered_list&category=*&sortby=added", s.mediaPageLimit(), nil)
	if err != nil {
		if isDownloadTimeout(err) || errors.Is(err, context.Canceled) {
			return nil, downloadError("stalker", "", err)
		}
		var sourceErr *model.SourceError
		if errors.As(err, &sourceErr) {
			return nil, sourceErr
		}
		return nil, &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "获取 Stalker 点播列表失败", Err: scrubURLError(err)}
	}

	items := make([]model.Channel, 0, len(rawItems))
	usedCats := make(map[string]struct{})
	fallbackGroups := make([]string, 0, len(rawItems))

	for _, raw := range rawItems {
		item := ojson.ParseBytes(raw)
		cmd := xtreamText(item.Get("cmd"))
		if cmd == "" {
			continue
		}
		name := firstNonEmptyXtream(xtreamText(item.Get("name")), xtreamText(item.Get("o_name")), model.DefaultUntitledChannel)
		catID := xtreamText(item.Get("category_id"))
		group := catMap[catID]
		if group == "" {
			group = model.DefaultUncategorizedGroup
		}
		usedCats[group] = struct{}{}
		fallbackGroups = append(fallbackGroups, group)

		listedURL := guardStalkerAbsoluteLink(stripStalkerCmdPrefix(cmd), portalURL)
		poster := resolvePortalLogoURL(portalURL, firstNonEmptyXtream(
			xtreamText(item.Get("screenshot_uri")),
			xtreamText(item.Get("logo")),
			xtreamText(item.Get("pic")),
		))
		plot := xtreamText(item.Get("description"))
		year := extractVODYear(xtreamText(item.Get("year")), xtreamText(item.Get("added")))
		rating := firstNonEmptyXtream(
			xtreamText(item.Get("rating_imdb")),
			xtreamText(item.Get("rating_kinopoisk")),
			xtreamText(item.Get("rating")),
		)
		added := xtreamText(item.Get("added"))
		durationMin := xtreamInteger(item.Get("time"))

		ch := model.Channel{
			model.KeyName:             name,
			model.KeyURL:              listedURL,
			model.KeyStalkerCmd:       cmd,
			model.KeyStalkerPortal:    portalURL,
			model.KeyStalkerMAC:       mac,
			model.KeyStalkerMediaType: "vod",
			model.KeyGroupTitle:       group,
			model.KeyMediaMode:        "vod",
		}
		if id := xtreamText(item.Get("id")); id != "" {
			ch[model.KeyStreamID] = id
		}
		if poster != "" {
			ch[model.KeyTvgLogo] = poster
		}
		if plot != "" {
			ch[model.KeyVODPlot] = model.LimitVODMetadata(plot)
		}
		if year != "" {
			ch[model.KeyVODYear] = year
		}
		if rating != "" {
			ch[model.KeyVODRating] = model.LimitVODMetadata(rating)
		}
		if added != "" {
			ch[model.KeyVODAdded] = model.LimitVODMetadata(added)
		}
		if durationMin > 0 && durationMin <= maxPanelDurationSec/60 {
			ch[model.KeyMediaDurationSec] = strconv.FormatInt(durationMin*60, 10)
		}
		ch.EnsureKey()
		items = append(items, ch)
	}
	model.AssignPlaylistEntryIDs(items)

	return &MediaCatalogResult{
		Items:      items,
		Categories: orderUsedCategories(catOrder, usedCats, fallbackGroups),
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

	catMap, catOrder := s.fetchStalkerCategories(ctx, "series")
	rawItems, err := s.fetchPaginatedMediaRaw(ctx, "?type=series&action=get_ordered_list&category=*&sortby=added", s.mediaPageLimit(), nil)
	if err != nil {
		if isDownloadTimeout(err) || errors.Is(err, context.Canceled) {
			return nil, downloadError("stalker", "", err)
		}
		var sourceErr *model.SourceError
		if errors.As(err, &sourceErr) {
			return nil, sourceErr
		}
		return nil, &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "获取 Stalker 剧集列表失败", Err: scrubURLError(err)}
	}

	items := make([]SeriesItem, 0, len(rawItems))
	usedCats := make(map[string]struct{})
	fallbackGroups := make([]string, 0, len(rawItems))

	for _, raw := range rawItems {
		item := ojson.ParseBytes(raw)
		id := xtreamText(item.Get("id"))
		if id == "" {
			continue
		}
		name := firstNonEmptyXtream(xtreamText(item.Get("name")), xtreamText(item.Get("o_name")), model.DefaultUntitledChannel)
		catID := xtreamText(item.Get("category_id"))
		group := catMap[catID]
		if group == "" {
			group = model.DefaultUncategorizedGroup
		}
		usedCats[group] = struct{}{}
		fallbackGroups = append(fallbackGroups, group)

		cover := resolvePortalLogoURL(portalURL, firstNonEmptyXtream(
			xtreamText(item.Get("screenshot_uri")),
			xtreamText(item.Get("logo")),
			xtreamText(item.Get("pic")),
		))
		items = append(items, SeriesItem{
			SeriesID:      id,
			Name:          name,
			Cover:         cover,
			Plot:          model.LimitVODMetadata(xtreamText(item.Get("description"))),
			Cast:          xtreamText(item.Get("actors")),
			Genre:         firstNonEmptyXtream(xtreamText(item.Get("genres_str")), group),
			ReleaseDate:   extractVODYear(xtreamText(item.Get("year")), xtreamText(item.Get("added"))),
			Rating:        model.LimitVODMetadata(firstNonEmptyXtream(xtreamText(item.Get("rating_imdb")), xtreamText(item.Get("rating_kinopoisk")), xtreamText(item.Get("rating")))),
			CategoryName:  group,
			StalkerPortal: portalURL,
			StalkerMAC:    mac,
			StalkerCmd:    xtreamText(item.Get("cmd")),
		})
	}

	return &SeriesCatalogResult{
		Items:      items,
		Categories: orderUsedCategories(catOrder, usedCats, fallbackGroups),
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
	rawTop, err := s.fetchPaginatedMediaRawMode(ctx, seasonQuery, min(s.mediaPageLimit(), 10), budget, true)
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
		if isSeason && nodeID != "" && nestedFetches < maxStalkerSeriesSeasons && !budget.exhausted() {
			nestedFetches++
			seasonNum := parseStalkerSeasonNumber(node, idx+1)
			season := ensureSeason(seasonNum, nodeName, nodeCover)
			epQuery := fmt.Sprintf("?type=series&action=get_ordered_list&movie_id=%s&season_id=%s",
				url.QueryEscape(seriesID), url.QueryEscape(nodeID))
			rawEps, epErr := s.fetchPaginatedMediaRawMode(ctx, epQuery, min(s.mediaPageLimit(), 10), budget, true)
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
				continue
			}
			for epIdx, rawEp := range rawEps {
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
	seasonNums := make([]int, 0, len(seasonsMap))
	for num, sObj := range seasonsMap {
		if len(sObj.Episodes) == 0 {
			continue
		}
		seasonNums = append(seasonNums, num)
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
		Series:  item,
		Seasons: seasons,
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
