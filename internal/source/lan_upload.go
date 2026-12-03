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
	"mime"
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

// Charge pending uploads by payload bytes, including requests being parsed.
const maxPendingLANUploadBytes = 2 * maxPlaylistBytes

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

const defaultLANUploadTitle = "局域网上传配置"

// lanUploadMetadataOverheadBytes accounts for fixed per-upload retained
// metadata (title/payload headers and release closure) so many tiny uploads
// cannot bypass the pending upload budget.
const lanUploadMetadataOverheadBytes = 256

// errLANUploadBudgetExceeded reports that staging the next buffer would exceed
// the request's pending-upload reservation. It aborts the read before the
// larger allocation happens.
var errLANUploadBudgetExceeded = errors.New("LAN upload pending budget exceeded")

func retainedLANUploadBytes(title string, raw []byte) int64 {
	return int64(cap(raw)) + int64(len(title)) + lanUploadMetadataOverheadBytes
}

// lanUploadChargedCap reports how many bytes of a staged buffer the pending
// reservation charges. The fixed initial read chunk is bounded by the upload
// slot itself, so only growth beyond it has to be reserved.
func lanUploadChargedCap(b []byte) int64 {
	if cap(b) <= readLimitedReadChunk {
		return 0
	}
	return int64(cap(b))
}

// lanUploadBufferPeakBytes bounds the live bytes a staged upload occupies while
// it is read into memory. readLimitedAtMost grows its buffer geometrically
// (keeping the previous buffer alive while copying into the next), and an
// over-capacity buffer is compacted once before it is retained. A payload just
// above 32 MiB is therefore briefly held as a 64 MiB buffer plus a 32 MiB copy.
// The pending budget charges this peak so concurrent uploads cannot spike past
// the memory cap.
func lanUploadBufferPeakBytes(size int64) int64 {
	if size <= 0 {
		return 0
	}
	limit := int64(maxPlaylistBytes)
	if size > limit {
		size = limit
	}
	capacity := int64(readLimitedReadChunk)
	if size <= capacity {
		// The fixed initial read chunk is bounded by the upload slot itself;
		// only growth beyond it has to be charged.
		return size
	}
	peak := size
	for capacity < size {
		grown := capacity + min(capacity, limit-capacity)
		peak = max(peak, capacity+grown) // old buffer stays live during the copy
		capacity = grown
	}
	if capacity > size {
		peak = max(peak, capacity+size) // final compaction copy
	}
	return peak
}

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
	mu       sync.Mutex
	server   *http.Server
	listener net.Listener
	addrURL  string
	token    string
	pending  *lanUploadBudget
}

type lanUploadBudget struct {
	mu     sync.Mutex
	limit  int64
	used   int64
	closed bool
}

type lanUploadReservation struct {
	budget *lanUploadBudget
	bytes  int64
}

func (b *lanUploadBudget) reserve(size int64) *lanUploadReservation {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || size > b.limit-b.used {
		return nil
	}
	b.used += size
	return &lanUploadReservation{budget: b, bytes: size}
}

// resize adjusts the reservation to size bytes, or releases it when size is
// zero. Releasing it twice or after server shutdown is harmless.
func (r *lanUploadReservation) resize(size int64) bool {
	if size < 0 {
		return false
	}
	b := r.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	delta := size - r.bytes
	if delta > b.limit-b.used {
		return false
	}
	b.used += delta
	r.bytes = size
	return true
}

func (b *lanUploadBudget) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	b.used = 0
}

// multipart.Reader may return a bare io.EOF from a truncated part header.
// Reserve raw EOF for the valid closing delimiter without a trailing newline.
// A closing delimiter with a newline is recognized by multipart.Reader itself.
type lanMultipartBody struct {
	io.ReadCloser
	finalLine []byte
	tail      []byte
	overflow  bool
}

func (b *lanMultipartBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	tail := p[:n]
	if i := bytes.LastIndexByte(tail, '\n'); i >= 0 {
		b.tail = b.tail[:0]
		b.overflow = false
		tail = tail[i+1:]
	}
	// The standard multipart reader itself rejects boundary lines above 4 KiB.
	if len(b.tail)+len(tail) > 4096 {
		b.overflow = true
	} else if !b.overflow {
		b.tail = append(b.tail, tail...)
	}
	if err == io.EOF && (b.overflow || !bytes.Equal(bytes.TrimRight(b.tail, " \t"), b.finalLine)) {
		err = io.ErrUnexpectedEOF
	}
	return n, err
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

// truncateUTF8Bytes caps s to at most maxBytes without splitting a multi-byte UTF-8 rune,
// returning a compact copy so callers never retain a much larger backing string.
func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.Clone(strings.TrimSpace(s[:n]))
}

// StartLANUploadServer starts an embedded HTTP upload server on a random free port (or addr if specified).
// Every session requires a cryptographic per-session token on both GET / and POST /upload so unsolicited
// LAN clients cannot silently push or overwrite configurations. POST /upload accepts the token as the
// X-Upload-Token header, the token query parameter, or a form field that precedes any payload, so an
// unverified request never makes the desktop buffer a playlist-sized body.
func StartLANUploadServer(listenAddr string, onUpload func(title string, raw []byte) error) (*LANUploadServer, error) {
	if onUpload == nil {
		return StartLANUploadServerWithRelease(listenAddr, nil)
	}
	// The legacy callback is synchronous: it cannot retain the payload past its
	// return, so release the reservation as soon as it finishes instead of
	// charging every successful upload until server shutdown. Callers that keep
	// the payload must use StartLANUploadServerWithRelease.
	return StartLANUploadServerWithRelease(listenAddr, func(title string, raw []byte, release func()) error {
		err := onUpload(title, raw)
		release()
		return err
	})
}

// StartLANUploadServerWithRelease accepts the same uploads as StartLANUploadServer.
// A successful callback owns the reservation until it calls release after confirming
// or discarding the upload. A failed callback and server shutdown release it automatically.
func StartLANUploadServerWithRelease(listenAddr string, onUpload func(title string, raw []byte, release func()) error) (*LANUploadServer, error) {
	if listenAddr == "" {
		listenAddr = "0.0.0.0:0"
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("本地配置上传服务启动失败：%w", err)
	}
	sessionToken := newLANUploadToken()
	uploadSem := make(chan struct{}, maxConcurrentLANUploads)
	pending := &lanUploadBudget{limit: maxPendingLANUploadBytes}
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
		var reservation *lanUploadReservation
		// preAuthReservation covers a urlencoded body that has to be read before
		// the token inside it can be verified. It is released as soon as the
		// upload slot's own reservation takes over.
		var preAuthReservation *lanUploadReservation
		retained := false
		// chargePending raises the active reservation to cover size bytes that
		// are live (or about to be allocated) right now. Unlike the slot's
		// initial estimate, this charges the cumulative simultaneous peak: each
		// grow call adds the bytes of the buffers that stay live next to the
		// buffer being reallocated.
		chargePending := func(size int64) bool {
			return reservation.bytes >= size || reservation.resize(size)
		}
		ct := r.Header.Get("Content-Type")
		multipartUpload := strings.HasPrefix(strings.ToLower(ct), "multipart/")
		takeSlot := func() bool {
			if reservation != nil {
				return true
			}
			select {
			case uploadSem <- struct{}{}:
			default:
				lanUploadReply(w, "上传通道繁忙，请稍后重试", http.StatusServiceUnavailable)
				return false
			}
			if preAuthReservation != nil {
				reservation, preAuthReservation = preAuthReservation, nil
				return true
			}
			slotBytes := lanFormBaseBytes
			if multipartUpload && r.ContentLength >= 0 {
				size := min(int64(maxPlaylistBytes), r.ContentLength+slotBytes)
				slotBytes = lanUploadBufferPeakBytes(size)
			}
			// Unknown-length (chunked) multipart uploads start with the small
			// metadata reservation above instead of reserving the whole playlist
			// peak: readPayloadPart charges every buffer growth and the final
			// compaction incrementally, so a small chunked body is not refused
			// just because a full-size upload would not fit next to pending ones.
			reservation = pending.reserve(slotBytes)
			if reservation == nil {
				<-uploadSem
				lanUploadReply(w, "待确认上传已达容量上限，请处理后重试", http.StatusServiceUnavailable)
				return false
			}
			return true
		}
		defer func() {
			if reservation != nil {
				if !retained {
					reservation.resize(0)
				}
				<-uploadSem
			}
		}()
		// Check query/header token immediately before reading large multipart payloads;
		// also allow form-field "token" for standard HTML form posts.
		headerOrQueryTok := strings.TrimSpace(r.Header.Get("X-Upload-Token"))
		if headerOrQueryTok == "" {
			headerOrQueryTok = lanUploadQueryToken(r.URL.RawQuery)
		}
		tokenVerified := validLANToken(sessionToken, headerOrQueryTok)

		if r.ContentLength > lanMaxRequestBodyBytes {
			lanUploadReply(w, fmt.Sprintf("上传内容超过上限（最大 %d MiB）", maxPlaylistBytes>>20), http.StatusRequestEntityTooLarge)
			return
		}

		// Enforce a hard request body cap BEFORE reading multipart parts to prevent disk/memory abuse.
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

		if multipartUpload {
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
			_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			r.Body = &lanMultipartBody{ReadCloser: r.Body, finalLine: []byte("--" + params["boundary"] + "--")}
			mr, err := r.MultipartReader()
			if err != nil {
				lanUploadReply(w, "解析表单失败："+err.Error(), http.StatusBadRequest)
				return
			}
			// readPayloadPart charges the growth peak of one payload part while
			// every completed part buffer is still reachable. An 8 MiB file
			// followed by a 16 MiB content part therefore reserves the 64 MiB
			// cumulative peak, not one part's 56 MiB estimate. The fixed initial
			// read chunk stays exempt, exactly as it is for
			// lanUploadBufferPeakBytes.
			livePayload := func() int64 { return lanUploadChargedCap(fileRaw) + lanUploadChargedCap(contentRaw) }
			readPayloadPart := func(part io.Reader, limit int64) ([]byte, error) {
				live := livePayload()
				return readLimitedAtMostGrow(part, limit, func(prevCap, nextCap int64) error {
					if !chargePending(live + prevCap + nextCap) {
						return errLANUploadBudgetExceeded
					}
					return nil
				})
			}
			if !tokenVerified {
				pacedBody.preAuth = &io.LimitedReader{R: pacedBody.ReadCloser, N: lanPreAuthMultipartBytes}
			}
			sawPart := false
			for {
				part, err := mr.NextPart()
				if err == io.EOF {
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
					if tokenVerified {
						if _, rerr := io.Copy(io.Discard, part); rerr != nil {
							var maxErr *http.MaxBytesError
							if errors.As(rerr, &maxErr) {
								lanUploadReply(w, fmt.Sprintf("上传内容超过上限（最大 %d MiB）", maxPlaylistBytes>>20), http.StatusRequestEntityTooLarge)
								return
							}
							lanUploadReply(w, "解析表单失败："+rerr.Error(), http.StatusBadRequest)
							return
						}
						continue
					}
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
					b, rerr := readPayloadPart(part, remaining)
					if rerr != nil {
						// Closing an unread Part drains its body. Reply as soon as
						// the limit is crossed and let the HTTP server close the request.
						var maxErr *http.MaxBytesError
						if errors.Is(rerr, errLANUploadBudgetExceeded) {
							lanUploadReply(w, "待确认上传已达容量上限，请处理后重试", http.StatusServiceUnavailable)
							return
						}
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
				preAuthReservation = pending.reserve(lanFormBaseBytes)
				if preAuthReservation == nil {
					lanUploadReply(w, "待确认上传已达容量上限，请处理后重试", http.StatusServiceUnavailable)
					return
				}
				defer func() {
					if preAuthReservation != nil {
						preAuthReservation.resize(0)
					}
				}()
			}
			formReservation := reservation
			if formReservation == nil {
				formReservation = preAuthReservation
			}
			var form lanUploadForm
			mediaType := ""
			var err error
			if ct != "" {
				mediaType, _, err = mime.ParseMediaType(ct)
			}
			if err == nil && mediaType == "application/x-www-form-urlencoded" {
				err = form.read(r.Body, formReservation)
			}
			if err == nil && r.URL.RawQuery != "" {
				err = form.read(strings.NewReader(r.URL.RawQuery), formReservation)
			}
			if err != nil {
				var maxErr *http.MaxBytesError
				switch {
				case errors.Is(err, errLANUploadBudgetExceeded):
					lanUploadReply(w, "待确认上传已达容量上限，请处理后重试", http.StatusServiceUnavailable)
				case errors.Is(err, errLANFormToken) || !tokenVerified && errors.As(err, &maxErr):
					lanUploadReply(w, "上传令牌无效或已过期", http.StatusForbidden)
				case errors.Is(err, errPlaylistTooLarge) || errors.As(err, &maxErr):
					lanUploadReply(w, fmt.Sprintf("上传内容超过上限（最大 %d MiB）", maxPlaylistBytes>>20), http.StatusRequestEntityTooLarge)
				case errors.Is(err, errLANFormTitle):
					lanUploadReply(w, "标题长度超出限制", http.StatusBadRequest)
				default:
					lanUploadReply(w, "解析表单失败："+err.Error(), http.StatusBadRequest)
				}
				return
			}
			if !tokenVerified && !form.tooLong[lanFormToken] && validLANToken(sessionToken, strings.TrimSpace(string(form.values[lanFormToken]))) {
				if !takeSlot() {
					return
				}
				tokenVerified = true
				if releasePreAuthForm != nil {
					releasePreAuthForm()
					releasePreAuthForm = nil
				}
			}
			if !tokenVerified {
				lanUploadReply(w, "上传令牌无效或已过期", http.StatusForbidden)
				return
			}
			rawTitle, titleErr := form.title()
			if titleErr != nil {
				lanUploadReply(w, "标题长度超出限制", http.StatusBadRequest)
				return
			}
			title = string(bytes.TrimSpace(rawTitle))
			contentRaw = form.values[lanFormContent]
		}
		if !tokenVerified {
			lanUploadReply(w, "上传令牌无效或已过期", http.StatusForbidden)
			return
		}

		var raw []byte
		trimmedStart := false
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
				// Trim in place: converting a multipart part to a string and
				// back allocates another full-size payload copy outside every
				// growth check. Any retained exact-size copy is charged below.
				text := bytes.TrimSpace(contentRaw)
				if len(text) == 0 {
					lanUploadReply(w, "请选择文件或粘贴直播源文本", http.StatusBadRequest)
					return
				}
				if int64(len(text)) > maxPlaylistBytes {
					lanUploadReply(w, fmt.Sprintf("上传内容超过上限（最大 %d MiB）", maxPlaylistBytes>>20), http.StatusRequestEntityTooLarge)
					return
				}
				trimmedStart = &text[0] != &contentRaw[0]
				raw = text
			}
		}

		if title != "" {
			title = strings.Clone(truncateUTF8Bytes(sanitizeLANUploadTitle(title), lanTitleMaxBytes))
		}
		if title == "" {
			title = defaultLANUploadTitle
		}
		if onUpload != nil {
			// A slice advanced by TrimSpace still pins the original allocation,
			// even if its remaining capacity equals its length.
			compactMultipart := multipartUpload && (trimmedStart || cap(raw) != len(raw))
			compactForm := !multipartUpload && len(raw) <= cap(contentRaw)/2
			if compactMultipart || compactForm {
				live := lanUploadChargedCap(fileRaw) + lanUploadChargedCap(contentRaw)
				if compactForm {
					live = retainedLANUploadBytes(title, contentRaw)
				}
				if !chargePending(live + int64(len(raw))) {
					lanUploadReply(w, "待确认上传已达容量上限，请处理后重试", http.StatusServiceUnavailable)
					return
				}
				compact := make([]byte, len(raw))
				copy(compact, raw)
				raw = compact
			} else if trimmedStart {
				// The form retains most of its buffer. Reuse it from the
				// original start so the retained charge includes its full capacity.
				copy(contentRaw, raw)
				raw = contentRaw[:len(raw)]
			}
			fileRaw, contentRaw = nil, nil
			if !reservation.resize(retainedLANUploadBytes(title, raw)) {
				lanUploadReply(w, "待确认上传已达容量上限，请处理后重试", http.StatusServiceUnavailable)
				return
			}
			if err := onUpload(title, raw, func() { reservation.resize(0) }); err != nil {
				lanUploadReply(w, "导入失败："+err.Error(), http.StatusUnprocessableEntity)
				return
			}
			retained = true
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
		server:   srv,
		listener: ln,
		addrURL:  u,
		token:    sessionToken,
		pending:  pending,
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
	if s.pending != nil {
		s.pending.close()
	}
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
