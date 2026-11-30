//go:build !windows

package epg

import "errors"

func openWindowsCalendarFile(string) error {
	return errors.New("epg: Windows calendar integration is unavailable")
}
