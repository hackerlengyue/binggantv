package winproc

import (
	"time"

	"golang.org/x/sys/unix"
)

const darwinProcZombie = 5 // SZOMB in <sys/proc.h>

var (
	keventFn          = unix.Kevent
	sysctlKinfoProcFn = unix.SysctlKinfoProc
)

func waitForGroupLeaderExit(pid int) bool {
	queue, err := unix.Kqueue()
	if err == nil {
		defer unix.Close(queue)
		unix.CloseOnExec(queue)
		if waitForGroupLeaderExitOnQueue(queue, pid) {
			return true
		}
	}
	return waitForGroupLeaderExitSysctl(pid)
}

func waitForGroupLeaderExitSysctl(pid int) bool {
	if pid <= 0 {
		return false
	}
	for {
		kp, err := sysctlKinfoProcFn("kern.proc.pid", pid)
		if err != nil {
			return err == unix.ESRCH || err == unix.ENOENT
		}
		if kp.Proc.P_stat == darwinProcZombie {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForGroupLeaderExitOnQueue(queue, pid int) bool {
	var change, event [1]unix.Kevent_t
	unix.SetKevent(&change[0], pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT)
	change[0].Fflags = unix.NOTE_EXIT
	// Register separately so an interrupted wait doesn't add the filter twice.
	for {
		_, err := keventFn(queue, change[:], nil, nil)
		if err == nil {
			break
		}
		if err == unix.EINTR {
			continue
		}
		return err == unix.ESRCH
	}
	for {
		count, err := keventFn(queue, nil, event[:], nil)
		if err != unix.EINTR {
			return err == nil && count == 1 && event[0].Fflags&unix.NOTE_EXIT != 0
		}
	}
}
