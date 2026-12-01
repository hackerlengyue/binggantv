package dlna

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func BenchmarkRound2CastXML(b *testing.B) {
	for b.Loop() {
		const title = `Live "News" & Weather`
		const uri = "https://media.example/live.m3u8?part=1&stream=2"
		body := soapArgument("CurrentURI", uri) + soapArgument("CurrentURIMetaData", BuildDIDLLite(title, uri))
		if len(BuildSOAPEnvelope(avTransportType, "SetAVTransportURI", body)) == 0 {
			b.Fatal("missing envelope")
		}
	}
}

func BenchmarkRound2SSDPNotify(b *testing.B) {
	packet := BuildSSDPNotifyPacket(SSDPAlive, mediaRendererType, "uuid:device::"+mediaRendererType,
		"http://192.0.2.1:8080/device.xml", "Test Device/1 UPnP/1.1", time.Minute)
	for b.Loop() {
		if _, ok := ParseSSDPNotify(packet); !ok {
			b.Fatal("failed to parse announcement")
		}
	}
}

func BenchmarkRound2UploadCopy(b *testing.B) {
	const size = 256 << 10
	payload := make([]byte, size)
	b.SetBytes(size)
	run := receiverRun{mediaDir: b.TempDir()}
	addr := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 8080}
	ctx := context.WithValue(context.Background(), http.LocalAddrContextKey, addr)
	for b.Loop() {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/upload?ext=.mp4", bytes.NewReader(payload))
		recorder := httptest.NewRecorder()
		run.handleMediaUpload(recorder, req)
		if recorder.Code != http.StatusCreated {
			b.Fatalf("upload status %d: %s", recorder.Code, recorder.Body)
		}
	}
}

func BenchmarkRound2DeviceDescription(b *testing.B) {
	run := receiverRun{friendlyName: "Living Room & TV", udn: "uuid:receiver"}
	for b.Loop() {
		if len(run.description()) == 0 {
			b.Fatal("missing description")
		}
	}
}

func BenchmarkRound2ServiceDescription(b *testing.B) {
	service := rendererServices[0]
	for b.Loop() {
		if len(service.description()) == 0 {
			b.Fatal("missing description")
		}
	}
}

type round2DownloadResponse struct {
	header http.Header
	status int
	bytes  int
}

func (w *round2DownloadResponse) Header() http.Header    { return w.header }
func (w *round2DownloadResponse) WriteHeader(status int) { w.status = status }
func (w *round2DownloadResponse) Write(p []byte) (int, error) {
	w.bytes += len(p)
	return len(p), nil
}

func (w *round2DownloadResponse) SetWriteDeadline(time.Time) error { return nil }

func BenchmarkRound2RangeDownload(b *testing.B) {
	const size = 128 << 10
	file := filepath.Join(b.TempDir(), "media.mp4")
	if err := os.WriteFile(file, make([]byte, 2*size), 0o600); err != nil {
		b.Fatal(err)
	}
	run := receiverRun{pushed: &pushedMedia{path: file, token: "token", ext: ".mp4", title: "media"}}
	req := httptest.NewRequest(http.MethodGet, mediaServePrefix+"token", nil)
	req.Header.Set("Range", "bytes=123-131194")
	w := &round2DownloadResponse{header: make(http.Header)}
	b.SetBytes(size)
	for b.Loop() {
		clear(w.header)
		w.status, w.bytes = 0, 0
		run.handleMediaServe(w, req)
		if w.status != http.StatusPartialContent || w.bytes != size {
			b.Fatalf("range response status %d, wrote %d bytes", w.status, w.bytes)
		}
	}
}
