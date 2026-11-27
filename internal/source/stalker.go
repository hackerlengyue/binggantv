package source

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"

	"kankan/internal/model"
)

const stalkerMAG250UA = "Mozilla/5.0 (QtEmbedded; U; Linux; C) AppleWebKit/533.3 (KHTML, like Gecko) MAG200 stbapp ver: 2 rev: 250 Safari/533.3"

// StalkerClient emulates a MAG250 STB to talk to Stalker / Ministra portals.
type StalkerClient struct {
	PortalURL string
	MAC       string
	Headers   map[string]string
	Client    *http.Client

	resolvedEndpoint string
	token            string
}

// FetchLive executes MAG250 get_profile + handshake, then loads genres and live channels.
func (s *StalkerClient) FetchLive(ctx context.Context) (*model.PlaylistResult, error) {
	mac := normalizeMAC(s.MAC)
	if mac == "" {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Stage: "stalker", Detail: "请填写 MAC 地址（例如 00:1A:79:XX:XX:XX）"}
	}
	s.MAC = mac

	endpoint, err := s.ensureSession(ctx)
	if err != nil {
		return nil, err
	}

	// Optional: fetch account info for expiration date.
	var expDate string
	if infoRaw, err := s.doRequest(ctx, endpoint+"?action=get_main_info&JsHttpRequest=1-xml&type=account_info&token="+url.QueryEscape(s.token)); err == nil {
		infoDoc := ojson.ParseBytes(infoRaw)
		expDate = strings.TrimSpace(infoDoc.Get("js.phone").String())
	}

	// Fetch genres (categories).
	genreMap := make(map[string]string)
	genreOrder := make([]string, 0, 32)
	if genreRaw, err := s.doRequest(ctx, endpoint+"?action=get_genres&type=itv&JsHttpRequest=1-xml&token="+url.QueryEscape(s.token)); err == nil {
		genreDoc := ojson.ParseBytes(genreRaw)
		for _, g := range genreDoc.Get("js").Array() {
			gid := strings.TrimSpace(g.Get("id").String())
			title := strings.TrimSpace(g.Get("title").String())
			if gid != "" && title != "" {
				genreMap[gid] = title
				genreOrder = append(genreOrder, title)
			}
		}
	}

	// Fetch all live channels.
	chRaw, err := s.doRequest(ctx, endpoint+"?type=itv&action=get_all_channels&JsHttpRequest=1-xml&token="+url.QueryEscape(s.token))
	if err != nil {
		return nil, &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "连接 Stalker 服务失败", Err: err}
	}
	chDoc := ojson.ParseBytes(chRaw)
	dataArr := chDoc.Get("js.data").Array()
	if len(dataArr) == 0 {
		// Some portals put the array directly under js.
		dataArr = chDoc.Get("js").Array()
	}
	if len(dataArr) == 0 {
		return nil, &model.SourceError{Kind: model.ErrKindZeroChannels, Stage: "stalker"}
	}

	channels := make([]model.Channel, 0, len(dataArr))
	usedCats := make(map[string]struct{})
	for _, item := range dataArr {
		cmd := strings.TrimSpace(item.Get("cmd").String())
		if cmd == "" {
			continue
		}
		name := strings.TrimSpace(item.Get("name").String())
		if name == "" {
			name = model.DefaultUntitledChannel
		}
		gid := strings.TrimSpace(item.Get("tv_genre_id").String())
		group := genreMap[gid]
		if group == "" {
			group = model.DefaultUncategorizedGroup
		}
		usedCats[group] = struct{}{}

		ch := model.Channel{
			model.KeyName:       name,
			model.KeyURL:        stripStalkerCmdPrefix(cmd),
			model.KeyStalkerCmd: cmd,
			model.KeyGroupTitle: group,
		}
		if xmltvID := strings.TrimSpace(item.Get("xmltv_id").String()); xmltvID != "" {
			ch[model.KeyTvgID] = xmltvID
		}
		if logo := strings.TrimSpace(item.Get("logo").String()); logo != "" {
			ch[model.KeyTvgLogo] = logo
		}
		if cid := strings.TrimSpace(item.Get("id").String()); cid != "" {
			ch[model.KeyStreamID] = cid
		}
		ch.EnsureKey()
		channels = append(channels, ch)
	}

	if len(channels) == 0 {
		return nil, &model.SourceError{Kind: model.ErrKindZeroChannels, Stage: "stalker"}
	}

	finalCats := make([]string, 0, len(usedCats))
	added := make(map[string]struct{}, len(usedCats))
	for _, g := range genreOrder {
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
			"endpoint": endpoint,
			"token":    s.token,
		},
	}, nil
}

// CreateLink resolves a Stalker channel's internal cmd string into a playable stream URL.
func (s *StalkerClient) CreateLink(ctx context.Context, cmd string) (string, error) {
	endpoint, err := s.ensureSession(ctx)
	if err != nil {
		return "", err
	}
	reqURL := fmt.Sprintf("%s?action=create_link&type=itv&cmd=%s&JsHttpRequest=1-xml&token=%s",
		endpoint, url.QueryEscape(cmd), url.QueryEscape(s.token))
	raw, err := s.doRequest(ctx, reqURL)
	if err != nil {
		return "", &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "获取 Stalker 播放地址失败", Err: err}
	}
	doc := ojson.ParseBytes(raw)
	resolved := stripStalkerCmdPrefix(doc.Get("js.cmd").String())
	if resolved == "" {
		return "", &model.SourceError{Kind: model.ErrKindInvalidContent, Stage: "stalker", Detail: "Stalker 未返回有效播放地址"}
	}
	return resolved, nil
}

func (s *StalkerClient) ensureSession(ctx context.Context) (string, error) {
	if s.resolvedEndpoint != "" && s.token != "" {
		return s.resolvedEndpoint, nil
	}
	candidates, err := stalkerEndpointCandidates(s.PortalURL)
	if err != nil {
		return "", &model.SourceError{Kind: model.ErrKindValidation, Stage: "stalker", Detail: "Stalker 服务地址格式不正确", Err: err}
	}

	metricsBytes, _ := json.Marshal(map[string]string{
		"mac":   s.MAC,
		"model": "MAG250",
		"type":  "STB",
	})
	metricsEncoded := url.QueryEscape(string(metricsBytes))

	var lastErr error
	for _, ep := range candidates {
		// Step 1: handshake to obtain token (and support get_profile -> handshake flow).
		hsURL := ep + "?action=handshake&type=stb&token=&JsHttpRequest=1-xml"
		raw, err := s.doRequest(ctx, hsURL)
		if err != nil {
			lastErr = err
			continue
		}
		tok := strings.TrimSpace(ojson.ParseBytes(raw).Get("js.token").String())

		// Step 2: get_profile with MAG250 metrics fingerprint.
		profileURL := fmt.Sprintf("%s?metrics=%s&hd=1&not_valid_token=0&JsHttpRequest=1-xml&action=get_profile&num_banks=2&auth_second_step=1&type=stb",
			ep, metricsEncoded)
		if tok != "" {
			s.token = tok
			profileURL += "&token=" + url.QueryEscape(tok)
		}
		if pRaw, pErr := s.doRequest(ctx, profileURL); pErr == nil {
			if pTok := strings.TrimSpace(ojson.ParseBytes(pRaw).Get("js.token").String()); pTok != "" {
				tok = pTok
			}
		}

		// If handshake needed token after get_profile, retry handshake once.
		if tok == "" {
			if raw2, err2 := s.doRequest(ctx, ep+"?token=&JsHttpRequest=1-xml&action=handshake&type=stb"); err2 == nil {
				tok = strings.TrimSpace(ojson.ParseBytes(raw2).Get("js.token").String())
			}
		}
		if tok != "" {
			s.resolvedEndpoint = ep
			s.token = tok
			return ep, nil
		}
		lastErr = &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker", Detail: "连接 Stalker 服务失败，请核对 MAC 地址"}
	}

	if lastErr != nil {
		return "", &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "连接 Stalker 服务失败", Err: lastErr}
	}
	return "", &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker", Detail: "连接 Stalker 服务失败，请核对 MAC 地址"}
}

func (s *StalkerClient) doRequest(ctx context.Context, targetURL string) ([]byte, error) {
	client := s.Client
	if client == nil {
		client = DefaultHTTPClient(15 * time.Second)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	ApplyHeaders(req, s.Headers, stalkerMAG250UA)
	req.Header.Set("Cookie", fmt.Sprintf("mac=%s; stb_lang=en; timezone=UTC", url.QueryEscape(s.MAC)))
	req.Header.Set("X-User-Agent", "Model: MAG250; Link: WiFi")
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxPlaylistBytes))
}

func stalkerEndpointCandidates(rawPortal string) ([]string, error) {
	base, err := normalizeServerURL(rawPortal)
	if err != nil {
		return nil, err
	}
	lower := strings.ToLower(base)
	if strings.HasSuffix(lower, "/load.php") || strings.HasSuffix(lower, "/portal.php") {
		return []string{base}, nil
	}
	// Strip trailing /c (common portal web entry) to probe /server/load.php and /portal.php.
	root := strings.TrimSuffix(base, "/c")
	return []string{
		root + "/server/load.php",
		root + "/portal.php",
		root + "/stalker_portal/server/load.php",
	}, nil
}

func stripStalkerCmdPrefix(cmd string) string {
	s := strings.TrimSpace(cmd)
	for _, prefix := range []string{"ffmpeg ", "ffrt ", "ffrt2 ", "ffrt3 ", "auto "} {
		if len(s) > len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
			return strings.TrimSpace(s[len(prefix):])
		}
	}
	return s
}

func normalizeMAC(mac string) string {
	s := strings.ToUpper(strings.TrimSpace(mac))
	if s == "" {
		return ""
	}
	return strings.ReplaceAll(s, "-", ":")
}
