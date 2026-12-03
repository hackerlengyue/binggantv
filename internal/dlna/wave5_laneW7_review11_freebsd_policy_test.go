//go:build unix

package dlna

// Wave-5 Lane W5-7 Codex review #11 regression coverage for findings 1-3, the
// FreeBSD egress policy that runs on every Unix so it can be tested natively.

import (
	"errors"
	"net"
	"net/netip"
	"sync"
	"syscall"
	"testing"
)

// TestWave5Review11FreeBSDPinnedSourceBindsOnce covers finding 1: when the peer
// link already pinned net.Dialer.LocalAddr, the Control callback must not bind
// the source again. Go's net package performs that bind after Control returns,
// and a second bind on the bound socket fails with EINVAL on FreeBSD.
func TestWave5Review11FreeBSDPinnedSourceBindsOnce(t *testing.T) {
	device := net.Interface{Index: 3, Name: "lan0"}
	addrs := []net.Addr{
		&net.IPNet{IP: net.IPv4(192, 168, 1, 10), Mask: net.CIDRMask(24, 32)},
	}
	const dst = "192.168.1.50:49152"

	t.Run("pinned LocalAddr is bound only by net.Dialer", func(t *testing.T) {
		var fibCalls, bindCalls int
		control := freeBSDDialControl(device, addrs, netip.MustParseAddr("192.168.1.10"), 1,
			func(int, netip.Addr) (int, error) { return device.Index, nil },
			func(int, int) error {
				fibCalls++
				return nil
			},
			func(int, netip.Addr, int) error {
				bindCalls++
				return nil
			})
		if err := control("tcp4", dst, &review10RawConn{descriptor: 7}); err != nil {
			t.Fatalf("control = %v, want nil", err)
		}
		if fibCalls != 1 {
			t.Fatalf("SO_SETFIB calls = %d, want the FIB still selected once", fibCalls)
		}
		if bindCalls != 0 {
			t.Fatalf("Control bound the source %d time(s) although net.Dialer already binds LocalAddr (EINVAL on FreeBSD)", bindCalls)
		}
	})

	t.Run("dynamically selected source is bound exactly once", func(t *testing.T) {
		var fibCalls, bindCalls int
		var gotSource netip.Addr
		control := freeBSDDialControl(device, addrs, netip.Addr{}, 1,
			func(int, netip.Addr) (int, error) { return device.Index, nil },
			func(int, int) error {
				fibCalls++
				return nil
			},
			func(_ int, source netip.Addr, _ int) error {
				bindCalls++
				gotSource = source
				return nil
			})
		if err := control("tcp4", dst, &review10RawConn{descriptor: 7}); err != nil {
			t.Fatalf("control = %v, want nil", err)
		}
		if fibCalls != 1 || bindCalls != 1 || gotSource != netip.MustParseAddr("192.168.1.10") {
			t.Fatalf("setfib=%d bind=%d source=%s, want one of each for 192.168.1.10", fibCalls, bindCalls, gotSource)
		}
	})
}

// TestWave5Review11FreeBSDRouteSelectsFIBZero covers finding 2: SO_SETFIB must
// be applied for FIB 0 too, because a process can run on a non-zero default
// FIB, and only a kernel without multi-FIB support may skip it.
func TestWave5Review11FreeBSDRouteSelectsFIBZero(t *testing.T) {
	for _, fib := range []int{0, 1, 7} {
		applied := 0
		if err := freeBSDRouteSelectFIB(fib, func() error {
			applied++
			return nil
		}); err != nil || applied != 1 {
			t.Fatalf("FIB %d: applied=%d err=%v, want SO_SETFIB attempted once", fib, applied, err)
		}
	}

	if err := freeBSDRouteSelectFIB(0, func() error { return syscall.ENOPROTOOPT }); err != nil {
		t.Fatalf("FIB 0 on a kernel without multi-FIB = %v, want tolerated", err)
	}
	if err := freeBSDRouteSelectFIB(1, func() error { return syscall.ENOPROTOOPT }); err == nil {
		t.Fatal("FIB 1 on a kernel without multi-FIB was tolerated")
	}
	other := errors.New("setsockopt failed")
	if err := freeBSDRouteSelectFIB(0, func() error { return other }); !errors.Is(err, other) {
		t.Fatalf("unexpected failure = %v, want it surfaced", err)
	}
}

// TestWave5Review11FreeBSDRouteRequestIdentity covers finding 3: every RTM_GET
// request gets a unique sequence number, and replies are accepted only when both
// the pid and the sequence number match, so stale or concurrent replies on the
// shared routing socket cannot be confused with the answer to this query.
func TestWave5Review11FreeBSDRouteRequestIdentity(t *testing.T) {
	t.Run("sequence numbers are unique under concurrency", func(t *testing.T) {
		const workers, perWorker = 8, 500
		seen := make(map[int32]int, workers*perWorker)
		var mu sync.Mutex
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range perWorker {
					seq := nextFreeBSDRouteRequestSeq()
					if seq <= 0 {
						t.Errorf("sequence number %d is not positive", seq)
					}
					mu.Lock()
					seen[seq]++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if len(seen) != workers*perWorker {
			t.Fatalf("unique sequence numbers = %d, want %d", len(seen), workers*perWorker)
		}
		for seq, count := range seen {
			if count != 1 {
				t.Fatalf("sequence number %d was allocated %d times", seq, count)
			}
		}
	})

	t.Run("replies must match pid and sequence", func(t *testing.T) {
		const pid, seq = int32(1234), int32(7)
		for _, tc := range []struct {
			name     string
			version  uint8
			typ      uint8
			replyPID int32
			replySeq int32
			want     bool
		}{
			{"matching reply", freeBSDRTMVersion, freeBSDRTMGet, pid, seq, true},
			{"other process pid", freeBSDRTMVersion, freeBSDRTMGet, pid + 1, seq, false},
			{"stale sequence", freeBSDRTMVersion, freeBSDRTMGet, pid, seq - 1, false},
			{"other message type", freeBSDRTMVersion, freeBSDRTMGet + 1, pid, seq, false},
			{"wrong version", freeBSDRTMVersion + 1, freeBSDRTMGet, pid, seq, false},
		} {
			if got := freeBSDRouteReplyMatches(tc.version, tc.typ, tc.replyPID, tc.replySeq, pid, seq); got != tc.want {
				t.Errorf("%s: matched=%t, want %t", tc.name, got, tc.want)
			}
		}
	})
}
