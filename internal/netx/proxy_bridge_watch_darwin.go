//go:build darwin

package netx

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

type peerCloseProber struct {
	kq int
}

func newPeerCloseProber() (peerCloseProber, bool) {
	kq, err := unix.Kqueue()
	if err != nil {
		return peerCloseProber{kq: -1}, false
	}
	return peerCloseProber{kq: kq}, true
}

func (p *peerCloseProber) close() {
	if p.kq >= 0 {
		_ = unix.Close(p.kq)
		p.kq = -1
	}
}

func (p *peerCloseProber) probe(rawConn syscall.RawConn, receivedBytes, contentLength int64, requireFullBody bool) (abort, stop bool) {
	ctrlErr := rawConn.Control(func(fd uintptr) {
		changes := []unix.Kevent_t{{
			Ident:  uint64(fd),
			Filter: unix.EVFILT_READ,
			Flags:  unix.EV_ADD | unix.EV_ONESHOT,
		}}
		var events [1]unix.Kevent_t
		zero := unix.Timespec{}
		n, keErr := unix.Kevent(p.kq, changes, events[:], &zero)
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
		if ev.Flags&unix.EV_EOF != 0 {
			if requireFullBody {
				unread, nreadErr := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_NREAD)
				if nreadErr != nil || receivedBytes+int64(unread) < contentLength {
					abort = true
				}
			}
			// Clean peer half-close (EV_EOF, Fflags == 0): stop watching once the
			// body completeness check has settled instead of polling every 20ms.
			stop = true
		}
	})
	if ctrlErr != nil {
		return false, true
	}
	return abort, stop
}
