package epg

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
	"unsafe"

	"binggantv/internal/model"
)

const wave13XtreamSchedule = `{"epg_listings":[{"title":"Morning news","start":"2026-05-18T08:00:00Z","end":"2026-05-18T10:00:00Z"}]}`

func TestWave13XtreamPlaybackHeadersAreOriginScoped(t *testing.T) {
	want := http.Header{
		"Authorization":       {"Bearer playback-auth"},
		"Proxy-Authorization": {"Basic playback-proxy"},
		"Cookie":              {"session=playback-cookie"},
		"X-Api-Key":           {"playback-key"},
		"X-Provider-Token":    {"playback-token"},
		"Referer":             {"https://playback.example/?token=playback-referer"},
	}
	requests := make(chan http.Header, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/panel/player_api.php" || r.URL.Query().Get("stream_id") != "42" {
			t.Error("lookup did not reach the Xtream API for the expected stream")
		}
		requests <- r.Header.Clone()
		io.WriteString(w, wave13XtreamSchedule)
	}))
	defer server.Close()
	now := time.Date(2026, 5, 18, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, streamURL string
		cfg             *model.Config
		keep            bool
	}{
		{"same origin", server.URL + "/live/42.ts", nil, true},
		{"different host", "http://other.example/live/42.ts", nil, false},
		{"different port", "http://127.0.0.1:1/live/42.ts", &model.Config{Type: model.ConfigTypeMerge}, false},
		{"different scheme", "https://" + strings.TrimPrefix(server.URL, "http://") + "/live/42.ts", nil, false},
		{"unknown origin", "", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var headerLines []string
			for name, value := range want {
				if name != "Referer" {
					headerLines = append(headerLines, name+": "+value[0])
				}
			}
			ch := model.Channel{
				model.KeyURL:           tc.streamURL,
				model.KeyXtreamServer:  strings.TrimPrefix(server.URL, "http://") + "/panel",
				model.KeyStreamID:      "42",
				model.KeyHTTPHeader:    strings.Join(headerLines, "\n"),
				model.KeyHTTPReferrer:  want.Get("Referer"),
				model.KeyHTTPUserAgent: "Wave13-Agent",
			}
			specs := BuildSourcePriorityForChannel(tc.cfg, ch, "")
			if len(specs) != 1 || specs[0].Kind != formatXtream {
				t.Fatalf("sources = %+v, want one Xtream source", specs)
			}
			for name, value := range want {
				expected := ""
				if tc.keep {
					expected = value[0]
				}
				if got := specs[0].Headers[name]; got != expected {
					t.Errorf("built %s = %q, want %q", name, got, expected)
				}
				// A caller can add playback headers after source construction.
				specs[0].Headers[name] = value[0]
			}
			mgr := NewManager("", time.Hour)
			result := mgr.Lookup(t.Context(), server.Client(), ch, specs, now)
			if result.Current == nil {
				t.Fatalf("Xtream lookup failed: %+v", result.Attempts)
			}
			got := <-requests
			for name, value := range want {
				expected := ""
				// The shared request builder blocks Proxy-Authorization on all requests.
				if tc.keep && name != "Proxy-Authorization" {
					expected = value[0]
				}
				if got.Get(name) != expected {
					t.Errorf("sent %s = %q, want %q", name, got.Get(name), expected)
				}
			}
			if got.Get("User-Agent") != "Wave13-Agent" {
				t.Errorf("safe User-Agent = %q", got.Get("User-Agent"))
			}
		})
	}
}

func TestWave13LookupRedactsSourceURLs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		q := r.URL.Query()
		if !ok || user != "basic-user" || password != "basic-password" || q.Get("username") != "xtream-user" ||
			q.Get("password") != "xtream-password" || q.Get("token") != "secret-token" {
			t.Error("diagnostic redaction changed the request credentials")
		}
		io.WriteString(w, wave13XtreamSchedule)
	}))
	defer server.Close()
	endpoint := server.URL + "/player_api.php"
	raw := "basic-user:basic-password@" + strings.TrimPrefix(endpoint, "http://") +
		"?username=xtream-user&password=xtream-password&token=secret-token&key=secret-key&auth=secret-auth&sig=secret-sig&lang=en#secret-fragment"
	safe := endpoint + "?username=***&password=***&token=***&key=***&auth=***&sig=***&lang=en"
	spec := SourceSpec{URL: raw, Kind: formatXtream, StreamID: "42"}
	failed := spec
	failed.ClientErr = errors.New("could not configure transport for http://" + raw)
	ch := model.Channel{model.KeyURL: server.URL + "/live/42.ts"}
	mgr := NewManager("", time.Hour)
	now := time.Date(2026, 5, 18, 9, 0, 0, 0, time.UTC)
	specs := []SourceSpec{failed, spec, spec}
	for _, tc := range []struct {
		name   string
		lookup func() LookupResult
		winner bool
	}{
		{"live", func() LookupResult { return mgr.Lookup(t.Context(), server.Client(), ch, specs, now) }, true},
		{"expired fallback", func() LookupResult {
			return mgr.Lookup(t.Context(), server.Client(), ch, specs, now.Add(24*time.Hour))
		}, true},
		{"date", func() LookupResult {
			return mgr.LookupForDate(t.Context(), server.Client(), ch, specs, now, now)
		}, true},
		{"out of range", func() LookupResult {
			return mgr.LookupForDate(t.Context(), server.Client(), ch, specs, now, now.AddDate(0, 0, 1))
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := tc.lookup()
			if tc.winner && (len(result.Programs) == 0 || result.SourceURL != safe) {
				t.Errorf("winner contains %d programmes from %q, want a schedule from %q", len(result.Programs), result.SourceURL, safe)
			}
			if !tc.winner && (len(result.Programs) != 0 || result.SourceURL != "") {
				t.Errorf("out-of-range lookup returned a schedule from %q", result.SourceURL)
			}
			if len(result.Attempts) != len(specs) {
				t.Fatalf("got %d attempts, want %d", len(result.Attempts), len(specs))
			}
			for i, attempt := range result.Attempts {
				if attempt.SourceURL != safe {
					t.Errorf("attempt %d source URL = %q, want %q", i, attempt.SourceURL, safe)
				}
				for _, marker := range []string{"basic-", "xtream-", "secret-"} {
					if strings.Contains(attempt.Error, marker) {
						t.Errorf("attempt %d error exposes credentials: %q", i, attempt.Error)
					}
				}
			}
		})
	}
}

func TestWave13RejectsWindowsUNCAndDeviceCalendarPaths(t *testing.T) {
	previous := calendarGOOS
	calendarGOOS = "windows"
	t.Cleanup(func() { calendarGOOS = previous })
	for _, path := range []string{
		`\\server\share\event.ics`, `//server/share/event.ics`, `/\server\share\event.ics`,
		`\\?\UNC\server\share\event.ics`, `\\?\C:\Temp\event.ics`, `\\.\pipe\event.ics`, `\??\C:\Temp\event.ics`,
	} {
		if err := OpenICSFile(" " + path + " "); !errors.Is(err, errNonlocalICSPath) {
			t.Errorf("OpenICSFile(%q) = %v, want a path rejection before filesystem access", path, err)
		}
	}
	for _, path := range []string{`C:\Temp\节目 单.ics`, `C:/Temp/节目 单.ics`, `节目 单.ics`, filepath.Join(t.TempDir(), "节目 单.ics")} {
		if isWindowsUNCOrDevicePath(path) {
			t.Errorf("local path %q was rejected", path)
		}
	}
}

func TestWave13JSONProgrammeFieldAndRowLimits(t *testing.T) {
	longText := strings.Repeat("界", 1<<19)
	oversizedTitle := strings.Repeat("T", maxProgrammeTitleBytes-1) + longText
	oversizedDesc := strings.Repeat("D", maxJSONProgrammeDescBytes-1) + longText
	oversizedName := strings.Repeat("N", maxXMLTVChannelIDBytes-1) + longText
	for _, tc := range []struct {
		name, array string
		parse       func([]byte) ([]Programme, error)
		document    map[string]any
	}{
		{"DIYP", "epg_data", func(body []byte) ([]Programme, error) { return parseDIYP(body, "", time.UTC) }, map[string]any{
			"date": "2026-05-18", "channel_name": oversizedName,
			"epg_data": []map[string]any{{"start": "08:00", "end": "10:00", "title": oversizedTitle, "desc": oversizedDesc}},
		}},
		{"Xtream", "epg_listings", ParseXtreamEPG, map[string]any{
			"epg_listings": []map[string]any{{
				"start": longText, "end": longText, "start_timestamp": "1779091200", "stop_timestamp": "1779098400",
				"title": base64.StdEncoding.EncodeToString([]byte(oversizedTitle)), "description": oversizedDesc,
				"channel_name": oversizedName, "channel_id": oversizedName,
			}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(tc.document)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := tc.parse(body)
			if err != nil || len(rows) != 1 {
				t.Fatalf("got %d programmes, err %v", len(rows), err)
			}
			p := rows[0]
			for _, field := range []struct {
				name, got, want string
			}{
				{"title", p.Title, oversizedTitle[:maxProgrammeTitleBytes-1]},
				{"description", p.Desc, oversizedDesc[:maxJSONProgrammeDescBytes-1]},
				{"channel name", p.ChannelName, oversizedName[:maxXMLTVChannelIDBytes-1]},
			} {
				if field.got != field.want || !utf8.ValidString(field.got) {
					t.Errorf("%s has %d bytes, want a valid prefix of %d bytes", field.name, len(field.got), len(field.want))
				}
			}
			if tc.name == "Xtream" && (p.ChannelID != oversizedName[:maxXMLTVChannelIDBytes-1] ||
				p.StartRaw != "1779091200" || p.StopRaw != "1779098400") {
				t.Errorf("Xtream channel ID has %d bytes and raw times have %d and %d bytes", len(p.ChannelID), len(p.StartRaw), len(p.StopRaw))
			}
			tooMany := `{"` + tc.array + `":[` + strings.Repeat("null,", maxParsedProgrammes) + `null]}`
			if _, err := tc.parse([]byte(tooMany)); !errors.Is(err, errTooManyProgrammes) {
				t.Errorf("row limit returned %v, want %v", err, errTooManyProgrammes)
			}
		})
	}
}

func TestWave13DIYPCacheSharesDetachedChannelNames(t *testing.T) {
	buffer := "NewsNewsSports" + strings.Repeat("padding", 1<<18)
	programs := []Programme{{ChannelName: buffer[:4]}, {ChannelName: buffer[4:8]}, {ChannelName: buffer[8:14]}}
	got := cloneDIYPCacheProgrammes(programs)
	for i, p := range got {
		if p.ChannelName != programs[i].ChannelName || unsafe.StringData(p.ChannelName) == unsafe.StringData(programs[i].ChannelName) {
			t.Errorf("channel name %d was not detached from the input", i)
		}
	}
	if unsafe.StringData(got[0].ChannelName) != unsafe.StringData(got[1].ChannelName) {
		t.Error("adjacent programmes with the same name received separate copies")
	}
}

func TestWave13CleanupRemovesOnlyStaleEmptyCalendarFallbacks(t *testing.T) {
	temp := t.TempDir()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, temp)
	}
	stale := time.Now().Add(-2 * icsShutdownStaleAge)
	cases := []struct {
		name, file, content string
		old, remove         bool
	}{
		{defaultCalendarDirName + "-empty", "", "", true, true},
		{defaultCalendarDirName + "-expired", icsFilenamePrefix + "expired.ics", icsHeader, true, true},
		{defaultCalendarDirName + "-occupied", "keep.txt", "foreign", true, false},
		{defaultCalendarDirName + "-fresh-file", icsFilenamePrefix + "fresh.ics", icsHeader, true, false},
		{defaultCalendarDirName + "-fresh-dir", "", "", false, false},
		{defaultCalendarDirName, "", "", true, false},
	}
	for _, tc := range cases {
		dir := filepath.Join(temp, tc.name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := restrictCalendarDir(dir); err != nil {
			t.Fatal(err)
		}
		if tc.file != "" {
			path := filepath.Join(dir, tc.file)
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.remove {
				if err := os.Chtimes(path, stale, stale); err != nil {
					t.Fatal(err)
				}
			}
		}
		if tc.old {
			if err := os.Chtimes(dir, stale, stale); err != nil {
				t.Fatal(err)
			}
		}
	}
	CleanupCalendarTempDir()
	for _, tc := range cases {
		path := filepath.Join(temp, tc.name)
		if !tc.remove && tc.file != "" {
			path = filepath.Join(path, tc.file)
		}
		_, err := os.Lstat(path)
		if tc.remove && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("stale empty fallback %q survived: %v", tc.name, err)
		}
		if !tc.remove && err != nil {
			t.Errorf("expected %q to remain: %v", path, err)
		}
	}
}
