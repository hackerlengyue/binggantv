//go:build windows

package dlna

import (
	"errors"

	"golang.org/x/sys/windows"
)

const mdnsMsgTruncFlag = winsockMsgTrunc

func isDatagramTruncated(flags int, err error) bool {
	return flags&mdnsMsgTruncFlag != 0 || errors.Is(err, windows.WSAEMSGSIZE)
}
