//go:build linux

package netx

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

type peerCloseProber struct{}

func newPeerCloseProber() (peerCloseProber, bool) { return peerCloseProber{}, true }
func (*peerCloseProber) close()                   {}

func (*peerCloseProber) probe(rawConn syscall.RawConn, receivedBytes, contentLength int64, requireFullBody bool) (abort, stop bool) {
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
		if revents&(unix.POLLRDHUP|unix.POLLHUP) != 0 {
			if requireFullBody {
				unread, ioctlErr := unix.IoctlGetInt(int(fd), unix.TIOCINQ)
				if ioctlErr != nil || receivedBytes+int64(unread) < contentLength {
					abort = true
				}
			}
			stop = true
		}
	})
	if ctrlErr != nil {
		return false, true
	}
	return abort, stop
}
