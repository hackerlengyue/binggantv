//go:build freebsd

package dlna

import (
	"net/netip"
	"slices"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func wave5Review13PadSA(sa []byte) []byte {
	stride := freeBSDSockaddrStride(len(sa))
	out := make([]byte, stride)
	copy(out, sa)
	return out
}

func wave5Review13Inet6SA(addr netip.Addr) []byte {
	var raw [unix.SizeofSockaddrInet6]byte
	sa := (*unix.RawSockaddrInet6)(unsafe.Pointer(&raw[0]))
	sa.Len = unix.SizeofSockaddrInet6
	sa.Family = unix.AF_INET6
	sa.Addr = addr.As16()
	return wave5Review13PadSA(raw[:])
}

func wave5Review13Inet4SA(addr netip.Addr) []byte {
	var raw [unix.SizeofSockaddrInet4]byte
	sa := (*unix.RawSockaddrInet4)(unsafe.Pointer(&raw[0]))
	sa.Len = unix.SizeofSockaddrInet4
	sa.Family = unix.AF_INET
	sa.Addr = addr.As4()
	return wave5Review13PadSA(raw[:])
}

func wave5Review13BuildRecord(ifIndex uint16, addrs int32, payload ...[]byte) []byte {
	total := unix.SizeofRtMsghdr
	for _, p := range payload {
		total += len(p)
	}
	buf := make([]byte, total)
	hdr := (*unix.RtMsghdr)(unsafe.Pointer(&buf[0]))
	hdr.Msglen = uint16(total)
	hdr.Version = unix.RTM_VERSION
	hdr.Type = unix.RTM_GET
	hdr.Flags = unix.RTF_UP
	hdr.Index = ifIndex
	hdr.Addrs = addrs
	off := unix.SizeofRtMsghdr
	for _, p := range payload {
		copy(buf[off:], p)
		off += len(p)
	}
	return buf
}

func TestWave5Review13FreeBSDRouteIPv6StrideAndNetmask(t *testing.T) {
	t.Run("ipv6_sa_size_stride_selects_most_specific", func(t *testing.T) {
		def := wave5Review13BuildRecord(9, unix.RTA_DST|unix.RTA_NETMASK,
			wave5Review13Inet6SA(netip.IPv6Unspecified()),
			wave5Review13PadSA(nil), // zero-length /0 mask
		)
		specific := wave5Review13BuildRecord(3, unix.RTA_DST|unix.RTA_NETMASK,
			wave5Review13Inet6SA(netip.MustParseAddr("2001:db8::")),
			wave5Review13Inet6SA(netip.MustParseAddr("ffff:ffff:ffff:ffff::")),
		)
		dump := append(def, specific...)
		got, err := freeBSDRouteDumpCandidates(dump, netip.MustParseAddr("2001:db8::21"))
		if err != nil {
			t.Fatalf("freeBSDRouteDumpCandidates error: %v", err)
		}
		if !slices.Equal(got, []int{3}) {
			t.Fatalf("candidates = %v, want [3]", got)
		}
	})

	t.Run("two_byte_af_inet_netmask_rejected", func(t *testing.T) {
		badMask := wave5Review13PadSA([]byte{2, unix.AF_INET})
		rec := wave5Review13BuildRecord(3, unix.RTA_DST|unix.RTA_NETMASK,
			wave5Review13Inet4SA(netip.MustParseAddr("192.0.2.0")),
			badMask,
		)
		if got, err := freeBSDRouteDumpCandidates(rec, netip.MustParseAddr("192.0.2.1")); err == nil {
			t.Fatalf("expected error for 2-byte AF_INET netmask, got candidates=%v", got)
		}
	})

	t.Run("family_mismatched_netmask_rejected", func(t *testing.T) {
		rec := wave5Review13BuildRecord(3, unix.RTA_DST|unix.RTA_NETMASK,
			wave5Review13Inet4SA(netip.MustParseAddr("192.0.2.0")),
			wave5Review13Inet6SA(netip.MustParseAddr("ffff:ffff::")),
		)
		if got, err := freeBSDRouteDumpCandidates(rec, netip.MustParseAddr("192.0.2.1")); err == nil {
			t.Fatalf("expected error for family-mismatched netmask, got candidates=%v", got)
		}
	})

	t.Run("route_reply_reads_past_eight_unrelated_broadcasts_within_deadline", func(t *testing.T) {
		makeReply := func(pid, seq int32, ifIndex uint16) []byte {
			buf := make([]byte, unix.SizeofRtMsghdr)
			hdr := (*unix.RtMsghdr)(unsafe.Pointer(&buf[0]))
			hdr.Msglen = uint16(len(buf))
			hdr.Version = unix.RTM_VERSION
			hdr.Type = unix.RTM_GET
			hdr.Pid = pid
			hdr.Seq = seq
			hdr.Index = ifIndex
			return buf
		}
		var queue [][]byte
		for i := int32(1); i <= 8; i++ {
			queue = append(queue, makeReply(100, i, 2))
		}
		queue = append(queue, makeReply(100, 99, 7))

		now := time.Unix(1_700_000_000, 0)
		var timevals []unix.Timeval
		got, err := readFreeBSDRouteReply(
			0, 0, netip.MustParseAddr("127.0.0.1"), 100, 99, 2*time.Second,
			func() time.Time { return now },
			func(_ int, _ int, _ int, tv *unix.Timeval) error {
				timevals = append(timevals, *tv)
				return nil
			},
			func(_ int, p []byte) (int, error) {
				msg := queue[0]
				queue = queue[1:]
				now = now.Add(100 * time.Millisecond)
				return copy(p, msg), nil
			},
		)
		if err != nil || got != 7 {
			t.Fatalf("readFreeBSDRouteReply = (%d, %v), want (7, nil)", got, err)
		}
		if len(timevals) != 9 || timevals[8].Sec != 1 || timevals[8].Usec != 200_000 {
			t.Fatalf("expected decreasing SO_RCVTIMEO budget, got %+v", timevals)
		}
	})

	t.Run("route_reply_rejects_match_completing_at_or_after_deadline", func(t *testing.T) {
		match := make([]byte, unix.SizeofRtMsghdr)
		hdr := (*unix.RtMsghdr)(unsafe.Pointer(&match[0]))
		hdr.Msglen = uint16(len(match))
		hdr.Version = unix.RTM_VERSION
		hdr.Type = unix.RTM_GET
		hdr.Pid = 100
		hdr.Seq = 99
		hdr.Index = 7

		start := time.Unix(1_700_000_000, 0)
		budget := 2 * time.Second
		now := start
		reads := 0
		got, err := readFreeBSDRouteReply(
			0, 0, netip.MustParseAddr("127.0.0.1"), 100, 99, budget,
			func() time.Time { return now },
			func(_ int, _ int, _ int, _ *unix.Timeval) error { return nil },
			func(_ int, p []byte) (int, error) {
				reads++
				if reads == 1 {
					now = start.Add(budget - time.Nanosecond)
					return 4, nil // short frame
				}
				now = start.Add(budget + 500*time.Nanosecond)
				return copy(p, match), nil
			},
		)
		if err == nil || got != 0 {
			t.Fatalf("readFreeBSDRouteReply after deadline = (%d, %v), want (0, timeout error)", got, err)
		}
	})
}
