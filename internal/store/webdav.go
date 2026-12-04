package store

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"binggantv/internal/source"

	"golang.org/x/text/encoding/charmap"
)

const (
	// DefaultWebDAVRemotePath is the backup file name used when a WebDAVConfig leaves
	// RemotePath empty.
	DefaultWebDAVRemotePath = "binggantv-backup.json"

	// DefaultWebDAVTimeout bounds one WebDAV operation, including the body transfer.
	// Callers may pass a shorter context deadline; a longer one is still clamped to this
	// cap and the whole PUT -> MKCOL -> PUT sequence shares one deadline.
	DefaultWebDAVTimeout = 30 * time.Second

	// maxWebDAVProbeResponseBytes bounds the multistatus document the connection probe
	// parses. A folder listing is small; a server that streams gigabytes to a PROPFIND is
	// not a usable WebDAV target and must not be buffered.
	maxWebDAVProbeResponseBytes = 256 << 10

	// webDAVProbeRequestXML is the minimal DAV propfind body. Sending a body matters:
	// strict servers answer a body-less PROPFIND with 400 Bad Request.
	webDAVProbeRequestXML = `<?xml version="1.0" encoding="utf-8"?><d:propfind xmlns:d="DAV:"><d:prop><d:resourcetype/></d:prop></d:propfind>`
)

// WebDAV sync errors. The Settings UI maps these to translated messages, and the
// wrapped message stays useful in logs without ever containing credentials.
var (
	ErrWebDAVInvalidConfig    = errors.New("WebDAV 配置无效")
	ErrWebDAVUnauthorized     = errors.New("WebDAV 认证失败")
	ErrWebDAVForbidden        = errors.New("WebDAV 服务器拒绝访问")
	ErrWebDAVNotFound         = errors.New("WebDAV 远程文件不存在")
	ErrWebDAVEndpointNotFound = errors.New("WebDAV 远程文件夹不存在")
	ErrWebDAVRequestFailed    = errors.New("WebDAV 请求失败")
	ErrWebDAVNetwork          = errors.New("无法连接 WebDAV 服务器")
	ErrWebDAVTooLarge         = errors.New("WebDAV 备份文件超过大小上限")
	ErrWebDAVUnsafeRedirect   = errors.New("WebDAV 服务器返回了不安全的跳转")
	ErrWebDAVNotWebDAV        = errors.New("服务器不是有效的 WebDAV 服务")
)

// WebDAVStatusError carries the terminal HTTP status of a rejected WebDAV request so
// the Settings UI can report the status itself instead of translating a generic
// transport error into a backup-validation message.
type WebDAVStatusError struct {
	kind   error
	Status int
}

func (e *WebDAVStatusError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("%s（HTTP %d）", e.kind.Error(), e.Status)
}

func (e *WebDAVStatusError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.kind
}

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
	u.Scheme = strings.ToLower(u.Scheme)
	// IPv6 zone identifiers are case-sensitive interface names.
	host, zone, hasZone := strings.Cut(u.Host, "%")
	if hasZone && strings.HasPrefix(host, "[") {
		u.Host = strings.ToLower(host) + "%" + zone
	} else {
		u.Host = strings.ToLower(u.Host)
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
	if u.RawQuery != "" || u.ForceQuery || strings.ContainsRune(trimmed, '#') || u.Opaque != "" {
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
	if strings.Contains(u.Path, "//") || slices.Contains(strings.Split(u.Path, "/"), ".") {
		return nil, webDAVConfigError("服务器地址格式不规范")
	}
	// The file URL is rebuilt from the decoded path. A percent-encoded separator would
	// silently change the collection the request addresses, so reject it outright rather
	// than guessing how the server decodes it.
	if hasEncodedPathSeparator(u.RawPath) || hasEncodedPathSeparator(u.EscapedPath()) {
		return nil, webDAVConfigError("服务器地址不能包含编码后的路径分隔符")
	}
	// Reparse the canonical spelling so user-entered spaces and Unicode can be escaped.
	canonical := u.String()
	parsed, err := url.Parse(canonical)
	if err != nil || parsed.Host != u.Host || parsed.Path != u.Path || parsed.String() != canonical {
		return nil, webDAVConfigError("服务器地址格式不规范")
	}
	return parsed, nil
}

func hasEncodedPathSeparator(escaped string) bool {
	lower := strings.ToLower(escaped)
	return strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c")
}

// NormalizeWebDAVRemotePath keeps RemotePath a relative path below the endpoint folder.
// Absolute paths, empty segments, "." and ".." segments, control characters and URL
// delimiters are rejected so a restored or user-typed value cannot escape the folder.
// The exported wrapper lets the Settings page show and persist the same value the
// request builder uses.
func NormalizeWebDAVRemotePath(raw string) (string, error) {
	return normalizeWebDAVRemotePath(raw)
}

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
	if hasEncodedPathSeparator(trimmed) {
		return "", webDAVConfigError("远程文件名不能包含编码后的路径分隔符")
	}
	// A leading or trailing slash is a common input habit; normalize it away instead of
	// failing, so "/backup.json" and "backup.json" name the same file everywhere.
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
	// Encoded separators are rejected by validation, so rebuilding the escaped path from
	// the decoded one cannot move the resource into a different collection.
	fileURL.RawPath = ""
	return &fileURL
}

// webDAVCollectionChain lists the collections an upload may have to create before the
// backup file can be written, from the configured endpoint folder down to the file's
// immediate parent. The root ("/") is never created: it belongs to the server.
func webDAVCollectionChain(endpoint, fileURL *url.URL) []*url.URL {
	if endpoint == nil || fileURL == nil {
		return nil
	}
	base := strings.TrimRight(endpoint.Path, "/") + "/"
	dir := fileURL.Path
	if idx := strings.LastIndex(dir, "/"); idx >= 0 {
		dir = dir[:idx]
	} else {
		dir = ""
	}
	if dir != "" && !strings.HasSuffix(dir, "/") {
		dir += "/"
	}
	if !strings.HasPrefix(dir, base) {
		return nil
	}
	makeURL := func(path string) *url.URL {
		u := *endpoint
		u.Path = path
		u.RawPath = ""
		return &u
	}
	var chain []*url.URL
	if base != "/" {
		chain = append(chain, makeURL(base))
	}
	rest := strings.TrimSuffix(strings.TrimPrefix(dir, base), "/")
	if rest != "" {
		prefix := base
		for _, segment := range strings.Split(rest, "/") {
			if segment == "" {
				continue
			}
			prefix += segment + "/"
			chain = append(chain, makeURL(prefix))
		}
	}
	return chain
}

// webDAVHTTPClient clones base with the bounded default timeout and a redirect policy
// suited to a WebDAV sync client:
//   - A cross-origin redirect is refused for PUT/MKCOL/PROPFIND, so the backup body (and
//     its Basic auth) can never be replayed to a foreign origin.
//   - A redirect that changes the request method is refused, so a 301/302/303 cannot
//     turn an upload into a GET that the server answers with 200.
//   - Restricted redirect targets must match the configured restricted hostname.
//     Public endpoints also use a dial guard to check resolved addresses.
//   - HTTPS endpoints may only redirect to HTTPS.
//   - Same-origin redirects keep Basic auth; any allowed cross-origin GET drops
//     Authorization, Proxy-Authorization, Cookie and a custom Host.
//
// The returned cleanup closes idle connections only on transports owned by this call.
func webDAVHTTPClient(base *http.Client, endpoint *url.URL) (*http.Client, func()) {
	if base == nil {
		base = &http.Client{}
	}
	cp := *base
	origCheck := base.CheckRedirect
	var endpointHost string
	if endpoint != nil {
		endpointHost = source.NormalizeMediaHost(endpoint.Hostname())
	}
	endpointPublic := endpointHost != "" && !source.IsRestrictedMediaHost(endpointHost)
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
		original := via[0]
		if original == nil || original.URL == nil {
			return nil
		}
		startOrigin := source.CanonicalOrigin(original.URL.String())
		sameOrigin := startOrigin != "" && source.CanonicalOrigin(req.URL.String()) == startOrigin
		if sameOrigin {
			for _, prev := range via[1:] {
				if prev == nil || prev.URL == nil || source.CanonicalOrigin(prev.URL.String()) != startOrigin {
					sameOrigin = false
					break
				}
			}
		}
		upload := original.Method != http.MethodGet && original.Method != http.MethodHead
		if !sameOrigin && upload {
			return fmt.Errorf("%w：拒绝跨源上传重定向", ErrWebDAVUnsafeRedirect)
		}
		if upload && req.Method != original.Method {
			return fmt.Errorf("%w：拒绝改变请求方法的重定向", ErrWebDAVUnsafeRedirect)
		}
		if endpoint != nil && strings.EqualFold(endpoint.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
			return fmt.Errorf("%w：拒绝降级到非 HTTPS 地址", ErrWebDAVUnsafeRedirect)
		}
		targetHost := source.NormalizeMediaHost(req.URL.Hostname())
		if targetHost == "" || (source.IsRestrictedMediaHost(targetHost) && (endpointPublic || targetHost != endpointHost)) {
			return fmt.Errorf("%w：拒绝跳转到受限地址", ErrWebDAVUnsafeRedirect)
		}
		if !sameOrigin {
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
	if endpointPublic && !source.IsRestrictedDialGuarded(&cp) {
		guarded := source.WithRestrictedDialGuard(&cp)
		if source.IsRestrictedDialGuarded(guarded) {
			return guarded, guarded.CloseIdleConnections
		}
	}
	return &cp, func() {}
}

// webDAVContext gives one WebDAV operation (for example the whole PUT -> MKCOL -> PUT
// upload sequence) a single 30-second budget. A caller deadline that is already sooner
// is preserved; a later one is clamped, so a stalled server cannot stretch one sync
// across several per-request timeouts.
func webDAVContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= DefaultWebDAVTimeout {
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
// header, never in the URL, so no credential can appear in the returned error. Redirect
// policy failures keep their own sentinel and stay distinguishable from network errors,
// while the wrapped *url.Error preserves cancellation and deadline classification.
func doWebDAV(client *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, ErrWebDAVUnsafeRedirect) {
			return nil, source.ScrubURLError(err)
		}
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
	kind := ErrWebDAVRequestFailed
	switch status {
	case http.StatusUnauthorized:
		kind = ErrWebDAVUnauthorized
	case http.StatusForbidden:
		kind = ErrWebDAVForbidden
	case http.StatusNotFound:
		kind = ErrWebDAVNotFound
	}
	return &WebDAVStatusError{kind: kind, Status: status}
}

func webDAVEndpointStatusError(status int) error {
	if status == http.StatusNotFound {
		return &WebDAVStatusError{kind: ErrWebDAVEndpointNotFound, Status: status}
	}
	return webDAVStatusError(status)
}

func webDAVSuccess(status int) bool { return status >= 200 && status < 300 }

// TestWebDAVConnection probes the configured folder with an authenticated Depth: 0
// PROPFIND. OPTIONS is deliberately not used: ordinary HTTP servers answer it with 200
// without being WebDAV or checking credentials, which used to report a false success.
// The reply must contain a DAV multistatus whose XML names the collection.
func TestWebDAVConnection(ctx context.Context, client *http.Client, cfg WebDAVConfig) error {
	endpoint, _, err := cfg.validated()
	if err != nil {
		return err
	}
	ctx, cancel := webDAVContext(ctx)
	defer cancel()
	hc, cleanup := webDAVHTTPClient(client, endpoint)
	defer cleanup()

	return webDAVProbeCollection(ctx, hc, cfg, endpoint, false)
}

func webDAVProbeCollection(ctx context.Context, client *http.Client, cfg WebDAVConfig, collection *url.URL, requireCollection bool) error {
	target := *collection
	if !strings.HasSuffix(target.Path, "/") {
		target.Path += "/"
	}
	target.RawPath = ""
	req, err := newWebDAVRequest(ctx, "PROPFIND", &target, cfg, strings.NewReader(webDAVProbeRequestXML))
	if err != nil {
		return err
	}
	req.Header.Set("Depth", "0")
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	resp, err := doWebDAV(client, req)
	if err != nil {
		return err
	}
	defer webDAVDrainClose(resp.Body)
	switch resp.StatusCode {
	case http.StatusMultiStatus:
		return webDAVValidateMultistatusWith(resp.Body, &target, requireCollection)
	case http.StatusOK:
		// Some servers use 200 for a DAV response. A plain HTTP 200 still
		// lacks the DAV document needed to confirm this is a collection.
		if err := webDAVValidateMultistatusWith(resp.Body, &target, requireCollection); err == nil {
			return nil
		}
	}
	if webDAVSuccess(resp.StatusCode) {
		return &WebDAVStatusError{kind: ErrWebDAVNotWebDAV, Status: resp.StatusCode}
	}
	return webDAVEndpointStatusError(resp.StatusCode)
}

func webDAVDefaultPort(scheme string) string {
	switch strings.ToLower(scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func webDAVEffectivePort(u *url.URL, fallbackScheme string) string {
	if u == nil {
		return ""
	}
	if p := u.Port(); p != "" {
		return p
	}
	scheme := u.Scheme
	if scheme == "" {
		scheme = fallbackScheme
	}
	return webDAVDefaultPort(scheme)
}

func normalizeWebDAVHrefPath(p string) string {
	if p == "/" {
		return "/"
	}
	return strings.TrimSuffix(p, "/")
}

func webDAVHrefMatchesTarget(rawHref string, target *url.URL) bool {
	if target == nil {
		return false
	}
	rawHref = strings.TrimSpace(rawHref)
	if rawHref == "" {
		return false
	}
	u, err := url.Parse(rawHref)
	if err != nil || u.Opaque != "" {
		return false
	}
	if u.Fragment != "" || u.RawQuery != target.RawQuery {
		return false
	}
	if u.Scheme != "" && u.Host == "" {
		return false
	}
	if u.Scheme != "" && !strings.EqualFold(u.Scheme, target.Scheme) {
		return false
	}
	if u.Host != "" && (!strings.EqualFold(u.Hostname(), target.Hostname()) || webDAVEffectivePort(u, target.Scheme) != webDAVEffectivePort(target, target.Scheme)) {
		return false
	}
	if strings.Contains(strings.ToLower(u.RawPath), "%2f") {
		return false
	}
	hrefPath := u.Path
	if hrefPath == "" && u.Host != "" {
		hrefPath = "/"
	}
	if !strings.HasPrefix(hrefPath, "/") {
		return false
	}
	return normalizeWebDAVHrefPath(hrefPath) == normalizeWebDAVHrefPath(target.Path)
}

type webDAVResourceType struct {
	Collection *struct{} `xml:"DAV: collection"`
}

type webDAVPropstat struct {
	Status       string              `xml:"DAV: status"`
	ResourceType *webDAVResourceType `xml:"DAV: prop>resourcetype"`
}

func webDAVStatusCode(text string) string {
	fields := strings.Fields(text)
	if len(fields) >= 2 {
		code := fields[1]
		if len(code) == 3 && strings.Trim(code, "0123456789") == "" {
			return code
		}
	}
	return ""
}

// webDAVValidateMultistatus parses the bounded response body and checks that it is a DAV
// multistatus with at least one resource, whose statuses (when present) include a 2xx.
// A multistatus that only carries an error status means the folder itself is unusable.
func webDAVValidateMultistatus(body io.Reader) error {
	return webDAVValidateMultistatusWith(body, nil, false)
}

func webDAVValidateMultistatusWith(body io.Reader, target *url.URL, requireCollection bool) error {
	if body == nil {
		return fmt.Errorf("%w：响应为空", ErrWebDAVRequestFailed)
	}
	data, err := io.ReadAll(io.LimitReader(body, maxWebDAVProbeResponseBytes+1))
	if err != nil {
		return fmt.Errorf("%w：%w", ErrWebDAVRequestFailed, source.ScrubURLError(err))
	}
	if len(data) > maxWebDAVProbeResponseBytes {
		return fmt.Errorf("%w：响应过大", ErrWebDAVRequestFailed)
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.CharsetReader = func(charset string, input io.Reader) (io.Reader, error) {
		switch strings.ToLower(charset) {
		case "utf-8", "utf8":
			return input, nil
		case "iso-8859-1", "latin1":
			return charmap.ISO8859_1.NewDecoder().Reader(input), nil
		case "windows-1252":
			return charmap.Windows1252.NewDecoder().Reader(input), nil
		default:
			return nil, errors.New("unsupported DAV XML charset")
		}
	}
	rootSeen, responseSeen, statusSeen, okStatus := false, false, false, false
	var collectionSeen, nonCollectionSeen bool
	var targetCollectionSeen, targetNonCollectionSeen, targetErrorSeen bool
	recordStatus := func(status string) {
		statusSeen = statusSeen || strings.TrimSpace(status) != ""
		okStatus = okStatus || strings.HasPrefix(webDAVStatusCode(status), "2")
	}
	for {
		token, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("%w：响应不是有效的 DAV XML", ErrWebDAVRequestFailed)
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if !rootSeen {
			if start.Name.Space != "DAV:" || start.Name.Local != "multistatus" {
				return fmt.Errorf("%w：响应不是 DAV multistatus", ErrWebDAVRequestFailed)
			}
			rootSeen = true
			continue
		}
		if start.Name.Space != "DAV:" || start.Name.Local != "response" {
			continue
		}
		responseSeen = true
		var resource struct {
			Hrefs     []string         `xml:"DAV: href"`
			Status    string           `xml:"DAV: status"`
			Propstats []webDAVPropstat `xml:"DAV: propstat"`
		}
		if err := dec.DecodeElement(&resource, &start); err != nil {
			return fmt.Errorf("%w：响应不是有效的 DAV XML", ErrWebDAVRequestFailed)
		}
		recordStatus(resource.Status)
		matchesTarget := target == nil
		if target != nil {
			for _, href := range resource.Hrefs {
				if webDAVHrefMatchesTarget(href, target) {
					matchesTarget = true
					break
				}
			}
		}
		if matchesTarget && strings.TrimSpace(resource.Status) != "" && !strings.HasPrefix(webDAVStatusCode(resource.Status), "2") {
			targetErrorSeen = true
		}
		for _, propstat := range resource.Propstats {
			recordStatus(propstat.Status)
			if webDAVStatusCode(propstat.Status) == "200" && propstat.ResourceType != nil {
				isCollection := propstat.ResourceType.Collection != nil
				collectionSeen = collectionSeen || isCollection
				nonCollectionSeen = nonCollectionSeen || !isCollection
				if matchesTarget {
					targetCollectionSeen = targetCollectionSeen || isCollection
					targetNonCollectionSeen = targetNonCollectionSeen || !isCollection
				}
			}
		}
	}
	if !rootSeen {
		return fmt.Errorf("%w：响应不是 DAV multistatus", ErrWebDAVRequestFailed)
	}
	if !responseSeen {
		return fmt.Errorf("%w：响应缺少资源记录", ErrWebDAVRequestFailed)
	}
	if requireCollection {
		if targetErrorSeen || targetNonCollectionSeen || !targetCollectionSeen {
			return ErrWebDAVNotWebDAV
		}
	} else if nonCollectionSeen && !collectionSeen {
		return ErrWebDAVNotWebDAV
	}
	if statusSeen && !okStatus {
		return fmt.Errorf("%w：文件夹不可访问", ErrWebDAVRequestFailed)
	}
	return nil
}

// UploadWebDAVBackup PUTs payload to the configured backup file. A 409 Conflict or
// 404 Not Found means a collection in the path is missing, so every collection from the
// configured endpoint down to the file's parent is checked with MKCOL. If the endpoint
// itself is missing parents, MKCOL also checks its ancestors. The PUT is retried once.
func UploadWebDAVBackup(ctx context.Context, client *http.Client, cfg WebDAVConfig, payload []byte) error {
	if len(payload) > MaxBackupBytes {
		return ErrWebDAVTooLarge
	}
	endpoint, fileURL, err := cfg.validated()
	if err != nil {
		return err
	}
	ctx, cancel := webDAVContext(ctx)
	defer cancel()
	hc, cleanup := webDAVHTTPClient(client, endpoint)
	defer cleanup()

	status, err := webDAVPut(ctx, hc, cfg, fileURL, payload)
	if err != nil {
		return err
	}
	if status == http.StatusConflict || status == http.StatusNotFound {
		created, err := webDAVCreateCollections(ctx, hc, cfg, endpoint, fileURL)
		if err != nil {
			return err
		}
		if created {
			status, err = webDAVPut(ctx, hc, cfg, fileURL, payload)
			if err != nil {
				return err
			}
		}
	}
	switch status {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent:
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

// webDAVCreateCollections MKCOLs the missing collections in ancestor order. 405 means
// the collection already exists and is not an error; the retried PUT decides the outcome.
func webDAVCreateCollections(ctx context.Context, client *http.Client, cfg WebDAVConfig, endpoint, fileURL *url.URL) (bool, error) {
	chain := webDAVCollectionChain(endpoint, fileURL)
	if len(chain) == 0 {
		return false, nil
	}
	base := ""
	if endpoint != nil {
		base = strings.TrimRight(endpoint.Path, "/") + "/"
	}
	hasEndpointEntry := base != "" && base != "/"
	for i, collection := range chain {
		isEndpoint := i == 0 && hasEndpointEntry
		status, err := webDAVMakeCollection(ctx, client, cfg, collection)
		if err != nil {
			return false, err
		}
		if isEndpoint && (status == http.StatusConflict || status == http.StatusNotFound) {
			status, err = webDAVCreateEndpointAncestors(ctx, client, cfg, collection, status)
			if err != nil {
				return false, err
			}
		}
		if webDAVSuccess(status) || status == http.StatusMethodNotAllowed {
			continue
		}
		// Mounted collections can refuse MKCOL on the mount itself while
		// allowing writes within it. Let the child request test permission.
		if isEndpoint && len(chain) > 1 && (status == http.StatusForbidden || status == http.StatusConflict) {
			continue
		}
		// An existing intermediate collection can return 403 for MKCOL even when
		// the account can create subcollections inside it. Verify with Depth: 0
		// PROPFIND that the path exists and is a collection before continuing.
		if !isEndpoint && i < len(chain)-1 && status == http.StatusForbidden {
			probeErr := webDAVProbeCollection(ctx, client, cfg, collection, true)
			if probeErr == nil {
				continue
			}
			if errors.Is(probeErr, ErrWebDAVNetwork) || errors.Is(probeErr, ErrWebDAVUnsafeRedirect) ||
				errors.Is(probeErr, ErrWebDAVInvalidConfig) || errors.Is(probeErr, ErrWebDAVUnauthorized) {
				return false, probeErr
			}
		}
		return false, webDAVStatusError(status)
	}
	return true, nil
}

func webDAVMakeCollection(ctx context.Context, client *http.Client, cfg WebDAVConfig, target *url.URL) (int, error) {
	req, err := newWebDAVRequest(ctx, "MKCOL", target, cfg, nil)
	if err != nil {
		return 0, err
	}
	resp, err := doWebDAV(client, req)
	if err != nil {
		return 0, err
	}
	webDAVDrainClose(resp.Body)
	return resp.StatusCode, nil
}

// Walk up to an existing collection or mount boundary, then retry the missing
// collections from that boundary down to the configured endpoint.
func webDAVCreateEndpointAncestors(ctx context.Context, client *http.Client, cfg WebDAVConfig, endpoint *url.URL, initialStatus int) (int, error) {
	var missing []string
	target := *endpoint
	for {
		lastSlash := strings.LastIndexByte(strings.TrimRight(target.Path, "/"), '/')
		if lastSlash <= 0 {
			break
		}
		missing = append(missing, target.Path)
		target.Path = target.Path[:lastSlash+1]
		status, err := webDAVMakeCollection(ctx, client, cfg, &target)
		if err != nil {
			return 0, err
		}
		if webDAVSuccess(status) || status == http.StatusMethodNotAllowed || status == http.StatusForbidden {
			break
		}
		if status != http.StatusConflict && status != http.StatusNotFound {
			return 0, webDAVStatusError(status)
		}
	}

	status := initialStatus
	for i := len(missing) - 1; i >= 0; i-- {
		target.Path = missing[i]
		var err error
		status, err = webDAVMakeCollection(ctx, client, cfg, &target)
		if err != nil {
			return 0, err
		}
		if !webDAVSuccess(status) && status != http.StatusMethodNotAllowed && i > 0 {
			return 0, webDAVStatusError(status)
		}
	}
	return status, nil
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
	endpoint, fileURL, err := cfg.validated()
	if err != nil {
		return nil, err
	}
	ctx, cancel := webDAVContext(ctx)
	defer cancel()
	hc, cleanup := webDAVHTTPClient(client, endpoint)
	defer cleanup()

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
	// Only a complete 200 response is a backup. A 206 Partial Content would silently
	// import a truncated JSON document.
	if resp.StatusCode != http.StatusOK {
		return nil, webDAVStatusError(resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return nil, ErrWebDAVTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w：%w", ErrWebDAVNetwork, source.ScrubURLError(err))
	}
	if int64(len(data)) > maxBytes {
		return nil, ErrWebDAVTooLarge
	}
	return data, nil
}
