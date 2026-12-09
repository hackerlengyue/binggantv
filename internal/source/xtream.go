package source

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	stdjson "encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"
	"unicode"
	"unicode/utf8"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"

	"binggantv/internal/model"
	"binggantv/internal/netx"
	"binggantv/internal/parser/m3u"
)

const (
	// KeyCatchupDays is the standard M3U/IPTV channel metadata key carrying the
	// positive catch-up / TV archive retention window in days (e.g. Xtream
	// tv_archive_duration).
	KeyCatchupDays = "catchup-days"
	// maxCatalogEntries caps the number of JSON catalog entries decoded from an
	// Xtream or Stalker live channel response so huge feeds cannot exhaust memory.
	maxCatalogEntries = 200_000
	// maxCatalogParsedBytes caps cumulative wire and retained channel bytes during
	// streaming catalog decoding for Xtream and Stalker live refreshes.
	maxCatalogParsedBytes int64 = 128 << 20
)

// XtreamClient talks to Xtream Codes panels via player_api.php (live TV only, per APTV spec).
type XtreamClient struct {
	ServerURL string
	Username  string
	Password  string
	Headers   map[string]string
	Client    *http.Client
	// OutputFormat overrides the live stream extension ("ts" or "m3u8"). It is
	// populated from the config's "outputFormat" metadata; empty falls back to
	// APTV's default of .ts whenever the panel allows it.
	OutputFormat string

	guardedCache guardedClientCache
}

// CloseIdleConnections releases any idle connections held by the client's
// cached dial-guarded HTTP transport.
func (x *XtreamClient) CloseIdleConnections() {
	if x == nil {
		return
	}
	x.guardedCache.closeIdle()
}

// XtreamReason is the fine-grained cause carried by XtreamError, mirroring
// APTV's XtreamConfigError.Reason (see the APTV spec, Ch. 14.2). Stage and the
// legacy model.ErrorKind remain authoritative for existing callers; Reason only
// adds diagnosis, so both error APIs stay backward compatible.
type XtreamReason string

const (
	// XtreamReasonOffline means the server refused the connection.
	XtreamReasonOffline XtreamReason = "offline"
	// XtreamReasonTimeout means a request deadline elapsed.
	XtreamReasonTimeout XtreamReason = "timeout"
	// XtreamReasonConnectionLost means the connection dropped mid-request.
	XtreamReasonConnectionLost XtreamReason = "connectionLost"
	// XtreamReasonUnreachable means the host or network cannot be reached.
	XtreamReasonUnreachable XtreamReason = "unreachable"
	// XtreamReasonSecureConnection means the TLS handshake or certificate failed.
	XtreamReasonSecureConnection XtreamReason = "secureConnection"
	// XtreamReasonRequestFailed covers other transport failures.
	XtreamReasonRequestFailed XtreamReason = "requestFailed"
	// XtreamReasonEmptyResponse means the portal returned an empty body.
	XtreamReasonEmptyResponse XtreamReason = "emptyResponse"
	// XtreamReasonInvalidJSON means the portal body is not valid JSON.
	XtreamReasonInvalidJSON XtreamReason = "invalidJSON"
	// XtreamReasonIncompatibleData means the JSON shape is not a live playlist.
	XtreamReasonIncompatibleData XtreamReason = "incompatibleData"
	// XtreamReasonNoLiveChannels means the account returned zero live channels.
	XtreamReasonNoLiveChannels XtreamReason = "noLiveChannels"
	// XtreamReasonAuthFailed means the portal rejected the request's credentials.
	XtreamReasonAuthFailed XtreamReason = "authFailed"
	// XtreamReasonInvalidCredentials means the username and password were rejected.
	XtreamReasonInvalidCredentials XtreamReason = "invalidCredentials"
	// XtreamReasonAccountExpired means the subscription expired.
	XtreamReasonAccountExpired XtreamReason = "accountExpired"
	// XtreamReasonAccountDisabled means the account is banned or disabled.
	XtreamReasonAccountDisabled XtreamReason = "accountDisabled"
	// XtreamReasonInvalidURL means the configured server address is unusable.
	XtreamReasonInvalidURL XtreamReason = "invalidURL"
	// XtreamReasonHTTPStatus means the portal returned a non-success status.
	XtreamReasonHTTPStatus XtreamReason = "httpStatus"
)

// XtreamError is the Stage + Reason error returned by Xtream portals. It embeds
// the legacy *model.SourceError so errors.As(err, &sourceErr) keeps working for
// callers that only understand Kind and Stage.
type XtreamError struct {
	*model.SourceError
	Reason XtreamReason
}

// Error keeps the legacy message text (the SourceError wording).
func (e *XtreamError) Error() string {
	if e == nil || e.SourceError == nil {
		return ""
	}
	return e.SourceError.Error()
}

// Unwrap exposes the legacy SourceError, whose own Unwrap reaches the transport
// error. This keeps errors.As/errors.Is chains unchanged.
func (e *XtreamError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.SourceError
}

func newXtreamError(kind model.ErrorKind, stage string, reason XtreamReason, detail string, err error) *XtreamError {
	if reason == XtreamReasonTimeout {
		detail = "Xtream 请求或下载超时"
	}
	return &XtreamError{
		SourceError: &model.SourceError{Kind: kind, Stage: stage, Detail: detail, Err: err},
		Reason:      reason,
	}
}

func newXtreamDetailError(kind model.ErrorKind, stage string, reason XtreamReason, detail string) *XtreamError {
	return newXtreamError(kind, stage, reason, detail, nil)
}

func newXtreamStatusError(stage string, statusCode int) *XtreamError {
	kind := model.ErrKindHTTPStatus
	reason := XtreamReasonHTTPStatus
	if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
		kind = model.ErrKindAuth
		reason = XtreamReasonAuthFailed
	}
	return &XtreamError{
		SourceError: &model.SourceError{Kind: kind, Stage: stage, StatusCode: statusCode},
		Reason:      reason,
	}
}

// classifyXtreamTransportError maps a transport failure to APTV's Reason enum.
func classifyXtreamTransportError(err error) XtreamReason {
	if err == nil {
		return XtreamReasonRequestFailed
	}
	if errors.Is(err, context.DeadlineExceeded) || netx.MatchesSocketError(err, syscall.ETIMEDOUT) {
		return XtreamReasonTimeout
	}
	if errors.Is(err, context.Canceled) {
		return XtreamReasonRequestFailed
	}
	if netx.MatchesSocketError(err, syscall.ECONNREFUSED) {
		return XtreamReasonOffline
	}
	if netx.MatchesSocketError(err, syscall.ENETUNREACH) || netx.MatchesSocketError(err, syscall.EHOSTUNREACH) {
		return XtreamReasonUnreachable
	}
	if netx.MatchesSocketError(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		netx.MatchesSocketError(err, syscall.ECONNABORTED) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return XtreamReasonConnectionLost
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.IsTimeout {
			return XtreamReasonTimeout
		}
		return XtreamReasonUnreachable
	}
	var certVerifyErr *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var invalidCert x509.CertificateInvalidError
	var systemRootsErr x509.SystemRootsError
	var recordHeaderErr tls.RecordHeaderError
	if errors.As(err, &certVerifyErr) || errors.As(err, &unknownAuthority) ||
		errors.As(err, &hostnameErr) || errors.As(err, &invalidCert) ||
		errors.As(err, &systemRootsErr) || errors.As(err, &recordHeaderErr) {
		return XtreamReasonSecureConnection
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return XtreamReasonTimeout
	}
	return XtreamReasonRequestFailed
}

// isXtreamAuthRejected reports whether a panel's user_info.auth value denies
// the account. Panels encode the flag as a number, a string number, a bool, or
// a string bool ("true"/"false", any case); only the truthy spellings pass.
func isXtreamAuthRejected(auth ojson.Result) bool {
	authText := strings.TrimSpace(auth.String())
	return auth.Exists() && auth.Int() == 0 && authText != "1" && !strings.EqualFold(authText, "true")
}

// FetchLive authenticates, fetches live categories and live streams using lenient ojson parsing.
func (x *XtreamClient) FetchLive(ctx context.Context) (*model.PlaylistResult, error) {
	ctx, cancel := playlistDownloadContext(ctx)
	defer cancel()
	base, err := normalizeServerURL(x.ServerURL)
	if err != nil {
		return nil, newXtreamError(model.ErrKindValidation, "account", XtreamReasonInvalidURL, "Xtream 服务地址格式不正确", err)
	}
	if strings.TrimSpace(x.Username) == "" || strings.TrimSpace(x.Password) == "" {
		return nil, newXtreamDetailError(model.ErrKindValidation, "account", XtreamReasonInvalidCredentials, "请填写 Xtream 用户名和密码")
	}

	// Stage 1: Account authentication & server info.
	accRaw, err := x.getAPI(ctx, base, "", "account")
	if err != nil {
		return nil, err
	}
	if !stdjson.Valid(accRaw) {
		return nil, newXtreamDetailError(model.ErrKindInvalidContent, "account", XtreamReasonInvalidJSON, "Xtream 账号接口返回无效 JSON")
	}
	accDoc := ojson.ParseBytes(accRaw)
	if !accDoc.IsObject() {
		return nil, newXtreamDetailError(model.ErrKindInvalidContent, "account", XtreamReasonInvalidJSON, "Xtream 账号接口返回非 JSON 对象")
	}
	userInfo := accDoc.Get("user_info")
	if !userInfo.IsObject() {
		return nil, newXtreamDetailError(model.ErrKindAuth, "account", XtreamReasonAuthFailed, "Xtream 认证失败：缺少 user_info")
	}
	if isXtreamAuthRejected(userInfo.Get("auth")) {
		return nil, newXtreamDetailError(model.ErrKindAuth, "account", XtreamReasonInvalidCredentials, "")
	}
	status := strings.ToLower(strings.TrimSpace(userInfo.Get("status").String()))
	switch status {
	case "expired":
		return nil, newXtreamDetailError(model.ErrKindExpired, "account", XtreamReasonAccountExpired, "")
	case "banned", "disabled":
		return nil, newXtreamDetailError(model.ErrKindDisabled, "account", XtreamReasonAccountDisabled, "")
	}

	expDate := formatXtreamExpDate(xtreamText(userInfo.Get("exp_date")))
	serverInfo := accDoc.Get("server_info")
	streamBase := resolveXtreamStreamBase(base, serverInfo)
	catchupZone := xtreamCatchupZone(serverInfo)
	outputExt := pickXtreamOutputExt(userInfo.Get("allowed_output_formats"), x.OutputFormat)

	// Stage 2: Live categories.
	catRaw, err := x.getAPI(ctx, base, "get_live_categories", "categories")
	if err != nil {
		return nil, err
	}
	catRaw = bytes.TrimSpace(catRaw)
	if len(catRaw) > 0 && !stdjson.Valid(catRaw) {
		return nil, newXtreamDetailError(model.ErrKindInvalidContent, "categories", XtreamReasonInvalidJSON, "Xtream 分类接口返回无效 JSON")
	}
	catMap := make(map[string]string)
	catOrder := make([]string, 0, 32)
	catSeen := make(map[string]struct{})
	catDoc := ojson.ParseBytes(catRaw)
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

	// Stage 3: Live streams (stream-decoded incrementally with strict bounds and truncation checks).
	streamsResp, err := x.openAPI(ctx, base, "get_live_streams", "channels")
	if err != nil {
		return nil, err
	}
	defer func() { _ = streamsResp.Body.Close() }()

	// A public portal must never be able to pivot media URLs at internal hosts, either through
	// server_info.url or through per-stream direct_source entries.
	portalHost := ""
	if baseURL, parseErr := url.Parse(base); parseErr == nil {
		portalHost = baseURL.Hostname()
	}
	// Relative stream_icon artwork belongs to the final endpoint that served the
	// catalog after following allowed redirects: server_info.url may name a
	// different media host and always drops the panel's subpath, while a
	// redirected API endpoint such as /v2/catalog/player_api.php serves
	// "logos/one.png" under /v2/catalog/. Credentials/query/fragment are stripped.
	logoBase := xtreamResponseLogoBase(streamsResp, base+"/player_api.php")
	channels, usedCats, err := x.decodeLiveStreamsWithZone(streamsResp.Body, streamBase, logoBase, outputExt, catMap, maxCatalogEntries, maxCatalogParsedBytes, catchupZone, portalHost)
	if err != nil {
		return nil, err
	}

	if len(channels) == 0 {
		return nil, newXtreamDetailError(model.ErrKindZeroChannels, "channels", XtreamReasonNoLiveChannels, "")
	}

	// Preserve panel category ordering, appending any unmapped group.
	finalCats := make([]string, 0, len(usedCats))
	added := make(map[string]struct{}, len(usedCats))
	for _, cname := range catOrder {
		if _, ok := usedCats[cname]; ok {
			finalCats = append(finalCats, cname)
			added[cname] = struct{}{}
		}
	}
	for _, ch := range channels {
		g := ch.Group()
		if _, ok := added[g]; !ok {
			added[g] = struct{}{}
			finalCats = append(finalCats, g)
		}
	}

	// Standard Xtream XMLTV EPG URL.
	epgURL := fmt.Sprintf("%s/xmltv.php?username=%s&password=%s",
		base, url.QueryEscape(x.Username), url.QueryEscape(x.Password))

	meta := map[string]string{
		"status":          status,
		"max_connections": xtreamText(userInfo.Get("max_connections")),
	}
	if panelTZ := xtreamPanelTimezone(catchupZone); panelTZ != "" {
		meta[XtreamTimezoneMetaKey] = panelTZ
	}

	return &model.PlaylistResult{
		Channels:   channels,
		Categories: finalCats,
		URLTvgs:    []string{epgURL},
		ExpDate:    expDate,
		ExtraInfo:  xtreamText(userInfo.Get("message")),
		MetaData:   meta,
	}, nil
}

// XtreamEPGItem represents one simple EPG entry returned by get_simple_data_table.
type XtreamEPGItem struct {
	ID             string
	Title          string
	Start          string
	End            string
	StartTimestamp int64
	StopTimestamp  int64
}

// FetchSimpleEPG fetches short EPG listings for a given stream_id (base64-decoded via moego/base64).
func (x *XtreamClient) FetchSimpleEPG(ctx context.Context, streamID string) ([]XtreamEPGItem, error) {
	base, err := normalizeServerURL(x.ServerURL)
	if err != nil {
		return nil, newXtreamError(model.ErrKindValidation, "epg", XtreamReasonInvalidURL, "", err)
	}
	raw, err := x.getAPI(ctx, base, "get_simple_data_table&stream_id="+url.QueryEscape(streamID), "epg")
	if err != nil {
		return nil, err
	}
	if !stdjson.Valid(raw) {
		return nil, newXtreamDetailError(model.ErrKindInvalidContent, "epg", XtreamReasonInvalidJSON, "Xtream EPG 接口返回无效 JSON")
	}
	doc := ojson.ParseBytes(raw)
	listingsDoc := doc.Get("epg_listings")
	if !listingsDoc.IsArray() {
		return []XtreamEPGItem{}, nil
	}
	listings := listingsDoc.Array()
	out := make([]XtreamEPGItem, 0, len(listings))
	for _, item := range listings {
		title := decodeXtreamEPGTitle(xtreamText(item.Get("title")))
		out = append(out, XtreamEPGItem{
			ID:             xtreamText(item.Get("id")),
			Title:          title,
			Start:          xtreamText(item.Get("start")),
			End:            xtreamText(item.Get("end")),
			StartTimestamp: xtreamInteger(item.Get("start_timestamp")),
			StopTimestamp:  xtreamInteger(item.Get("stop_timestamp")),
		})
	}
	return out, nil
}

// decodeXtreamEPGTitle decodes a panel's Base64 EPG title. Panels emit padded
// and unpadded standard Base64, and URL-safe Base64 whose "-" and "_" alphabet
// must not be mistaken for plain text. Standard padding is a transport detail,
// not a different payload; a title that decodes to non-printable bytes keeps
// its original text.
func decodeXtreamEPGTitle(title string) string {
	for _, encoding := range [...]*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if decoded, err := encoding.DecodeString(title); err == nil && isPrintableXtreamTitle(decoded) {
			return string(decoded)
		}
	}
	return title
}

func isPrintableXtreamTitle(raw []byte) bool {
	if len(bytes.TrimSpace(raw)) == 0 || !utf8.Valid(raw) {
		return false
	}
	for len(raw) > 0 {
		r, size := utf8.DecodeRune(raw)
		if !unicode.IsPrint(r) && !unicode.IsSpace(r) {
			return false
		}
		raw = raw[size:]
	}
	return true
}

func (x *XtreamClient) openAPI(ctx context.Context, base, action, stage string) (*http.Response, error) {
	catalog := stage != "epg"
	endpoint := fmt.Sprintf("%s/player_api.php?username=%s&password=%s",
		base, url.QueryEscape(x.Username), url.QueryEscape(x.Password))
	if action != "" {
		endpoint += "&action=" + action
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, newXtreamError(model.ErrKindValidation, stage, XtreamReasonInvalidURL, "", scrubURLError(err))
	}
	ApplyHeaders(req, x.Headers, "")
	requestCompleteResponse(req)

	client := x.guardedCache.clientFor(x.Client, req.URL.Hostname())
	resp, err := doSourceRequest(client, req, catalog)
	if err != nil {
		// Never surface the panel_api URL (username/password) through *url.Error.
		return nil, newXtreamError(model.ErrKindNetwork, stage, classifyXtreamTransportError(err), "", scrubURLError(err))
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		_ = resp.Body.Close()
		return nil, newXtreamStatusError(stage, resp.StatusCode)
	}
	// Only accept 200 OK for API JSON calls: 206 Partial Content or 204 No Content
	// would carry a truncated or empty body that must never overwrite the catalog.
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, newXtreamStatusError(stage, resp.StatusCode)
	}
	if err := CheckCompleteResponseBody(resp); err != nil {
		_ = resp.Body.Close()
		return nil, newXtreamError(model.ErrKindInvalidContent, stage, XtreamReasonIncompatibleData, err.Error(), err)
	}
	if err := netx.DecodeGzipResponse(resp); err != nil {
		_ = resp.Body.Close()
		return nil, newXtreamError(model.ErrKindNetwork, stage, classifyXtreamTransportError(err), "", scrubURLError(err))
	}
	return resp, nil
}

func (x *XtreamClient) getAPI(ctx context.Context, base, action, stage string) ([]byte, error) {
	raw, _, err := x.getAPIWithLogoBase(ctx, base, action, stage)
	return raw, err
}

func (x *XtreamClient) getAPIWithLogoBase(ctx context.Context, base, action, stage string) ([]byte, string, error) {
	resp, err := x.openAPI(ctx, base, action, stage)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()

	logoBase := xtreamResponseLogoBase(resp, base+"/player_api.php")
	raw, err := readLimitedStrict(resp.Body, maxPlaylistBytes)
	if err != nil {
		reason := XtreamReasonConnectionLost
		if errors.Is(err, errPlaylistTooLarge) {
			reason = XtreamReasonIncompatibleData
		} else if isDownloadTimeout(err) {
			reason = XtreamReasonTimeout
		}
		return nil, "", newXtreamError(model.ErrKindNetwork, stage, reason, "", scrubURLError(err))
	}
	raw = stripUTF8BOM(raw)
	if len(raw) == 0 && stage != "categories" {
		return nil, "", newXtreamDetailError(model.ErrKindInvalidContent, stage, XtreamReasonEmptyResponse, "Xtream 接口返回空响应")
	}
	return raw, logoBase, nil
}

// xtreamResponseLogoBase returns the sanitized final request URL from an Xtream
// API response for resolving relative artwork paths. Query strings (carrying
// username/password/action parameters), fragments, and userinfo are stripped so
// credentials can never leak into stored artwork metadata. Falls back to the
// sanitized configured endpoint when the response lacks a valid HTTP(S) URL.
func xtreamResponseLogoBase(resp *http.Response, fallback string) string {
	if resp == nil || resp.Request == nil || resp.Request.URL == nil {
		return fallback
	}
	u := *resp.Request.URL
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if u.Opaque != "" || (scheme != "http" && scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return fallback
	}
	u.Scheme = scheme
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	sanitized := u.String()
	if _, ok := portalLogoBaseURL(sanitized); !ok {
		return fallback
	}
	return sanitized
}

// xtreamDirectSourcePivotsPortal rejects direct URLs on restricted hosts other
// than the configured portal, while allowing LAN portals to serve their own media.
func xtreamDirectSourcePivotsPortal(portalHost, direct string) bool {
	if strings.Contains(direct, "\\") {
		return true
	}
	u, err := url.Parse(direct)
	if err != nil {
		return true
	}
	host := u.Hostname()
	return isRestrictedPortalMediaHost(host) &&
		!sameHostName(normalizePortalMediaHost(host), normalizePortalMediaHost(portalHost)) &&
		!sameLinkLocalMediaHost(host, portalHost)
}

// resolvePortalLogoURL normalizes portal-supplied artwork. An absolute HTTP(S)
// image URL passes through; a relative reference resolves against the portal's
// HTTP(S) base, treating a scheme-less portal address as HTTP. Local paths,
// other schemes, and control/backslash-laden values are dropped so a provider
// response can never smuggle a file or script URI into a channel. Embedded
// portal credentials are never inherited into the resolved artwork URL.
func resolvePortalLogoURL(baseRaw, rawLogo string) string {
	logo := strings.TrimSpace(rawLogo)
	if logo == "" || strings.ContainsRune(logo, '\\') || strings.IndexFunc(logo, unicode.IsControl) >= 0 {
		return ""
	}
	if m3u.IsValidHTTPURL(logo) {
		return logo
	}
	base, ok := portalLogoBaseURL(baseRaw)
	return resolvePortalLogoURLWithBase(base, ok, logo)
}

// resolvePortalLogoURLWithBase resolves rawLogo against a pre-parsed portalLogoBaseURL
// so catalog loops do not re-parse the same base URL for every item.
func resolvePortalLogoURLWithBase(base *url.URL, hasBase bool, rawLogo string) string {
	logo := strings.TrimSpace(rawLogo)
	if logo == "" || strings.ContainsRune(logo, '\\') || strings.IndexFunc(logo, unicode.IsControl) >= 0 {
		return ""
	}
	if m3u.IsValidHTTPURL(logo) {
		return logo
	}
	ref, err := url.Parse(logo)
	if err != nil || ref.IsAbs() {
		return ""
	}
	if !hasBase || base == nil {
		return ""
	}
	resolved := base.ResolveReference(ref).String()
	if !m3u.IsValidHTTPURL(resolved) || strings.ContainsRune(resolved, '\\') ||
		strings.IndexFunc(resolved, unicode.IsControl) >= 0 {
		return ""
	}
	return resolved
}

func newCatalogJSONDecoder(r io.Reader) *jsontext.Decoder {
	return jsontext.NewDecoder(r, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
}

func readCatalogTextField(dec *jsontext.Decoder) (string, error) {
	switch dec.PeekKind() {
	case '"':
		tok, err := dec.ReadToken()
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(tok.String()), nil
	case '0':
		tok, err := dec.ReadToken()
		if err != nil {
			return "", err
		}
		raw := strings.TrimSpace(tok.String())
		if !strings.ContainsAny(raw, ".eE") {
			return raw, nil
		}
		if f, fErr := tok.Float(); fErr == nil {
			return strconv.FormatFloat(f, 'f', -1, 64), nil
		}
		return raw, nil
	default:
		return "", dec.SkipValue()
	}
}

func readCatalogPositiveIntField(dec *jsontext.Decoder) (int64, error) {
	switch dec.PeekKind() {
	case '0':
		tok, err := dec.ReadToken()
		if err != nil {
			return 0, err
		}
		if n, err := tok.Int(); err == nil {
			if n > 0 {
				return n, nil
			}
			return 0, nil
		}
		if f, err := tok.Float(); err == nil {
			// float64(math.MaxInt64) rounds up to 2^63 (9223372036854775808.0), which
			// overflows int64(f) to math.MinInt64 on amd64. Require strict < 2^63.
			if f > 0 && !math.IsNaN(f) && !math.IsInf(f, 0) && f < math.Ldexp(1, 63) && math.Trunc(f) == f {
				return int64(f), nil
			}
		}
		return 0, nil
	case '"':
		tok, err := dec.ReadToken()
		if err != nil {
			return 0, err
		}
		s := strings.TrimSpace(tok.String())
		if s == "" {
			return 0, nil
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
			return n, nil
		}
		return 0, nil
	default:
		return 0, dec.SkipValue()
	}
}

func readCatalogArchiveField(dec *jsontext.Decoder) (bool, error) {
	switch dec.PeekKind() {
	case 't':
		_, err := dec.ReadToken()
		return true, err
	case 'f', 'n':
		_, err := dec.ReadToken()
		return false, err
	case '0':
		tok, err := dec.ReadToken()
		if err != nil {
			return false, err
		}
		if n, err := tok.Int(); err == nil {
			return n > 0, nil
		}
		if f, err := tok.Float(); err == nil {
			return !math.IsNaN(f) && f >= 1, nil
		}
		return false, nil
	case '"':
		tok, err := dec.ReadToken()
		if err != nil {
			return false, err
		}
		s := strings.TrimSpace(tok.String())
		if s == "" {
			return false, nil
		}
		if b, err := strconv.ParseBool(s); err == nil {
			return b, nil
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n > 0, nil
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return int64(f) > 0, nil
		}
		return false, nil
	default:
		return false, dec.SkipValue()
	}
}

func readCatalogIntField(dec *jsontext.Decoder) (int64, error) {
	switch dec.PeekKind() {
	case '"', '0':
		tok, err := dec.ReadToken()
		if err != nil {
			return 0, err
		}
		raw := strings.TrimSpace(tok.String())
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return 0, nil
		}
		return n, nil
	default:
		return 0, dec.SkipValue()
	}
}

// portalLogoBaseURL parses a configured portal address or final HTTP response
// URL as the HTTP(S) base used to resolve relative artwork. Scheme-less portal
// addresses (for example "portal.example/c/") are treated as HTTP, a bare IPv6
// address is bracketed, credentials/query/fragment are stripped so relative
// artwork can never inherit userinfo or API query parameters, and the exact
// escaped path (including consecutive slashes like "/v2/catalog//") is preserved
// for RFC 3986 ResolveReference resolution.
func portalLogoBaseURL(baseRaw string) (*url.URL, bool) {
	u, err := parseHTTPServerURL(baseRaw)
	if err != nil {
		return nil, false
	}
	base := *u
	base.User = nil
	base.RawQuery = ""
	base.ForceQuery = false
	base.Fragment = ""
	base.RawFragment = ""
	return &base, true
}

// decodeLiveStreamsWithZone incrementally decodes a get_live_streams JSON array while enforcing
// strict entry-count, cumulative parsed-byte, and clean closing-token / EOF bounds.
// streamBase builds the playable stream and catch-up URLs, logoBase resolves
// relative stream_icon artwork (normally the catalog player_api.php address),
// and portalHost identifies the configured portal for the direct_source guard.
func (x *XtreamClient) decodeLiveStreamsWithZone(
	r io.Reader,
	streamBase, logoBase, outputExt string,
	catMap map[string]string,
	maxEntries int,
	maxBytes int64,
	catchupZone string,
	portalHost string,
) ([]model.Channel, map[string]struct{}, error) {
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
			return newXtreamError(model.ErrKindInvalidContent, "channels", XtreamReasonIncompatibleData, "Xtream 频道列表体积超过上限", errPlaylistTooLarge)
		}
		if lr.err != nil {
			// The response body may fail with a wrapped *url.Error that still
			// names the player_api.php account URL; scrub before attaching.
			return newXtreamError(model.ErrKindNetwork, "channels", classifyXtreamTransportError(lr.err), "", scrubURLError(lr.err))
		}
		return newXtreamError(model.ErrKindInvalidContent, "channels", XtreamReasonInvalidJSON, fallbackDetail, parseErr)
	}

	tok, err := dec.ReadToken()
	if err != nil {
		if errors.Is(err, io.EOF) && lr.err == nil && !lr.exceeded {
			return nil, nil, newXtreamDetailError(model.ErrKindInvalidContent, "channels", XtreamReasonEmptyResponse, "Xtream 接口返回空响应")
		}
		return nil, nil, classifyErr(err, "Xtream 频道接口返回无效 JSON")
	}
	if tok.Kind() != '[' {
		return nil, nil, newXtreamDetailError(model.ErrKindInvalidContent, "channels", XtreamReasonIncompatibleData, "Xtream 频道接口返回格式无效")
	}

	var channels []model.Channel
	usedCats := make(map[string]struct{})
	entryCount := 0
	var parsedBytes int64
	livePrefix := streamBase + "/live/" + url.PathEscape(x.Username) + "/" + url.PathEscape(x.Password) + "/"
	liveSuffix := "." + outputExt
	catchupPrefix := streamBase + "/streaming/timeshift.php?username=" + url.QueryEscape(x.Username) +
		"&password=" + url.QueryEscape(x.Password) + "&stream="
	catchupSuffix := "&start=${(b)yyyy-MM-dd:HH-mm" + catchupZone + "}&duration=${duration_min}"
	parsedLogoBase, hasLogoBase := portalLogoBaseURL(logoBase)

	for dec.PeekKind() != ']' {
		entryCount++
		if entryCount > maxEntries {
			return nil, nil, newXtreamDetailError(
				model.ErrKindInvalidContent,
				"channels",
				XtreamReasonIncompatibleData,
				fmt.Sprintf("Xtream 频道数量超过上限（最大 %d）", maxEntries),
			)
		}
		beforeOff := dec.InputOffset()
		if dec.PeekKind() != '{' {
			if err := dec.SkipValue(); err != nil {
				return nil, nil, classifyErr(err, "Xtream 频道列表 JSON 不完整或格式无效")
			}
			parsedBytes += dec.InputOffset() - beforeOff
			if parsedBytes > maxBytes || lr.exceeded {
				return nil, nil, newXtreamError(model.ErrKindInvalidContent, "channels", XtreamReasonIncompatibleData, "Xtream 频道列表体积超过上限", errPlaylistTooLarge)
			}
			continue
		}
		if _, err := dec.ReadToken(); err != nil { // '{'
			return nil, nil, classifyErr(err, "Xtream 频道列表 JSON 不完整或格式无效")
		}
		var streamID, direct, name, cid, epgID, streamIcon string
		var archiveOn bool
		var archiveDuration int64
		for dec.PeekKind() != '}' {
			keyTok, err := dec.ReadToken()
			if err != nil {
				return nil, nil, classifyErr(err, "Xtream 频道列表 JSON 不完整或格式无效")
			}
			switch keyTok.String() {
			case "stream_id":
				streamID, err = readCatalogTextField(dec)
			case "direct_source":
				direct, err = readCatalogTextField(dec)
			case "name":
				name, err = readCatalogTextField(dec)
			case "category_id":
				cid, err = readCatalogTextField(dec)
			case "epg_channel_id":
				epgID, err = readCatalogTextField(dec)
			case "stream_icon":
				streamIcon, err = readCatalogTextField(dec)
			case "tv_archive":
				archiveOn, err = readCatalogArchiveField(dec)
			case "tv_archive_duration":
				archiveDuration, err = readCatalogPositiveIntField(dec)
			default:
				err = dec.SkipValue()
			}
			if err != nil {
				return nil, nil, classifyErr(err, "Xtream 频道列表 JSON 不完整或格式无效")
			}
		}
		if _, err := dec.ReadToken(); err != nil { // '}'
			return nil, nil, classifyErr(err, "Xtream 频道列表 JSON 不完整或格式无效")
		}
		parsedBytes += dec.InputOffset() - beforeOff
		if parsedBytes > maxBytes || lr.exceeded {
			return nil, nil, newXtreamError(model.ErrKindInvalidContent, "channels", XtreamReasonIncompatibleData, "Xtream 频道列表体积超过上限", errPlaylistTooLarge)
		}

		// Panels commonly report "N/A" (or an empty field) for direct_source; only a
		// well-formed stream URL may replace the URL derived from stream_id.
		playURL := ""
		if m3u.IsSupportedStreamURL(direct) && !xtreamDirectSourcePivotsPortal(portalHost, direct) {
			playURL = direct
		} else if streamID != "" {
			derived := livePrefix + url.PathEscape(streamID) + liveSuffix
			if m3u.IsSupportedStreamURL(derived) {
				playURL = derived
			}
		}
		if playURL == "" {
			// Neither direct_source nor stream_id yields a playable stream.
			continue
		}
		if name == "" {
			name = model.DefaultUntitledChannel
		}
		group := catMap[cid]
		if group == "" {
			group = model.DefaultUncategorizedGroup
		}
		usedCats[group] = struct{}{}

		logo := resolvePortalLogoURLWithBase(parsedLogoBase, hasLogoBase, streamIcon)
		hasCatchup := streamID != "" && archiveOn

		// The primary fields plus the channel key use six entries. Catch-up
		// routes with guide metadata can exceed one map group.
		size := 8
		if hasCatchup && (epgID != "" || logo != "") {
			size = 10
		}
		ch := make(model.Channel, size)
		ch[model.KeyName] = name
		ch[model.KeyURL] = playURL
		ch[model.KeyGroupTitle] = group
		ch[model.KeyStreamID] = streamID
		// APTV Ch. 4.6 uses the display name for EPG name matching, while
		// epg_channel_id is the Xtream-side identifier.
		ch[model.KeyTvgName] = name
		if epgID != "" {
			ch[model.KeyTvgID] = epgID
		}
		if logo != "" {
			ch[model.KeyTvgLogo] = logo
		}
		if hasCatchup {
			ch[model.KeyCatchup] = "xtream"
			ch[model.KeyCatchupSource] = catchupPrefix + url.QueryEscape(streamID) + catchupSuffix
			if archiveDuration > 0 {
				ch[KeyCatchupDays] = strconv.FormatInt(archiveDuration, 10)
			}
		}
		ch.EnsureKey()
		parsedBytes += approxChannelBytes(ch)
		if parsedBytes > maxBytes {
			return nil, nil, newXtreamError(model.ErrKindInvalidContent, "channels", XtreamReasonIncompatibleData, "Xtream 频道列表体积超过上限", errPlaylistTooLarge)
		}
		channels = append(channels, ch)
	}

	endTok, err := dec.ReadToken()
	if err != nil {
		return nil, nil, classifyErr(err, "Xtream 频道列表 JSON 被截断")
	}
	if endTok.Kind() != ']' {
		return nil, nil, newXtreamDetailError(model.ErrKindInvalidContent, "channels", XtreamReasonInvalidJSON, "Xtream 频道列表 JSON 缺少闭合符")
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return nil, nil, classifyErr(err, "Xtream 频道列表包含多余或截断数据")
	}
	if lr.exceeded {
		return nil, nil, newXtreamError(model.ErrKindInvalidContent, "channels", XtreamReasonIncompatibleData, "Xtream 频道列表体积超过上限", errPlaylistTooLarge)
	}
	if lr.err != nil {
		return nil, nil, newXtreamError(model.ErrKindNetwork, "channels", classifyXtreamTransportError(lr.err), "", scrubURLError(lr.err))
	}
	return channels, usedCats, nil
}

type catalogLimitReader struct {
	r        io.Reader
	limit    int64
	read     int64
	exceeded bool
	err      error
}

func (c *catalogLimitReader) Read(p []byte) (int, error) {
	if c.exceeded {
		return 0, errPlaylistTooLarge
	}
	if len(p) == 0 {
		return 0, nil
	}
	rem := c.limit - c.read
	if rem < 0 {
		c.exceeded = true
		return 0, errPlaylistTooLarge
	}
	buf := p
	if int64(len(buf)) > rem+1 {
		buf = p[:rem+1]
	}
	n, err := c.r.Read(buf)
	c.read += int64(n)
	if c.read > c.limit {
		c.exceeded = true
		return 0, errPlaylistTooLarge
	}
	if err != nil && !errors.Is(err, io.EOF) {
		c.err = err
	}
	return n, err
}

func newBOMStrippingReader(r io.Reader) *bufio.Reader {
	br := bufio.NewReaderSize(r, 32<<10)
	if bom, err := br.Peek(3); err == nil && len(bom) == 3 && bom[0] == 0xef && bom[1] == 0xbb && bom[2] == 0xbf {
		_, _ = br.Discard(3)
	}
	return br
}

func stripUTF8BOM(b []byte) []byte {
	return bytes.TrimPrefix(b, []byte{0xef, 0xbb, 0xbf})
}

func approxChannelBytes(ch model.Channel) int64 {
	var total int64 = 128
	for k, v := range ch {
		total += int64(len(k) + len(v))
	}
	return total
}

func wrapBareIPv6(raw string) string {
	host, suffix := raw, ""
	if i := strings.IndexAny(raw, "/?#"); i >= 0 {
		host, suffix = raw[:i], raw[i:]
	}
	if strings.HasPrefix(host, "[") || !strings.Contains(host, ":") {
		return raw
	}
	candidate := host
	if strings.Contains(candidate, "%25") {
		candidate = strings.Replace(candidate, "%25", "%", 1)
	}
	if addr, err := netip.ParseAddr(candidate); err == nil && addr.Is6() {
		return "[" + strings.Replace(addr.String(), "%", "%25", 1) + "]" + suffix
	}
	return raw
}

func normalizeServerURL(raw string) (string, error) {
	origin, path, err := normalizeHTTPServerURL(raw)
	return origin + trimXtreamScriptPath(path), err
}

func parseHTTPServerURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("empty server url")
	}
	if sep := strings.Index(s, "://"); sep >= 0 && strings.IndexAny(s, "/?#") == sep+1 {
		s = s[:sep+3] + wrapBareIPv6(s[sep+3:])
	} else {
		s = "http://" + wrapBareIPv6(s)
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		strings.HasSuffix(u.Host, ":") || (u.Port() != "" && validPortString(u.Port()) == "") ||
		(strings.Contains(u.Hostname(), ":") && !strings.HasPrefix(u.Host, "[")) {
		return nil, fmt.Errorf("invalid server url: %q", redactURLForError(s))
	}
	return u, nil
}

func normalizeHTTPServerURL(raw string) (origin, path string, err error) {
	u, err := parseHTTPServerURL(raw)
	if err != nil {
		return "", "", err
	}
	// Format scheme + host via url.URL.String so RFC 6874 scoped IPv6 zone IDs preserve '%25'.
	return (&url.URL{Scheme: u.Scheme, Host: u.Host}).String(), strings.TrimRight(u.EscapedPath(), "/"), nil
}

func trimXtreamScriptPath(path string) string {
	for _, script := range []string{"/player_api.php", "/get.php", "/xmltv.php"} {
		if len(path) >= len(script) && strings.EqualFold(path[len(path)-len(script):], script) {
			return path[:len(path)-len(script)]
		}
	}
	return path
}

func validPortString(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || s == "null" {
		return ""
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 || n > 65535 {
		return ""
	}
	return strconv.Itoa(n)
}

func resolveXtreamStreamBase(fallbackBase string, serverInfo ojson.Result) string {
	if !serverInfo.IsObject() {
		return fallbackBase
	}
	rawHost := xtreamText(serverInfo.Get("url"))
	if rawHost == "" || strings.ContainsRune(rawHost, '\\') {
		return fallbackBase
	}

	var fbScheme, fbHost, fbPort, fallbackPath string
	if fb, err := url.Parse(fallbackBase); err == nil {
		fbScheme = strings.ToLower(fb.Scheme)
		fbHost = fb.Hostname()
		fbPort = validPortString(fb.Port())
		fallbackPath = strings.TrimRight(fb.EscapedPath(), "/")
	}

	hasExplicitScheme := strings.Contains(rawHost, "://")
	parseTarget := rawHost
	if !hasExplicitScheme {
		parseTarget = "http://" + wrapBareIPv6(rawHost)
	}
	su, err := url.Parse(parseTarget)
	if err != nil || su.Hostname() == "" || su.User != nil || (su.Scheme != "http" && su.Scheme != "https") {
		return fallbackBase
	}

	hostname := su.Hostname()
	normalizedHost := normalizePortalMediaHost(hostname)
	if normalizedHost == "" {
		return fallbackBase
	}
	// server_info.url must not move the media base onto a restricted host (cloud metadata,
	// loopback, LAN) that the configured portal does not already use: a compromised panel
	// would otherwise aim every stream at an internal address. A portal that already lives
	// on the same restricted host (a LAN panel, or an httptest server) keeps working, as does
	// a link-local IPv6 panel whose media base differs only in the interface zone name.
	if isRestrictedPortalMediaHost(hostname) &&
		!sameHostName(normalizedHost, normalizePortalMediaHost(fbHost)) &&
		!sameLinkLocalMediaHost(hostname, fbHost) {
		return fallbackBase
	}
	// When the server advertises the same IPv6 address without a link-local interface zone
	// (the server cannot know the client's OS interface name), retain the configured zone ID.
	if suAddr, errA := netip.ParseAddr(hostname); errA == nil && suAddr.Is6() && suAddr.Zone() == "" {
		if fbAddr, errB := netip.ParseAddr(fbHost); errB == nil && fbAddr.Is6() && fbAddr.Zone() != "" &&
			suAddr.WithZone("") == fbAddr.WithZone("") {
			hostname = suAddr.WithZone(fbAddr.Zone()).String()
		}
	}
	urlPort := validPortString(su.Port())
	// Preserve percent-encoded path characters (e.g. %3F) so appended /live/... or /streaming/...
	// segments remain path components instead of turning into query strings.
	// Distinguish explicit root "/" (e.g. "http://edge.example:80/") from host-only ("edge.example").
	rawEscapedPath := su.EscapedPath()
	hasExplicitPath := rawEscapedPath != ""
	infoPath := trimXtreamScriptPath(strings.TrimRight(rawEscapedPath, "/"))
	urlScheme := ""
	if hasExplicitScheme {
		urlScheme = su.Scheme
	}

	// Scheme precedence: explicit scheme in server_info.url > server_protocol > fallbackBase scheme > http.
	proto := urlScheme
	if proto == "" {
		if sp := strings.ToLower(strings.TrimSpace(serverInfo.Get("server_protocol").String())); sp == "http" || sp == "https" {
			proto = sp
		}
	}
	if proto == "" {
		if fbScheme == "http" || fbScheme == "https" {
			proto = fbScheme
		} else {
			proto = "http"
		}
	}

	// Port precedence: explicit port in server_info.url > matching protocol port in server_info
	// > fallbackBase port when host and scheme match. Never slap HTTP's `port` onto an https URL.
	sameHost := sameHostName(hostname, fbHost)
	hasExplicitURLPort := urlPort != ""
	port := urlPort
	if port == "" {
		if proto == "https" {
			if hp := validPortString(serverInfo.Get("https_port").String()); hp != "" {
				port = hp
			} else if sameHost && fbScheme == "https" && fbPort != "" {
				port = fbPort
			}
		} else {
			if p := validPortString(serverInfo.Get("port").String()); p != "" {
				port = p
			} else if sameHost && fbScheme == "http" && fbPort != "" {
				port = fbPort
			}
		}
	}

	basePath := infoPath
	if !hasExplicitPath {
		basePath = fallbackPath
	}

	var authority string
	// Preserve an explicitly written port inside server_info.url verbatim (including :443 / :80);
	// only elide default ports synthesized from separate port/https_port fields.
	if port != "" && (hasExplicitURLPort || (!(proto == "http" && port == "80") && !(proto == "https" && port == "443"))) {
		authority = net.JoinHostPort(hostname, port)
	} else if strings.Contains(hostname, ":") {
		authority = "[" + hostname + "]"
	} else {
		authority = hostname
	}
	return (&url.URL{Scheme: proto, Host: authority}).String() + basePath
}

// sameLinkLocalMediaHost reports whether two restricted host names are the same link-local
// IPv6 address reached through different interface zones. A panel can legitimately advertise
// its own link-local media address without knowing the client's interface name, so that move
// stays allowed while link-local pivots to an unrelated address remain blocked.
func sameLinkLocalMediaHost(a, b string) bool {
	addrA, errA := netip.ParseAddr(a)
	addrB, errB := netip.ParseAddr(b)
	if errA != nil || errB != nil || !addrA.Is6() || !addrB.Is6() || !addrA.IsLinkLocalUnicast() || !addrB.IsLinkLocalUnicast() {
		return false
	}
	return addrA.WithZone("") == addrB.WithZone("")
}

func sameHostName(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if strings.EqualFold(a, b) {
		return true
	}
	addrA, errA := netip.ParseAddr(a)
	addrB, errB := netip.ParseAddr(b)
	if errA != nil || errB != nil {
		return false
	}
	if addrA.Zone() != "" && addrB.Zone() != "" && addrA.Zone() != addrB.Zone() {
		return false
	}
	return addrA.WithZone("").Unmap() == addrB.WithZone("").Unmap()
}

func normalizePortalMediaHost(host string) string {
	return NormalizeMediaHost(host)
}

func isRestrictedPortalMediaHost(host string) bool {
	return isRestrictedMediaTarget(host)
}

// XtreamOutputFormatMetaKey is the config metadata key that overrides the live
// stream extension. Supported values are "ts" and "m3u8"; anything else keeps
// APTV's default of .ts whenever the panel allows it.
const XtreamOutputFormatMetaKey = "outputFormat"

// XtreamTimezoneMetaKey is the config metadata key carrying the Xtream panel's
// resolved timezone (IANA zone name, fixed offset like "+08:00", or "UTC").
const XtreamTimezoneMetaKey = "timezone"

func xtreamPanelTimezone(catchupZone string) string {
	catchupZone = strings.TrimSpace(catchupZone)
	if strings.EqualFold(catchupZone, ":utc") {
		return "UTC"
	}
	if tz, ok := strings.CutPrefix(catchupZone, "|"); ok {
		return strings.TrimSpace(tz)
	}
	return ""
}

// xtreamOutputFormatFromConfig reads the optional outputFormat override.
func xtreamOutputFormatFromConfig(cfg *model.Config) string {
	if cfg == nil || cfg.MetaData == nil {
		return ""
	}
	return strings.TrimSpace(cfg.MetaData[XtreamOutputFormatMetaKey])
}

// pickXtreamOutputExt chooses the live stream extension. APTV Ch. 4.6 defaults
// to .ts whenever the panel allows it; an explicit config-level outputFormat
// override ("ts" or "m3u8") always wins.
func pickXtreamOutputExt(formats ojson.Result, override string) string {
	if ext := normalizeXtreamOutputExt(override); ext != "" {
		return ext
	}
	hasTS, hasM3U8 := false, false
	for _, f := range formats.Array() {
		switch normalizeXtreamOutputExt(xtreamText(f)) {
		case "ts":
			hasTS = true
		case "m3u8":
			hasM3U8 = true
		}
	}
	if hasTS || !hasM3U8 {
		return "ts"
	}
	return "m3u8"
}

func normalizeXtreamOutputExt(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "hls", "m3u8", ".m3u8":
		return "m3u8"
	case "mpegts", "ts", ".ts":
		return "ts"
	}
	return ""
}

// xtreamCatchupZoneName accepts the subset of IANA timezone names that is safe
// to embed verbatim in a catchup formatter suffix. "Local" is excluded because
// the panel's wall clock, not this device's, is what the catchup URL encodes.
func xtreamCatchupZoneName(name string) bool {
	if name == "" || len(name) > 64 || strings.EqualFold(name, "local") {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9', r == '/', r == '_', r == '-', r == '+':
		default:
			return false
		}
	}
	return true
}

func xtreamCatchupZone(serverInfo ojson.Result) string {
	timestamp, timestampErr := strconv.ParseInt(xtreamText(serverInfo.Get("timestamp_now")), 10, 64)
	name := xtreamText(serverInfo.Get("timezone"))
	if offset, ok := ParseXtreamTimezoneOffset(name); ok {
		if offset == 0 {
			return "|+00:00"
		}
		return xtreamOffsetSuffix(int64(offset))
	}
	if xtreamCatchupZoneName(name) {
		if _, err := time.LoadLocation(name); err == nil {
			// Keep the IANA name in the template instead of a resolved offset.
			// Catchup URLs outlive the catalog fetch: formatting in the named
			// zone follows its DST rules for the replayed programme's own date,
			// while a frozen offset silently shifts requests by an hour across
			// every transition.
			return "|" + name
		}
	}
	if timestampErr != nil {
		return ""
	}
	wallTime := xtreamText(serverInfo.Get("time_now"))
	localAt, err := strconv.ParseInt(wallTime, 10, 64)
	if parsed, parseErr := time.Parse(time.DateTime, wallTime); parseErr == nil {
		localAt, err = parsed.Unix(), nil
	}
	const maxPanelTimestamp = 253402300799 // Last second of year 9999.
	if err == nil && timestamp >= -maxPanelTimestamp && timestamp <= maxPanelTimestamp &&
		localAt >= -maxPanelTimestamp && localAt <= maxPanelTimestamp {
		offset := localAt - timestamp
		remainder := offset % 60
		// The panel may read its local and Unix clocks on different seconds.
		const maxClockJitter = 5
		switch {
		case remainder >= 60-maxClockJitter:
			offset += 60 - remainder
		case remainder <= -60+maxClockJitter:
			offset -= 60 + remainder
		case remainder >= -maxClockJitter && remainder <= maxClockJitter:
			offset -= remainder
		default:
			return ""
		}
		return xtreamOffsetSuffix(offset)
	}
	return ""
}

// ParseXtreamTimezoneOffset parses an Xtream fixed timezone offset descriptor
// (e.g. "UTC", "GMT+08:00", "+0800", "-05:30") into seconds east of UTC within [-14h, +14h].
func ParseXtreamTimezoneOffset(name string) (int, bool) {
	prefixed := len(name) >= 3 && (strings.EqualFold(name[:3], "UTC") || strings.EqualFold(name[:3], "GMT"))
	if prefixed {
		name = name[3:]
		if name == "" {
			return 0, true
		}
	}
	if len(name) < 2 || (name[0] != '+' && name[0] != '-') {
		return 0, false
	}
	sign := name[0]
	hours, minutes, hasColon := strings.Cut(name[1:], ":")
	if !prefixed && !hasColon {
		if len(hours) != 4 {
			return 0, false
		}
		hours, minutes = hours[:2], hours[2:]
	}
	if len(hours) == 0 || len(hours) > 2 || (!prefixed && len(hours) != 2) ||
		(hasColon && len(minutes) != 2) || strings.Trim(hours+minutes, "0123456789") != "" {
		return 0, false
	}
	h, errH := strconv.Atoi(hours)
	m := 0
	if minutes != "" {
		var errM error
		m, errM = strconv.Atoi(minutes)
		if errM != nil {
			return 0, false
		}
	}
	if errH != nil || m >= 60 || h > 14 || (h == 14 && m != 0) {
		return 0, false
	}
	offset := h*3600 + m*60
	if sign == '-' {
		offset = -offset
	}
	return offset, true
}

func xtreamOffsetSuffix(offset int64) string {
	if offset == 0 {
		return ":utc"
	}
	if offset <= -86400 || offset >= 86400 || offset%60 != 0 {
		return ""
	}
	sign := '+'
	if offset < 0 {
		sign, offset = '-', -offset
	}
	return fmt.Sprintf("|%c%02d:%02d", sign, offset/3600, offset/60%60)
}

func xtreamInteger(value ojson.Result) int64 {
	raw := value.Raw
	if value.Type != ojson.Number {
		raw = xtreamText(value)
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// xtreamText returns the text of a JSON string or number. Panels emit an empty
// array, object, or boolean in place of an unset string field, and ojson reports
// those as their raw JSON text ("[]", "{}", "true"); such values must never become
// a stream URL, logo, EPG identifier, or expiry string.
func xtreamText(v ojson.Result) string {
	if v.Type != ojson.String && v.Type != ojson.Number {
		return ""
	}
	return strings.TrimSpace(v.String())
}

func formatXtreamExpDate(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || s == "null" {
		return ""
	}
	if ts, err := strconv.ParseInt(s, 10, 64); err == nil && ts > 0 {
		return time.Unix(ts, 0).Format("2006-01-02")
	}
	return s
}
