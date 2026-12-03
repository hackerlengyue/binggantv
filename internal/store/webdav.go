package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"binggantv/internal/source"
)

const (
	// DefaultWebDAVRemotePath is the backup file name used when a WebDAVConfig leaves
	// RemotePath empty.
	DefaultWebDAVRemotePath = "binggantv-backup.json"

	// DefaultWebDAVTimeout bounds one WebDAV operation, including the body transfer.
	// Callers may pass a shorter context deadline; a longer one is still clamped by the
	// cloned client so a stalled server cannot hang the sync forever.
	DefaultWebDAVTimeout = 30 * time.Second
)

// WebDAV sync errors. The Settings UI maps these to translated messages, and the
// wrapped message stays useful in logs without ever containing credentials.
var (
	ErrWebDAVInvalidConfig = errors.New("WebDAV 配置无效")
	ErrWebDAVUnauthorized  = errors.New("WebDAV 认证失败")
	ErrWebDAVForbidden     = errors.New("WebDAV 服务器拒绝访问")
	ErrWebDAVNotFound      = errors.New("WebDAV 远程文件不存在")
	ErrWebDAVRequestFailed = errors.New("WebDAV 请求失败")
	ErrWebDAVNetwork       = errors.New("无法连接 WebDAV 服务器")
	ErrWebDAVTooLarge      = errors.New("WebDAV 备份文件超过大小上限")
)

// WebDAVConfig describes one WebDAV backup location. The endpoint is the folder URL
// (for example "https://dav.jianguoyun.com/dav/CookieTV/"); RemotePath is the backup
// file name inside it.
type WebDAVConfig struct {
	EndpointURL string
	Username    string
	Password    string
	RemotePath  string
}

// validated returns the parsed endpoint folder URL and the resolved backup file URL.
func (c WebDAVConfig) validated() (*url.URL, *url.URL, error) {
	if err := validateWebDAVCredentials(c.Username, c.Password); err != nil {
		return nil, nil, err
	}
	endpoint, err := parseWebDAVEndpoint(c.EndpointURL)
	if err != nil {
		return nil, nil, err
	}
	remote, err := normalizeWebDAVRemotePath(c.RemotePath)
	if err != nil {
		return nil, nil, err
	}
	return endpoint, buildWebDAVFileURL(endpoint, remote), nil
}

func webDAVConfigError(format string, args ...any) error {
	return fmt.Errorf("%w：%s", ErrWebDAVInvalidConfig, fmt.Sprintf(format, args...))
}

func parseWebDAVEndpoint(raw string) (*url.URL, error) {
	if hasControlChars(raw) {
		return nil, webDAVConfigError("服务器地址包含控制字符")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, webDAVConfigError("服务器地址不能为空")
	}
	if strings.ContainsRune(trimmed, '\\') {
		return nil, webDAVConfigError("服务器地址不能包含反斜杠")
	}
	if hasForbiddenURLScheme(trimmed) {
		return nil, webDAVConfigError("服务器地址使用了不支持的 URL 协议")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil {
		return nil, webDAVConfigError("服务器地址不是有效的 URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, webDAVConfigError("服务器地址必须是 http:// 或 https:// 地址")
	}
	if u.Host == "" || strings.TrimSpace(u.Hostname()) == "" {
		return nil, webDAVConfigError("服务器地址缺少主机名")
	}
	if u.User != nil {
		// Credentials belong in the separate username/password fields. Keeping them out
		// of the URL also keeps userinfo out of every transport error and redirect log.
		return nil, webDAVConfigError("服务器地址不能包含用户名或密码")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" || u.Opaque != "" {
		return nil, webDAVConfigError("服务器地址不能包含查询参数或片段")
	}
	if strings.HasSuffix(u.Host, ":") {
		return nil, webDAVConfigError("服务器地址端口无效")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil, webDAVConfigError("服务器地址端口无效")
		}
	}
	if hasPathTraversal(u.Path) {
		return nil, webDAVConfigError("服务器地址不能包含 .. 路径段")
	}
	// A canonical round-trip rejects input that net/url would silently rewrite, so the
	// address shown in Settings is the address the request actually uses.
	if u.String() != trimmed {
		return nil, webDAVConfigError("服务器地址格式不规范")
	}
	return u, nil
}

// normalizeWebDAVRemotePath keeps RemotePath a relative path below the endpoint folder.
// Absolute paths, empty segments, "." and ".." segments, control characters and URL
// delimiters are rejected so a restored or user-typed value cannot escape the folder.
func normalizeWebDAVRemotePath(raw string) (string, error) {
	if hasControlChars(raw) {
		return "", webDAVConfigError("远程文件名包含控制字符")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DefaultWebDAVRemotePath, nil
	}
	if strings.ContainsAny(trimmed, "\\?#") {
		return "", webDAVConfigError("远程文件名不能包含反斜杠、? 或 #")
	}
	trimmed = strings.Trim(trimmed, "/")
	if trimmed == "" {
		return "", webDAVConfigError("远程文件名不能为空")
	}
	if hasPathTraversal(trimmed) {
		return "", webDAVConfigError("远程文件名不能包含 .. 路径段")
	}
	for _, part := range strings.Split(trimmed, "/") {
		if part == "" || part == "." {
			return "", webDAVConfigError("远程文件名路径无效")
		}
	}
	return trimmed, nil
}

func validateWebDAVCredentials(username, password string) error {
	if hasControlChars(username) || hasControlChars(password) {
		return webDAVConfigError("用户名或密码包含控制字符")
	}
	if strings.ContainsRune(username, ':') {
		// RFC 7617 separates the user-id from the password with a colon.
		return webDAVConfigError("用户名不能包含冒号")
	}
	return nil
}

func buildWebDAVFileURL(endpoint *url.URL, remote string) *url.URL {
	fileURL := *endpoint
	fileURL.Path = strings.TrimRight(fileURL.Path, "/") + "/" + remote
	fileURL.RawPath = ""
	return &fileURL
}

// webDAVParentURL returns the collection URL holding fileURL, with a trailing slash so
// MKCOL creates a collection rather than a plain resource.
func webDAVParentURL(fileURL *url.URL) (*url.URL, bool) {
	path := strings.TrimSuffix(fileURL.Path, "/")
	idx := strings.LastIndex(path, "/")
	if idx < 0 {
		return nil, false
	}
	parentPath := path[:idx+1]
	if parentPath == "/" {
		return nil, false
	}
	parent := *fileURL
	parent.Path = parentPath
	parent.RawPath = ""
	return &parent, true
}

// webDAVHTTPClient clones base with the bounded default timeout and an origin-aware
// redirect policy. Authorization, Proxy-Authorization, Cookie and a custom Host are
// dropped as soon as a redirect leaves the initial origin (scheme, host or port), and
// stay dropped if the chain bounces back after leaving.
func webDAVHTTPClient(base *http.Client) *http.Client {
	if base == nil {
		base = &http.Client{}
	}
	cp := *base
	origCheck := base.CheckRedirect
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if origCheck != nil {
			if err := origCheck(req, via); err != nil {
				return err
			}
		} else if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if len(via) == 0 || req == nil || req.URL == nil {
			return nil
		}
		startOrigin := source.CanonicalOrigin(via[0].URL.String())
		same := startOrigin != "" && source.CanonicalOrigin(req.URL.String()) == startOrigin
		if same {
			for _, prev := range via[1:] {
				if prev == nil || prev.URL == nil || source.CanonicalOrigin(prev.URL.String()) != startOrigin {
					same = false
					break
				}
			}
		}
		if !same {
			req.Header.Del("Authorization")
			req.Header.Del("Proxy-Authorization")
			req.Header.Del("Cookie")
			req.Host = ""
			req.URL.User = nil
		}
		return nil
	}
	if cp.Timeout <= 0 || cp.Timeout > DefaultWebDAVTimeout {
		cp.Timeout = DefaultWebDAVTimeout
	}
	return &cp
}

func webDAVContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, DefaultWebDAVTimeout)
}

func newWebDAVRequest(ctx context.Context, method string, target *url.URL, cfg WebDAVConfig, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return nil, webDAVConfigError("请求构造失败")
	}
	req.Header.Set("User-Agent", source.DefaultUserAgent())
	if cfg.Username != "" || cfg.Password != "" {
		req.SetBasicAuth(cfg.Username, cfg.Password)
	}
	return req, nil
}

// doWebDAV sends req and scrubs the URL out of transport errors. Basic Auth lives in a
// header, never in the URL, so no credential can appear in the returned error.
func doWebDAV(client *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w：%w", ErrWebDAVNetwork, source.ScrubURLError(err))
	}
	return resp, nil
}

func webDAVDrainClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.CopyN(io.Discard, body, 4<<10)
	_ = body.Close()
}

func webDAVStatusError(status int) error {
	switch status {
	case http.StatusUnauthorized:
		return fmt.Errorf("%w（HTTP 401）", ErrWebDAVUnauthorized)
	case http.StatusForbidden:
		return fmt.Errorf("%w（HTTP 403）", ErrWebDAVForbidden)
	case http.StatusNotFound:
		return fmt.Errorf("%w（HTTP 404）", ErrWebDAVNotFound)
	default:
		return fmt.Errorf("%w（HTTP %d）", ErrWebDAVRequestFailed, status)
	}
}

func webDAVSuccess(status int) bool { return status >= 200 && status < 300 }

// TestWebDAVConnection probes the configured folder with OPTIONS (Depth is not required)
// and falls back to a Depth: 0 PROPFIND when a server does not implement OPTIONS.
func TestWebDAVConnection(ctx context.Context, client *http.Client, cfg WebDAVConfig) error {
	endpoint, _, err := cfg.validated()
	if err != nil {
		return err
	}
	ctx, cancel := webDAVContext(ctx)
	defer cancel()
	hc := webDAVHTTPClient(client)

	status, err := webDAVProbe(ctx, hc, cfg, endpoint, "OPTIONS")
	if err != nil {
		return err
	}
	if status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented {
		status, err = webDAVProbe(ctx, hc, cfg, endpoint, "PROPFIND")
		if err != nil {
			return err
		}
	}
	if webDAVSuccess(status) {
		return nil
	}
	return webDAVStatusError(status)
}

func webDAVProbe(ctx context.Context, client *http.Client, cfg WebDAVConfig, target *url.URL, method string) (int, error) {
	req, err := newWebDAVRequest(ctx, method, target, cfg, nil)
	if err != nil {
		return 0, err
	}
	if method == "PROPFIND" {
		req.Header.Set("Depth", "0")
		req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	}
	resp, err := doWebDAV(client, req)
	if err != nil {
		return 0, err
	}
	defer webDAVDrainClose(resp.Body)
	return resp.StatusCode, nil
}

// UploadWebDAVBackup PUTs payload to the configured backup file. A 409 Conflict means a
// parent collection is missing, so the immediate parent is created with one MKCOL and the
// PUT is retried once.
func UploadWebDAVBackup(ctx context.Context, client *http.Client, cfg WebDAVConfig, payload []byte) error {
	if len(payload) > MaxBackupBytes {
		return ErrWebDAVTooLarge
	}
	_, fileURL, err := cfg.validated()
	if err != nil {
		return err
	}
	ctx, cancel := webDAVContext(ctx)
	defer cancel()
	hc := webDAVHTTPClient(client)

	status, err := webDAVPut(ctx, hc, cfg, fileURL, payload)
	if err != nil {
		return err
	}
	if status == http.StatusConflict {
		if err := webDAVMkcolParent(ctx, hc, cfg, fileURL); err != nil {
			return err
		}
		status, err = webDAVPut(ctx, hc, cfg, fileURL, payload)
		if err != nil {
			return err
		}
	}
	if webDAVSuccess(status) {
		return nil
	}
	return webDAVStatusError(status)
}

func webDAVPut(ctx context.Context, client *http.Client, cfg WebDAVConfig, target *url.URL, payload []byte) (int, error) {
	req, err := newWebDAVRequest(ctx, http.MethodPut, target, cfg, bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := doWebDAV(client, req)
	if err != nil {
		return 0, err
	}
	defer webDAVDrainClose(resp.Body)
	return resp.StatusCode, nil
}

func webDAVMkcolParent(ctx context.Context, client *http.Client, cfg WebDAVConfig, fileURL *url.URL) error {
	parent, ok := webDAVParentURL(fileURL)
	if !ok {
		return webDAVStatusError(http.StatusConflict)
	}
	req, err := newWebDAVRequest(ctx, "MKCOL", parent, cfg, nil)
	if err != nil {
		return err
	}
	resp, err := doWebDAV(client, req)
	if err != nil {
		return err
	}
	defer webDAVDrainClose(resp.Body)
	// 405 means the collection already exists; the retried PUT decides the outcome.
	if webDAVSuccess(resp.StatusCode) || resp.StatusCode == http.StatusMethodNotAllowed {
		return nil
	}
	return webDAVStatusError(resp.StatusCode)
}

// DownloadWebDAVBackup GETs the configured backup file, bounded by the same size cap the
// local importer enforces. The body is never copied into a second buffer.
func DownloadWebDAVBackup(ctx context.Context, client *http.Client, cfg WebDAVConfig) ([]byte, error) {
	return downloadWebDAVBackup(ctx, client, cfg, MaxBackupBytes)
}

func downloadWebDAVBackup(ctx context.Context, client *http.Client, cfg WebDAVConfig, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 || maxBytes > MaxBackupBytes {
		maxBytes = MaxBackupBytes
	}
	_, fileURL, err := cfg.validated()
	if err != nil {
		return nil, err
	}
	ctx, cancel := webDAVContext(ctx)
	defer cancel()
	hc := webDAVHTTPClient(client)

	req, err := newWebDAVRequest(ctx, http.MethodGet, fileURL, cfg, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := doWebDAV(hc, req)
	if err != nil {
		return nil, err
	}
	defer webDAVDrainClose(resp.Body)
	if !webDAVSuccess(resp.StatusCode) {
		return nil, webDAVStatusError(resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return nil, ErrWebDAVTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w：%w", ErrWebDAVNetwork, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, ErrWebDAVTooLarge
	}
	return data, nil
}
