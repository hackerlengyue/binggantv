package epg

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"kankan/internal/model"
)

func TestRound10ExtensionlessXMLTVFallbackWhenDIYPQueryReturns400(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 30, 0, 0, time.UTC)
	xmltv := `<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="cctv1"><display-name>CCTV-1</display-name></channel>
  <programme start="20261127120000 +0000" stop="20261127130000 +0000" channel="cctv1">
    <title>午间新闻</title>
  </programme>
</tv>`

	var diypHits, bareHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			diypHits++
			http.Error(w, "unsupported query", http.StatusBadRequest)
			return
		}
		bareHits++
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, xmltv)
	}))
	defer srv.Close()

	mgr := NewManager("", 0)
	ch := model.Channel{
		model.KeyName:    "CCTV-1",
		model.KeyTvgID:   "cctv1",
		model.KeyTvgName: "CCTV-1",
	}
	res := mgr.Lookup(context.Background(), srv.Client(), ch, []SourceSpec{{
		URL: srv.URL + "/guide",
	}}, now)

	if res.Current == nil || res.Current.Title != "午间新闻" {
		t.Fatalf("expected fallback XMLTV programme '午间新闻', got current=%+v attempts=%+v", res.Current, res.Attempts)
	}
	if diypHits == 0 || bareHits == 0 {
		t.Fatalf("expected DIYP probe then bare XMLTV fallback, got diypHits=%d bareHits=%d", diypHits, bareHits)
	}
}
