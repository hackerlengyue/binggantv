package player

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/source"
)

func makeMP4FtypPayload(size int) []byte {
	buf := make([]byte, size)
	for i := range buf {
		buf[i] = byte((i*31 + 7) & 0xff)
	}
	if size >= 16 {
		binary.BigEndian.PutUint32(buf[0:4], 16)
		copy(buf[4:8], "ftyp")
		copy(buf[8:12], "isom")
		binary.BigEndian.PutUint32(buf[12:16], 0x200)
	}
	return buf
}

func makeLiveMPEGTSPayload(packets int) []byte {
	out := make([]byte, packets*188)
	for i := range packets {
		out[i*188] = 0x47
		out[i*188+1] = 0x01
		out[i*188+3] = 0x10
	}
	return out
}

func TestZap1SingleUseExtensionlessHLSAndBinaryRangeZeroToOne(t *testing.T) {
	t.Run("extensionless single-use live and VOD HLS playlists succeed in 1 upstream GET on Range bytes=0-1", func(t *testing.T) {
		cases := []struct {
			name         string
			contentType  string
			playlist     string
			wantLiveness ManifestLiveness
		}{
			{
				name:         "live HLS with mpegurl content-type",
				contentType:  "application/vnd.apple.mpegurl",
				playlist:     "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:77\n#EXTINF:4.0,\nseg77.ts\n",
				wantLiveness: ManifestLivenessLive,
			},
			{
				name:         "finite VOD HLS with generic octet-stream content-type",
				contentType:  "application/octet-stream",
				playlist:     "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg0.ts\n#EXT-X-ENDLIST\n",
				wantLiveness: ManifestLivenessFinite,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var upstreamHits atomic.Int32
				var upstreamRange atomic.Value
				origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hit := upstreamHits.Add(1)
					upstreamRange.Store(r.Header.Get("Range"))
					if hit > 1 {
						http.Error(w, "single-use token already consumed", http.StatusGone)
						return
					}
					w.Header().Set("Content-Type", tc.contentType)
					if r.Header.Get("Range") == "bytes=0-1" {
						w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-1/%d", len(tc.playlist)))
						w.WriteHeader(http.StatusPartialContent)
						_, _ = io.WriteString(w, tc.playlist[:2])
						return
					}
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, tc.playlist)
				}))
				t.Cleanup(origin.Close)

				relay := NewRelayServer(false)
				defer relay.Close()

				upstreamURL := origin.URL + "/iptv/single-use-root?token=once"
				sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
					URL:                upstreamURL,
					DisableSystemProxy: true,
					HTTPClient:         origin.Client(),
				})
				if err != nil {
					t.Fatalf("StartNativeProxySession: %v", err)
				}
				defer sess.Stop()

				obsCh := make(chan NativeMediaObservation, 1)
				sess.SetNativeMediaObserver(upstreamURL, func(obs NativeMediaObservation) {
					obsCh <- obs
				})

				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Range", "bytes=0-1")
				resp, err := origin.Client().Do(req)
				if err != nil {
					t.Fatalf("proxy GET with Range bytes=0-1: %v", err)
				}
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()

				if resp.StatusCode != http.StatusOK {
					t.Fatalf("status = %d, want 200 OK; body=%q", resp.StatusCode, string(body))
				}
				if !strings.Contains(string(body), "#EXTM3U") || !strings.Contains(string(body), "/proxy/") {
					t.Fatalf("expected rewritten HLS playlist, got:\n%s", string(body))
				}
				if got := upstreamHits.Load(); got != 1 {
					t.Fatalf("upstream GET count = %d, want 1", got)
				}
				if gotRng, _ := upstreamRange.Load().(string); gotRng != "" {
					t.Fatalf("upstream received Range = %q, want empty (unranged single fetch)", gotRng)
				}

				select {
				case obs := <-obsCh:
					if obs.Liveness != tc.wantLiveness || obs.Rejected {
						t.Fatalf("observation = %+v, want Liveness=%v Rejected=false", obs, tc.wantLiveness)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for passive NativeMediaObservation")
				}
			})
		}
	})

	t.Run("extensionless finite binary VOD synthesizes 206 Partial Content from 1 unranged upstream GET", func(t *testing.T) {
		payload := makeMP4FtypPayload(4096)
		cases := []struct {
			name      string
			totalLen  int
			reqRange  string
			wantCode  int
			wantCR    string
			wantBytes []byte
		}{
			{
				name:      "4096-byte VOD with Range bytes=0-1",
				totalLen:  4096,
				reqRange:  "bytes=0-1",
				wantCode:  http.StatusPartialContent,
				wantCR:    "bytes 0-1/4096",
				wantBytes: payload[:2],
			},
			{
				name:      "4096-byte VOD with Range bytes=0-1023 exceeding 512-byte sniff prefix",
				totalLen:  4096,
				reqRange:  "bytes=0-1023",
				wantCode:  http.StatusPartialContent,
				wantCR:    "bytes 0-1023/4096",
				wantBytes: payload[:1024],
			},
			{
				name:      "1-byte tiny binary clamped on Range bytes=0-7",
				totalLen:  1,
				reqRange:  "bytes=0-7",
				wantCode:  http.StatusPartialContent,
				wantCR:    "bytes 0-0/1",
				wantBytes: payload[:1],
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var upstreamHits atomic.Int32
				origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					upstreamHits.Add(1)
					if r.Header.Get("Range") != "" {
						t.Errorf("expected unranged upstream GET, got Range=%q", r.Header.Get("Range"))
					}
					w.Header().Set("Content-Type", "video/mp4")
					w.Header().Set("Content-Length", strconv.Itoa(tc.totalLen))
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(payload[:tc.totalLen])
				}))
				t.Cleanup(origin.Close)

				relay := NewRelayServer(false)
				defer relay.Close()

				upstreamURL := origin.URL + "/vod/object-9912"
				sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
					URL:                upstreamURL,
					DisableSystemProxy: true,
					HTTPClient:         origin.Client(),
				})
				if err != nil {
					t.Fatalf("StartNativeProxySession: %v", err)
				}
				defer sess.Stop()

				obsCh := make(chan NativeMediaObservation, 1)
				sess.SetNativeMediaObserver(upstreamURL, func(obs NativeMediaObservation) {
					obsCh <- obs
				})

				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Range", tc.reqRange)
				resp, err := origin.Client().Do(req)
				if err != nil {
					t.Fatalf("proxy GET %s: %v", tc.reqRange, err)
				}
				gotBody, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()

				if resp.StatusCode != tc.wantCode {
					t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantCode)
				}
				if gotCR := resp.Header.Get("Content-Range"); gotCR != tc.wantCR {
					t.Fatalf("Content-Range = %q, want %q", gotCR, tc.wantCR)
				}
				if gotAR := resp.Header.Get("Accept-Ranges"); gotAR != "bytes" {
					t.Fatalf("Accept-Ranges = %q, want bytes", gotAR)
				}
				if resp.ContentLength != int64(len(tc.wantBytes)) {
					t.Fatalf("Content-Length = %d, want %d", resp.ContentLength, len(tc.wantBytes))
				}
				if !bytes.Equal(gotBody, tc.wantBytes) {
					t.Fatalf("response bytes mismatch: got %d bytes %x, want %d bytes %x", len(gotBody), gotBody, len(tc.wantBytes), tc.wantBytes)
				}
				if got := upstreamHits.Load(); got != 1 {
					t.Fatalf("upstream hits = %d, want 1", got)
				}

				select {
				case obs := <-obsCh:
					if obs.Liveness != ManifestLivenessFinite {
						t.Fatalf("passive classification = %+v, want ManifestLivenessFinite", obs)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for finite passive observation")
				}
			})
		}
	})

	t.Run("extensionless live raw MPEG-TS stream with unknown Content-Length streams 200 OK in 1 upstream GET", func(t *testing.T) {
		tsData := makeLiveMPEGTSPayload(4)
		var upstreamHits atomic.Int32
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if upstreamHits.Add(1) > 1 {
				http.Error(w, "single-use stream consumed", http.StatusGone)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				_, _ = w.Write(tsData[:188*2])
				fl.Flush()
				_, _ = w.Write(tsData[188*2:])
				fl.Flush()
				return
			}
			_, _ = w.Write(tsData)
		}))
		t.Cleanup(origin.Close)

		relay := NewRelayServer(false)
		defer relay.Close()

		upstreamURL := origin.URL + "/live/raw-channel-7"
		sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
			URL:                upstreamURL,
			DisableSystemProxy: true,
			HTTPClient:         origin.Client(),
		})
		if err != nil {
			t.Fatalf("StartNativeProxySession: %v", err)
		}
		defer sess.Stop()

		obsCh := make(chan NativeMediaObservation, 1)
		sess.SetNativeMediaObserver(upstreamURL, func(obs NativeMediaObservation) {
			obsCh <- obs
		})

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Range", "bytes=0-1")
		resp, err := origin.Client().Do(req)
		if err != nil {
			t.Fatalf("proxy GET: %v", err)
		}
		gotBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 OK", resp.StatusCode)
		}
		if !bytes.Equal(gotBody, tsData) {
			t.Fatalf("body length = %d, want %d", len(gotBody), len(tsData))
		}
		if got := upstreamHits.Load(); got != 1 {
			t.Fatalf("upstream hits = %d, want 1", got)
		}
		select {
		case obs := <-obsCh:
			if obs.Liveness != ManifestLivenessLive {
				t.Fatalf("observation = %+v, want ManifestLivenessLive", obs)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for live passive observation")
		}
	})
}

func TestZap1RejectedRangeProbePreservesPassiveObserverForFollowupLiveTS(t *testing.T) {
	tsData := makeLiveMPEGTSPayload(4)
	for _, rejectCode := range []int{
		http.StatusRequestedRangeNotSatisfiable,
		http.StatusServiceUnavailable,
		http.StatusMethodNotAllowed,
		http.StatusTooManyRequests,
	} {
		t.Run(strconv.Itoa(rejectCode), func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "" {
					http.Error(w, "range rejected", rejectCode)
					return
				}
				w.Header().Set("Content-Type", "video/mp2t")
				w.WriteHeader(http.StatusOK)
				if fl, ok := w.(http.Flusher); ok {
					_, _ = w.Write(tsData[:188*2])
					fl.Flush()
					_, _ = w.Write(tsData[188*2:])
					fl.Flush()
					return
				}
				_, _ = w.Write(tsData)
			}))
			t.Cleanup(origin.Close)

			relay := NewRelayServer(false)
			defer relay.Close()

			upstreamURL := origin.URL + "/live/channel.ts"
			sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
				URL:                upstreamURL,
				DisableSystemProxy: true,
				HTTPClient:         origin.Client(),
			})
			if err != nil {
				t.Fatalf("StartNativeProxySession: %v", err)
			}
			defer sess.Stop()

			obsCh := make(chan NativeMediaObservation, 2)
			sess.SetNativeMediaObserver(upstreamURL, func(obs NativeMediaObservation) {
				obsCh <- obs
			})

			// 1. Player probes with Range: bytes=0-1 -> rejected with 416 / 503 / 405 / 429.
			rangeReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			rangeReq.Header.Set("Range", "bytes=0-1")
			rResp, err := origin.Client().Do(rangeReq)
			if err != nil {
				t.Fatalf("range probe GET: %v", err)
			}
			_, _ = io.ReadAll(rResp.Body)
			_ = rResp.Body.Close()
			if rResp.StatusCode != rejectCode {
				t.Fatalf("range probe status = %d, want %d", rResp.StatusCode, rejectCode)
			}

			// Observer must remain armed (not prematurely consumed as Unknown).
			select {
			case obs := <-obsCh:
				t.Fatalf("range rejection (%d) prematurely consumed one-shot observer: %+v", rejectCode, obs)
			default:
			}

			// 2. Player immediately follows up with plain GET -> 200 OK live MPEG-TS.
			plainResp, err := origin.Client().Get(sess.LocalURL)
			if err != nil {
				t.Fatalf("follow-up plain GET: %v", err)
			}
			gotBody, _ := io.ReadAll(plainResp.Body)
			_ = plainResp.Body.Close()
			if plainResp.StatusCode != http.StatusOK || !bytes.Equal(gotBody, tsData) {
				t.Fatalf("plain GET status=%d len=%d, want 200 len=%d", plainResp.StatusCode, len(gotBody), len(tsData))
			}

			select {
			case obs := <-obsCh:
				if obs.Liveness != ManifestLivenessLive || obs.Rejected {
					t.Fatalf("follow-up plain GET classified as %+v, want ManifestLivenessLive", obs)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("observer did not fire on follow-up plain GET after range rejection")
			}
			if got := sess.ManifestLiveness(); got != ManifestLivenessLive {
				t.Fatalf("sess.ManifestLiveness() = %v, want ManifestLivenessLive", got)
			}
		})
	}

	t.Run("terminal 410 Gone on Range probe still reports Rejected=true", func(t *testing.T) {
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "gone", http.StatusGone)
		}))
		t.Cleanup(origin.Close)

		relay := NewRelayServer(false)
		defer relay.Close()

		upstreamURL := origin.URL + "/live/expired.ts"
		sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
			URL:                upstreamURL,
			DisableSystemProxy: true,
			HTTPClient:         origin.Client(),
		})
		if err != nil {
			t.Fatalf("StartNativeProxySession: %v", err)
		}
		defer sess.Stop()

		obsCh := make(chan NativeMediaObservation, 1)
		sess.SetNativeMediaObserver(upstreamURL, func(obs NativeMediaObservation) {
			obsCh <- obs
		})

		rangeReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		rangeReq.Header.Set("Range", "bytes=0-1")
		resp, err := origin.Client().Do(rangeReq)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		select {
		case obs := <-obsCh:
			if obs.Liveness != ManifestLivenessUnknown || !obs.Rejected {
				t.Fatalf("410 range probe observation = %+v, want Unknown+Rejected", obs)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for terminal 410 observation")
		}
	})
}

func TestZap1MalformedRangeRedirectPreservesPassiveObserver(t *testing.T) {
	tsData := makeLiveMPEGTSPayload(4)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			// Malformed Location on 302 makes Go's HTTP client fail redirect resolution (relay returns 502).
			w.Header().Set("Location", "://malformed-redirect")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			_, _ = w.Write(tsData[:188*2])
			fl.Flush()
			_, _ = w.Write(tsData[188*2:])
			fl.Flush()
			return
		}
		_, _ = w.Write(tsData)
	}))
	t.Cleanup(origin.Close)

	relay := NewRelayServer(false)
	defer relay.Close()

	upstreamURL := origin.URL + "/live/channel.ts"
	sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
		URL:                upstreamURL,
		DisableSystemProxy: true,
		HTTPClient:         origin.Client(),
	})
	if err != nil {
		t.Fatalf("StartNativeProxySession: %v", err)
	}
	defer sess.Stop()

	obsCh := make(chan NativeMediaObservation, 2)
	sess.SetNativeMediaObserver(upstreamURL, func(obs NativeMediaObservation) {
		obsCh <- obs
	})

	// 1. Bounded range probe hits malformed 302 -> 502 Bad Gateway.
	rangeReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	rangeReq.Header.Set("Range", "bytes=0-1")
	rResp, err := origin.Client().Do(rangeReq)
	if err != nil {
		t.Fatalf("range probe GET: %v", err)
	}
	_, _ = io.ReadAll(rResp.Body)
	_ = rResp.Body.Close()
	if rResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("range probe status = %d, want 502 Bad Gateway", rResp.StatusCode)
	}

	// One-shot passive observer must remain armed after the failed range probe.
	select {
	case obs := <-obsCh:
		t.Fatalf("failed range redirect (502) prematurely consumed passive observer: %+v", obs)
	default:
	}

	// 2. Subsequent plain GET streams live MPEG-TS -> observer fires Live!
	plainResp, err := origin.Client().Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("follow-up plain GET: %v", err)
	}
	gotBody, _ := io.ReadAll(plainResp.Body)
	_ = plainResp.Body.Close()
	if plainResp.StatusCode != http.StatusOK || !bytes.Equal(gotBody, tsData) {
		t.Fatalf("plain GET status=%d len=%d, want 200 len=%d", plainResp.StatusCode, len(gotBody), len(tsData))
	}

	select {
	case obs := <-obsCh:
		if obs.Liveness != ManifestLivenessLive || obs.Rejected {
			t.Fatalf("follow-up plain GET classified as %+v, want ManifestLivenessLive", obs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("passive observer did not fire on follow-up plain GET after 502 range redirect")
	}
}

func TestZap1SynthesizedInitialRangePreventsGzipFullDownload(t *testing.T) {
	payload := makeMP4FtypPayload(4096)
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	if _, err := gzw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	compressed := gzBuf.Bytes()

	t.Run("origin that gzips when Accept-Encoding allows gzip receives identity and returns 206 with exact 2 bytes", func(t *testing.T) {
		var sawAcceptEncoding atomic.Value
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ae := r.Header.Get("Accept-Encoding")
			sawAcceptEncoding.Store(ae)
			w.Header().Set("Content-Type", "video/mp4")
			if strings.Contains(strings.ToLower(ae), "gzip") {
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Content-Length", strconv.Itoa(len(compressed)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(compressed)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}))
		t.Cleanup(origin.Close)

		relay := NewRelayServer(false)
		defer relay.Close()

		upstreamURL := origin.URL + "/vod/extensionless-mp4"
		sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
			URL:                upstreamURL,
			DisableSystemProxy: true,
			HTTPClient:         origin.Client(),
		})
		if err != nil {
			t.Fatalf("StartNativeProxySession: %v", err)
		}
		defer sess.Stop()

		obsCh := make(chan NativeMediaObservation, 1)
		sess.SetNativeMediaObserver(upstreamURL, func(obs NativeMediaObservation) {
			obsCh <- obs
		})

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Range", "bytes=0-1")
		resp, err := origin.Client().Do(req)
		if err != nil {
			t.Fatalf("proxy GET bytes=0-1: %v", err)
		}
		gotBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		if gotAE, _ := sawAcceptEncoding.Load().(string); gotAE != "identity" {
			t.Fatalf("upstream Accept-Encoding = %q, want \"identity\"", gotAE)
		}
		if resp.StatusCode != http.StatusPartialContent {
			t.Fatalf("status = %d, want 206 Partial Content", resp.StatusCode)
		}
		if gotCR := resp.Header.Get("Content-Range"); gotCR != "bytes 0-1/4096" {
			t.Fatalf("Content-Range = %q, want \"bytes 0-1/4096\"", gotCR)
		}
		if len(gotBody) != 2 || !bytes.Equal(gotBody, payload[:2]) {
			t.Fatalf("got %d bytes (%x), want exact 2 bytes (%x)", len(gotBody), gotBody, payload[:2])
		}
		select {
		case obs := <-obsCh:
			if obs.Liveness != ManifestLivenessFinite {
				t.Fatalf("passive observation = %+v, want ManifestLivenessFinite", obs)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for finite observation")
		}
	})

	t.Run("origin that ignores Accept-Encoding identity and force-gzips chunked MP4 still gets 206 2-byte slice", func(t *testing.T) {
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				_, _ = w.Write(compressed[:len(compressed)/2])
				fl.Flush()
				_, _ = w.Write(compressed[len(compressed)/2:])
				fl.Flush()
				return
			}
			_, _ = w.Write(compressed)
		}))
		t.Cleanup(origin.Close)

		relay := NewRelayServer(false)
		defer relay.Close()

		upstreamURL := origin.URL + "/vod/forced-gzip-mp4"
		sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
			URL:                upstreamURL,
			DisableSystemProxy: true,
			HTTPClient:         origin.Client(),
		})
		if err != nil {
			t.Fatalf("StartNativeProxySession: %v", err)
		}
		defer sess.Stop()

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Range", "bytes=0-1")
		resp, err := origin.Client().Do(req)
		if err != nil {
			t.Fatalf("proxy GET bytes=0-1: %v", err)
		}
		gotBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusPartialContent {
			t.Fatalf("status = %d, want 206 Partial Content", resp.StatusCode)
		}
		if len(gotBody) != 2 || !bytes.Equal(gotBody, payload[:2]) {
			t.Fatalf("got %d bytes (%x), want exact 2 bytes (%x)", len(gotBody), gotBody, payload[:2])
		}
	})

	t.Run("extensionless force-gzipped octet-stream flushing 1 TS packet first streams 200 OK live without 206 truncation", func(t *testing.T) {
		tsPackets := makeLiveMPEGTSPayload(4)
		var upstreamHits atomic.Int32
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if upstreamHits.Add(1) > 1 {
				http.Error(w, "single-use stream consumed", http.StatusGone)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			gzw := gzip.NewWriter(w)
			// Flush exactly ONE 188-byte MPEG-TS packet first so the initial sniff read sees only 188 bytes.
			_, _ = gzw.Write(tsPackets[:188])
			_ = gzw.Flush()
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			time.Sleep(15 * time.Millisecond)
			_, _ = gzw.Write(tsPackets[188:])
			_ = gzw.Close()
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
		}))
		t.Cleanup(origin.Close)

		relay := NewRelayServer(false)
		defer relay.Close()

		upstreamURL := origin.URL + "/live/forced-gzip-single-ts-flush"
		sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
			URL:                upstreamURL,
			DisableSystemProxy: true,
			HTTPClient:         origin.Client(),
		})
		if err != nil {
			t.Fatalf("StartNativeProxySession: %v", err)
		}
		defer sess.Stop()

		obsCh := make(chan NativeMediaObservation, 1)
		sess.SetNativeMediaObserver(upstreamURL, func(obs NativeMediaObservation) {
			obsCh <- obs
		})

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Range", "bytes=0-1")
		resp, err := origin.Client().Do(req)
		if err != nil {
			t.Fatalf("proxy GET bytes=0-1: %v", err)
		}
		gotBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 OK (must NOT truncate live TS to 206); Content-Range=%q len=%d", resp.StatusCode, resp.Header.Get("Content-Range"), len(gotBody))
		}
		if !bytes.Equal(gotBody, tsPackets) {
			t.Fatalf("live TS body len = %d, want full %d bytes", len(gotBody), len(tsPackets))
		}
		if got := upstreamHits.Load(); got != 1 {
			t.Fatalf("upstream hits = %d, want 1", got)
		}
		select {
		case obs := <-obsCh:
			if obs.Liveness != ManifestLivenessLive {
				t.Fatalf("passive observation = %+v, want ManifestLivenessLive", obs)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for live observation on force-gzipped TS stream")
		}
	})

	t.Run("extensionless chunked octet-stream 4096-byte RIFF WAVE recording synthesizes 206 with exact 2 bytes", func(t *testing.T) {
		wav := make([]byte, 4096)
		copy(wav[0:4], "RIFF")
		binary.LittleEndian.PutUint32(wav[4:8], uint32(len(wav)-8))
		copy(wav[8:12], "WAVE")
		copy(wav[12:16], "fmt ")
		binary.LittleEndian.PutUint32(wav[16:20], 16)
		binary.LittleEndian.PutUint16(wav[20:22], 1) // PCM
		binary.LittleEndian.PutUint16(wav[22:24], 2) // 2 channels
		binary.LittleEndian.PutUint32(wav[24:28], 48000)
		binary.LittleEndian.PutUint32(wav[28:32], 48000*4)
		binary.LittleEndian.PutUint16(wav[32:34], 4)
		binary.LittleEndian.PutUint16(wav[34:36], 16)
		copy(wav[36:40], "data")
		binary.LittleEndian.PutUint32(wav[40:44], uint32(len(wav)-44))

		var upstreamHits atomic.Int32
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamHits.Add(1)
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				_, _ = w.Write(wav[:1024])
				fl.Flush()
				_, _ = w.Write(wav[1024:])
				fl.Flush()
				return
			}
			_, _ = w.Write(wav)
		}))
		t.Cleanup(origin.Close)

		relay := NewRelayServer(false)
		defer relay.Close()

		upstreamURL := origin.URL + "/recordings/chunked-wave-clip"
		sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
			URL:                upstreamURL,
			DisableSystemProxy: true,
			HTTPClient:         origin.Client(),
		})
		if err != nil {
			t.Fatalf("StartNativeProxySession: %v", err)
		}
		defer sess.Stop()

		obsCh := make(chan NativeMediaObservation, 1)
		sess.SetNativeMediaObserver(upstreamURL, func(obs NativeMediaObservation) {
			obsCh <- obs
		})

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Range", "bytes=0-1")
		resp, err := origin.Client().Do(req)
		if err != nil {
			t.Fatalf("proxy GET bytes=0-1: %v", err)
		}
		gotBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusPartialContent {
			t.Fatalf("status = %d, want 206 Partial Content (got %d bytes)", resp.StatusCode, len(gotBody))
		}
		if len(gotBody) != 2 || !bytes.Equal(gotBody, []byte("RI")) {
			t.Fatalf("got %d bytes (%x), want exact 2 bytes \"RI\"", len(gotBody), gotBody)
		}
		if got := upstreamHits.Load(); got != 1 {
			t.Fatalf("upstream hits = %d, want 1", got)
		}
		select {
		case obs := <-obsCh:
			if obs.Liveness != ManifestLivenessFinite {
				t.Fatalf("passive observation = %+v, want ManifestLivenessFinite", obs)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for finite observation on chunked WAV")
		}
	})

	t.Run("relayHasFiniteContainerSignature recognizes standard finite containers and excludes TS FLV ADTS", func(t *testing.T) {
		finiteHeaders := [][]byte{
			[]byte("RIFF\x00\x10\x00\x00WAVEfmt "),
			[]byte("RIFF\x00\x10\x00\x00AVI LIST"),
			[]byte("fLaC\x00\x00\x00\x22"),
			[]byte("OggS\x00\x02\x00\x00"),
			[]byte("ID3\x04\x00\x00"),
			[]byte("FORM\x00\x00\x10\x00AIFFCOMM"),
			[]byte("FORM\x00\x00\x10\x00AIFCCOMM"),
			[]byte("MThd\x00\x00\x00\x06"),
			[]byte("\x00\x00\x00\x18ftypisom"),
			{0x1a, 0x45, 0xdf, 0xa3, 0x9f, 0x42, 0x86, 0x81},
			{0x30, 0x26, 0xb2, 0x75, 0x8e, 0x66, 0xcf, 0x11, 0xa6, 0xd9},
		}
		for _, hdr := range finiteHeaders {
			if !relayHasFiniteContainerSignature(hdr) {
				t.Fatalf("expected finite container signature for %x", hdr)
			}
		}
		liveOrUnknownHeaders := [][]byte{
			{0x47, 0x40, 0x00, 0x10, 'f', 't', 'y', 'p'}, // single TS packet even with "ftyp" at offset 4!
			makeLiveMPEGTSPayload(1),
			{'F', 'L', 'V', 0x01, 0x05, 0x00, 0x00, 0x00, 0x09},
			{0xff, 0xf1, 0x50, 0x80, 0x02, 0x1f, 0xfc}, // ADTS AAC
			[]byte("RIFF\x00\x10\x00\x00WEBP"),
			{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08},
		}
		for _, hdr := range liveOrUnknownHeaders {
			if relayHasFiniteContainerSignature(hdr) {
				t.Fatalf("unexpectedly classified live/unknown prefix %x as finite container", hdr)
			}
		}
	})
}

func TestRelayTransportPoolManagedSourceHTTPClientReuseAndIsolation(t *testing.T) {
	var newConns atomic.Int32
	var cookieMu sync.Mutex
	seenCookies := make(map[string][]string)

	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookieMu.Lock()
		seenCookies[r.URL.Path] = append(seenCookies[r.URL.Path], r.Header.Get("Cookie"))
		cookieMu.Unlock()
		switch r.URL.Path {
		case "/live/ch1.m3u8":
			http.SetCookie(w, &http.Cookie{Name: "ch1_tok", Value: "secret1", Path: "/"})
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg1.ts\n")
		case "/live/ch2.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg2.ts\n")
		default:
			http.NotFound(w, r)
		}
	}))
	origin.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	origin.Start()
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	managed1, err := source.NewHTTPClient(15*time.Second, source.ProxyConfig{})
	if err != nil {
		t.Fatalf("source.NewHTTPClient(1): %v", err)
	}
	managed2, err := source.NewHTTPClient(30*time.Second, source.ProxyConfig{})
	if err != nil {
		t.Fatalf("source.NewHTTPClient(2): %v", err)
	}

	sess1, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
		URL:                origin.URL + "/live/ch1.m3u8",
		HTTPClient:         managed1,
		DisableSystemProxy: true,
		Timeout:            5 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartNativeProxySession(1): %v", err)
	}
	r1, err := http.Get(sess1.LocalURL)
	if err != nil {
		t.Fatalf("GET sess1: %v", err)
	}
	_, _ = io.ReadAll(r1.Body)
	_ = r1.Body.Close()
	sess1.Stop()

	sess2, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
		URL:                origin.URL + "/live/ch2.m3u8",
		HTTPClient:         managed2,
		DisableSystemProxy: true,
		Timeout:            5 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartNativeProxySession(2): %v", err)
	}
	r2, err := http.Get(sess2.LocalURL)
	if err != nil {
		t.Fatalf("GET sess2: %v", err)
	}
	_, _ = io.ReadAll(r2.Body)
	_ = r2.Body.Close()
	sess2.Stop()

	if got := newConns.Load(); got != 1 {
		t.Fatalf("expected 1 reused TCP connection across managed HTTPClient sessions, got %d", got)
	}
	cookieMu.Lock()
	ch2Cookies := append([]string(nil), seenCookies["/live/ch2.m3u8"]...)
	cookieMu.Unlock()
	for _, c := range ch2Cookies {
		if strings.Contains(c, "secret1") {
			t.Fatalf("session 1 cookie leaked across pooled managed transport into session 2: %q", c)
		}
	}

	// Distinct managed proxy policies have distinct base *http.Transport pointers -> distinct pool keys.
	sysManaged, err := source.NewHTTPClient(15*time.Second, source.ProxyConfig{UseSystemProxy: true})
	if err != nil {
		t.Fatalf("source.NewHTTPClient(system): %v", err)
	}
	kDirect, okDirect := relayTransportPoolKey(StreamOptions{URL: "https://iptv.example.com/a.m3u8", HTTPClient: managed1}, false)
	kSys, okSys := relayTransportPoolKey(StreamOptions{URL: "https://iptv.example.com/a.m3u8", HTTPClient: sysManaged}, false)
	if !okDirect || !okSys {
		t.Fatalf("managed clients must be pool-eligible: direct=%v sys=%v", okDirect, okSys)
	}
	if kDirect == kSys {
		t.Fatalf("distinct managed proxy policies collided on relayTransportKey: %+v", kDirect)
	}

	// CookieJar, CheckRedirect, restricted-dial guard, and custom RoundTrippers must NOT be pooled.
	jar, _ := cookiejar.New(nil)
	withJar := *managed1
	withJar.Jar = jar
	if _, ok := relayTransportPoolKey(StreamOptions{URL: "https://iptv.example.com/a.m3u8", HTTPClient: &withJar}, false); ok {
		t.Fatal("HTTPClient with non-nil Jar must never be pooled")
	}
	withRedirect := *managed1
	withRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return nil }
	if _, ok := relayTransportPoolKey(StreamOptions{URL: "https://iptv.example.com/a.m3u8", HTTPClient: &withRedirect}, false); ok {
		t.Fatal("HTTPClient with custom CheckRedirect must never be pooled")
	}
	guarded := source.WithRestrictedDialGuard(managed1)
	if _, ok := relayTransportPoolKey(StreamOptions{URL: "https://iptv.example.com/a.m3u8", HTTPClient: guarded}, false); ok {
		t.Fatal("pre-guarded restrictedDialTransport HTTPClient must not be pooled as bare retrying client")
	}
}
