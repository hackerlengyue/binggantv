package dlna

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestSetNextTimeoutKeepsRelayAliveUntilSupersededOrClosed covers ambiguous
// SetNextAVTransportURI outcomes (post-write cancellation/timeout, plain HTTP
// 500 without SOAP fault, post-redirect failure) versus definitive rejections
// (explicit SOAP fault, pre-write dial failure), as well as retention-cap
// safety when a timeout happens while a prior relay is still queued.
func TestSetNextTimeoutKeepsRelayAliveUntilSupersededOrClosed(t *testing.T) {
	t.Run("canceled preload after receipt stays playable until superseded and closed on stop", func(t *testing.T) {
		var (
			mu          sync.Mutex
			storedNext  string
			withhold    = make(chan struct{})
			withholdOn  atomic.Bool
			storedReady = make(chan struct{}, 1)
			trackURI    atomic.Value
		)
		const castURI = "http://192.0.2.21:9000/cast.m3u8"
		trackURI.Store(castURI)
		withholdOn.Store(true)

		renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
			body, _ := io.ReadAll(r.Body)
			switch action {
			case "SetNextAVTransportURI":
				if msg, err := decodeSOAP(body); err == nil {
					mu.Lock()
					storedNext = strings.TrimSpace(msg.childText("NextURI"))
					mu.Unlock()
				}
				select {
				case storedReady <- struct{}{}:
				default:
				}
				if withholdOn.Load() {
					select {
					case <-withhold:
					case <-r.Context().Done():
					}
					return
				}
				w.WriteHeader(http.StatusNoContent)
			case "GetPositionInfo":
				cur, _ := trackURI.Load().(string)
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetPositionInfoResponse",
					"<TrackDuration>00:02:00</TrackDuration><RelTime>00:00:10</RelTime>"+
						soapArgument("TrackURI", cur)))
			case "GetTransportInfo":
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetTransportInfoResponse",
					"<CurrentTransportState>PLAYING</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"))
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		t.Cleanup(func() {
			close(withhold)
			renderer.Close()
		})

		ctrl := NewController(nil)
		ctrl.SetPollInterval(time.Hour)
		t.Cleanup(ctrl.Close)
		dev := Device{ID: "uuid:preload-timeout-1", AVTransportURL: renderer.URL}
		if err := ctrl.Cast(t.Context(), dev, "Track A", castURI, nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}

		// Start a real candidate relay backing the preloaded URI so we can
		// verify both relay stop count and live HTTP playability.
		var relay1Stopped atomic.Int32
		var relay1CtxCanceled atomic.Bool
		relay1Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if relay1Stopped.Load() > 0 || relay1CtxCanceled.Load() {
				http.Error(w, "closed", http.StatusGone)
				return
			}
			_, _ = w.Write([]byte("track-b-bytes"))
		}))
		t.Cleanup(relay1Srv.Close)

		// Coordinate cancellation with the fake renderer's receipt of the SOAP
		// request (with a bounded safety deadline) so slow runners can never
		// race ahead of receipt or hang waiting on storedReady.
		safetyCtx, cancelSafety := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancelSafety()
		reqCtx, cancelReq := context.WithCancel(safetyCtx)
		defer cancelReq()
		var storedSeen atomic.Bool
		go func() {
			select {
			case <-storedReady:
				storedSeen.Store(true)
				cancelReq()
			case <-reqCtx.Done():
			}
		}()

		err := ctrl.SetNext(reqCtx, "Track B", "rtsp://example.test/b", nil, true,
			func(relayCtx context.Context, _ string, _ map[string]string) (string, func(), error) {
				go func() {
					<-relayCtx.Done()
					relay1CtxCanceled.Store(true)
				}()
				return "http://192.0.2.21:9001/track-b.m3u8", func() {
					relay1Stopped.Add(1)
				}, nil
			})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("SetNext canceled = %v, want context.Canceled", err)
		}
		if !storedSeen.Load() {
			t.Fatal("SetNext returned before fake renderer received SetNextAVTransportURI")
		}

		mu.Lock()
		gotNext := storedNext
		mu.Unlock()
		if gotNext != "http://192.0.2.21:9001/track-b.m3u8" {
			t.Fatalf("renderer stored NextURI = %q, want track-b", gotNext)
		}
		if relay1Stopped.Load() != 0 || relay1CtxCanceled.Load() {
			t.Fatalf("timed-out candidate relay was torn down: stopped=%d ctxCanceled=%v", relay1Stopped.Load(), relay1CtxCanceled.Load())
		}
		resp, err := http.Get(relay1Srv.URL)
		if err != nil {
			t.Fatalf("GET relay1 after timeout: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "track-b-bytes" {
			t.Fatalf("relay1 status=%d body=%q, want 200 track-b-bytes", resp.StatusCode, string(body))
		}

		// Superseding SetNext succeeds while renderer is still on castURI:
		// the timed-out relay1 must be cleanly closed and relay2 stays open.
		withholdOn.Store(false)
		var relay2Stopped atomic.Int32
		if err := ctrl.SetNext(t.Context(), "Track C", "rtsp://example.test/c", nil, true,
			func(_ context.Context, _ string, _ map[string]string) (string, func(), error) {
				return "http://192.0.2.21:9001/track-c.m3u8", func() {
					relay2Stopped.Add(1)
				}, nil
			}); err != nil {
			t.Fatalf("superseding SetNext: %v", err)
		}
		if got := relay1Stopped.Load(); got != 1 {
			t.Fatalf("superseded timed-out relay closed %d time(s), want 1", got)
		}
		if got := relay2Stopped.Load(); got != 0 {
			t.Fatalf("active superseding relay closed %d time(s), want 0", got)
		}

		// Stopping the session closes relay2 cleanly.
		if err := ctrl.Stop(t.Context()); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if got := relay2Stopped.Load(); got != 1 {
			t.Fatalf("superseding relay closed %d time(s) after Stop, want 1", got)
		}
	})

	t.Run("explicit SOAP fault closes candidate immediately", func(t *testing.T) {
		const castURI = "http://192.0.2.22:9000/cast.m3u8"
		renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
			switch action {
			case "SetNextAVTransportURI":
				writeSOAPFault(w, 701, "Transition not available")
			case "GetPositionInfo":
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetPositionInfoResponse",
					"<TrackDuration>00:02:00</TrackDuration><RelTime>00:00:10</RelTime>"+
						soapArgument("TrackURI", castURI)))
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		t.Cleanup(renderer.Close)

		ctrl := NewController(nil)
		ctrl.SetPollInterval(time.Hour)
		t.Cleanup(ctrl.Close)
		dev := Device{ID: "uuid:preload-reject-soap", AVTransportURL: renderer.URL}
		if err := ctrl.Cast(t.Context(), dev, "Track A", castURI, nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}

		var stopped atomic.Int32
		err := ctrl.SetNext(t.Context(), "Rejected", "rtsp://example.test/rej", nil, true,
			func(_ context.Context, _ string, _ map[string]string) (string, func(), error) {
				return "http://192.0.2.22:9001/rej.m3u8", func() { stopped.Add(1) }, nil
			})
		if err == nil {
			t.Fatal("SetNext (soap_fault) unexpectedly succeeded")
		}
		if got := stopped.Load(); got != 1 {
			t.Fatalf("SOAP-fault rejected candidate relay closed %d time(s), want 1", got)
		}
		if queued := roundNewQueuedURI(t, ctrl); queued != "" {
			t.Fatalf("queued URI after SOAP-fault rejection = %q, want empty", queued)
		}
	})

	t.Run("plain HTTP 500 without SOAP fault retains candidate relay", func(t *testing.T) {
		const castURI = "http://192.0.2.22:9000/cast-http500.m3u8"
		renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
			switch action {
			case "SetNextAVTransportURI":
				http.Error(w, "internal error after side effect", http.StatusInternalServerError)
			case "GetPositionInfo":
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetPositionInfoResponse",
					"<TrackDuration>00:02:00</TrackDuration><RelTime>00:00:10</RelTime>"+
						soapArgument("TrackURI", castURI)))
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		t.Cleanup(renderer.Close)

		ctrl := NewController(nil)
		ctrl.SetPollInterval(time.Hour)
		t.Cleanup(ctrl.Close)
		dev := Device{ID: "uuid:preload-http500", AVTransportURL: renderer.URL}
		if err := ctrl.Cast(t.Context(), dev, "Track A", castURI, nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}

		var stopped atomic.Int32
		err := ctrl.SetNext(t.Context(), "Ambiguous500", "rtsp://example.test/http500", nil, true,
			func(_ context.Context, _ string, _ map[string]string) (string, func(), error) {
				return "http://192.0.2.22:9001/http500.m3u8", func() { stopped.Add(1) }, nil
			})
		if err == nil {
			t.Fatal("SetNext (http_500) unexpectedly succeeded")
		}
		if got := stopped.Load(); got != 0 {
			t.Fatalf("HTTP 500 candidate relay closed %d time(s), want 0 (ambiguous post-write error must retain relay)", got)
		}
		if err := ctrl.Stop(t.Context()); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if got := stopped.Load(); got != 1 {
			t.Fatalf("HTTP 500 candidate relay closed %d time(s) after Stop, want 1", got)
		}
	})

	t.Run("redirect dial failure after POST retains candidate relay", func(t *testing.T) {
		const castURI = "http://192.0.2.22:9000/cast-redir.m3u8"
		// Bind and immediately close a loopback listener so the redirect hop
		// reliably hits a dial error after hop 1 already received the POST.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		deadAddr := ln.Addr().String()
		_ = ln.Close()

		var postReceived atomic.Bool
		renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
			switch action {
			case "SetNextAVTransportURI":
				_, _ = io.ReadAll(r.Body)
				postReceived.Store(true)
				http.Redirect(w, r, "http://"+deadAddr+"/after-side-effect", http.StatusTemporaryRedirect)
			case "GetPositionInfo":
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetPositionInfoResponse",
					"<TrackDuration>00:02:00</TrackDuration><RelTime>00:00:10</RelTime>"+
						soapArgument("TrackURI", castURI)))
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		t.Cleanup(renderer.Close)

		ctrl := NewController(nil)
		ctrl.SetPollInterval(time.Hour)
		t.Cleanup(ctrl.Close)
		dev := Device{
			ID:             "uuid:preload-redir-dial",
			AVTransportURL: renderer.URL,
		}
		if err := ctrl.Cast(t.Context(), dev, "Track A", castURI, nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}

		var stopped atomic.Int32
		err = ctrl.SetNext(t.Context(), "Redirected", "rtsp://example.test/redir", nil, true,
			func(_ context.Context, _ string, _ map[string]string) (string, func(), error) {
				return "http://192.0.2.22:9001/redir.m3u8", func() { stopped.Add(1) }, nil
			})
		if err == nil {
			t.Fatal("SetNext (redirect failure) unexpectedly succeeded")
		}
		if !postReceived.Load() {
			t.Fatal("hop 1 never received POST SetNextAVTransportURI")
		}
		if got := stopped.Load(); got != 0 {
			t.Fatalf("post-redirect candidate relay closed %d time(s), want 0", got)
		}
		if err := ctrl.Stop(t.Context()); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if got := stopped.Load(); got != 1 {
			t.Fatalf("post-redirect candidate relay closed %d time(s) after Stop, want 1", got)
		}
	})

	t.Run("pre-write dial failure closes candidate immediately", func(t *testing.T) {
		const castURI = "http://192.0.2.22:9000/cast-prewrite.m3u8"
		renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Prevent HTTP/1.1 keep-alive pooling so closing the server forces
			// SetNext to perform a fresh TCP dial that fails before any write.
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusNoContent)
		}))
		devURL := renderer.URL

		ctrl := NewController(nil)
		ctrl.SetPollInterval(time.Hour)
		t.Cleanup(ctrl.Close)
		dev := Device{ID: "uuid:preload-prewrite-dial", AVTransportURL: devURL}
		if err := ctrl.Cast(t.Context(), dev, "Track A", castURI, nil, false, nil); err != nil {
			renderer.Close()
			t.Fatalf("Cast: %v", err)
		}
		// Shut down the renderer before SetNext so the initial dial fails
		// before any request headers are written.
		renderer.Close()

		var stopped atomic.Int32
		err := ctrl.SetNext(t.Context(), "Unreachable", "rtsp://example.test/dead", nil, true,
			func(_ context.Context, _ string, _ map[string]string) (string, func(), error) {
				return "http://192.0.2.22:9001/dead.m3u8", func() { stopped.Add(1) }, nil
			})
		if err == nil {
			t.Fatal("SetNext against closed listener unexpectedly succeeded")
		}
		if got := stopped.Load(); got != 1 {
			t.Fatalf("pre-write dial failure candidate relay closed %d time(s), want 1", got)
		}
	})

	t.Run("repeated timeouts hit ErrPreloadQueueFull without killing earlier relays", func(t *testing.T) {
		const castURI = "http://192.0.2.23:9000/cast.m3u8"
		release := make(chan struct{})
		reached := make(chan struct{}, 1)
		var setNextCalls atomic.Int32
		renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
			switch action {
			case "SetNextAVTransportURI":
				setNextCalls.Add(1)
				select {
				case reached <- struct{}{}:
				default:
				}
				select {
				case <-release:
				case <-r.Context().Done():
				}
			case "GetPositionInfo":
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetPositionInfoResponse",
					"<TrackDuration>00:02:00</TrackDuration><RelTime>00:00:05</RelTime>"+
						soapArgument("TrackURI", castURI)))
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		t.Cleanup(func() {
			close(release)
			renderer.Close()
		})

		ctrl := NewController(nil)
		ctrl.SetPollInterval(time.Hour)
		t.Cleanup(ctrl.Close)
		dev := Device{ID: "uuid:preload-repeat-timeout", AVTransportURL: renderer.URL}
		if err := ctrl.Cast(t.Context(), dev, "Track A", castURI, nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}

		const totalAttempts = maxRetainedRelays + 4
		stops := make([]atomic.Int32, totalAttempts)
		for i := 0; i < totalAttempts; i++ {
			idx := i
			// Drain any stale signal before this attempt.
			select {
			case <-reached:
			default:
			}
			safetyCtx, cancelSafety := context.WithTimeout(t.Context(), 5*time.Second)
			reqCtx, cancelReq := context.WithCancel(safetyCtx)
			go func() {
				select {
				case <-reached:
					cancelReq()
				case <-reqCtx.Done():
				}
			}()
			beforeCalls := setNextCalls.Load()
			err := ctrl.SetNext(reqCtx, fmt.Sprintf("Next %d", i), fmt.Sprintf("rtsp://example.test/n%d", i), nil, true,
				func(_ context.Context, _ string, _ map[string]string) (string, func(), error) {
					return fmt.Sprintf("http://192.0.2.23:9001/n%d.m3u8", idx), func() {
						stops[idx].Add(1)
					}, nil
				})
			cancelReq()
			cancelSafety()
			if i <= maxRetainedRelays {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("attempt %d: SetNext = %v, want context.Canceled", i, err)
				}
				if stops[idx].Load() != 0 {
					t.Fatalf("attempt %d: timed-out relay closed prematurely", i)
				}
			} else {
				if !errors.Is(err, ErrPreloadQueueFull) {
					t.Fatalf("attempt %d: SetNext = %v, want ErrPreloadQueueFull", i, err)
				}
				if setNextCalls.Load() != beforeCalls {
					t.Fatalf("attempt %d: SetNextAVTransportURI was called despite full retention cap", i)
				}
				if stops[idx].Load() != 1 {
					t.Fatalf("attempt %d: rejected candidate closed %d time(s), want 1", i, stops[idx].Load())
				}
			}
			// None of the earlier timed-out relays (0..min(i, maxRetainedRelays)) may be killed!
			limit := min(i, maxRetainedRelays)
			for j := 0; j <= limit; j++ {
				if stops[j].Load() != 0 {
					t.Fatalf("after attempt %d: earlier relay %d was killed while TV may still need it", i, j)
				}
			}
		}

		ctrl.Close()
		for i := 0; i < totalAttempts; i++ {
			if got := stops[i].Load(); got != 1 {
				t.Fatalf("relay %d closed %d time(s) after Close, want 1", i, got)
			}
		}
	})

	t.Run("at retention cap timed-out preload preserves confirmed previous relay and rejects next preload", func(t *testing.T) {
		const (
			host    = "192.0.2.25:9001"
			castURI = "http://192.0.2.25:9000/cast.m3u8"
		)
		var (
			failPos    atomic.Bool
			withhold   atomic.Bool
			release    = make(chan struct{})
			reached    = make(chan struct{}, 1)
			trackURI   atomic.Value
			setNextCnt atomic.Int32
		)
		trackURI.Store(castURI)

		renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
			switch action {
			case "SetNextAVTransportURI":
				setNextCnt.Add(1)
				if withhold.Load() {
					select {
					case reached <- struct{}{}:
					default:
					}
					select {
					case <-release:
					case <-r.Context().Done():
					}
					return
				}
				w.WriteHeader(http.StatusNoContent)
			case "GetPositionInfo":
				if failPos.Load() {
					writeSOAPFault(w, 701, "Transition not available")
					return
				}
				cur, _ := trackURI.Load().(string)
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetPositionInfoResponse",
					"<TrackDuration>00:02:00</TrackDuration><RelTime>00:00:10</RelTime>"+
						soapArgument("TrackURI", cur)))
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		t.Cleanup(func() {
			close(release)
			renderer.Close()
		})

		ctrl := NewController(nil)
		ctrl.SetPollInterval(time.Hour)
		t.Cleanup(ctrl.Close)
		dev := Device{ID: "uuid:preload-cap-timeout", AVTransportURL: renderer.URL}
		if err := ctrl.Cast(t.Context(), dev, "Track A", castURI, nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}

		// Fill retainedRelays to maxRetainedRelays while GetPositionInfo faults,
		// leaving confirmed relay B in nextRelay.
		failPos.Store(true)
		var relayBStops atomic.Int32
		var relayBURI string
		for i := 0; roundNewRetainedCount(t, ctrl) < maxRetainedRelays; i++ {
			name := fmt.Sprintf("fill%d", i)
			if i == maxRetainedRelays {
				relayBURI = "http://" + host + "/track-b.m3u8"
				if err := ctrl.SetNext(t.Context(), "Track B", "rtsp://example.test/b", nil, true,
					func(context.Context, string, map[string]string) (string, func(), error) {
						return relayBURI, func() { relayBStops.Add(1) }, nil
					}); err != nil {
					t.Fatalf("SetNext B: %v", err)
				}
			} else {
				roundNewQueueRelays(t, ctrl, host, name)
			}
		}
		if relayBURI == "" {
			// Ensure B is installed as the confirmed nextRelay at cap.
			failPos.Store(false)
			relayBURI = "http://" + host + "/track-b.m3u8"
			if err := ctrl.SetNext(t.Context(), "Track B", "rtsp://example.test/b", nil, true,
				func(context.Context, string, map[string]string) (string, func(), error) {
					return relayBURI, func() { relayBStops.Add(1) }, nil
				}); err != nil {
				t.Fatalf("SetNext B: %v", err)
			}
		}

		// Preflight reports Track A playing, then SetNext(C) hangs/cancels.
		failPos.Store(false)
		trackURI.Store(castURI)
		withhold.Store(true)
		var relayCStops atomic.Int32
		safetyCtx, cancelSafety := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancelSafety()
		reqCtx, cancelReq := context.WithCancel(safetyCtx)
		defer cancelReq()
		go func() {
			select {
			case <-reached:
				cancelReq()
			case <-reqCtx.Done():
			}
		}()
		err := ctrl.SetNext(reqCtx, "Track C", "rtsp://example.test/c", nil, true,
			func(context.Context, string, map[string]string) (string, func(), error) {
				return "http://" + host + "/track-c.m3u8", func() { relayCStops.Add(1) }, nil
			})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("SetNext C = %v, want context.Canceled", err)
		}
		if relayBStops.Load() != 0 {
			t.Fatalf("confirmed previous relay B closed %d time(s) on C timeout, want 0", relayBStops.Load())
		}
		if relayCStops.Load() != 0 {
			t.Fatalf("timed-out candidate relay C closed %d time(s), want 0", relayCStops.Load())
		}

		// A further SetNext(D) must be rejected with ErrPreloadQueueFull BEFORE
		// touching the renderer, keeping both B and C alive.
		beforeD := setNextCnt.Load()
		var relayDStops atomic.Int32
		err = ctrl.SetNext(t.Context(), "Track D", "rtsp://example.test/d", nil, true,
			func(context.Context, string, map[string]string) (string, func(), error) {
				return "http://" + host + "/track-d.m3u8", func() { relayDStops.Add(1) }, nil
			})
		if !errors.Is(err, ErrPreloadQueueFull) {
			t.Fatalf("SetNext D = %v, want ErrPreloadQueueFull", err)
		}
		if setNextCnt.Load() != beforeD {
			t.Fatal("SetNextAVTransportURI was sent for D despite full retention + ambiguous previous relay")
		}
		if relayDStops.Load() != 1 || relayBStops.Load() != 0 || relayCStops.Load() != 0 {
			t.Fatalf("stops after rejected D: B=%d C=%d D=%d, want 0 0 1",
				relayBStops.Load(), relayCStops.Load(), relayDStops.Load())
		}

		// Renderer advances to B: B is promoted (freeing retained relays) while
		// C remains alive until replaced or closed.
		withhold.Store(false)
		trackURI.Store(relayBURI)
		var relayEStops atomic.Int32
		if err := ctrl.SetNext(t.Context(), "Track E", "rtsp://example.test/e", nil, true,
			func(context.Context, string, map[string]string) (string, func(), error) {
				return "http://" + host + "/track-e.m3u8", func() { relayEStops.Add(1) }, nil
			}); err != nil {
			t.Fatalf("SetNext E after advancing to B: %v", err)
		}
		if roundNewRetainedCount(t, ctrl) != 0 {
			t.Fatalf("retained relays after advancing to B = %d, want 0", roundNewRetainedCount(t, ctrl))
		}
		if relayBStops.Load() != 0 || relayEStops.Load() != 0 {
			t.Fatalf("active relays closed prematurely: B=%d E=%d", relayBStops.Load(), relayEStops.Load())
		}

		ctrl.Close()
		if relayBStops.Load() != 1 || relayCStops.Load() != 1 || relayEStops.Load() != 1 {
			t.Fatalf("stops after Close: B=%d C=%d E=%d, want 1 1 1",
				relayBStops.Load(), relayCStops.Load(), relayEStops.Load())
		}
	})
}

func TestControllerMonitorPollsPositionAndPromotesQueuedRelay(t *testing.T) {
	const (
		uriA = "http://192.0.2.24:9000/track-a.m3u8"
		uriB = "http://192.0.2.24:9001/track-b.m3u8"
	)
	var (
		mu       sync.Mutex
		curURI   = uriA
		curDur   = "00:02:00"
		curRel   = "00:00:15"
		mediaDur = "00:10:00"
	)
	renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
		switch action {
		case "GetTransportInfo":
			writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetTransportInfoResponse",
				"<CurrentTransportState>PLAYING</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"))
		case "GetPositionInfo":
			mu.Lock()
			u, d, rel := curURI, curDur, curRel
			mu.Unlock()
			writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetPositionInfoResponse",
				soapArgument("TrackDuration", d)+soapArgument("RelTime", rel)+soapArgument("TrackURI", u)))
		case "GetMediaInfo":
			mu.Lock()
			u, md := curURI, mediaDur
			mu.Unlock()
			writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetMediaInfoResponse",
				soapArgument("MediaDuration", md)+soapArgument("CurrentURI", u)))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(renderer.Close)

	ctrl := NewController(nil)
	ctrl.SetPollInterval(15 * time.Millisecond)
	t.Cleanup(ctrl.Close)

	updates := make(chan PositionInfo, 16)
	ctrl.SetOnPositionUpdate(func(_ uint64, pos PositionInfo) {
		select {
		case updates <- pos:
		default:
		}
	})

	var relayAStopped, relayBStopped atomic.Int32
	dev := Device{ID: "uuid:monitor-pos", AVTransportURL: renderer.URL}
	if err := ctrl.Cast(t.Context(), dev, "A", "rtsp://example.test/a", nil, true,
		func(_ context.Context, _ string, _ map[string]string) (string, func(), error) {
			return uriA, func() { relayAStopped.Add(1) }, nil
		}); err != nil {
		t.Fatalf("Cast: %v", err)
	}
	if err := ctrl.SetNext(t.Context(), "B", "rtsp://example.test/b", nil, true,
		func(_ context.Context, _ string, _ map[string]string) (string, func(), error) {
			return uriB, func() { relayBStopped.Add(1) }, nil
		}); err != nil {
		t.Fatalf("SetNext: %v", err)
	}

	// Advance renderer to Track B with TrackDuration omitted in GetPositionInfo
	// so GetMediaInfo supplies MediaDuration and monitor promotes relay B.
	mu.Lock()
	curURI = uriB
	curDur = "00:00:00"
	curRel = "00:01:00"
	mu.Unlock()

	deadline := time.After(2 * time.Second)
	for {
		select {
		case pos := <-updates:
			if pos.TrackURI == uriB && pos.TrackDuration == 10*time.Minute && pos.RelTime == time.Minute {
				if relayAStopped.Load() != 1 {
					t.Fatalf("relay A closed %d time(s) after monitor promoted relay B, want 1", relayAStopped.Load())
				}
				if relayBStopped.Load() != 0 {
					t.Fatalf("relay B closed %d time(s) while playing, want 0", relayBStopped.Load())
				}
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for monitor position update on Track B")
		}
	}
}

func TestControllerMonitorRetriesGetMediaInfoAndFallsBackOnPositionFault(t *testing.T) {
	t.Run("retries GetMediaInfo across polls when Track B duration initially fails or is zero", func(t *testing.T) {
		const (
			uriA = "http://192.0.2.26:9000/track-a.m3u8"
			uriB = "http://192.0.2.26:9001/track-b.m3u8"
		)
		var (
			mu             sync.Mutex
			curURI         = uriA
			curDur         = "00:02:00"
			mediaInfoCalls int
		)
		renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
			switch action {
			case "GetTransportInfo":
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetTransportInfoResponse",
					"<CurrentTransportState>PLAYING</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"))
			case "GetPositionInfo":
				mu.Lock()
				u, d := curURI, curDur
				mu.Unlock()
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetPositionInfoResponse",
					soapArgument("TrackDuration", d)+"<RelTime>00:00:05</RelTime>"+soapArgument("TrackURI", u)))
			case "GetMediaInfo":
				mu.Lock()
				u := curURI
				var call int
				if u == uriB {
					mediaInfoCalls++
					call = mediaInfoCalls
				}
				mu.Unlock()
				if u == uriB && call == 1 {
					writeSOAPFault(w, 701, "Transition not available")
					return
				}
				md := "00:00:00"
				if u == uriB && call >= 3 {
					md = "00:10:00"
				}
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetMediaInfoResponse",
					soapArgument("MediaDuration", md)+soapArgument("CurrentURI", u)))
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		t.Cleanup(renderer.Close)

		ctrl := NewController(nil)
		ctrl.SetPollInterval(15 * time.Millisecond)
		t.Cleanup(ctrl.Close)

		updates := make(chan PositionInfo, 32)
		ctrl.SetOnPositionUpdate(func(_ uint64, pos PositionInfo) {
			select {
			case updates <- pos:
			default:
			}
		})

		dev := Device{ID: "uuid:monitor-retry-media", AVTransportURL: renderer.URL}
		if err := ctrl.Cast(t.Context(), dev, "A", uriA, nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		if err := ctrl.SetNext(t.Context(), "B", "rtsp://example.test/b", nil, true,
			func(context.Context, string, map[string]string) (string, func(), error) {
				return uriB, func() {}, nil
			}); err != nil {
			t.Fatalf("SetNext: %v", err)
		}

		// Switch to Track B with zero TrackDuration; first GetMediaInfo fails,
		// second returns 0, third returns 00:10:00.
		mu.Lock()
		curURI = uriB
		curDur = "00:00:00"
		mu.Unlock()

		deadline := time.After(2 * time.Second)
		for {
			select {
			case pos := <-updates:
				if pos.TrackURI == uriB && pos.TrackDuration == 10*time.Minute {
					return
				}
			case <-deadline:
				t.Fatal("timed out waiting for retried GetMediaInfo duration recovery on Track B")
			}
		}
	})

	t.Run("falls back to GetMediaInfo when GetPositionInfo faults", func(t *testing.T) {
		const (
			uriA = "http://192.0.2.27:9000/track-a.m3u8"
			uriB = "http://192.0.2.27:9001/track-b.m3u8"
		)
		var (
			mu     sync.Mutex
			curURI = uriA
		)
		renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
			switch action {
			case "GetTransportInfo":
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetTransportInfoResponse",
					"<CurrentTransportState>PLAYING</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"))
			case "GetPositionInfo":
				writeSOAPFault(w, 501, "Action Failed")
			case "GetMediaInfo":
				mu.Lock()
				u := curURI
				mu.Unlock()
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetMediaInfoResponse",
					"<MediaDuration>00:08:00</MediaDuration>"+soapArgument("CurrentURI", u)))
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		t.Cleanup(renderer.Close)

		ctrl := NewController(nil)
		ctrl.SetPollInterval(15 * time.Millisecond)
		t.Cleanup(ctrl.Close)

		updates := make(chan PositionInfo, 32)
		ctrl.SetOnPositionUpdate(func(_ uint64, pos PositionInfo) {
			select {
			case updates <- pos:
			default:
			}
		})

		var relayAStopped atomic.Int32
		dev := Device{ID: "uuid:monitor-pos-fault", AVTransportURL: renderer.URL}
		if err := ctrl.Cast(t.Context(), dev, "A", "rtsp://example.test/a", nil, true,
			func(context.Context, string, map[string]string) (string, func(), error) {
				return uriA, func() { relayAStopped.Add(1) }, nil
			}); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		if err := ctrl.SetNext(t.Context(), "B", "rtsp://example.test/b", nil, true,
			func(context.Context, string, map[string]string) (string, func(), error) {
				return uriB, func() {}, nil
			}); err != nil {
			t.Fatalf("SetNext: %v", err)
		}

		mu.Lock()
		curURI = uriB
		mu.Unlock()

		deadline := time.After(2 * time.Second)
		for {
			select {
			case pos := <-updates:
				if pos.TrackURI == uriB && pos.TrackDuration == 8*time.Minute && pos.RelTime == 0 {
					if !pos.PositionUnknown {
						t.Fatal("GetMediaInfo fallback on GetPositionInfo fault must set PositionUnknown=true")
					}
					if relayAStopped.Load() != 1 {
						t.Fatalf("relay A closed %d time(s) after GetMediaInfo fallback promoted B, want 1", relayAStopped.Load())
					}
					return
				}
			case <-deadline:
				t.Fatal("timed out waiting for GetMediaInfo fallback on GetPositionInfo fault")
			}
		}
	})

	t.Run("does not attach Track A RelTime or TrackDuration to Track B when only GetMediaInfo identifies B", func(t *testing.T) {
		const (
			uriA = "http://192.0.2.28:9000/track-a.m3u8"
			uriB = "http://192.0.2.28:9001/track-b.m3u8"
		)
		var (
			mu              sync.Mutex
			mediaURI        = uriB
			mediaDur        = "00:00:00"
			posURI          = ""
			posDur          = "00:02:00"
			posRel          = "00:01:30"
			blankMediaCalls atomic.Int32
			blankPollDone   = make(chan struct{}, 1)
		)
		renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
			switch action {
			case "GetTransportInfo":
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetTransportInfoResponse",
					"<CurrentTransportState>PLAYING</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"))
			case "GetPositionInfo":
				mu.Lock()
				u, d, rel := posURI, posDur, posRel
				mu.Unlock()
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetPositionInfoResponse",
					soapArgument("TrackDuration", d)+soapArgument("RelTime", rel)+soapArgument("TrackURI", u)))
			case "GetMediaInfo":
				mu.Lock()
				u, md := mediaURI, mediaDur
				mu.Unlock()
				if u == "" && blankMediaCalls.Add(1) >= 2 {
					select {
					case blankPollDone <- struct{}{}:
					default:
					}
				}
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetMediaInfoResponse",
					soapArgument("MediaDuration", md)+soapArgument("CurrentURI", u)))
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		t.Cleanup(renderer.Close)

		ctrl := NewController(nil)
		ctrl.SetPollInterval(15 * time.Millisecond)
		t.Cleanup(ctrl.Close)

		var (
			violationMu    sync.Mutex
			firstViolation string
			allow4mDur     atomic.Bool
		)
		recordViolation := func(msg string) {
			violationMu.Lock()
			if firstViolation == "" {
				firstViolation = msg
			}
			violationMu.Unlock()
		}
		checkViolation := func() {
			t.Helper()
			violationMu.Lock()
			msg := firstViolation
			violationMu.Unlock()
			if msg != "" {
				t.Fatal(msg)
			}
		}

		updates := make(chan PositionInfo, 32)
		ctrl.SetOnPositionUpdate(func(_ uint64, pos PositionInfo) {
			// Record any stale Track A timing directly in the callback before
			// the nonblocking channel send so a full buffer cannot hide a regression.
			if pos.RelTime != 0 {
				recordViolation(fmt.Sprintf("URI-less Track B poll leaked stale RelTime: %+v", pos))
			} else if pos.TrackDuration != 0 && (!allow4mDur.Load() || pos.TrackDuration != 4*time.Minute) {
				recordViolation(fmt.Sprintf("URI-less Track B poll leaked unexpected TrackDuration: %+v", pos))
			} else if !pos.PositionUnknown {
				recordViolation(fmt.Sprintf("URI-less Track B poll missing PositionUnknown: %+v", pos))
			}
			select {
			case updates <- pos:
			default:
			}
		})

		dev := Device{ID: "uuid:monitor-stale-timing", AVTransportURL: renderer.URL}
		if err := ctrl.Cast(t.Context(), dev, "A", uriA, nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}

		// Verify BOTH the first and subsequent URI-less polls for Track B
		// continue to reject Track A's stale RelTime/TrackDuration and mark
		// PositionUnknown=true, including after GetMediaInfo also omits its URI.
		deadline := time.After(3 * time.Second)
		seenB := 0
		for seenB < 2 {
			checkViolation()
			select {
			case pos := <-updates:
				checkViolation()
				if pos.TrackURI == uriB {
					seenB++
				}
			case <-deadline:
				checkViolation()
				t.Fatalf("timed out waiting for 2 Track B URI-less updates from GetMediaInfo (saw %d)", seenB)
			}
		}

		// Phase 2: Drop GetMediaInfo's CurrentURI as well (with MediaDuration=0).
		// Wait deterministically for at least two completed blank-URI GetMediaInfo
		// polls, then switch MediaDuration to 4m (still blank URI) and assert the
		// completed poll reports 4m with RelTime=0 and PositionUnknown=true rather
		// than leaking Track A's 2m / 1m30s.
		mu.Lock()
		mediaURI = ""
		mediaDur = "00:00:00"
		mu.Unlock()
		for {
			checkViolation()
			select {
			case <-updates:
				checkViolation()
			case <-blankPollDone:
				checkViolation()
				goto checkBlankDuration
			case <-deadline:
				checkViolation()
				t.Fatalf("timed out waiting for blank-URI GetMediaInfo polls (count=%d)", blankMediaCalls.Load())
			}
		}

	checkBlankDuration:
		allow4mDur.Store(true)
		mu.Lock()
		mediaDur = "00:04:00"
		mu.Unlock()
		for {
			checkViolation()
			select {
			case pos := <-updates:
				checkViolation()
				if pos.TrackDuration == 4*time.Minute {
					checkViolation()
					return
				}
			case <-deadline:
				checkViolation()
				t.Fatal("timed out waiting for blank-URI GetMediaInfo 4m duration update")
			}
		}
	})
}

func TestControllerSeekRejectsStaleTrackWaitingOnGate(t *testing.T) {
	const (
		uriA = "http://192.0.2.30:9000/track-a.m3u8"
		uriB = "http://192.0.2.30:9001/track-b.m3u8"
	)
	var (
		mu          sync.Mutex
		curURI      = uriA
		holdPoll    atomic.Bool
		pollEntered = make(chan struct{}, 1)
		pollRelease = make(chan struct{})
		releaseOnce sync.Once
		seekCalls   atomic.Int32
	)
	unlockPoll := func() { releaseOnce.Do(func() { close(pollRelease) }) }
	t.Cleanup(unlockPoll)

	renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
		switch action {
		case "GetTransportInfo":
			writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetTransportInfoResponse",
				"<CurrentTransportState>PLAYING</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"))
		case "GetPositionInfo":
			if holdPoll.CompareAndSwap(true, false) {
				select {
				case pollEntered <- struct{}{}:
				default:
				}
				select {
				case <-pollRelease:
				case <-r.Context().Done():
				}
			}
			mu.Lock()
			u := curURI
			mu.Unlock()
			writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetPositionInfoResponse",
				"<TrackDuration>00:10:00</TrackDuration><RelTime>00:00:05</RelTime>"+soapArgument("TrackURI", u)))
		case "Seek":
			seekCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(renderer.Close)

	ctrl := NewController(nil)
	ctrl.SetPollInterval(15 * time.Millisecond)
	t.Cleanup(ctrl.Close)

	dev := Device{ID: "uuid:seek-stale-track", AVTransportURL: renderer.URL}
	if err := ctrl.Cast(t.Context(), dev, "A", uriA, nil, false, nil); err != nil {
		t.Fatalf("Cast: %v", err)
	}
	castID := ctrl.ActiveCastID()

	// Renderer switches to Track B and pauses the next monitor poll while it
	// holds the controller command gate.
	mu.Lock()
	curURI = uriB
	mu.Unlock()
	holdPoll.Store(true)

	select {
	case <-pollEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for monitor poll to hold command gate")
	}

	// Launch a Seek bound to Track A while the monitor holds the command gate.
	seekErrCh := make(chan error, 1)
	go func() {
		ctx := WithExpectedCastID(t.Context(), castID)
		ctx = WithExpectedTrackURI(ctx, uriA)
		seekErrCh <- ctrl.Seek(ctx, 45*time.Second)
	}()

	// Give the Seek goroutine a brief moment to block on c.gate, then let the
	// monitor finish recording Track B and release the gate.
	time.Sleep(30 * time.Millisecond)
	unlockPoll()

	select {
	case err := <-seekErrCh:
		if !errors.Is(err, ErrStaleTrack) {
			t.Fatalf("Seek for Track A after monitor observed Track B = %v, want ErrStaleTrack", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stale-track Seek to return")
	}
	if got := seekCalls.Load(); got != 0 {
		t.Fatalf("renderer received %d Seek call(s) on Track B, want 0", got)
	}
}

func TestNormalizeAndSameMediaURI(t *testing.T) {
	sameCases := [][2]string{
		{"http://192.168.1.10:80/stream/%7Euser/a.m3u8", "HTTP://192.168.1.10/stream/~user/a.m3u8"},
		{"https://Media.Example.COM:443/live/%61%62.m3u8", "https://media.example.com/live/ab.m3u8"},
		{"http://[::1]:80/video.mp4", "http://[::1]/video.mp4"},
		{"http://192.168.1.10/a%2fb", "http://192.168.1.10/a%2Fb"},
		{"http://192.168.1.10", "http://192.168.1.10/"},
		{"  http://192.168.1.10:80/p?k=%7ev  ", "http://192.168.1.10/p?k=~v"},
	}
	for _, tc := range sameCases {
		if !SameMediaURI(tc[0], tc[1]) {
			t.Errorf("SameMediaURI(%q, %q) = false, want true (norm=%q vs %q)",
				tc[0], tc[1], NormalizeMediaURI(tc[0]), NormalizeMediaURI(tc[1]))
		}
	}

	diffCases := [][2]string{
		{"http://192.168.1.10:8080/live/a.m3u8", "http://192.168.1.10/live/a.m3u8"},
		{"http://192.168.1.10/a%2Fb", "http://192.168.1.10/a/b"},
		{"http://192.168.1.10/a%3Fb", "http://192.168.1.10/a?b"},
		{"http://192.168.1.10/a%23b", "http://192.168.1.10/a#b"},
		{"http://192.168.1.10/p?x=1&y=2", "http://192.168.1.10/p?x=1&y=3"},
		{"http://192.168.1.10/dir/a", "http://192.168.1.10/dir/a/"},
		{"", ""},
	}
	for _, tc := range diffCases {
		if SameMediaURI(tc[0], tc[1]) {
			t.Errorf("SameMediaURI(%q, %q) = true, want false (norm=%q)",
				tc[0], tc[1], NormalizeMediaURI(tc[0]))
		}
	}
}

func TestControllerEquivalentURISpellingPromotesRelayAndAdvancesEpoch(t *testing.T) {
	const (
		uriA         = "http://192.0.2.29:80/track-~a.m3u8"
		uriB         = "http://192.0.2.29:80/track-~b.m3u8"
		uriBRenderer = "HTTP://192.0.2.29/track-%7Eb.m3u8"
	)
	var (
		mu     sync.Mutex
		curURI = uriA
	)
	renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
		switch action {
		case "GetTransportInfo":
			writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetTransportInfoResponse",
				"<CurrentTransportState>PLAYING</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"))
		case "GetPositionInfo":
			mu.Lock()
			u := curURI
			mu.Unlock()
			writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetPositionInfoResponse",
				"<TrackDuration>00:05:00</TrackDuration><RelTime>00:00:20</RelTime>"+soapArgument("TrackURI", u)))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(renderer.Close)

	ctrl := NewController(nil)
	ctrl.SetPollInterval(15 * time.Millisecond)
	t.Cleanup(ctrl.Close)

	updates := make(chan PositionInfo, 32)
	ctrl.SetOnPositionUpdate(func(_ uint64, pos PositionInfo) {
		select {
		case updates <- pos:
		default:
		}
	})

	var relayAStopped, relayBStopped atomic.Int32
	dev := Device{ID: "uuid:equiv-uri-epoch", AVTransportURL: renderer.URL}
	if err := ctrl.Cast(t.Context(), dev, "A", "rtsp://example.test/a", nil, true,
		func(context.Context, string, map[string]string) (string, func(), error) {
			return uriA, func() { relayAStopped.Add(1) }, nil
		}); err != nil {
		t.Fatalf("Cast: %v", err)
	}
	epochAfterCast := ctrl.PositionEpoch()
	if epochAfterCast == 0 {
		t.Fatal("PositionEpoch after Cast = 0, want >= 1")
	}

	if err := ctrl.SetNext(t.Context(), "B", "rtsp://example.test/b", nil, true,
		func(context.Context, string, map[string]string) (string, func(), error) {
			return uriB, func() { relayBStopped.Add(1) }, nil
		}); err != nil {
		t.Fatalf("SetNext: %v", err)
	}
	epochAfterSetNext := ctrl.PositionEpoch()
	if epochAfterSetNext <= epochAfterCast {
		t.Fatalf("PositionEpoch after SetNext = %d, want > %d", epochAfterSetNext, epochAfterCast)
	}

	if err := ctrl.Seek(t.Context(), 30*time.Second); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	epochAfterSeek := ctrl.PositionEpoch()
	if epochAfterSeek <= epochAfterSetNext {
		t.Fatalf("PositionEpoch after Seek = %d, want > %d", epochAfterSeek, epochAfterSetNext)
	}

	mu.Lock()
	curURI = uriBRenderer
	mu.Unlock()

	deadline := time.After(2 * time.Second)
	for {
		select {
		case pos := <-updates:
			if SameMediaURI(pos.TrackURI, uriB) && pos.Epoch >= epochAfterSeek {
				if relayAStopped.Load() != 1 {
					t.Fatalf("relay A closed %d time(s) after equivalent-URI promotion, want 1", relayAStopped.Load())
				}
				if relayBStopped.Load() != 0 {
					t.Fatalf("relay B closed %d time(s) while playing, want 0", relayBStopped.Load())
				}
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for equivalent-URI relay promotion and post-seek Epoch")
		}
	}
}
