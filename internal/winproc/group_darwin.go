package winproc

import "golang.org/x/sys/unix"

func waitForGroupLeaderExit(pid int) bool {
	queue, err := unix.Kqueue()
	if err != nil {
		return false
	}
	defer unix.Close(queue)
	unix.CloseOnExec(queue)
	var change, event [1]unix.Kevent_t
	unix.SetKevent(&change[0], pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT)
	change[0].Fflags = unix.NOTE_EXIT
	// Register separately so an interrupted wait doesn't add the filter twice.
	if _, err := unix.Kevent(queue, change[:], nil, nil); err != nil {
		return err == unix.ESRCH
	}
	for {
		count, err := unix.Kevent(queue, nil, event[:], nil)
		if err != unix.EINTR {
			return err == nil && count == 1 && event[0].Fflags&unix.NOTE_EXIT != 0
		}
	}
}
