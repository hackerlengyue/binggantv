package source

// BUG-163 and BUG-164 regression tests.
//
// BUG-163: a merge of a legacy Stalker config produced a primary channel whose
// key was the pre-materialization, unscoped one (name + stalker-cmd, no portal
// or MAC) while its own alternate routes carried portal/MAC-scoped keys. Key
// lookups (history, favorites, route dedupe) then disagreed with the route that
// was actually played, and two portals serving the same logical channel shared
// one key.
//
// BUG-164: HLSBlockingReloadClient flattened the transport stack to widen
// ResponseHeaderTimeout, which dropped the restricted-dial guard (reopening
// direct connections to private addresses), dropped a custom retry backoff, and
// dropped foreign RoundTripper wrappers.

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"reflect"
	"testing"
	"time"

	"binggantv/internal/model"
)

const wave5MinimumHeaderTimeout = 20 * time.Second

// wave5LegacyStalkerChannel builds the channel shape a pre-fix Stalker refresh
// left in the config: a stalker command, no portal/MAC of its own (the source
// config supplies them), and a channel key already scoped to nothing but the
// name and the command.
func wave5LegacyStalkerChannel(t *testing.T, name, cmd string) model.Channel {
	t.Helper()
	unscoped := model.Channel{
		model.KeyName:        name,
		model.KeyStalkerCmd:  cmd,
		model.KeyChannelKey:  "stale",
		model.KeySubChannels: "",
	}
	delete(unscoped, model.KeyChannelKey)
	staleKey := unscoped.Key()
	if staleKey == "" {
		t.Fatal("test premise: unscoped key is empty")
	}
	return model.Channel{
		model.KeyName:       name,
		model.KeyStalkerCmd: cmd,
		model.KeyChannelKey: staleKey,
	}
}

// wave5StalkerConfig builds a Stalker source whose portal and MAC are the
// config's, not the channel's.
func wave5StalkerConfig(id, portal, mac, name, cmd string, ch model.Channel) *model.Config {
	return &model.Config{
		ID:        id,
		Title:     id,
		Type:      model.ConfigTypeStalker,
		RemoteURL: portal,
		Password:  mac,
		Channels:  []model.Channel{ch},
	}
}

func TestBug163MergeScopesPrimaryKeyToPortalAndMAC(t *testing.T) {
	const (
		name   = "CCTV-1"
		cmd    = "ffrt http://portal-a.example/media/1.mpg"
		portal = "http://portal-a.example:8080/c"
		mac    = "00:1A:79:00:00:01"
	)
	raw := wave5LegacyStalkerChannel(t, name, cmd)
	staleKey := raw[model.KeyChannelKey]
	src := wave5StalkerConfig("stalker-a", portal, mac, name, cmd, raw)

	res, err := BuildMergeResult([]*model.Config{src})
	if err != nil {
		t.Fatalf("BuildMergeResult: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("channels = %d, want 1", len(res.Channels))
	}
	primary := res.Channels[0]

	// The source config's portal and MAC must have been materialized onto the
	// primary, which is what the key is supposed to be scoped to.
	if got := primary[model.KeyStalkerPortal]; got != portal {
		t.Fatalf("primary portal = %q, want %q", got, portal)
	}
	if got := primary[model.KeyStalkerMAC]; got != mac {
		t.Fatalf("primary MAC = %q, want %q", got, mac)
	}

	// SnapshotChannelWithSource is the identity every standalone snapshot
	// (Favorites, Recently Played) recomputes. The merged primary must agree
	// with it, or the same channel keys differently depending on where it is
	// read from.
	snapshotKey := SnapshotChannelWithSource(raw, src)[model.KeyChannelKey]
	if snapshotKey == "" || snapshotKey == staleKey {
		t.Fatalf("test premise: snapshot key %q must be portal/MAC-scoped", snapshotKey)
	}
	if got := primary.Key(); got != snapshotKey {
		t.Fatalf("primary key = %q, want the snapshot key %q", got, snapshotKey)
	}
	if got := primary[model.KeyChannelKey]; got != snapshotKey {
		t.Fatalf("primary stored key = %q, want %q", got, snapshotKey)
	}

	// The stale pre-materialization key must not survive anywhere.
	if primary[model.KeyChannelKey] == staleKey {
		t.Fatalf("primary kept the unscoped key %q", staleKey)
	}
	if primary.RecomputeKey() != snapshotKey {
		t.Fatalf("RecomputeKey disagrees with the snapshot key")
	}
}

func TestBug163NoCrossPortalKeyCollision(t *testing.T) {
	// One logical channel, two portals, same name and same stalker command. The
	// unscoped legacy key is identical for both, so it can only ever identify
	// one of them.
	const (
		name = "CCTV-1"
		cmd  = "ffrt http://portal-a.example/media/1.mpg"
	)
	rawA := wave5LegacyStalkerChannel(t, name, cmd)
	rawB := wave5LegacyStalkerChannel(t, name, cmd)
	if rawA[model.KeyChannelKey] != rawB[model.KeyChannelKey] {
		t.Fatal("test premise: legacy keys should collide before materialization")
	}
	srcA := wave5StalkerConfig("portal-a", "http://portal-a.example:8080/c", "00:1A:79:00:00:01", name, cmd, rawA)
	srcB := wave5StalkerConfig("portal-b", "http://portal-b.example:8080/c", "00:1A:79:00:00:02", name, cmd, rawB)

	res, err := BuildMergeResult([]*model.Config{srcA, srcB})
	if err != nil {
		t.Fatalf("BuildMergeResult: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("channels = %d, want 1 merged entry", len(res.Channels))
	}
	primary := res.Channels[0]
	subs := primary.SubChannels()
	if len(subs) != 1 {
		t.Fatalf("alternate routes = %d, want 1", len(subs))
	}
	route := subs[0]

	wantPrimary := SnapshotChannelWithSource(rawA, srcA).Key()
	wantRoute := SnapshotChannelWithSource(rawB, srcB).Key()
	if wantPrimary == wantRoute {
		t.Fatalf("test premise: both portals key to %q", wantPrimary)
	}
	if got := primary.Key(); got != wantPrimary {
		t.Fatalf("primary key = %q, want %q", got, wantPrimary)
	}
	if got := route.Key(); got != wantRoute {
		t.Fatalf("alternate route key = %q, want %q", got, wantRoute)
	}
	if primary.Key() == route.Key() {
		t.Fatalf("primary and alternate route share key %q across portals", primary.Key())
	}
	for _, ch := range append([]model.Channel{primary}, subs...) {
		if ch.Key() == rawA[model.KeyChannelKey] {
			t.Fatalf("channel %q kept the unscoped legacy key", ch.Name())
		}
	}
}

// wave5CountingRT counts idle-connection teardown so a test can tell which
// transport a guard's closer actually targets.
type wave5CountingRT struct {
	closed int
}

func (rt *wave5CountingRT) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, http.ErrNotSupported
}

func (rt *wave5CountingRT) CloseIdleConnections() { rt.closed++ }

// wave5OpaqueRT exposes its base for inspection but cannot be rebuilt by the
// blocking-reload client.
type wave5OpaqueRT struct {
	base   http.RoundTripper
	called int
}

func (rt *wave5OpaqueRT) RoundTrip(r *http.Request) (*http.Response, error) {
	rt.called++
	return rt.base.RoundTrip(r)
}

func (rt *wave5OpaqueRT) Unwrap() http.RoundTripper { return rt.base }

func wave5ShortTransport(timeout time.Duration) *http.Transport {
	return &http.Transport{ResponseHeaderTimeout: timeout}
}

// wave5GuardOf asserts the widened client still carries a restricted dial guard
// and returns it for inspection.
func wave5GuardOf(t *testing.T, client *http.Client) *restrictedDialTransport {
	t.Helper()
	if !IsRestrictedDialGuarded(client) {
		t.Fatal("IsRestrictedDialGuarded = false, want true: the guard was dropped")
	}
	guard, ok := client.Transport.(*restrictedDialTransport)
	if !ok {
		t.Fatalf("transport = %T, want *restrictedDialTransport", client.Transport)
	}
	return guard
}

func wave5HeaderTimeout(t *testing.T, rt http.RoundTripper) time.Duration {
	t.Helper()
	tr, ok := rt.(*http.Transport)
	if !ok {
		t.Fatalf("transport = %T, want *http.Transport", rt)
	}
	return tr.ResponseHeaderTimeout
}

// TestBug164WidensBothGuardedTransports covers the plain guarded client: both
// connection setups must be widened, not just the one the guard unwraps to.
func TestBug164WidensBothGuardedTransports(t *testing.T) {
	base := WithRestrictedDialGuard(&http.Client{Transport: wave5ShortTransport(5 * time.Second)})
	original := wave5GuardOf(t, base)

	got := HLSBlockingReloadClient(base)
	if got == base {
		t.Fatal("HLSBlockingReloadClient returned the base client unchanged")
	}
	guard := wave5GuardOf(t, got)
	for _, side := range []struct {
		name string
		rt   http.RoundTripper
	}{{"direct", guard.direct}, {"proxied", guard.proxied}} {
		if timeout := wave5HeaderTimeout(t, side.rt); timeout != wave5MinimumHeaderTimeout {
			t.Fatalf("%s ResponseHeaderTimeout = %v, want %v", side.name, timeout, wave5MinimumHeaderTimeout)
		}
	}

	// The caller's transports are shared with every client built for the same
	// proxy policy and must not be mutated by a derived client.
	for _, side := range []struct {
		name string
		rt   http.RoundTripper
	}{{"direct", original.direct}, {"proxied", original.proxied}} {
		if timeout := wave5HeaderTimeout(t, side.rt); timeout != 5*time.Second {
			t.Fatalf("original %s ResponseHeaderTimeout = %v, want 5s untouched", side.name, timeout)
		}
	}
	if guard.direct == original.direct || guard.proxied == original.proxied {
		t.Fatal("guard sides were reused instead of cloned")
	}
	if base.Transport.(*restrictedDialTransport) != original {
		t.Fatal("base client transport was replaced")
	}
}

// TestBug164GuardClosersRetargeted proves the widened guard closes the transports
// it actually holds: the caller's hooks must not fire, and a hook with no
// counterpart to rebuild is carried over rather than dropped.
func TestBug164GuardClosersRetargeted(t *testing.T) {
	for _, tc := range []struct {
		name         string
		surplus      bool
		wantSurplus  bool
		wantOriginal int
	}{
		{name: "exactly direct and proxied", wantOriginal: 0},
		{name: "surplus hook carried over", surplus: true, wantSurplus: true, wantOriginal: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var directCalls, proxiedCalls, surplusCalls int
			closers := []func(){
				func() { directCalls++ },
				func() { proxiedCalls++ },
			}
			if tc.surplus {
				closers = append(closers, func() { surplusCalls++ })
			}
			base := &http.Client{Transport: &restrictedDialTransport{
				direct:  wave5ShortTransport(2 * time.Second),
				proxied: wave5ShortTransport(3 * time.Second),
				closers: closers,
			}}

			got := HLSBlockingReloadClient(base)
			guard := wave5GuardOf(t, got)
			if len(guard.closers) != len(closers) {
				t.Fatalf("closers = %d, want %d preserved", len(guard.closers), len(closers))
			}
			got.CloseIdleConnections()

			if directCalls != tc.wantOriginal || proxiedCalls != tc.wantOriginal {
				t.Fatalf("original transport closures fired (%d direct, %d proxied): a derived client tore down the caller's pool", directCalls, proxiedCalls)
			}
			if tc.wantSurplus && surplusCalls != 1 {
				t.Fatalf("surplus closer fired %d times, want 1", surplusCalls)
			}
			if !tc.wantSurplus && surplusCalls != 0 {
				t.Fatalf("unexpected surplus closer call")
			}
		})
	}
}

func TestBug164GuardKeepsBorrowedPoolOpen(t *testing.T) {
	borrowed := &wave5CountingRT{}
	owned := wave5ShortTransport(time.Second)
	base := &http.Client{Transport: &restrictedDialTransport{
		direct:  owned,
		proxied: borrowed,
		closers: []func(){owned.CloseIdleConnections, borrowed.CloseIdleConnections},
	}}
	got := HLSBlockingReloadClient(base)
	guard := wave5GuardOf(t, got)
	if guard.proxied != borrowed || guard.direct == owned {
		t.Fatal("expected a borrowed proxied side and a widened direct side")
	}
	got.CloseIdleConnections()
	if borrowed.closed != 0 {
		t.Fatalf("borrowed pool closed by derived client %d times", borrowed.closed)
	}
	base.CloseIdleConnections()
	if borrowed.closed != 1 {
		t.Fatalf("borrowed pool closed by its owner %d times, want 1", borrowed.closed)
	}
}

func TestBug164GuardClosesWidenedPool(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	// Exercise the widened connection pool using a public request origin and a
	// local test listener.
	direct := wave5ShortTransport(time.Second)
	direct.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "media.example:80" {
			return nil, fmt.Errorf("unexpected dial: %s", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	base := &http.Client{Transport: &restrictedDialTransport{direct: direct}}
	got := HLSBlockingReloadClient(base)
	t.Cleanup(got.CloseIdleConnections)

	checkReuse := func(want bool) {
		t.Helper()
		var conn httptrace.GotConnInfo
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { conn = info }}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace), http.MethodGet, "http://media.example", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := got.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if conn.Conn == nil || conn.Reused != want {
			t.Fatalf("connection reused = %v, want %v", conn.Reused, want)
		}
	}
	checkReuse(false)
	checkReuse(true)
	got.CloseIdleConnections()
	checkReuse(false)
}

// TestBug164PreservesCustomRetrierHooks covers a retrier outside the guard and a
// retrier on each side inside it: the widening must clone the layer, keep the
// custom backoff and sleep hook, and never replace them with the defaults.
func TestBug164PreservesCustomRetrierHooks(t *testing.T) {
	backoff := []time.Duration{time.Millisecond, 2 * time.Millisecond}
	var slept int
	sleep := func(context.Context, time.Duration) error { slept++; return nil }

	t.Run("retrier wraps the guard", func(t *testing.T) {
		inner := WithRestrictedDialGuard(&http.Client{Transport: wave5ShortTransport(time.Second)})
		base := &http.Client{Transport: &retryingRoundTripper{
			base:    inner.Transport,
			backoff: backoff,
			sleep:   sleep,
		}}
		got := HLSBlockingReloadClient(base)
		retrier, ok := got.Transport.(*retryingRoundTripper)
		if !ok {
			t.Fatalf("transport = %T, want *retryingRoundTripper preserved", got.Transport)
		}
		if !IsRestrictedDialGuarded(got) {
			t.Fatal("guard under the retry layer was dropped")
		}
		if !reflect.DeepEqual(retrier.backoff, backoff) {
			t.Fatalf("backoff = %v, want %v", retrier.backoff, backoff)
		}
		if retrier.sleep == nil {
			t.Fatal("custom sleep hook was dropped")
		}
		_ = retrier.sleep(context.Background(), 0)
		if slept != 1 {
			t.Fatalf("sleep hook calls = %d, want 1", slept)
		}
		guard, ok := retrier.base.(*restrictedDialTransport)
		if !ok {
			t.Fatalf("retrier base = %T, want the guard preserved", retrier.base)
		}
		for _, side := range []http.RoundTripper{guard.direct, guard.proxied} {
			if timeout := wave5HeaderTimeout(t, side); timeout != wave5MinimumHeaderTimeout {
				t.Fatalf("ResponseHeaderTimeout = %v, want %v", timeout, wave5MinimumHeaderTimeout)
			}
		}
		// The caller's retrier and guard are untouched.
		if base.Transport.(*retryingRoundTripper).base != inner.Transport {
			t.Fatal("caller's retrier was mutated")
		}
		if wave5HeaderTimeout(t, inner.Transport.(*restrictedDialTransport).direct) != time.Second {
			t.Fatal("caller's guarded transport was mutated")
		}
	})

	t.Run("retrier on both guard sides", func(t *testing.T) {
		var slept int
		sleep := func(context.Context, time.Duration) error { slept++; return nil }
		newRetrier := func(timeout time.Duration) *retryingRoundTripper {
			return &retryingRoundTripper{base: wave5ShortTransport(timeout), backoff: backoff, sleep: sleep}
		}
		direct := newRetrier(time.Second)
		proxied := newRetrier(2 * time.Second)
		base := &http.Client{Transport: &restrictedDialTransport{
			direct:  direct,
			proxied: proxied,
			closers: []func(){direct.CloseIdleConnections, proxied.CloseIdleConnections},
		}}

		got := HLSBlockingReloadClient(base)
		guard := wave5GuardOf(t, got)
		for _, side := range []struct {
			name string
			rt   http.RoundTripper
		}{{"direct", guard.direct}, {"proxied", guard.proxied}} {
			retrier, ok := side.rt.(*retryingRoundTripper)
			if !ok {
				t.Fatalf("%s = %T, want *retryingRoundTripper preserved", side.name, side.rt)
			}
			if !reflect.DeepEqual(retrier.backoff, backoff) {
				t.Fatalf("%s backoff = %v, want %v", side.name, retrier.backoff, backoff)
			}
			if retrier.sleep == nil {
				t.Fatalf("%s custom sleep hook was dropped", side.name)
			}
			if timeout := wave5HeaderTimeout(t, retrier.base); timeout != wave5MinimumHeaderTimeout {
				t.Fatalf("%s ResponseHeaderTimeout = %v, want %v", side.name, timeout, wave5MinimumHeaderTimeout)
			}
		}
		_ = guard.direct.(*retryingRoundTripper).sleep(context.Background(), 0)
		if slept != 1 {
			t.Fatalf("sleep hook calls = %d, want 1", slept)
		}
		// The caller's sides kept their short timeouts.
		if wave5HeaderTimeout(t, direct.base) != time.Second || wave5HeaderTimeout(t, proxied.base) != 2*time.Second {
			t.Fatal("caller's guarded retriers were mutated")
		}
	})
}

// TestBug164LeavesOpaqueWrappersIntact checks that a foreign wrapper retains
// its place even when Unwrap exposes a transport with a short timeout.
func TestBug164LeavesOpaqueWrappersIntact(t *testing.T) {
	opaque := &wave5OpaqueRT{base: wave5ShortTransport(time.Second)}
	base := &http.Client{Transport: opaque}

	if got := HLSBlockingReloadClient(base); got != base {
		t.Fatalf("HLSBlockingReloadClient returned a rebuilt client for an opaque wrapper %T", got.Transport)
	}
	if base.Transport != http.RoundTripper(opaque) {
		t.Fatal("opaque wrapper was replaced")
	}
	if opaque.base.(*http.Transport).ResponseHeaderTimeout != time.Second {
		t.Fatal("opaque wrapper's inner transport was mutated behind its back")
	}
}

// TestBug164NoWideningNeeded covers the paths that must keep the base client:
// an already wide (or absent) ResponseHeaderTimeout and a wide client timeout.
func TestBug164NoWideningNeeded(t *testing.T) {
	for _, tc := range []struct {
		name      string
		transport *http.Transport
	}{
		{"already at the minimum", wave5ShortTransport(wave5MinimumHeaderTimeout)},
		{"wider than the minimum", wave5ShortTransport(time.Minute)},
		{"no timeout at all", wave5ShortTransport(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := WithRestrictedDialGuard(&http.Client{Transport: tc.transport})
			if got := HLSBlockingReloadClient(base); got != base {
				t.Fatal("HLSBlockingReloadClient rebuilt a client that needed no widening")
			}
			if !IsRestrictedDialGuarded(base) {
				t.Fatal("guard lost on the unchanged path")
			}
		})
	}
}

// TestBug164WidensClientTimeoutOnly proves the whole-request timeout is raised on
// its own when the transport needs no change.
func TestBug164WidensClientTimeoutOnly(t *testing.T) {
	base := WithRestrictedDialGuard(&http.Client{
		Transport: wave5ShortTransport(0),
		Timeout:   5 * time.Second,
	})
	got := HLSBlockingReloadClient(base)
	if got == base {
		t.Fatal("client timeout was not raised")
	}
	if got.Timeout != wave5MinimumHeaderTimeout {
		t.Fatalf("client Timeout = %v, want %v", got.Timeout, wave5MinimumHeaderTimeout)
	}
	if base.Timeout != 5*time.Second {
		t.Fatal("base client timeout was mutated")
	}
	guard := wave5GuardOf(t, got)
	if guard != base.Transport.(*restrictedDialTransport) {
		t.Fatal("transport should be reused when only the client timeout changed")
	}
}

// TestBug164GuardPolicyPreserved proves the widened guard keeps routing through
// the caller's forward-proxy policy instead of resolving proxies itself.
func TestBug164GuardPolicyPreserved(t *testing.T) {
	proxyURL, err := url.Parse("http://forwarder.example:3128")
	if err != nil {
		t.Fatal(err)
	}
	base := &http.Client{Transport: &restrictedDialTransport{
		policy:  func(*http.Request) (*url.URL, error) { return proxyURL, nil },
		direct:  wave5ShortTransport(time.Second),
		proxied: wave5ShortTransport(time.Second),
		closers: []func(){func() {}, func() {}},
	}}
	guard := wave5GuardOf(t, HLSBlockingReloadClient(base))
	if guard.policy == nil {
		t.Fatal("proxy policy was dropped")
	}
	got, err := guard.policy(&http.Request{})
	if err != nil || got != proxyURL {
		t.Fatalf("policy returned %v, %v; want the caller's proxy", got, err)
	}
}
