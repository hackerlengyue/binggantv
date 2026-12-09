//go:build !darwin && !linux

package netx

import "net"

func proxyBridgeWatchPeerCloseAfterStage(net.Conn, <-chan struct{}, int64, int64, bool) bool {
	return false
}
