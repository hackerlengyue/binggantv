package source

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	stdjson "encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"

	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
)

// MediaCatalogResult holds a fetched VOD (movies) catalog for Xtream or Stalker.
type MediaCatalogResult struct {
	Items      []model.Channel
	Categories []string
	// Incomplete is true when pagination stopped at a safety cap before
	// exhausting the items reported by the portal.
	Incomplete bool
	TotalCount int
}

// SeriesItem represents one TV show / series entry in an Xtream or Stalker catalog.
type SeriesItem struct {
	SeriesID     string
	Name         string
	Cover        string
	Plot         string
	Cast         string
	Genre        string
	ReleaseDate  string
	Rating       string
	CategoryName string

	// Stalker-specific context used for on-demand season/episode resolution.
	StalkerPortal string
	StalkerMAC    string
	StalkerCmd    string
}

// SeriesCatalogResult holds a fetched Series catalog for Xtream or Stalker.
type SeriesCatalogResult struct {
	Items      []SeriesItem
	Categories []string
	// Incomplete is true when pagination stopped at a safety cap before
	// exhausting the items reported by the portal.
	Incomplete bool
	TotalCount int
}

// SeriesEpisode represents one playable episode inside a season.
type SeriesEpisode struct {
	ID         string
	Season     int
	EpisodeNum int
	Title      string
	Duration   string
	Plot       string
	Cover      string
	Channel    model.Channel
}

// SeriesSeason groups sorted episodes for a single season.
type SeriesSeason struct {
	SeasonNumber int
	Name         string
	Cover        string
	Episodes     []SeriesEpisode
	// Incomplete is true when episode pagination for this season stopped at a
	// safety cap before exhausting the items reported by the portal.
	Incomplete bool
	TotalCount int
}

// SeriesInfoResult holds the on-demand season and episode listing for a series.
type SeriesInfoResult struct {
	Series  SeriesItem
	Seasons []SeriesSeason
	// Incomplete is true when season or episode pagination stopped at a safety
	// cap before exhausting the items reported by the portal.
	Incomplete bool
	// SeasonsIncomplete is true when the season list itself is incomplete (for
	// example, season pagination stopped early, hit the season cap, or omitted a
	// failed/empty incomplete season), as opposed to only individual seasons
	// having truncated episode lists.
	SeasonsIncomplete bool
	TotalCount        int
}

// allowedXtreamContainerExts enumerates safe alphanumeric media extensions for
// Xtream VOD and Series stream URLs. Unknown or malformed values default to "mp4".
var allowedXtreamContainerExts = map[string]struct{}{
	"mp4":  {},
	"mkv":  {},
	"ts":   {},
	"m3u8": {},
	"avi":  {},
	"mov":  {},
	"webm": {},
	"flv":  {},
	"m4v":  {},
	"mpg":  {},
	"mpeg": {},
	"wmv":  {},
	"3gp":  {},
	"ogv":  {},
}

// sanitizeXtreamContainerExt validates a panel-supplied container_extension to
// a safe lowercase alphanumeric media token, defaulting to "mp4".
func sanitizeXtreamContainerExt(raw string) string {
	s := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "."))
	if s == "" || len(s) > 10 {
		return "mp4"
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return "mp4"
		}
	}
	if _, ok := allowedXtreamContainerExts[s]; !ok {
		return "mp4"
	}
	return s
}

// resolveXtreamVODPlayURL selects either a validated HTTP(S) direct_source that
// does not pivot onto a restricted internal host, or the derived Xtream URL
// <prefix><escapedID>.<ext>.
func resolveXtreamVODPlayURL(portalHost, directSource, prefix, streamID, ext string) string {
	direct := strings.TrimSpace(directSource)
	if direct != "" && m3u.IsValidHTTPURL(direct) && !xtreamDirectSourcePivotsPortal(portalHost, direct) {
		return direct
	}
	if streamID == "" {
		return ""
	}
	derived := prefix + url.PathEscape(streamID) + "." + ext
	if !m3u.IsValidHTTPURL(derived) {
		return ""
	}
	return derived
}

// NewXtreamClientForConfig constructs an XtreamClient from a saved Xtream config.
func NewXtreamClientForConfig(client *http.Client, cfg *model.Config) (*XtreamClient, error) {
	if cfg == nil || cfg.Type != model.ConfigTypeXtream {
		return nil, newXtreamDetailError(model.ErrKindValidation, "account", XtreamReasonInvalidURL, "无效的 Xtream 配置")
	}
	return &XtreamClient{
		ServerURL:    cfg.RemoteURL,
		Username:     cfg.Username,
		Password:     cfg.Password,
		Headers:      cfg.Headers,
		Client:       client,
		OutputFormat: xtreamOutputFormatFromConfig(cfg),
	}, nil
}

// FetchXtreamVOD fetches VOD categories and movies for an Xtream config.
func FetchXtreamVOD(ctx context.Context, client *http.Client, cfg *model.Config) (*MediaCatalogResult, error) {
	xc, err := NewXtreamClientForConfig(client, cfg)
	if err != nil {
		return nil, err
	}
	defer xc.CloseIdleConnections()
	return xc.FetchVOD(ctx)
}

// FetchXtreamSeries fetches Series categories and TV show items for an Xtream config.
func FetchXtreamSeries(ctx context.Context, client *http.Client, cfg *model.Config) (*SeriesCatalogResult, error) {
	xc, err := NewXtreamClientForConfig(client, cfg)
	if err != nil {
		return nil, err
	}
	defer xc.CloseIdleConnections()
	return xc.FetchSeries(ctx)
}

// FetchXtreamSeriesInfo fetches on-demand season and episode details for one Xtream series.
func FetchXtreamSeriesInfo(ctx context.Context, client *http.Client, cfg *model.Config, seriesID string) (*SeriesInfoResult, error) {
	xc, err := NewXtreamClientForConfig(client, cfg)
	if err != nil {
		return nil, err
	}
	defer xc.CloseIdleConnections()
	return xc.FetchSeriesInfo(ctx, seriesID)
}

func (x *XtreamClient) validateCredentials() (string, string, error) {
	base, err := normalizeServerURL(x.ServerURL)
	if err != nil {
		return "", "", newXtreamError(model.ErrKindValidation, "account", XtreamReasonInvalidURL, "Xtream 服务地址格式不正确", err)
	}
	if strings.TrimSpace(x.Username) == "" || strings.TrimSpace(x.Password) == "" {
		return "", "", newXtreamDetailError(model.ErrKindValidation, "account", XtreamReasonInvalidCredentials, "请填写 Xtream 用户名和密码")
	}
	portalHost := ""
	if baseURL, parseErr := url.Parse(base); parseErr == nil {
		portalHost = baseURL.Hostname()
	}
	return base, portalHost, nil
}

func (x *XtreamClient) resolveAccountStreamBase(ctx context.Context, base string) (string, error) {
	accRaw, err := x.getAPI(ctx, base, "", "account")
	if err != nil {
		return "", err
	}
	if !stdjson.Valid(accRaw) {
		return "", newXtreamDetailError(model.ErrKindInvalidContent, "account", XtreamReasonInvalidJSON, "Xtream 账号接口返回无效 JSON")
	}
	accDoc := ojson.ParseBytes(accRaw)
	if !accDoc.IsObject() {
		return "", newXtreamDetailError(model.ErrKindInvalidContent, "account", XtreamReasonInvalidJSON, "Xtream 账号接口返回非 JSON 对象")
	}
	userInfo := accDoc.Get("user_info")
	if !userInfo.IsObject() {
		return "", newXtreamDetailError(model.ErrKindAuth, "account", XtreamReasonAuthFailed, "Xtream 认证失败：缺少 user_info")
	}
	if isXtreamAuthRejected(userInfo.Get("auth")) {
		return "", newXtreamDetailError(model.ErrKindAuth, "account", XtreamReasonInvalidCredentials, "")
	}
	switch strings.ToLower(strings.TrimSpace(userInfo.Get("status").String())) {
	case "expired":
		return "", newXtreamDetailError(model.ErrKindExpired, "account", XtreamReasonAccountExpired, "")
	case "banned", "disabled":
		return "", newXtreamDetailError(model.ErrKindDisabled, "account", XtreamReasonAccountDisabled, "")
	}
	return resolveXtreamStreamBase(base, accDoc.Get("server_info")), nil
}

func decodeXtreamCategoryList(raw []byte, stage string) (map[string]string, []string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && !stdjson.Valid(raw) {
		return nil, nil, newXtreamDetailError(model.ErrKindInvalidContent, stage, XtreamReasonInvalidJSON, "Xtream 分类接口返回无效 JSON")
	}
	catMap := make(map[string]string)
	catOrder := make([]string, 0, 32)
	catSeen := make(map[string]struct{})
	catDoc := ojson.ParseBytes(raw)
	if catDoc.IsArray() || catDoc.IsObject() {
		catDoc.ForEach(func(_, item ojson.Result) bool {
			cid := xtreamText(item.Get("category_id"))
			cname := xtreamText(item.Get("category_name"))
			if cid != "" && cname != "" {
				catMap[cid] = cname
				if _, ok := catSeen[cname]; !ok {
					catSeen[cname] = struct{}{}
					catOrder = append(catOrder, cname)
				}
			}
			return true
		})
	}
	return catMap, catOrder, nil
}

func orderUsedCategories(catOrder []string, usedCats map[string]struct{}, fallbackOrder []string) []string {
	finalCats := make([]string, 0, len(usedCats))
	added := make(map[string]struct{}, len(usedCats))
	for _, cname := range catOrder {
		if _, ok := usedCats[cname]; ok {
			finalCats = append(finalCats, cname)
			added[cname] = struct{}{}
		}
	}
	for _, g := range fallbackOrder {
		if _, ok := added[g]; !ok {
			added[g] = struct{}{}
			finalCats = append(finalCats, g)
		}
	}
	return finalCats
}

type xtreamCatalogSetup struct {
	base       string
	portalHost string
	streamBase string
	catMap     map[string]string
	catOrder   []string
	resp       *http.Response
	logoBase   string
}

func (x *XtreamClient) openXtreamCatalog(ctx context.Context, catAction, streamAction, stage string) (*xtreamCatalogSetup, error) {
	base, portalHost, err := x.validateCredentials()
	if err != nil {
		return nil, err
	}
	streamBase, err := x.resolveAccountStreamBase(ctx, base)
	if err != nil {
		return nil, err
	}
	catRaw, err := x.getAPI(ctx, base, catAction, "categories")
	if err != nil {
		return nil, err
	}
	catMap, catOrder, err := decodeXtreamCategoryList(catRaw, "categories")
	if err != nil {
		return nil, err
	}
	resp, err := x.openAPI(ctx, base, streamAction, stage)
	if err != nil {
		return nil, err
	}
	return &xtreamCatalogSetup{
		base:       base,
		portalHost: portalHost,
		streamBase: streamBase,
		catMap:     catMap,
		catOrder:   catOrder,
		resp:       resp,
		logoBase:   xtreamResponseLogoBase(resp, base+"/player_api.php"),
	}, nil
}

// decodeXtreamCatalogStream streams an Xtream VOD or Series JSON array (or PHP sparse-array
// object) with jsontext.Decoder, enforcing entry-count, byte-budget, and EOF bounds.
func decodeXtreamCatalogStream(
	r io.Reader,
	stage, label string,
	maxEntries int,
	maxBytes int64,
	onElem func(dec *jsontext.Decoder, isObjectEnvelope bool) (extraBytes int64, err error),
) (isNull bool, err error) {
	if maxEntries <= 0 {
		maxEntries = maxCatalogEntries
	}
	if maxBytes <= 0 {
		maxBytes = maxCatalogParsedBytes
	}
	lr := &catalogLimitReader{r: r, limit: maxBytes}
	dec := newCatalogJSONDecoder(newBOMStrippingReader(lr))

	classifyErr := func(parseErr error, fallbackDetail string) error {
		if lr.exceeded {
			return newXtreamError(model.ErrKindInvalidContent, stage, XtreamReasonIncompatibleData, "Xtream "+label+"列表体积超过上限", errPlaylistTooLarge)
		}
		if lr.err != nil {
			return newXtreamError(model.ErrKindNetwork, stage, classifyXtreamTransportError(lr.err), "", scrubURLError(lr.err))
		}
		return newXtreamError(model.ErrKindInvalidContent, stage, XtreamReasonInvalidJSON, fallbackDetail, parseErr)
	}

	tok, err := dec.ReadToken()
	if err != nil {
		if errors.Is(err, io.EOF) && lr.err == nil && !lr.exceeded {
			return false, nil
		}
		return false, classifyErr(err, "Xtream "+label+"接口返回无效 JSON")
	}
	kind := tok.Kind()
	if kind != 'n' && kind != '[' && kind != '{' {
		return false, newXtreamDetailError(model.ErrKindInvalidContent, stage, XtreamReasonIncompatibleData, "Xtream "+label+"接口返回格式无效")
	}

	var endKind jsontext.Kind
	switch kind {
	case '[':
		endKind = ']'
	case '{':
		endKind = '}'
	}
	entryCount := 0
	var parsedBytes int64

	// PHP can serialize sparse arrays as objects. Decode member values in wire order.
	for endKind != 0 && dec.PeekKind() != endKind {
		entryCount++
		if entryCount > maxEntries {
			return false, newXtreamDetailError(
				model.ErrKindInvalidContent,
				stage,
				XtreamReasonIncompatibleData,
				fmt.Sprintf("Xtream %s数量超过上限（最大 %d）", label, maxEntries),
			)
		}
		if kind == '{' {
			if _, err := dec.ReadToken(); err != nil {
				return false, classifyErr(err, "Xtream "+label+"列表 JSON 不完整或格式无效")
			}
		}
		beforeOff := dec.InputOffset()
		extraBytes, elemErr := onElem(dec, kind == '{')
		if elemErr != nil {
			var srcErr *model.SourceError
			if errors.As(elemErr, &srcErr) {
				return false, elemErr
			}
			return false, classifyErr(elemErr, "Xtream "+label+"列表 JSON 不完整或格式无效")
		}
		parsedBytes += (dec.InputOffset() - beforeOff) + extraBytes
		if parsedBytes > maxBytes || lr.exceeded {
			return false, newXtreamError(model.ErrKindInvalidContent, stage, XtreamReasonIncompatibleData, "Xtream "+label+"列表体积超过上限", errPlaylistTooLarge)
		}
	}

	if endKind != 0 {
		endTok, err := dec.ReadToken()
		if err != nil {
			return false, classifyErr(err, "Xtream "+label+"列表 JSON 被截断")
		}
		if endTok.Kind() != endKind {
			return false, newXtreamDetailError(model.ErrKindInvalidContent, stage, XtreamReasonInvalidJSON, "Xtream "+label+"列表 JSON 缺少闭合符")
		}
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return false, classifyErr(err, "Xtream "+label+"列表包含多余或截断数据")
	}
	if lr.exceeded {
		return false, newXtreamError(model.ErrKindInvalidContent, stage, XtreamReasonIncompatibleData, "Xtream "+label+"列表体积超过上限", errPlaylistTooLarge)
	}
	if lr.err != nil {
		return false, newXtreamError(model.ErrKindNetwork, stage, classifyXtreamTransportError(lr.err), "", scrubURLError(lr.err))
	}
	return kind == 'n', nil
}

// FetchVOD fetches VOD categories and VOD movie streams from an Xtream Codes panel.
func (x *XtreamClient) FetchVOD(ctx context.Context) (*MediaCatalogResult, error) {
	ctx, cancel := playlistDownloadContext(ctx)
	defer cancel()

	setup, err := x.openXtreamCatalog(ctx, "get_vod_categories", "get_vod_streams", "vod")
	if err != nil {
		return nil, err
	}
	defer func() { _ = setup.resp.Body.Close() }()

	items, usedCats, err := x.decodeVODStreams(setup.resp.Body, setup.base, setup.streamBase, setup.logoBase, setup.catMap, maxCatalogEntries, maxCatalogParsedBytes, setup.portalHost)
	if err != nil {
		return nil, err
	}
	model.AssignPlaylistEntryIDs(items)

	fallbackGroups := make([]string, 0, len(items))
	for _, ch := range items {
		fallbackGroups = append(fallbackGroups, ch.Group())
	}
	return &MediaCatalogResult{
		Items:      items,
		Categories: orderUsedCategories(setup.catOrder, usedCats, fallbackGroups),
	}, nil
}

// decodeXtreamObjectStream streams a JSON array/object catalog of JSON objects,
// handling non-object skipping, invalid object-envelope rejection, and object
// token framing once for both VOD and Series catalogs.
func decodeXtreamObjectStream(
	r io.Reader,
	stage, label string,
	maxEntries int,
	maxBytes int64,
	readFields func(dec *jsontext.Decoder) (validObjEnv bool, itemBytes int64, err error),
) (bool, error) {
	return decodeXtreamCatalogStream(r, stage, label, maxEntries, maxBytes, func(dec *jsontext.Decoder, isObjEnv bool) (int64, error) {
		if dec.PeekKind() != '{' {
			if err := dec.SkipValue(); err != nil {
				return 0, err
			}
			if isObjEnv {
				return 0, newXtreamDetailError(model.ErrKindInvalidContent, stage, XtreamReasonIncompatibleData, "Xtream "+label+"接口返回格式无效")
			}
			return 0, nil
		}
		if _, err := dec.ReadToken(); err != nil {
			return 0, err
		}
		validObjEnv, itemBytes, err := readFields(dec)
		if err != nil {
			return 0, err
		}
		if _, err := dec.ReadToken(); err != nil {
			return 0, err
		}
		if isObjEnv && !validObjEnv {
			return 0, newXtreamDetailError(model.ErrKindInvalidContent, stage, XtreamReasonIncompatibleData, "Xtream "+label+"接口返回格式无效")
		}
		return itemBytes, nil
	})
}

func resolveXtreamCatalogGroup(catMap map[string]string, cid string, usedCats map[string]struct{}) string {
	group := catMap[cid]
	if group == "" {
		group = model.DefaultUncategorizedGroup
	}
	usedCats[group] = struct{}{}
	return group
}

func (x *XtreamClient) decodeVODStreams(
	r io.Reader,
	base, streamBase, logoBase string,
	catMap map[string]string,
	maxEntries int,
	maxBytes int64,
	portalHost string,
) ([]model.Channel, map[string]struct{}, error) {
	var channels []model.Channel
	usedCats := make(map[string]struct{})
	moviePrefix := streamBase + "/movie/" + url.PathEscape(x.Username) + "/" + url.PathEscape(x.Password) + "/"
	mediaScope := xtreamPanelMediaScope(base, x.Username)
	parsedLogoBase, hasLogoBase := portalLogoBaseURL(logoBase)

	isNull, err := decodeXtreamObjectStream(r, "vod", "点播", maxEntries, maxBytes, func(dec *jsontext.Decoder) (bool, int64, error) {
		var streamID, extRaw, direct, name, cid, streamIcon, ratingA, ratingB, addedRaw, yearRaw, releaseDate, plot string
		var hasStreamID, hasDirect bool
		for dec.PeekKind() != '}' {
			keyTok, err := dec.ReadToken()
			if err != nil {
				return false, 0, err
			}
			switch keyTok.String() {
			case "stream_id":
				hasStreamID = true
				streamID, err = readCatalogTextField(dec)
			case "container_extension":
				extRaw, err = readCatalogTextField(dec)
			case "direct_source":
				hasDirect = true
				direct, err = readCatalogTextField(dec)
			case "name":
				name, err = readCatalogTextField(dec)
			case "category_id":
				cid, err = readCatalogTextField(dec)
			case "stream_icon":
				streamIcon, err = readCatalogTextField(dec)
			case "rating":
				ratingA, err = readCatalogTextField(dec)
			case "rating_5based":
				ratingB, err = readCatalogTextField(dec)
			case "added":
				addedRaw, err = readCatalogTextField(dec)
			case "year":
				yearRaw, err = readCatalogTextField(dec)
			case "releaseDate":
				releaseDate, err = readCatalogTextField(dec)
			case "plot":
				plot, err = readCatalogTextField(dec)
			default:
				err = dec.SkipValue()
			}
			if err != nil {
				return false, 0, err
			}
		}
		validObjEnv := hasStreamID || hasDirect
		ext := sanitizeXtreamContainerExt(extRaw)
		playURL := resolveXtreamVODPlayURL(portalHost, direct, moviePrefix, streamID, ext)
		if playURL == "" {
			return validObjEnv, 0, nil
		}
		if name == "" {
			name = model.DefaultUntitledChannel
		}
		group := resolveXtreamCatalogGroup(catMap, cid, usedCats)
		poster := resolvePortalLogoURLWithBase(parsedLogoBase, hasLogoBase, streamIcon)
		rating := firstNonEmptyXtream(ratingA, ratingB)
		added := formatXtreamDateValue(addedRaw)
		year := extractVODYear(yearRaw, releaseDate, added)

		ch := make(model.Channel, 12)
		ch[model.KeyName] = name
		ch[model.KeyURL] = playURL
		ch[model.KeyGroupTitle] = group
		ch[model.KeyMediaMode] = "vod"
		ch[model.KeyVODContainerExt] = ext
		ch[model.KeyXtreamServer] = base
		if streamID != "" {
			ch[model.KeyStreamID] = streamID
			ch[model.KeyMediaID] = xtreamMediaID("xtream-vod", mediaScope, streamID)
		}
		if poster != "" {
			ch[model.KeyTvgLogo] = poster
		}
		if rating != "" {
			ch[model.KeyVODRating] = model.LimitVODMetadata(rating)
		}
		if year != "" {
			ch[model.KeyVODYear] = year
		}
		if added != "" {
			ch[model.KeyVODAdded] = model.LimitVODMetadata(added)
		}
		if plot != "" {
			ch[model.KeyVODPlot] = model.LimitVODMetadata(plot)
		}
		ch.EnsureKey()
		channels = append(channels, ch)
		return validObjEnv, approxChannelBytes(ch), nil
	})
	if err != nil || isNull {
		return nil, nil, err
	}
	return channels, usedCats, nil
}

// FetchSeries fetches Series categories and series catalog entries from an Xtream Codes panel.
func (x *XtreamClient) FetchSeries(ctx context.Context) (*SeriesCatalogResult, error) {
	ctx, cancel := playlistDownloadContext(ctx)
	defer cancel()

	setup, err := x.openXtreamCatalog(ctx, "get_series_categories", "get_series", "series")
	if err != nil {
		return nil, err
	}
	defer func() { _ = setup.resp.Body.Close() }()

	items, usedCats, err := x.decodeSeriesCatalog(setup.resp.Body, setup.logoBase, setup.catMap, maxCatalogEntries, maxCatalogParsedBytes)
	if err != nil {
		return nil, err
	}

	fallbackGroups := make([]string, 0, len(items))
	for _, it := range items {
		fallbackGroups = append(fallbackGroups, it.CategoryName)
	}
	return &SeriesCatalogResult{
		Items:      items,
		Categories: orderUsedCategories(setup.catOrder, usedCats, fallbackGroups),
	}, nil
}

func (x *XtreamClient) decodeSeriesCatalog(
	r io.Reader,
	logoBase string,
	catMap map[string]string,
	maxEntries int,
	maxBytes int64,
) ([]SeriesItem, map[string]struct{}, error) {
	var items []SeriesItem
	usedCats := make(map[string]struct{})
	parsedLogoBase, hasLogoBase := portalLogoBaseURL(logoBase)

	isNull, err := decodeXtreamObjectStream(r, "series", "剧集", maxEntries, maxBytes, func(dec *jsontext.Decoder) (bool, int64, error) {
		var seriesID, name, cid, cover, plot, cast, genre, relA, relB, yearRaw, ratingA, ratingB string
		var hasSeriesID bool
		for dec.PeekKind() != '}' {
			keyTok, err := dec.ReadToken()
			if err != nil {
				return false, 0, err
			}
			switch keyTok.String() {
			case "series_id":
				hasSeriesID = true
				seriesID, err = readCatalogTextField(dec)
			case "name":
				name, err = readCatalogTextField(dec)
			case "category_id":
				cid, err = readCatalogTextField(dec)
			case "cover":
				cover, err = readCatalogTextField(dec)
			case "plot":
				plot, err = readCatalogTextField(dec)
			case "cast":
				cast, err = readCatalogTextField(dec)
			case "genre":
				genre, err = readCatalogTextField(dec)
			case "releaseDate":
				relA, err = readCatalogTextField(dec)
			case "release_date":
				relB, err = readCatalogTextField(dec)
			case "year":
				yearRaw, err = readCatalogTextField(dec)
			case "rating":
				ratingA, err = readCatalogTextField(dec)
			case "rating_5based":
				ratingB, err = readCatalogTextField(dec)
			default:
				err = dec.SkipValue()
			}
			if err != nil {
				return false, 0, err
			}
		}
		if seriesID == "" {
			return hasSeriesID, 0, nil
		}
		if name == "" {
			name = model.DefaultUntitledChannel
		}
		group := resolveXtreamCatalogGroup(catMap, cid, usedCats)
		si := SeriesItem{
			SeriesID:     seriesID,
			Name:         name,
			Cover:        resolvePortalLogoURLWithBase(parsedLogoBase, hasLogoBase, cover),
			Plot:         model.LimitVODMetadata(plot),
			Cast:         cast,
			Genre:        genre,
			ReleaseDate:  firstNonEmptyXtream(relA, relB, yearRaw),
			Rating:       model.LimitVODMetadata(firstNonEmptyXtream(ratingA, ratingB)),
			CategoryName: group,
		}
		items = append(items, si)
		return hasSeriesID, approxSeriesItemBytes(si), nil
	})
	if err != nil || isNull {
		return nil, nil, err
	}
	return items, usedCats, nil
}

// FetchSeriesInfo fetches sorted seasons and playable episode channels for a single Xtream series.
func (x *XtreamClient) FetchSeriesInfo(ctx context.Context, seriesID string) (*SeriesInfoResult, error) {
	seriesID = strings.TrimSpace(seriesID)
	if seriesID == "" {
		return nil, newXtreamDetailError(model.ErrKindValidation, "series_info", XtreamReasonIncompatibleData, "缺少剧集 ID")
	}
	ctx, cancel := playlistDownloadContext(ctx)
	defer cancel()

	base, portalHost, err := x.validateCredentials()
	if err != nil {
		return nil, err
	}
	streamBase, err := x.resolveAccountStreamBase(ctx, base)
	if err != nil {
		return nil, err
	}

	raw, logoBase, err := x.getAPIWithLogoBase(ctx, base, "get_series_info&series_id="+url.QueryEscape(seriesID), "series_info")
	if err != nil {
		return nil, err
	}
	return x.decodeSeriesInfoWithLogoBase(raw, base, streamBase, logoBase, portalHost, seriesID, maxCatalogEntries, maxCatalogParsedBytes)
}

func (x *XtreamClient) decodeSeriesInfo(raw []byte, base, streamBase, portalHost, seriesID string, entriesLeft int, bytesLeft int64) (*SeriesInfoResult, error) {
	return x.decodeSeriesInfoWithLogoBase(raw, base, streamBase, base+"/player_api.php", portalHost, seriesID, entriesLeft, bytesLeft)
}

func (x *XtreamClient) decodeSeriesInfoWithLogoBase(raw []byte, base, streamBase, logoBase, portalHost, seriesID string, entriesLeft int, bytesLeft int64) (*SeriesInfoResult, error) {
	if !stdjson.Valid(raw) {
		return nil, newXtreamDetailError(model.ErrKindInvalidContent, "series_info", XtreamReasonInvalidJSON, "Xtream 剧集详情接口返回无效 JSON")
	}

	doc := ojson.ParseBytes(raw)
	if !doc.IsObject() {
		return nil, newXtreamDetailError(model.ErrKindInvalidContent, "series_info", XtreamReasonIncompatibleData, "Xtream 剧集详情接口返回非 JSON 对象")
	}

	if strings.TrimSpace(logoBase) == "" {
		logoBase = base + "/player_api.php"
	}
	info := doc.Get("info")
	series := SeriesItem{
		SeriesID:    seriesID,
		Name:        model.LimitVODMetadata(xtreamText(info.Get("name"))),
		Cover:       resolvePortalLogoURL(logoBase, xtreamText(info.Get("cover"))),
		Plot:        model.LimitVODMetadata(xtreamText(info.Get("plot"))),
		Cast:        xtreamText(info.Get("cast")),
		Genre:       xtreamText(info.Get("genre")),
		ReleaseDate: firstNonEmptyXtream(xtreamText(info.Get("releaseDate")), xtreamText(info.Get("release_date")), xtreamText(info.Get("year"))),
		Rating:      model.LimitVODMetadata(firstNonEmptyXtream(xtreamText(info.Get("rating")), xtreamText(info.Get("rating_5based")))),
	}

	type seasonMeta struct {
		name  string
		cover string
	}
	chargeEntry := func(size int64) bool {
		entriesLeft--
		bytesLeft -= size
		return entriesLeft >= 0 && bytesLeft >= 0
	}
	tooLarge := func() error {
		return newXtreamError(model.ErrKindInvalidContent, "series_info", XtreamReasonIncompatibleData, "Xtream 剧集详情体积超过上限", errPlaylistTooLarge)
	}
	seasonMetaByNum := make(map[int]seasonMeta)
	var seasonOrder []int
	if seasonsNode := doc.Get("seasons"); seasonsNode.IsArray() || seasonsNode.IsObject() {
		seasonsNode.ForEach(func(_, s ojson.Result) bool {
			num, ok := parseXtreamSeasonNumber(s.Get("season_number"))
			if !ok {
				return true
			}
			meta := seasonMeta{
				name:  xtreamText(s.Get("name")),
				cover: resolvePortalLogoURL(logoBase, firstNonEmptyXtream(xtreamText(s.Get("cover")), xtreamText(s.Get("cover_big")))),
			}
			if !chargeEntry(128 + int64(len(meta.name)+len(meta.cover))) {
				return false
			}
			if _, seen := seasonMetaByNum[num]; !seen {
				seasonOrder = append(seasonOrder, num)
			}
			seasonMetaByNum[num] = meta
			return true
		})
		if entriesLeft < 0 || bytesLeft < 0 {
			return nil, tooLarge()
		}
	}

	seriesPrefix := streamBase + "/series/" + url.PathEscape(x.Username) + "/" + url.PathEscape(x.Password) + "/"
	mediaScope := xtreamPanelMediaScope(base, x.Username)
	seasonsMap := make(map[int][]SeriesEpisode)

	appendEpisode := func(defaultSeason int, hasDefaultSeason bool, epNode ojson.Result) bool {
		if !epNode.IsObject() {
			return true
		}
		epID := xtreamText(epNode.Get("id"))
		ext := sanitizeXtreamContainerExt(xtreamText(epNode.Get("container_extension")))
		direct := xtreamText(epNode.Get("direct_source"))
		playURL := resolveXtreamVODPlayURL(portalHost, direct, seriesPrefix, epID, ext)
		if playURL == "" {
			return true
		}
		seasonNum, hasSeason := parseXtreamSeasonNumber(epNode.Get("season"))
		if !hasSeason {
			if hasDefaultSeason && defaultSeason >= 0 {
				seasonNum = defaultSeason
			} else {
				seasonNum = 1
			}
		}
		epNum := int(xtreamInteger(epNode.Get("episode_num")))
		if epNum <= 0 {
			epNum = len(seasonsMap[seasonNum]) + 1
		}
		epInfo := epNode.Get("info")
		title := xtreamText(epNode.Get("title"))
		if title == "" {
			if series.Name != "" {
				title = fmt.Sprintf("%s S%02dE%02d", series.Name, seasonNum, epNum)
			} else {
				title = fmt.Sprintf("S%02dE%02d", seasonNum, epNum)
			}
		}
		duration := xtreamText(epInfo.Get("duration"))
		durSecs := xtreamInteger(epInfo.Get("duration_secs"))
		if (durSecs <= 0 || durSecs > maxPanelDurationSec) && duration != "" {
			durSecs = parseDurationSeconds(duration)
		}
		plot := firstNonEmptyXtream(xtreamText(epInfo.Get("plot")), xtreamText(epNode.Get("plot")), series.Plot)
		cover := resolvePortalLogoURL(logoBase, firstNonEmptyXtream(
			xtreamText(epInfo.Get("movie_image")),
			xtreamText(epNode.Get("movie_image")),
		))
		if cover == "" {
			cover = seasonMetaByNum[seasonNum].cover
		}
		if cover == "" {
			cover = series.Cover
		}

		ch := make(model.Channel, 12)
		ch[model.KeyName] = title
		ch[model.KeyURL] = playURL
		ch[model.KeyGroupTitle] = firstNonEmptyXtream(series.Name, model.DefaultUncategorizedGroup)
		ch[model.KeyMediaMode] = "vod"
		ch[model.KeyVODContainerExt] = ext
		ch[model.KeyXtreamServer] = base
		if epID != "" {
			ch[model.KeyStreamID] = epID
			ch[model.KeyMediaID] = xtreamMediaID("xtream-series", mediaScope, epID)
		}
		if durSecs > 0 && durSecs <= maxPanelDurationSec {
			ch[model.KeyMediaDurationSec] = strconv.FormatInt(durSecs, 10)
		}
		if cover != "" {
			ch[model.KeyTvgLogo] = cover
		}
		if plot != "" {
			ch[model.KeyVODPlot] = model.LimitVODMetadata(plot)
		}
		ch.EnsureKey()
		ch.EnsureEntryID(fmt.Sprintf("xep:%s:s%d:e%d:%s", seriesID, seasonNum, epNum, epID))

		if !chargeEntry(approxChannelBytes(ch) + int64(len(duration))) {
			return false
		}
		seasonsMap[seasonNum] = append(seasonsMap[seasonNum], SeriesEpisode{
			ID:         epID,
			Season:     seasonNum,
			EpisodeNum: epNum,
			Title:      title,
			Duration:   duration,
			Plot:       model.LimitVODMetadata(plot),
			Cover:      cover,
			Channel:    ch,
		})
		return true
	}

	appendSeasonEpisodes := func(season int, hasSeason bool, node ojson.Result) bool {
		if node.IsObject() && (node.Get("id").Exists() || node.Get("direct_source").Exists()) {
			return appendEpisode(season, hasSeason, node)
		}
		if node.IsArray() || node.IsObject() {
			node.ForEach(func(_, ep ojson.Result) bool {
				return appendEpisode(season, hasSeason, ep)
			})
		}
		return entriesLeft >= 0 && bytesLeft >= 0
	}

	episodesNode := doc.Get("episodes")
	switch {
	case episodesNode.IsObject():
		episodesNode.ForEach(func(k, v ojson.Result) bool {
			season, err := strconv.Atoi(strings.TrimSpace(k.String()))
			return appendSeasonEpisodes(season, err == nil && season >= 0, v)
		})
	case episodesNode.IsArray():
		isPlayableEpisodeObj := func(ep ojson.Result) bool {
			if !ep.IsObject() {
				return false
			}
			epID := xtreamText(ep.Get("id"))
			ext := sanitizeXtreamContainerExt(xtreamText(ep.Get("container_extension")))
			direct := xtreamText(ep.Get("direct_source"))
			return resolveXtreamVODPlayURL(portalHost, direct, seriesPrefix, epID, ext) != ""
		}
		isSeasonGroup := func(v ojson.Result) bool {
			if v.IsArray() {
				return true
			}
			if !v.IsObject() || v.Get("id").Exists() || v.Get("direct_source").Exists() {
				return false
			}
			hasPlayableChild := false
			v.ForEach(func(_, child ojson.Result) bool {
				if isPlayableEpisodeObj(child) {
					hasPlayableChild = true
					return false
				}
				return true
			})
			return hasPlayableChild
		}
		// Count non-flat season groups and check whether playable episodes' explicit
		// season fields agree with advertised seasonOrder. Only apply seasonOrder when
		// it matches the group count 1-to-1 and does not contradict explicit episode
		// season numbers (e.g. metadata [2, 1] when group 0 is tagged 1).
		groupCount := 0
		orderConsistent := true
		episodesNode.ForEach(func(_, v ojson.Result) bool {
			if !isSeasonGroup(v) {
				return true
			}
			if groupCount < len(seasonOrder) {
				expected := seasonOrder[groupCount]
				v.ForEach(func(_, ep ojson.Result) bool {
					if !ep.IsObject() {
						return true
					}
					epID := xtreamText(ep.Get("id"))
					ext := sanitizeXtreamContainerExt(xtreamText(ep.Get("container_extension")))
					direct := xtreamText(ep.Get("direct_source"))
					if resolveXtreamVODPlayURL(portalHost, direct, seriesPrefix, epID, ext) == "" {
						return true
					}
					if sNum, ok := parseXtreamSeasonNumber(ep.Get("season")); ok && sNum != expected {
						if _, inMeta := seasonMetaByNum[sNum]; inMeta {
							orderConsistent = false
							return false
						}
					}
					return true
				})
			}
			groupCount++
			return true
		})
		useSeasonOrder := groupCount > 0 && len(seasonOrder) == groupCount && orderConsistent
		groupIdx := 0
		episodesNode.ForEach(func(_, v ojson.Result) bool {
			if v.IsObject() && (v.Get("id").Exists() || v.Get("direct_source").Exists()) {
				return appendEpisode(1, true, v) // Flat episode arrays default to the first season.
			}
			if !isSeasonGroup(v) {
				return true
			}
			seasonNum := groupIdx + 1
			if useSeasonOrder {
				seasonNum = seasonOrder[groupIdx]
			}
			groupIdx++
			return appendSeasonEpisodes(seasonNum, true, v)
		})
	}

	if entriesLeft < 0 || bytesLeft < 0 {
		return nil, tooLarge()
	}

	seasonNums := make([]int, 0, len(seasonsMap))
	for sNum := range seasonsMap {
		seasonNums = append(seasonNums, sNum)
	}
	slices.Sort(seasonNums)

	seasons := make([]SeriesSeason, 0, len(seasonNums))
	for _, sNum := range seasonNums {
		eps := seasonsMap[sNum]
		slices.SortFunc(eps, func(a, b SeriesEpisode) int {
			if c := cmp.Compare(a.EpisodeNum, b.EpisodeNum); c != 0 {
				return c
			}
			if c := cmp.Compare(a.ID, b.ID); c != 0 {
				return c
			}
			return cmp.Compare(a.Title, b.Title)
		})
		meta := seasonMetaByNum[sNum]
		seasons = append(seasons, SeriesSeason{
			SeasonNumber: sNum,
			Name:         meta.name,
			Cover:        firstNonEmptyXtream(meta.cover, series.Cover),
			Episodes:     eps,
		})
	}

	return &SeriesInfoResult{
		Series:  series,
		Seasons: seasons,
	}, nil
}

// parseXtreamSeasonNumber parses an explicit non-negative Xtream season number
// (including season 0 for "Specials"). Missing, non-numeric, or negative values
// report ok=false so callers can fall back cleanly.
func parseXtreamSeasonNumber(value ojson.Result) (int, bool) {
	raw := strings.TrimSpace(value.Raw)
	if value.Type != ojson.Number {
		raw = xtreamText(value)
	}
	if raw == "" {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// xtreamPanelMediaScope builds a playback identity scope for one Xtream panel
// account: the canonical origin, the normalized panel base path, and a hash of
// the username. Media IDs built from it never collide across two panels hosted
// on different paths of the same origin or across accounts, while a password
// rotation (same username) keeps the same resume checkpoints. The username is
// hashed so the identity never carries the account name in clear text.
func xtreamPanelMediaScope(base, username string) string {
	origin := CanonicalOrigin(base)
	if origin == "" {
		return ""
	}
	path := ""
	if u, err := url.Parse(strings.TrimSpace(base)); err == nil && u != nil {
		path = strings.TrimRight(u.EscapedPath(), "/")
	}
	scope := origin + path
	if user := strings.TrimSpace(username); user != "" {
		sum := sha256.Sum256([]byte(user))
		scope += "#" + hex.EncodeToString(sum[:6])
	}
	return scope
}

func xtreamMediaID(kind, scope, streamID string) string {
	if scope == "" || streamID == "" {
		return ""
	}
	return kind + ":" + scope + ":" + streamID
}

// XtreamPlaybackMediaIDs returns the current media ID and an optional
// origin-only resume key for an Xtream VOD or episode snapshot.
func XtreamPlaybackMediaIDs(ch model.Channel) (current, legacy string) {
	current = ch.MediaID()
	kind, _, _ := strings.Cut(current, ":")
	if kind != "xtream-vod" && kind != "xtream-series" {
		return current, ""
	}
	base, err := normalizeServerURL(ch[model.KeyXtreamServer])
	if err != nil {
		return current, ""
	}
	streamID := strings.TrimSpace(ch[model.KeyStreamID])
	oldID := xtreamMediaID(kind, CanonicalOrigin(base), streamID)
	if oldID == "" {
		return current, ""
	}
	if current == oldID {
		// Older channel snapshots can be upgraded when they carry the
		// account name, including one materialized from their source config.
		user := strings.TrimSpace(ch[model.KeyXtreamUser])
		if user == "" {
			return current, ""
		}
		current = xtreamMediaID(kind, xtreamPanelMediaScope(base, user), streamID)
	}
	return current, oldID
}

func firstNonEmptyXtream(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func formatXtreamDateValue(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || s == "null" {
		return ""
	}
	if ts, err := strconv.ParseInt(s, 10, 64); err == nil && ts > 0 {
		return time.Unix(ts, 0).UTC().Format("2006-01-02")
	}
	return s
}

func extractVODYear(values ...string) string {
	for _, v := range values {
		s := strings.TrimSpace(v)
		if len(s) >= 4 {
			if y, err := strconv.Atoi(s[:4]); err == nil && y >= 1900 && y <= 2100 {
				return s[:4]
			}
		}
	}
	return ""
}

const maxPanelDurationSec = int64(math.MaxInt64 / int64(time.Second))

func parseDurationSeconds(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	parts := strings.Split(s, ":")
	if len(parts) != 2 && len(parts) != 3 {
		return 0
	}
	var total int64
	for i, part := range parts {
		unit := [...]int64{1, 60, 3600}[len(parts)-1-i]
		value, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err != nil || value < 0 || value > (maxPanelDurationSec-total)/unit {
			return 0
		}
		total += value * unit
	}
	return total
}

func approxSeriesItemBytes(s SeriesItem) int64 {
	return 160 + int64(len(s.SeriesID)+len(s.Name)+len(s.Cover)+len(s.Plot)+len(s.Cast)+len(s.Genre)+len(s.ReleaseDate)+len(s.Rating)+len(s.CategoryName)+len(s.StalkerPortal)+len(s.StalkerMAC)+len(s.StalkerCmd))
}
