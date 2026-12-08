package source

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"binggantv/internal/model"
)

// TestStalkerSessionMetaExposesRehandshakedSession pins the accessor callers can
// use to persist a renegotiated seeded session.
func TestStalkerSessionMetaExposesRehandshakedSession(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch q.Get("action") {
		case "handshake":
			_, _ = w.Write([]byte(`{"js":{"token":"` + rehandshakedToken + `"}}`))
		case "get_profile":
			_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
		case "get_categories":
			if q.Get("token") == seededStaleToken {
				_, _ = w.Write([]byte(`{"js":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"Movies"}]}`))
		case "get_ordered_list":
			if q.Get("token") == seededStaleToken {
				_, _ = w.Write([]byte(`{"js":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"js":{"total_items":1,"max_page_items":1,"data":[
				{"id":"10","name":"Interstellar","cmd":"/media/file_10.mpg","category_id":"1"}
			]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sc := &StalkerClient{PortalURL: srv.URL, MAC: seededTestMAC, Client: srv.Client()}
	sc.SeedSession(srv.URL+"/server/load.php", seededStaleToken)
	if _, err := sc.FetchVOD(context.Background()); err != nil {
		t.Fatalf("FetchVOD error: %v", err)
	}
	endpoint, token := sc.SessionMeta()
	if endpoint != srv.URL+"/server/load.php" || token != rehandshakedToken {
		t.Fatalf("SessionMeta() = (%q, %q), want refreshed endpoint/token", endpoint, token)
	}

	cfg := &model.Config{ID: "sync-meta", Type: model.ConfigTypeStalker}
	if !sc.SyncConfigMeta(cfg) {
		t.Fatal("SyncConfigMeta reported no session")
	}
	if cfg.MetaData["endpoint"] != endpoint || cfg.MetaData["token"] != token {
		t.Fatalf("SyncConfigMeta wrote %v, want endpoint=%q token=%q", cfg.MetaData, endpoint, token)
	}
	if sc.SyncConfigMeta(nil) {
		t.Fatal("SyncConfigMeta(nil) = true, want false")
	}
}
