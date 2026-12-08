package store

import (
	jsonv2 "encoding/json/v2"
	"strings"
	"testing"

	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
)

func isControlRune(r rune) bool {
	return r < 0x20 || r == 0x7f
}

func assertNoChannelControls(t *testing.T, ch model.Channel) {
	t.Helper()
	for key, value := range ch {
		if key == model.KeyHTTPHeader || key == model.KeySubChannels {
			continue
		}
		if strings.ContainsFunc(value, isControlRune) {
			t.Fatalf("exported channel field %s carries a control character: %q", key, value)
		}
	}
}

// A hostile or legacy playlist can put a decoded newline, an unusable egress
// value, or a 64 KiB+ attribute into SQLite. None of those may make export (or
// its strict re-validation) fail.
func TestBackupExportSanitizesPoisonedM3UAttributes(t *testing.T) {
	hugeName := strings.Repeat("h", maxBackupStringLen+1024)
	src := "#EXTM3U\n#EXTINF:-1 group-title=\"News&#10;HD\" catchup-source=\"invalid\" http-proxy=\"bad\" tvg-name=\"" + hugeName + "\",Channel One\nhttps://media.example/live.m3u8\n"
	res, err := m3u.ParseBytes([]byte(src))
	if err != nil {
		t.Fatalf("parse poisoned playlist: %v", err)
	}
	if got := res.Channels[0][model.KeyGroupTitle]; got != "News HD" {
		t.Fatalf("parser group-title = %q, want the entity newline scrubbed to a space", got)
	}
	assertNoChannelControls(t, res.Channels[0])

	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := &model.Config{
		ID:        "poisoned",
		Title:     "Poisoned",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://source.example/list.m3u",
		Channels:  res.Channels,
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("save poisoned config: %v", err)
	}
	if _, err := st.ToggleFavorite(res.Channels[0]); err != nil {
		t.Fatalf("save poisoned favorite: %v", err)
	}
	if err := st.SetSetting(uiStateSettingKey, `{"appearance":"深色"}`); err != nil {
		t.Fatal(err)
	}

	raw, err := st.ExportBackupSelected(AllBackupSections())
	if err != nil {
		t.Fatalf("export poisoned store: %v", err)
	}
	prep, err := parseAndValidateBackup(raw)
	if err != nil {
		t.Fatalf("exported backup failed its own strict validation: %v", err)
	}
	if len(prep.configs) != 1 {
		t.Fatalf("restored config shape = %d configs", len(prep.configs))
	}
	var channels []model.Channel
	if err := jsonv2.Unmarshal([]byte(prep.configs[0].channelsJSON), &channels); err != nil || len(channels) != 1 {
		t.Fatalf("restored channels = %d, err = %v", len(channels), err)
	}
	ch := channels[0]
	assertNoChannelControls(t, ch)
	if got := ch[model.KeyGroupTitle]; got != "News HD" {
		t.Fatalf("exported group-title = %q, want %q", got, "News HD")
	}
	if got := ch[model.KeyTvgName]; len(got) > maxBackupStringLen {
		t.Fatalf("exported tvg-name is %d bytes, above the %d-byte backup limit", len(got), maxBackupStringLen)
	}
	if len(prep.favorites) != 1 {
		t.Fatalf("exported %d favorites, want 1", len(prep.favorites))
	}
	assertNoChannelControls(t, mustDecodeChannel(prep.favorites[0].chJSON))

	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatalf("sanitized backup did not restore: %v", err)
	}
	restored, err := dst.GetConfig("poisoned")
	if err != nil || len(restored.Channels) != 1 {
		t.Fatalf("restored config = %+v, err = %v", restored, err)
	}
}

// Malformed optional egress attributes that strict restore validation rejects
// are dropped from the exported copy only.
func TestBackupExportDropsMalformedOptionalChannelEgress(t *testing.T) {
	ch := model.Channel{
		model.KeyName:          "Channel",
		model.KeyURL:           "https://media.example/live.m3u8",
		model.KeyCatchupSource: "bad value",
		model.KeyFusionVideo:   "file:///tmp/video.mp4",
		model.KeyFusionAudio:   "file:///tmp/audio.aac",
		model.KeyHTTPProxy:     "bad proxy",
		model.KeySOCKS5Proxy:   "file:///tmp/socket",
		model.KeyStalkerPortal: "file:///tmp/portal",
	}
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := &model.Config{
		ID:        "egress",
		Title:     "Egress",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://source.example/list.m3u",
		Channels:  []model.Channel{ch},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	raw, err := st.ExportBackupSelected(BackupSelection{Configs: true})
	if err != nil {
		t.Fatalf("export malformed egress: %v", err)
	}
	prep, err := parseAndValidateBackup(raw)
	if err != nil {
		t.Fatalf("exported backup failed strict validation: %v", err)
	}
	var channels []model.Channel
	if err := jsonv2.Unmarshal([]byte(prep.configs[0].channelsJSON), &channels); err != nil || len(channels) != 1 {
		t.Fatalf("restored channels = %d, err = %v", len(channels), err)
	}
	got := channels[0]
	for _, key := range []string{model.KeyCatchupSource, model.KeyFusionVideo, model.KeyFusionAudio, model.KeyHTTPProxy, model.KeySOCKS5Proxy, model.KeyStalkerPortal} {
		if value := got[key]; value != "" {
			t.Fatalf("exported %s = %q, want it dropped", key, value)
		}
	}
	if got[model.KeyURL] != ch[model.KeyURL] {
		t.Fatalf("export changed the stream URL: %q", got[model.KeyURL])
	}
}

// A legacy ui_state_v1 draft that the strict importer refuses must still export
// cleanly, while the same blob stays rejected on import.
func TestBackupExportClearsInvalidLegacySettingsDrafts(t *testing.T) {
	const badUI = `{"customProxyAddr":"http://user:pass@127.0.0.1:8080","subMTranURL":"127.0.0.1:8989","subDeepLEndpoint":"ftp://files.example/models","subLLMBaseURL":"https://user:pass@api.example/v1","appearance":"深色"}`
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetSetting(uiStateSettingKey, badUI); err != nil {
		t.Fatal(err)
	}
	raw, err := st.ExportBackupSelected(BackupSelection{Settings: true})
	if err != nil {
		t.Fatalf("export invalid settings draft: %v", err)
	}
	if strings.Contains(string(raw), "user:") {
		t.Fatalf("exported backup leaked the legacy proxy credential")
	}
	prep, err := parseAndValidateBackup(raw)
	if err != nil {
		t.Fatalf("exported settings failed strict validation: %v", err)
	}
	var fields map[string]any
	if err := jsonv2.Unmarshal([]byte(prep.settings[uiStateSettingKey]), &fields); err != nil {
		t.Fatalf("decode exported ui_state_v1: %v", err)
	}
	for _, field := range []string{"customProxyAddr", "subMTranURL", "subDeepLEndpoint", "subLLMBaseURL"} {
		if value, ok := fields[field]; !ok || value != "" {
			t.Fatalf("exported %s = (%v, present=%t), want an empty string", field, value, ok)
		}
	}
	if fields["appearance"] != "深色" {
		t.Fatalf("export changed an unrelated setting: %v", fields["appearance"])
	}

	// Strict import is unchanged: the original blob must still be refused.
	if _, err := st.ImportBackup(secMarshal(t, secPayload(map[string]string{uiStateSettingKey: badUI})), BackupRestoreMerge); err == nil {
		t.Fatal("ImportBackup accepted the malformed ui_state_v1 blob")
	}
}

// Strict import validation for untrusted channel egress values is unchanged.
func TestBackupImportStillRejectsMalformedChannelEgress(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(model.Channel)
		want   string
	}{
		{
			name:   "catchup-source",
			mutate: func(ch model.Channel) { ch[model.KeyCatchupSource] = "bad value" },
			want:   "catchup-source",
		},
		{
			name:   "http-proxy",
			mutate: func(ch model.Channel) { ch[model.KeyHTTPProxy] = "bad proxy" },
			want:   "http-proxy",
		},
		{
			name:   "socks5-proxy",
			mutate: func(ch model.Channel) { ch[model.KeySOCKS5Proxy] = "file:///tmp/socket" },
			want:   "socks5-proxy",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := model.Channel{model.KeyName: "Channel", model.KeyURL: "https://media.example/live.m3u8"}
			tc.mutate(ch)
			payload := secPayload(nil)
			payload.Configs = []*model.Config{{
				ID:        "bad-egress",
				Title:     "Bad egress",
				Type:      model.ConfigTypeRemote,
				RemoteURL: "https://source.example/list.m3u",
				Channels:  []model.Channel{ch},
			}}
			st, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			_, err = st.ImportBackup(secMarshal(t, payload), BackupRestoreReplace)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ImportBackup error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}
