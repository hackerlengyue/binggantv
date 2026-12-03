package winproc

import (
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func waitForGroupLeaderExit(pid int) bool {
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if err == nil {
			return true
		}
		if err != unix.EINTR {
			return waitForGroupLeaderExitProc(pid)
		}
	}
}

func waitForGroupLeaderExitProc(pid int) bool {
	if pid <= 0 {
		return false
	}
	statPath := "/proc/" + strconv.Itoa(pid) + "/stat"
	for {
		raw, err := os.ReadFile(statPath)
		if err != nil {
			return syscall.Kill(pid, 0) == syscall.ESRCH
		}
		if end := strings.LastIndexByte(string(raw), ')'); end >= 0 && end+2 < len(raw) {
			state := raw[end+2]
			if state == 'Z' || state == 'X' {
				return true
			}
		} else {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}
