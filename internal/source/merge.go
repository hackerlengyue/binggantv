package source

import (
	"strings"

	"kankan/internal/model"
)

// BuildMergeResult merges multiple source configs in click order.
// Channels sharing the same normalized name are combined into primary + sub-channels.
func BuildMergeResult(sources []*model.Config) (*model.PlaylistResult, error) {
	if len(sources) == 0 {
		return nil, &model.SourceError{
			Kind:   model.ErrKindValidation,
			Detail: "请至少选择一个配置进行聚合",
		}
	}

	type mergedEntry struct {
		primary  model.Channel
		subs     []model.Channel
		seenURLs map[string]struct{}
	}

	indexByName := make(map[string]int, 256)
	entries := make([]*mergedEntry, 0, 256)
	seenTvgs := make(map[string]struct{})
	var urlTvgs []string

	appendRoute := func(e *mergedEntry, route model.Channel) {
		u := route.URL()
		if u == "" {
			return
		}
		if _, dup := e.seenURLs[u]; dup {
			return
		}
		e.seenURLs[u] = struct{}{}
		cp := route.Clone()
		delete(cp, model.KeySubChannels)
		delete(cp, model.KeySubChannelsCount)
		delete(cp, model.KeyChannelKey)
		cp.EnsureKey()
		e.subs = append(e.subs, cp)
	}

	for _, src := range sources {
		if src == nil || src.Archive {
			continue
		}
		for _, tvg := range src.URLTvgs {
			tvg = strings.TrimSpace(tvg)
			if tvg == "" {
				continue
			}
			if _, ok := seenTvgs[tvg]; !ok {
				seenTvgs[tvg] = struct{}{}
				urlTvgs = append(urlTvgs, tvg)
			}
		}

		for _, ch := range src.Channels {
			u := ch.URL()
			if u == "" {
				continue
			}
			normName := normalizeMergeName(ch.Name())
			if idx, exists := indexByName[normName]; exists {
				entry := entries[idx]
				appendRoute(entry, ch)
				for _, sub := range ch.SubChannels() {
					appendRoute(entry, sub)
				}
				continue
			}

			primary := ch.Clone()
			existingSubs := primary.SubChannels()
			delete(primary, model.KeySubChannels)
			delete(primary, model.KeySubChannelsCount)
			primary.EnsureKey()

			entry := &mergedEntry{
				primary:  primary,
				seenURLs: map[string]struct{}{u: {}},
			}
			for _, sub := range existingSubs {
				appendRoute(entry, sub)
			}
			indexByName[normName] = len(entries)
			entries = append(entries, entry)
		}
	}

	if len(entries) == 0 {
		return nil, &model.SourceError{Kind: model.ErrKindZeroChannels}
	}

	channels := make([]model.Channel, len(entries))
	for i, e := range entries {
		if len(e.subs) > 0 {
			e.primary.SetSubChannels(e.subs)
		}
		channels[i] = e.primary
	}

	return &model.PlaylistResult{
		Channels:   channels,
		Categories: model.ExtractCategories(channels),
		URLTvgs:    urlTvgs,
	}, nil
}

// NewMergeConfig creates a merge Config referencing sourceIDs in order.
func NewMergeConfig(title string, sourceIDs []string, allConfigs []*model.Config) (*model.Config, error) {
	if len(sourceIDs) == 0 {
		return nil, &model.SourceError{
			Kind:   model.ErrKindValidation,
			Detail: "请至少选择一个配置进行聚合",
		}
	}
	byID := make(map[string]*model.Config, len(allConfigs))
	for _, c := range allConfigs {
		if c != nil {
			byID[c.ID] = c
		}
	}
	selected := make([]*model.Config, 0, len(sourceIDs))
	validIDs := make([]string, 0, len(sourceIDs))
	for _, id := range sourceIDs {
		if c, ok := byID[id]; ok && !c.Archive && c.Type != model.ConfigTypeMerge {
			selected = append(selected, c)
			validIDs = append(validIDs, id)
		}
	}
	res, err := BuildMergeResult(selected)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(title) == "" {
		title = "聚合配置"
	}
	cfg := &model.Config{
		Title:          strings.TrimSpace(title),
		Type:           model.ConfigTypeMerge,
		MergeSourceIDs: validIDs,
		Channels:       res.Channels,
		CategoryList:   res.Categories,
		URLTvgs:        res.URLTvgs,
	}
	cfg.NormalizeDefaults()
	return cfg, nil
}

func normalizeMergeName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}
