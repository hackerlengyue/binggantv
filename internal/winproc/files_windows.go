package winproc

import (
	"errors"
	"time"

	"golang.org/x/sys/windows"
)

// RetrySharingViolation gives short-lived readers time to release a file
// being replaced or removed. Permanent failures are returned to the caller.
func RetrySharingViolation(change func() error) error {
	const (
		retries    = 5
		retryDelay = 20 * time.Millisecond
	)
	for attempt := 0; ; attempt++ {
		err := change()
		// A rename over an open destination can also report access denied.
		if attempt == retries ||
			!(errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
				errors.Is(err, windows.ERROR_DELETE_PENDING) || errors.Is(err, windows.ERROR_ACCESS_DENIED)) {
			return err
		}
		time.Sleep(retryDelay)
	}
}
