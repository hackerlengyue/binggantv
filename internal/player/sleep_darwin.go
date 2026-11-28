//go:build darwin

package player

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

func init() {
	sleepHolderStarter = startDarwinSleepHolder
}

// startDarwinSleepHolder holds a power assertion through "caffeinate -d -i
// -w <pid>". -w binds the helper to this process: caffeinate exits by itself
// once this process is gone, so none can outlive the app even when the app is
// killed before it gets to stop the holder. -d and -i keep the display and the
// system from idling off while media plays; closing the lid still sleeps.
func startDarwinSleepHolder() (sleepHolder, error) {
	bin, err := externalLookPath("caffeinate")
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin, "-d", "-i", "-w", strconv.Itoa(os.Getpid()))
	// Own process group: a Ctrl-C aimed at a terminal running the app must not
	// take the helper down with it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sleepSpawn(cmd); err != nil {
		return nil, err
	}
	return newProcessSleepHolder(cmd, nil), nil
}
