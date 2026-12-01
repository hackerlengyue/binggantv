package netx

import (
	"io"
	"sync"
)

// netxCopyBufferSize matches io.Copy's own default, so pooling a tunnel buffer changes no
// behavior while removing the per-connection 32 KiB allocation.
const netxCopyBufferSize = 32 << 10

// netxCopyBufPool reuses copy buffers for proxied streams. A bridge relays thousands of HLS
// segments per session, and a fresh buffer for every direction of every request would
// dominate its steady-state garbage.
var netxCopyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, netxCopyBufferSize)
		return &buf
	},
}

// netxCopyBuffer copies src to dst through a pooled buffer. WriterTo/ReaderFrom fast paths
// still win, exactly as in io.Copy.
func netxCopyBuffer(dst io.Writer, src io.Reader) (int64, error) {
	if writer, ok := src.(io.WriterTo); ok {
		return writer.WriteTo(dst)
	}
	if reader, ok := dst.(io.ReaderFrom); ok {
		return reader.ReadFrom(src)
	}
	bufPtr, _ := netxCopyBufPool.Get().(*[]byte)
	if bufPtr == nil || len(*bufPtr) == 0 {
		buf := make([]byte, netxCopyBufferSize)
		bufPtr = &buf
	}
	written, err := io.CopyBuffer(dst, src, *bufPtr)
	netxCopyBufPool.Put(bufPtr)
	return written, err
}
