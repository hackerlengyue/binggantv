package netx

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const round33EarlyHints = "HTTP/1.1 103 Early Hints\r\nLink: </demo-a>; rel=preload\r\n\r\n"
const round33Continue = "HTTP/1.1 100 Continue\r\n\r\n"

func TestRound33BridgeForwardsInterimResponsesAndFinalBody(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString(round33EarlyHints + round33Continue +
			"HTTP/1.1 200 OK\r\nContent-Length: 6\r\nX-Demo: sample-header\r\n\r\ndemo-b")
		_ = rw.Flush()
	}))
	defer origin.Close()
	bridge := NewDynamicProxyBridge(func(*http.Request) (*url.URL, error) { return nil, nil })
	client := round32BridgeClient(t, bridge)
	if _, err := io.WriteString(client, "GET "+origin.URL+"/demo-a HTTP/1.1\r\nHost: "+origin.Listener.Addr().String()+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(client)
	for _, status := range []int{http.StatusEarlyHints, http.StatusContinue, http.StatusOK} {
		resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
		if err != nil || resp.StatusCode != status {
			t.Fatalf("response=%+v, error=%v, want HTTP %d", resp, err, status)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if status == http.StatusOK {
			if !resp.Close || string(body) != "demo-b" || resp.Header.Get("X-Demo") != "sample-header" {
				t.Errorf("final response close=%t, body=%q, headers=%v", resp.Close, body, resp.Header)
			}
		} else if resp.Close || len(body) != 0 || (status == http.StatusEarlyHints && resp.Header.Get("Link") != "</demo-a>; rel=preload") {
			t.Errorf("interim response %d close=%t, body=%q, headers=%v", status, resp.Close, body, resp.Header)
		}
	}
}

func TestRound33ConnectHandlesInterimResponses(t *testing.T) {
	for _, tc := range []struct {
		name      string
		interim   string
		wantError bool
	}{
		{"continue through early hints", round33EarlyHints + round33Continue, false},
		{"cap interim responses", strings.Repeat(round33EarlyHints, 17), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, upstream := net.Pipe()
			deadline := time.Now().Add(3 * time.Second)
			_ = client.SetDeadline(deadline)
			_ = upstream.SetDeadline(deadline)
			done := make(chan struct{})
			defer func() {
				_ = client.Close()
				<-done
			}()
			const target = "demo-b.invalid:443"
			go func() {
				defer close(done)
				defer upstream.Close()
				req, err := http.ReadRequest(bufio.NewReader(upstream))
				if err != nil || req.Method != http.MethodConnect || req.Host != target {
					t.Errorf("CONNECT request=%+v, error=%v", req, err)
					return
				}
				_, _ = io.WriteString(upstream, tc.interim+"HTTP/1.1 200 Connection Established\r\n\r\ndemo-b")
			}()
			reader := bufio.NewReader(client)
			err := connectThroughProxy(client, reader, target, &url.URL{Scheme: "http", Host: "127.0.0.1"})
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "too many interim responses") {
					t.Fatalf("CONNECT returned %v after 17 interim responses", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if body, err := io.ReadAll(reader); err != nil || string(body) != "demo-b" {
				t.Fatalf("tunnel data=%q, error=%v", body, err)
			}
		})
	}
}
