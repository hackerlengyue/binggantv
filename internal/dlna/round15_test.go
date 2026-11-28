package dlna

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound15CancelledGatedStopKeepsTransportControlsWorking(t *testing.T) {
	var pauseHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action := strings.Trim(r.Header.Get("SOAPACTION"), `"`)
		_, actName, _ := strings.Cut(action, "#")
		if actName == "Pause" {
			pauseHits.Add(1)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:`+actName+`Response xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/></s:Body></s:Envelope>`)
	}))
	defer srv.Close()

	ctrl := NewController(&Client{HTTPClient: srv.Client()})
	dev := Device{
		ID:             "dev-r15",
		FriendlyName:   "Test TV",
		AVTransportURL: srv.URL + "/avt",
	}
	if err := ctrl.Cast(context.Background(), dev, "Ch1", "http://example.com/live.m3u8", nil, false, nil); err != nil {
		t.Fatalf("Cast: %v", err)
	}
	defer func() {
		if err := ctrl.Stop(t.Context()); err != nil {
			t.Errorf("cleanup Stop: %v", err)
		}
	}()

	// Deterministically hold the command gate while Stop enters CastStopping and blocks on the gate.
	if err := ctrl.lockCommands(context.Background()); err != nil {
		t.Fatalf("lockCommands: %v", err)
	}

	stopCtx, cancelStop := context.WithCancel(context.Background())
	stopDone := make(chan error, 1)
	go func() {
		stopDone <- ctrl.Stop(stopCtx)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ctrl.Status().State == CastStopping {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	cancelStop()
	ctrl.unlockCommands()

	if err := <-stopDone; err == nil {
		t.Fatal("expected cancelled Stop to return context.Canceled")
	}
	if got := ctrl.Status().State; got != CastCasting {
		t.Fatalf("expected status restored to CastCasting, got %s", got)
	}

	// Transport controls MUST remain operational instead of returning ErrNoActiveCast.
	if err := ctrl.Pause(context.Background()); err != nil {
		t.Fatalf("Pause after cancelled Stop failed: %v", err)
	}
	if pauseHits.Load() != 1 {
		t.Fatalf("expected 1 Pause SOAP call, got %d", pauseHits.Load())
	}
}
