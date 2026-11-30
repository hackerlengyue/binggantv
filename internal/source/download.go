package source

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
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
	if !catalog {
		if client.Timeout <= 0 {
			client.Timeout = sourceRequestTimeout
		}
		return client.Do(req)
	}
	client.Timeout = 0
	return DoWithBodyIdle(client, req, HTTPDownloadIdleTimeout)
}

// DoWithBodyIdle cancels a request if headers or an individual body read
// stalls. The transport can still apply its own, shorter header deadline.
// The caller must close the returned body.
func DoWithBodyIdle(client *http.Client, req *http.Request, idle time.Duration) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	timer := time.AfterFunc(idle, func() { cancel(context.DeadlineExceeded) })
	resp, err := client.Do(req.WithContext(ctx))
	if !timer.Stop() {
		cancel(context.DeadlineExceeded)
	}
	if err == nil && ctx.Err() == nil {
		resp.Body = &idleResponseBody{ReadCloser: resp.Body, ctx: ctx, cancel: cancel, idle: idle}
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
	ctx    context.Context
	cancel context.CancelCauseFunc
	idle   time.Duration
}

func (b *idleResponseBody) Read(p []byte) (int, error) {
	if cause := context.Cause(b.ctx); cause != nil {
		return 0, cause
	}
	timer := time.AfterFunc(b.idle, func() { b.cancel(context.DeadlineExceeded) })
	n, err := b.ReadCloser.Read(p)
	if !timer.Stop() {
		b.cancel(context.DeadlineExceeded)
	}
	if cause := context.Cause(b.ctx); cause != nil {
		return n, cause
	}
	return n, err
}

func (b *idleResponseBody) Close() error {
	b.cancel(nil)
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
