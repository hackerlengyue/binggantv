package dlna

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestDLNARejectsRestrictedTransitionAndLegacyAddresses(t *testing.T) {
	for _, host := range []string{
		"fd00:ec2::254", "FD00:0EC2:0:0:0:0:0:0254%test-if",
		"::127.0.0.1", "::169.254.169.254",
		"::ffff:0:127.0.0.1", "::ffff:0:169.254.169.254", "::ffff:0:10.0.0.1",
		"64:ff9b::7f00:1", "64:ff9b::a9fe:a9fe", "64:ff9b::",
		"64:ff9b:1::1",
		"2002:7f00:1::1", "2002:a9fe:a9fe::1", "2002::1",
		"2001:0:808:808:0:0:80ff:fffe", "2001:0:808:808:0:0:5601:5601",
		"2001:0:808:808:0:0:ffff:ffff", "2001:0:7f00:1:0:0:f7f7:f7f7",
		"2130706433", "0x7f000001", "0177.0.0.1", "127.1", "0x08080808", "134744072",
	} {
		t.Run(host, func(t *testing.T) {
			for _, allowLoopback := range []bool{false, true} {
				if dlnaHostAllowed(host, allowLoopback) {
					t.Errorf("host accepted with allowLoopback=%t", allowLoopback)
				}
			}
			uri := url.URL{Scheme: "http", Host: net.JoinHostPort(host, "8080"), Path: "/media"}
			endpoint := uri.String()
			if remoteMediaURIAllowed(t.Context(), endpoint) {
				t.Error("receiver accepted a restricted media URI")
			}
			client := NewClient(&http.Client{Transport: round58aRoundTripper(func(*http.Request) (*http.Response, error) {
				t.Error("SOAP reached the transport")
				return nil, errors.New("unexpected SOAP request")
			})})
			if err := client.Play(t.Context(), endpoint); err == nil {
				t.Error("SOAP accepted a restricted endpoint")
			}
			if ip, err := netip.ParseAddr(host); err == nil {
				_, err := dialLANIPs(t.Context(), "tcp", "8080", []netip.Addr{ip},
					func(context.Context, string, string) (net.Conn, error) {
						t.Error("dialer received a restricted DNS result")
						return nil, errors.New("unexpected dial")
					})
				if !errors.Is(err, errNoLANAddress) {
					t.Errorf("dialLANIPs returned %v, want no LAN address", err)
				}
			}
		})
	}
	for _, host := range []string{"192.168.1.20", "::ffff:192.168.1.20", "fd00::1234", "::ffff:0:8.8.8.8"} {
		if !dlnaHostAllowed(host, false) ||
			!remoteMediaURIAllowed(t.Context(), "http://"+net.JoinHostPort(host, "8080")+"/media") {
			t.Errorf("receiver rejected LAN address %s", host)
		}
	}
}

func newExternalStopTestController(t *testing.T, stopRelay func(), deleteEntry func(context.Context)) (*Controller, Device) {
	t.Helper()
	var entries atomic.Int32
	client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		_, action, _ := strings.Cut(strings.Trim(req.Header.Get("SOAPAction"), `"`), "#")
		var reply string
		switch action {
		case "Insert":
			if entries.Add(1) == 1 {
				reply = "<NewId>7</NewId>"
			} else {
				reply = "<NewId>8</NewId>"
			}
		case "Id":
			reply = "<Value>0</Value>"
		case "DeleteId":
			deleteEntry(req.Context())
			if err := req.Context().Err(); err != nil {
				return nil, err
			}
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader(BuildSOAPEnvelope(OpenHomePlaylistServiceType, action+"Response", reply))),
			Request:    req,
		}, nil
	})})
	c := NewController(client)
	t.Cleanup(c.Close)
	c.SetPollInterval(2 * time.Millisecond)
	dev := Device{ID: "uuid:" + t.Name(), OpenHomePlaylistControlURL: "http://192.0.2.10/control"}
	err := c.Cast(t.Context(), dev, "First", "http://192.0.2.20/live", nil, true,
		func(context.Context, string, map[string]string) (string, func(), error) {
			return "http://192.0.2.30/relay", stopRelay, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	c.SetPollInterval(time.Hour)
	return c, dev
}

func assertExternalStopStillWaiting[T any](t *testing.T, done <-chan T) {
	t.Helper()
	synctest.Wait()
	select {
	case <-done:
		t.Fatal("operation returned before external-stop cleanup finished")
	default:
	}
}

func TestControllerCloseWaitsForExternalStopRelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		relayStarted, releaseRelay := make(chan struct{}), make(chan struct{})
		resume := sync.OnceFunc(func() { close(releaseRelay) })
		defer resume()
		c, _ := newExternalStopTestController(t, func() {
			close(relayStarted)
			<-releaseRelay
		}, func(context.Context) { t.Error("Close admitted a late DeleteId") })
		receive(t, relayStarted)

		// Two Close calls must share the wait even after one cancels the lifecycle.
		closed := make(chan struct{}, 2)
		for range 2 {
			go func() { c.Close(); closed <- struct{}{} }()
		}
		assertExternalStopStillWaiting(t, closed)
		resume()
		receive(t, closed)
		receive(t, closed)
	})
}

func TestControllerCloseWaitsForExternalStopDelete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deleteStarted := make(chan context.Context, 1)
		releaseDelete := make(chan struct{})
		resume := sync.OnceFunc(func() { close(releaseDelete) })
		defer resume()
		c, _ := newExternalStopTestController(t, func() {}, func(ctx context.Context) {
			deleteStarted <- ctx
			<-releaseDelete
		})
		deleteCtx := receive(t, deleteStarted)
		closed := make(chan struct{})
		go func() {
			c.Close()
			close(closed)
		}()
		receive(t, deleteCtx.Done())
		assertExternalStopStillWaiting(t, closed)
		resume()
		receive(t, closed)
	})
}

func TestControllerCastWaitsForExternalStopDelete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deleteStarted, releaseDelete := make(chan struct{}), make(chan struct{})
		resume := sync.OnceFunc(func() { close(releaseDelete) })
		defer resume()
		c, dev := newExternalStopTestController(t, func() {}, func(context.Context) {
			close(deleteStarted)
			<-releaseDelete
		})
		receive(t, deleteStarted)
		castDone := make(chan struct{})
		var castErr error
		go func() {
			castErr = c.Cast(t.Context(), dev, "Second", "http://192.0.2.20/next", nil, false, nil)
			close(castDone)
		}()
		assertExternalStopStillWaiting(t, castDone)
		resume()
		receive(t, castDone)
		if castErr != nil || c.Status().State != CastCasting {
			t.Fatalf("replacement cast returned %v, status = %+v", castErr, c.Status())
		}
	})
}

func TestControllerStopWaitsForExternalStopDeleteAndHonorsCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deleteStarted, releaseDelete := make(chan struct{}), make(chan struct{})
		resume := sync.OnceFunc(func() { close(releaseDelete) })
		defer resume()
		c, _ := newExternalStopTestController(t, func() {}, func(context.Context) {
			close(deleteStarted)
			<-releaseDelete
		})
		receive(t, deleteStarted)

		stopCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stopped := make(chan error, 1)
		go func() { stopped <- c.Stop(stopCtx) }()
		assertExternalStopStillWaiting(t, stopped)
		cancel()
		if err := receive(t, stopped); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Stop returned %v, want context.Canceled", err)
		}
		if status := c.Status(); status.State != CastIdle {
			t.Fatalf("canceled Stop left status %+v", status)
		}

		go func() { stopped <- c.Stop(t.Context()) }()
		assertExternalStopStillWaiting(t, stopped)
		resume()
		if err := receive(t, stopped); err != nil {
			t.Fatalf("Stop returned %v after cleanup", err)
		}
	})
}

func TestControllerExternalStopRelayPanicUnblocksCloseAndStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		relayStarted, releaseRelay := make(chan struct{}), make(chan struct{})
		resume := sync.OnceFunc(func() { close(releaseRelay) })
		defer resume()
		c, dev := newExternalStopTestController(t, func() {
			close(relayStarted)
			<-releaseRelay
			panic("test relay cleanup")
		}, func(context.Context) { t.Error("Close admitted a late DeleteId") })
		castID := c.ActiveCastID()
		notified := make(chan uint64, 1)
		c.SetOnExternalStop(func(id uint64) { notified <- id })
		receive(t, relayStarted)

		closed := make(chan struct{})
		go func() {
			c.Close()
			close(closed)
		}()
		assertExternalStopStillWaiting(t, closed)
		stopped := make(chan error, 1)
		go func() { stopped <- c.Stop(t.Context()) }()
		assertExternalStopStillWaiting(t, stopped)
		resume()

		receive(t, closed)
		if err := receive(t, stopped); err != nil {
			t.Fatalf("Stop returned %v after relay panic", err)
		}
		if got := receive(t, notified); got != castID {
			t.Fatalf("external stop notified cast %d, want %d", got, castID)
		}
		if !claimDevice(dev.ID) {
			t.Fatal("relay panic left the device claimed")
		}
		releaseDevice(dev.ID)
		c.mu.Lock()
		done := c.externalTeardownDone
		c.mu.Unlock()
		if done != nil {
			t.Fatal("relay panic left external teardown registered")
		}
	})
}
