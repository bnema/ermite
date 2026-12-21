// SPDX-License-Identifier: AGPL-3.0-or-later

package gitpush

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"time"

	"bnema.dev/ermite/internal/domain"
)

const (
	mirrorDialResolveTimeout = 15 * time.Second
	mirrorDialConnectTimeout = 30 * time.Second
)

// DialMirror resolves host once, verifies that every resolved IP is publicly
// routable via domain.CheckMirrorIP, and dials the validated IP directly so
// DNS rebinding cannot redirect the connection to a private or loopback target.
func DialMirror(
	ctx context.Context,
	host, port string,
	lookup func(context.Context, string, string) ([]netip.Addr, error),
	dial func(context.Context, string, string) (net.Conn, error),
) (net.Conn, error) {
	if err := domain.CheckMirrorHost(host); err != nil {
		return nil, err
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return nil, fmt.Errorf("%w: invalid mirror port %q", domain.ErrInvalid, port)
	}
	var addrs []netip.Addr
	if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
		addrs = []netip.Addr{ip}
	} else {
		if lookup == nil {
			lookup = net.DefaultResolver.LookupNetIP
		}
		resolveCtx, cancel := context.WithTimeout(ctx, mirrorDialResolveTimeout)
		addrs, err = lookup(resolveCtx, "ip", host)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("resolve mirror host %q: %w", host, err)
		}
		if len(addrs) == 0 {
			return nil, fmt.Errorf("resolve mirror host %q: no addresses found", host)
		}
	}
	// Reject if any returned IP is private/loopback/non-public.
	for _, ip := range addrs {
		if err := domain.CheckMirrorIP(ip); err != nil {
			return nil, fmt.Errorf("mirror host %q resolved to disallowed address: %w", host, err)
		}
	}
	if dial == nil {
		d := &net.Dialer{Timeout: mirrorDialConnectTimeout}
		dial = d.DialContext
	}
	var lastErr error
	for _, ip := range addrs {
		target := net.JoinHostPort(ip.Unmap().WithZone("").String(), port)
		conn, dialErr := dial(ctx, "tcp", target)
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, lastErr
}

// RunMirrorDial is the SSH ProxyCommand entrypoint: it establishes a validated
// TCP connection to host:port and bridges stdin/stdout to it.
func RunMirrorDial(ctx context.Context, host, port string, stdin io.Reader, stdout, stderr io.Writer) error {
	conn, err := DialMirror(ctx, host, port, nil, nil)
	if err != nil {
		if stderr != nil {
			_, _ = fmt.Fprintf(stderr, "ermite mirror-dial: %v\n", err)
		}
		return err
	}
	defer func() { _ = conn.Close() }()

	return bridge(ctx, conn, stdin, stdout)
}

// bridge copies between conn and stdin/stdout until the remote closes conn. It
// does not wait for stdin to end then: ssh keeps it open until it sees the end
// of stdout, which only comes when this process exits.
func bridge(ctx context.Context, conn net.Conn, stdin io.Reader, stdout io.Writer) error {
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	go func() {
		_, _ = io.Copy(conn, stdin)
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	_, copyErr := io.Copy(stdout, conn)
	if copyErr != nil && !errors.Is(copyErr, net.ErrClosed) && ctx.Err() == nil {
		return copyErr
	}
	return nil
}
