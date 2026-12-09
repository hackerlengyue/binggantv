package source

import (
	"context"
	"errors"
	"net/http"
	"time"

	"binggantv/internal/model"
)

// RefreshConfig refreshes a Config in-place according to its ConfigType (1-5).
func RefreshConfig(ctx context.Context, client *http.Client, cfg *model.Config, allConfigs []*model.Config) error {
	if cfg == nil {
		return &model.SourceError{Kind: model.ErrKindValidation, Detail: "配置为空"}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	outputFormat := xtreamOutputFormatFromConfig(cfg)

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
			// NewMergeConfig and the edit flow reject nested merge members (which also covers a
			// stale self-reference, since cfg itself is a merge config); refresh honors the same invariant.
			if src, ok := byID[id]; ok && src.Type != model.ConfigTypeMerge {
				sources = append(sources, src)
			}
		}
		res, err = BuildMergeResult(sources)
	case model.ConfigTypeXtream:
		xc := &XtreamClient{
			ServerURL:    cfg.RemoteURL,
			Username:     cfg.Username,
			Password:     cfg.Password,
			Headers:      cfg.Headers,
			Client:       client,
			OutputFormat: outputFormat,
		}
		defer xc.CloseIdleConnections()
		res, err = xc.FetchLive(ctx)
	case model.ConfigTypeStalker:
		var sc *StalkerClient
		sc, err = NewStalkerClientForConfig(client, cfg)
		if err == nil {
			defer sc.guardedCache.closeIdle()
			res, err = sc.FetchLive(ctx)
		}
	default:
		return &model.SourceError{Kind: model.ErrKindValidation, Detail: "暂不支持刷新该配置类型：" + string(cfg.Type)}
	}

	if err != nil {
		if !errors.Is(err, context.Canceled) && ctx.Err() != context.Canceled {
			cfg.Invalid = true
		}
		return err
	}

	// Replace the full set of provider-owned fields on success (including cleared/empty values),
	// while preserving user-owned overrides like Title, EPGURL, Headers, Selected, Archive, Seq.
	cfg.Channels = res.Channels
	cfg.CategoryList = res.Categories
	cfg.URLTvgs = res.URLTvgs
	cfg.Catchup = res.Catchup
	cfg.CatchupSource = res.CatchupSource
	cfg.ExpDate = res.ExpDate
	cfg.ExtraInfo = res.ExtraInfo
	cfg.MetaData = model.PreserveUserMetaData(res.MetaData, cfg.MetaData)
	// PreserveUserMetaData only keeps a fixed list of user keys; the Xtream
	// output extension must survive refreshes so the user's choice keeps applying.
	if cfg.Type == model.ConfigTypeXtream && outputFormat != "" {
		if cfg.MetaData == nil {
			cfg.MetaData = make(map[string]string)
		}
		cfg.MetaData[XtreamOutputFormatMetaKey] = outputFormat
	}
	cfg.Invalid = false
	cfg.UpdatedAt = time.Now()
	cfg.NormalizeDefaults()
	return nil
}
