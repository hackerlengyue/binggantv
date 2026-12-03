package netx

import (
	"context"
	"net"
	"net/netip"
	"time"
)

const dualStackFallbackDelay = 300 * time.Millisecond

// DialAttemptContext gives one sequential attempt an equal share of the
// remaining deadline. The caller must cancel it before trying the next address.
func DialAttemptContext(ctx context.Context, remaining int) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok && remaining > 1 {
		return context.WithTimeout(ctx, time.Until(deadline)/time.Duration(remaining))
	}
	return ctx, func() {}
}

// DialValidatedIPs tries prevalidated IP literals without resolving a hostname.
// The first IP's family has a head start, as in net.Dialer. Each family tries
// its addresses in order. Dial must honor context cancellation like DialContext.
func DialValidatedIPs(
	ctx context.Context, network, port string, ips []netip.Addr,
	dial func(context.Context, string, string) (net.Conn, error),
) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, &net.AddrError{Err: "no addresses to dial"}
	}
	if _, ok := ctx.Deadline(); !ok && len(ips) > 1 {
		// net/http can start a dial without a request deadline. Give the
		// address list a total budget even when only the base dialer has one.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}

	var primary, alternate []netip.Addr
	firstIsIPv4 := ips[0].Unmap().Is4()
	for _, ip := range ips {
		if ip.Unmap().Is4() == firstIsIPv4 {
			primary = append(primary, ip)
		} else {
			alternate = append(alternate, ip)
		}
	}
	if len(alternate) == 0 {
		return dialIPFamily(ctx, network, port, primary, dial)
	}

	raceCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		conn    net.Conn
		err     error
		primary bool
	}
	// An unbuffered send hands ownership to the receiver. If the race is
	// over, the sender retains ownership and closes its connection.
	results := make(chan result)
	run := func(ips []netip.Addr, primary bool) {
		conn, err := dialIPFamily(raceCtx, network, port, ips, dial)
		select {
		case results <- result{conn, err, primary}:
		case <-raceCtx.Done():
			if conn != nil {
				_ = conn.Close()
			}
		}
	}
	go run(primary, true)
	timer := time.NewTimer(dualStackFallbackDelay)
	defer timer.Stop()
	fallback := timer.C
	var primaryErr error
	for failed := 0; failed < 2; {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-fallback:
			fallback = nil
			go run(alternate, false)
		case res := <-results:
			if res.conn != nil {
				if err := ctx.Err(); err != nil {
					_ = res.conn.Close()
					return nil, err
				}
				return res.conn, nil
			}
			failed++
			if res.primary {
				primaryErr = res.err
				if fallback != nil {
					fallback = nil
					timer.Stop()
					go run(alternate, false)
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, primaryErr
}

func dialIPFamily(
	ctx context.Context, network, port string, ips []netip.Addr,
	dial func(context.Context, string, string) (net.Conn, error),
) (net.Conn, error) {
	var lastErr error
	for i, ip := range ips {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		attempt, cancel := DialAttemptContext(ctx, len(ips)-i)
		target := net.JoinHostPort(ip.String(), port)
		conn, err := dial(attempt, network, target)
		if err == nil {
			err = attempt.Err()
		}
		cancel()
		if err == nil && conn != nil {
			return conn, nil
		}
		if conn != nil {
			_ = conn.Close()
		}
		if err == nil {
			err = &net.OpError{Op: "dial", Net: network, Err: net.ErrClosed}
		}
		lastErr = err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, lastErr
}
