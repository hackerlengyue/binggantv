//go:build unix

package dlna

import "syscall"

const mdnsMsgTruncFlag = syscall.MSG_TRUNC

func isDatagramTruncated(flags int, _ error) bool {
	return flags&mdnsMsgTruncFlag != 0
}
