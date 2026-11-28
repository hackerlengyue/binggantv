package dlna

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound28CastURLPreservesCustomHeaders(t *testing.T) {
	const raw = "http://127.0.0.1/demo-a"
	const lan = "http://127.0.0.1/demo-b.m3u8"
	headers := map[string]string{"X-Sample": "sample-header"}
	for _, tc := range []struct {
		name     string
		enhanced bool
		relay    RelayFunc
	}{
		{name: "direct"},
		{name: "relay unavailable", enhanced: true},
		{name: "relay startup failed", enhanced: true, relay: func(context.Context, string, map[string]string) (string, func(), error) {
			return "", nil, errors.New("demo-a")
		}},
		{name: "relay URL invalid", enhanced: true, relay: func(context.Context, string, map[string]string) (string, func(), error) {
			return "demo-b", nil, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, stop, _, err := ResolveCastURL(t.Context(), raw, headers, tc.enhanced, tc.relay)
			if url != "" || stop != nil || !errors.Is(err, ErrRelayRequired) {
				t.Errorf("cast resolved to %q with error %v", url, err)
			}
		})
	}
	url, stop, warning, err := ResolveCastURL(t.Context(), raw, headers, true, func(_ context.Context, target string, forwarded map[string]string) (string, func(), error) {
		if target != raw || forwarded["X-Sample"] != "sample-header" {
			t.Errorf("relay got %q with headers %v", target, forwarded)
		}
		return lan, nil, nil
	})
	if url != lan || stop == nil || warning != "" || err != nil {
		t.Fatalf("enhanced cast resolved to %q with warning %q and error %v", url, warning, err)
	}
	stop()
	url, _, _, err = ResolveCastURL(t.Context(), raw, nil, true, nil)
	if url != raw || err != nil {
		t.Errorf("headerless fallback: URL=%q, error=%v", url, err)
	}
}

func TestRound28PositionProviderZeroOverridesSOAPSeek(t *testing.T) {
	var position atomic.Int64
	position.Store(-1)
	r := &Receiver{ListenAddr: "127.0.0.1:0", DisableSSDP: true, PositionProvider: func() (time.Duration, time.Duration) {
		return time.Duration(position.Load()), time.Minute
	}}
	addr, err := r.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop() })
	endpoint := "http://" + addr + "/AVTransport/control"
	client := NewClient(nil)
	if err := client.SetAVTransportURI(t.Context(), endpoint, "http://127.0.0.1/demo-a", "demo-a"); err != nil {
		t.Fatal(err)
	}
	if err := client.Play(t.Context(), endpoint); err != nil {
		t.Fatal(err)
	}
	if err := client.Seek(t.Context(), endpoint, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	assertPosition := func(want string) {
		t.Helper()
		info, err := client.call(t.Context(), endpoint, avTransportType, "GetPositionInfo", instanceZero)
		if err != nil || !strings.Contains(info, soapArgument("RelTime", want)) ||
			!strings.Contains(info, soapArgument("TrackDuration", "00:01:00")) {
			t.Errorf("position info = %q, error=%v, want position %s", info, err, want)
		}
	}
	assertPosition("00:00:30")
	position.Store(0)
	assertPosition("00:00:00")
}
