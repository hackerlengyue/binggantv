package store

import (
	"database/sql"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"

	"kankan/internal/model"
)

func round56AuditBackupJSON(t *testing.T, payload BackupPayload) []byte {
	t.Helper()
	if payload.Version == 0 {
		payload.Version = currentBackupVersion
	}
	if payload.ExportedAt.IsZero() {
		payload.ExportedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	if payload.Settings == nil {
		payload.Settings = map[string]string{}
	}
	if payload.Configs == nil {
		payload.Configs = []*model.Config{}
	}
	if payload.Favorites == nil {
		payload.Favorites = []model.Favorite{}
	}
	if payload.UserProxies == nil {
		payload.UserProxies = []model.UserProxy{}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal backup payload: %v", err)
	}
	return raw
}

func TestRound56Audit1BackupRejectsMalformedUserProxyHost(t *testing.T) {
	badHosts := []struct {
		name string
		host string
	}{
		{"scheme_http", "http://127.0.0.1"},
		{"scheme_socks5", "socks5://127.0.0.1"},
		{"ipv4_with_port", "127.0.0.1:7890"},
		{"hostname_with_port", "proxy.example.com:8080"},
		{"userinfo", "user@host"},
		{"userinfo_with_pass", "user:pass@127.0.0.1"},
		{"path", "host/path"},
		{"ipv4_path", "127.0.0.1/x"},
		{"backslash", `host\path`},
		{"query", "host?q=1"},
		{"fragment", "host#frag"},
		{"bracketed_ipv4", "[127.0.0.1]"},
		{"bracketed_hostname", "[proxy.example.com]"},
		{"unclosed_bracket", "[::1"},
		{"unopened_bracket", "::1]"},
		{"empty_brackets", "[]"},
		{"double_brackets", "[[::1]]"},
		{"adjacent_brackets", "[::1][::2]"},
		{"internal_space", "127.0.0.1 2"},
		{"tab_char", "127.0.0.1\t2"},
		{"trailing_newline", "127.0.0.1\n"},
		{"carriage_return", "127.0.0.1\r"},
		{"nul_control", "127.0.0.1\x00"},
		{"low_control", "127.0.0.1\x1f"},
		{"del_control", "127.0.0.1\x7f"},
		{"empty", ""},
		{"spaces_only", "   "},
		{"ipv6_zone_with_port", "fe80::1%en0:8080"},
		{"ipv6_empty_zone", "fe80::1%"},
		{"percent_in_hostname", "proxy%2f.example.com"},
		{"unwise_angle_bracket", "bad<host"},
	}

	st := round56OpenStore(t)
	for _, tc := range badHosts {
		t.Run("backup/"+tc.name, func(t *testing.T) {
			raw := round56AuditBackupJSON(t, BackupPayload{
				UserProxies: []model.UserProxy{
					{
						ID:   "px-bad",
						Name: "Bad",
						Type: "HTTP",
						Host: tc.host,
						Port: "7890",
					},
				},
			})
			if _, err := parseAndValidateBackup(raw); err == nil {
				t.Fatalf("parseAndValidateBackup accepted malformed host %q", tc.host)
			}
			if _, err := st.ImportBackup(raw, BackupRestoreMerge); err == nil {
				t.Fatalf("ImportBackup accepted malformed host %q", tc.host)
			}
		})

		t.Run("save/"+tc.name, func(t *testing.T) {
			if _, err := st.SaveUserProxy(model.UserProxy{
				ID:   "px-save-bad",
				Name: "Bad",
				Type: "HTTP",
				Host: tc.host,
				Port: "7890",
			}); err == nil {
				t.Fatalf("SaveUserProxy accepted malformed host %q", tc.host)
			}
		})
	}
}

func TestRound56Audit1BackupAcceptsValidUserProxyHosts(t *testing.T) {
	validHosts := []struct {
		name         string
		host         string
		wantHostname string
	}{
		{"ipv4", "127.0.0.1", "127.0.0.1"},
		{"hostname", "proxy.example.com", "proxy.example.com"},
		{"bare_ipv6_loopback", "::1", "::1"},
		{"bare_ipv6_global", "2001:db8::1", "2001:db8::1"},
		{"bracketed_ipv6", "[::1]", "::1"},
		{"bracketed_ipv6_global", "[2001:db8::1]", "2001:db8::1"},
		{"ipv6_with_zone", "fe80::1%en0", "fe80::1%en0"},
		{"bracketed_ipv6_with_zone", "[fe80::1%en0]", "fe80::1%en0"},
		{"trimmed_spaces_ipv4", " 127.0.0.1 ", "127.0.0.1"},
	}

	st := round56OpenStore(t)
	for i, tc := range validHosts {
		t.Run(tc.name, func(t *testing.T) {
			proxyID := fmt.Sprintf("px-ok-%d", i)
			raw := round56AuditBackupJSON(t, BackupPayload{
				UserProxies: []model.UserProxy{
					{
						ID:       proxyID,
						Name:     "Valid " + tc.name,
						Type:     "SOCKS5",
						Host:     tc.host,
						Port:     "7890",
						Username: "alice",
						Password: "p@ss/word#1",
					},
				},
			})
			prep, err := parseAndValidateBackup(raw)
			if err != nil {
				t.Fatalf("parseAndValidateBackup(%q) failed: %v", tc.host, err)
			}
			if len(prep.proxies) != 1 {
				t.Fatalf("expected 1 prepared proxy, got %d", len(prep.proxies))
			}
			u, err := url.Parse(prep.proxies[0].URLString())
			if err != nil {
				t.Fatalf("url.Parse(URLString()) for %q failed: %v", tc.host, err)
			}
			if u.Hostname() != tc.wantHostname || u.Port() != "7890" {
				t.Fatalf("parsed URL mismatch for %q: host=%q port=%q (url=%q)", tc.host, u.Hostname(), u.Port(), prep.proxies[0].URLString())
			}

			saved, err := st.SaveUserProxy(prep.proxies[0])
			if err != nil {
				t.Fatalf("SaveUserProxy(%q) failed: %v", tc.host, err)
			}
			if saved.ID != proxyID {
				t.Fatalf("saved proxy ID = %q, want %q", saved.ID, proxyID)
			}
		})
	}
}

func TestRound56Audit1BackupFusionCalibrationBounds(t *testing.T) {
	badCases := []struct {
		name    string
		videoMs int
		audioMs int
	}{
		{"audio_over_max", 0, 15001},
		{"audio_under_min", 0, -15001},
		{"audio_huge", 0, 999999999},
		{"video_over_max", 15001, 0},
		{"video_under_min", -15001, 0},
		{"video_huge_neg", -999999999, 0},
	}

	for _, tc := range badCases {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			raw := round56AuditBackupJSON(t, BackupPayload{
				FusionCalibrations: []model.FusionCalibration{
					{
						ChannelKey:   "ch-cal-bad",
						VideoDelayMs: tc.videoMs,
						AudioDelayMs: tc.audioMs,
					},
				},
			})
			if _, err := parseAndValidateBackup(raw); err == nil {
				t.Fatalf("parseAndValidateBackup accepted out-of-range calibration video=%d audio=%d", tc.videoMs, tc.audioMs)
			}
		})
	}

	validCases := []struct {
		name    string
		videoMs int
		audioMs int
	}{
		{"min_bound", -15000, -15000},
		{"zero", 0, 0},
		{"max_bound", 15000, 15000},
		{"mixed_bounds", -15000, 15000},
	}

	for _, tc := range validCases {
		t.Run("accept/"+tc.name, func(t *testing.T) {
			raw := round56AuditBackupJSON(t, BackupPayload{
				FusionCalibrations: []model.FusionCalibration{
					{
						ChannelKey:   "ch-cal-ok",
						VideoDelayMs: tc.videoMs,
						AudioDelayMs: tc.audioMs,
					},
				},
			})
			prep, err := parseAndValidateBackup(raw)
			if err != nil {
				t.Fatalf("parseAndValidateBackup rejected valid boundary calibration video=%d audio=%d: %v", tc.videoMs, tc.audioMs, err)
			}
			if len(prep.calibrations) != 1 ||
				prep.calibrations[0].VideoDelayMs != tc.videoMs ||
				prep.calibrations[0].AudioDelayMs != tc.audioMs {
				t.Fatalf("unexpected prepared calibration: %+v", prep.calibrations)
			}
		})
	}
}

func TestRound56Audit1FusionCalibrationTamperedSQLiteAndSaveClamped(t *testing.T) {
	st := round56OpenStore(t)

	// Insert tampered out-of-range rows directly into SQLite.
	if _, err := st.db.Exec(
		`INSERT INTO fusion_calibration (channel_key, video_delay_ms, audio_delay_ms, updated_at)
		 VALUES (?, ?, ?, ?), (?, ?, ?, ?)`,
		"ch-tampered-pos", 999999999, 999999999, 1700000001,
		"ch-tampered-neg", -999999999, -999999999, 1700000002,
	); err != nil {
		t.Fatalf("insert tampered fusion_calibration: %v", err)
	}

	posCal, ok, err := st.GetFusionCalibration("ch-tampered-pos")
	if err != nil || !ok {
		t.Fatalf("GetFusionCalibration(pos): ok=%v err=%v", ok, err)
	}
	if posCal.VideoDelayMs != maxFusionDelayMs || posCal.AudioDelayMs != maxFusionDelayMs {
		t.Fatalf("tampered positive calibration not clamped: %+v", posCal)
	}

	negCal, ok, err := st.GetFusionCalibration("ch-tampered-neg")
	if err != nil || !ok {
		t.Fatalf("GetFusionCalibration(neg): ok=%v err=%v", ok, err)
	}
	if negCal.VideoDelayMs != minFusionDelayMs || negCal.AudioDelayMs != minFusionDelayMs {
		t.Fatalf("tampered negative calibration not clamped: %+v", negCal)
	}

	// ListFusionCalibrations must also return clamped values.
	list, err := st.ListFusionCalibrations()
	if err != nil || len(list) != 2 {
		t.Fatalf("ListFusionCalibrations: len=%d err=%v", len(list), err)
	}
	for _, cal := range list {
		if cal.VideoDelayMs < minFusionDelayMs || cal.VideoDelayMs > maxFusionDelayMs ||
			cal.AudioDelayMs < minFusionDelayMs || cal.AudioDelayMs > maxFusionDelayMs {
			t.Fatalf("ListFusionCalibrations returned unclamped row: %+v", cal)
		}
	}

	// SaveFusionCalibration must clamp values before persisting.
	if err := st.SaveFusionCalibration(model.FusionCalibration{
		ChannelKey:   "ch-save-clamped",
		VideoDelayMs: 500000,
		AudioDelayMs: -500000,
	}); err != nil {
		t.Fatalf("SaveFusionCalibration: %v", err)
	}
	var rawVideo, rawAudio int
	if err := st.db.QueryRow(
		`SELECT video_delay_ms, audio_delay_ms FROM fusion_calibration WHERE channel_key = ?`,
		"ch-save-clamped",
	).Scan(&rawVideo, &rawAudio); err != nil {
		t.Fatalf("query raw saved fusion_calibration: %v", err)
	}
	if rawVideo != maxFusionDelayMs || rawAudio != minFusionDelayMs {
		t.Fatalf("SaveFusionCalibration persisted unclamped values: video=%d audio=%d", rawVideo, rawAudio)
	}
}

func TestRound56Audit1PlaybackProgressTamperedSQLiteAndSaveSanitized(t *testing.T) {
	st := round56OpenStore(t)

	// Insert tampered rows directly into SQLite:
	// - TEXT 'NaN' scans into float64 as math.NaN()
	// - 9e999 / -9e999 evaluate to IEEE 754 +Inf / -Inf in SQLite REAL
	// - negative and absurdly huge finite numbers (-5, 1e15)
	// - position exceeding duration (500 > 120)
	if _, err := st.db.Exec(
		`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at) VALUES
		 ('catchup:tampered-nan', 'catchup', 'NaN', 'NaN', 1700000010),
		 ('catchup:tampered-pinf', 'catchup', 9e999, 9e999, 1700000011),
		 ('catchup:tampered-ninf', 'catchup', -9e999, -9e999, 1700000012),
		 ('catchup:tampered-neg', 'catchup', -5, -10, 1700000013),
		 ('catchup:tampered-huge', 'catchup', 1e15, 1e15, 1700000014),
		 ('catchup:tampered-overdur', 'catchup', 500, 120, 1700000015),
		 ('catchup:valid', 'catchup', 42.5, 3600, 1700000016)`,
	); err != nil {
		t.Fatalf("insert tampered playback_progress: %v", err)
	}

	want := map[string][2]float64{
		"catchup:tampered-nan":     {0, 0},
		"catchup:tampered-pinf":    {0, 0},
		"catchup:tampered-ninf":    {0, 0},
		"catchup:tampered-neg":     {0, 0},
		"catchup:tampered-huge":    {0, 0},
		"catchup:tampered-overdur": {120, 120},
		"catchup:valid":            {42.5, 3600},
	}

	checkProg := func(t *testing.T, source string, p model.PlaybackProgress) {
		t.Helper()
		exp, ok := want[p.ID]
		if !ok {
			t.Fatalf("%s: unexpected id %q", source, p.ID)
		}
		if math.IsNaN(p.PositionSec) || math.IsInf(p.PositionSec, 0) ||
			math.IsNaN(p.DurationSec) || math.IsInf(p.DurationSec, 0) {
			t.Fatalf("%s(%s): non-finite values returned: %+v", source, p.ID, p)
		}
		if p.PositionSec != exp[0] || p.DurationSec != exp[1] {
			t.Fatalf("%s(%s): got pos=%v dur=%v, want pos=%v dur=%v", source, p.ID, p.PositionSec, p.DurationSec, exp[0], exp[1])
		}
	}

	for id := range want {
		got, ok, err := st.GetPlaybackProgress(id)
		if err != nil || !ok {
			t.Fatalf("GetPlaybackProgress(%s): ok=%v err=%v", id, ok, err)
		}
		checkProg(t, "GetPlaybackProgress", got)
	}

	listed, err := st.ListPlaybackProgress()
	if err != nil || len(listed) != len(want) {
		t.Fatalf("ListPlaybackProgress: len=%d err=%v", len(listed), err)
	}
	for _, p := range listed {
		checkProg(t, "ListPlaybackProgress", p)
	}

	prefixed, err := st.CatchupProgressByPrefix("catchup:")
	if err != nil || len(prefixed) != len(want) {
		t.Fatalf("CatchupProgressByPrefix: len=%d err=%v", len(prefixed), err)
	}
	for _, p := range prefixed {
		checkProg(t, "CatchupProgressByPrefix", p)
	}

	// SavePlaybackProgress must also sanitize NaN/Inf/negative/huge inputs before persisting.
	for _, tc := range []struct {
		id  string
		pos float64
		dur float64
	}{
		{"save-nan", math.NaN(), math.NaN()},
		{"save-pinf", math.Inf(1), math.Inf(1)},
		{"save-ninf", math.Inf(-1), math.Inf(-1)},
		{"save-neg", -5, -10},
		{"save-huge", 1e15, 1e15},
	} {
		if err := st.SavePlaybackProgress(model.PlaybackProgress{
			ID:          tc.id,
			Kind:        "network",
			PositionSec: tc.pos,
			DurationSec: tc.dur,
		}); err != nil {
			t.Fatalf("SavePlaybackProgress(%s): %v", tc.id, err)
		}
		var rawPos, rawDur float64
		if err := st.db.QueryRow(
			`SELECT position_sec, duration_sec FROM playback_progress WHERE id = ?`,
			tc.id,
		).Scan(&rawPos, &rawDur); err != nil {
			t.Fatalf("query raw playback_progress(%s): %v", tc.id, err)
		}
		if rawPos != 0 || rawDur != 0 {
			t.Fatalf("SavePlaybackProgress(%s) persisted raw pos=%v dur=%v, want 0/0", tc.id, rawPos, rawDur)
		}
	}

	// Backup validation rejects absurdly huge playback progress values as well.
	hugeRaw := round56AuditBackupJSON(t, BackupPayload{
		PlaybackProgress: []model.PlaybackProgress{
			{ID: "p-huge", Kind: "network", PositionSec: 1e15, DurationSec: 3600},
		},
	})
	if _, err := parseAndValidateBackup(hugeRaw); err == nil {
		t.Fatalf("parseAndValidateBackup accepted absurd PositionSec=1e15")
	}
	hugeDurRaw := round56AuditBackupJSON(t, BackupPayload{
		PlaybackProgress: []model.PlaybackProgress{
			{ID: "p-huge-dur", Kind: "network", PositionSec: 10, DurationSec: 1e15},
		},
	})
	if _, err := parseAndValidateBackup(hugeDurRaw); err == nil {
		t.Fatalf("parseAndValidateBackup accepted absurd DurationSec=1e15")
	}
}

func TestRound56Audit1ProxyValidationNeverLeaksCredentials(t *testing.T) {
	const secretUser = "audit-secret-user-9182"
	const secretPass = "audit-secret-pass-7364"

	st := round56OpenStore(t)
	badPorts := []string{"+8080", "-80", "08080", "0", "65536", "80abc"}
	for _, port := range badPorts {
		t.Run("port/"+port, func(t *testing.T) {
			p := model.UserProxy{
				ID:       "px-cred-leak",
				Name:     "CredTest",
				Type:     "HTTP",
				Host:     "127.0.0.1",
				Port:     port,
				Username: secretUser,
				Password: secretPass,
			}

			if _, err := st.SaveUserProxy(p); err == nil {
				t.Fatalf("SaveUserProxy accepted invalid port %q", port)
			} else if strings.Contains(err.Error(), secretUser) || strings.Contains(err.Error(), secretPass) {
				t.Fatalf("SaveUserProxy error leaked credentials for port %q: %v", port, err)
			}

			raw := round56AuditBackupJSON(t, BackupPayload{UserProxies: []model.UserProxy{p}})
			if _, err := parseAndValidateBackup(raw); err == nil {
				t.Fatalf("parseAndValidateBackup accepted invalid port %q", port)
			} else if strings.Contains(err.Error(), secretUser) || strings.Contains(err.Error(), secretPass) {
				t.Fatalf("parseAndValidateBackup error leaked credentials for port %q: %v", port, err)
			}

			if err := validateUserProxyURL(p); err == nil {
				t.Fatalf("validateUserProxyURL accepted invalid port %q", port)
			} else if strings.Contains(err.Error(), secretUser) || strings.Contains(err.Error(), secretPass) {
				t.Fatalf("validateUserProxyURL error leaked credentials for port %q: %v", port, err)
			}
		})
	}

	// Even when validateUserProxyURL fails inside url.Parse on a bad host,
	// credentials must never appear in the error string.
	badURLProxy := model.UserProxy{
		Type:     "SOCKS5",
		Host:     "bad host\x7f",
		Port:     "7890",
		Username: secretUser,
		Password: secretPass,
	}
	if err := validateUserProxyURL(badURLProxy); err == nil {
		t.Fatalf("validateUserProxyURL accepted bad host %q", badURLProxy.Host)
	} else if strings.Contains(err.Error(), secretUser) || strings.Contains(err.Error(), secretPass) {
		t.Fatalf("validateUserProxyURL parse error leaked credentials: %v", err)
	}
}

func TestRound56Audit1IPv6ZonePercent25Normalization(t *testing.T) {
	st := round56OpenStore(t)

	cases := []struct {
		name         string
		host         string
		wantHost     string
		wantURL      string
		wantHostname string
	}{
		{"bracketed_escaped_zone", "[fe80::1%25en0]", "[fe80::1%en0]", "http://[fe80::1%25en0]:7890", "fe80::1%en0"},
		{"bare_escaped_zone", "fe80::1%25en0", "fe80::1%en0", "http://[fe80::1%25en0]:7890", "fe80::1%en0"},
		{"bracketed_raw_zone", "[fe80::1%en0]", "[fe80::1%en0]", "http://[fe80::1%25en0]:7890", "fe80::1%en0"},
		{"bare_raw_zone", "fe80::1%en0", "fe80::1%en0", "http://[fe80::1%25en0]:7890", "fe80::1%en0"},
		{"zone_starting_with_25_escaped", "[fe80::1%2525eth]", "[fe80::1%25eth]", "http://[fe80::1%2525eth]:7890", "fe80::1%25eth"},
		{"zone_starting_with_hex_raw", "[fe80::1%be0]", "[fe80::1%be0]", "http://[fe80::1%25be0]:7890", "fe80::1%be0"},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := model.UserProxy{
				ID:   fmt.Sprintf("px-v6z-%d", i),
				Name: tc.name,
				Type: "HTTP",
				Host: tc.host,
				Port: "7890",
			}

			// SaveUserProxy normalizes persisted host once at input and URLString() escapes the stored zone.
			saved, err := st.SaveUserProxy(in)
			if err != nil {
				t.Fatalf("SaveUserProxy(%q) failed: %v", tc.host, err)
			}
			if saved.Host != tc.wantHost {
				t.Fatalf("saved.Host = %q, want %q", saved.Host, tc.wantHost)
			}
			savedURL := saved.URLString()
			if savedURL != tc.wantURL {
				t.Fatalf("saved.URLString() = %q, want %q", savedURL, tc.wantURL)
			}
			u, err := url.Parse(savedURL)
			if err != nil {
				t.Fatalf("url.Parse(%q): %v", savedURL, err)
			}
			if u.Hostname() != tc.wantHostname {
				t.Fatalf("parsed hostname = %q, want %q", u.Hostname(), tc.wantHostname)
			}

			// Re-saving an existing proxy via SaveUserProxy or SaveUserProxyCanonical must
			// preserve canonical stored IPv6 zones (including zones starting with "25").
			edited := saved
			edited.Name = tc.name + "-edited"
			resaved, err := st.SaveUserProxy(edited)
			if err != nil {
				t.Fatalf("SaveUserProxy(edited %q) failed: %v", edited.Host, err)
			}
			if resaved.Host != tc.wantHost || resaved.URLString() != tc.wantURL {
				t.Fatalf("re-saved proxy mutated host: got host=%q url=%q, want host=%q url=%q",
					resaved.Host, resaved.URLString(), tc.wantHost, tc.wantURL)
			}
			canonSaved, err := st.SaveUserProxyCanonical(edited)
			if err != nil {
				t.Fatalf("SaveUserProxyCanonical(%q) failed: %v", edited.Host, err)
			}
			if canonSaved.Host != tc.wantHost || canonSaved.URLString() != tc.wantURL {
				t.Fatalf("canonical save mutated host: got host=%q url=%q, want host=%q url=%q",
					canonSaved.Host, canonSaved.URLString(), tc.wantHost, tc.wantURL)
			}

			// Backup export & restore must preserve stored canonical hosts identically.
			exported, err := st.ExportBackup()
			if err != nil {
				t.Fatalf("ExportBackup failed: %v", err)
			}
			restoredStore := round56OpenStore(t)
			if _, err := restoredStore.ImportBackup(exported, BackupRestoreReplace); err != nil {
				t.Fatalf("ImportBackup failed: %v", err)
			}
			listed, err := restoredStore.ListUserProxies()
			if err != nil {
				t.Fatalf("ListUserProxies after restore: %v", err)
			}
			var found *model.UserProxy
			for j := range listed {
				if listed[j].ID == saved.ID {
					found = &listed[j]
					break
				}
			}
			if found == nil {
				t.Fatalf("restored proxy %q not found", saved.ID)
			}
			if found.Host != tc.wantHost || found.URLString() != tc.wantURL {
				t.Fatalf("backup round-trip mutated host: got host=%q url=%q, want host=%q url=%q",
					found.Host, found.URLString(), tc.wantHost, tc.wantURL)
			}
		})
	}
}

func TestRound56Audit1UserProxyDNSValidation(t *testing.T) {
	st := round56OpenStore(t)

	badDNS := []struct {
		name string
		host string
	}{
		{"consecutive_dots", "bad..example"},
		{"leading_dot", ".example.com"},
		{"leading_hyphen", "-bad.example"},
		{"trailing_hyphen", "bad-.example"},
		{"root_dot_only", "."},
		{"double_trailing_dot", "example.."},
		{"label_too_long", strings.Repeat("a", 64) + ".example"},
		{"name_too_long", strings.Repeat("a.", 127) + "a"},
	}

	for _, tc := range badDNS {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			p := model.UserProxy{ID: "px-dns-bad", Name: "BadDNS", Type: "HTTP", Host: tc.host, Port: "8080"}
			if _, err := st.SaveUserProxy(p); err == nil {
				t.Fatalf("SaveUserProxy accepted malformed DNS host %q", tc.host)
			}
			raw := round56AuditBackupJSON(t, BackupPayload{UserProxies: []model.UserProxy{p}})
			if _, err := parseAndValidateBackup(raw); err == nil {
				t.Fatalf("parseAndValidateBackup accepted malformed DNS host %q", tc.host)
			}
		})
	}

	goodHosts := []string{
		"proxy_1.my-host.example.",
		"localhost",
		"127.0.0.1",
		"[::1]",
	}
	for i, host := range goodHosts {
		t.Run("accept/"+host, func(t *testing.T) {
			p := model.UserProxy{
				ID:   fmt.Sprintf("px-dns-ok-%d", i),
				Name: "GoodDNS",
				Type: "HTTP",
				Host: host,
				Port: "8080",
			}
			if _, err := st.SaveUserProxy(p); err != nil {
				t.Fatalf("SaveUserProxy rejected valid host %q: %v", host, err)
			}
			raw := round56AuditBackupJSON(t, BackupPayload{UserProxies: []model.UserProxy{p}})
			if _, err := parseAndValidateBackup(raw); err != nil {
				t.Fatalf("parseAndValidateBackup rejected valid host %q: %v", host, err)
			}
		})
	}
}

func TestRound56Audit1PlaybackProgressMalformedTextAndNullSQLite(t *testing.T) {
	st := round56OpenStore(t)

	// Recreate playback_progress without NOT NULL to simulate a tampered/corrupted SQLite file
	// containing both non-numeric TEXT ('invalid') and SQL NULL in REAL columns.
	if _, err := st.db.Exec(`
		DROP TABLE playback_progress;
		CREATE TABLE playback_progress (
			id TEXT PRIMARY KEY,
			kind TEXT NOT NULL DEFAULT 'network',
			position_sec REAL,
			duration_sec REAL,
			updated_at INTEGER NOT NULL
		);
		INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at) VALUES
			('catchup:invalid-text', 'catchup', 'invalid', 'invalid', 1700000100),
			('catchup:null-vals', 'catchup', NULL, NULL, 1700000101),
			('catchup:mixed-good', 'catchup', '45.5', 120, 1700000102);
	`); err != nil {
		t.Fatalf("seed tampered playback_progress: %v", err)
	}

	want := map[string][2]float64{
		"catchup:invalid-text": {0, 0},
		"catchup:null-vals":    {0, 0},
		"catchup:mixed-good":   {45.5, 120},
	}

	for id, exp := range want {
		got, ok, err := st.GetPlaybackProgress(id)
		if err != nil || !ok {
			t.Fatalf("GetPlaybackProgress(%s): ok=%v err=%v", id, ok, err)
		}
		if got.PositionSec != exp[0] || got.DurationSec != exp[1] {
			t.Fatalf("GetPlaybackProgress(%s) = (%v, %v), want (%v, %v)", id, got.PositionSec, got.DurationSec, exp[0], exp[1])
		}
	}

	prefixed, err := st.CatchupProgressByPrefix("catchup:")
	if err != nil || len(prefixed) != len(want) {
		t.Fatalf("CatchupProgressByPrefix: len=%d err=%v", len(prefixed), err)
	}
	for _, p := range prefixed {
		exp := want[p.ID]
		if p.PositionSec != exp[0] || p.DurationSec != exp[1] {
			t.Fatalf("CatchupProgressByPrefix(%s) = (%v, %v), want (%v, %v)", p.ID, p.PositionSec, p.DurationSec, exp[0], exp[1])
		}
	}

	exported, err := st.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup failed on malformed playback_progress: %v", err)
	}
	var payload BackupPayload
	if err := json.Unmarshal(exported, &payload); err != nil {
		t.Fatalf("unmarshal exported backup: %v", err)
	}
	if len(payload.PlaybackProgress) != len(want) {
		t.Fatalf("ExportBackup playbackProgress count = %d, want %d", len(payload.PlaybackProgress), len(want))
	}
	for _, p := range payload.PlaybackProgress {
		exp := want[p.ID]
		if p.PositionSec != exp[0] || p.DurationSec != exp[1] {
			t.Fatalf("ExportBackup playbackProgress(%s) = (%v, %v), want (%v, %v)", p.ID, p.PositionSec, p.DurationSec, exp[0], exp[1])
		}
	}
}

func TestRound56Audit1FusionCalibrationMalformedRealTextAndNullSQLite(t *testing.T) {
	st := round56OpenStore(t)

	// Recreate fusion_calibration without NOT NULL to simulate a tampered SQLite file
	// containing REAL (1e20, -1e20), TEXT ('bad'), and SQL NULL in INTEGER columns.
	if _, err := st.db.Exec(`
		DROP TABLE fusion_calibration;
		CREATE TABLE fusion_calibration (
			channel_key TEXT PRIMARY KEY,
			video_delay_ms INTEGER,
			audio_delay_ms INTEGER,
			updated_at INTEGER NOT NULL
		);
		INSERT INTO fusion_calibration (channel_key, video_delay_ms, audio_delay_ms, updated_at) VALUES
			('ch-real-pos', 1e20, 1e20, 1700000200),
			('ch-real-neg', -1e20, -1e20, 1700000201),
			('ch-bad-text', 'bad', 'bad', 1700000202),
			('ch-null', NULL, NULL, 1700000203);
	`); err != nil {
		t.Fatalf("seed tampered fusion_calibration: %v", err)
	}

	want := map[string][2]int{
		"ch-real-pos": {maxFusionDelayMs, maxFusionDelayMs},
		"ch-real-neg": {minFusionDelayMs, minFusionDelayMs},
		"ch-bad-text": {0, 0},
		"ch-null":     {0, 0},
	}

	for key, exp := range want {
		got, ok, err := st.GetFusionCalibration(key)
		if err != nil || !ok {
			t.Fatalf("GetFusionCalibration(%s): ok=%v err=%v", key, ok, err)
		}
		if got.VideoDelayMs != exp[0] || got.AudioDelayMs != exp[1] {
			t.Fatalf("GetFusionCalibration(%s) = (%d, %d), want (%d, %d)", key, got.VideoDelayMs, got.AudioDelayMs, exp[0], exp[1])
		}
	}

	exported, err := st.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup failed on malformed fusion_calibration: %v", err)
	}
	var payload BackupPayload
	if err := json.Unmarshal(exported, &payload); err != nil {
		t.Fatalf("unmarshal exported backup: %v", err)
	}
	if len(payload.FusionCalibrations) != len(want) {
		t.Fatalf("ExportBackup fusionCalibrations count = %d, want %d", len(payload.FusionCalibrations), len(want))
	}
	for _, cal := range payload.FusionCalibrations {
		exp := want[cal.ChannelKey]
		if cal.VideoDelayMs != exp[0] || cal.AudioDelayMs != exp[1] {
			t.Fatalf("ExportBackup fusionCalibrations(%s) = (%d, %d), want (%d, %d)", cal.ChannelKey, cal.VideoDelayMs, cal.AudioDelayMs, exp[0], exp[1])
		}
	}
}

func TestRound56AuditAYStoreResilience(t *testing.T) {
	t.Run("corrupt favorite json preserved instead of collapsed", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "fav.db")
		st, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := st.db.Exec(`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES ('corrupt-1', '{broken', 0, 1700000001)`); err != nil {
			st.Close()
			t.Fatalf("seed corrupt fav: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		st2, err := Open(dbPath)
		if err != nil {
			t.Fatalf("re-Open: %v", err)
		}
		defer st2.Close()
		var gotKey, gotJSON string
		if err := st2.db.QueryRow(`SELECT key, channel_json FROM favorites WHERE key = 'corrupt-1'`).Scan(&gotKey, &gotJSON); err != nil {
			t.Fatalf("corrupt favorite row was lost during migrateFavoriteKeys: %v", err)
		}
		if gotJSON != "{broken" {
			t.Fatalf("corrupt favorite json mutated to %q, want original '{broken'", gotJSON)
		}
	})

	t.Run("legacy schema upgrades missing configs columns", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "legacy.db")
		rawDB, err := sql.Open("sqlite3", dbPath)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		_, err = rawDB.Exec(`CREATE TABLE configs (id TEXT PRIMARY KEY, title TEXT NOT NULL, config_type TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
			INSERT INTO configs (id, title, config_type, created_at, updated_at) VALUES ('cfg-old', 'Legacy', 'local', 1700000000, 1700000000);`)
		_ = rawDB.Close()
		if err != nil {
			t.Fatalf("seed legacy db: %v", err)
		}
		st, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open legacy db: %v", err)
		}
		defer st.Close()
		cfgs, err := st.ListConfigs()
		if err != nil {
			t.Fatalf("ListConfigs on upgraded legacy db: %v", err)
		}
		if len(cfgs) != 1 || cfgs[0].ID != "cfg-old" {
			t.Fatalf("upgraded configs = %+v, want [cfg-old]", cfgs)
		}
	})

	t.Run("empty config id skipped and corrupt channels_json errors", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()
		if _, err := st.db.Exec(`INSERT INTO configs (id, title, config_type, created_at, updated_at) VALUES ('', 'EmptyID', 'local', 1700000000, 1700000000)`); err != nil {
			t.Fatalf("seed empty id: %v", err)
		}
		cfgs, err := st.ListConfigs()
		if err != nil {
			t.Fatalf("ListConfigs: %v", err)
		}
		if len(cfgs) != 0 {
			t.Fatalf("expected empty-id row skipped, got %d configs", len(cfgs))
		}
		if _, err := st.db.Exec(`INSERT INTO configs (id, title, config_type, channels_json, created_at, updated_at) VALUES ('cfg-bad', 'BadJSON', 'local', '{broken', 1700000000, 1700000000)`); err != nil {
			t.Fatalf("seed corrupt channels_json: %v", err)
		}
		if _, err := st.GetConfig("cfg-bad"); err == nil {
			t.Fatal("expected error decoding corrupt channels_json, got nil")
		}
	})

	t.Run("OpenOrRecover quarantines corrupt sqlite file", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "kankan.db")
		if err := os.WriteFile(dbPath, []byte("not a valid sqlite database payload"), 0o600); err != nil {
			t.Fatalf("write corrupt db: %v", err)
		}
		st, backupPath, err := OpenOrRecover(dbPath)
		if err != nil {
			t.Fatalf("OpenOrRecover: %v", err)
		}
		defer st.Close()
		if backupPath == "" {
			t.Fatal("expected non-empty quarantine backup path")
		}
		if _, statErr := os.Stat(backupPath); statErr != nil {
			t.Fatalf("quarantine backup missing at %s: %v", backupPath, statErr)
		}
		if _, err := st.ListConfigs(); err != nil {
			t.Fatalf("fresh recovered db ListConfigs failed: %v", err)
		}
	})
}
