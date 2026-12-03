//go:build !unix && !windows

package dlna

const mdnsMsgTruncFlag = 0

func isDatagramTruncated(int, error) bool {
	return false
}
