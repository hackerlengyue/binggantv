package source

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"golang.org/x/text/encoding/simplifiedchinese"

	"kankan/internal/model"
)

var errRound55ReadBoom = errors.New("round55 read boom")

type round55ErrReader struct{}

func (round55ErrReader) Read([]byte) (int, error) { return 0, errRound55ReadBoom }

func round55WriteUTF16LE(buf *bytes.Buffer, s string) {
	for _, u := range utf16.Encode([]rune(s)) {
		buf.WriteByte(byte(u))
		buf.WriteByte(byte(u >> 8))
	}
}

func round55SourceKind(t *testing.T, err error, want model.ErrorKind) {
	t.Helper()
	var se *model.SourceError
	if !errors.As(err, &se) {
		t.Fatalf("error = %T (%v), want *model.SourceError", err, err)
	}
	if se.Kind != want {
		t.Fatalf("SourceError kind = %q, want %q", se.Kind, want)
	}
}

// TestRound55RemoteLocalReadLimitBoundaries pins the strict-reader contract shared by
// remote fetch, local import, LAN upload, Xtream and Stalker: exact-limit reads succeed,
// one byte over fails with the typed sentinel, non-positive limits fall back to the
// default cap, and upstream read errors propagate unchanged.
func TestRound55RemoteLocalReadLimitBoundaries(t *testing.T) {
	raw, err := readLimitedStrict(strings.NewReader("12345"), 5)
	if err != nil || string(raw) != "12345" {
		t.Fatalf("exact-limit read = %q, %v", raw, err)
	}
	if _, err := readLimitedStrict(strings.NewReader("123456"), 5); !errors.Is(err, errPlaylistTooLarge) {
		t.Fatalf("over-limit read = %v, want errPlaylistTooLarge", err)
	}
	if raw, err := readLimitedStrict(strings.NewReader("ok"), 0); err != nil || string(raw) != "ok" {
		t.Fatalf("zero limit must fall back to the default cap, got %q, %v", raw, err)
	}
	if raw, err := readLimitedStrict(strings.NewReader("ok"), -3); err != nil || string(raw) != "ok" {
		t.Fatalf("negative limit must fall back to the default cap, got %q, %v", raw, err)
	}
	if _, err := readLimitedStrict(round55ErrReader{}, 8); !errors.Is(err, errRound55ReadBoom) {
		t.Fatalf("upstream read error must propagate, got %v", err)
	}
}

// TestRound55RemoteLocalGzipBombCapped verifies a gzip-compressed response that
// decompresses past the playlist cap is rejected as invalid content instead of
// silently truncating or exhausting memory.
func TestRound55RemoteLocalGzipBombCapped(t *testing.T) {
	var wire bytes.Buffer
	zw := gzip.NewWriter(&wire)
	if _, err := zw.Write(make([]byte, maxPlaylistBytes+1)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(wire.Bytes())
	}))
	t.Cleanup(srv.Close)

	_, err := FetchRemote(context.Background(), srv.Client(), srv.URL, map[string]string{"Accept-Encoding": "gzip"})
	if !errors.Is(err, errPlaylistTooLarge) {
		t.Fatalf("gzip bomb error = %v, want errPlaylistTooLarge", err)
	}
	round55SourceKind(t, err, model.ErrKindInvalidContent)
}

// TestRound55RemoteLocalResolvesURLTvgAfterRedirect checks relative url-tvg entries
// resolve against the post-redirect final request URL, hostless/opaque entries are
// dropped, and duplicates collapse.
func TestRound55RemoteLocalResolvesURLTvgAfterRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/lists/final.m3u", http.StatusFound)
		case "/lists/final.m3u":
			_, _ = io.WriteString(w, "#EXTM3U url-tvg=\"epg.xml, http://abs.example/a.xml, epg.xml, http:///no-host.xml, mailto:someone@example.com, ftp://keep.example/g.xml\"\n"+
				"#EXTINF:-1,Ch-1\nhttp://stream.example/1.m3u8\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	res, err := FetchRemote(context.Background(), srv.Client(), srv.URL+"/start", nil)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	want := []string{
		srv.URL + "/lists/epg.xml", // resolved against the final redirected URL
		"http://abs.example/a.xml",
		"ftp://keep.example/g.xml", // absolute non-HTTP guides are preserved verbatim
	}
	if !slices.Equal(res.URLTvgs, want) {
		t.Fatalf("resolved url-tvg = %#v, want %#v", res.URLTvgs, want)
	}
}

// TestRound55RemoteLocalRefreshMergeSkipsMergeMembers pins the invariant shared by
// NewMergeConfig and the edit flow: nested merge members (including a stale
// self-reference) never contribute channels during a merge refresh.
func TestRound55RemoteLocalRefreshMergeSkipsMergeMembers(t *testing.T) {
	remote := &model.Config{
		ID:       "src-remote",
		Type:     model.ConfigTypeRemote,
		Channels: []model.Channel{{model.KeyName: "Remote Ch", model.KeyURL: "http://r.example/1.ts"}},
	}
	nested := &model.Config{
		ID:       "src-nested",
		Type:     model.ConfigTypeMerge,
		Channels: []model.Channel{{model.KeyName: "Nested Ch", model.KeyURL: "http://n.example/1.ts"}},
	}
	cfg := &model.Config{
		ID: "merge-1", Type: model.ConfigTypeMerge, Title: "Merge",
		MergeSourceIDs: []string{"src-remote", "src-nested", "merge-1"},
	}
	all := []*model.Config{remote, nested, cfg}
	if err := RefreshConfig(context.Background(), nil, cfg, all); err != nil {
		t.Fatalf("merge refresh: %v", err)
	}
	if len(cfg.Channels) != 1 || cfg.Channels[0][model.KeyName] != "Remote Ch" {
		t.Fatalf("only the remote member's channel must survive, got %+v", cfg.Channels)
	}
	if cfg.Channels[0][model.KeyMergeSourceID] != "src-remote" {
		t.Fatalf("merge source id = %q", cfg.Channels[0][model.KeyMergeSourceID])
	}
	if cfg.Invalid {
		t.Fatal("successful merge refresh must not flag the config invalid")
	}

	// When no usable member remains, refresh reports a validation error and flags the config.
	allMerge := &model.Config{ID: "merge-2", Type: model.ConfigTypeMerge, MergeSourceIDs: []string{"merge-2", "missing-id"}}
	err := RefreshConfig(context.Background(), nil, allMerge, []*model.Config{allMerge, nested})
	if err == nil {
		t.Fatal("expected validation error when all members are merge-type or missing")
	}
	round55SourceKind(t, err, model.ErrKindValidation)
	if !allMerge.Invalid {
		t.Fatal("failed merge refresh must mark the config invalid")
	}
}

// TestRound55RemoteLocalNilContextGuarded verifies the exported refresh/fetch entry
// points tolerate a nil context instead of panicking inside http.NewRequestWithContext.
func TestRound55RemoteLocalNilContextGuarded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1,Nil Ctx Ch\nhttp://stream.example/1.ts\n")
	}))
	t.Cleanup(srv.Close)

	cfg := &model.Config{ID: "nil-ctx-1", Type: model.ConfigTypeRemote, RemoteURL: srv.URL}
	if err := RefreshConfig(nil, srv.Client(), cfg, nil); err != nil {
		t.Fatalf("RefreshConfig with nil ctx: %v", err)
	}
	if len(cfg.Channels) != 1 || cfg.Channels[0][model.KeyName] != "Nil Ctx Ch" {
		t.Fatalf("refreshed channels = %+v", cfg.Channels)
	}
	res, err := FetchRemote(nil, srv.Client(), srv.URL, nil)
	if err != nil || len(res.Channels) != 1 {
		t.Fatalf("FetchRemote with nil ctx = %+v, %v", res, err)
	}
}

// TestRound55RemoteLocalAddChannelContract covers AddSingleChannel / AddBatchChannels
// error wrapping (typed SourceError), validation, defaults, and clone semantics.
func TestRound55RemoteLocalAddChannelContract(t *testing.T) {
	if err := AddSingleChannel(nil, model.Channel{}); err == nil {
		t.Fatal("AddSingleChannel(nil, ...) must fail")
	} else {
		round55SourceKind(t, err, model.ErrKindValidation)
	}
	if n, err := AddBatchChannels(nil, "#EXTM3U\n"); n != 0 || err == nil {
		t.Fatalf("AddBatchChannels(nil, ...) = %d, %v; want typed failure", n, err)
	} else {
		round55SourceKind(t, err, model.ErrKindValidation)
	}

	cfg := &model.Config{ID: "blank-add", Type: model.ConfigTypeBlank}
	cfg.NormalizeDefaults()

	err := AddSingleChannel(cfg, model.Channel{model.KeyURL: "javascript:alert(1)", model.KeyName: "bad"})
	if err == nil {
		t.Fatal("unsupported stream URL must fail")
	}
	round55SourceKind(t, err, model.ErrKindValidation)
	if len(cfg.Channels) != 0 {
		t.Fatalf("invalid channel must not be appended, got %+v", cfg.Channels)
	}

	original := model.Channel{model.KeyURL: "http://stream.example/live.ts"}
	if err := AddSingleChannel(cfg, original); err != nil {
		t.Fatalf("AddSingleChannel: %v", err)
	}
	got := cfg.Channels[0]
	if got[model.KeyName] != model.DefaultUntitledChannel {
		t.Fatalf("name default = %q", got[model.KeyName])
	}
	if got[model.KeyGroupTitle] != model.DefaultUncategorizedGroup {
		t.Fatalf("group default = %q", got[model.KeyGroupTitle])
	}
	if strings.TrimSpace(got[model.KeyEntryID]) == "" {
		t.Fatal("NormalizeDefaults must assign an entry ID")
	}
	if len(cfg.CategoryList) != 1 || cfg.CategoryList[0] != model.DefaultUncategorizedGroup {
		t.Fatalf("category list = %v", cfg.CategoryList)
	}
	if cfg.ChannelCount != 1 {
		t.Fatalf("channel count = %d", cfg.ChannelCount)
	}
	if len(original) != 1 {
		t.Fatalf("caller's channel map must stay unmutated, got %v", original)
	}

	n, err := AddBatchChannels(cfg, "#EXTM3U\n#EXTINF:-1,Batch Ch\nhttp://stream.example/batch.ts\n")
	if err != nil || n != 1 {
		t.Fatalf("AddBatchChannels = %d, %v", n, err)
	}
	if len(cfg.Channels) != 2 || cfg.Channels[1][model.KeyName] != "Batch Ch" {
		t.Fatalf("batch append = %+v", cfg.Channels)
	}
	if cfg.ChannelCount != 2 {
		t.Fatalf("channel count after batch = %d", cfg.ChannelCount)
	}
}

// TestRound55RemoteLocalImportLocalFile covers directory rejection, UTF-16LE and GBK
// decoding through the local import pipeline, and title fallback.
func TestRound55RemoteLocalImportLocalFile(t *testing.T) {
	dir := t.TempDir()

	if _, err := ImportLocalFile(dir, ""); err == nil {
		t.Fatal("importing a directory must fail")
	} else {
		round55SourceKind(t, err, model.ErrKindInvalidContent)
	}

	var le bytes.Buffer
	le.Write([]byte{0xFF, 0xFE}) // UTF-16LE BOM
	round55WriteUTF16LE(&le, "#EXTM3U\n#EXTINF:-1,台视新闻\nhttp://stream.example/tw.ts\n")
	utf16Path := filepath.Join(dir, "tw.m3u")
	if err := os.WriteFile(utf16Path, le.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := ImportLocalFile(utf16Path, "")
	if err != nil {
		t.Fatalf("UTF-16 import: %v", err)
	}
	if cfg.Title != "tw" {
		t.Fatalf("title fallback = %q", cfg.Title)
	}
	if cfg.Type != model.ConfigTypeLocal || cfg.AutoRefresh {
		t.Fatalf("local config type/autoRefresh = %q/%v", cfg.Type, cfg.AutoRefresh)
	}
	if len(cfg.Channels) != 1 || cfg.Channels[0][model.KeyName] != "台视新闻" {
		t.Fatalf("UTF-16 channel = %+v", cfg.Channels)
	}

	gbkName, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("央视频道"))
	if err != nil {
		t.Fatal(err)
	}
	gbkBody := append([]byte("#EXTM3U\n#EXTINF:-1,"), gbkName...)
	gbkBody = append(gbkBody, []byte("\nhttp://stream.example/cn.ts\n")...)
	gbkPath := filepath.Join(dir, "cn.m3u")
	if err := os.WriteFile(gbkPath, gbkBody, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg2, err := ImportLocalFile(gbkPath, "自定义标题")
	if err != nil {
		t.Fatalf("GBK import: %v", err)
	}
	if cfg2.Title != "自定义标题" {
		t.Fatalf("explicit title = %q", cfg2.Title)
	}
	if len(cfg2.Channels) != 1 || cfg2.Channels[0][model.KeyName] != "央视频道" {
		t.Fatalf("GBK channel = %+v", cfg2.Channels)
	}
}

// TestRound55RemoteLocalRefreshPreservesUserFlags verifies the refresh invariant:
// provider-owned metadata is replaced wholesale while user-owned flags and fields survive.
func TestRound55RemoteLocalRefreshPreservesUserFlags(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1,Flag Ch\nhttp://stream.example/f.ts\n")
	}))
	t.Cleanup(srv.Close)

	cfg := &model.Config{
		ID: "flags-1", Type: model.ConfigTypeRemote, RemoteURL: srv.URL,
		Title: "我的订阅", Selected: true,
		MetaData: map[string]string{"hide_group": "1", "fetch_with_headers": "0", "endpoint": "stale-provider"},
	}
	if err := RefreshConfig(context.Background(), srv.Client(), cfg, nil); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if cfg.MetaData["hide_group"] != "1" || cfg.MetaData["fetch_with_headers"] != "0" {
		t.Fatalf("user metadata flags lost: %v", cfg.MetaData)
	}
	if _, ok := cfg.MetaData["endpoint"]; ok {
		t.Fatalf("provider-owned metadata must be replaced, got %v", cfg.MetaData)
	}
	if cfg.Title != "我的订阅" || !cfg.Selected {
		t.Fatalf("user-owned fields changed: title=%q selected=%v", cfg.Title, cfg.Selected)
	}
	if cfg.Invalid {
		t.Fatal("successful refresh must clear the invalid flag")
	}
	if cfg.UpdatedAt.IsZero() {
		t.Fatal("successful refresh must bump UpdatedAt")
	}
	if len(cfg.Channels) != 1 || cfg.Channels[0][model.KeyName] != "Flag Ch" {
		t.Fatalf("refreshed channels = %+v", cfg.Channels)
	}
}
