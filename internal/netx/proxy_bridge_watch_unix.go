//go:build darwin || linux

package netx

import (
	"net"
	"syscall"
	"time"
)

// proxyBridgeWatchPeerCloseAfterStage monitors client for peer FIN/RST without consuming
// additional bytes from the socket receive buffer once the staging buffer is full.
// It returns true when the peer reports a socket error / TCP RST, or when requireFullBody
// is true and the peer closes before sending contentLength total body bytes.
func proxyBridgeWatchPeerCloseAfterStage(client net.Conn, done <-chan struct{}, receivedBytes, contentLength int64, requireFullBody bool) bool {
	sc, ok := client.(syscall.Conn)
	if !ok {
		return false
	}
	rawConn, err := sc.SyscallConn()
	if err != nil {
		return false
	}
	prober, ok := newPeerCloseProber()
	if !ok {
		return false
	}
	defer prober.close()

	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-done:
			return false
		default:
		}
		abort, stop := prober.probe(rawConn, receivedBytes, contentLength, requireFullBody)
		if stop {
			select {
			case <-done:
				return false
			default:
			}
			return abort
		}
		select {
		case <-done:
			return false
		case <-ticker.C:
		}
	}
}
