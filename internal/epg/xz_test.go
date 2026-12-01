package epg

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/model"

	"github.com/ulikunitz/xz"
)

func xzXMLTV(t *testing.T, config xz.WriterConfig, text string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := config.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, text); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestXMLTVXZStreaming(t *testing.T) {
	config := xz.WriterConfig{DictCap: 4096, BlockSize: 128}
	mid := len(xmlGuide) / 2
	payload := xzXMLTV(t, config, xmlGuide[:mid])
	payload = append(payload, 0, 0, 0, 0)
	payload = append(payload, xzXMLTV(t, config, xmlGuide[mid:])...)
	for name, r := range map[string]io.Reader{
		"seekable": bytes.NewReader(payload),
		"stream":   io.LimitReader(bytes.NewReader(payload), int64(len(payload))),
	} {
		t.Run(name, func(t *testing.T) {
			g, err := ParseXMLTV(r)
			if err != nil {
				t.Fatal(err)
			}
			if got := g.ProgramsByChannel["station-5"]; len(got) != 2 || got[0].Title != "News & Sports" {
				t.Fatalf("programmes = %+v", got)
			}
		})
	}
	if _, _, err := strictXMLTVPass(t.Context(), bytes.NewReader(payload), int64(len(xmlGuide)-1)); !errors.Is(err, errXMLTVResponseTooLarge) {
		t.Fatalf("decompressed size limit error = %v", err)
	}
	if _, err := ParseXMLTV(bytes.NewReader(payload[:len(payload)-1])); err == nil {
		t.Fatal("truncated XZ footer was accepted")
	}
}

func TestXMLTVXZRejectsOversizedDictionary(t *testing.T) {
	payload := xzXMLTV(t, xz.WriterConfig{DictCap: 4096}, xmlGuide)
	// The default XZ writer's first block is a single LZMA2 filter with no
	// optional size fields. Change its property to request a 4 GiB dictionary.
	const property = xz.HeaderLen + 4
	if payload[property-2] != 0x21 || payload[property-1] != 1 {
		t.Fatalf("unexpected XZ block layout: %x", payload[xz.HeaderLen:property+1])
	}
	payload[property] = 40
	if _, err := ParseXMLTV(bytes.NewReader(payload)); err == nil || !strings.Contains(err.Error(), "dictionary exceeds") {
		t.Fatalf("oversized dictionary error = %v", err)
	}
}

func TestXMLTVXZURLLookup(t *testing.T) {
	payload := xzXMLTV(t, xz.WriterConfig{DictCap: 4096}, xmlGuide)
	for _, encoding := range []string{"", "xz"} {
		t.Run("Content-Encoding="+encoding, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.RawQuery != "token=abc" {
					http.Error(w, "not the guide URL", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/x-xz")
				if encoding != "" {
					w.Header().Set("Content-Encoding", encoding)
				}
				_, _ = w.Write(payload)
			}))
			t.Cleanup(srv.Close)
			manager := NewManager("", time.Hour)
			got := manager.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyTvgID: "station-5", model.KeyName: "Sports"},
				[]SourceSpec{{URL: srv.URL + "/Guide.XML.XZ?token=abc"}}, time.Date(2026, 1, 1, 4, 30, 0, 0, time.UTC))
			if requests.Load() != 1 || got.UsedDIYP || len(got.Programs) != 2 {
				t.Fatalf("XZ guide requests = %d, lookup = %+v", requests.Load(), got)
			}
		})
	}
}
