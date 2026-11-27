package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"kankan/internal/model"
	"kankan/internal/parser/m3u"
)

const maxPlaylistBytes = 64 << 20 // 64 MiB safety cap

// FetchRemote downloads and parses a remote M3U/TXT subscription URL.
func FetchRemote(ctx context.Context, client *http.Client, rawURL string, headers map[string]string) (*model.PlaylistResult, error) {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: "请先输入直播源地址"}
	}
	if client == nil {
		client = DefaultHTTPClient(15 * time.Second)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: "直播源地址格式不正确", Err: err}
	}
	ApplyHeaders(req, headers, "")

	resp, err := client.Do(req)
	if err != nil {
		return nil, &model.SourceError{Kind: model.ErrKindNetwork, Err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &model.SourceError{Kind: model.ErrKindHTTPStatus, StatusCode: resp.StatusCode}
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxPlaylistBytes))
	if err != nil {
		return nil, &model.SourceError{Kind: model.ErrKindNetwork, Err: err}
	}

	return m3u.ParseBytes(raw)
}

// ImportLocalFile reads and parses a local .m3u / .m3u8 / .txt file into a Config.
func ImportLocalFile(filePath, title string) (*model.Config, error) {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Detail: fmt.Sprintf("无法读取本地文件：%v", err), Err: err}
	}
	if strings.TrimSpace(title) == "" {
		base := filepath.Base(filePath)
		title = strings.TrimSuffix(base, filepath.Ext(base))
	}
	return ImportLocalBytes(title, raw)
}

// ImportLocalBytes parses uploaded or pasted raw bytes into a local Config.
func ImportLocalBytes(title string, raw []byte) (*model.Config, error) {
	res, err := m3u.ParseBytes(raw)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(title) == "" {
		title = "本地配置"
	}
	cfg := &model.Config{
		Title:         strings.TrimSpace(title),
		Type:          model.ConfigTypeLocal,
		Channels:      res.Channels,
		CategoryList:  res.Categories,
		URLTvgs:       res.URLTvgs,
		Catchup:       res.Catchup,
		CatchupSource: res.CatchupSource,
		AutoRefresh:   false, // Local configs do not auto-refresh via URL.
	}
	cfg.NormalizeDefaults()
	return cfg, nil
}

// NewBlankConfig creates an empty blank config (optionally pre-seeded with one channel).
func NewBlankConfig(title string, initialChannel *model.Channel) *model.Config {
	if strings.TrimSpace(title) == "" {
		title = "空白配置"
	}
	cfg := &model.Config{
		Title: strings.TrimSpace(title),
		Type:  model.ConfigTypeBlank,
	}
	if initialChannel != nil && initialChannel.URL() != "" {
		ch := initialChannel.Clone()
		if strings.TrimSpace(ch[model.KeyName]) == "" {
			ch[model.KeyName] = model.DefaultUntitledChannel
		}
		if strings.TrimSpace(ch[model.KeyGroupTitle]) == "" {
			ch[model.KeyGroupTitle] = model.DefaultUncategorizedGroup
		}
		ch.EnsureKey()
		cfg.Channels = []model.Channel{ch}
	}
	cfg.NormalizeDefaults()
	return cfg
}

// AddSingleChannel validates and appends a single channel to an existing Config.
func AddSingleChannel(cfg *model.Config, ch model.Channel) error {
	if cfg == nil {
		return errors.New("nil config")
	}
	if !m3u.IsSupportedStreamURL(ch.URL()) {
		return &model.SourceError{
			Kind:   model.ErrKindValidation,
			Detail: "频道链接必须以 http/https/rtp/rtsp/rtmp/udp 开头",
		}
	}
	cp := ch.Clone()
	if strings.TrimSpace(cp[model.KeyName]) == "" {
		cp[model.KeyName] = model.DefaultUntitledChannel
	}
	if strings.TrimSpace(cp[model.KeyGroupTitle]) == "" {
		cp[model.KeyGroupTitle] = model.DefaultUncategorizedGroup
	}
	cp.EnsureKey()
	cfg.Channels = append(cfg.Channels, cp)
	cfg.CategoryList = model.ExtractCategories(cfg.Channels)
	cfg.NormalizeDefaults()
	return nil
}

// AddBatchChannels parses an M3U/TXT snippet and appends all channels into cfg.
func AddBatchChannels(cfg *model.Config, snippet string) (int, error) {
	if cfg == nil {
		return 0, errors.New("nil config")
	}
	res, err := m3u.ParseString(snippet)
	if err != nil {
		return 0, err
	}
	cfg.Channels = append(cfg.Channels, res.Channels...)
	cfg.CategoryList = model.ExtractCategories(cfg.Channels)
	cfg.NormalizeDefaults()
	return len(res.Channels), nil
}
