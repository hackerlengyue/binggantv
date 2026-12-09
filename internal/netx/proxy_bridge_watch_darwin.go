//go:build darwin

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
		kq, err := unix.Kqueue()
		if err != nil {
			stop = true
			return
		}
		defer unix.Close(kq)

		changes := []unix.Kevent_t{{
			Ident:  uint64(fd),
			Filter: unix.EVFILT_READ,
			Flags:  unix.EV_ADD | unix.EV_ONESHOT,
		}}
		var events [1]unix.Kevent_t
		zero := unix.Timespec{}
		n, keErr := unix.Kevent(kq, changes, events[:], &zero)
		if keErr != nil {
			if errors.Is(keErr, unix.EINTR) {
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
		ev := events[0]
		if ev.Flags&unix.EV_ERROR != 0 || (ev.Flags&unix.EV_EOF != 0 && ev.Fflags != 0) {
			abort = true
			stop = true
			return
		}
		if ev.Flags&unix.EV_EOF != 0 && requireFullBody {
			unread, nreadErr := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_NREAD)
			if nreadErr != nil {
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
