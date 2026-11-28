package epg

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"kankan/internal/model"
)

func TestRound11EPGDoesNotLeakSubscriptionCredentialsToThirdPartyOrRedirect(t *testing.T) {
	var mu sync.Mutex
	var thirdPartyAuth, thirdPartyCookie, thirdPartyUA string
	thirdParty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		thirdPartyAuth = r.Header.Get("Authorization")
		thirdPartyCookie = r.Header.Get("Cookie")
		thirdPartyUA = r.Header.Get("User-Agent")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<tv><channel id="c1"><display-name>C1</display-name></channel><programme start="20261127120000 +0000" stop="20261127130000 +0000" channel="c1"><title>Show</title></programme></tv>`)
	}))
	defer thirdParty.Close()

	var subAuth string
	subSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		subAuth = r.Header.Get("Authorization")
		mu.Unlock()
		http.Redirect(w, r, thirdParty.URL+"/guide.xml", http.StatusFound)
	}))
	defer subSrv.Close()

	cfg := &model.Config{
		Type:      model.ConfigTypeRemote,
		RemoteURL: subSrv.URL + "/playlist.m3u",
		URLTvgs:   []string{thirdParty.URL + "/guide.xml"},
		Headers: map[string]string{
			"Authorization": "Bearer sub-secret",
			"Cookie":        "sub=1",
			"User-Agent":    "CustomEPG/1.0",
		},
	}

	sources := BuildSourcePriority(cfg, "")
	if len(sources) != 1 {
		t.Fatalf("expected 1 EPG source, got %d", len(sources))
	}
	if sources[0].Headers["Authorization"] != "" || sources[0].Headers["Cookie"] != "" {
		t.Fatalf("third-party url-tvg inherited subscription credentials: %+v", sources[0].Headers)
	}
	if sources[0].Headers["User-Agent"] != "CustomEPG/1.0" {
		t.Fatalf("non-credential User-Agent was dropped: %+v", sources[0].Headers)
	}

	// Same-origin EPG endpoint redirecting to thirdParty must ALSO strip credentials on redirect.
	cfgSame := &model.Config{
		Type:      model.ConfigTypeRemote,
		RemoteURL: subSrv.URL + "/playlist.m3u",
		EPGURL:    subSrv.URL + "/epg.xml",
		Headers: map[string]string{
			"Authorization": "Bearer sub-secret",
			"Cookie":        "sub=1",
			"User-Agent":    "CustomEPG/1.0",
		},
	}
	sameSources := BuildSourcePriority(cfgSame, "")
	mgr := NewManager("", 0)
	now := time.Date(2026, 11, 27, 12, 30, 0, 0, time.UTC)
	res := mgr.Lookup(context.Background(), subSrv.Client(), model.Channel{model.KeyName: "C1", model.KeyTvgID: "c1"}, sameSources, now)
	if res.Current == nil || res.Current.Title != "Show" {
		t.Fatalf("expected Show from redirected EPG, got %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if subAuth != "Bearer sub-secret" {
		t.Fatalf("same-origin EPG did not receive subscription auth: %q", subAuth)
	}
	if thirdPartyAuth != "" || thirdPartyCookie != "" {
		t.Fatalf("cross-origin EPG redirect leaked credentials: auth=%q cookie=%q", thirdPartyAuth, thirdPartyCookie)
	}
	if thirdPartyUA != "CustomEPG/1.0" {
		t.Fatalf("unexpected third-party UA: %q", thirdPartyUA)
	}
}

func TestRound11FindNowNextDoesNotDuplicateAtExactStart(t *testing.T) {
	t0 := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	progs := []Programme{
		{Start: t0, Stop: t0.Add(time.Hour), Title: "Now"},
		{Start: t0.Add(time.Hour), Stop: t0.Add(2 * time.Hour), Title: "Next"},
	}
	cur, next := FindNowNext(progs, t0)
	if cur == nil || cur.Title != "Now" {
		t.Fatalf("current = %+v, want Now", cur)
	}
	if next == nil || next.Title != "Next" {
		t.Fatalf("next = %+v, want Next (must not duplicate Now)", next)
	}
}
