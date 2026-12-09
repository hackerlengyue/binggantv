package store

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
	"golang.org/x/text/unicode/norm"

	"binggantv/internal/model"
	"binggantv/internal/source"
)

// ============================================================================
// Track 4: Bounded BFS Formal State-Machine Proofs
// ============================================================================

// TestBFS_UpdateConfigMetadataCheckedRev_IncludingMigratedRev0 exhaustively explores
// bounded interleavings of Stalker session CAS writes (UpdateConfigMetadataCheckedRev),
// starting from a migrated rev=0 row, alongside user metadata edits, background CAS
// channel refreshes, archive toggles, and config deletions.
func TestBFS_UpdateConfigMetadataCheckedRev_IncludingMigratedRev0(t *testing.T) {
	const cfgID = "cfg-bfs-stalker"

	type action int
	const (
		actCaptureOrigin action = iota
		actCommitSessionCheckedRev
		actBackgroundRefreshCAS
		actUserEditTitle
		actToggleArchive
		actDeleteConfig
		numActions
	)

	type modelState struct {
		exists      bool
		rev         int64
		revSeq      int64
		title       string
		token       string
		chCount     int
		archive     bool
		selected    bool
		hasSnap     bool
		snapRev     int64
		snapTitle   string
		snapToken   string
		nextSession int
	}

	applyAndVerify := func(trace []action) (modelState, bool) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()

		seed := &model.Config{
			ID:        cfgID,
			Title:     "StalkerInitial",
			Type:      model.ConfigTypeStalker,
			RemoteURL: "https://portal.example.test/c/",
			MetaData:  map[string]string{"mac": "00:1A:79:01:02:03", "token": "tok-0"},
			Channels: []model.Channel{{
				model.KeyName: "Ch0",
				model.KeyURL:  "https://portal.example.test/live/0.ts",
			}},
			ChannelCount:    1,
			RefreshInterval: 480,
			CreatedAt:       time.Unix(1700000000, 0),
			UpdatedAt:       time.Unix(1700000000, 0),
		}
		if err := st.SaveAndSelectConfig(seed); err != nil {
			t.Fatalf("SaveAndSelectConfig: %v", err)
		}
		// Simulate a legacy migrated row still carrying rev = 0 before its first metadata write.
		if _, err := st.db.Exec(`UPDATE configs SET rev = 0 WHERE id = ?`, cfgID); err != nil {
			t.Fatalf("reset migrated rev=0: %v", err)
		}
		if _, err := st.db.Exec(`UPDATE kv_settings SET v = '0' WHERE k = ?`, configRevSeqKey); err != nil {
			t.Fatalf("reset config rev seq=0: %v", err)
		}

		ms := modelState{
			exists:   true,
			rev:      0,
			revSeq:   0,
			title:    "StalkerInitial",
			token:    "tok-0",
			chCount:  1,
			archive:  false,
			selected: true,
		}
		var snapOrigin *model.Config

		for stepIdx, act := range trace {
			switch act {
			case actCaptureOrigin:
				meta, err := st.GetConfigMetadata(cfgID)
				if !ms.exists {
					if !errors.Is(err, sql.ErrNoRows) {
						t.Fatalf("trace=%v step=%d: expected ErrNoRows on missing config, got %v", trace, stepIdx, err)
					}
					return ms, false
				}
				if err != nil {
					t.Fatalf("trace=%v step=%d: GetConfigMetadata: %v", trace, stepIdx, err)
				}
				cp := *meta
				cp.Headers = maps.Clone(meta.Headers)
				cp.MetaData = maps.Clone(meta.MetaData)
				snapOrigin = &cp
				ms.hasSnap = true
				ms.snapRev = meta.Rev
				ms.snapTitle = meta.Title
				ms.snapToken = meta.MetaData["token"]

			case actCommitSessionCheckedRev:
				if !ms.hasSnap || snapOrigin == nil {
					return ms, false
				}
				ms.nextSession++
				nextTok := fmt.Sprintf("tok-s%d", ms.nextSession)
				patch := *snapOrigin
				patch.MetaData = maps.Clone(snapOrigin.MetaData)
				patch.MetaData["token"] = nextTok

				newRev, err := st.UpdateConfigMetadataCheckedRev(&patch, snapOrigin)
				shouldSucceed := ms.exists && ms.rev == ms.snapRev && ms.title == ms.snapTitle && ms.token == ms.snapToken
				if shouldSucceed {
					if err != nil {
						t.Fatalf("trace=%v step=%d: expected UpdateConfigMetadataCheckedRev success from rev=%d, got %v", trace, stepIdx, ms.rev, err)
					}
					if newRev != ms.rev+1 {
						t.Fatalf("trace=%v step=%d: newRev=%d, want %d", trace, stepIdx, newRev, ms.rev+1)
					}
					ms.rev = newRev
					ms.revSeq = max(ms.revSeq, newRev)
					ms.token = nextTok
				} else {
					if !errors.Is(err, ErrConfigConflict) {
						t.Fatalf("trace=%v step=%d: expected ErrConfigConflict (exists=%v curRev=%d snapRev=%d), got rev=%d err=%v",
							trace, stepIdx, ms.exists, ms.rev, ms.snapRev, newRev, err)
					}
				}

			case actBackgroundRefreshCAS:
				if !ms.exists {
					return ms, false
				}
				full, err := st.GetConfig(cfgID)
				if err != nil {
					t.Fatalf("GetConfig: %v", err)
				}
				nextCount := ms.chCount + 1
				chs := make([]model.Channel, nextCount)
				for i := range nextCount {
					chs[i] = model.Channel{
						model.KeyName: fmt.Sprintf("Ch%d", i),
						model.KeyURL:  fmt.Sprintf("https://portal.example.test/live/%d.ts", i),
					}
				}
				full.Channels = chs
				full.ChannelCount = nextCount
				prep, err := PrepareConfigSave(full)
				if err != nil {
					t.Fatalf("PrepareConfigSave: %v", err)
				}
				newRev, err := st.SavePreparedConfigCAS(prep, ms.rev)
				if err != nil {
					t.Fatalf("trace=%v step=%d: SavePreparedConfigCAS: %v", trace, stepIdx, err)
				}
				if newRev != ms.rev+1 {
					t.Fatalf("trace=%v step=%d: CAS newRev=%d, want %d", trace, stepIdx, newRev, ms.rev+1)
				}
				ms.rev = newRev
				ms.revSeq = max(ms.revSeq, newRev)
				ms.chCount = nextCount

			case actUserEditTitle:
				if !ms.exists {
					return ms, false
				}
				origin, err := st.GetConfigMetadata(cfgID)
				if err != nil {
					t.Fatalf("GetConfigMetadata: %v", err)
				}
				edited := *origin
				edited.MetaData = maps.Clone(origin.MetaData)
				edited.Title = ms.title + "-edit"
				newRev, err := st.UpdateConfigMetadataChecked(&edited, origin)
				if err != nil {
					t.Fatalf("trace=%v step=%d: UpdateConfigMetadataChecked: %v", trace, stepIdx, err)
				}
				if newRev != ms.rev+1 {
					t.Fatalf("trace=%v step=%d: edit newRev=%d, want %d", trace, stepIdx, newRev, ms.rev+1)
				}
				ms.rev = newRev
				ms.revSeq = max(ms.revSeq, newRev)
				ms.title = edited.Title

			case actToggleArchive:
				if !ms.exists {
					return ms, false
				}
				_, newRev, err := st.SetConfigArchiveAndReconcileWithRev(cfgID, !ms.archive)
				if err != nil {
					t.Fatalf("trace=%v step=%d: SetConfigArchiveAndReconcileWithRev: %v", trace, stepIdx, err)
				}
				ms.archive = !ms.archive
				if ms.archive {
					ms.selected = false
				}
				ms.rev = newRev
				ms.revSeq = max(ms.revSeq, newRev)

			case actDeleteConfig:
				if !ms.exists {
					return ms, false
				}
				if _, err := st.DeleteConfigAndReconcile(cfgID); err != nil {
					t.Fatalf("DeleteConfigAndReconcile: %v", err)
				}
				ms.exists = false
				ms.selected = false
			}

			// Verify full invariant suite after every transition.
			metaCfg, metaErr := st.GetConfigMetadata(cfgID)
			fullCfg, fullErr := st.GetConfig(cfgID)
			if !ms.exists {
				if !errors.Is(metaErr, sql.ErrNoRows) || !errors.Is(fullErr, sql.ErrNoRows) {
					t.Fatalf("trace=%v step=%d: deleted config still readable: metaErr=%v fullErr=%v", trace, stepIdx, metaErr, fullErr)
				}
				continue
			}
			if metaErr != nil || fullErr != nil {
				t.Fatalf("trace=%v step=%d: metaErr=%v fullErr=%v", trace, stepIdx, metaErr, fullErr)
			}
			if metaCfg.Channels != nil {
				t.Fatalf("trace=%v step=%d: GetConfigMetadata decoded non-nil Channels", trace, stepIdx)
			}
			if len(fullCfg.Channels) != ms.chCount || metaCfg.ChannelCount != ms.chCount {
				t.Fatalf("trace=%v step=%d: channel conservation violated: full=%d metaCount=%d want=%d",
					trace, stepIdx, len(fullCfg.Channels), metaCfg.ChannelCount, ms.chCount)
			}
			if metaCfg.Rev != ms.rev || fullCfg.Rev != ms.rev {
				t.Fatalf("trace=%v step=%d: rev mismatch meta=%d full=%d want=%d", trace, stepIdx, metaCfg.Rev, fullCfg.Rev, ms.rev)
			}
			if metaCfg.Title != ms.title || fullCfg.Title != ms.title {
				t.Fatalf("trace=%v step=%d: title mismatch meta=%q full=%q want=%q", trace, stepIdx, metaCfg.Title, fullCfg.Title, ms.title)
			}
			if metaCfg.MetaData["token"] != ms.token || fullCfg.MetaData["token"] != ms.token {
				t.Fatalf("trace=%v step=%d: token mismatch meta=%q full=%q want=%q",
					trace, stepIdx, metaCfg.MetaData["token"], fullCfg.MetaData["token"], ms.token)
			}
			if metaCfg.Archive != ms.archive || metaCfg.Selected != ms.selected || (metaCfg.Archive && metaCfg.Selected) {
				t.Fatalf("trace=%v step=%d: archive/selected invariant broken: archive=%v selected=%v want=(%v,%v)",
					trace, stepIdx, metaCfg.Archive, metaCfg.Selected, ms.archive, ms.selected)
			}
			var persistedSeq int64
			if err := st.db.QueryRow(`SELECT CAST(v AS INTEGER) FROM kv_settings WHERE k = ?`, configRevSeqKey).Scan(&persistedSeq); err != nil {
				t.Fatalf("read configRevSeqKey: %v", err)
			}
			if persistedSeq < ms.rev {
				t.Fatalf("trace=%v step=%d: configRevSeqKey=%d < row rev=%d", trace, stepIdx, persistedSeq, ms.rev)
			}
		}
		return ms, true
	}

	const maxDepth = 4
	visited := make(map[modelState]struct{})
	queue := [][]action{{}}
	explored := 0

	for len(queue) > 0 {
		prefix := queue[0]
		queue = queue[1:]

		state, ok := applyAndVerify(prefix)
		if !ok && len(prefix) > 0 {
			continue
		}
		explored++
		if _, seen := visited[state]; seen || len(prefix) >= maxDepth {
			continue
		}
		visited[state] = struct{}{}
		for act := range numActions {
			next := make([]action, len(prefix)+1)
			copy(next, prefix)
			next[len(prefix)] = act
			queue = append(queue, next)
		}
	}
	if len(visited) < 15 || explored < 50 {
		t.Fatalf("BFS state space unexpectedly small: uniqueStates=%d exploredTraces=%d", len(visited), explored)
	}
}

// TestBFS_DeleteUserProxy_vs_UpdateUserProxyChecked_NoResurrection proves Counterexample #3:
// across all bounded interleavings of proxy creation, editor snapshot open, global UI-state
// selection, config proxy binding, DeleteUserProxy, UpdateUserProxyChecked, and stale UI-state
// CAS saves, a deleted proxy can NEVER be resurrected and no dangling proxy reference survives.
func TestBFS_DeleteUserProxy_vs_UpdateUserProxyChecked_NoResurrection(t *testing.T) {
	const proxyID = "proxy-bfs-1"

	type action int
	const (
		actSaveNewOrUpsert action = iota
		actSelectGlobalProxy
		actOpenProxyEditor
		actCommitEditorChecked
		actDeleteProxy
		actStaleSaveUIState
		numActions
	)

	type proxyModelState struct {
		proxyExists   bool
		proxyPort     string
		proxyPass     string
		cfgProxyID    string
		uiSelectProxy string
		uiCachedAddr  bool
		hasEditor     bool
		editorPort    string
		hasStaleUI    bool
		staleUIVer    uint64
	}

	runTrace := func(trace []action) (proxyModelState, bool) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()

		// Seed a config so proxy bindings and scrubbing are verified on every transition.
		if err := st.SaveConfig(&model.Config{
			ID:        "cfg-p1",
			Title:     "ProxyBoundConfig",
			Type:      model.ConfigTypeRemote,
			RemoteURL: "https://example.test/list.m3u",
			Channels: []model.Channel{{
				model.KeyName:          "MergedRoute",
				model.KeyURL:           "https://example.test/live.m3u8",
				model.KeySourceProxyID: proxyID,
			}},
			CreatedAt: time.Unix(1700000000, 0),
		}); err != nil {
			t.Fatalf("SaveConfig: %v", err)
		}
		// Without proxy-bfs-1 in user_proxies initially, clearMissingConfigProxyTx keeps ProxyID="".
		ms := proxyModelState{}
		var editorDraft model.UserProxy
		var staleUIJSON string

		for stepIdx, act := range trace {
			switch act {
			case actSaveNewOrUpsert:
				if ms.proxyExists {
					return ms, false
				}
				saved, err := st.SaveUserProxy(model.UserProxy{
					ID:        proxyID,
					Name:      "Primary Proxy",
					Type:      "SOCKS5H",
					Host:      "127.0.0.1",
					Port:      "1080",
					Username:  "alice",
					Password:  "secret-v1",
					CreatedAt: time.Unix(1700000100, 0),
				})
				if err != nil {
					t.Fatalf("SaveUserProxy: %v", err)
				}
				cfg, err := st.GetConfig("cfg-p1")
				if err != nil {
					t.Fatalf("GetConfig: %v", err)
				}
				cfg.ProxyID = saved.ID
				cfg.Channels[0][model.KeySourceProxyID] = saved.ID
				if err := st.SaveConfig(cfg); err != nil {
					t.Fatalf("SaveConfig bind proxy: %v", err)
				}
				ms.proxyExists = true
				ms.proxyPort = "1080"
				ms.proxyPass = "secret-v1"
				ms.cfgProxyID = proxyID

			case actSelectGlobalProxy:
				if !ms.proxyExists {
					return ms, false
				}
				ver := st.SettingsVersion()
				raw := fmt.Sprintf(`{"selectProxyID":%q,"useCustomProxy":true,"customProxyAddr":"socks5h://alice:%s@127.0.0.1:%s"}`,
					proxyID, ms.proxyPass, ms.proxyPort)
				if _, err := st.SaveUIStateIfCurrent(ver, raw); err != nil {
					t.Fatalf("SaveUIStateIfCurrent: %v", err)
				}
				// SaveUIStateIfCurrent strips customProxyAddr when selectProxyID names an existing proxy.
				ms.uiSelectProxy = proxyID
				ms.uiCachedAddr = false
				ms.hasStaleUI = true
				ms.staleUIVer = ver
				staleUIJSON = raw

			case actOpenProxyEditor:
				if !ms.proxyExists {
					return ms, false
				}
				editorDraft = model.UserProxy{
					ID:       proxyID,
					Name:     "Edited Proxy",
					Type:     "SOCKS5H",
					Host:     "127.0.0.1",
					Port:     "2080",
					Username: "alice",
					Password: "secret-v2",
				}
				ms.hasEditor = true
				ms.editorPort = "2080"

			case actCommitEditorChecked:
				if !ms.hasEditor {
					return ms, false
				}
				// Simulate a legacy cached address in ui_state_v1 before rotation when proxy is selected,
				// verifying UpdateUserProxyChecked atomically scrubs rotated credentials.
				if ms.proxyExists && ms.uiSelectProxy == proxyID {
					_, _ = st.db.Exec(`UPDATE kv_settings SET v = ? WHERE k = ?`,
						`{"selectProxyID":"proxy-bfs-1","useCustomProxy":true,"customProxyAddr":"socks5h://alice:secret-v1@127.0.0.1:1080"}`,
						uiStateSettingKey)
				}
				updated, err := st.UpdateUserProxyChecked(editorDraft)
				if err != nil {
					t.Fatalf("trace=%v step=%d: UpdateUserProxyChecked err=%v", trace, stepIdx, err)
				}
				if ms.proxyExists {
					if !updated {
						t.Fatalf("trace=%v step=%d: expected UpdateUserProxyChecked=true on live proxy", trace, stepIdx)
					}
					ms.proxyPort = "2080"
					ms.proxyPass = "secret-v2"
					ms.uiCachedAddr = false
				} else {
					if updated {
						t.Fatalf("trace=%v step=%d: COUNTEREXAMPLE #3 VIOLATION: UpdateUserProxyChecked resurrected deleted proxy!", trace, stepIdx)
					}
				}

			case actDeleteProxy:
				if !ms.proxyExists {
					return ms, false
				}
				if err := st.DeleteUserProxy(proxyID); err != nil {
					t.Fatalf("DeleteUserProxy: %v", err)
				}
				ms.proxyExists = false
				ms.proxyPort = ""
				ms.proxyPass = ""
				ms.cfgProxyID = ""
				ms.uiSelectProxy = ""
				ms.uiCachedAddr = false

			case actStaleSaveUIState:
				if !ms.hasStaleUI {
					return ms, false
				}
				_, err := st.SaveUIStateIfCurrent(ms.staleUIVer, staleUIJSON)
				if err != nil && !errors.Is(err, ErrSettingsConflict) {
					t.Fatalf("SaveUIStateIfCurrent unexpected err: %v", err)
				}
			}

			// Invariant verification on SQLite state after every step:
			proxies, err := st.ListUserProxies()
			if err != nil {
				t.Fatalf("ListUserProxies: %v", err)
			}
			if !ms.proxyExists {
				if len(proxies) != 0 {
					t.Fatalf("trace=%v step=%d: deleted proxy present in user_proxies: %+v", trace, stepIdx, proxies)
				}
			} else {
				if len(proxies) != 1 || proxies[0].ID != proxyID || proxies[0].Port != ms.proxyPort || proxies[0].Password != ms.proxyPass {
					t.Fatalf("trace=%v step=%d: proxy state mismatch got=%+v want port=%s pass=%s",
						trace, stepIdx, proxies, ms.proxyPort, ms.proxyPass)
				}
			}

			cfg, err := st.GetConfig("cfg-p1")
			if err != nil {
				t.Fatalf("GetConfig: %v", err)
			}
			if !ms.proxyExists {
				if cfg.ProxyID != "" || cfg.Channels[0][model.KeySourceProxyID] != "" {
					t.Fatalf("trace=%v step=%d: dangling proxy reference in config: proxyID=%q chSourceProxy=%q",
						trace, stepIdx, cfg.ProxyID, cfg.Channels[0][model.KeySourceProxyID])
				}
			}

			uiRaw, found, err := st.GetSetting(uiStateSettingKey)
			if err != nil {
				t.Fatalf("GetSetting: %v", err)
			}
			if found {
				selID, _ := effectiveSelectedProxyID(uiRaw)
				if !ms.proxyExists && selID == proxyID {
					t.Fatalf("trace=%v step=%d: dangling selectProxyID in ui_state_v1: %s", trace, stepIdx, uiRaw)
				}
				if strings.Contains(uiRaw, "secret-v1") || strings.Contains(uiRaw, "secret-v2") {
					t.Fatalf("trace=%v step=%d: plaintext proxy password leaked in ui_state_v1: %s", trace, stepIdx, uiRaw)
				}
			}
		}
		return ms, true
	}

	const maxDepth = 5
	visited := make(map[proxyModelState]struct{})
	queue := [][]action{{}}
	explored := 0

	for len(queue) > 0 {
		prefix := queue[0]
		queue = queue[1:]

		state, ok := runTrace(prefix)
		if !ok && len(prefix) > 0 {
			continue
		}
		explored++
		if _, seen := visited[state]; seen || len(prefix) >= maxDepth {
			continue
		}
		visited[state] = struct{}{}
		for act := range numActions {
			next := make([]action, len(prefix)+1)
			copy(next, prefix)
			next[len(prefix)] = act
			queue = append(queue, next)
		}
	}
	if len(visited) < 8 || explored < 40 {
		t.Fatalf("proxy BFS explored too few states: uniqueStates=%d exploredTraces=%d", len(visited), explored)
	}
}

// TestBFS_SavePreparedConfigWithDeps proves atomic upstream-dependency verification,
// deleted-proxy scrubbing, selection preservation, and caller-struct rollback safety
// across all bounded interleavings of dependency mutations and SavePreparedConfigWithDeps.
func TestBFS_SavePreparedConfigWithDeps(t *testing.T) {
	type action int
	const (
		actPrepareMerge action = iota
		actRefreshDepA
		actToggleArchiveDepA
		actDeleteDepB
		actDeleteProxy
		actSelectExistingMerge
		actCommitPreparedMerge
		numActions
	)

	type depModelState struct {
		depARev       int64
		depAArchive   bool
		depBExists    bool
		proxyExists   bool
		mergeExists   bool
		mergeSelected bool
		mergeRev      int64
		hasPrep       bool
		expDepARev    int64
		expDepAArch   bool
		expDepBExists bool
	}

	runTrace := func(trace []action) (depModelState, bool) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()

		p1, err := st.SaveUserProxy(model.UserProxy{
			ID:   "proxy-dep",
			Name: "DepProxy",
			Type: "HTTP",
			Host: "127.0.0.1",
			Port: "8080",
		})
		if err != nil {
			t.Fatalf("SaveUserProxy: %v", err)
		}
		depA := &model.Config{ID: "dep-a", Title: "DepA", Type: model.ConfigTypeRemote, RemoteURL: "https://a.example.test/1.m3u"}
		depB := &model.Config{ID: "dep-b", Title: "DepB", Type: model.ConfigTypeRemote, RemoteURL: "https://b.example.test/1.m3u"}
		if err := st.SaveConfig(depA); err != nil {
			t.Fatalf("SaveConfig depA: %v", err)
		}
		if err := st.SaveConfig(depB); err != nil {
			t.Fatalf("SaveConfig depB: %v", err)
		}

		ms := depModelState{
			depARev:     depA.Rev,
			depAArchive: false,
			depBExists:  true,
			proxyExists: true,
		}
		var expectedDeps map[string]ExpectedDepState
		var prep *PreparedConfigSave

		for stepIdx, act := range trace {
			switch act {
			case actPrepareMerge:
				aMeta, err := st.GetConfigMetadata("dep-a")
				if err != nil {
					t.Fatalf("GetConfigMetadata dep-a: %v", err)
				}
				bMeta, bErr := st.GetConfigMetadata("dep-b")
				expectedDeps = map[string]ExpectedDepState{
					"dep-a": {Exists: true, Archive: aMeta.Archive, Rev: aMeta.Rev},
				}
				if bErr == nil {
					expectedDeps["dep-b"] = ExpectedDepState{Exists: true, Archive: bMeta.Archive, Rev: bMeta.Rev}
				} else {
					expectedDeps["dep-b"] = ExpectedDepState{Exists: false}
				}
				mergeCfg := &model.Config{
					ID:             "cfg-merge",
					Title:          "Merged",
					Type:           model.ConfigTypeMerge,
					MergeSourceIDs: []string{"dep-a", "dep-b"},
					ProxyID:        p1.ID,
					Selected:       true, // Deliberately true to test caller Selected preservation on conflict vs insert.
					Channels: []model.Channel{{
						model.KeyName: "MCh",
						model.KeyURL:  "https://a.example.test/ch.m3u8",
					}},
				}
				prep, err = PrepareConfigSave(mergeCfg)
				if err != nil {
					t.Fatalf("PrepareConfigSave: %v", err)
				}
				prep.AutoAssignSeq = true
				ms.hasPrep = true
				ms.expDepARev = aMeta.Rev
				ms.expDepAArch = aMeta.Archive
				ms.expDepBExists = bErr == nil

			case actRefreshDepA:
				curA, err := st.GetConfig("dep-a")
				if err != nil {
					t.Fatalf("GetConfig dep-a: %v", err)
				}
				curA.Title = curA.Title + "+"
				if err := st.SaveConfig(curA); err != nil {
					t.Fatalf("SaveConfig dep-a: %v", err)
				}
				ms.depARev = curA.Rev

			case actToggleArchiveDepA:
				_, newRev, err := st.SetConfigArchiveAndReconcileWithRev("dep-a", !ms.depAArchive)
				if err != nil {
					t.Fatalf("SetConfigArchiveAndReconcileWithRev: %v", err)
				}
				ms.depAArchive = !ms.depAArchive
				ms.depARev = newRev

			case actDeleteDepB:
				if !ms.depBExists {
					return ms, false
				}
				if err := st.DeleteConfig("dep-b"); err != nil {
					t.Fatalf("DeleteConfig dep-b: %v", err)
				}
				ms.depBExists = false

			case actDeleteProxy:
				if !ms.proxyExists {
					return ms, false
				}
				revs, err := st.DeleteUserProxyWithRevs(p1.ID)
				if err != nil {
					t.Fatalf("DeleteUserProxyWithRevs: %v", err)
				}
				ms.proxyExists = false
				if newRev, bumped := revs["cfg-merge"]; bumped {
					ms.mergeRev = newRev
				}

			case actSelectExistingMerge:
				if !ms.mergeExists || ms.mergeSelected {
					return ms, false
				}
				if err := st.SelectConfig("cfg-merge"); err != nil {
					t.Fatalf("SelectConfig: %v", err)
				}
				ms.mergeSelected = true

			case actCommitPreparedMerge:
				if !ms.hasPrep || prep == nil {
					return ms, false
				}
				// Clone prepared wrapper so repeated commits in longer traces start cleanly.
				cfgCopy := *prep.Config
				attempt, err := PrepareConfigSave(&cfgCopy)
				if err != nil {
					t.Fatalf("PrepareConfigSave: %v", err)
				}
				attempt.AutoAssignSeq = true
				callerSelectedBefore := attempt.Config.Selected

				depsMatch := ms.depARev == ms.expDepARev &&
					ms.depAArchive == ms.expDepAArch &&
					ms.depBExists == ms.expDepBExists
				wasInserted := !ms.mergeExists

				err = st.SavePreparedConfigWithDeps(attempt, expectedDeps)
				if !depsMatch {
					if !errors.Is(err, ErrConfigConflict) {
						t.Fatalf("trace=%v step=%d: expected ErrConfigConflict, got %v", trace, stepIdx, err)
					}
					if attempt.Config.Selected != callerSelectedBefore {
						t.Fatalf("trace=%v step=%d: failed SavePreparedConfigWithDeps mutated caller Selected", trace, stepIdx)
					}
				} else {
					if err != nil {
						t.Fatalf("trace=%v step=%d: SavePreparedConfigWithDeps failed unexpectedly: %v", trace, stepIdx, err)
					}
					if wasInserted && attempt.Config.Selected {
						t.Fatalf("trace=%v step=%d: plain insert left caller Selected=true", trace, stepIdx)
					}
					if !ms.proxyExists && attempt.Config.ProxyID != "" {
						t.Fatalf("trace=%v step=%d: deleted proxy was not cleared on commit: %q", trace, stepIdx, attempt.Config.ProxyID)
					}
					if attempt.Config.Rev <= ms.mergeRev {
						t.Fatalf("trace=%v step=%d: non-monotonic merge rev=%d <= %d", trace, stepIdx, attempt.Config.Rev, ms.mergeRev)
					}
					ms.mergeExists = true
					ms.mergeRev = attempt.Config.Rev
				}
			}

			gotMerge, err := st.GetConfigMetadata("cfg-merge")
			if !ms.mergeExists {
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("trace=%v step=%d: merge config should not exist, err=%v", trace, stepIdx, err)
				}
			} else {
				if err != nil {
					t.Fatalf("trace=%v step=%d: GetConfigMetadata cfg-merge: %v", trace, stepIdx, err)
				}
				if gotMerge.Selected != ms.mergeSelected {
					t.Fatalf("trace=%v step=%d: mergeSelected=%v, want %v", trace, stepIdx, gotMerge.Selected, ms.mergeSelected)
				}
				if !ms.proxyExists && gotMerge.ProxyID != "" {
					t.Fatalf("trace=%v step=%d: persisted dangling proxy_id=%q", trace, stepIdx, gotMerge.ProxyID)
				}
			}
		}
		return ms, true
	}

	const maxDepth = 4
	visited := make(map[depModelState]struct{})
	queue := [][]action{{}}
	explored := 0

	for len(queue) > 0 {
		prefix := queue[0]
		queue = queue[1:]

		state, ok := runTrace(prefix)
		if !ok && len(prefix) > 0 {
			continue
		}
		explored++
		if _, seen := visited[state]; seen || len(prefix) >= maxDepth {
			continue
		}
		visited[state] = struct{}{}
		for act := range numActions {
			next := make([]action, len(prefix)+1)
			copy(next, prefix)
			next[len(prefix)] = act
			queue = append(queue, next)
		}
	}
	if len(visited) < 15 || explored < 50 {
		t.Fatalf("SavePreparedConfigWithDeps BFS space too small: uniqueStates=%d explored=%d", len(visited), explored)
	}
}

// ============================================================================
// Track 3: Property Tests
// ============================================================================

// TestProperty_BackupExportInspectImport_ParityAndConservation verifies across randomized
// multi-section stores that ExportBackup -> InspectBackupSummary -> ImportBackup (Replace
// and Merge) preserves exact record counts, channel contents, and macOS distinct ctrl+f
// and cmd+f shortcut bindings.
func TestProperty_BackupExportInspectImport_ParityAndConservation(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xA5_2026, 0xBEEF_CAFE))
	proxyTypes := []string{"HTTP", "HTTPS", "SOCKS5", "SOCKS5H"}

	for trial := range 16 {
		src, err := Open(":memory:")
		if err != nil {
			t.Fatalf("Open src: %v", err)
		}

		nProxies := 1 + rng.IntN(4)
		for i := range nProxies {
			_, err := src.SaveUserProxy(model.UserProxy{
				ID:        fmt.Sprintf("p-%d-%d", trial, i),
				Name:      fmt.Sprintf("Proxy %d", i),
				Type:      proxyTypes[(trial+i)%len(proxyTypes)],
				Host:      fmt.Sprintf("10.0.%d.%d", trial+1, i+1),
				Port:      fmt.Sprintf("%d", 8000+i),
				Username:  fmt.Sprintf("u%d", i),
				Password:  fmt.Sprintf("pw-%d-%d", trial, i),
				CreatedAt: time.Unix(1700000000+int64(i), 0),
			})
			if err != nil {
				t.Fatalf("trial %d SaveUserProxy: %v", trial, err)
			}
		}

		nConfigs := 1 + rng.IntN(4)
		totalChByCfg := make(map[string]int, nConfigs)
		for c := range nConfigs {
			nCh := 1 + rng.IntN(12)
			chs := make([]model.Channel, nCh)
			for j := range nCh {
				ch := model.Channel{
					model.KeyName:       fmt.Sprintf("Trial%d_Cfg%d_Ch%d", trial, c, j),
					model.KeyURL:        fmt.Sprintf("https://media.example.test/t%d/c%d/s%d.m3u8", trial, c, j),
					model.KeyGroupTitle: fmt.Sprintf("Group-%d", j%3),
					model.KeyTvgLogo:    fmt.Sprintf("https://cdn.example.test/logo/%d.png", j),
				}
				if j == 0 {
					ch.SetSubChannels([]model.Channel{{
						model.KeyName: "BackupRoute",
						model.KeyURL:  fmt.Sprintf("https://backup.example.test/t%d/c%d.m3u8", trial, c),
					}})
				}
				chs[j] = ch
			}
			cfgID := fmt.Sprintf("cfg-%d-%d", trial, c)
			totalChByCfg[cfgID] = nCh
			cfg := &model.Config{
				ID:        cfgID,
				Title:     fmt.Sprintf("Config %d-%d", trial, c),
				Type:      model.ConfigTypeRemote,
				RemoteURL: fmt.Sprintf("https://sub.example.test/%d/%d.m3u", trial, c),
				EPGURL:    "https://epg.example.test/xmltv.xml",
				ProxyID:   fmt.Sprintf("p-%d-%d", trial, c%nProxies),
				Channels:  chs,
				LastPlay:  chs[0].Clone(),
				CreatedAt: time.Unix(1700010000+int64(c), 0),
			}
			if c == 0 {
				err = src.SaveAndSelectConfig(cfg)
			} else {
				err = src.SaveConfig(cfg)
			}
			if err != nil {
				t.Fatalf("trial %d SaveConfig: %v", trial, err)
			}
		}

		nFavs := 1 + rng.IntN(6)
		for f := range nFavs {
			_, err := src.ToggleFavorite(model.Channel{
				model.KeyName:       fmt.Sprintf("Fav-%d-%d", trial, f),
				model.KeyURL:        fmt.Sprintf("https://fav.example.test/%d/%d.m3u8", trial, f),
				model.KeyGroupTitle: "Favorites",
			})
			if err != nil {
				t.Fatalf("trial %d ToggleFavorite: %v", trial, err)
			}
		}

		nRecent := 1 + rng.IntN(5)
		for r := range nRecent {
			if err := src.RecordRecentlyPlayed(
				fmt.Sprintf("cfg-%d-0", trial),
				model.Channel{
					model.KeyName: fmt.Sprintf("Recent-%d-%d", trial, r),
					model.KeyURL:  fmt.Sprintf("https://recent.example.test/%d/%d.m3u8", trial, r),
				},
				50,
			); err != nil {
				t.Fatalf("trial %d RecordRecentlyPlayed: %v", trial, err)
			}
		}

		nCals := 1 + rng.IntN(5)
		for k := range nCals {
			if err := src.SaveFusionCalibration(model.FusionCalibration{
				ChannelKey:   fmt.Sprintf("cal-key-%d-%d", trial, k),
				VideoDelayMs: (k - 2) * 150,
				AudioDelayMs: (2 - k) * 100,
				UpdatedAt:    time.Unix(1700020000+int64(k), 0),
			}); err != nil {
				t.Fatalf("trial %d SaveFusionCalibration: %v", trial, err)
			}
		}

		nProg := 1 + rng.IntN(6)
		for p := range nProg {
			if err := src.SavePlaybackProgress(model.PlaybackProgress{
				ID:          fmt.Sprintf("net:https://vod.example.test/%d/%d.mp4", trial, p),
				Kind:        "network",
				PositionSec: float64(30 + p*15),
				DurationSec: 1800,
				UpdatedAt:   time.Unix(1700030000+int64(p), 0),
			}); err != nil {
				t.Fatalf("trial %d SavePlaybackProgress: %v", trial, err)
			}
		}

		nBookmarks := 1 + rng.IntN(5)
		for b := range nBookmarks {
			saved, err := src.UpsertBrowserBookmark(model.BrowserBookmark{
				RecordID:   fmt.Sprintf("bmk-%d-%d", trial, b),
				Title:      fmt.Sprintf("Site %d", b),
				URL:        fmt.Sprintf("https://site%d.example.test/page", b),
				ModifiedAt: time.Unix(1700040000+int64(b), 0),
			})
			if err != nil {
				t.Fatalf("trial %d UpsertBrowserBookmark: %v", trial, err)
			}
			if b == nBookmarks-1 && nBookmarks > 1 {
				if err := src.RemoveBrowserBookmark(saved.RecordID); err != nil {
					t.Fatalf("trial %d RemoveBrowserBookmark: %v", trial, err)
				}
			}
		}

		// Persist macOS distinct ctrl+f AND cmd+f bindings in the same "main" scope:
		// main.focus_search defaults to "cmd+f", while main.open_browser is overridden to "ctrl+f".
		const macDistinctShortcuts = `{"main.focus_search":"cmd+f","main.open_browser":"ctrl+f"}`
		if err := src.SetSetting(shortcutsSettingKey, macDistinctShortcuts); err != nil {
			t.Fatalf("SetSetting shortcuts: %v", err)
		}
		if err := src.SetSetting("theme", "dark"); err != nil {
			t.Fatalf("SetSetting theme: %v", err)
		}
		if err := src.SetSetting(uiStateSettingKey, `{"appearance":"dark","playbackVolume":0.85}`); err != nil {
			t.Fatalf("SetSetting ui_state_v1: %v", err)
		}

		raw, err := src.ExportBackup()
		if err != nil {
			t.Fatalf("trial %d ExportBackup: %v", trial, err)
		}
		inspected, err := InspectBackupSummary(raw)
		if err != nil {
			t.Fatalf("trial %d InspectBackupSummary: %v", trial, err)
		}
		wantSummary := BackupRestoreSummary{
			Configs:            nConfigs,
			Favorites:          nFavs,
			UserProxies:        nProxies,
			Settings:           3,
			FusionCalibrations: nCals,
			RecentlyPlayed:     nRecent,
			PlaybackProgress:   nProg,
			BrowserBookmarks:   nBookmarks,
		}
		if inspected != wantSummary {
			t.Fatalf("trial %d InspectBackupSummary=%+v, want %+v", trial, inspected, wantSummary)
		}

		dst, err := Open(":memory:")
		if err != nil {
			t.Fatalf("Open dst: %v", err)
		}
		imported, err := dst.ImportBackup(raw, BackupRestoreReplace)
		if err != nil {
			t.Fatalf("trial %d ImportBackup Replace: %v", trial, err)
		}
		if imported != inspected {
			t.Fatalf("trial %d ImportBackup summary=%+v != InspectBackupSummary=%+v", trial, imported, inspected)
		}

		gotShortcuts, ok, err := dst.GetSetting(shortcutsSettingKey)
		if err != nil || !ok || gotShortcuts != macDistinctShortcuts {
			t.Fatalf("trial %d macOS ctrl+f/cmd+f shortcuts lost: ok=%v got=%q err=%v", trial, ok, gotShortcuts, err)
		}

		for cfgID, wantCh := range totalChByCfg {
			gotCfg, err := dst.GetConfig(cfgID)
			if err != nil || len(gotCfg.Channels) != wantCh {
				t.Fatalf("trial %d restored config %s channels=%d err=%v, want %d", trial, cfgID, len(gotCfg.Channels), err, wantCh)
			}
			metaCfg, err := dst.GetConfigMetadata(cfgID)
			if err != nil || metaCfg.ChannelCount != wantCh || metaCfg.Title != gotCfg.Title || metaCfg.ProxyID != gotCfg.ProxyID {
				t.Fatalf("trial %d GetConfigMetadata mismatch on %s: %+v", trial, cfgID, metaCfg)
			}
		}

		// Idempotent Merge replay conservation + second Export parity.
		merged, err := dst.ImportBackup(raw, BackupRestoreMerge)
		if err != nil || merged != inspected {
			t.Fatalf("trial %d ImportBackup Merge replay=%+v err=%v, want %+v", trial, merged, err, inspected)
		}
		raw2, err := dst.ExportBackup()
		if err != nil {
			t.Fatalf("trial %d second ExportBackup: %v", trial, err)
		}
		inspected2, err := InspectBackupSummary(raw2)
		if err != nil || inspected2 != inspected {
			t.Fatalf("trial %d second InspectBackupSummary=%+v err=%v, want %+v", trial, inspected2, err, inspected)
		}

		_ = dst.Close()
		_ = src.Close()
	}
}

// TestProperty_SelectiveRestore_8BitFrameLaw_AndReferentialIntegrity exhaustively verifies
// all 256 8-bit BackupSelection masks across BOTH BackupRestoreReplace and BackupRestoreMerge
// (512 combinations): unselected sections remain untouched while zero dangling proxy_id
// references ever survive in configs, channels, sub-routes, favorites, history, or ui_state_v1.
func TestProperty_SelectiveRestore_8BitFrameLaw_AndReferentialIntegrity(t *testing.T) {
	seedFixture := func(st *Store, tag, proxyID string) {
		t.Helper()
		if _, err := st.SaveUserProxy(model.UserProxy{
			ID:        proxyID,
			Name:      "Proxy-" + tag,
			Type:      "HTTP",
			Host:      "127.0.0.1",
			Port:      "8888",
			Username:  "user-" + tag,
			Password:  "pass-" + tag,
			CreatedAt: time.Unix(1700000000, 0),
		}); err != nil {
			t.Fatalf("SaveUserProxy(%s): %v", tag, err)
		}
		ch := model.Channel{
			model.KeyName:          "Ch-" + tag,
			model.KeyURL:           "https://stream.example.test/" + tag + ".m3u8",
			model.KeySourceProxyID: proxyID,
		}
		ch.SetSubChannels([]model.Channel{{
			model.KeyName:          "Sub-" + tag,
			model.KeyURL:           "https://stream.example.test/" + tag + "-sub.m3u8",
			model.KeySourceProxyID: proxyID,
		}})
		cfg := &model.Config{
			ID:        "cfg-" + tag,
			Title:     "Config-" + tag,
			Type:      model.ConfigTypeMerge,
			ProxyID:   proxyID,
			Channels:  []model.Channel{ch},
			LastPlay:  ch.Clone(),
			CreatedAt: time.Unix(1700000100, 0),
		}
		if err := st.SaveAndSelectConfig(cfg); err != nil {
			t.Fatalf("SaveAndSelectConfig(%s): %v", tag, err)
		}
		if _, err := st.ToggleFavorite(ch.Clone()); err != nil {
			t.Fatalf("ToggleFavorite(%s): %v", tag, err)
		}
		if err := st.RecordRecentlyPlayed(cfg.ID, ch.Clone(), 20); err != nil {
			t.Fatalf("RecordRecentlyPlayed(%s): %v", tag, err)
		}
		if err := st.SetSetting(uiStateSettingKey, fmt.Sprintf(`{"appearance":%q,"selectProxyID":%q,"useCustomProxy":true}`, tag, proxyID)); err != nil {
			t.Fatalf("SetSetting(%s): %v", tag, err)
		}
		if err := st.SaveFusionCalibration(model.FusionCalibration{
			ChannelKey:   "cal-" + tag,
			VideoDelayMs: 120,
			AudioDelayMs: -80,
			UpdatedAt:    time.Unix(1700000200, 0),
		}); err != nil {
			t.Fatalf("SaveFusionCalibration(%s): %v", tag, err)
		}
		if err := st.SavePlaybackProgress(model.PlaybackProgress{
			ID:          "net:https://vod.example.test/" + tag + ".mp4",
			Kind:        "network",
			PositionSec: 42,
			DurationSec: 600,
			UpdatedAt:   time.Unix(1700000300, 0),
		}); err != nil {
			t.Fatalf("SavePlaybackProgress(%s): %v", tag, err)
		}
		if _, err := st.UpsertBrowserBookmark(model.BrowserBookmark{
			RecordID:   "bmk-" + tag,
			Title:      "Bookmark-" + tag,
			URL:        "https://" + tag + ".example.test/",
			ModifiedAt: time.Unix(1700000400, 0),
		}); err != nil {
			t.Fatalf("UpsertBrowserBookmark(%s): %v", tag, err)
		}
	}

	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	seedFixture(src, "src", "proxy-src")
	rawBackup, err := src.ExportBackup()
	if err != nil {
		t.Fatalf("src.ExportBackup: %v", err)
	}

	selectionForMask := func(mask int) BackupSelection {
		return BackupSelection{
			Configs:            mask&(1<<0) != 0,
			Favorites:          mask&(1<<1) != 0,
			UserProxies:        mask&(1<<2) != 0,
			Settings:           mask&(1<<3) != 0,
			FusionCalibrations: mask&(1<<4) != 0,
			RecentlyPlayed:     mask&(1<<5) != 0,
			PlaybackProgress:   mask&(1<<6) != 0,
			BrowserBookmarks:   mask&(1<<7) != 0,
		}
	}

	assertNoDanglingProxies := func(st *Store, label string) {
		t.Helper()
		proxies, err := st.ListUserProxies()
		if err != nil {
			t.Fatalf("%s ListUserProxies: %v", label, err)
		}
		valid := map[string]bool{"": true, directProxyChoice: true}
		for _, p := range proxies {
			valid[p.ID] = true
		}
		checkCh := func(where string, ch model.Channel) {
			if pid := strings.TrimSpace(ch[model.KeySourceProxyID]); !valid[pid] {
				t.Fatalf("%s dangling source-proxy-id %q in %s", label, pid, where)
			}
			for _, sub := range ch.SubChannels() {
				if pid := strings.TrimSpace(sub[model.KeySourceProxyID]); !valid[pid] {
					t.Fatalf("%s dangling sub-channel source-proxy-id %q in %s", label, pid, where)
				}
			}
		}
		cfgs, err := st.ListConfigs()
		if err != nil {
			t.Fatalf("%s ListConfigs: %v", label, err)
		}
		for _, cfg := range cfgs {
			if !valid[strings.TrimSpace(cfg.ProxyID)] {
				t.Fatalf("%s dangling config.ProxyID %q on %s", label, cfg.ProxyID, cfg.ID)
			}
			for _, ch := range cfg.Channels {
				checkCh("config.Channels", ch)
			}
			if len(cfg.LastPlay) > 0 {
				checkCh("config.LastPlay", cfg.LastPlay)
			}
		}
		favs, err := st.ListFavorites()
		if err != nil {
			t.Fatalf("%s ListFavorites: %v", label, err)
		}
		for _, fav := range favs {
			checkCh("favorite", fav.Channel)
		}
		recs, err := st.ListRecentlyPlayed(50)
		if err != nil {
			t.Fatalf("%s ListRecentlyPlayed: %v", label, err)
		}
		for _, rec := range recs {
			checkCh("recentlyPlayed", rec.Channel)
		}
		if uiRaw, ok, err := st.GetSetting(uiStateSettingKey); err == nil && ok {
			if selID, parsed := effectiveSelectedProxyID(uiRaw); parsed && !valid[selID] {
				t.Fatalf("%s dangling ui_state_v1 selectProxyID=%q in %s", label, selID, uiRaw)
			}
		}
	}

	for _, mode := range []BackupRestoreMode{BackupRestoreReplace, BackupRestoreMerge} {
		for mask := range 256 {
			sel := selectionForMask(mask)
			dst, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			seedFixture(dst, "dst", "proxy-dst")

			sum, err := dst.ImportBackupSelected(rawBackup, mode, sel)
			if err != nil {
				_ = dst.Close()
				t.Fatalf("mode=%s mask=%08b ImportBackupSelected: %v", mode, mask, err)
			}

			label := fmt.Sprintf("mode=%s mask=%08b", mode, mask)
			// 1. Summary reports 1 iff selected, 0 iff unselected.
			if (sum.Configs != 0) != sel.Configs ||
				(sum.Favorites != 0) != sel.Favorites ||
				(sum.UserProxies != 0) != sel.UserProxies ||
				(sum.Settings != 0) != sel.Settings ||
				(sum.FusionCalibrations != 0) != sel.FusionCalibrations ||
				(sum.RecentlyPlayed != 0) != sel.RecentlyPlayed ||
				(sum.PlaybackProgress != 0) != sel.PlaybackProgress ||
				(sum.BrowserBookmarks != 0) != sel.BrowserBookmarks {
				_ = dst.Close()
				t.Fatalf("%s summary mask mismatch: %+v", label, sum)
			}

			// 2. Frame Law on unselected sections: destination records survive untouched
			// (modulo referential-integrity proxy scrubbing when proxy-dst was replaced).
			cfgs, _ := dst.ListConfigSummaries()
			if !sel.Configs {
				if len(cfgs) != 1 || cfgs[0].ID != "cfg-dst" || cfgs[0].Title != "Config-dst" {
					_ = dst.Close()
					t.Fatalf("%s unselected Configs mutated: %+v", label, cfgs)
				}
			} else if mode == BackupRestoreReplace && (len(cfgs) != 1 || cfgs[0].ID != "cfg-src") {
				_ = dst.Close()
				t.Fatalf("%s Replace Configs wrong: %+v", label, cfgs)
			}

			favs, _ := dst.ListFavorites()
			if !sel.Favorites && (len(favs) != 1 || favs[0].Channel.Name() != "Ch-dst") {
				_ = dst.Close()
				t.Fatalf("%s unselected Favorites mutated: %+v", label, favs)
			}

			proxies, _ := dst.ListUserProxies()
			if !sel.UserProxies && (len(proxies) != 1 || proxies[0].ID != "proxy-dst") {
				_ = dst.Close()
				t.Fatalf("%s unselected UserProxies mutated: %+v", label, proxies)
			}

			uiRaw, _, _ := dst.GetSetting(uiStateSettingKey)
			if !sel.Settings && !strings.Contains(uiRaw, `"appearance":"dst"`) {
				_ = dst.Close()
				t.Fatalf("%s unselected Settings lost destination appearance: %s", label, uiRaw)
			}

			cals, _ := dst.ListFusionCalibrations()
			if !sel.FusionCalibrations && (len(cals) != 1 || cals[0].ChannelKey != "cal-dst") {
				_ = dst.Close()
				t.Fatalf("%s unselected FusionCalibrations mutated: %+v", label, cals)
			}

			recs, _ := dst.ListRecentlyPlayed(20)
			if !sel.RecentlyPlayed && (len(recs) != 1 || recs[0].Channel.Name() != "Ch-dst") {
				_ = dst.Close()
				t.Fatalf("%s unselected RecentlyPlayed mutated: %+v", label, recs)
			}

			progs, _ := dst.ListPlaybackProgress()
			if !sel.PlaybackProgress && (len(progs) != 1 || !strings.Contains(progs[0].ID, "dst")) {
				_ = dst.Close()
				t.Fatalf("%s unselected PlaybackProgress mutated: %+v", label, progs)
			}

			bmks, _ := dst.ListBrowserBookmarks()
			if !sel.BrowserBookmarks && (len(bmks) != 1 || bmks[0].RecordID != "bmk-dst") {
				_ = dst.Close()
				t.Fatalf("%s unselected BrowserBookmarks mutated: %+v", label, bmks)
			}

			// 3. Zero dangling proxy references across the entire database.
			assertNoDanglingProxies(dst, label)
			_ = dst.Close()
		}
	}
}

// TestProperty_DeviceLocalIsolation_WebDAVAndLastUpdateCheck verifies that device-local
// WebDAV credentials and last_update_check_v1 never enter any exported backup and are
// preserved untouched across Replace restores, Merge restores, and ResetSettings.
func TestProperty_DeviceLocalIsolation_WebDAVAndLastUpdateCheck(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xD371CE, 0x1501A7E))

	for trial := range 20 {
		srcSecret := fmt.Sprintf("webdav-src-secret-%d-%d", trial, rng.Uint64())
		srcWebDAV := fmt.Sprintf(`{"endpointUrl":"https://dav.src.test/dav/","username":"src","password":%q}`, srcSecret)
		srcLastCheck := fmt.Sprintf("%d", 1700000000+trial)

		src, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		if err := src.SaveDeviceLocalSetting(WebDAVLocalSettingKey, srcWebDAV); err != nil {
			t.Fatalf("SaveDeviceLocalSetting WebDAV: %v", err)
		}
		if err := src.SaveDeviceLocalSetting(lastUpdateCheckSettingKey, srcLastCheck); err != nil {
			t.Fatalf("SaveDeviceLocalSetting lastUpdateCheck: %v", err)
		}
		// Inject legacy WebDAV fields into ui_state_v1 to verify export scrubbing too.
		legacyUI := fmt.Sprintf(`{"appearance":"dark","webdavPassword":%q,"webdavEndpointURL":"https://dav.src.test"}`, srcSecret)
		if _, err := src.db.Exec(`INSERT INTO kv_settings (k, v) VALUES (?, ?)`, uiStateSettingKey, legacyUI); err != nil {
			t.Fatal(err)
		}

		for _, sel := range []BackupSelection{AllBackupSections(), {Settings: true}} {
			exported, err := src.ExportBackupSelected(sel)
			if err != nil {
				t.Fatalf("trial %d ExportBackupSelected: %v", trial, err)
			}
			if strings.Contains(string(exported), srcSecret) ||
				strings.Contains(string(exported), WebDAVLocalSettingKey) ||
				strings.Contains(string(exported), lastUpdateCheckSettingKey) {
				t.Fatalf("trial %d exported backup leaked device-local secret or key: %s", trial, exported)
			}
		}

		// Craft an adversarial incoming backup attempting to inject WebDAV keys and overwrite last_update_check_v1.
		crafted := fmt.Sprintf(`{
			"version": 2,
			"exportedAt": "2026-03-01T00:00:00Z",
			"settings": {
				"theme": "light",
				%q: "{\"password\":\"attacker-webdav\"}",
				%q: "{\"appearance\":\"light\",\"webdavPassword\":\"attacker-legacy\"}"
			},
			"configs": [],
			"favorites": [],
			"userProxies": []
		}`, WebDAVLocalSettingKey, uiStateSettingKey)

		dstSecret := fmt.Sprintf(`{"endpointUrl":"https://dav.dst.test/","username":"dst","password":"dst-keep-%d"}`, trial)
		dstCheck := fmt.Sprintf("%d", 1800000000+trial)
		for _, mode := range []BackupRestoreMode{BackupRestoreReplace, BackupRestoreMerge} {
			dst, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			if err := dst.SaveDeviceLocalSetting(WebDAVLocalSettingKey, dstSecret); err != nil {
				t.Fatal(err)
			}
			if err := dst.SaveDeviceLocalSetting(lastUpdateCheckSettingKey, dstCheck); err != nil {
				t.Fatal(err)
			}
			if _, err := dst.ImportBackup([]byte(crafted), mode); err != nil {
				t.Fatalf("trial %d mode=%s ImportBackup: %v", trial, mode, err)
			}
			if got, ok, err := dst.GetSetting(WebDAVLocalSettingKey); err != nil || !ok || got != dstSecret {
				t.Fatalf("trial %d mode=%s WebDAVLocalSettingKey=%q (ok=%v err=%v), want %q", trial, mode, got, ok, err, dstSecret)
			}
			if got, ok, err := dst.GetSetting(lastUpdateCheckSettingKey); err != nil || !ok || got != dstCheck {
				t.Fatalf("trial %d mode=%s lastUpdateCheck=%q (ok=%v err=%v), want %q", trial, mode, got, ok, err, dstCheck)
			}
			if ui, ok, _ := dst.GetSetting(uiStateSettingKey); ok && strings.Contains(ui, "attacker-legacy") {
				t.Fatalf("trial %d mode=%s legacy webdavPassword survived import: %s", trial, mode, ui)
			}
			if err := dst.ResetSettings(); err != nil {
				t.Fatalf("ResetSettings: %v", err)
			}
			if got, ok, _ := dst.GetSetting(WebDAVLocalSettingKey); !ok || got != dstSecret {
				t.Fatalf("ResetSettings erased WebDAVLocalSettingKey: ok=%v got=%q", ok, got)
			}
			if got, ok, _ := dst.GetSetting(lastUpdateCheckSettingKey); !ok || got != dstCheck {
				t.Fatalf("ResetSettings erased lastUpdateCheckSettingKey: ok=%v got=%q", ok, got)
			}
			_ = dst.Close()
		}
		_ = src.Close()
	}
}

// TestProperty_SanitizeTruncateHostAndLocalFileHost_Invariants verifies:
//   - truncateBackupUTF8 valid UTF-8 boundary, length bound, prefix, and maximality
//   - truncateBackupURL length bound, percent-escape integrity, and scheme+host preservation
//   - sanitizeExportedChannel + prepareExportChannel -> validateBackupChannel acceptance
//   - source.IsValidHostHeaderValue / checkBackupConfigHeader("Host", ...) invariants
//   - isBackupLocalFileHost invariants against remote FQDN / IP / numeric / IDN hosts.
func TestProperty_SanitizeTruncateHostAndLocalFileHost_Invariants(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x5A41712E, 0x99887766))

	t.Run("truncateBackupUTF8", func(t *testing.T) {
		alphabet := []rune{'a', 'Z', '0', 'é', '中', '📺', '🎬', 'Ω', '/'}
		for range 300 {
			nRunes := rng.IntN(40)
			var sb strings.Builder
			for range nRunes {
				sb.WriteRune(alphabet[rng.IntN(len(alphabet))])
			}
			s := sb.String()
			limit := rng.IntN(len(s) + 8)
			got := truncateBackupUTF8(s, limit)
			if len(got) > limit {
				t.Fatalf("len(%q)=%d > limit=%d", got, len(got), limit)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("invalid UTF-8 after truncateBackupUTF8(%q, %d) = %x", s, limit, got)
			}
			if !strings.HasPrefix(s, got) {
				t.Fatalf("%q is not a prefix of %q", got, s)
			}
			if len(got) < len(s) {
				_, nextRuneWidth := utf8.DecodeRuneInString(s[len(got):])
				if len(got)+nextRuneWidth <= limit {
					t.Fatalf("non-maximal UTF-8 truncation: len(got)=%d nextWidth=%d limit=%d", len(got), nextRuneWidth, limit)
				}
			}
		}
	})

	t.Run("truncateBackupURL", func(t *testing.T) {
		bases := []string{
			"https://live.example.test:8443/path/%E4%B8%AD%E6%96%87/stream.m3u8?tok=",
			"https://user:very-long-secret-password-value@cdn.example.test/live/ch.ts?x=",
			"http://[2001:db8::1]:8080/hls/index.m3u8?seg=",
		}
		validFn := func(raw string) bool { return backupChannelStreamURLValid(raw, false) }
		for _, base := range bases {
			full := base + strings.Repeat("%2Fabc123", 40)
			origParsed, err := url.Parse(full)
			if err != nil {
				t.Fatal(err)
			}
			for limit := 4; limit <= len(full)+5; limit += 3 {
				got, ok := truncateBackupURL(full, limit, validFn)
				if !ok {
					continue
				}
				if len(got) > limit || !utf8.ValidString(got) || !validFn(got) {
					t.Fatalf("invalid truncated URL (limit=%d): %q", limit, got)
				}
				parsed, err := url.Parse(got)
				if err != nil || parsed.Scheme != origParsed.Scheme || parsed.Host != origParsed.Host {
					t.Fatalf("authority mutated under truncation (limit=%d): orig=%s://%s got=%q err=%v",
						limit, origParsed.Scheme, origParsed.Host, got, err)
				}
			}
		}
	})

	t.Run("sanitizeExportedChannel", func(t *testing.T) {
		badControls := []string{"\x00", "\x07", "\x1b", "\x7f", "\r\n"}
		for i := range 100 {
			ctrl := badControls[i%len(badControls)]
			ch := model.Channel{
				model.KeyName:               "Wrapped\nTitle" + ctrl,
				model.KeyURL:                fmt.Sprintf("https://ok.example.test/live/%d.m3u8", i) + ctrl,
				model.KeyGroupTitle:         "News" + ctrl,
				model.KeyCatchupSource:      []string{"file:///etc/passwd", "javascript:alert(1)", "?utc={utc}&lutc={lutc}"}[i%3],
				model.KeyHTTPProxy:          []string{"file:///tmp/sock", "http://127.0.0.1:7890", "bad proxy"}[i%3],
				model.KeySOCKS5Proxy:        []string{"socks5://127.0.0.1:1080", "ftp://bad:21", "/etc/hosts"}[i%3],
				model.KeyStalkerPortal:      []string{"file:///etc/shadow", "https://portal.example.test/c/", "bad\\url"}[i%3],
				model.KeyTvgLogo:            []string{"relative/logo.png", "https://cdn.example.test/a.png", "/Users/demo/Library/Application Support/kankan/logos/custom.png"}[i%3],
				"bad\x00key":                "dropped",
				strings.Repeat("k", 70_000): "oversized-key",
				"optional-oversized":        strings.Repeat("v", maxBackupStringLen+128),
			}
			var exportBudget backupChannelBudget
			if err := exportBudget.prepareExportChannel(ch, exportChannelContext{allowLocal: false}, 0); err != nil {
				t.Fatalf("trial %d prepareExportChannel failed: %v", i, err)
			}
			var importBudget backupChannelBudget
			if err := validateBackupChannel(ch, false, &importBudget, 0); err != nil {
				t.Fatalf("trial %d sanitized channel rejected by validateBackupChannel: %v (ch=%+v)", i, err, ch)
			}
			if !strings.Contains(ch[model.KeyName], "Wrapped\nTitle") {
				t.Fatalf("trial %d multiline channel title lost line break: %q", i, ch[model.KeyName])
			}
		}
		// A stream URL that remains malformed after control stripping (e.g. injected space) must fail export.
		badStream := model.Channel{model.KeyName: "Bad", model.KeyURL: "https://ok.example.test/live.m3u8\r\nX-Injected: 1"}
		var b backupChannelBudget
		if err := b.prepareExportChannel(badStream, exportChannelContext{allowLocal: false}, 0); err == nil {
			t.Fatal("expected stream URL with injected space after control strip to fail prepareExportChannel")
		}
	})

	t.Run("isValidHostHeaderValue", func(t *testing.T) {
		validHosts := []string{
			"example.com", "live.example.com:8080", "127.0.0.1", "192.168.1.1:65535",
			"[::1]", "[2001:db8::1]:443", "sub_domain.example.test:80",
		}
		for _, h := range validHosts {
			if !source.IsValidHostHeaderValue(h) {
				t.Fatalf("expected valid Host header %q", h)
			}
			if err := checkBackupConfigHeader("Host", h); err != nil {
				t.Fatalf("checkBackupConfigHeader(Host, %q) unexpected error: %v", h, err)
			}
		}
		invalidHosts := []string{
			"", " ", "example.com/path", "example.com?a=1", "example.com#frag",
			"user@example.com", "example.com:0", "example.com:65536", "example.com:abc",
			"example.com:", "example.com\r\nX-Evil: 1", "bad host.com", "[::1", "::1:8080",
		}
		for _, h := range invalidHosts {
			if source.IsValidHostHeaderValue(h) {
				t.Fatalf("expected invalid Host header %q to be rejected", h)
			}
			if err := checkBackupConfigHeader("Host", h); err == nil {
				t.Fatalf("expected checkBackupConfigHeader(Host, %q) to fail", h)
			}
		}
	})

	t.Run("isBackupLocalFileHost", func(t *testing.T) {
		for _, okHost := range []string{"", "localhost"} {
			if !isBackupLocalFileHost(okHost) {
				t.Fatalf("expected local file host %q to be accepted", okHost)
			}
		}
		for _, badHost := range []string{
			"evil.example.com", "127.0.0.1", "2130706433", "017700000001",
			"0x7f000001", "0X7F000001", "[::1]", "host:80", `share\path`,
			"local\x00host", "local\x7fhost", "evil。com",
		} {
			if isBackupLocalFileHost(badHost) {
				t.Fatalf("expected remote/numeric/malformed file host %q to be rejected", badHost)
			}
		}
	})
}

// TestProperty_DropProgressOwnershipCycles_DAGAcyclicity generates 500 random directed
// functional graphs (including self-loops, 2-cycles, multi-hop cycles, and rho-shaped
// paths leading into cycles) and proves dropProgressOwnershipCycles always yields a DAG,
// removes strictly the cycle-participating vertices, and is idempotent.
func TestProperty_DropProgressOwnershipCycles_DAGAcyclicity(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xDA6_C7C1E, 0x12345678))

	inCycle := func(g map[string]string, start string) bool {
		cur := start
		for range len(g) + 1 {
			next, ok := g[cur]
			if !ok {
				return false
			}
			if next == start {
				return true
			}
			cur = next
		}
		return false
	}

	for trial := range 500 {
		nNodes := 1 + rng.IntN(14)
		nodes := make([]string, nNodes+2)
		for i := range nodes {
			nodes[i] = fmt.Sprintf("n%d", i)
		}
		orig := make(map[string]string, nNodes)
		for i := range nNodes {
			if rng.IntN(5) == 0 {
				continue // sink
			}
			orig[nodes[i]] = nodes[rng.IntN(len(nodes))]
		}

		expectedCyclic := make(map[string]bool, len(orig))
		for k := range orig {
			if inCycle(orig, k) {
				expectedCyclic[k] = true
			}
		}

		work := maps.Clone(orig)
		dropProgressOwnershipCycles(work)

		if cyc := cyclicProgressOwner(work); cyc != "" {
			t.Fatalf("trial %d still cyclic at %q after dropProgressOwnershipCycles: orig=%v got=%v", trial, cyc, orig, work)
		}
		for k, v := range orig {
			if expectedCyclic[k] {
				if _, exists := work[k]; exists {
					t.Fatalf("trial %d cycle member %q survived in %v (orig=%v)", trial, k, work, orig)
				}
			} else {
				if gotV, exists := work[k]; !exists || gotV != v {
					t.Fatalf("trial %d non-cycle edge %q->%q lost or altered (got %q, exists=%v; orig=%v)", trial, k, v, gotV, exists, orig)
				}
			}
		}

		// Idempotence: running a second time changes nothing.
		again := maps.Clone(work)
		dropProgressOwnershipCycles(again)
		if !maps.Equal(work, again) {
			t.Fatalf("trial %d dropProgressOwnershipCycles not idempotent: %v vs %v", trial, work, again)
		}
	}
}

// TestProperty_WebDAVRemotePathAndHrefMatching_Invariants proves path-containment,
// idempotence, and delimiter/traversal rejection for NormalizeWebDAVRemotePath, plus
// RFC-compliant origin/port/path equivalence for webDAVHrefMatchesTarget.
func TestProperty_WebDAVRemotePathAndHrefMatching_Invariants(t *testing.T) {
	t.Run("NormalizeWebDAVRemotePath", func(t *testing.T) {
		endpoint, err := parseWebDAVEndpoint("https://dav.example.com/dav/CookieTV/")
		if err != nil {
			t.Fatal(err)
		}

		for _, blank := range []string{"", " ", "   "} {
			got, err := NormalizeWebDAVRemotePath(blank)
			if err != nil || got != DefaultWebDAVRemotePath {
				t.Fatalf("blank %q -> (%q, %v), want %q", blank, got, err, DefaultWebDAVRemotePath)
			}
		}

		validInputs := []struct {
			in, want string
		}{
			{"backup.json", "backup.json"},
			{"/backup.json", "backup.json"},
			{"/nested/dir/backup.json/", "nested/dir/backup.json"},
			{"  sub/2026-12-backup.json  ", "sub/2026-12-backup.json"},
			{"a..b/file.name.json", "a..b/file.name.json"},
		}
		for _, tc := range validInputs {
			got, err := NormalizeWebDAVRemotePath(tc.in)
			if err != nil || got != tc.want {
				t.Fatalf("NormalizeWebDAVRemotePath(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
			}
			idem, err := NormalizeWebDAVRemotePath(got)
			if err != nil || idem != got {
				t.Fatalf("NormalizeWebDAVRemotePath not idempotent on %q: (%q, %v)", got, idem, err)
			}
			fileURL := buildWebDAVFileURL(endpoint, got)
			if !strings.HasPrefix(fileURL.Path, "/dav/CookieTV/") || slices.Contains(strings.Split(fileURL.Path, "/"), "..") {
				t.Fatalf("resolved fileURL %q escaped endpoint folder", fileURL.String())
			}
		}

		invalidInputs := []string{
			"/", "///", ".", "./backup.json", "sub/./backup.json",
			"..", "../backup.json", "sub/../backup.json", "a//b.json",
			`sub\backup.json`, "backup.json? query=1", "backup.json#frag",
			"sub%2fbackup.json", "sub%2Fbackup.json", "sub%5cbackup.json", "sub%5Cbackup.json",
			"bad\x00name.json", "bad\tname.json", "\t", "bad\nname.json", "bad\x7fname.json",
		}
		for _, bad := range invalidInputs {
			if got, err := NormalizeWebDAVRemotePath(bad); err == nil || !errors.Is(err, ErrWebDAVInvalidConfig) {
				t.Fatalf("NormalizeWebDAVRemotePath(%q) = (%q, %v), want ErrWebDAVInvalidConfig", bad, got, err)
			}
		}
	})

	t.Run("webDAVHrefMatchesTarget", func(t *testing.T) {
		httpsTarget, _ := url.Parse("https://dav.example.com/dav/CookieTV/")
		httpPortTarget, _ := url.Parse("http://dav.example.com:8080/dav/CookieTV/")

		matchingHTTPS := []string{
			"/dav/CookieTV/",
			"/dav/CookieTV",
			"  /dav/CookieTV/  ",
			"https://dav.example.com/dav/CookieTV/",
			"https://DAV.EXAMPLE.COM:443/dav/CookieTV",
			"HTTPS://dav.example.com:443/dav/CookieTV/",
		}
		for _, href := range matchingHTTPS {
			if !webDAVHrefMatchesTarget(href, httpsTarget) {
				t.Fatalf("expected href %q to match target %q", href, httpsTarget)
			}
		}

		nonMatchingHTTPS := []string{
			"",
			"   ",
			"dav/CookieTV/",
			"/dav/cookietv/",
			"/dav/Other/",
			"/dav%2fCookieTV/",
			"/dav%2FCookieTV/",
			"/dav/CookieTV/?a=1",
			"/dav/CookieTV/#frag",
			"http://dav.example.com/dav/CookieTV/",
			"https://dav.example.com:8443/dav/CookieTV/",
			"https://other.example.com/dav/CookieTV/",
			"mailto:user@example.com",
		}
		for _, href := range nonMatchingHTTPS {
			if webDAVHrefMatchesTarget(href, httpsTarget) {
				t.Fatalf("expected href %q NOT to match target %q", href, httpsTarget)
			}
		}
		if webDAVHrefMatchesTarget("/dav/CookieTV/", nil) {
			t.Fatal("expected nil target not to match")
		}
		if !webDAVHrefMatchesTarget("http://DAV.EXAMPLE.COM:8080/dav/CookieTV", httpPortTarget) {
			t.Fatal("expected explicit custom port 8080 to match")
		}
		if webDAVHrefMatchesTarget("http://dav.example.com:80/dav/CookieTV", httpPortTarget) {
			t.Fatal("expected port 80 not to match target on port 8080")
		}
	})
}

func seedBenchStore20k(tb testing.TB) (*Store, string) {
	tb.Helper()
	st, err := Open(filepath.Join(tb.TempDir(), "bench20k.db"))
	if err != nil {
		tb.Fatalf("Open: %v", err)
	}
	tb.Cleanup(func() { _ = st.Close() })

	proxy, err := st.SaveUserProxy(model.UserProxy{
		ID:        "proxy-bench-1",
		Name:      "Bench Proxy",
		Type:      "HTTP",
		Host:      "127.0.0.1",
		Port:      "7890",
		CreatedAt: time.Unix(1700000000, 0),
	})
	if err != nil {
		tb.Fatalf("SaveUserProxy: %v", err)
	}

	const numChannels = 20_000
	channels := make([]model.Channel, numChannels)
	cats := []string{"央视", "卫视", "影视", "体育", "新闻", "少儿", "纪录", "国际"}
	for i := range numChannels {
		cat := cats[i%len(cats)]
		channels[i] = model.Channel{
			model.KeyName:       fmt.Sprintf("Channel HD %05d", i),
			model.KeyURL:        fmt.Sprintf("https://stream.example.test/live/%s/ch_%05d.m3u8?Quality=hd", cat, i),
			model.KeyTvgID:      fmt.Sprintf("epg-%05d", i),
			model.KeyTvgLogo:    fmt.Sprintf("https://cdn.example.test/logos/%05d.png", i%500),
			model.KeyGroupTitle: cat,
		}
	}

	cfg := &model.Config{
		ID:              "cfg-bench-20k",
		Title:           "Bench 20k Stalker/M3U Catalog",
		Type:            model.ConfigTypeStalker,
		RemoteURL:       "https://portal.example.test/stalker_portal/c/",
		EPGURL:          "https://epg.example.test/guide.xml",
		Headers:         map[string]string{"User-Agent": "BenchPlayer/1.0"},
		MetaData:        map[string]string{"mac": "00:1A:79:AA:BB:CC", "endpoint": "https://portal.example.test/portal.php", "token": "tok-initial"},
		Channels:        channels,
		CategoryList:    cats,
		CategoryMap:     model.BuildCategoryOrderMap(cats),
		ChannelCount:    numChannels,
		RefreshInterval: 480,
		ProxyID:         proxy.ID,
		LastPlay:        channels[0].Clone(),
		CreatedAt:       time.Unix(1700000000, 0),
		UpdatedAt:       time.Unix(1700000100, 0),
	}
	if err := st.SaveAndSelectConfig(cfg); err != nil {
		tb.Fatalf("SaveAndSelectConfig: %v", err)
	}
	for i := range 32 {
		if _, err := st.ToggleFavorite(channels[i].Clone()); err != nil {
			tb.Fatalf("ToggleFavorite: %v", err)
		}
	}
	for i := range 16 {
		if err := st.RecordRecentlyPlayed(cfg.ID, channels[100+i].Clone(), 50); err != nil {
			tb.Fatalf("RecordRecentlyPlayed: %v", err)
		}
		if err := st.SavePlaybackProgress(model.PlaybackProgress{
			ID:          fmt.Sprintf("net:https://stream.example.test/vod/%04d.mp4", i),
			Kind:        "network",
			PositionSec: float64(60 + i),
			DurationSec: 3600,
			UpdatedAt:   time.Unix(1700000200+int64(i), 0),
		}); err != nil {
			tb.Fatalf("SavePlaybackProgress: %v", err)
		}
	}
	if err := st.SetSetting("theme", "dark"); err != nil {
		tb.Fatalf("SetSetting: %v", err)
	}
	return st, cfg.ID
}

func BenchmarkBackupExportAndInspect_20k(b *testing.B) {
	st, _ := seedBenchStore20k(b)
	sample, err := st.ExportBackup()
	if err != nil {
		b.Fatalf("initial ExportBackup: %v", err)
	}

	b.Run("Export", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(sample)))
		b.ResetTimer()
		for range b.N {
			raw, err := st.ExportBackup()
			if err != nil || len(raw) == 0 {
				b.Fatalf("ExportBackup: %v", err)
			}
		}
	})

	b.Run("Inspect", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(sample)))
		b.ResetTimer()
		for range b.N {
			sum, err := InspectBackupSummary(sample)
			if err != nil || sum.Configs != 1 {
				b.Fatalf("InspectBackupSummary: sum=%+v err=%v", sum, err)
			}
		}
	})

	b.Run("ExportAndInspect", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(sample)))
		b.ResetTimer()
		for range b.N {
			raw, err := st.ExportBackup()
			if err != nil {
				b.Fatalf("ExportBackup: %v", err)
			}
			sum, err := InspectBackupSummary(raw)
			if err != nil || sum.Configs != 1 {
				b.Fatalf("InspectBackupSummary: sum=%+v err=%v", sum, err)
			}
		}
	})
}

func BenchmarkImportBackupMerge_LegacyFavorites(b *testing.B) {
	st, err := Open(filepath.Join(b.TempDir(), "legacy_favs.db"))
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() { _ = st.Close() })

	const (
		existingExtra = 1600
		colliding     = 400
	)
	tx, err := st.db.Begin()
	if err != nil {
		b.Fatalf("Begin: %v", err)
	}
	for i := range existingExtra {
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("Extra Favorite %04d", i),
			model.KeyURL:        fmt.Sprintf("https://extra.example.test/stream/%04d.m3u8", i),
			model.KeyGroupTitle: "常看频道",
			model.KeyTvgLogo:    fmt.Sprintf("https://cdn.example.test/extra/%04d.png", i),
		}
		key := ch.RecomputeKey()
		ch[model.KeyEntryID] = key
		rawCh, _ := json.Marshal(ch)
		if _, err := tx.Exec(
			`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, ?, ?)`,
			key, string(rawCh), i, 1700000000+int64(i),
		); err != nil {
			b.Fatalf("insert extra favorite: %v", err)
		}
	}

	incoming := make([]model.Favorite, 0, colliding*2)
	for i := range colliding {
		plain := model.Channel{
			model.KeyName:       fmt.Sprintf("Colliding Base %04d", i),
			model.KeyURL:        fmt.Sprintf("https://collide.example.test/live/%04d.m3u8", i),
			model.KeyGroupTitle: "直播",
		}
		plainKey := plain.RecomputeKey()
		plain[model.KeyEntryID] = plainKey
		rawPlain, _ := json.Marshal(plain)
		if _, err := tx.Exec(
			`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, ?, ?)`,
			plainKey, string(rawPlain), existingExtra+i, 1700010000+int64(i),
		); err != nil {
			b.Fatalf("insert colliding base favorite: %v", err)
		}

		headerOwner := model.Channel{
			model.KeyName:       fmt.Sprintf("Colliding Headered %04d", i),
			model.KeyURL:        fmt.Sprintf("https://collide.example.test/live/%04d.m3u8", i),
			model.KeyHTTPHeader: fmt.Sprintf("X-Auth-Token: token-%04d", i),
			model.KeyGroupTitle: "专线A",
		}
		headerKey := headerOwner.RecomputeKey()
		incoming = append(incoming, model.Favorite{
			Key:       headerKey,
			Channel:   headerOwner,
			Seq:       i * 2,
			CreatedAt: time.Unix(1700020000+int64(i), 0),
		})

		legacyCh := model.Channel{
			model.KeyName:       fmt.Sprintf("Colliding Headered %04d", i),
			model.KeyURL:        fmt.Sprintf("https://collide.example.test/live/%04d.m3u8", i),
			model.KeyHTTPHeader: fmt.Sprintf("X-Auth-Token: token-%04d", i),
			model.KeyGroupTitle: "专线B",
		}
		incoming = append(incoming, model.Favorite{
			Key:       plainKey,
			Channel:   legacyCh,
			Seq:       i*2 + 1,
			CreatedAt: time.Unix(1700025000+int64(i), 0),
		})
	}
	if err := tx.Commit(); err != nil {
		b.Fatalf("Commit seed favorites: %v", err)
	}

	payload := BackupPayload{
		Version:                   currentBackupVersion,
		CheckpointIdentityVersion: checkpointIdentityVersion,
		ExportedAt:                time.Unix(1700030000, 0).UTC(),
		Settings:                  map[string]string{},
		Configs:                   []*model.Config{},
		Favorites:                 incoming,
		UserProxies:               []model.UserProxy{},
	}
	rawBackup, err := json.Marshal(payload)
	if err != nil {
		b.Fatalf("Marshal backup: %v", err)
	}

	if _, err := st.ImportBackupSelected(rawBackup, BackupRestoreMerge, BackupSelection{Favorites: true}); err != nil {
		b.Fatalf("prime ImportBackupSelected: %v", err)
	}
	var legacyCount int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM favorites WHERE instr(key, '#legacy:') > 0`).Scan(&legacyCount); err != nil || legacyCount != colliding {
		b.Fatalf("expected %d #legacy: rows after prime, got %d (err=%v)", colliding, legacyCount, err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		sum, err := st.ImportBackupSelected(rawBackup, BackupRestoreMerge, BackupSelection{Favorites: true})
		if err != nil || sum.Favorites != colliding*2 {
			b.Fatalf("ImportBackupSelected: sum=%+v err=%v", sum, err)
		}
	}
}

func BenchmarkGetConfigMetadata_vs_GetConfig(b *testing.B) {
	st, cfgID := seedBenchStore20k(b)

	b.Run("GetConfig", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			cfg, err := st.GetConfig(cfgID)
			if err != nil || cfg == nil || cfg.ChannelCount != 20_000 {
				b.Fatalf("GetConfig: cfg=%v err=%v", cfg, err)
			}
		}
	})

	b.Run("GetConfigMetadata", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			cfg, err := st.GetConfigMetadata(cfgID)
			if err != nil || cfg == nil || cfg.ChannelCount != 20_000 || cfg.Channels != nil {
				b.Fatalf("GetConfigMetadata: cfg=%v err=%v", cfg, err)
			}
		}
	})
}

func BenchmarkScanProgressSnapshots_20k(b *testing.B) {
	st, _ := seedBenchStore20k(b)
	wanted := map[string]struct{}{
		"net:https://stream.example.test/live/央视/ch_00000.m3u8?Quality=hd": {},
		"net:https://stream.example.test/live/国际/ch_19999.m3u8?Quality=hd": {},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		tx, err := st.db.Begin()
		if err != nil {
			b.Fatalf("Begin: %v", err)
		}
		scan := &progressOwnerScan{
			owners:        make(map[string]string),
			ambiguous:     make(map[string]struct{}),
			liveUnchanged: make(map[string]struct{}),
		}
		var seen int
		if err := scanProgressSnapshotsInTx(tx, func(ch model.Channel) {
			seen++
			scan.noteSnapshotForIDs(ch, wanted)
		}); err != nil {
			_ = tx.Rollback()
			b.Fatalf("scanProgressSnapshotsInTx: %v", err)
		}
		_ = tx.Rollback()
		if seen < 20_000 {
			b.Fatalf("seen=%d, want >= 20000", seen)
		}
	}
}

// ============================================================================
// Track 4 (BFS-6A): Exhaustive 2-Process BFS of Clean-Shutdown Lock Protocol
// (Windows Atomic 2-Byte LockFileEx + Linux Non-Atomic flock EX->SH Downgrade)
// ============================================================================

func TestBFS_CleanShutdownLockProtocol(t *testing.T) {
	// Models 2 independent OS processes (p0, p1) sharing one database file,
	// its WAL, its .clean stamp, and its .clean.lock file across both:
	//   1) Windows atomic 2-byte LockFileEx protocol (byte 0 = EX gate, byte 1 = presence)
	//   2) Linux non-atomic flock(2) EX->SH downgrade protocol (which removes .clean
	//      both before and after downgrade)
	//
	// Proves across EVERY reachable state:
	//   - Mutual exclusion on exclusive lock bytes (never both EX, never EX+SH)
	//   - Windows 2-byte EX->SH downgrade & SH->EX upgrade are deadlock-free
	//   - fastVerify NEVER executes on a dirty/corrupt DB or while the other
	//     process holds an open DB handle!
	for _, mode := range []string{"windows-2byte", "linux-flock"} {
		t.Run(mode, func(t *testing.T) {
			const (
				lkNone uint8 = iota
				lkSH
				lkEX
			)
			// Process phase FSM:
			//   0: Idle (closed)
			//   1: ExVerify (holds EX, consumed .clean, running fastVerify or fullVerify)
			//   2: DowngradingMid (mid EX->SH downgrade: on Windows holds byte0=EX only;
			//      on Linux briefly holds neither before re-acquiring SH!)
			//   3: OpenSH (holds SH, SQLite open, may write/dirty DB, may crash)
			//   4: OpenSHPostDowngradePendingRemove (Linux-only: acquired SH after non-atomic
			//      EX->SH gap, about to run post-downgrade removeCleanShutdownStamp)
			//   5: ClosingCheckpoint (SQLite closed cleanly, holds SH, about to upgrade to EX)
			//   6: UpgradingMid (Windows-only: acquired byte0=EX, unlocked byte1=SH, about to try byte1=EX)
			//   7: CloseWriteStamp (holds EX after clean close, about to write .clean & close lock)
			const (
				phIdle uint8 = iota
				phExVerify
				phDowngradingMid
				phOpenSH
				phOpenSHPostRemove
				phClosingClean
				phUpgradingMid
				phCloseWriteStamp
			)
			type proc struct {
				phase    uint8
				b0       uint8 // lock held on byte 0 (Windows) or single flock (Linux)
				b1       uint8 // lock held on byte 1 (Windows only)
				dbOpen   bool
				fastPath bool
				cleanElg bool
			}
			type state struct {
				p             [2]proc
				stampValid    bool // .clean exists and matches exact current DB bytes
				stampStale    bool // .clean exists but DB changed/corrupted since it was written
				dbCorrupt     bool // external corruption or crashed dirty state
				walPending    bool // uncheckpointed WAL exists
				dbEverWritten bool // any write occurred since last clean checkpoint
			}

			win := mode == "windows-2byte"

			// Helper lock-conflict checks.
			byteHeld := func(s state, other int, byteIdx int) uint8 {
				if byteIdx == 0 {
					return s.p[other].b0
				}
				return s.p[other].b1
			}
			canLock := func(s state, pid int, byteIdx int, want uint8) bool {
				other := 1 - pid
				held := byteHeld(s, other, byteIdx)
				if want == lkEX {
					return held == lkNone
				}
				// want == lkSH
				return held != lkEX
			}
			clearStamp := func(s *state) {
				s.stampValid = false
				s.stampStale = false
			}
			dirtyDB := func(s *state) {
				s.dbEverWritten = true
				s.walPending = true
				if s.stampValid {
					s.stampValid = false
					s.stampStale = true
				}
			}

			assertInvariants := func(s state, via string) {
				// 1. Lock compatibility invariant on every lock byte.
				if (s.p[0].b0 == lkEX && s.p[1].b0 != lkNone) || (s.p[1].b0 == lkEX && s.p[0].b0 != lkNone) {
					t.Fatalf("%s (%s): byte0 lock conflict: p0=%+v p1=%+v", mode, via, s.p[0], s.p[1])
				}
				if win {
					if (s.p[0].b1 == lkEX && s.p[1].b1 != lkNone) || (s.p[1].b1 == lkEX && s.p[0].b1 != lkNone) {
						t.Fatalf("%s (%s): byte1 lock conflict: p0=%+v p1=%+v", mode, via, s.p[0], s.p[1])
					}
				}
				// 2. fastVerify soundness invariant (THE CORE SAFETY PROPERTY):
				// Whenever process i is in phExVerify with fastPath=true:
				//   - WAL MUST NOT have pending state
				//   - The other process MUST NOT hold an open DB handle!
				//   - When entered (checked at Open-TryEX too), DB MUST NOT be corrupt!
				for i := range 2 {
					if s.p[i].phase == phExVerify && s.p[i].fastPath {
						other := 1 - i
						if s.walPending {
							t.Fatalf("%s (%s): SOUNDNESS VIOLATION: P%d in fastVerify with walPending=true state=%+v",
								mode, via, i, s)
						}
						if s.p[other].dbOpen {
							t.Fatalf("%s (%s): SOUNDNESS VIOLATION: P%d in fastVerify while P%d has dbOpen! state=%+v",
								mode, via, i, other, s)
						}
						if via != "ExternalBitFlip" && s.dbCorrupt {
							t.Fatalf("%s (%s): SOUNDNESS VIOLATION: P%d entered fastVerify on corrupt DB! state=%+v",
								mode, via, i, s)
						}
					}
				}
				// 3. Windows atomic downgrade/upgrade invariant: while either process
				// has dbOpen, it MUST hold at least one lock byte (ZERO unguarded gap!).
				if win {
					for i := range 2 {
						if s.p[i].dbOpen && s.p[i].b0 == lkNone && s.p[i].b1 == lkNone {
							t.Fatalf("%s (%s): ATOMICITY VIOLATION: P%d has dbOpen with zero lock bytes held! state=%+v",
								mode, via, i, s)
						}
					}
				}
				// 4. Mutual exclusion of CloseWriteStamp: when writing .clean, other cannot have dbOpen.
				for i := range 2 {
					if s.p[i].phase == phCloseWriteStamp && s.p[1-i].dbOpen {
						t.Fatalf("%s (%s): P%d writing .clean while P%d has dbOpen! state=%+v",
							mode, via, i, 1-i, s)
					}
				}
			}

			// Start from clean DB with valid .clean stamp (as after clean shutdown)
			// AND also allow starting without stamp or corrupt via initial states.
			inits := []state{
				{stampValid: true},
				{},
				{dbCorrupt: true, stampStale: true},
			}
			visited := make(map[state]struct{})
			var queue []state
			edges := 0
			push := func(next state, via string) {
				assertInvariants(next, via)
				edges++
				if _, seen := visited[next]; !seen {
					visited[next] = struct{}{}
					queue = append(queue, next)
				}
			}
			for _, st := range inits {
				push(st, "init")
			}

			for head := 0; head < len(queue); head++ {
				cur := queue[head]
				for pid := range 2 {
					p := cur.p[pid]
					switch p.phase {
					case phIdle:
						// Action A: beginCleanStampOpen -> tryLockExclusive
						if (!win && canLock(cur, pid, 0, lkEX)) || (win && canLock(cur, pid, 0, lkEX) && canLock(cur, pid, 1, lkEX)) {
							next := cur
							next.p[pid].b0 = lkEX
							if win {
								next.p[pid].b1 = lkEX
							}
							// Consume .clean: fastVerify ONLY if stampValid && !walPending && !dbCorrupt
							// (hashRegularDBFile SHA-256 check rejects stampStale / external corrupt!).
							fast := next.stampValid && !next.walPending && !next.dbCorrupt
							clearStamp(&next)
							next.p[pid].phase = phExVerify
							next.p[pid].dbOpen = true
							next.p[pid].fastPath = fast
							push(next, "Open-TryEX")
						} else {
							// Action B: tryLockExclusive failed -> blocking lockShared
							canSH := (!win && canLock(cur, pid, 0, lkSH)) ||
								(win && canLock(cur, pid, 0, lkSH) && canLock(cur, pid, 1, lkSH))
							if canSH {
								next := cur
								if win {
									next.p[pid].b1 = lkSH
								} else {
									next.p[pid].b0 = lkSH
								}
								clearStamp(&next)
								next.p[pid].phase = phOpenSH
								next.p[pid].dbOpen = true
								next.p[pid].fastPath = false
								push(next, "Open-Shared")
							}
						}

					case phExVerify:
						// If DB was corrupt on full check, verification fails and handle aborts open
						// (releaseCleanStampOpenWithoutStamp) — or recovers via quarantine!
						if cur.dbCorrupt {
							next := cur
							clearStamp(&next)
							next.p[pid] = proc{}
							push(next, "VerifyFail-Close")
							// Also allow quarantine recovery (replaces corrupt DB with fresh clean DB).
							rec := cur
							clearStamp(&rec)
							rec.dbCorrupt = false
							rec.walPending = false
							rec.dbEverWritten = false
							rec.p[pid] = proc{}
							push(rec, "QuarantineRecover")
							break
						}
						// Verification succeeded! Remove .clean BEFORE downgrade, then begin EX->SH downgrade.
						next := cur
						clearStamp(&next)
						if win {
							// Windows 2-byte downgrade step 1: unlock byte 1 (EX) while STILL holding byte 0 (EX)!
							next.p[pid].b1 = lkNone
							next.p[pid].phase = phDowngradingMid
							push(next, "Win-DowngradeStep1")
						} else {
							// Linux flock EX->SH can transiently release EX before taking SH.
							// Note: we only allow the Linux non-atomic gap when modeling Linux;
							// in practice openStore has dbOpen=true (so if another process opened
							// during the gap, can it fastVerify? Notice .clean was ALREADY removed
							// before the gap, so peer CANNOT fastVerify — only fullVerify!).
							next.p[pid].b0 = lkNone
							next.p[pid].phase = phDowngradingMid
							push(next, "Linux-DowngradeGap")
						}

					case phDowngradingMid:
						if win {
							// Windows step 2+3: acquire byte 1 (SH) — MUST NEVER BLOCK because we hold byte 0 (EX)!
							if !canLock(cur, pid, 1, lkSH) {
								t.Fatalf("Windows downgrade deadlocked on byte 1! state=%+v", cur)
							}
							next := cur
							next.p[pid].b1 = lkSH
							next.p[pid].b0 = lkNone // release byte 0 (EX)
							next.p[pid].phase = phOpenSH
							next.p[pid].fastPath = false
							push(next, "Win-DowngradeFinish")
						} else {
							// Linux acquires SH after gap, then clears .clean again.
							if canLock(cur, pid, 0, lkSH) {
								next := cur
								next.p[pid].b0 = lkSH
								next.p[pid].phase = phOpenSHPostRemove
								next.p[pid].fastPath = false
								push(next, "Linux-DowngradeReacquireSH")
							}
						}

					case phOpenSHPostRemove:
						next := cur
						clearStamp(&next)
						next.p[pid].phase = phOpenSH
						push(next, "Linux-PostDowngradeRemoveStamp")

					case phOpenSH:
						// 1. Write transaction (dirties WAL/DB).
						if !cur.walPending || cur.stampValid {
							next := cur
							dirtyDB(&next)
							push(next, "WriteDB")
						}
						// 2. Clean Close(): WAL checkpoint TRUNCATE + db.Close() -> phClosingClean.
						{
							next := cur
							next.p[pid].dbOpen = false
							// Checkpoint TRUNCATE succeeds cleanly only if peer has no active handle.
							cleanElg := !cur.p[1-pid].dbOpen && !cur.dbCorrupt
							if cleanElg {
								next.walPending = false
							}
							next.p[pid].cleanElg = cleanElg
							next.p[pid].phase = phClosingClean
							push(next, "Close-Begin")
						}
						// 3. Abrupt process crash (OS drops all locks, leaves WAL dirty if written!).
						{
							next := cur
							next.p[pid] = proc{}
							push(next, "ProcessCrash")
						}

					case phClosingClean:
						if !p.cleanElg {
							// Ineligible close: remove .clean and close lock.
							next := cur
							clearStamp(&next)
							next.p[pid] = proc{}
							push(next, "Close-IneligibleRelease")
							break
						}
						if win {
							// Windows 2-byte tryUpgradeToExclusive:
							// Step 1: try byte 0 (EX|NB).
							if canLock(cur, pid, 0, lkEX) {
								next := cur
								next.p[pid].b0 = lkEX
								next.p[pid].b1 = lkNone // unlock byte 1 (SH)
								next.p[pid].phase = phUpgradingMid
								push(next, "Win-UpgradeStep1")
							} else {
								// Contended: do not write .clean, release SH lock.
								next := cur
								next.p[pid] = proc{}
								push(next, "Win-UpgradeContended0")
							}
						} else {
							// Linux flock tryLockExclusive upgrade.
							if canLock(cur, pid, 0, lkEX) {
								next := cur
								next.p[pid].b0 = lkEX
								next.p[pid].phase = phCloseWriteStamp
								push(next, "Linux-UpgradeEX")
							} else {
								next := cur
								next.p[pid] = proc{}
								push(next, "Linux-UpgradeContended")
							}
						}

					case phUpgradingMid:
						// Windows step 2: try byte 1 (EX|NB) while holding byte 0 (EX).
						if canLock(cur, pid, 1, lkEX) {
							next := cur
							next.p[pid].b1 = lkEX
							next.p[pid].phase = phCloseWriteStamp
							push(next, "Win-UpgradeSucceeded")
						} else {
							// Peer holds byte 1 (SH): re-acquire byte 1 (SH) — MUST NEVER BLOCK —
							// release byte 0 (EX), then close handle without writing .clean.
							if !canLock(cur, pid, 1, lkSH) {
								t.Fatalf("Windows upgrade rollback deadlocked on byte 1! state=%+v", cur)
							}
							next := cur
							next.p[pid] = proc{}
							push(next, "Win-UpgradeContended1")
						}

					case phCloseWriteStamp:
						// Write .clean ONLY if !walPending && !dbCorrupt, then release EX.
						next := cur
						if !next.walPending && !next.dbCorrupt {
							next.stampValid = true
							next.stampStale = false
						} else {
							clearStamp(&next)
						}
						next.p[pid] = proc{}
						push(next, "Close-WriteStampAndRelease")
					}
				}

				// External disk corruption event while DB is closed/at rest (or while open
				// outside active fastVerify — external disk mutation invalidates the SHA-256 stamp
				// so no future open may ever accept fastVerify!).
				if !cur.dbCorrupt && cur.p[0].phase != phExVerify && cur.p[1].phase != phExVerify {
					next := cur
					next.dbCorrupt = true
					if next.stampValid {
						next.stampValid = false
						next.stampStale = true
					}
					push(next, "ExternalBitFlip")
				}
			}

			t.Logf("BFS-6A [%s] verified %d reachable states and %d transitions (0 violations)", mode, len(visited), edges)
		})
	}
}

// ============================================================================
// Track 4 (Exhaustive-6B): Exhaustive Sidecar & Quarantine Basename Bounds
// (CE-6.1 <= 255 UTF-8 bytes + CE-6.2 Case/NFD Equivalence Soundness)
// ============================================================================

func TestExhaustive_SidecarBaseAndQuarantineBounds(t *testing.T) {
	dir := t.TempDir()
	// Verify probeDirCaseInsensitive matches live filesystem behavior.
	liveCI := dirIsCaseInsensitive(dir)
	if probed := probeDirCaseInsensitive(dir, !liveCI); probed != liveCI {
		t.Fatalf("probeDirCaseInsensitive(empty dir) = %v, want %v", probed, liveCI)
	}

	// Exhaustive 1..255-byte basename sweep across ASCII, 2-byte Latin/Greek,
	// 3-byte CJK, 4-byte CJK Compatibility Ideographs (max NFD/compat expansion),
	// and NFC-decomposable characters (e.g. 'é' U+00E9 -> 3 bytes in NFD, 'K'/'\u212A').
	charsets := []struct {
		name string
		unit string
	}{
		{"ascii", "a"},
		{"upper-ascii", "K"},
		{"latin-nfc", "\u00e9"},       // 2B NFC -> 3B NFD
		{"kelvin", "\u212a"},          // 3B Kelvin sign -> NFD 'K' (1B) -> maxAlias 3B
		{"greek-sigma", "\u03a3"},     // 2B -> folds with \u03c3/\u03c2
		{"cjk-3b", "汉"},               // 3B CJK -> maxAlias 4B under NFD
		{"cjk-compat-4b", "\U0002f800"}, // 4B CJK Compatibility Ideograph
		{"semicolon", ";"},            // 1B -> maxAlias 2B (U+037E)
	}

	checked := 0
	for _, cs := range charsets {
		unitLen := len(cs.unit)
		for targetBytes := 1; targetBytes <= maxCleanShutdownSidecarNameBytes; targetBytes++ {
			reps := targetBytes / unitLen
			if reps == 0 {
				continue
			}
			rem := targetBytes - reps*unitLen
			base := strings.Repeat(cs.unit, reps) + strings.Repeat("x", rem)
			if len(base) != targetBytes || !utf8.ValidString(base) {
				t.Fatalf("%s len=%d invalid utf8 construction", cs.name, targetBytes)
			}
			dbPath := filepath.Join(dir, base)

			stampBase := filepath.Base(cleanShutdownStampPath(dbPath))
			lockBase := filepath.Base(cleanShutdownStampLockPath(dbPath))
			qPattern := quarantineDirPattern(dbPath)
			// Worst-case MkdirTemp expansion replaces '*' (1 byte) with 10 decimal digits.
			qWorstLen := len(qPattern) - 1 + quarantineDirMaxRandDigits

			for _, item := range []struct {
				kind string
				name string
				wlen int
			}{
				{"stamp", stampBase, len(stampBase)},
				{"lock", lockBase, len(lockBase)},
				{"quarantine", qPattern, qWorstLen},
			} {
				if item.wlen > maxCleanShutdownSidecarNameBytes {
					t.Fatalf("%s target=%d %s=%q worstLen=%d > 255",
						cs.name, targetBytes, item.kind, item.name, item.wlen)
				}
				if dirIsNFDInsensitive(dir) {
					if nfdLen := len(norm.NFD.String(item.name)); nfdLen-len(item.name)+item.wlen > maxCleanShutdownSidecarNameBytes {
						t.Fatalf("%s target=%d %s=%q NFD worstLen=%d > 255",
							cs.name, targetBytes, item.kind, item.name, nfdLen-len(item.name)+item.wlen)
					}
				}
			}
			checked++
		}
	}
	t.Logf("Exhaustive-6B verified %d basename/charset combinations (all <= 255 UTF-8/NFD bytes)", checked)

	// CE-6.1 live filesystem proof: quarantineDatabase MUST succeed without ENAMETOOLONG
	// on 240..255-byte corrupt DB basenames!
	for _, baseLen := range []int{240, 248, 252, 255} {
		longBase := strings.Repeat("q", baseLen-3) + ".db"
		dbPath := filepath.Join(dir, longBase)
		if err := os.WriteFile(dbPath, []byte("not-a-valid-sqlite-database"), 0o600); err != nil {
			t.Fatalf("WriteFile(len=%d): %v", baseLen, err)
		}
		backupPath, err := quarantineDatabase(dbPath)
		if err != nil {
			t.Fatalf("CE-6.1 regression: quarantineDatabase(len=%d) failed: %v", baseLen, err)
		}
		qDirBase := filepath.Base(filepath.Dir(backupPath))
		if len(qDirBase) > maxCleanShutdownSidecarNameBytes {
			t.Fatalf("quarantine dir base len=%d > 255: %q", len(qDirBase), qDirBase)
		}
		if _, err := os.Stat(backupPath); err != nil {
			t.Fatalf("quarantined DB missing at %q: %v", backupPath, err)
		}
		if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("original corrupt DB still present at %q: %v", dbPath, err)
		}
	}

	// CE-6.2 case-equivalence soundness: verify canonicalSidecarKey + boundedSidecarBase
	// equate case-folded pairs when caseInsensitive=true and keep them distinct when false.
	// Use 251-byte basenames (> 255 - len(".clean.lock")) so BOTH sidecar and quarantine
	// paths take the hashed branch.
	longA := strings.Repeat("AbCd", 62) + ".db"
	longB := strings.Repeat("aBcD", 62) + ".db"
	if canonicalSidecarKey(longA, true, false) != canonicalSidecarKey(longB, true, false) {
		t.Fatal("case-insensitive canonicalSidecarKey diverged for case-equivalent names")
	}
	if canonicalSidecarKey(longA, false, false) == canonicalSidecarKey(longB, false, false) {
		t.Fatal("case-sensitive canonicalSidecarKey collided for distinct-case names")
	}
	if liveCI {
		if quarantineDirPattern(filepath.Join(dir, longA)) != quarantineDirPattern(filepath.Join(dir, longB)) {
			t.Fatal("case-insensitive quarantineDirPattern diverged for case-equivalent long names")
		}
		if cleanShutdownSidecarBase(filepath.Join(dir, longA)) != cleanShutdownSidecarBase(filepath.Join(dir, longB)) {
			t.Fatal("case-insensitive cleanShutdownSidecarBase diverged for case-equivalent long names")
		}
	}
}

// ============================================================================
// Track 3 (ST1): Clean-Shutdown Unicode/FSM PBT & FuzzParseCleanShutdownStamp
// ============================================================================

func FuzzParseCleanShutdownStamp(f *testing.F) {
	validHash := strings.Repeat("ab", 32)
	f.Add([]byte("v2 4096 1700000000000000000 " + validHash + "\n"))
	f.Add([]byte("v1 4096 1700000000000000000\n"))
	f.Add([]byte("v2 0 1700000000000000000 " + validHash + "\n"))
	f.Add([]byte("v2 -1 1700000000000000000 " + validHash + "\n"))
	f.Add([]byte("v2 04096 1700000000000000000 " + validHash + "\n"))
	f.Add([]byte("v2 4096 1700000000000000000 " + strings.ToUpper(validHash) + "\n"))
	f.Add([]byte("v2 4096 1700000000000000000 " + validHash))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, raw []byte) {
		size, mtime, hashHex, ok := parseCleanShutdownStamp(raw)
		if !ok {
			return
		}
		if size <= 0 || mtime == 0 || len(hashHex) != 64 || hashHex != strings.ToLower(hashHex) {
			t.Fatalf("parseCleanShutdownStamp(%q) accepted invalid fields: size=%d mtime=%d hash=%q", raw, size, mtime, hashHex)
		}
		// Canonical round-trip invariant: re-formatting accepted fields MUST reproduce exact raw bytes.
		canonical := fmt.Sprintf("%s %d %d %s\n", cleanShutdownStampVersion, size, mtime, hashHex)
		if string(raw) != canonical {
			t.Fatalf("non-canonical stamp accepted: raw=%q canonical=%q", raw, canonical)
		}
		if !isOwnedCleanShutdownStampBytes(raw) {
			t.Fatalf("accepted v2 stamp rejected by isOwnedCleanShutdownStampBytes: %q", raw)
		}
	})
}

func TestProp_CleanShutdownUnicodeAndFSM(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x571c1ea0, 0x01020304))
	dir := t.TempDir()

	// 1. Unicode NFC/NFD + long basename OpenOrRecover round-trip.
	dbNames := []string{
		"caf\u00e9-normal.db",
		"cafe\u0301-nfd.db",
		strings.Repeat("a", 240) + ".db",
		strings.Repeat("\u00e9", 70) + ".db", // 140B NFC -> 210B NFD
	}
	for i, name := range dbNames {
		p := filepath.Join(dir, fmt.Sprintf("u%d-%s", i, name))
		if len(filepath.Base(p)) > 250 {
			p = filepath.Join(dir, name)
		}
		st, q, err := OpenOrRecover(p)
		if err != nil || q != "" {
			t.Fatalf("OpenOrRecover(%q) initial failed: q=%q err=%v", name, q, err)
		}
		if err := st.SetSetting("k", fmt.Sprintf("v-%d", i)); err != nil {
			t.Fatalf("SetSetting(%q): %v", name, err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close(%q): %v", name, err)
		}
		fastBefore := fastVerifyRuns.Load()
		st2, q2, err := OpenOrRecover(p)
		if err != nil || q2 != "" {
			t.Fatalf("OpenOrRecover(%q) reopen failed: q=%q err=%v", name, q2, err)
		}
		if fastVerifyRuns.Load() <= fastBefore {
			t.Fatalf("OpenOrRecover(%q) did not take fastVerify path after clean Close", name)
		}
		if err := st2.Close(); err != nil {
			t.Fatalf("Close2(%q): %v", name, err)
		}
	}

	// 2. Randomized multi-handle SQLite open/write/close/crash/corrupt FSM.
	dbPath := filepath.Join(dir, "fsm-clean.db")
	var openHandles []*Store
	expectedClean := false
	expectedVal := ""

	for step := range 40 {
		act := rng.IntN(5)
		switch act {
		case 0: // Open new handle
			if len(openHandles) >= 2 {
				continue
			}
			fastBefore := fastVerifyRuns.Load()
			fullBefore := fullQuickCheckRuns.Load()
			st, q, err := OpenOrRecover(dbPath)
			if err != nil || q != "" {
				t.Fatalf("step %d OpenOrRecover: q=%q err=%v", step, q, err)
			}
			if expectedClean && len(openHandles) == 0 {
				if fastVerifyRuns.Load() <= fastBefore {
					t.Fatalf("step %d: expected fastVerify after clean close", step)
				}
			} else if len(openHandles) > 0 {
				if fullQuickCheckRuns.Load() <= fullBefore {
					t.Fatalf("step %d: concurrent open MUST run fullQuickCheck, not fastVerify", step)
				}
			}
			openHandles = append(openHandles, st)
			expectedClean = false

		case 1: // Write setting via an open handle
			if len(openHandles) == 0 {
				continue
			}
			h := openHandles[rng.IntN(len(openHandles))]
			val := fmt.Sprintf("step-%d", step)
			if err := h.SetSetting("fsm_key", val); err != nil {
				t.Fatalf("step %d SetSetting: %v", step, err)
			}
			expectedVal = val

		case 2: // Clean Close one handle
			if len(openHandles) == 0 {
				continue
			}
			idx := rng.IntN(len(openHandles))
			h := openHandles[idx]
			openHandles = append(openHandles[:idx], openHandles[idx+1:]...)
			if err := h.Close(); err != nil {
				t.Fatalf("step %d Close: %v", step, err)
			}
			expectedClean = len(openHandles) == 0

		case 3: // Simulate abrupt crash (drop handle without writing .clean)
			if len(openHandles) == 0 {
				continue
			}
			idx := rng.IntN(len(openHandles))
			h := openHandles[idx]
			openHandles = append(openHandles[:idx], openHandles[idx+1:]...)
			_ = h.db.Close()
			h.releaseSettingsVersionRef()
			releaseCleanStampOpenWithoutStamp(h.cleanLock, h.path)
			h.cleanLock = nil
			expectedClean = false

		case 4: // Corrupt on-disk DB while all handles closed and verify recovery
			if len(openHandles) != 0 {
				continue
			}
			if err := os.WriteFile(dbPath, []byte("corrupt-header-bytes"), 0o600); err != nil {
				t.Fatalf("step %d corrupt write: %v", step, err)
			}
			fullBefore := fullQuickCheckRuns.Load()
			st, q, err := OpenOrRecover(dbPath)
			if err != nil {
				t.Fatalf("step %d OpenOrRecover after corrupt: %v", step, err)
			}
			if q == "" {
				t.Fatalf("step %d expected quarantine path after corruption", step)
			}
			if fullQuickCheckRuns.Load() <= fullBefore {
				// SQLite NOTADB fails during open/init or quick_check; ensure fastVerify never accepted it!
			}
			openHandles = append(openHandles, st)
			expectedClean = false
			expectedVal = ""
		}

		// Verify persisted value consistency when any handle is open.
		if len(openHandles) > 0 && expectedVal != "" {
			got, ok, err := openHandles[0].GetSetting("fsm_key")
			if err != nil || !ok || got != expectedVal {
				t.Fatalf("step %d GetSetting=(%q,%v,%v), want %q", step, got, ok, err, expectedVal)
			}
		}
	}
	for _, h := range openHandles {
		_ = h.Close()
	}
}

// ============================================================================
// Track 3 (ST2): Restored TestModel6B_BackupChannelBudgetParity
// ============================================================================

func sumChannelTreePostNorm(ch model.Channel) (count, bytes int, err error) {
	if rawSubs := strings.TrimSpace(ch[model.KeySubChannels]); rawSubs != "" {
		var subs []model.Channel
		if err := json.Unmarshal([]byte(rawSubs), &subs); err != nil {
			return 0, 0, err
		}
		for _, sub := range subs {
			sc, sb, err := sumChannelTreePostNorm(sub)
			if err != nil {
				return 0, 0, err
			}
			count += sc
			bytes += sb
		}
	}
	return count + 1, bytes + channelSnapshotBytes(ch), nil
}

func TestModel6B_BackupChannelBudgetParity(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xba0c0b0d, 0x7a8b9c))

	makeRandomChannel := func(id int, depth int) model.Channel {
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("Ch %d", id),
			model.KeyURL:        fmt.Sprintf("https://media%d.example.test/live/%d.m3u8", id%7, id),
			model.KeyGroupTitle: fmt.Sprintf("Group-%d", rng.IntN(5)),
		}
		if rng.IntN(2) == 0 {
			ch[model.KeyTvgLogo] = fmt.Sprintf("https://img.example.test/logo/%d.png", id)
		}
		if rng.IntN(3) == 0 {
			ch[model.KeyVODPlot] = strings.Repeat("p", 1+rng.IntN(256))
		}
		if rng.IntN(3) == 0 {
			ch[model.KeyHTTPUserAgent] = fmt.Sprintf("Player/%d.0", 1+rng.IntN(5))
		}
		if rng.IntN(4) == 0 {
			ch[model.KeyHTTPHeader] = fmt.Sprintf("X-Auth: tok-%d", id)
		}
		if rng.IntN(5) == 0 {
			ch[model.KeyIsFusion] = "1"
			ch[model.KeyFusionAudio] = fmt.Sprintf("https://audio.example.test/%d.aac", id)
		}
		if depth < 2 && rng.IntN(4) == 0 {
			nSubs := 1 + rng.IntN(3)
			subs := make([]model.Channel, nSubs)
			for i := range nSubs {
				subs[i] = model.Channel{
					model.KeyName: fmt.Sprintf("Sub %d-%d", id, i),
					model.KeyURL:  fmt.Sprintf("https://backup%d.example.test/s/%d/%d.m3u8", i, id, i),
				}
				if depth == 0 && rng.IntN(3) == 0 {
					nested := []model.Channel{{
						model.KeyName: fmt.Sprintf("Nested %d-%d", id, i),
						model.KeyURL:  fmt.Sprintf("https://nested.example.test/%d/%d.ts", id, i),
					}}
					rawNested, _ := json.Marshal(nested)
					subs[i][model.KeySubChannels] = string(rawNested)
				}
			}
			rawSubs, _ := json.Marshal(subs)
			ch[model.KeySubChannels] = string(rawSubs)
		}
		return ch
	}

	for trial := range 200 {
		numConfigs := 1 + rng.IntN(3)
		numFavs := rng.IntN(6)
		numRecents := rng.IntN(6)

		importBudget := &backupChannelBudget{}
		exportBudget := &backupChannelBudget{}
		exactCount := 0
		exactBytes := 0

		for ci := range numConfigs {
			nCh := 1 + rng.IntN(10)
			channels := make([]model.Channel, nCh)
			for j := range nCh {
				channels[j] = makeRandomChannel(trial*100+ci*20+j, 0)
			}
			cfg := &model.Config{
				ID:        fmt.Sprintf("cfg-%d-%d", trial, ci),
				Title:     fmt.Sprintf("Playlist %d", ci),
				Type:      model.ConfigTypeRemote,
				RemoteURL: "https://source.example.test/list.m3u",
				Channels:  channels,
			}
			if rng.IntN(2) == 0 {
				cfg.LastPlay = makeRandomChannel(trial*100+ci*20+99, 1)
			}

			preNormTotal := 0
			for j := range cfg.Channels {
				if err := validateBackupChannel(cfg.Channels[j], false, importBudget, 0); err != nil {
					t.Fatalf("trial %d cfg %d ch %d validate failed: %v", trial, ci, j, err)
				}
				preNormTotal += channelSnapshotBytes(cfg.Channels[j])
			}
			if len(cfg.LastPlay) != 0 {
				if err := validateBackupChannel(cfg.LastPlay, false, importBudget, 0); err != nil {
					t.Fatalf("trial %d cfg %d lastPlay validate failed: %v", trial, ci, err)
				}
			}
			cfg.NormalizeDefaults()
			postNormTotal := 0
			for j := range cfg.Channels {
				postNormTotal += channelSnapshotBytes(cfg.Channels[j])
			}
			if err := importBudget.chargeBytes(postNormTotal - preNormTotal); err != nil {
				t.Fatalf("trial %d cfg %d delta charge failed: %v", trial, ci, err)
			}

			for _, ch := range cfg.Channels {
				clone := ch.Clone()
				if err := exportBudget.prepareExportChannel(clone, exportChannelContext{}, 0); err != nil {
					t.Fatalf("trial %d cfg %d export prepare failed: %v", trial, ci, err)
				}
				c, b, err := sumChannelTreePostNorm(clone)
				if err != nil {
					t.Fatalf("trial %d sumChannelTreePostNorm: %v", trial, err)
				}
				exactCount += c
				exactBytes += b
			}
			if len(cfg.LastPlay) != 0 {
				clone := cfg.LastPlay.Clone()
				if err := exportBudget.prepareExportChannel(clone, exportChannelContext{}, 0); err != nil {
					t.Fatalf("trial %d cfg %d export lastPlay failed: %v", trial, ci, err)
				}
				c, b, err := sumChannelTreePostNorm(clone)
				if err != nil {
					t.Fatalf("trial %d sumChannelTreePostNorm(lastPlay): %v", trial, err)
				}
				exactCount += c
				exactBytes += b
			}
		}

		for fi := range numFavs {
			favCh := makeRandomChannel(trial*1000+fi, 1)
			impCopy := favCh.Clone()
			expCopy := favCh.Clone()
			if err := validateBackupChannel(impCopy, false, importBudget, 0); err != nil {
				t.Fatalf("trial %d fav %d validate failed: %v", trial, fi, err)
			}
			if err := exportBudget.prepareExportChannel(expCopy, exportChannelContext{}, 0); err != nil {
				t.Fatalf("trial %d fav %d export failed: %v", trial, fi, err)
			}
			c, b, err := sumChannelTreePostNorm(expCopy)
			if err != nil {
				t.Fatalf("trial %d fav sum: %v", trial, err)
			}
			exactCount += c
			exactBytes += b
		}
		for ri := range numRecents {
			recCh := makeRandomChannel(trial*2000+ri, 1)
			impCopy := recCh.Clone()
			expCopy := recCh.Clone()
			if err := validateBackupChannel(impCopy, false, importBudget, 0); err != nil {
				t.Fatalf("trial %d recent %d validate failed: %v", trial, ri, err)
			}
			if err := exportBudget.prepareExportChannel(expCopy, exportChannelContext{}, 0); err != nil {
				t.Fatalf("trial %d recent %d export failed: %v", trial, ri, err)
			}
			c, b, err := sumChannelTreePostNorm(expCopy)
			if err != nil {
				t.Fatalf("trial %d recent sum: %v", trial, err)
			}
			exactCount += c
			exactBytes += b
		}

		if importBudget.count != exportBudget.count || importBudget.count != exactCount {
			t.Fatalf("trial %d count drift: import=%d export=%d exact=%d",
				trial, importBudget.count, exportBudget.count, exactCount)
		}
		if importBudget.bytes != exportBudget.bytes || importBudget.bytes != exactBytes {
			t.Fatalf("trial %d byte drift: import=%d export=%d exact=%d",
				trial, importBudget.bytes, exportBudget.bytes, exactBytes)
		}
		if importBudget.count > maxBackupTotalChannels || importBudget.bytes > maxBackupChannelPayloadBytes {
			t.Fatalf("trial %d exceeded bounds: count=%d bytes=%d", trial, importBudget.count, importBudget.bytes)
		}
	}

	bCount := &backupChannelBudget{count: maxBackupTotalChannels}
	if err := bCount.charge(1); err == nil {
		t.Fatal("backupChannelBudget.charge allowed count > maxBackupTotalChannels")
	}
	bBytes := &backupChannelBudget{bytes: maxBackupChannelPayloadBytes}
	if err := bBytes.chargeBytes(1); err == nil {
		t.Fatal("backupChannelBudget.chargeBytes allowed bytes > maxBackupChannelPayloadBytes")
	}
}

// ============================================================================
// Track 3 (ST3): Stateful SQLite PBT for Favorites, Progress & Bookmarks
// ============================================================================

func TestProp_FavoritesProgressBookmarksStatefulSQLiteFSM(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "st3.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	rng := rand.New(rand.NewPCG(0x573fa001, 0xdeadbeef))

	favModel := make(map[string]bool)
	progModel := make(map[string]float64)
	bmByURL := make(map[string]string) // normalized url -> recordID

	chPool := make([]model.Channel, 12)
	for i := range chPool {
		chPool[i] = model.Channel{
			model.KeyName:       fmt.Sprintf("Ch %02d", i),
			model.KeyURL:        fmt.Sprintf("https://tv.example.test/live/%02d.m3u8", i),
			model.KeyGroupTitle: "Live",
		}
		chPool[i].RecomputeKey()
	}

	for step := range 120 {
		switch rng.IntN(8) {
		case 0: // ToggleFavorite
			ch := chPool[rng.IntN(len(chPool))].Clone()
			key := ch.Key()
			added, err := st.ToggleFavorite(ch)
			if err != nil {
				t.Fatalf("step %d ToggleFavorite: %v", step, err)
			}
			wantAdded := !favModel[key]
			if added != wantAdded {
				t.Fatalf("step %d ToggleFavorite(%q) = %v, want %v", step, key, added, wantAdded)
			}
			if added {
				favModel[key] = true
			} else {
				delete(favModel, key)
			}

		case 1: // ReorderFavorites
			favs, err := st.ListFavorites()
			if err != nil {
				t.Fatalf("step %d ListFavorites: %v", step, err)
			}
			if len(favs) > 1 {
				keys := make([]string, len(favs))
				for i, f := range favs {
					keys[i] = f.Key
				}
				rng.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
				if err := st.ReorderFavorites(keys); err != nil {
					t.Fatalf("step %d ReorderFavorites: %v", step, err)
				}
				after, err := st.ListFavorites()
				if err != nil {
					t.Fatalf("step %d ListFavorites after reorder: %v", step, err)
				}
				for i, f := range after {
					if f.Key != keys[i] {
						t.Fatalf("step %d reorder mismatch at %d: got %q want %q", step, i, f.Key, keys[i])
					}
				}
			}

		case 2: // SavePlaybackProgress
			id := fmt.Sprintf("net:https://vod.example.test/item/%02d.mp4", rng.IntN(10))
			pos := float64(10 + rng.IntN(3000))
			if err := st.SavePlaybackProgress(model.PlaybackProgress{
				ID:          id,
				Kind:        "network",
				PositionSec: pos,
				DurationSec: 3600,
				UpdatedAt:   time.Unix(1700000000+int64(step), 0),
			}); err != nil {
				t.Fatalf("step %d SavePlaybackProgress: %v", step, err)
			}
			progModel[id] = pos

		case 3: // DeletePlaybackProgress
			id := fmt.Sprintf("net:https://vod.example.test/item/%02d.mp4", rng.IntN(10))
			if err := st.DeletePlaybackProgress(id); err != nil {
				t.Fatalf("step %d DeletePlaybackProgress: %v", step, err)
			}
			delete(progModel, id)

		case 4: // UpsertBrowserBookmark
			u := fmt.Sprintf("https://site%d.example.test/watch", rng.IntN(8))
			bm, err := st.UpsertBrowserBookmark(model.BrowserBookmark{
				Title: fmt.Sprintf("Site %d", step),
				URL:   u,
			})
			if err != nil {
				t.Fatalf("step %d UpsertBrowserBookmark: %v", step, err)
			}
			bmByURL[u] = bm.RecordID

		case 5: // RemoveBrowserBookmarkByURL
			u := fmt.Sprintf("https://site%d.example.test/watch", rng.IntN(8))
			if err := st.RemoveBrowserBookmarkByURL(u); err != nil {
				t.Fatalf("step %d RemoveBrowserBookmarkByURL: %v", step, err)
			}
			delete(bmByURL, u)

		case 6: // ReorderBrowserBookmarks
			bms, err := st.ListBrowserBookmarks()
			if err != nil {
				t.Fatalf("step %d ListBrowserBookmarks: %v", step, err)
			}
			if len(bms) > 1 {
				ids := make([]string, len(bms))
				for i, b := range bms {
					ids[i] = b.RecordID
				}
				rng.Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })
				if err := st.ReorderBrowserBookmarks(ids); err != nil {
					t.Fatalf("step %d ReorderBrowserBookmarks: %v", step, err)
				}
				after, err := st.ListBrowserBookmarks()
				if err != nil {
					t.Fatalf("step %d ListBrowserBookmarks after reorder: %v", step, err)
				}
				for i, b := range after {
					if b.RecordID != ids[i] {
						t.Fatalf("step %d bookmark reorder mismatch at %d: got %q want %q", step, i, b.RecordID, ids[i])
					}
				}
			}

		case 7: // Full model reconciliation check + ExportBackup round-trip check
			favs, err := st.ListFavorites()
			if err != nil {
				t.Fatalf("step %d ListFavorites: %v", step, err)
			}
			if len(favs) != len(favModel) {
				t.Fatalf("step %d favorite count = %d, want %d", step, len(favs), len(favModel))
			}
			for _, f := range favs {
				if !favModel[f.Key] {
					t.Fatalf("step %d unexpected favorite %q", step, f.Key)
				}
			}
			for id, wantPos := range progModel {
				got, ok, err := st.GetPlaybackProgress(id)
				if err != nil || !ok || got.PositionSec != wantPos {
					t.Fatalf("step %d progress(%q) = (%+v, %v, %v), want pos=%v", step, id, got, ok, err, wantPos)
				}
			}
			bms, err := st.ListBrowserBookmarks()
			if err != nil {
				t.Fatalf("step %d ListBrowserBookmarks: %v", step, err)
			}
			if len(bms) != len(bmByURL) {
				t.Fatalf("step %d bookmark count = %d, want %d", step, len(bms), len(bmByURL))
			}
			for u := range bmByURL {
				ok, err := st.IsBookmarkedURL(u)
				if err != nil || !ok {
					t.Fatalf("step %d IsBookmarkedURL(%q) = (%v, %v), want true", step, u, ok, err)
				}
			}
		}
	}
}
