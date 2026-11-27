package source

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"

	"kankan/internal/model"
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
	if !userInfo.Exists() {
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

	expDate := formatXtreamExpDate(userInfo.Get("exp_date").String())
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
			cid := strings.TrimSpace(item.Get("category_id").String())
			cname := strings.TrimSpace(item.Get("category_name").String())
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
		streamID := strings.TrimSpace(item.Get("stream_id").String())
		direct := strings.TrimSpace(item.Get("direct_source").String())
		if streamID == "" && direct == "" {
			continue
		}
		name := strings.TrimSpace(item.Get("name").String())
		if name == "" {
			name = model.DefaultUntitledChannel
		}
		cid := strings.TrimSpace(item.Get("category_id").String())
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
		if epgID := strings.TrimSpace(item.Get("epg_channel_id").String()); epgID != "" {
			ch[model.KeyTvgID] = epgID
			ch[model.KeyTvgName] = epgID
		}
		if logo := strings.TrimSpace(item.Get("stream_icon").String()); logo != "" {
			ch[model.KeyTvgLogo] = logo
		}
		if item.Get("tv_archive").Int() == 1 && streamID != "" {
			ch[model.KeyCatchup] = "xtream"
			ch[model.KeyCatchupSource] = fmt.Sprintf("%s/streaming/timeshift.php?username=%s&password=%s&stream=%s&start=${(b)yyyy-MM-dd:HH-mm}&duration=60",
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
		ExtraInfo:  strings.TrimSpace(userInfo.Get("message").String()),
		MetaData: map[string]string{
			"status":          status,
			"max_connections": strings.TrimSpace(userInfo.Get("max_connections").String()),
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
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, &model.SourceError{Kind: model.ErrKindAuth, Stage: stage, StatusCode: resp.StatusCode}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &model.SourceError{Kind: model.ErrKindHTTPStatus, Stage: stage, StatusCode: resp.StatusCode}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxPlaylistBytes))
	if err != nil {
		return nil, &model.SourceError{Kind: model.ErrKindNetwork, Stage: stage, Err: err}
	}
	if len(raw) == 0 {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: stage, Detail: "Xtream 接口返回空响应"}
	}
	return raw, nil
}

func normalizeServerURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("empty server url")
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid server url: %q", raw)
	}
	return u.Scheme + "://" + u.Host + strings.TrimRight(u.Path, "/"), nil
}

func resolveXtreamStreamBase(fallbackBase string, serverInfo ojson.Result) string {
	if !serverInfo.IsObject() {
		return fallbackBase
	}
	host := strings.TrimSpace(serverInfo.Get("url").String())
	if host == "" {
		return fallbackBase
	}
	proto := strings.TrimSpace(serverInfo.Get("server_protocol").String())
	if proto == "" {
		if strings.HasPrefix(fallbackBase, "https://") {
			proto = "https"
		} else {
			proto = "http"
		}
	}
	port := strings.TrimSpace(serverInfo.Get("port").String())
	if proto == "https" {
		if hp := strings.TrimSpace(serverInfo.Get("https_port").String()); hp != "" {
			port = hp
		}
	}
	if port != "" && !(proto == "http" && port == "80") && !(proto == "https" && port == "443") {
		return fmt.Sprintf("%s://%s:%s", proto, host, port)
	}
	return fmt.Sprintf("%s://%s", proto, host)
}

func pickXtreamOutputExt(formats ojson.Result) string {
	for _, f := range formats.Array() {
		if strings.EqualFold(strings.TrimSpace(f.String()), "m3u8") {
			return "m3u8"
		}
	}
	return "ts"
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
