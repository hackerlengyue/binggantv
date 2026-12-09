package source

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"binggantv/internal/model"
)

const (
	playlistDownloadTimeout = 3 * time.Minute
	sourceRequestTimeout    = 15 * time.Second
)

// HTTPDownloadIdleTimeout bounds an individual wait for response headers or
// body data. A download with steady progress is bounded by its context.
const HTTPDownloadIdleTimeout = 30 * time.Second

func playlistDownloadContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, playlistDownloadTimeout)
}

func doSourceRequest(client *http.Client, req *http.Request, catalog bool) (*http.Response, error) {
	client = SameOriginClient(client)
	ownsGuard := false
	initialRestricted := isRestrictedMediaHost(req.URL.Hostname())
	if !initialRestricted {
		checkRedirect := client.CheckRedirect
		client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
			if isRestrictedSourceRedirect(next) {
				return errRestrictedMediaRedirect
			}
			if err := checkRedirect(next, via); err != nil {
				return err
			}
			if isRestrictedSourceRedirect(next) {
				return errRestrictedMediaRedirect
			}
			return nil
		}
		if !IsRestrictedDialGuarded(client) {
			client = withRestrictedDialGuard(client)
			ownsGuard = IsRestrictedDialGuarded(client)
		}
	}

	var resp *http.Response
	var err error
	if catalog {
		client.Timeout = 0
		resp, err = DoWithBodyIdle(client, req, HTTPDownloadIdleTimeout)
	} else {
		if client.Timeout <= 0 {
			client.Timeout = sourceRequestTimeout
		}
		resp, err = client.Do(req)
	}
	if ownsGuard {
		if err != nil {
			client.CloseIdleConnections()
		} else {
			resp.Body = &sourceResponseBody{ReadCloser: resp.Body, closeIdle: client.CloseIdleConnections}
		}
	}
	return resp, err
}

func isRestrictedSourceRedirect(req *http.Request) bool {
	return req.URL == nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") ||
		isRestrictedMediaHost(req.URL.Hostname())
}

type sourceResponseBody struct {
	io.ReadCloser
	closeIdle func()
}

func (b *sourceResponseBody) Close() error {
	err := b.ReadCloser.Close()
	b.closeIdle()
	return err
}

// guardedClientCache lazily caches a single restricted-dial-guarded *http.Client
// per client instance for non-restricted server/portal hosts so multi-request
// fetches reuse HTTP keep-alive connections instead of cloning and tearing down
// transports on every call. Restricted (LAN/loopback) hosts bypass the cache so
// doSourceRequest preserves exact initialRestricted SSRF redirect semantics.
type guardedClientCache struct {
	mu      sync.Mutex
	base    *http.Client
	guarded *http.Client
	owned   bool
}

func (c *guardedClientCache) clientFor(base *http.Client, host string) *http.Client {
	if isRestrictedMediaHost(host) {
		return base
	}
	if base != nil && IsRestrictedDialGuarded(base) {
		return base
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.guarded != nil && c.base == base {
		return c.guarded
	}
	if c.owned && c.guarded != nil {
		c.guarded.CloseIdleConnections()
	}
	src := base
	if src == nil {
		src = DefaultHTTPClient(sourceRequestTimeout)
	}
	guarded := WithRestrictedDialGuard(src)
	c.base = base
	c.guarded = guarded
	c.owned = guarded != src && IsRestrictedDialGuarded(guarded)
	return guarded
}

func (c *guardedClientCache) closeIdle() {
	c.mu.Lock()
	guarded, owned := c.guarded, c.owned
	c.base = nil
	c.guarded = nil
	c.owned = false
	c.mu.Unlock()
	if owned && guarded != nil {
		guarded.CloseIdleConnections()
	}
}

// DoWithBodyIdle cancels a request if headers or an individual body read
// stalls. The transport can still apply its own, shorter header deadline.
// The caller must close the returned body.
func DoWithBodyIdle(client *http.Client, req *http.Request, idle time.Duration) (*http.Response, error) {
	if idle <= 0 {
		idle = HTTPDownloadIdleTimeout
	}
	parent := req.Context()
	ctx, cancel := context.WithCancelCause(parent)
	timer := time.AfterFunc(idle, func() { cancel(context.DeadlineExceeded) })
	resp, err := client.Do(req.WithContext(ctx))
	if !timer.Stop() {
		cancel(context.DeadlineExceeded)
	}
	if err == nil && ctx.Err() == nil {
		resp.Body = &idleResponseBody{ReadCloser: resp.Body, parent: parent, ctx: ctx, cancel: cancel, idle: idle, timer: timer}
		return resp, nil
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	cancel(nil)
	return nil, err
}

type idleResponseBody struct {
	io.ReadCloser
	parent context.Context
	ctx    context.Context
	cancel context.CancelCauseFunc
	idle   time.Duration
	mu     sync.Mutex // Serializes starting and stopping the idle timer with Close.
	timer  *time.Timer
}

func (b *idleResponseBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	if cause := context.Cause(b.ctx); cause != nil {
		b.mu.Unlock()
		return 0, cause
	}
	b.timer.Reset(b.idle)
	b.mu.Unlock()

	n, err := b.ReadCloser.Read(p)

	b.mu.Lock()
	if !b.timer.Stop() {
		b.cancel(context.DeadlineExceeded)
	}
	b.mu.Unlock()
	if errors.Is(err, io.EOF) && b.parent.Err() == nil {
		return n, io.EOF
	}
	if cause := context.Cause(b.ctx); cause != nil {
		return n, cause
	}
	return n, err
}

func (b *idleResponseBody) Close() error {
	b.mu.Lock()
	b.cancel(nil)
	b.timer.Stop()
	b.mu.Unlock()
	return b.ReadCloser.Close()
}

func isDownloadTimeout(err error) bool {
	var timeout net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout())
}

func downloadError(stage, detail string, err error) *model.SourceError {
	switch {
	case isDownloadTimeout(err):
		detail = "请求或下载超时"
	case errors.Is(err, context.Canceled):
		detail = "请求已取消"
	}
	return &model.SourceError{Kind: model.ErrKindNetwork, Stage: stage, Detail: detail, Err: err}
}
