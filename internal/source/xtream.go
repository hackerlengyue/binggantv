package source

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"

	"kankan/internal/model"
	"kankan/internal/netx"
	"kankan/internal/parser/m3u"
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
	if errors.Is(err, context.DeadlineExceeded) {
		return XtreamReasonTimeout
	}
	if errors.Is(err, context.Canceled) {
		return XtreamReasonRequestFailed
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return XtreamReasonOffline
	}
	if errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) {
		return XtreamReasonUnreachable
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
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

// FetchLive authenticates, fetches live categories and live streams using lenient ojson parsing.
func (x *XtreamClient) FetchLive(ctx context.Context) (*model.PlaylistResult, error) {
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
	accDoc := ojson.ParseBytes(accRaw)
	if !accDoc.IsObject() {
		return nil, newXtreamDetailError(model.ErrKindInvalidContent, "account", XtreamReasonInvalidJSON, "Xtream 账号接口返回非 JSON 对象")
	}
	userInfo := accDoc.Get("user_info")
	if !userInfo.IsObject() {
		return nil, newXtreamDetailError(model.ErrKindAuth, "account", XtreamReasonAuthFailed, "Xtream 认证失败：缺少 user_info")
	}
	if auth := userInfo.Get("auth"); auth.Exists() && auth.Int() == 0 && strings.TrimSpace(auth.String()) != "1" {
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
	streamBase := resolveXtreamStreamBase(base, accDoc.Get("server_info"))
	outputExt := pickXtreamOutputExt(userInfo.Get("allowed_output_formats"), x.OutputFormat)

	// Stage 2: Live categories.
	catRaw, err := x.getAPI(ctx, base, "get_live_categories", "categories")
	if err != nil {
		return nil, err
	}
	catMap := make(map[string]string)
	catOrder := make([]string, 0, 32)
	catSeen := make(map[string]struct{})
	catDoc := ojson.ParseBytes(catRaw)
	if catDoc.IsArray() {
		for _, item := range catDoc.Array() {
			cid := xtreamText(item.Get("category_id"))
			cname := xtreamText(item.Get("category_name"))
			if cid != "" && cname != "" {
				catMap[cid] = cname
				if _, ok := catSeen[cname]; !ok {
					catSeen[cname] = struct{}{}
					catOrder = append(catOrder, cname)
				}
			}
		}
	}

	// Stage 3: Live streams.
	streamsRaw, err := x.getAPI(ctx, base, "get_live_streams", "channels")
	if err != nil {
		return nil, err
	}
	streamsDoc := ojson.ParseBytes(streamsRaw)
	if !streamsDoc.IsArray() {
		return nil, newXtreamDetailError(model.ErrKindInvalidContent, "channels", XtreamReasonIncompatibleData, "Xtream 频道接口返回格式无效")
	}

	items := streamsDoc.Array()
	if len(items) == 0 {
		return nil, newXtreamDetailError(model.ErrKindZeroChannels, "channels", XtreamReasonNoLiveChannels, "")
	}

	channels := make([]model.Channel, 0, len(items))
	usedCats := make(map[string]struct{})
	for _, item := range items {
		streamID := xtreamText(item.Get("stream_id"))
		direct := xtreamText(item.Get("direct_source"))
		// Panels commonly report "N/A" (or an empty field) for direct_source; only a
		// well-formed stream URL may replace the URL derived from stream_id.
		playURL := ""
		if m3u.IsSupportedStreamURL(direct) {
			playURL = direct
		} else if streamID != "" {
			derived := fmt.Sprintf("%s/live/%s/%s/%s.%s",
				streamBase,
				url.PathEscape(x.Username),
				url.PathEscape(x.Password),
				url.PathEscape(streamID),
				outputExt,
			)
			if m3u.IsSupportedStreamURL(derived) {
				playURL = derived
			}
		}
		if playURL == "" {
			// Neither direct_source nor stream_id yields a playable stream.
			continue
		}
		name := xtreamText(item.Get("name"))
		if name == "" {
			name = model.DefaultUntitledChannel
		}
		cid := xtreamText(item.Get("category_id"))
		group := catMap[cid]
		if group == "" {
			group = model.DefaultUncategorizedGroup
		}
		usedCats[group] = struct{}{}

		ch := model.Channel{
			model.KeyName:       name,
			model.KeyURL:        playURL,
			model.KeyGroupTitle: group,
			model.KeyStreamID:   streamID,
			// APTV Ch. 4.6: the display name is the EPG name-matching key, while
			// epg_channel_id is the Xtream-side id. Keeping the id out of tvg-name
			// stops numeric panel ids from polluting display-name matching.
			model.KeyTvgName: name,
		}
		if epgID := xtreamText(item.Get("epg_channel_id")); epgID != "" {
			ch[model.KeyTvgID] = epgID
		}
		if logo := xtreamText(item.Get("stream_icon")); logo != "" {
			ch[model.KeyTvgLogo] = logo
		}
		if item.Get("tv_archive").Int() == 1 && streamID != "" {
			ch[model.KeyCatchup] = "xtream"
			ch[model.KeyCatchupSource] = fmt.Sprintf("%s/streaming/timeshift.php?username=%s&password=%s&stream=%s&start=${(b)yyyy-MM-dd:HH-mm}&duration=${duration_min}",
				streamBase,
				url.QueryEscape(x.Username),
				url.QueryEscape(x.Password),
				url.QueryEscape(streamID),
			)
		}
		ch.EnsureKey()
		channels = append(channels, ch)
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

	return &model.PlaylistResult{
		Channels:   channels,
		Categories: finalCats,
		URLTvgs:    []string{epgURL},
		ExpDate:    expDate,
		ExtraInfo:  xtreamText(userInfo.Get("message")),
		MetaData: map[string]string{
			"status":          status,
			"max_connections": xtreamText(userInfo.Get("max_connections")),
		},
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
	doc := ojson.ParseBytes(raw)
	listings := doc.Get("epg_listings").Array()
	out := make([]XtreamEPGItem, 0, len(listings))
	for _, item := range listings {
		title := strings.TrimSpace(item.Get("title").String())
		if decoded, err := base64.StdEncoding.DecodeString(title); err == nil && len(decoded) > 0 {
			title = string(decoded)
		}
		out = append(out, XtreamEPGItem{
			ID:             item.Get("id").String(),
			Title:          title,
			Start:          item.Get("start").String(),
			End:            item.Get("end").String(),
			StartTimestamp: item.Get("start_timestamp").Int(),
			StopTimestamp:  item.Get("stop_timestamp").Int(),
		})
	}
	return out, nil
}

func (x *XtreamClient) getAPI(ctx context.Context, base, action, stage string) ([]byte, error) {
	client := x.Client
	if client == nil {
		client = DefaultHTTPClient(15 * time.Second)
	}
	client = SameOriginClient(client)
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

	resp, err := client.Do(req)
	if err != nil {
		// Never surface the panel_api URL (username/password) through *url.Error.
		return nil, newXtreamError(model.ErrKindNetwork, stage, classifyXtreamTransportError(err), "", scrubURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, newXtreamStatusError(stage, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, newXtreamStatusError(stage, resp.StatusCode)
	}
	if err := netx.DecodeGzipResponse(resp); err != nil {
		return nil, newXtreamError(model.ErrKindNetwork, stage, XtreamReasonRequestFailed, "", err)
	}
	raw, err := readLimitedStrict(resp.Body, maxPlaylistBytes)
	if err != nil {
		reason := XtreamReasonConnectionLost
		if errors.Is(err, errPlaylistTooLarge) {
			reason = XtreamReasonIncompatibleData
		}
		return nil, newXtreamError(model.ErrKindNetwork, stage, reason, "", err)
	}
	if len(raw) == 0 {
		return nil, newXtreamDetailError(model.ErrKindInvalidContent, stage, XtreamReasonEmptyResponse, "Xtream 接口返回空响应")
	}
	return raw, nil
}

func wrapBareIPv6(raw string) string {
	if strings.HasPrefix(raw, "[") || !strings.Contains(raw, ":") || strings.ContainsAny(raw, "/?") {
		return raw
	}
	candidate := raw
	if strings.Contains(candidate, "%25") {
		candidate = strings.Replace(candidate, "%25", "%", 1)
	}
	if addr, err := netip.ParseAddr(candidate); err == nil && addr.Is6() {
		return "[" + strings.Replace(addr.String(), "%", "%25", 1) + "]"
	}
	return raw
}

func normalizeServerURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("empty server url")
	}
	if !strings.Contains(s, "://") {
		s = "http://" + wrapBareIPv6(s)
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid server url: %q", raw)
	}
	// Format scheme + host via url.URL.String so RFC 6874 scoped IPv6 zone IDs preserve '%25'.
	return (&url.URL{Scheme: u.Scheme, Host: u.Host}).String() + strings.TrimRight(u.EscapedPath(), "/"), nil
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
	if rawHost == "" {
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
	if err != nil || su.Hostname() == "" {
		return fallbackBase
	}

	hostname := su.Hostname()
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
	infoPath := strings.TrimRight(rawEscapedPath, "/")
	urlScheme := ""
	if hasExplicitScheme {
		if sc := strings.ToLower(su.Scheme); sc == "http" || sc == "https" {
			urlScheme = sc
		}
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

// XtreamOutputFormatMetaKey is the config metadata key that overrides the live
// stream extension. Supported values are "ts" and "m3u8"; anything else keeps
// APTV's default of .ts whenever the panel allows it.
const XtreamOutputFormatMetaKey = "outputFormat"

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
	switch strings.ToLower(strings.TrimSpace(override)) {
	case "m3u8":
		return "m3u8"
	case "ts":
		return "ts"
	}
	hasTS, hasM3U8 := false, false
	for _, f := range formats.Array() {
		switch strings.ToLower(strings.TrimSpace(f.String())) {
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
