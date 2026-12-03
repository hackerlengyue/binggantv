package source

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"binggantv/internal/model"
)

func TestWave5StalkerCatalogFallsBackOnlyForUnsupportedAction(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented, http.StatusUnauthorized, http.StatusForbidden, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var mu sync.Mutex
			var pages []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Query().Get("action") {
				case "handshake", "get_profile":
					_, _ = io.WriteString(w, `{"js":{"token":"catalog-token"}}`)
				case "get_main_info", "get_genres":
					_, _ = io.WriteString(w, `{"js":[]}`)
				case "get_all_channels":
					w.WriteHeader(status)
				case "get_ordered_list":
					page := r.URL.Query().Get("p")
					mu.Lock()
					pages = append(pages, page)
					mu.Unlock()
					fmt.Fprintf(w, `{"js":{"total_items":2,"max_page_items":1,"data":[{"id":%q,"name":%q,"cmd":%q}]}}`,
						page, "Channel "+page, "ffmpeg http://portal.local/"+page)
				}
			}))
			t.Cleanup(srv.Close)

			cfg := &model.Config{Title: "Stalker", Type: model.ConfigTypeStalker, RemoteURL: srv.URL, Password: "00:1A:79:11:22:33"}
			err := RefreshConfig(t.Context(), srv.Client(), cfg, nil)
			mu.Lock()
			defer mu.Unlock()
			switch status {
			case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
				if err != nil || !slices.Equal(pages, []string{"1", "2"}) || len(cfg.Channels) != 2 {
					t.Errorf("fallback pages = %v, channels = %d, err = %v", pages, len(cfg.Channels), err)
				}
			default:
				var sourceErr *model.SourceError
				wantKind := model.ErrKindHTTPStatus
				if status == 401 || status == 403 {
					wantKind = model.ErrKindAuth
				}
				if !errors.As(err, &sourceErr) || sourceErr.StatusCode != status || sourceErr.Kind != wantKind || len(pages) != 0 {
					t.Errorf("failed catalog = %v, ordered pages = %v", err, pages)
				}
			}
		})
	}
}

func TestWave5MergePreservesDifferentGuideMappings(t *testing.T) {
	makeRoute := func(tvgID, shift string) model.Channel {
		return model.Channel{model.KeyName: "News", model.KeyURL: "https://origin.example/news", model.KeyTvgID: tvgID, model.KeyTvgShift: shift}
	}

	parent := makeRoute("primary", "+1")
	parent.SetSubChannels([]model.Channel{
		makeRoute("primary", "+1"),   // Same playback and guide.
		makeRoute("alternate", "+1"), // Same playback and shift.
		makeRoute("primary", "+2"),   // Same playback and guide ID.
	})
	sources := []*model.Config{
		{ID: "one", Channels: []model.Channel{parent}},
		{ID: "two", Channels: []model.Channel{makeRoute("alternate", "+1"), makeRoute("third", "+1")}},
	}
	res, err := BuildMergeResult(sources)
	if err != nil || len(res.Channels) != 1 {
		t.Fatalf("merge = %v, %v", res, err)
	}
	var guides []string
	for _, ch := range res.Channels[0].SubChannels() {
		guides = append(guides, ch.TvgID()+"/"+ch[model.KeyTvgShift])
	}
	if !slices.Equal(guides, []string{"alternate/+1", "primary/+2", "third/+1"}) {
		t.Errorf("alternate guide mappings = %v", guides)
	}
}

func TestWave5MergeRetainsGuideNameFallbacks(t *testing.T) {
	for _, id := range []string{"", "unmatched-id"} {
		name := id
		if name == "" {
			name = "empty-id"
		}
		t.Run(name, func(t *testing.T) {
			makeRoute := func(alias string) model.Channel {
				return model.Channel{
					model.KeyName:     "News",
					model.KeyURL:      "https://origin.example/news",
					model.KeyTvgID:    id,
					model.KeyTvgName:  alias,
					model.KeyTvgShift: "+1",
				}
			}
			parent := makeRoute("Primary News")
			parent.SetSubChannels([]model.Channel{makeRoute("Alternate News"), makeRoute(" Primary News ")})
			sources := []*model.Config{
				{ID: "one", Channels: []model.Channel{parent}},
				{ID: "two", Channels: []model.Channel{makeRoute("Alternate News"), makeRoute("Third News")}},
			}
			res, err := BuildMergeResult(sources)
			if err != nil || len(res.Channels) != 1 {
				t.Fatalf("merge = %v, %v", res, err)
			}
			got := []string{res.Channels[0].TvgName()}
			for _, ch := range res.Channels[0].SubChannels() {
				if ch.TvgID() != id {
					t.Errorf("guide ID = %q, want %q", ch.TvgID(), id)
				}
				got = append(got, ch.TvgName())
			}
			if want := []string{"Primary News", "Alternate News", "Third News"}; !slices.Equal(got, want) {
				t.Fatalf("guide names = %v, want %v", got, want)
			}
		})
	}
}

func TestWave5SnifferDoesNotCacheTruncatedM3UHeader(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "#EXTM3U\n")
		} else {
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:8\n#EXTINF:8,\nseg.ts\n")
		}
	}))
	t.Cleanup(srv.Close)
	sniffer := NewPlaylistSniffer(srv.Client())

	first := sniffer.Sniff(t.Context(), srv.URL, nil, "")
	if first.Kind != SniffOutcomeRejected || first.Cacheable {
		t.Errorf("truncated header was classified: %+v", first)
	}
	for i := range 2 {
		if out := sniffer.Sniff(t.Context(), srv.URL, nil, ""); out.Kind != SniffOutcomeSingleStream || !out.Cacheable {
			t.Errorf("classification %d after retry = %+v", i, out)
		}
	}
	if requests.Load() != 2 {
		t.Errorf("origin requests = %d, want 2", requests.Load())
	}
}

func TestWave5SnifferCachesDecisiveHLSBytesOnReadFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:8\n")
	}))
	t.Cleanup(srv.Close)
	out := NewPlaylistSniffer(srv.Client()).Sniff(t.Context(), srv.URL, nil, "")
	if out.Kind != SniffOutcomeSingleStream || !out.Cacheable {
		t.Errorf("decisive but truncated prefix = %+v", out)
	}
}

func wave5PostLANUpload(t *testing.T, srv *LANUploadServer, ct, body string) int {
	t.Helper()
	target, _, _ := strings.Cut(srv.UploadURL(), "?")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Upload-Token", srv.Token())
	req.Header.Set("Content-Type", ct)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func TestWave5LANUploadBudgetsRetainedPayloadsUntilRelease(t *testing.T) {
	type pendingUpload struct {
		raw     string
		release func()
	}
	callbacks := make(chan pendingUpload, 4)
	srv, err := StartLANUploadServerWithRelease("127.0.0.1:0", func(_ string, raw []byte, release func()) error {
		if raw[0] == 'r' {
			return errors.New("rejected by callback")
		}
		callbacks <- pendingUpload{string(raw), release}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	overhead := int64(len(defaultLANUploadTitle)) + lanUploadMetadataOverheadBytes
	srv.pending.mu.Lock()
	srv.pending.limit = 100 + overhead
	srv.pending.mu.Unlock()
	post := func(ch string, n int) int {
		return wave5PostLANUpload(t, srv, "application/x-www-form-urlencoded", url.Values{"content": {strings.Repeat(ch, n)}}.Encode())
	}

	if status := post("a", 60); status != http.StatusOK {
		t.Fatalf("first upload = %d", status)
	}
	first := <-callbacks
	if len(first.raw) != 60 {
		t.Fatalf("callback got %d payload bytes", len(first.raw))
	}
	if status := post("b", 45); status != http.StatusServiceUnavailable {
		t.Fatalf("over-budget upload = %d", status)
	}
	first.release()
	first.release()
	if status := post("r", 75); status != http.StatusUnprocessableEntity {
		t.Fatalf("failed callback = %d", status)
	}
	if status := post("c", 85); status != http.StatusOK {
		t.Fatalf("upload after release and failed callback = %d", status)
	}
	pending := <-callbacks
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	pending.release()
	srv.pending.mu.Lock()
	defer srv.pending.mu.Unlock()
	if !srv.pending.closed || srv.pending.used != 0 {
		t.Errorf("closed reservation budget still charges %d bytes", srv.pending.used)
	}
}

func TestWave5LANUploadRequiresMultipartClosingBoundary(t *testing.T) {
	var calls atomic.Int32
	srv, err := StartLANUploadServer("127.0.0.1:0", func(_ string, raw []byte) error {
		calls.Add(1)
		if string(raw) != "channel,https://example.test/live" {
			t.Errorf("callback payload = %q", raw)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	const start = "--fixture\r\nContent-Disposition: form-data; name=\"content\"\r\n\r\nchannel,https://example.test/live\r\n"
	for _, tc := range []struct {
		name, end string
		want      int
	}{
		{"missing boundary", "", 400},
		{"truncated delimiter", "--fixture-", 400},
		{"unclosed next part", "--fixture\r\n", 400},
		{"truncated next part headers", "--fixture\r\nContent-Disposition: form-data; name=title\r\n", 400},
		{"complete", "--fixture--\r\n", 200},
		{"complete at EOF", "--fixture--", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if status := wave5PostLANUpload(t, srv, "multipart/form-data; boundary=fixture", start+tc.end); status != tc.want {
				t.Errorf("upload = %d, want %d", status, tc.want)
			}
		})
	}
	if calls.Load() != 2 {
		t.Errorf("callback ran %d times, want only the two complete uploads", calls.Load())
	}
}

func TestWave5LANUploadCompactsSmallMultipartPayload(t *testing.T) {
	type upload struct {
		data    []byte
		release func()
	}
	callbacks := make(chan upload, 1)
	srv, err := StartLANUploadServerWithRelease("127.0.0.1:0", func(_ string, raw []byte, release func()) error {
		callbacks <- upload{raw, release}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	const body = "--boundary\r\nContent-Disposition: form-data; name=\"file\"; filename=\"one.txt\"\r\n\r\nx\r\n--boundary--\r\n"
	if status := wave5PostLANUpload(t, srv, "multipart/form-data; boundary=boundary", body); status != http.StatusOK {
		t.Fatalf("small multipart upload = HTTP %d", status)
	}
	select {
	case pending := <-callbacks:
		defer pending.release()
		srv.pending.mu.Lock()
		charged := srv.pending.used
		srv.pending.mu.Unlock()
		wantCharged := retainedLANUploadBytes("one", []byte("x"))
		if string(pending.data) != "x" || cap(pending.data) != 1 || charged != wantCharged {
			t.Errorf("payload = %q, capacity = %d, charged = %d, want compact one-byte payload charged %d", pending.data, cap(pending.data), charged, wantCharged)
		}
	default:
		t.Fatal("successful upload did not call callback")
	}
}

func TestWave5LANUploadCompactsHugeFilenameAndBudgetsMetadata(t *testing.T) {
	// Verify truncateUTF8Bytes returns a compact copy independent of a huge backing string.
	huge := strings.Repeat("a", 256<<10)
	truncated := truncateUTF8Bytes(huge, lanTitleMaxBytes)
	if len(truncated) != lanTitleMaxBytes {
		t.Fatalf("truncated len = %d, want %d", len(truncated), lanTitleMaxBytes)
	}
	hugeStart := uintptr(unsafe.Pointer(unsafe.StringData(huge)))
	hugeEnd := hugeStart + uintptr(len(huge))
	truncPtr := uintptr(unsafe.Pointer(unsafe.StringData(truncated)))
	if truncPtr >= hugeStart && truncPtr < hugeEnd {
		t.Fatal("truncated title still points into the huge original backing string")
	}

	type upload struct {
		title   string
		data    []byte
		release func()
	}
	callbacks := make(chan upload, 8)
	srv, err := StartLANUploadServerWithRelease("127.0.0.1:0", func(title string, raw []byte, release func()) error {
		callbacks <- upload{title, raw, release}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	perUpload := int64(1) + int64(lanTitleMaxBytes) + lanUploadMetadataOverheadBytes
	hugeFilename := strings.Repeat("f", 5<<10) + ".m3u"
	body := "--boundary\r\nContent-Disposition: form-data; name=\"file\"; filename=\"" + hugeFilename + "\"\r\n\r\nx\r\n--boundary--\r\n"
	srv.pending.mu.Lock()
	srv.pending.limit = 3*perUpload - 1
	srv.pending.mu.Unlock()

	var retained []upload
	for i := range 2 {
		if status := wave5PostLANUpload(t, srv, "multipart/form-data; boundary=boundary", body); status != http.StatusOK {
			t.Fatalf("upload %d = HTTP %d, want 200", i+1, status)
		}
		up := <-callbacks
		retained = append(retained, up)
		if len(up.data) != 1 || cap(up.data) != 1 || len(up.title) != lanTitleMaxBytes {
			t.Fatalf("upload %d retained len(raw)=%d cap(raw)=%d len(title)=%d", i+1, len(up.data), cap(up.data), len(up.title))
		}
	}
	srv.pending.mu.Lock()
	used := srv.pending.used
	srv.pending.mu.Unlock()
	if used != 2*perUpload {
		t.Fatalf("pending budget used = %d, want %d (2 × %d)", used, 2*perUpload, perUpload)
	}
	if status := wave5PostLANUpload(t, srv, "multipart/form-data; boundary=boundary", body); status != http.StatusServiceUnavailable {
		t.Fatalf("3rd 1-byte upload with huge filename = HTTP %d, want 503", status)
	}
	for _, up := range retained {
		up.release()
	}
}
