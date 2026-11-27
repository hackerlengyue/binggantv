package source

import (
	"context"
	"net/http"
	"time"

	"kankan/internal/model"
)

// RefreshConfig refreshes a Config in-place according to its ConfigType (1-5).
func RefreshConfig(ctx context.Context, client *http.Client, cfg *model.Config, allConfigs []*model.Config) error {
	if cfg == nil {
		return &model.SourceError{Kind: model.ErrKindValidation, Detail: "配置为空"}
	}

	var (
		res *model.PlaylistResult
		err error
	)

	switch cfg.Type {
	case model.ConfigTypeRemote:
		res, err = FetchRemote(ctx, client, cfg.RemoteURL, cfg.Headers)
	case model.ConfigTypeLocal:
		return &model.SourceError{Kind: model.ErrKindValidation, Detail: "本地配置不会通过订阅地址自动刷新"}
	case model.ConfigTypeBlank:
		return &model.SourceError{Kind: model.ErrKindValidation, Detail: "空白配置为手动维护，无需远程刷新"}
	case model.ConfigTypeMerge:
		byID := make(map[string]*model.Config, len(allConfigs))
		for _, c := range allConfigs {
			if c != nil {
				byID[c.ID] = c
			}
		}
		sources := make([]*model.Config, 0, len(cfg.MergeSourceIDs))
		for _, id := range cfg.MergeSourceIDs {
			if src, ok := byID[id]; ok {
				sources = append(sources, src)
			}
		}
		res, err = BuildMergeResult(sources)
	case model.ConfigTypeXtream:
		xc := &XtreamClient{
			ServerURL: cfg.RemoteURL,
			Username:  cfg.Username,
			Password:  cfg.Password,
			Headers:   cfg.Headers,
			Client:    client,
		}
		res, err = xc.FetchLive(ctx)
	case model.ConfigTypeStalker:
		sc := &StalkerClient{
			PortalURL: cfg.RemoteURL,
			MAC:       cfg.Password, // Reused per APTV schema
			Headers:   cfg.Headers,
			Client:    client,
		}
		res, err = sc.FetchLive(ctx)
	default:
		return &model.SourceError{Kind: model.ErrKindValidation, Detail: "暂不支持刷新该配置类型：" + string(cfg.Type)}
	}

	if err != nil {
		cfg.Invalid = true
		return err
	}

	cfg.Channels = res.Channels
	cfg.CategoryList = res.Categories
	if len(res.URLTvgs) > 0 {
		cfg.URLTvgs = res.URLTvgs
	}
	if res.Catchup != "" {
		cfg.Catchup = res.Catchup
	}
	if res.CatchupSource != "" {
		cfg.CatchupSource = res.CatchupSource
	}
	if res.ExpDate != "" {
		cfg.ExpDate = res.ExpDate
	}
	if res.ExtraInfo != "" {
		cfg.ExtraInfo = res.ExtraInfo
	}
	if len(res.MetaData) > 0 {
		cfg.MetaData = res.MetaData
	}
	cfg.Invalid = false
	cfg.UpdatedAt = time.Now()
	cfg.NormalizeDefaults()
	return nil
}
