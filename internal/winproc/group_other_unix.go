//go:build unix && !linux && !darwin

package winproc

func waitForGroupLeaderExit(pid int) bool { return false }
