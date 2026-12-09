package netx

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSocksBridge502RedactsDialErrorAndSetsContentLength(t *testing.T) {
	const secretErrText = "dial tcp 10.254.0.9:1080: secret-internal-route-detail"
	for _, method := range []string{http.MethodGet, http.MethodConnect} {
		t.Run(method, func(t *testing.T) {
			b := NewSocksBridge("127.0.0.1", 1080, "", "")
			b.dialFunc = func(context.Context, string, string) (net.Conn, error) {
				return nil, errors.New(secretErrText)
			}
			rawURL, err := b.Start()
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()

			conn, err := net.DialTimeout("tcp", b.LocalAddr(), 3*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

			if method == http.MethodConnect {
				_, err = io.WriteString(conn, "CONNECT media.example:443 HTTP/1.1\r\nHost: media.example:443\r\n\r\n")
			} else {
				body := strings.Repeat("payload-", 512)
				_, err = fmt.Fprintf(conn, "POST http://media.example/upload HTTP/1.1\r\nHost: media.example\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			}
			if err != nil {
				t.Fatal(err)
			}

			resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: method})
			if err != nil {
				t.Fatalf("ReadResponse(%s): %v", method, err)
			}
			respBody, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				t.Fatalf("ReadAll 502 body: %v", err)
			}
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("status = %s, want 502 Bad Gateway", resp.Status)
			}
			if got := resp.Header.Get("Content-Length"); got != "0" {
				t.Fatalf("Content-Length = %q, want \"0\"", got)
			}
			if len(respBody) != 0 || strings.Contains(string(respBody), "secret-internal") {
				t.Fatalf("502 leaked body %q", string(respBody))
			}
			_ = rawURL
		})
	}
}

func TestLoopbackBridge407DrainsUnreadClientBody(t *testing.T) {
	for _, kind := range []string{"socks", "dynamic"} {
		t.Run(kind, func(t *testing.T) {
			var addr string
			switch kind {
			case "socks":
				b := NewSocksBridge("127.0.0.1", 9, "", "")
				b.EnableLocalAuth()
				if _, err := b.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = b.Close() })
				addr = b.LocalAddr()
			case "dynamic":
				b := NewDynamicProxyBridge(nil)
				b.EnableLocalAuth()
				if _, err := b.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = b.Close() })
				addr = b.LocalAddr()
			}

			conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

			// Send an unauthenticated POST with an 8 KiB body in two writes so unread bytes
			// arrive while/after the bridge rejects headers; without drain, Close() could RST.
			payload := bytes.Repeat([]byte("A"), 8<<10)
			head := fmt.Sprintf("POST http://media.example/live HTTP/1.1\r\nHost: media.example\r\nContent-Length: %d\r\n\r\n", len(payload))
			if _, err := io.WriteString(conn, head); err != nil {
				t.Fatal(err)
			}
			_, _ = conn.Write(payload)

			resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodPost})
			if err != nil {
				t.Fatalf("read 407 response: %v", err)
			}
			body, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil {
				t.Fatalf("read 407 body: %v", readErr)
			}
			if resp.StatusCode != http.StatusProxyAuthRequired {
				t.Fatalf("status = %s, want 407", resp.Status)
			}
			if resp.Header.Get("Content-Length") != "0" || len(body) != 0 {
				t.Fatalf("407 Content-Length=%q body=%q, want 0 and empty", resp.Header.Get("Content-Length"), body)
			}
		})
	}
}

func TestLoopbackBridgeSlotWaitBackpressure(t *testing.T) {
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/first" {
			close(firstEntered)
			<-releaseFirst
		}
		_, _ = io.WriteString(w, "ok:"+r.URL.Path)
	}))
	defer origin.Close()

	t.Run("queued client succeeds once slot frees", func(t *testing.T) {
		bridge := NewDynamicProxyBridge(nil)
		bridge.maxClients = 1
		bridge.slotWait = time.Second
		proxyRaw, err := bridge.Start()
		if err != nil {
			t.Fatal(err)
		}
		defer bridge.Close()
		proxyURL, _ := url.Parse(proxyRaw)

		tr := &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 3 * time.Second}

		var wg sync.WaitGroup
		errCh := make(chan error, 2)
		wg.Go(func() {
			resp, getErr := client.Get(origin.URL + "/first")
			if getErr != nil {
				errCh <- getErr
				return
			}
			_ = resp.Body.Close()
		})
		<-firstEntered

		wg.Go(func() {
			resp, getErr := client.Get(origin.URL + "/second")
			if getErr != nil {
				errCh <- fmt.Errorf("second client dropped instead of waiting for slot: %w", getErr)
				return
			}
			data, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if string(data) != "ok:/second" {
				errCh <- fmt.Errorf("second body = %q", string(data))
			}
		})

		time.Sleep(60 * time.Millisecond)
		close(releaseFirst)
		wg.Wait()
		close(errCh)
		for e := range errCh {
			if e != nil {
				t.Fatal(e)
			}
		}
	})

	t.Run("exceeding slotWait closes excess connection cleanly", func(t *testing.T) {
		hold := make(chan struct{})
		defer close(hold)

		b := NewSocksBridge("127.0.0.1", 1080, "", "")
		b.maxClients = 1
		b.slotWait = 80 * time.Millisecond
		slotHeld := make(chan struct{})
		b.dialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
			close(slotHeld)
			select {
			case <-hold:
			case <-ctx.Done():
			}
			return nil, context.Canceled
		}
		if _, err := b.Start(); err != nil {
			t.Fatal(err)
		}
		defer b.Close()

		c1, err := net.DialTimeout("tcp", b.LocalAddr(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c1.Close()
		_, _ = io.WriteString(c1, "GET http://media.example/1 HTTP/1.1\r\nHost: media.example\r\n\r\n")
		<-slotHeld

		start := time.Now()
		c2, err := net.DialTimeout("tcp", b.LocalAddr(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c2.Close()
		_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _ = io.WriteString(c2, "GET http://media.example/2 HTTP/1.1\r\nHost: media.example\r\n\r\n")
		var one [1]byte
		_, readErr := c2.Read(one[:])
		elapsed := time.Since(start)
		if readErr == nil {
			t.Fatal("expected excess client to be closed after slotWait")
		}
		if elapsed < 50*time.Millisecond || elapsed > 1500*time.Millisecond {
			t.Fatalf("slotWait elapsed = %v, want bounded ~80ms wait", elapsed)
		}
	})
}

func TestLoopbackBridgeClientDisconnectAbortsUpstreamDialAndPreservesHalfClose(t *testing.T) {
	t.Run("RST during dial cancels upstream context promptly", func(t *testing.T) {
		for _, kind := range []string{"dynamic", "socks"} {
			t.Run(kind, func(t *testing.T) {
				dialEntered := make(chan struct{})
				dialCanceled := make(chan time.Duration, 1)

				var addr string
				switch kind {
				case "dynamic":
					b := NewDynamicProxyBridge(func(req *http.Request) (*url.URL, error) {
						start := time.Now()
						close(dialEntered)
						<-req.Context().Done()
						dialCanceled <- time.Since(start)
						return nil, req.Context().Err()
					})
					if _, err := b.Start(); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = b.Close() })
					addr = b.LocalAddr()
				case "socks":
					b := NewSocksBridge("127.0.0.1", 1080, "", "")
					b.dialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
						start := time.Now()
						close(dialEntered)
						<-ctx.Done()
						dialCanceled <- time.Since(start)
						return nil, ctx.Err()
					}
					if _, err := b.Start(); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = b.Close() })
					addr = b.LocalAddr()
				}

				conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				_, err = io.WriteString(conn, "CONNECT slow.example:443 HTTP/1.1\r\nHost: slow.example:443\r\n\r\n")
				if err != nil {
					_ = conn.Close()
					t.Fatal(err)
				}
				<-dialEntered

				// Force TCP RST on close so the bridge sees an immediate disconnect error.
				if tcp, ok := conn.(*net.TCPConn); ok {
					_ = tcp.SetLinger(0)
				}
				_ = conn.Close()

				select {
				case d := <-dialCanceled:
					if d > 2*time.Second {
						t.Fatalf("upstream dial took %v to abort after client RST", d)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("upstream dial was not canceled after client RST")
				}
			})
		}
	})

	t.Run("half-closed SHUT_WR client with split POST body succeeds intact", func(t *testing.T) {
		var received atomic.Value
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(r.Body)
			received.Store(string(data))
			_, _ = io.WriteString(w, "ECHO:"+string(data))
		}))
		defer origin.Close()

		routeEntered := make(chan struct{})
		allowRoute := make(chan struct{})
		b := NewDynamicProxyBridge(func(*http.Request) (*url.URL, error) {
			close(routeEntered)
			<-allowRoute
			return nil, nil
		})
		if _, err := b.Start(); err != nil {
			t.Fatal(err)
		}
		defer b.Close()

		conn, err := net.DialTimeout("tcp", b.LocalAddr(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

		const fullBody = "01234-56789-split-during-dial"
		originHost := strings.TrimPrefix(origin.URL, "http://")
		// Send header + first 5 body bytes before route enters.
		reqHead := fmt.Sprintf("POST %s/submit HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n\r\n%s",
			origin.URL, originHost, len(fullBody), fullBody[:5])
		if _, err := io.WriteString(conn, reqHead); err != nil {
			t.Fatal(err)
		}
		<-routeEntered

		// Send remaining body bytes WHILE routeFunc is blocked, then half-close (SHUT_WR)!
		if _, err := io.WriteString(conn, fullBody[5:]); err != nil {
			t.Fatal(err)
		}
		if tcp, ok := conn.(*net.TCPConn); ok {
			if err := tcp.CloseWrite(); err != nil {
				t.Fatal(err)
			}
		}
		// Give the dial watcher time to read the in-flight bytes and observe io.EOF.
		time.Sleep(40 * time.Millisecond)
		close(allowRoute)

		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodPost})
		if err != nil {
			t.Fatalf("half-closed client ReadResponse failed: %v", err)
		}
		respBody, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("half-closed client body read failed: %v", err)
		}
		if resp.StatusCode != http.StatusOK || string(respBody) != "ECHO:"+fullBody {
			t.Fatalf("half-closed response = %s %q, want 200 ECHO:%s (origin got %v)", resp.Status, respBody, fullBody, received.Load())
		}
	})

	t.Run("truncated large POST body cancels dial promptly on EOF", func(t *testing.T) {
		cases := []struct {
			name          string
			sentBytes     int
			declaredBytes int
			unixOnly      bool
		}{
			{name: "8KiB_of_16KiB", sentBytes: 8 << 10, declaredBytes: 16 << 10},
			{name: "80KiB_of_128KiB", sentBytes: 80 << 10, declaredBytes: 128 << 10, unixOnly: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if tc.unixOnly && runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
					t.Skip("peer-FIN check past 64 KiB staging buffer is darwin/linux only")
				}
				for _, kind := range []string{"dynamic", "socks"} {
					t.Run(kind, func(t *testing.T) {
						dialEntered := make(chan struct{})
						dialCanceled := make(chan time.Time, 1)

						var addr string
						switch kind {
						case "dynamic":
							b := NewDynamicProxyBridge(func(req *http.Request) (*url.URL, error) {
								close(dialEntered)
								<-req.Context().Done()
								dialCanceled <- time.Now()
								return nil, req.Context().Err()
							})
							if _, err := b.Start(); err != nil {
								t.Fatal(err)
							}
							t.Cleanup(func() { _ = b.Close() })
							addr = b.LocalAddr()
						case "socks":
							b := NewSocksBridge("127.0.0.1", 1080, "", "")
							b.dialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
								close(dialEntered)
								<-ctx.Done()
								dialCanceled <- time.Now()
								return nil, ctx.Err()
							}
							if _, err := b.Start(); err != nil {
								t.Fatal(err)
							}
							t.Cleanup(func() { _ = b.Close() })
							addr = b.LocalAddr()
						}

						conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
						if err != nil {
							t.Fatal(err)
						}
						reqHead := fmt.Sprintf("POST http://slow.example/upload HTTP/1.1\r\nHost: slow.example\r\nContent-Length: %d\r\n\r\n", tc.declaredBytes)
						if _, err := io.WriteString(conn, reqHead); err != nil {
							_ = conn.Close()
							t.Fatal(err)
						}
						<-dialEntered

						payload := bytes.Repeat([]byte("P"), tc.sentBytes)
						if _, err := conn.Write(payload); err != nil {
							_ = conn.Close()
							t.Fatal(err)
						}
						closeAt := time.Now()
						_ = conn.Close()

						select {
						case canceledAt := <-dialCanceled:
							if d := canceledAt.Sub(closeAt); d > 200*time.Millisecond {
								t.Fatalf("upstream dial took %v to abort after truncated POST EOF (want < 200ms)", d)
							}
						case <-time.After(2 * time.Second):
							t.Fatal("upstream dial was not canceled after truncated POST EOF")
						}
					})
				}
			})
		}
	})

	t.Run("half-closed SHUT_WR client with full 80 KiB POST body succeeds intact", func(t *testing.T) {
		const bodySize = 80 << 10
		payload := make([]byte, bodySize)
		for i := range payload {
			payload[i] = byte((i*31 + i/256) & 0xff)
		}

		var received atomic.Value
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			received.Store(data)
			_, _ = fmt.Fprintf(w, "OK:%d", len(data))
		}))
		defer origin.Close()

		routeEntered := make(chan struct{})
		allowRoute := make(chan struct{})
		var routeCanceled atomic.Bool
		b := NewDynamicProxyBridge(func(req *http.Request) (*url.URL, error) {
			close(routeEntered)
			select {
			case <-allowRoute:
				return nil, nil
			case <-req.Context().Done():
				routeCanceled.Store(true)
				return nil, req.Context().Err()
			}
		})
		if _, err := b.Start(); err != nil {
			t.Fatal(err)
		}
		defer b.Close()

		conn, err := net.DialTimeout("tcp", b.LocalAddr(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

		originHost := strings.TrimPrefix(origin.URL, "http://")
		reqHead := fmt.Sprintf("POST %s/upload80k HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n\r\n",
			origin.URL, originHost, len(payload))
		if _, err := io.WriteString(conn, reqHead); err != nil {
			t.Fatal(err)
		}
		<-routeEntered

		if _, err := conn.Write(payload); err != nil {
			t.Fatal(err)
		}
		if tcp, ok := conn.(*net.TCPConn); ok {
			if err := tcp.CloseWrite(); err != nil {
				t.Fatal(err)
			}
		}
		// Give the dial watcher time to stage 64 KiB, observe peer FIN, and verify FIONREAD.
		time.Sleep(80 * time.Millisecond)
		if routeCanceled.Load() {
			t.Fatal("route/dial was unexpectedly canceled for complete 80 KiB POST with SHUT_WR")
		}
		close(allowRoute)

		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodPost})
		if err != nil {
			t.Fatalf("half-closed 80 KiB client ReadResponse failed: %v", err)
		}
		respBody, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("half-closed 80 KiB client body read failed: %v", err)
		}
		if resp.StatusCode != http.StatusOK || string(respBody) != fmt.Sprintf("OK:%d", bodySize) {
			t.Fatalf("response = %s %q, want 200 OK:%d", resp.Status, respBody, bodySize)
		}
		got, _ := received.Load().([]byte)
		if !bytes.Equal(got, payload) {
			t.Fatalf("origin received %d bytes, mismatch against 80 KiB payload", len(got))
		}
	})

	t.Run("TCP RST after complete 64 KiB POST cancels dial promptly", func(t *testing.T) {
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			t.Skip("post-stage TCP RST watch is darwin/linux only")
		}
		const bodySize = 64 << 10
		for _, kind := range []string{"dynamic", "socks"} {
			t.Run(kind, func(t *testing.T) {
				dialEntered := make(chan struct{})
				dialCanceled := make(chan time.Time, 1)

				var addr string
				switch kind {
				case "dynamic":
					b := NewDynamicProxyBridge(func(req *http.Request) (*url.URL, error) {
						close(dialEntered)
						<-req.Context().Done()
						dialCanceled <- time.Now()
						return nil, req.Context().Err()
					})
					if _, err := b.Start(); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = b.Close() })
					addr = b.LocalAddr()
				case "socks":
					b := NewSocksBridge("127.0.0.1", 1080, "", "")
					b.dialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
						close(dialEntered)
						<-ctx.Done()
						dialCanceled <- time.Now()
						return nil, ctx.Err()
					}
					if _, err := b.Start(); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = b.Close() })
					addr = b.LocalAddr()
				}

				conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				reqHead := fmt.Sprintf("POST http://slow.example/upload64k HTTP/1.1\r\nHost: slow.example\r\nContent-Length: %d\r\n\r\n", bodySize)
				if _, err := io.WriteString(conn, reqHead); err != nil {
					_ = conn.Close()
					t.Fatal(err)
				}
				<-dialEntered

				payload := bytes.Repeat([]byte("R"), bodySize)
				if _, err := conn.Write(payload); err != nil {
					_ = conn.Close()
					t.Fatal(err)
				}
				// Let the dial watcher fill the 64 KiB staging buffer and enter post-stage watching.
				time.Sleep(40 * time.Millisecond)

				if tcp, ok := conn.(*net.TCPConn); ok {
					_ = tcp.SetLinger(0)
				}
				closeAt := time.Now()
				_ = conn.Close()

				select {
				case canceledAt := <-dialCanceled:
					if d := canceledAt.Sub(closeAt); d > 200*time.Millisecond {
						t.Fatalf("upstream dial took %v to abort after 64 KiB POST TCP RST (want < 200ms)", d)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("upstream dial was not canceled after 64 KiB POST TCP RST")
				}
			})
		}
	})

	t.Run("TCP RST after 80 KiB early CONNECT data cancels dial promptly", func(t *testing.T) {
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			t.Skip("post-stage TCP RST watch is darwin/linux only")
		}
		const earlySize = 80 << 10
		for _, kind := range []string{"dynamic", "socks"} {
			t.Run(kind, func(t *testing.T) {
				dialEntered := make(chan struct{})
				dialCanceled := make(chan time.Time, 1)

				var addr string
				switch kind {
				case "dynamic":
					b := NewDynamicProxyBridge(func(req *http.Request) (*url.URL, error) {
						close(dialEntered)
						<-req.Context().Done()
						dialCanceled <- time.Now()
						return nil, req.Context().Err()
					})
					if _, err := b.Start(); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = b.Close() })
					addr = b.LocalAddr()
				case "socks":
					b := NewSocksBridge("127.0.0.1", 1080, "", "")
					b.dialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
						close(dialEntered)
						<-ctx.Done()
						dialCanceled <- time.Now()
						return nil, ctx.Err()
					}
					if _, err := b.Start(); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = b.Close() })
					addr = b.LocalAddr()
				}

				conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := io.WriteString(conn, "CONNECT slow.example:443 HTTP/1.1\r\nHost: slow.example:443\r\n\r\n"); err != nil {
					_ = conn.Close()
					t.Fatal(err)
				}
				<-dialEntered

				earlyData := bytes.Repeat([]byte("C"), earlySize)
				if _, err := conn.Write(earlyData); err != nil {
					_ = conn.Close()
					t.Fatal(err)
				}
				// Let the dial watcher fill the 64 KiB staging buffer and enter post-stage watching.
				time.Sleep(40 * time.Millisecond)

				if tcp, ok := conn.(*net.TCPConn); ok {
					_ = tcp.SetLinger(0)
				}
				closeAt := time.Now()
				_ = conn.Close()

				select {
				case canceledAt := <-dialCanceled:
					if d := canceledAt.Sub(closeAt); d > 200*time.Millisecond {
						t.Fatalf("upstream dial took %v to abort after 80 KiB CONNECT TCP RST (want < 200ms)", d)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("upstream dial was not canceled after 80 KiB CONNECT TCP RST")
				}
			})
		}
	})

	t.Run("bridge.Close during stalled route with post-stage watcher returns promptly", func(t *testing.T) {
		const bodySize = 64 << 10
		for _, kind := range []string{"dynamic", "socks"} {
			t.Run(kind, func(t *testing.T) {
				dialEntered := make(chan struct{})
				releaseRoute := make(chan struct{})
				var releaseOnce sync.Once
				release := func() { releaseOnce.Do(func() { close(releaseRoute) }) }
				t.Cleanup(release)

				var (
					addr    string
					closeFn func() error
				)
				switch kind {
				case "dynamic":
					b := NewDynamicProxyBridge(func(req *http.Request) (*url.URL, error) {
						close(dialEntered)
						<-releaseRoute
						return nil, context.Canceled
					})
					if _, err := b.Start(); err != nil {
						t.Fatal(err)
					}
					addr = b.LocalAddr()
					closeFn = b.Close
				case "socks":
					b := NewSocksBridge("127.0.0.1", 1080, "", "")
					b.dialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
						close(dialEntered)
						<-releaseRoute
						return nil, context.Canceled
					}
					if _, err := b.Start(); err != nil {
						t.Fatal(err)
					}
					addr = b.LocalAddr()
					closeFn = b.Close
				}

				conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
				if err != nil {
					release()
					_ = closeFn()
					t.Fatal(err)
				}
				defer conn.Close()

				reqHead := fmt.Sprintf("POST http://slow.example/stalled HTTP/1.1\r\nHost: slow.example\r\nContent-Length: %d\r\n\r\n", bodySize)
				if _, err := io.WriteString(conn, reqHead); err != nil {
					release()
					_ = closeFn()
					t.Fatal(err)
				}
				<-dialEntered

				payload := bytes.Repeat([]byte("S"), bodySize)
				if _, err := conn.Write(payload); err != nil {
					release()
					_ = closeFn()
					t.Fatal(err)
				}
				// Let the dial watcher fill the 64 KiB staging buffer and enter post-stage watching.
				time.Sleep(40 * time.Millisecond)

				// Release the stalled route only after the client observes EOF/error from
				// bridge.Close() closing the accepted socket. If the post-stage watcher held
				// RawConn.Control across its poll loop, client.Close() would not close the OS
				// fd until the route returned, deadlocking bridge.Close() for its 5s drain timeout.
				readDone := make(chan struct{})
				go func() {
					defer close(readDone)
					var buf [1]byte
					_, _ = conn.Read(buf[:])
					release()
				}()

				start := time.Now()
				closeErr := closeFn()
				elapsed := time.Since(start)
				release()
				_ = conn.Close()
				<-readDone
				if closeErr != nil {
					t.Fatalf("bridge.Close returned error: %v (took %v)", closeErr, elapsed)
				}
				if elapsed > 500*time.Millisecond {
					t.Fatalf("bridge.Close took %v with post-stage watcher active (want < 500ms)", elapsed)
				}
			})
		}
	})
}

type stalledWriteAfterHandshakeConn struct {
	net.Conn
	stallWrites *atomic.Bool
	writeDl     atomic.Value // time.Time
	closed      chan struct{}
	closeOnce   sync.Once
}

func (c *stalledWriteAfterHandshakeConn) SetDeadline(t time.Time) error {
	c.writeDl.Store(t)
	return c.Conn.SetDeadline(t)
}

func (c *stalledWriteAfterHandshakeConn) SetWriteDeadline(t time.Time) error {
	c.writeDl.Store(t)
	return c.Conn.SetWriteDeadline(t)
}

func (c *stalledWriteAfterHandshakeConn) Write(p []byte) (int, error) {
	if c.stallWrites.Load() {
		// Block until underlying NetConn is closed, even if crypto/tls overwrites SetWriteDeadline.
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

func (c *stalledWriteAfterHandshakeConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func TestDynamicProxyBridgeTLSUpstreamCloseNonBlocking(t *testing.T) {
	// Verify proxyBridgeCloseConn bounds (*tls.Conn).Close() when the peer stops draining
	// its TCP window so close_notify cannot write without hitting a deadline.
	rawClient, rawServer := net.Pipe()
	defer rawServer.Close()

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer tlsSrv.Close()
	cert, err := x509.ParseCertificate(tlsSrv.TLS.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)

	var stall atomic.Bool
	wrappedClient := &stalledWriteAfterHandshakeConn{
		Conn:        rawClient,
		stallWrites: &stall,
		closed:      make(chan struct{}),
	}

	serverTLS := tls.Server(rawServer, tlsSrv.TLS.Clone())
	serverHandshakeDone := make(chan error, 1)
	go func() {
		serverHandshakeDone <- serverTLS.Handshake()
	}()

	clientTLS := tls.Client(wrappedClient, &tls.Config{
		RootCAs:    pool,
		ServerName: "example.com",
		MinVersion: tls.VersionTLS12,
	})
	if err := clientTLS.Handshake(); err != nil {
		t.Fatalf("client TLS handshake: %v", err)
	}
	if err := <-serverHandshakeDone; err != nil {
		t.Fatalf("server TLS handshake: %v", err)
	}

	// Simulate a full TCP send window right before closing the *tls.Conn with cleared deadlines.
	_ = clientTLS.SetDeadline(time.Time{})
	stall.Store(true)

	done := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(done)
		proxyBridgeCloseConn(clientTLS)
	}()

	select {
	case <-done:
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("proxyBridgeCloseConn took %v, expected immediate close without 5s close_notify stall", elapsed)
		}
	case <-time.After(time.Second):
		_ = rawClient.Close()
		t.Fatal("proxyBridgeCloseConn blocked indefinitely on stalled (*tls.Conn).Close() close_notify")
	}

	// Also exercise DynamicProxyBridge.handleClient end-to-end over an HTTPS upstream proxy
	// across 200 OK, 407 Proxy Auth Required, and 101 Switching Protocols cleanup paths.
	for _, code := range []int{http.StatusOK, http.StatusProxyAuthRequired, http.StatusSwitchingProtocols} {
		t.Run(fmt.Sprintf("handleClient_https_proxy_%d", code), func(t *testing.T) {
			httpsProxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if code == http.StatusProxyAuthRequired {
					w.Header().Set("Proxy-Authenticate", `Basic realm="upstream"`)
				}
				if code == http.StatusSwitchingProtocols {
					w.Header().Set("Connection", "Upgrade")
					w.Header().Set("Upgrade", "h2c")
				}
				w.WriteHeader(code)
				if code == http.StatusOK {
					_, _ = io.WriteString(w, "https-proxy-ok")
				}
			}))
			defer httpsProxy.Close()

			proxyCert, parseErr := x509.ParseCertificate(httpsProxy.TLS.Certificates[0].Certificate[0])
			if parseErr != nil {
				t.Fatal(parseErr)
			}
			caPool := x509.NewCertPool()
			caPool.AddCert(proxyCert)

			upstreamProxyURL, _ := url.Parse(httpsProxy.URL)
			bridge := NewDynamicProxyBridge(func(*http.Request) (*url.URL, error) {
				cp := *upstreamProxyURL
				return &cp, nil
			})
			bridge.proxyTLSConfig.RootCAs = caPool
			localRaw, startErr := bridge.Start()
			if startErr != nil {
				t.Fatal(startErr)
			}
			defer bridge.Close()

			localURL, _ := url.Parse(localRaw)
			tr := &http.Transport{Proxy: http.ProxyURL(localURL), DisableKeepAlives: true}
			defer tr.CloseIdleConnections()
			c := &http.Client{Transport: tr, Timeout: 3 * time.Second}
			resp, getErr := c.Get("http://origin.example/live.m3u8")
			if getErr != nil {
				t.Fatalf("GET via HTTPS upstream proxy (%d): %v", code, getErr)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			wantCode := http.StatusOK
			if code != http.StatusOK {
				wantCode = http.StatusBadGateway
			}
			if resp.StatusCode != wantCode {
				t.Fatalf("status = %d, want %d (body=%q)", resp.StatusCode, wantCode, body)
			}
		})
	}
}
