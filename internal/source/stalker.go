package source

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"

	"kankan/internal/model"
	"kankan/internal/netx"
	"kankan/internal/parser/m3u"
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
	if err := s.acquireOp(ctx); err != nil {
		return nil, &model.SourceError{Kind: model.ErrKindNetwork, Stage: "stalker", Detail: "Stalker 请求已取消", Err: err}
	}
	defer s.releaseOp()

	portalURL := strings.TrimSpace(s.PortalURL)
	mac := strings.TrimSpace(s.MAC)
	if mac == "" {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Stage: "stalker", Detail: "请填写 MAC 地址（例如 00:1A:79:XX:XX:XX）"}
	}
	if _, err := s.ensureSession(ctx); err != nil {
		return nil, err
	}

	// Optional: fetch account info for expiration date.
	var expDate string
	if infoRaw, err := s.fetchSessionData(ctx, "?action=get_main_info&JsHttpRequest=1-xml&type=account_info"); err == nil {
		infoDoc := ojson.ParseBytes(infoRaw)
		expDate = strings.TrimSpace(infoDoc.Get("js.phone").String())
	}

	// Fetch genres (categories).
	genreMap := make(map[string]string)
	genreOrder := make([]string, 0, 32)
	genreSeen := make(map[string]struct{})
	if genreRaw, err := s.fetchSessionData(ctx, "?action=get_genres&type=itv&JsHttpRequest=1-xml"); err == nil {
		genreDoc := ojson.ParseBytes(genreRaw)
		for _, g := range genreDoc.Get("js").Array() {
			gid := strings.TrimSpace(g.Get("id").String())
			title := strings.TrimSpace(g.Get("title").String())
			if gid != "" && title != "" {
				genreMap[gid] = title
				if _, dup := genreSeen[title]; !dup {
					genreSeen[title] = struct{}{}
					genreOrder = append(genreOrder, title)
				}
			}
		}
	}

	// Fetch all live channels.
	chRaw, err := s.fetchSessionData(ctx, "?type=itv&action=get_all_channels&JsHttpRequest=1-xml")
	if err != nil {
		var sourceErr *model.SourceError
		if errors.As(err, &sourceErr) {
			return nil, sourceErr
		}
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

		listedURL := stripStalkerCmdPrefix(cmd)
		if !m3u.IsSupportedStreamURL(listedURL) {
			listedURL = ""
		}
		ch := model.Channel{
			model.KeyName:          name,
			model.KeyURL:           listedURL,
			model.KeyStalkerCmd:    cmd,
			model.KeyStalkerPortal: portalURL,
			model.KeyStalkerMAC:    mac,
			model.KeyGroupTitle:    group,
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

// SeedSession initializes a previously obtained Stalker endpoint and token to skip redundant handshakes.
// It waits for any in-flight operation to finish so the seeded session is never interleaved
// with a concurrent handshake.
func (s *StalkerClient) SeedSession(endpoint, token string) {
	gate := s.opGate()
	gate <- struct{}{}
	defer func() { <-gate }()

	s.resolvedEndpoint = strings.TrimSpace(endpoint)
	s.token = strings.TrimSpace(token)
	s.seededSession = s.resolvedEndpoint != "" && s.token != ""
}

// CreateLink resolves a Stalker channel's internal cmd string into a playable stream URL.
func (s *StalkerClient) CreateLink(ctx context.Context, cmd string) (string, error) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return "", &model.SourceError{Kind: model.ErrKindValidation, Stage: "stalker", Detail: "Stalker 频道缺少 cmd 参数"}
	}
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
		link := stripStalkerCmdPrefix(doc.Get("js.cmd").String())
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

func (s *StalkerClient) requestSessionData(ctx context.Context, endpoint, query string) ([]byte, error) {
	raw, err := s.doRequest(ctx, endpoint+query+"&token="+url.QueryEscape(s.token))
	if err != nil {
		return nil, err
	}
	doc := ojson.ParseBytes(raw)
	for _, field := range []string{"error", "message", "js.error", "js.message", "js"} {
		value := doc.Get(field)
		if value.Type != ojson.String {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(value.Str)) {
		case "authorization failed", "authentication failed", "unauthorized", "not authorized",
			"invalid token", "not valid token", "expired token", "token expired":
			return nil, &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker"}
		}
	}
	return raw, nil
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
		"mac":   normalizeMAC(s.MAC),
		"model": "MAG250",
		"type":  "STB",
	})
	metricsEncoded := url.QueryEscape(string(metricsBytes))

	var lastErr error
	var authErr *model.SourceError
	for _, ep := range candidates {
		// Step 1: handshake to obtain a token (the legacy handshake -> get_profile order).
		hsURL := ep + "?action=handshake&type=stb&token=&JsHttpRequest=1-xml"
		raw, err := s.doRequest(ctx, hsURL)
		if err != nil {
			var sourceErr *model.SourceError
			if authErr == nil && errors.As(err, &sourceErr) && sourceErr.Kind == model.ErrKindAuth {
				authErr = sourceErr
			}
			lastErr = err
			continue
		}
		handshakeTok := strings.TrimSpace(ojson.ParseBytes(raw).Get("js.token").String())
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
		if pRaw, pErr := s.doRequest(ctx, profileURL); pErr == nil {
			profileTok = strings.TrimSpace(ojson.ParseBytes(pRaw).Get("js.token").String())
			if profileTok != "" {
				tok = profileTok
			}
		}

		switch {
		case tok == "":
			// Neither call produced a token: try the token-less handshake variant once.
			if raw2, err2 := s.doRequest(ctx, ep+"?token=&JsHttpRequest=1-xml&action=handshake&type=stb"); err2 == nil {
				tok = strings.TrimSpace(ojson.ParseBytes(raw2).Get("js.token").String())
			}
		case handshakeTok == "" && profileTok != "":
			// Profile-first portals authenticate the other way around: get_profile
			// returns the token and the handshake must carry it. Keep the profile
			// token when the follow-up handshake yields nothing.
			if raw2, err2 := s.doRequest(ctx, ep+"?token="+url.QueryEscape(profileTok)+"&JsHttpRequest=1-xml&action=handshake&type=stb"); err2 == nil {
				if hTok := strings.TrimSpace(ojson.ParseBytes(raw2).Get("js.token").String()); hTok != "" {
					tok = hTok
				}
			}
		}
		if tok != "" {
			s.resolvedEndpoint = ep
			s.token = tok
			return ep, nil
		}
		errAuth := &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker", Detail: "连接 Stalker 服务失败，请核对 MAC 地址"}
		if authErr == nil {
			authErr = errAuth
		}
		lastErr = errAuth
	}

	if authErr != nil {
		return "", authErr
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

func (s *StalkerClient) doRequest(ctx context.Context, targetURL string) ([]byte, error) {
	client := s.Client
	if client == nil {
		client = DefaultHTTPClient(15 * time.Second)
	}
	client = SameOriginClient(client)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, scrubURLError(err)
	}
	ApplyHeaders(req, s.Headers, stalkerMAG250UA)
	req.Header.Set("Cookie", mergeStalkerCookies(req.Header.Get("Cookie"), normalizeMAC(s.MAC)))
	if strings.TrimSpace(req.Header.Get("X-User-Agent")) == "" {
		req.Header.Set("X-User-Agent", "Model: MAG250; Link: WiFi")
	}
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}

	resp, err := client.Do(req)
	if err != nil {
		// Portal URLs carry ?token=; scrub it before the error reaches SourceError text.
		return nil, scrubURLError(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, &model.SourceError{Kind: model.ErrKindAuth, Stage: "stalker", StatusCode: resp.StatusCode}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if err := netx.DecodeGzipResponse(resp); err != nil {
		return nil, err
	}
	return readLimitedStrict(resp.Body, maxPlaylistBytes)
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
