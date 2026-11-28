package scan

import (
	"errors"
	"io"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/source"
)

// r55scanTransport routes every probe through a function instead of the network.
type r55scanTransport func(*http.Request) (*http.Response, error)

func (f r55scanTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// r55scanMedia answers with a playlist the scanner recognizes as media.
func r55scanMedia(req *http.Request) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"audio/x-scpls"}},
		Body:       io.NopCloser(strings.NewReader("#EXTM3U\n#EXTINF:-1,One\nhttp://a.test/1.ts\n")),
		Request:    req,
	}
}

func r55scanURLs(t *testing.T, template string, limit int) []string {
	t.Helper()
	candidates, err := ExpandTemplate(template, limit)
	if err != nil {
		t.Fatalf("ExpandTemplate(%q) = %v", template, err)
	}
	urls := make([]string, len(candidates))
	for i, candidate := range candidates {
		urls[i] = candidate.URL
	}
	return urls
}

func TestRound55ScanTemplateBoundaries(t *testing.T) {
	tests := []struct{ template, want string }{
		{"(000-1)", "000 001"},
		{"(01-3)", "01 02 03"},
		{"(0099-0101)", "0099 0100 0101"},
		{"(00fe-0100)", "00fe 00ff 0100"},
		{"(00a-F)", "00a 00b 00c 00d 00e 00f"},
		{"(A-f)", "A B C D E F"},
		{"s(0-1)/(0-1)/(0-1)/e", "s0/0/0/e s0/0/1/e s0/1/0/e s0/1/1/e s1/0/0/e s1/0/1/e s1/1/0/e s1/1/1/e"},
		{"[fe80::1%25en0]:8080/ch(001-002).ts", "[fe80::1%25en0]:8080/ch001.ts [fe80::1%25en0]:8080/ch002.ts"},
	}
	for _, tt := range tests {
		if got := strings.Join(r55scanURLs(t, tt.template, 100), " "); got != tt.want {
			t.Errorf("ExpandTemplate(%q) = %q, want %q", tt.template, got, tt.want)
		}
	}

	// The limit is inclusive: exactly limit candidates expand.
	if urls := r55scanURLs(t, "http://a.test/(0-1999)", 2000); len(urls) != 2000 || urls[0] != "http://a.test/0" || urls[1999] != "http://a.test/1999" {
		t.Fatalf("limit-sized range = %d candidates (%s … %s), want 2000 from 0 to 1999", len(urls), urls[0], urls[len(urls)-1])
	}
	if len(r55scanURLs(t, "http://a.test/(0-99)(0-19)", 2000)) != 2000 {
		t.Fatal("limit-sized product range did not expand to 2000 candidates")
	}

	// One candidate more is refused up front, however the count is exceeded.
	var expansionErr *ExpansionError
	over := []struct {
		template string
		limit    int
	}{
		{"http://a.test/(0-2000)", 2000},
		{"http://a.test/(0-99)(0-20)", 2000},
		{"http://a.test/(0-92233720368547758079)", 2000},
		{"http://a.test/" + strings.Repeat("(0-9)", 5), 100},
	}
	for _, tt := range over {
		if candidates, err := ExpandTemplate(tt.template, tt.limit); !errors.As(err, &expansionErr) || expansionErr.Kind != ExpansionTooManyCandidates {
			t.Errorf("ExpandTemplate(%q, %d) = %d candidates, %v; want tooManyCandidates", tt.template, tt.limit, len(candidates), err)
		} else if expansionErr.Limit != tt.limit {
			t.Errorf("ExpandTemplate(%q, %d) reported limit %d", tt.template, tt.limit, expansionErr.Limit)
		}
	}
}

func TestRound55ScanRunRejectsBadTemplatesBeforeProbing(t *testing.T) {
	var probes atomic.Int32
	tests := []struct {
		name   string
		edit   func(*Config)
		wantEr string
	}{
		{"zero candidate limit", func(c *Config) { c.MaxCandidates = 0 }, "must be positive"},
		{"negative candidate limit", func(c *Config) { c.MaxCandidates = -5 }, "must be positive"},
		{"candidate limit reached", func(c *Config) { c.MaxCandidates = 1 }, "exceeds the limit of 1 candidates"},
		{"missing range", func(c *Config) { c.Template = "http://a.test/1" }, "must contain a range"},
		{"empty range", func(c *Config) { c.Template = "http://a.test/()" }, "malformed scan range"},
		{"descending range", func(c *Config) { c.Template = "http://a.test/(2-1)" }, "descending scan range"},
		{"unterminated IPv6 literal", func(c *Config) { c.Template = "http://[fe80::1:8080/(1-2)" }, "scan candidate 1"},
		{"relative template", func(c *Config) { c.Template = "a.test/(1-2)" }, "invalid scan URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := scanConfig("http://a.test/(1-2)")
			cfg.Client = &http.Client{Transport: r55scanTransport(func(r *http.Request) (*http.Response, error) {
				probes.Add(1)
				return r55scanMedia(r), nil
			})}
			tt.edit(&cfg)
			results, phase, err := Run(t.Context(), cfg, func(Progress) { t.Error("progress emitted for an invalid template") })
			if err == nil || !strings.Contains(err.Error(), tt.wantEr) || phase != PhaseIdle || len(results) != 0 {
				t.Fatalf("Run = %v, %v, %v; want PhaseIdle with an error containing %q", results, phase, err, tt.wantEr)
			}
		})
	}
	if probes.Load() != 0 {
		t.Fatalf("%d probes ran for invalid templates", probes.Load())
	}
}

func TestRound55ScanRunKeepsIPv6HostAndRequestHeaders(t *testing.T) {
	headers := map[string]string{
		"Accept":     "application/vnd.apple.mpegurl",
		"Host":       "origin.test",
		"Referer":    "http://ref.test/",
		"User-Agent": "HeaderAgent/9",
		"X-Token":    "scan-token",
	}
	before := maps.Clone(headers)
	type probe struct {
		host   string
		header http.Header
	}
	var (
		mu   sync.Mutex
		seen = map[string]probe{}
	)
	cfg := scanConfig("http://[fe80::1%25en0]:8080/ch(000-002).ts")
	cfg.UserAgent = "ConfigAgent/2"
	cfg.Headers = headers
	cfg.Client = &http.Client{Transport: r55scanTransport(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		seen[r.URL.String()] = probe{r.Host, r.Header.Clone()}
		mu.Unlock()
		return r55scanMedia(r), nil
	})}
	results, phase, err := Run(t.Context(), cfg, nil)
	if err != nil || phase != PhaseCompleted || len(results) != 3 {
		t.Fatalf("Run = %v, %v, %v", results, phase, err)
	}
	want := []string{"http://[fe80::1%25en0]:8080/ch000.ts", "http://[fe80::1%25en0]:8080/ch001.ts", "http://[fe80::1%25en0]:8080/ch002.ts"}
	for i, res := range results {
		if !res.Reachable || res.Candidate.Index != i || res.Candidate.URL != want[i] || res.UserAgent != "HeaderAgent/9" {
			t.Errorf("result %d = %+v, want a reachable %s carrying the header User-Agent", i, res, want[i])
			continue
		}
		mu.Lock()
		got := seen[want[i]]
		mu.Unlock()
		if got.host != "origin.test" || got.header.Get("User-Agent") != "HeaderAgent/9" || got.header.Get("Referer") != "http://ref.test/" ||
			got.header.Get("Accept") != "application/vnd.apple.mpegurl" || got.header.Get("X-Token") != "scan-token" ||
			got.header.Get("Range") != "bytes=0-65535" {
			t.Errorf("probe %d reached the transport as host %q with headers %v", i, got.host, got.header)
		}
	}
	if !reflect.DeepEqual(headers, before) {
		t.Errorf("Run modified the caller's headers: %v", headers)
	}

	// With no User-Agent configured anywhere, the probe sends the application default.
	var sent string
	cfg = scanConfig("http://a.test/(1-1)")
	cfg.Client = &http.Client{Transport: r55scanTransport(func(r *http.Request) (*http.Response, error) {
		sent = r.Header.Get("User-Agent")
		return r55scanMedia(r), nil
	})}
	results, _, err = Run(t.Context(), cfg, nil)
	if err != nil || len(results) != 1 || !results[0].Reachable || sent != source.DefaultUserAgent() || results[0].UserAgent != "" {
		t.Errorf("probe without a configured User-Agent sent %q and reported %+v, %v", sent, results, err)
	}
}

func TestRound55ScanRunReportsProgressSeriallyAndOnlyWhileRunning(t *testing.T) {
	var active, returned atomic.Bool
	var events atomic.Int32
	var final Progress
	cfg := scanConfig("http://a.test/(0-39)")
	cfg.Concurrency = 8
	cfg.Client = &http.Client{Transport: r55scanTransport(func(r *http.Request) (*http.Response, error) {
		time.Sleep(time.Millisecond)
		return r55scanMedia(r), nil
	})}
	results, phase, err := Run(t.Context(), cfg, func(p Progress) {
		if returned.Load() {
			t.Error("progress reported after Run returned")
		}
		// Overlapping callbacks would corrupt anything the caller derives from them.
		if active.Swap(true) {
			t.Error("progress callbacks overlapped")
		}
		time.Sleep(200 * time.Microsecond)
		active.Store(false)
		events.Add(1)
		final = p
	})
	returned.Store(true)
	if err != nil || phase != PhaseCompleted || len(results) != 40 {
		t.Fatalf("Run = %d results, %v, %v", len(results), phase, err)
	}
	if events.Load() != 42 || final != (Progress{Phase: PhaseCompleted, Total: 40, Completed: 40, Found: 40}) {
		t.Errorf("got %d progress events ending in %+v, want 42 ending in a single completed snapshot", events.Load(), final)
	}
}

func TestRound56ScanNilContextGuarded(t *testing.T) {
	cfg := scanConfig("http://a.test/(1-1)")
	cfg.Client = &http.Client{Transport: r55scanTransport(func(r *http.Request) (*http.Response, error) {
		return r55scanMedia(r), nil
	})}
	results, phase, err := Run(nil, cfg, nil)
	if err != nil || phase != PhaseCompleted || len(results) != 1 || !results[0].Reachable {
		t.Fatalf("Run(nil) = %+v, %v, %v", results, phase, err)
	}
	if _, err := HTTPProbe(nil, cfg.Client, "http://a.test/1", "", nil); err != nil {
		t.Fatalf("HTTPProbe(nil) = %v", err)
	}
}

// r55scan:end
