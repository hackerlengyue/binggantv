//go:build windows

package store

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

func renameQuarantinedFile(from, to string) error {
	for attempt := 0; ; attempt++ {
		err := os.Rename(from, to)
		if attempt == 5 || (!errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED)) {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
}
