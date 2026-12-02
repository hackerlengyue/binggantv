package source

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// AGY Wave-4 Lane O2C: a Connection header can nominate User-Agent as
// hop-by-hop for the preview hop. Clearing SameOriginProxyOptions.UserAgent is
// not enough — ApplyHeaders substitutes DefaultUserAgent, and net/http writes
// Go-http-client/1.1 when the field is absent. SuppressUserAgent must keep the
// origin from receiving any User-Agent at all, on the initial request and on
// every redirect hop.

func wave4LaneO2CStartProxy(t *testing.T, rawURL string, opts SameOriginProxyOptions) string {
	t.Helper()
	opts.DisableSystemProxy = true
	local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), rawURL, opts)
	if err != nil {
		t.Fatalf("start same-origin proxy: %v", err)
	}
	t.Cleanup(stop)
	return local
}

func wave4LaneO2CFetch(t *testing.T, local string) {
	t.Helper()
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(local)
	if err != nil {
		t.Fatalf("fetch proxy: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

func TestWave4LaneO2CSuppressUserAgentSendsNone(t *testing.T) {
	seen := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case seen <- r.Header.Clone():
		default:
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	local := wave4LaneO2CStartProxy(t, srv.URL+"/live.ts", SameOriginProxyOptions{
		UserAgent:         "ConfiguredUA/1.0",
		SuppressUserAgent: true,
		Headers:           map[string]string{"User-Agent": "HeaderUA/1.0", "X-Keep": "kept"},
	})
	wave4LaneO2CFetch(t, local)

	headers := <-seen
	if values, hasUA := headers["User-Agent"]; hasUA {
		t.Fatalf("upstream received User-Agent %q, want none (configured, default, and Go-http-client/1.1 are all suppressed)", values)
	}
	if got := headers.Get("X-Keep"); got != "kept" {
		t.Fatalf("upstream X-Keep = %q, want \"kept\"", got)
	}
}

func TestWave4LaneO2CSuppressUserAgentSurvivesRedirect(t *testing.T) {
	hops := make(chan http.Header, 2)
	mux := http.NewServeMux()
	mux.HandleFunc("/live.ts", func(w http.ResponseWriter, r *http.Request) {
		select {
		case hops <- r.Header.Clone():
		default:
		}
		http.Redirect(w, r, "/final.ts", http.StatusFound)
	})
	mux.HandleFunc("/final.ts", func(w http.ResponseWriter, r *http.Request) {
		select {
		case hops <- r.Header.Clone():
		default:
		}
		_, _ = io.WriteString(w, "ok")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	local := wave4LaneO2CStartProxy(t, srv.URL+"/live.ts", SameOriginProxyOptions{SuppressUserAgent: true})
	wave4LaneO2CFetch(t, local)

	for hop := 1; hop <= 2; hop++ {
		select {
		case headers := <-hops:
			if values, hasUA := headers["User-Agent"]; hasUA {
				t.Fatalf("hop %d received User-Agent %q, want none", hop, values)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("hop %d never reached the upstream origin", hop)
		}
	}
}

func TestWave4LaneO2CUserAgentStillSentWithoutSuppression(t *testing.T) {
	seen := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case seen <- r.Header.Clone():
		default:
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	local := wave4LaneO2CStartProxy(t, srv.URL+"/live.ts", SameOriginProxyOptions{UserAgent: "ConfiguredUA/1.0"})
	wave4LaneO2CFetch(t, local)

	if got := (<-seen).Get("User-Agent"); got != "ConfiguredUA/1.0" {
		t.Fatalf("upstream User-Agent = %q, want the configured agent", got)
	}
}

func TestWave4LaneO2CSuppressedUserAgentSkipsValidation(t *testing.T) {
	// The value is never sent, so it cannot inject a field and must not block
	// the proxy from starting.
	opts := SameOriginProxyOptions{UserAgent: "Bad\r\nInjected: 1", SuppressUserAgent: true}
	if err := opts.ValidateHeaders(); err != nil {
		t.Fatalf("suppressed User-Agent failed validation: %v", err)
	}
}

// AGY Wave-4 Lane O2C (Referer): a Connection header can nominate Referer as
// hop-by-hop. Clearing SameOriginProxyOptions.Referer is not enough: net/http
// synthesizes a Referer from the previous hop's URL on a same-origin redirect
// after the initial headers were copied, so SuppressReferer must delete every
// spelling again in the redirect hook.

func TestWave4LaneO2CSuppressRefererSendsNone(t *testing.T) {
	seen := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case seen <- r.Header.Clone():
		default:
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	local := wave4LaneO2CStartProxy(t, srv.URL+"/live.ts", SameOriginProxyOptions{
		Referer:         "https://ref.example/",
		SuppressReferer: true,
		Headers: map[string]string{
			"Referer": "https://header.example/",
			"referer": "https://lower.example/",
			"X-Keep":  "kept",
		},
	})
	wave4LaneO2CFetch(t, local)

	headers := <-seen
	if values, hasReferer := headers["Referer"]; hasReferer {
		t.Fatalf("upstream received Referer %q, want none (the dedicated field and every header-map spelling are suppressed)", values)
	}
	if got := headers.Get("X-Keep"); got != "kept" {
		t.Fatalf("upstream X-Keep = %q, want \"kept\"", got)
	}
}

func TestWave4LaneO2CSuppressRefererSurvivesSameOriginRedirect(t *testing.T) {
	type hopHeaders struct {
		name    string
		headers http.Header
	}
	hops := make(chan hopHeaders, 2)
	mux := http.NewServeMux()
	mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
		hops <- hopHeaders{name: "initial hop", headers: r.Header.Clone()}
		http.Redirect(w, r, "/next?token=secret", http.StatusFound)
	})
	mux.HandleFunc("/next", func(w http.ResponseWriter, r *http.Request) {
		hops <- hopHeaders{name: "redirect hop", headers: r.Header.Clone()}
		_, _ = io.WriteString(w, "ok")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	local := wave4LaneO2CStartProxy(t, srv.URL+"/start?token=secret", SameOriginProxyOptions{
		Referer:         "https://ref.example/",
		SuppressReferer: true,
	})
	wave4LaneO2CFetch(t, local)

	for hop := 1; hop <= 2; hop++ {
		select {
		case seen := <-hops:
			if values, hasReferer := seen.headers["Referer"]; hasReferer {
				t.Fatalf("%s received Referer %q; net/http must not synthesize one on a suppressed hop", seen.name, values)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("hop %d never reached the upstream origin", hop)
		}
	}
}

func TestWave4LaneO2CRefererStillSentWithoutSuppression(t *testing.T) {
	type hopHeaders struct {
		name    string
		headers http.Header
	}
	hops := make(chan hopHeaders, 2)
	mux := http.NewServeMux()
	mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
		hops <- hopHeaders{name: "initial hop", headers: r.Header.Clone()}
		http.Redirect(w, r, "/next", http.StatusFound)
	})
	mux.HandleFunc("/next", func(w http.ResponseWriter, r *http.Request) {
		hops <- hopHeaders{name: "redirect hop", headers: r.Header.Clone()}
		_, _ = io.WriteString(w, "ok")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	local := wave4LaneO2CStartProxy(t, srv.URL+"/start", SameOriginProxyOptions{Referer: "https://ref.example/"})
	wave4LaneO2CFetch(t, local)

	for hop := 1; hop <= 2; hop++ {
		select {
		case seen := <-hops:
			if got := seen.headers.Get("Referer"); got != "https://ref.example/" {
				t.Fatalf("%s Referer = %q, want the configured value", seen.name, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("hop %d never reached the upstream origin", hop)
		}
	}
}
