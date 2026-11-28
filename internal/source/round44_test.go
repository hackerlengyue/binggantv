package source

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRound44SameOriginProxyFlushesLiveMedia(t *testing.T) {
	packets := bytes.Repeat([]byte{0xff}, 3*188)
	copy(packets, []byte{0x47, 0x1f, 0xff, 0x10})
	copy(packets[188:], []byte{0x47, 0x1f, 0xff, 0x11})
	copy(packets[376:], []byte{0x47, 0x1f, 0xff, 0x12})
	sendNext := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(packets[:376])
		w.(http.Flusher).Flush()
		select {
		case <-sendNext:
			_, _ = w.Write(packets[376:])
			w.(http.Flusher).Flush()
		case <-r.Context().Done():
			return
		}
		<-r.Context().Done()
	}))
	defer origin.Close()

	localURL, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), origin.URL+"/demo-a.php",
		SameOriginProxyOptions{DisableSystemProxy: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	client := *origin.Client()
	client.Timeout = 100 * time.Millisecond
	resp, err := client.Get(localURL)
	if err != nil {
		t.Fatalf("waiting for live response headers: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("live response status=%d headers=%v", resp.StatusCode, resp.Header)
	}
	got := make([]byte, len(packets))
	if _, err := io.ReadFull(resp.Body, got[:376]); err != nil {
		t.Fatalf("waiting for first two live packets: %v", err)
	}
	close(sendNext)
	if _, err := io.ReadFull(resp.Body, got[376:]); err != nil {
		t.Fatalf("waiting for subsequent live packet: %v", err)
	}
	if !bytes.Equal(got, packets) {
		t.Fatal("relayed MPEG-TS packets differ from the origin")
	}
}
