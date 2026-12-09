//go:build linux

package netx

import (
	"errors"
	"net"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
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

	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-done:
			return false
		default:
		}
		abort, stop := proxyBridgeProbePeerClose(rawConn, receivedBytes, contentLength, requireFullBody)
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

func proxyBridgeProbePeerClose(rawConn syscall.RawConn, receivedBytes, contentLength int64, requireFullBody bool) (abort, stop bool) {
	ctrlErr := rawConn.Control(func(fd uintptr) {
		fds := []unix.PollFd{{
			Fd:     int32(fd),
			Events: unix.POLLRDHUP | unix.POLLERR | unix.POLLHUP,
		}}
		n, pollErr := unix.Poll(fds, 0)
		if pollErr != nil {
			if errors.Is(pollErr, unix.EINTR) {
				return
			}
			stop = true
			return
		}

		soErr, sockErr := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_ERROR)
		if sockErr != nil {
			stop = true
			return
		}
		if soErr != 0 {
			abort = true
			stop = true
			return
		}

		if n == 0 {
			return
		}
		revents := fds[0].Revents
		if revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
			abort = true
			stop = true
			return
		}
		if revents&(unix.POLLRDHUP|unix.POLLHUP) != 0 && requireFullBody {
			unread, ioctlErr := unix.IoctlGetInt(int(fd), unix.TIOCINQ)
			if ioctlErr != nil {
				abort = true
				stop = true
				return
			}
			if receivedBytes+int64(unread) < contentLength {
				abort = true
				stop = true
				return
			}
		}
	})
	if ctrlErr != nil {
		return false, true
	}
	return abort, stop
}
