package source

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"binggantv/internal/netx"
)

const lanMaxRequestBodyBytes = maxPlaylistBytes + (1 << 20) // playlist cap + multipart overhead

// maxConcurrentLANUploads bounds how many playlist-sized uploads may be buffered at once
// (2 × 64 MiB plus multipart overhead) so a burst of LAN peers cannot exhaust memory.
const maxConcurrentLANUploads = 2

// lanPreAuthFormBytes bounds the urlencoded body that is read while the session token is
// still unverified. Multipart payload parts are refused up front instead.
const lanPreAuthFormBytes = 4 << 20

// Bound simultaneous unauthenticated urlencoded forms independently of uploads.
const maxConcurrentLANPreAuthForms = 2

// Bound simultaneous unauthenticated multipart readers too, so a LAN peer cannot
// pin unbounded connections while it drips bytes before presenting the token.
const maxConcurrentLANPreAuthMultipart = 2

// Allow multipart headers and a short title and token before authentication.
const lanPreAuthMultipartBytes = 16 << 10

const lanTitleMaxBytes = 4096

// Server-side pacing for POST /upload. ReadTimeout and WriteTimeout are whole-request
// deadlines that start when the request headers arrive, so a playlist-sized upload on a
// slow link needs both extended: the read deadline is renewed while the client keeps
// sending, and the write deadline is renewed when the response is written.
var (
	lanUploadReadTimeout  = 30 * time.Second
	lanUploadWriteTimeout = 30 * time.Second
	lanUploadIdleTimeout  = 30 * time.Second
	lanUploadMaxDuration  = 10 * time.Minute
)

// LANUploadServer serves a zero-CDN local web page for uploading .m3u/.txt playlists from phones or PCs.
type LANUploadServer struct {
	mu        sync.Mutex
	server    *http.Server
	listener  net.Listener
	addrURL   string
	token     string
	uploadSem chan struct{}
}

func newLANUploadToken() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func validLANToken(expected, provided string) bool {
	if expected == "" || len(provided) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(provided)) == 1
}

func setLANUploadHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
}

// lanUploadReply writes a plain-text reply. http.Error already pins the response to
// text/plain with nosniff, so an echoed upload title is never rendered as markup.
func lanUploadReply(w http.ResponseWriter, msg string, code int) {
	if code >= 400 {
		w.Header().Set("Connection", "close")
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(lanUploadWriteTimeout))
	http.Error(w, msg, code)
}

// lanUploadBody renews the server's read deadline before every body read only
// after the session token has been verified. While the request is still
// unauthenticated the whole-request http.Server.ReadTimeout stays in force, so a
// slow-drip peer cannot hold a connection (and an upload slot) for the long
// upload budget.
type lanUploadBody struct {
	io.ReadCloser
	rc           *http.ResponseController
	hardDeadline time.Time
	preAuth      *io.LimitedReader
	verified     bool
}

// markVerified switches the body from the server's whole-request read deadline
// to upload-specific pacing once the session token is known good.
func (b *lanUploadBody) markVerified() {
	if b == nil || b.verified {
		return
	}
	b.verified = true
	b.preAuth = nil
	b.hardDeadline = time.Now().Add(lanUploadMaxDuration)
	_ = b.rc.SetReadDeadline(time.Now().Add(lanUploadIdleTimeout))
}

func (b *lanUploadBody) Read(p []byte) (int, error) {
	if b.verified {
		deadline := time.Now().Add(lanUploadIdleTimeout)
		if deadline.After(b.hardDeadline) {
			deadline = b.hardDeadline
		}
		_ = b.rc.SetReadDeadline(deadline)
	}
	if b.preAuth != nil {
		return b.preAuth.Read(p)
	}
	return b.ReadCloser.Read(p)
}

// sanitizeLANUploadTitle keeps an uploaded title to one line of visible text. Line
// breaks and control characters are removed so a title cannot reshape the desktop
// confirmation dialog or inject lines into an exported playlist, and invalid UTF-8 is
// replaced so the stored title always round-trips through JSON.
func sanitizeLANUploadTitle(title string) string {
	var out strings.Builder
	out.Grow(len(title))
	for _, r := range strings.ToValidUTF8(title, string(utf8.RuneError)) {
		switch {
		case r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f':
			out.WriteByte(' ')
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r):
		default:
			out.WriteRune(r)
		}
	}
	return strings.TrimSpace(out.String())
}

// truncateUTF8Bytes caps s to at most maxBytes without splitting a multi-byte UTF-8 rune.
func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.TrimSpace(s[:n])
}

// StartLANUploadServer starts an embedded HTTP upload server on a random free port (or addr if specified).
// Every session requires a cryptographic per-session token on both GET / and POST /upload so unsolicited
// LAN clients cannot silently push or overwrite configurations. POST /upload accepts the token as the
// X-Upload-Token header, the token query parameter, or a form field that precedes any payload, so an
// unverified request never makes the desktop buffer a playlist-sized body.
func StartLANUploadServer(listenAddr string, onUpload func(title string, raw []byte) error) (*LANUploadServer, error) {
	if listenAddr == "" {
		listenAddr = "0.0.0.0:0"
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("本地配置上传服务启动失败：%w", err)
	}
	sessionToken := newLANUploadToken()
	uploadSem := make(chan struct{}, maxConcurrentLANUploads)
	preAuthFormSem := make(chan struct{}, maxConcurrentLANPreAuthForms)
	preAuthMultipartSem := make(chan struct{}, maxConcurrentLANPreAuthMultipart)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		setLANUploadHeaders(w)
		if !validLANToken(sessionToken, strings.TrimSpace(r.URL.Query().Get("token"))) {
			lanUploadReply(w, "访问被拒绝：请通过客户端提供的完整局域网传源地址访问", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, strings.ReplaceAll(lanUploadHTML, "__UPLOAD_TOKEN__", sessionToken))
	})
	mux.HandleFunc("POST /upload", func(w http.ResponseWriter, r *http.Request) {
		setLANUploadHeaders(w)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		// Only authenticated requests may occupy a playlist-sized upload slot.
		hasSlot := false
		takeSlot := func() bool {
			if hasSlot {
				return true
			}
			select {
			case uploadSem <- struct{}{}:
				hasSlot = true
				return true
			default:
				lanUploadReply(w, "上传通道繁忙，请稍后重试", http.StatusServiceUnavailable)
				return false
			}
		}
		defer func() {
			if hasSlot {
				<-uploadSem
			}
		}()
		// Check query/header token immediately before reading large multipart payloads;
		// also allow form-field "token" for standard HTML form posts.
		headerOrQueryTok := strings.TrimSpace(r.Header.Get("X-Upload-Token"))
		if headerOrQueryTok == "" {
			headerOrQueryTok = strings.TrimSpace(r.URL.Query().Get("token"))
		}
		tokenVerified := validLANToken(sessionToken, headerOrQueryTok)

		if r.ContentLength > lanMaxRequestBodyBytes {
			lanUploadReply(w, fmt.Sprintf("上传内容超过上限（最大 %d MiB）", maxPlaylistBytes>>20), http.StatusRequestEntityTooLarge)
			return
		}

		// Enforce a hard request body cap BEFORE reading multipart parts to prevent disk/memory abuse.
		// The cap must stay outermost: ParseForm lifts its own 10 MiB limit only for a MaxBytesReader.
		pacedBody := &lanUploadBody{
			ReadCloser:   r.Body,
			rc:           http.NewResponseController(w),
			hardDeadline: time.Now().Add(lanUploadMaxDuration),
		}
		r.Body = http.MaxBytesReader(w, pacedBody, lanMaxRequestBodyBytes)
		if tokenVerified {
			// The token arrived with the request, so upload pacing starts
			// immediately; the server's short ReadTimeout must not cut a large
			// authenticated upload short.
			pacedBody.markVerified()
			if !takeSlot() {
				return
			}
		}

		var (
			title      string
			fileRaw    []byte
			hasFile    bool
			fileHeader string
			contentRaw []byte
		)
		// One budget for the whole request: the file and content parts are read into
		// memory in the same handler, so budgeting them separately would let one upload
		// buffer twice the playlist cap (a file part plus a content part).
		remaining := int64(maxPlaylistBytes)

		ct := strings.ToLower(r.Header.Get("Content-Type"))
		if strings.HasPrefix(ct, "multipart/") {
			// Stream multipart parts directly via MultipartReader so large text pastes (up to 64 MiB)
			// do not hit ParseMultipartForm's small non-file memory limit or spill temp files to disk.
			var releasePreAuthMultipart func()
			if !tokenVerified {
				// Unverified multipart readers share a small budget. The slot is
				// released as soon as the token part verifies (the upload slot
				// takes over) or when the request ends.
				select {
				case preAuthMultipartSem <- struct{}{}:
					releasePreAuthMultipart = func() { <-preAuthMultipartSem }
					defer func() {
						if releasePreAuthMultipart != nil {
							releasePreAuthMultipart()
						}
					}()
				default:
					lanUploadReply(w, "上传通道繁忙，请稍后重试", http.StatusServiceUnavailable)
					return
				}
			}
			mr, err := r.MultipartReader()
			if err != nil {
				lanUploadReply(w, "解析表单失败："+err.Error(), http.StatusBadRequest)
				return
			}
			if !tokenVerified {
				pacedBody.preAuth = &io.LimitedReader{R: pacedBody.ReadCloser, N: lanPreAuthMultipartBytes}
			}
			sawPart := false
			for {
				part, err := mr.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					if !tokenVerified {
						lanUploadReply(w, "上传令牌无效或已过期", http.StatusForbidden)
						return
					}
					var maxErr *http.MaxBytesError
					if errors.As(err, &maxErr) {
						lanUploadReply(w, fmt.Sprintf("上传内容超过上限（最大 %d MiB）", maxPlaylistBytes>>20), http.StatusRequestEntityTooLarge)
						return
					}
					lanUploadReply(w, "解析表单失败："+err.Error(), http.StatusBadRequest)
					return
				}
				sawPart = true
				name := part.FormName()
				if !tokenVerified && name != "token" && name != "title" {
					// The session page and every documented client present the token before
					// the payload. Refusing here keeps an unverified LAN peer from making the
					// desktop buffer a playlist-sized part; the token is never looked for
					// behind the payload.
					lanUploadReply(w, "上传令牌无效或已过期", http.StatusForbidden)
					return
				}
				switch name {
				case "token":
					b, rerr := readLimitedStrict(part, 256)
					if rerr != nil {
						lanUploadReply(w, "上传令牌无效或已过期", http.StatusForbidden)
						return
					}
					if validLANToken(sessionToken, strings.TrimSpace(string(b))) {
						if !takeSlot() {
							return
						}
						tokenVerified = true
						pacedBody.markVerified()
						if releasePreAuthMultipart != nil {
							releasePreAuthMultipart()
							releasePreAuthMultipart = nil
						}
					}
				case "title":
					b, rerr := readLimitedStrict(part, lanTitleMaxBytes)
					if rerr != nil {
						lanUploadReply(w, "标题长度超出限制", http.StatusBadRequest)
						return
					}
					title = strings.TrimSpace(string(b))
				case "file", "content":
					b, rerr := readLimitedAtMost(part, remaining)
					if rerr != nil {
						// Closing an unread Part drains its body. Reply as soon as
						// the limit is crossed and let the HTTP server close the request.
						var maxErr *http.MaxBytesError
						if errors.Is(rerr, errPlaylistTooLarge) || errors.As(rerr, &maxErr) {
							lanUploadReply(w, fmt.Sprintf("上传内容超过上限（最大 %d MiB）", maxPlaylistBytes>>20), http.StatusRequestEntityTooLarge)
							return
						}
						detail := "读取文本失败："
						if name == "file" {
							detail = "读取文件失败："
						}
						lanUploadReply(w, detail+rerr.Error(), http.StatusBadRequest)
						return
					}
					// Charge every occurrence even when a later part replaces it.
					remaining -= int64(len(b))
					if name == "content" {
						contentRaw = b
					} else if fn := part.FileName(); len(b) > 0 || fn != "" {
						hasFile = len(b) > 0
						fileRaw = b
						fileHeader = fn
					}
				default:
					if _, err := io.Copy(io.Discard, part); err != nil {
						var maxErr *http.MaxBytesError
						if errors.As(err, &maxErr) {
							lanUploadReply(w, fmt.Sprintf("上传内容超过上限（最大 %d MiB）", maxPlaylistBytes>>20), http.StatusRequestEntityTooLarge)
							return
						}
						lanUploadReply(w, "解析表单失败："+err.Error(), http.StatusBadRequest)
						return
					}
				}
			}
			if !sawPart {
				if !tokenVerified {
					lanUploadReply(w, "上传令牌无效或已过期", http.StatusForbidden)
					return
				}
				lanUploadReply(w, "解析表单失败：未读取到有效的表单数据", http.StatusBadRequest)
				return
			}
		} else {
			// A urlencoded body cannot present its token ahead of the payload, so an
			// unverified request is confined to a small body. Larger urlencoded uploads
			// must carry the token in the X-Upload-Token header or the token query parameter.
			var releasePreAuthForm func()
			if !tokenVerified {
				if r.ContentLength < 0 || r.ContentLength > lanPreAuthFormBytes {
					lanUploadReply(w, "上传令牌无效或已过期", http.StatusForbidden)
					return
				}
				select {
				case preAuthFormSem <- struct{}{}:
					releasePreAuthForm = func() { <-preAuthFormSem }
					defer func() {
						if releasePreAuthForm != nil {
							releasePreAuthForm()
						}
					}()
				default:
					lanUploadReply(w, "上传通道繁忙，请稍后重试", http.StatusServiceUnavailable)
					return
				}
				r.Body = http.MaxBytesReader(w, r.Body, lanPreAuthFormBytes)
			}
			if err := r.ParseForm(); err != nil {
				var maxErr *http.MaxBytesError
				if errors.As(err, &maxErr) {
					if !tokenVerified {
						lanUploadReply(w, "上传令牌无效或已过期", http.StatusForbidden)
						return
					}
					lanUploadReply(w, fmt.Sprintf("上传内容超过上限（最大 %d MiB）", maxPlaylistBytes>>20), http.StatusRequestEntityTooLarge)
					return
				}
				lanUploadReply(w, "解析表单失败："+err.Error(), http.StatusBadRequest)
				return
			}
			if validLANToken(sessionToken, strings.TrimSpace(r.FormValue("token"))) {
				if !takeSlot() {
					return
				}
				tokenVerified = true
				// The upload slot now bounds this request, exactly as it does on the
				// multipart path. Holding the pre-auth slot through the upload
				// callback would starve other unauthenticated forms.
				if releasePreAuthForm != nil {
					releasePreAuthForm()
					releasePreAuthForm = nil
				}
			}
			rawTitle := r.FormValue("title")
			if len(rawTitle) > lanTitleMaxBytes {
				lanUploadReply(w, "标题长度超出限制", http.StatusBadRequest)
				return
			}
			title = strings.TrimSpace(rawTitle)
			contentRaw = []byte(r.FormValue("content"))
		}
		if !tokenVerified {
			lanUploadReply(w, "上传令牌无效或已过期", http.StatusForbidden)
			return
		}

		var raw []byte
		if hasFile {
			raw = fileRaw
			if title == "" && fileHeader != "" {
				base := filepath.Base(fileHeader)
				title = strings.TrimSuffix(base, filepath.Ext(base))
			}
		} else {
			hasUTF16BOM := len(contentRaw) >= 2 &&
				((contentRaw[0] == 0xFE && contentRaw[1] == 0xFF) || (contentRaw[0] == 0xFF && contentRaw[1] == 0xFE))
			if hasUTF16BOM {
				if len(bytes.Trim(contentRaw[2:], "\x00 \t\r\n")) == 0 {
					lanUploadReply(w, "请选择文件或粘贴直播源文本", http.StatusBadRequest)
					return
				}
				if int64(len(contentRaw)) > maxPlaylistBytes {
					lanUploadReply(w, fmt.Sprintf("上传内容超过上限（最大 %d MiB）", maxPlaylistBytes>>20), http.StatusRequestEntityTooLarge)
					return
				}
				raw = contentRaw
			} else {
				text := strings.TrimSpace(string(contentRaw))
				if text == "" {
					lanUploadReply(w, "请选择文件或粘贴直播源文本", http.StatusBadRequest)
					return
				}
				if int64(len(text)) > maxPlaylistBytes {
					lanUploadReply(w, fmt.Sprintf("上传内容超过上限（最大 %d MiB）", maxPlaylistBytes>>20), http.StatusRequestEntityTooLarge)
					return
				}
				raw = []byte(text)
			}
		}

		if title == "" {
			title = "局域网上传配置"
		}
		title = truncateUTF8Bytes(sanitizeLANUploadTitle(title), lanTitleMaxBytes)
		if title == "" {
			title = "局域网上传配置"
		}
		if onUpload != nil {
			if err := onUpload(title, raw); err != nil {
				lanUploadReply(w, "导入失败："+err.Error(), http.StatusUnprocessableEntity)
				return
			}
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(lanUploadWriteTimeout))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "已上传至桌面端，请在桌面端确认导入："+title)
	})

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			setLANUploadHeaders(w)
			mux.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       lanUploadReadTimeout,
		WriteTimeout:      lanUploadWriteTimeout,
		IdleTimeout:       30 * time.Second,
	}

	tcpAddr, _ := ln.Addr().(*net.TCPAddr)
	host := ""
	port := 0
	if tcpAddr != nil {
		host = tcpAddr.IP.String()
		port = tcpAddr.Port
	}
	if host == "" || tcpAddr == nil || tcpAddr.IP == nil || tcpAddr.IP.IsUnspecified() {
		// Wildcard bind (0.0.0.0 / ::): advertise the machine's LAN address so phones can reach it.
		host = netx.LocalLANIPv4()
	}
	u := "http://" + net.JoinHostPort(host, strconv.Itoa(port)) + "/?token=" + sessionToken

	s := &LANUploadServer{
		server:    srv,
		listener:  ln,
		addrURL:   u,
		token:     sessionToken,
		uploadSem: uploadSem,
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	return s, nil
}

// URL returns the reachable LAN URL including its per-session upload token.
func (s *LANUploadServer) URL() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addrURL
}

// UploadURL returns the authenticated POST /upload endpoint URL for programmatic callers and tests.
func (s *LANUploadServer) UploadURL() string {
	u := s.URL()
	if u == "" {
		return ""
	}
	return strings.Replace(u, "/?token=", "/upload?token=", 1)
}

// Token returns the per-session cryptographic upload token required by GET / and POST /upload.
func (s *LANUploadServer) Token() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token
}

// Close gracefully shuts down the server, then force-closes any remaining active connections after deadline.
func (s *LANUploadServer) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	srv := s.server
	s.server = nil
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
		return err
	}
	return nil
}

const lanUploadHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>饼干TV 局域网传源</title>
<style>
  body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; max-width: 560px; margin: 32px auto; padding: 0 16px; color: #18181b; background: #fafafa; }
  .card { background: #fff; border: 1px solid #e4e4e7; border-radius: 12px; padding: 20px; box-shadow: 0 4px 16px rgba(0,0,0,.04); }
  h1 { font-size: 20px; margin: 0 0 8px; }
  p { color: #71717a; font-size: 13px; margin: 0 0 16px; }
  label { display: block; font-size: 13px; font-weight: 600; margin: 12px 0 6px; }
  input[type=text], input[type=file], textarea { width: 100%; box-sizing: border-box; padding: 9px 10px; border: 1px solid #d4d4d8; border-radius: 8px; font-size: 14px; }
  textarea { min-height: 120px; font-family: monospace; }
  button { margin-top: 16px; width: 100%; padding: 10px; border: 0; border-radius: 8px; background: #2563eb; color: #fff; font-size: 14px; font-weight: 600; cursor: pointer; }
  button:disabled { opacity: .6; }
  #msg { margin-top: 12px; font-size: 13px; white-space: pre-wrap; }
</style>
</head>
<body>
<div class="card">
  <h1>饼干TV 局域网上传配置</h1>
  <p>上传 .m3u / .m3u8 / .txt 文件，或直接粘贴直播源内容，上传后请在桌面端点击「确认导入」。</p>
  <form id="f">
    <input type="hidden" name="token" value="__UPLOAD_TOKEN__">
    <label>配置名称（可选，默认取文件名）</label>
    <input type="text" name="title" placeholder="例如：家庭直播源">
    <label>选择本地文件</label>
    <input type="file" name="file" accept=".m3u,.m3u8,.txt">
    <label>或直接粘贴 M3U / TXT 内容</label>
    <textarea name="content" placeholder="#EXTM3U&#10;#EXTINF:-1,CCTV-1&#10;http://..."></textarea>
    <button id="btn" type="submit">上传至桌面端</button>
  </form>
  <div id="msg"></div>
</div>
<script>
const f = document.getElementById('f'), msg = document.getElementById('msg'), btn = document.getElementById('btn');
f.addEventListener('submit', async (e) => {
  e.preventDefault();
  btn.disabled = true;
  msg.textContent = '正在上传...';
  try {
    const res = await fetch('/upload', { method: 'POST', body: new FormData(f) });
    const txt = await res.text();
    msg.style.color = res.ok ? '#16a34a' : '#dc2626';
    msg.textContent = txt;
    if (res.ok) f.reset();
  } catch (err) {
    msg.style.color = '#dc2626';
    msg.textContent = '上传失败：' + err;
  } finally {
    btn.disabled = false;
  }
});
</script>
</body>
</html>`
