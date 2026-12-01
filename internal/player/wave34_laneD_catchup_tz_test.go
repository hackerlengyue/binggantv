package player

import (
	"net/url"
	"testing"
	"time"

	"binggantv/internal/epg"
	"binggantv/internal/model"
)

func TestWave34XtreamArchiveClock(t *testing.T) {
	ch := model.Channel{
		model.KeyURL: "https://tv.example/live/user/pass/7.ts", model.KeyCatchup: "xtream", model.KeyStreamID: "7",
		model.KeyCatchupSource: "https://tv.example/streaming/timeshift.php?stream=7&start=${(b)yyyy-MM-dd:HH-mm|+08:00}&duration=${duration_min}",
	}
	start := time.Date(2026, 1, 2, 12, 0, 0, 0, time.FixedZone("", 0))
	t.Run("independent XMLTV in UTC", func(t *testing.T) {
		got, ok := BuildCatchupURL(ch, "", "", start, start.Add(time.Hour), false)
		wave34CheckArchiveStart(t, got, ok, "2026-01-02:20-00")
	})
	tests := []struct{ name, listing, want string }{
		{"panel wall time plus epoch", `{"start":"2026-01-02 14:00:00","start_timestamp":1767355200,"stop_timestamp":1767358800}`, "2026-01-02:14-00"},
		{"explicit UTC panel wall time", `{"start":"2026-01-02T12:00:00Z","end":"2026-01-02T13:00:00Z"}`, "2026-01-02:12-00"},
		{"panel epoch only", `{"start_timestamp":1767355200,"stop_timestamp":1767358800}`, "2026-01-02:20-00"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows, err := epg.ParseXtreamEPG([]byte(`{"epg_listings":[` + tt.listing + `]}`))
			if err != nil || len(rows) != 1 {
				t.Fatalf("panel schedule = %v, %v", rows, err)
			}
			row := rows[0]
			programme := LookBackProgram{Start: row.Start, End: row.Stop, HasXtreamClock: row.HasXtreamClock}
			got, ok := programme.CatchupURL(ch, "", "", false)
			wave34CheckArchiveStart(t, got, ok, tt.want)
		})
	}
}

func wave34CheckArchiveStart(t *testing.T, raw string, ok bool, want string) {
	t.Helper()
	u, err := url.Parse(raw)
	if !ok || err != nil || u.Query().Get("start") != want {
		t.Fatalf("archive URL = %q, want start %q", raw, want)
	}
}
