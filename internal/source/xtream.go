package source

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"

	"kankan/internal/model"
	"kankan/internal/netx"
)

// XtreamClient talks to Xtream Codes panels via player_api.php (live TV only, per APTV spec).
type XtreamClient struct {
	ServerURL string
	Username  string
	Password  string
	Headers   map[string]string
	Client    *http.Client
}

// FetchLive authenticates, fetches live categories and live streams using lenient ojson parsing.
func (x *XtreamClient) FetchLive(ctx context.Context) (*model.PlaylistResult, error) {
	base, err := normalizeServerURL(x.ServerURL)
	if err != nil {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Stage: "account", Detail: "Xtream 服务地址格式不正确", Err: err}
	}
	if strings.TrimSpace(x.Username) == "" || strings.TrimSpace(x.Password) == "" {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Stage: "account", Detail: "请填写 Xtream 用户名和密码"}
	}

	// Stage 1: Account authentication & server info.
	accRaw, err := x.getAPI(ctx, base, "", "account")
	if err != nil {
		return nil, err
	}
	accDoc := ojson.ParseBytes(accRaw)
	if !accDoc.IsObject() {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "account", Detail: "Xtream 账号接口返回非 JSON 对象"}
	}
	userInfo := accDoc.Get("user_info")
	if !userInfo.IsObject() {
		return nil, &model.SourceError{Kind: model.ErrKindAuth, Stage: "account", Detail: "Xtream 认证失败：缺少 user_info"}
	}
	if auth := userInfo.Get("auth"); auth.Exists() && auth.Int() == 0 && strings.TrimSpace(auth.String()) != "1" {
		return nil, &model.SourceError{Kind: model.ErrKindAuth, Stage: "account"}
	}
	status := strings.ToLower(strings.TrimSpace(userInfo.Get("status").String()))
	switch status {
	case "expired":
		return nil, &model.SourceError{Kind: model.ErrKindExpired, Stage: "account"}
	case "banned", "disabled":
		return nil, &model.SourceError{Kind: model.ErrKindDisabled, Stage: "account"}
	}

	expDate := formatXtreamExpDate(xtreamText(userInfo.Get("exp_date")))
	streamBase := resolveXtreamStreamBase(base, accDoc.Get("server_info"))
	outputExt := pickXtreamOutputExt(userInfo.Get("allowed_output_formats"))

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
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "channels", Detail: "Xtream 频道接口返回格式无效"}
	}

	items := streamsDoc.Array()
	if len(items) == 0 {
		return nil, &model.SourceError{Kind: model.ErrKindZeroChannels, Stage: "channels"}
	}

	channels := make([]model.Channel, 0, len(items))
	usedCats := make(map[string]struct{})
	for _, item := range items {
		streamID := xtreamText(item.Get("stream_id"))
		direct := xtreamText(item.Get("direct_source"))
		if streamID == "" && direct == "" {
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

		playURL := direct
		if playURL == "" {
			playURL = fmt.Sprintf("%s/live/%s/%s/%s.%s",
				streamBase,
				url.PathEscape(x.Username),
				url.PathEscape(x.Password),
				url.PathEscape(streamID),
				outputExt,
			)
		}

		ch := model.Channel{
			model.KeyName:       name,
			model.KeyURL:        playURL,
			model.KeyGroupTitle: group,
			model.KeyStreamID:   streamID,
		}
		if epgID := xtreamText(item.Get("epg_channel_id")); epgID != "" {
			ch[model.KeyTvgID] = epgID
			ch[model.KeyTvgName] = epgID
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
		return nil, &model.SourceError{Kind: model.ErrKindZeroChannels, Stage: "channels"}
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
		return nil, err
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
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Stage: stage, Err: err}
	}
	ApplyHeaders(req, x.Headers, "")

	resp, err := client.Do(req)
	if err != nil {
		return nil, &model.SourceError{Kind: model.ErrKindNetwork, Stage: stage, Err: err}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, &model.SourceError{Kind: model.ErrKindAuth, Stage: stage, StatusCode: resp.StatusCode}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &model.SourceError{Kind: model.ErrKindHTTPStatus, Stage: stage, StatusCode: resp.StatusCode}
	}
	if err := netx.DecodeGzipResponse(resp); err != nil {
		return nil, &model.SourceError{Kind: model.ErrKindNetwork, Stage: stage, Err: err}
	}
	raw, err := readLimitedStrict(resp.Body, maxPlaylistBytes)
	if err != nil {
		return nil, &model.SourceError{Kind: model.ErrKindNetwork, Stage: stage, Err: err}
	}
	if len(raw) == 0 {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: stage, Detail: "Xtream 接口返回空响应"}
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

func pickXtreamOutputExt(formats ojson.Result) string {
	for _, f := range formats.Array() {
		if strings.EqualFold(strings.TrimSpace(f.String()), "m3u8") {
			return "m3u8"
		}
	}
	return "ts"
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
