package netx

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRound30SubprocessProxyBypassPolicy(t *testing.T) {
	for _, proxy := range []string{"http", "https", "socks5", "socks5h"} {
		t.Run(proxy, func(t *testing.T) {
			addr := proxy + "://127.0.0.1:8091"
			base := []string{"NO_PROXY=demo-a", "no_proxy=demo-b", "ALL_PROXY=" + addr, "SAMPLE=sample-header"}
			for _, explicit := range []bool{false, true} {
				want := "demo-a,127.0.0.1,localhost,::1"
				var env []string
				var cleanup func()
				var err error
				if explicit {
					want = ""
					env, cleanup, err = SubprocessProxyEnv(base, addr)
				} else {
					env, cleanup, err = SubprocessProxyEnvWithNoProxy(base, addr, want)
				}
				if err != nil {
					t.Fatal(err)
				}
				cleanup()
				for _, entry := range []string{"no_proxy=" + want, "NO_PROXY=" + want, "SAMPLE=sample-header"} {
					if !slices.Contains(env, entry) {
						t.Errorf("explicit=%t, environment %v missing %q", explicit, env, entry)
					}
				}
				if slices.Contains(env, "NO_PROXY=demo-a") || slices.Contains(env, "no_proxy=demo-b") || slices.Contains(env, "ALL_PROXY="+addr) {
					t.Errorf("explicit=%t, retained inherited proxy rules in %v", explicit, env)
				}
			}
		})
	}
}

func TestRound30CancelClosesStalledSOCKSGreeting(t *testing.T) {
	for _, viaBridge := range []bool{false, true} {
		name := "dial cancellation"
		if viaBridge {
			name = "bridge close"
		}
		t.Run(name, func(t *testing.T) {
			listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			if err := listener.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var bridge *SocksBridge
			var dialErr chan error
			if viaBridge {
				bridge = NewSocksBridge("127.0.0.1", uint16(listener.Addr().(*net.TCPAddr).Port), "", "")
				proxy, err := bridge.Start()
				if err != nil {
					t.Fatal(err)
				}
				defer bridge.Close()
				client, err := net.DialTimeout("tcp", strings.TrimPrefix(proxy, "http://"), time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				if _, err := io.WriteString(client, "CONNECT demo-a:443 HTTP/1.1\r\nHost: demo-a:443\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
			} else {
				dialErr = make(chan error, 1)
				go func() {
					conn, err := DialSOCKS5(ctx, nil, listener.Addr().String(), "", "", "demo-a:443")
					if conn != nil {
						_ = conn.Close()
					}
					dialErr <- err
				}()
			}
			upstream, err := listener.AcceptTCP()
			if err != nil {
				t.Fatal(err)
			}
			defer upstream.Close()
			if err := upstream.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			var greeting [3]byte
			if _, err := io.ReadFull(upstream, greeting[:]); err != nil || greeting != [3]byte{5, 1, 0} {
				t.Fatalf("greeting %v, error %v", greeting, err)
			}
			deadline := time.Now().Add(750 * time.Millisecond)
			if err := upstream.SetReadDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			if viaBridge {
				if err := bridge.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				cancel()
			}
			if _, err := upstream.Read(greeting[:]); !errors.Is(err, io.EOF) {
				t.Fatalf("stalled upstream socket was not promptly closed: %v", err)
			}
			if dialErr != nil {
				select {
				case err := <-dialErr:
					if err == nil {
						t.Fatal("canceled handshake succeeded")
					}
				case <-time.After(time.Until(deadline)):
					t.Fatal("DialSOCKS5 did not return after cancellation")
				}
			}
		})
	}
}
