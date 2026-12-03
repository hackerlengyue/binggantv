package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/net/idna"

	"binggantv/internal/model"
	"binggantv/internal/netx"
	"binggantv/internal/parser/m3u"
)

const maxPlaylistBytes = 64 << 20 // 64 MiB hard cap

// errPlaylistTooLarge indicates an input exceeded maxPlaylistBytes instead of silently truncating.
var errPlaylistTooLarge = errors.New("播放列表体积超过上限")

// readLimitedReadChunk is the initial buffer size for a bounded playlist read.
const readLimitedReadChunk = 32 << 10

// readLimitedStrict uses the playlist size cap when no positive limit is supplied.
func readLimitedStrict(r io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = maxPlaylistBytes
	}
	return readLimitedAtMost(r, limit)
}

// readLimitedAtMost accepts a zero budget and keeps buffer capacity at or below
// the limit. A separate one-byte probe avoids growing a full buffer or
// overflowing the limit when checking for extra data.
func readLimitedAtMost(r io.Reader, limit int64) ([]byte, error) {
	return readLimitedAtMostGrow(r, limit, nil)
}

// readLimitedAtMostGrow is readLimitedAtMost with a growth hook. grow runs
// before every reallocation with the capacity still live and the capacity about
// to be allocated, so a caller that reserves memory can charge the transient
// peak (both buffers are live during the copy) instead of only the final size.
// A non-nil error aborts the read without allocating the larger buffer.
func readLimitedAtMostGrow(r io.Reader, limit int64, grow func(prevCap, nextCap int64) error) ([]byte, error) {
	buf := make([]byte, 0, min(int64(readLimitedReadChunk), limit))
	for int64(len(buf)) < limit {
		if len(buf) == cap(buf) {
			// Probe one byte before reserving a larger buffer. A multipart part
			// that ended exactly on the previous buffer boundary returns io.EOF
			// here, so a caller charging the transient growth peak is never
			// asked to reserve memory for payload that does not exist.
			var probe [1]byte
			n, perr := r.Read(probe[:])
			if n == 0 {
				switch {
				case perr == nil:
					continue
				case errors.Is(perr, io.EOF):
					return buf, nil
				default:
					return nil, perr
				}
			}
			capacity := int64(cap(buf))
			grown := capacity + min(capacity, limit-capacity)
			if grow != nil {
				if err := grow(capacity, grown); err != nil {
					return nil, err
				}
			}
			next := make([]byte, len(buf), grown)
			copy(next, buf)
			next = append(next, probe[0])
			buf = next
			if perr != nil {
				if errors.Is(perr, io.EOF) {
					return buf, nil
				}
				return nil, perr
			}
			continue
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			if errors.Is(err, io.EOF) {
				return buf, nil
			}
			return nil, err
		}
	}
	var extra [1]byte
	for {
		n, err := r.Read(extra[:])
		if n > 0 {
			return nil, fmt.Errorf("%w（最大 %d MiB）", errPlaylistTooLarge, limit>>20)
		}
		if errors.Is(err, io.EOF) {
			return buf, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

var completeByteRange = regexp.MustCompile(`(?i)^bytes 0+-([0-9]+)/([0-9]+)$`)

var errIncompleteRange = errors.New("响应的 Content-Range 无效或内容不完整")

// CheckCompleteResponseBody rejects partial range metadata and checks the body
// length as the caller reads it. Call before decoding any HTTP content coding.
func CheckCompleteResponseBody(resp *http.Response) error {
	size, err := completeResponseRangeSize(resp.Header.Values("Content-Range"))
	if err != nil {
		return err
	}
	if !resp.Uncompressed {
		if size == 0 {
			size = resp.ContentLength
		} else if resp.ContentLength >= 0 && resp.ContentLength != size {
			return errIncompleteRange
		}
		if size > 0 {
			resp.Body = &lengthCheckedBody{ReadCloser: resp.Body, remaining: size}
		}
	}
	return nil
}

// completeResponseRangeSize returns zero if no Content-Range was supplied.
func completeResponseRangeSize(values []string) (int64, error) {
	if len(values) == 0 {
		return 0, nil
	}
	if len(values) != 1 {
		return 0, errIncompleteRange
	}
	parts := completeByteRange.FindStringSubmatch(strings.Trim(values[0], " \t"))
	if parts == nil {
		return 0, errIncompleteRange
	}
	end, endErr := strconv.ParseInt(parts[1], 10, 64)
	size, sizeErr := strconv.ParseInt(parts[2], 10, 64)
	if endErr != nil || sizeErr != nil || size <= 0 || end != size-1 {
		return 0, errIncompleteRange
	}
	return size, nil
}

type lengthCheckedBody struct {
	io.ReadCloser
	remaining int64
}

func (b *lengthCheckedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.remaining -= int64(n)
	if b.remaining < 0 || (err == io.EOF && b.remaining != 0) {
		return n, errors.New("响应体长度与声明长度不一致")
	}
	return n, err
}

func requestCompleteResponse(req *http.Request) {
	req.Header.Del("Range")
	// Decode gzip here so Content-Range can be checked against the wire bytes.
	if req.Header.Get("Accept-Encoding") == "" {
		req.Header.Set("Accept-Encoding", "gzip")
	}
}

// FetchRemote downloads and parses a remote M3U/TXT subscription URL.
func FetchRemote(ctx context.Context, client *http.Client, rawURL string, headers map[string]string) (*model.PlaylistResult, error) {
	ctx, cancel := playlistDownloadContext(ctx)
	defer cancel()
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: "请先输入直播源地址"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: "直播源地址格式不正确", Err: scrubURLError(err)}
	}
	ApplyHeaders(req, headers, "")
	requestCompleteResponse(req)

	resp, err := doSourceRequest(client, req, true)
	if err != nil {
		return nil, downloadError("", "", scrubURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	// Only a complete 200 OK body may replace the stored playlist: a 206 Partial Content
	// range response would parse as a valid but truncated M3U and silently drop channels.
	if resp.StatusCode != http.StatusOK {
		return nil, &model.SourceError{Kind: model.ErrKindHTTPStatus, StatusCode: resp.StatusCode}
	}
	if err := CheckCompleteResponseBody(resp); err != nil {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Detail: err.Error(), Err: err}
	}
	if err := netx.DecodeGzipResponse(resp); err != nil {
		return nil, downloadError("", "", scrubURLError(err))
	}

	raw, err := readLimitedStrict(resp.Body, maxPlaylistBytes)
	if err != nil {
		if errors.Is(err, errPlaylistTooLarge) {
			return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Detail: err.Error(), Err: err}
		}
		return nil, downloadError("", "", scrubURLError(err))
	}

	if isHLSSingleStreamPlaylist(raw) {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Detail: "返回内容为单个 HLS 流而非频道列表"}
	}

	base := req.URL
	if resp.Request != nil && resp.Request.URL != nil {
		base = resp.Request.URL
	}
	res, err := m3u.ParseBytesWithBase(raw, base)
	if err != nil {
		return nil, err
	}
	if len(res.URLTvgs) > 0 {
		res.URLTvgs = resolvePlaylistURLTvgs(base, res.URLTvgs)
	}
	return res, nil
}

func resolvePlaylistURLTvgs(base *url.URL, rawURLs []string) []string {
	canResolve := base != nil && CanonicalOrigin(base.String()) != ""
	resolved := make([]string, 0, len(rawURLs))
	seen := make(map[string]struct{}, len(rawURLs))
	for _, entry := range rawURLs {
		if strings.ContainsRune(entry, '\\') || strings.IndexFunc(entry, unicode.IsControl) >= 0 {
			continue
		}
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		endpoint, err := url.Parse(trimmed)
		if err != nil {
			continue
		}
		out := trimmed
		if !endpoint.IsAbs() {
			if !canResolve {
				continue
			}
			out = base.ResolveReference(endpoint).String()
		}
		if !m3u.IsValidHTTPURL(out) {
			continue
		}
		if _, dup := seen[out]; dup {
			continue
		}
		seen[out] = struct{}{}
		resolved = append(resolved, out)
	}
	return resolved
}

func isRemotePlaylistShareHost(host string) bool {
	host = strings.TrimSpace(host)
	if strings.ContainsFunc(host, func(r rune) bool { return r > unicode.MaxASCII }) {
		ascii, err := idna.Lookup.ToASCII(host)
		if err != nil || ascii == "" {
			return true
		}
		host = ascii
	}
	return strings.ContainsAny(host, `.:\`) ||
		strings.ContainsFunc(host, func(r rune) bool { return r < 0x20 || r == 0x7f }) ||
		parseHostIP(strings.ToLower(host)).IsValid()
}

func isRemotePlaylistSharePath(filePath string) bool {
	normalized := strings.ReplaceAll(filePath, `\`, "/")
	if !strings.HasPrefix(normalized, "//") {
		return false
	}
	host, rest, _ := strings.Cut(strings.TrimLeft(normalized, "/"), "/")
	if host == "?" || host == "." {
		namespace, rest, _ := strings.Cut(strings.TrimLeft(rest, "/"), "/")
		if !strings.EqualFold(namespace, "UNC") {
			return false
		}
		host, _, _ = strings.Cut(strings.TrimLeft(rest, "/"), "/")
	}
	return isRemotePlaylistShareHost(host)
}

// ImportLocalFile reads and parses a local .m3u / .m3u8 / .txt file into a Config.
func ImportLocalFile(filePath, title string) (*model.Config, error) {
	const remoteShareDetail = "不支持从远程共享主机导入播放列表"
	if len(filePath) >= 5 && strings.EqualFold(filePath[:5], "file:") {
		u, ok := model.LocalFileURL(filePath, nil)
		if ok && isRemotePlaylistShareHost(u.Host) {
			return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Detail: remoteShareDetail}
		}
		if !ok || (u.Host != "" && runtime.GOOS != "windows") {
			return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Detail: "无效的本地播放列表地址"}
		}
		filePath = u.Path
		if u.Host != "" {
			filePath = "//" + u.Host + filePath
		} else if runtime.GOOS == "windows" && len(filePath) >= 4 && filePath[2:4] == ":/" {
			filePath = filePath[1:]
		}
		filePath = filepath.FromSlash(filePath)
	}
	if isRemotePlaylistSharePath(filePath) {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Detail: remoteShareDetail}
	}
	filePath, err := filepath.Abs(filePath)
	if err != nil {
		return nil, err
	}
	playlistPath := filepath.ToSlash(filePath)
	if runtime.GOOS == "windows" && strings.HasPrefix(playlistPath, "//?/") {
		rest := playlistPath[len("//?/"):]
		switch {
		case len(rest) >= 4 && strings.EqualFold(rest[:4], "UNC/"):
			playlistPath = "//" + rest[4:]
		case len(rest) >= 3 && rest[1:3] == ":/":
			playlistPath = rest
		}
	}
	base, ok := model.LocalFileURL(playlistPath, nil)
	if !ok {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Detail: "无效的本地播放列表路径"}
	}
	if isRemotePlaylistShareHost(base.Host) {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Detail: remoteShareDetail}
	}
	info, err := os.Stat(filePath)
	if err != nil {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Detail: fmt.Sprintf("无法读取本地文件：%v", err), Err: err}
	}
	if info.IsDir() {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Detail: "无法读取本地文件：所选路径是一个文件夹，请选择播放列表文件"}
	}
	if !info.Mode().IsRegular() {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Detail: "请选择普通播放列表文件"}
	}
	if info.Size() > maxPlaylistBytes {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Detail: fmt.Sprintf("本地文件体积超过上限（最大 %d MiB）", maxPlaylistBytes>>20)}
	}
	f, err := os.Open(filePath)
	if err != nil {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Detail: fmt.Sprintf("无法读取本地文件：%v", err), Err: err}
	}
	defer f.Close()
	raw, err := readLimitedStrict(f, maxPlaylistBytes)
	if err != nil {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Detail: err.Error(), Err: err}
	}
	if strings.TrimSpace(title) == "" {
		base := filepath.Base(filePath)
		title = strings.TrimSuffix(base, filepath.Ext(base))
	}
	return importLocalPlaylist(title, raw, base)
}

// ImportLocalBytes parses uploaded or pasted raw bytes into a local Config.
func ImportLocalBytes(title string, raw []byte) (*model.Config, error) {
	return importLocalPlaylist(title, raw, nil)
}

func importLocalPlaylist(title string, raw []byte, base *url.URL) (*model.Config, error) {
	if isHLSSingleStreamPlaylist(raw) {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Detail: "所选文件为单个 HLS 流而非频道列表"}
	}
	res, err := m3u.ParseBytesWithBase(raw, base)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(title) == "" {
		title = "本地配置"
	}
	cfg := &model.Config{
		Title:         strings.TrimSpace(title),
		Type:          model.ConfigTypeLocal,
		Channels:      res.Channels,
		CategoryList:  res.Categories,
		URLTvgs:       res.URLTvgs,
		Catchup:       res.Catchup,
		CatchupSource: res.CatchupSource,
		AutoRefresh:   false, // Local configs do not auto-refresh via URL.
	}
	cfg.NormalizeDefaults()
	return cfg, nil
}

// NewBlankConfig creates an empty blank config (optionally pre-seeded with one channel).
func NewBlankConfig(title string, initialChannel *model.Channel) *model.Config {
	if strings.TrimSpace(title) == "" {
		title = "空白配置"
	}
	cfg := &model.Config{
		Title: strings.TrimSpace(title),
		Type:  model.ConfigTypeBlank,
	}
	if initialChannel != nil && initialChannel.URL() != "" {
		ch := initialChannel.Clone()
		if strings.TrimSpace(ch[model.KeyName]) == "" {
			ch[model.KeyName] = model.DefaultUntitledChannel
		}
		if strings.TrimSpace(ch[model.KeyGroupTitle]) == "" {
			ch[model.KeyGroupTitle] = model.DefaultUncategorizedGroup
		}
		ch.EnsureKey()
		cfg.Channels = []model.Channel{ch}
	}
	cfg.NormalizeDefaults()
	return cfg
}

// hasStalkerPlaybackIdentity reports whether ch carries a complete, valid
// Stalker playback identity that can resolve its stream URL at playback time:
// a cmd, an HTTP(S) portal address and a well-formed MAC. An incomplete
// snapshot still requires an ordinary supported stream URL.
func hasStalkerPlaybackIdentity(ch model.Channel) bool {
	cmd := strings.TrimSpace(ch[model.KeyStalkerCmd])
	portal := strings.TrimSpace(ch[model.KeyStalkerPortal])
	mac := strings.TrimSpace(ch[model.KeyStalkerMAC])
	if cmd == "" || portal == "" || mac == "" {
		return false
	}
	if strings.IndexFunc(cmd, unicode.IsControl) >= 0 || strings.ContainsRune(cmd, '\\') || !m3u.IsValidHTTPURL(portal) {
		return false
	}
	normalized := normalizeMAC(mac)
	if len(normalized) != 17 {
		return false
	}
	for i, r := range normalized {
		if i%3 == 2 {
			if r != ':' {
				return false
			}
			continue
		}
		if !(r >= '0' && r <= '9' || r >= 'A' && r <= 'F') {
			return false
		}
	}
	return true
}

// AddSingleChannel validates and appends a single channel to an existing Config.
func AddSingleChannel(cfg *model.Config, ch model.Channel) error {
	if cfg == nil {
		return &model.SourceError{Kind: model.ErrKindValidation, Detail: "配置为空"}
	}
	// A Stalker snapshot may legitimately have no static URL: its stream is
	// resolved from the portal at playback. Only an empty URL is exempt; a
	// non-empty but unsupported spelling is still rejected.
	if !m3u.IsSupportedStreamURL(ch.URL()) && !(ch.URL() == "" && hasStalkerPlaybackIdentity(ch)) {
		return &model.SourceError{
			Kind:   model.ErrKindValidation,
			Detail: "频道链接必须以 http/https/rtp/rtsp/rtmp/udp 开头",
		}
	}
	cp := ch.Clone()
	if strings.TrimSpace(cp[model.KeyName]) == "" {
		cp[model.KeyName] = model.DefaultUntitledChannel
	}
	if strings.TrimSpace(cp[model.KeyGroupTitle]) == "" {
		cp[model.KeyGroupTitle] = model.DefaultUncategorizedGroup
	}
	cp.EnsureKey()
	cfg.Channels = append(cfg.Channels, cp)
	cfg.CategoryList = model.MergeCategoriesPreservingExisting(cfg.CategoryList, cfg.Channels)
	cfg.NormalizeDefaults()
	return nil
}

// AddBatchChannels parses an M3U/TXT snippet and appends all channels into cfg.
func AddBatchChannels(cfg *model.Config, snippet string) (int, error) {
	if cfg == nil {
		return 0, &model.SourceError{Kind: model.ErrKindValidation, Detail: "配置为空"}
	}
	if isHLSSingleStreamPlaylist([]byte(snippet)) {
		return 0, &model.SourceError{Kind: model.ErrKindInvalidContent, Detail: "输入内容为单个 HLS 流而非频道列表"}
	}
	res, err := m3u.ParseString(snippet)
	if err != nil {
		return 0, err
	}
	if cfg.Type != model.ConfigTypeLocal && cfg.Type != model.ConfigTypeBlank {
		// A remote config must not persist artwork paths that resolve on this
		// machine: strip non-HTTP(S) logos from every added route.
		for _, ch := range res.Channels {
			stripNonHTTPChannelLogo(ch)
			if subs := ch.SubChannels(); len(subs) > 0 {
				for _, sub := range subs {
					stripNonHTTPChannelLogo(sub)
				}
				ch.SetSubChannels(subs)
			}
		}
	}
	cfg.Channels = append(cfg.Channels, res.Channels...)
	cfg.CategoryList = model.MergeCategoriesPreservingExisting(cfg.CategoryList, cfg.Channels)
	cfg.NormalizeDefaults()
	return len(res.Channels), nil
}
