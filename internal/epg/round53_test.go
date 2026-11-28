package epg

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/model"
	"kankan/internal/source"
)

func TestRound53RelativeURLTvgRemoteSubscriptionAndSavedConfig(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	writeGuide := func(w http.ResponseWriter, channelID, title string) {
		fmt.Fprintf(w,
			`<tv><channel id="%s"><display-name>%s</display-name></channel>`+
				`<programme start="20260101110000 +0000" stop="20260101130000 +0000" channel="%s"><title>%s</title></programme></tv>`,
			channelID, channelID, channelID, title,
		)
	}

	var demoAGuideHits, demoBGuideHits atomic.Int32
	var seenAuth atomic.Value
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/demo-a/list.m3u":
			fmt.Fprint(w, "#EXTM3U url-tvg=\"guide.xml, , ://bad, http://, https://demo-b.invalid/abs.xml, ./guide.xml\"\n"+
				"#EXTINF:-1 tvg-id=\"demo-a\",demo-a\n"+
				"http://127.0.0.1/demo-a.m3u8\n")
		case "/demo-a/redirect.m3u":
			http.Redirect(w, r, "/demo-b/sub/list.m3u", http.StatusFound)
		case "/demo-b/sub/list.m3u":
			fmt.Fprint(w, "#EXTM3U url-tvg=\"guide.xml\"\n"+
				"#EXTINF:-1 tvg-id=\"demo-b\",demo-b\n"+
				"http://127.0.0.1/demo-b.m3u8\n")
		case "/demo-a/guide.xml":
			demoAGuideHits.Add(1)
			seenAuth.Store(r.Header.Get("Authorization"))
			writeGuide(w, "demo-a", "demo-a-live")
		case "/demo-b/sub/guide.xml":
			demoBGuideHits.Add(1)
			writeGuide(w, "demo-b", "demo-b-live")
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()

	// 1. Fresh remote subscription resolves relative url-tvg against the response URL,
	// preserves already-absolute entries, deduplicates, and skips blank/invalid entries.
	res, err := source.FetchRemote(t.Context(), origin.Client(), origin.URL+"/demo-a/list.m3u", nil)
	if err != nil {
		t.Fatalf("FetchRemote(/demo-a/list.m3u): %v", err)
	}
	wantTvgs := []string{origin.URL + "/demo-a/guide.xml", "https://demo-b.invalid/abs.xml"}
	if !slices.Equal(res.URLTvgs, wantTvgs) {
		t.Fatalf("FetchRemote URLTvgs = %q, want %q", res.URLTvgs, wantTvgs)
	}
	freshCfg := &model.Config{
		ID:        "demo-a-fresh",
		Type:      model.ConfigTypeRemote,
		RemoteURL: origin.URL + "/demo-a/list.m3u",
		URLTvgs:   res.URLTvgs,
	}
	specs := BuildSourcePriority(freshCfg, "")
	if len(specs) != 2 || specs[0].URL != origin.URL+"/demo-a/guide.xml" || specs[1].URL != "https://demo-b.invalid/abs.xml" {
		t.Fatalf("BuildSourcePriority(fresh) = %+v", specs)
	}
	lookup := NewManager("", time.Hour).Lookup(t.Context(), origin.Client(), res.Channels[0], specs, now)
	if lookup.Current == nil || lookup.Current.Title != "demo-a-live" || demoAGuideHits.Load() != 1 || lookup.Attempts[1].Attempted {
		t.Fatalf("fresh lookup = %+v, hits=%d", lookup, demoAGuideHits.Load())
	}

	// 2. Redirected remote subscription resolves relative url-tvg against the final resp.Request.URL.
	redirRes, err := source.FetchRemote(t.Context(), origin.Client(), origin.URL+"/demo-a/redirect.m3u", nil)
	if err != nil {
		t.Fatalf("FetchRemote(/demo-a/redirect.m3u): %v", err)
	}
	if !slices.Equal(redirRes.URLTvgs, []string{origin.URL + "/demo-b/sub/guide.xml"}) {
		t.Fatalf("redirected URLTvgs = %q, want %q", redirRes.URLTvgs, []string{origin.URL + "/demo-b/sub/guide.xml"})
	}
	redirCfg := &model.Config{
		ID:        "demo-b-redir",
		Type:      model.ConfigTypeRemote,
		RemoteURL: origin.URL + "/demo-a/redirect.m3u",
		URLTvgs:   redirRes.URLTvgs,
	}
	redirSpecs := BuildSourcePriority(redirCfg, "")
	redirLookup := NewManager("", time.Hour).Lookup(t.Context(), origin.Client(), redirRes.Channels[0], redirSpecs, now)
	if redirLookup.Current == nil || redirLookup.Current.Title != "demo-b-live" || demoBGuideHits.Load() != 1 {
		t.Fatalf("redirect lookup = %+v, hits=%d", redirLookup, demoBGuideHits.Load())
	}

	// 3. Previously-saved config in SQLite carrying raw relative URLTvgs resolves against RemoteURL,
	// keeps same-origin credentials, and strips credentials on protocol-relative cross-origin URLs.
	savedCfg := &model.Config{
		ID:        "demo-a-saved",
		Type:      model.ConfigTypeRemote,
		RemoteURL: origin.URL + "/demo-a/list.m3u",
		URLTvgs:   []string{"guide.xml", "//demo-b.invalid/guide.xml"},
		Headers:   map[string]string{"Authorization": "Bearer demo-a"},
	}
	savedSpecs := BuildSourcePriority(savedCfg, "")
	if len(savedSpecs) != 2 ||
		savedSpecs[0].URL != origin.URL+"/demo-a/guide.xml" || savedSpecs[0].Headers["Authorization"] != "Bearer demo-a" ||
		savedSpecs[1].URL != "http://demo-b.invalid/guide.xml" || savedSpecs[1].Headers["Authorization"] != "" {
		t.Fatalf("BuildSourcePriority(saved) = %+v", savedSpecs)
	}
	savedLookup := NewManager("", time.Hour).Lookup(t.Context(), origin.Client(), model.Channel{model.KeyTvgID: "demo-a"}, savedSpecs, now)
	if savedLookup.Current == nil || savedLookup.Current.Title != "demo-a-live" || demoAGuideHits.Load() != 2 {
		t.Fatalf("saved lookup = %+v, hits=%d", savedLookup, demoAGuideHits.Load())
	}
	if auth, _ := seenAuth.Load().(string); auth != "Bearer demo-a" {
		t.Fatalf("same-origin relative url-tvg Authorization = %q, want Bearer demo-a", auth)
	}

	// 4. Merge config with a member carrying saved relative URLTvgs resolves against the member's
	// RemoteURL and does not leak an unresolved duplicate from the flattened merge snapshot.
	member := &model.Config{
		ID:        "demo-a-member",
		Type:      model.ConfigTypeRemote,
		RemoteURL: origin.URL + "/demo-a/list.m3u",
		URLTvgs:   []string{"guide.xml"},
		Headers:   map[string]string{"Authorization": "Bearer demo-b"},
	}
	merged := &model.Config{
		ID:      "demo-a-merge",
		Type:    model.ConfigTypeMerge,
		URLTvgs: []string{"guide.xml"},
	}
	ch := model.Channel{model.KeyTvgID: "demo-a", model.KeyMergeSourceID: member.ID}
	mergeSpecs := BuildSourcePriorityWithMergeMembers(merged, ch, []*model.Config{member}, "")
	if len(mergeSpecs) != 1 || mergeSpecs[0].URL != origin.URL+"/demo-a/guide.xml" ||
		mergeSpecs[0].MergeMemberID != member.ID || mergeSpecs[0].Headers["Authorization"] != "Bearer demo-b" {
		t.Fatalf("BuildSourcePriorityWithMergeMembers = %+v", mergeSpecs)
	}
	mergeLookup := NewManager("", time.Hour).Lookup(t.Context(), origin.Client(), ch, mergeSpecs, now)
	if mergeLookup.Current == nil || mergeLookup.Current.Title != "demo-a-live" || demoAGuideHits.Load() != 3 {
		t.Fatalf("merge lookup = %+v, hits=%d", mergeLookup, demoAGuideHits.Load())
	}
	if auth, _ := seenAuth.Load().(string); auth != "Bearer demo-b" {
		t.Fatalf("merge member relative url-tvg Authorization = %q, want Bearer demo-b", auth)
	}
}
