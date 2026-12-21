// SPDX-License-Identifier: AGPL-3.0-or-later

package gitpush

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

func TestDialMirrorBlocksPrivateAndRebinding(t *testing.T) {
	disallowed := []struct {
		name  string
		host  string
		addrs []netip.Addr
	}{
		{"localhost", "localhost", nil},
		{"sub.localhost", "api.localhost", nil},
		{"loopback ipv4 literal", "127.0.0.1", nil},
		{"loopback ipv6 literal", "::1", nil},
		{"metadata literal", "169.254.169.254", nil},
		{"rfc1918 10/8", "10.1.2.3", nil},
		{"rfc1918 172.16/12", "172.16.5.4", nil},
		{"rfc1918 192.168/16", "192.168.1.1", nil},
		{"ipv6 ula", "fc00::1", nil},
		{"ipv6 link-local", "fe80::1", nil},
		{"dns resolves to loopback", "rebind.example", []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
		{"dns resolves to metadata", "meta.example", []netip.Addr{netip.MustParseAddr("169.254.169.254")}},
		{"dns resolves to ipv4-mapped loopback", "mapped.example", []netip.Addr{netip.MustParseAddr("::ffff:127.0.0.1")}},
		{"dns returns public and private mixed", "dual.example", []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("10.0.0.1")}},
	}
	for _, tc := range disallowed {
		t.Run(tc.name, func(t *testing.T) {
			dialed := false
			lookup := func(_ context.Context, _, _ string) ([]netip.Addr, error) {
				return tc.addrs, nil
			}
			dial := func(_ context.Context, _, _ string) (net.Conn, error) {
				dialed = true
				c1, c2 := net.Pipe()
				_ = c2.Close()
				return c1, nil
			}
			conn, err := DialMirror(context.Background(), tc.host, "22", lookup, dial)
			require.Error(t, err)
			require.Nil(t, conn)
			require.False(t, dialed, "dial must not be invoked for disallowed targets")
		})
	}
}

func TestDialMirrorDialsResolvedPublicIPDirectly(t *testing.T) {
	var dialedAddr string
	lookupCalls := 0
	lookup := func(_ context.Context, _, host string) ([]netip.Addr, error) {
		lookupCalls++
		require.Equal(t, "git.example.com", host)
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	dial := func(_ context.Context, network, addr string) (net.Conn, error) {
		require.Equal(t, "tcp", network)
		dialedAddr = addr
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}
	conn, err := DialMirror(context.Background(), "git.example.com", "2222", lookup, dial)
	require.NoError(t, err)
	require.NotNil(t, conn)
	_ = conn.Close()
	require.Equal(t, 1, lookupCalls)
	require.Equal(t, "93.184.216.34:2222", dialedAddr, "must dial validated IP directly to prevent DNS rebinding")
}

func TestBridgeEndsWhenRemoteCloses(t *testing.T) {
	remote, conn := net.Pipe()
	stdin, stdinW := io.Pipe() // stays open, as ssh keeps it
	t.Cleanup(func() { _ = stdinW.Close() })
	var stdout bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- bridge(t.Context(), conn, stdin, &stdout) }()
	_, err := remote.Write([]byte("bye"))
	require.NoError(t, err)
	require.NoError(t, remote.Close())
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the bridge waits for stdin after the remote closed")
	}
	require.Equal(t, "bye", stdout.String())
}

func TestPushRejectsPrivateTargetAndSetsProxyCommand(t *testing.T) {
	cfg, req := setup(t)
	cfg.AllowedProtocols = "ssh"
	cfg.DialHelper = "/usr/local/bin/ermite"

	ran := filepath.Join(t.TempDir(), "ran")
	report := filepath.Join(t.TempDir(), "env")
	script := filepath.Join(t.TempDir(), "git")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\ntouch '"+ran+"'\nenv > '"+report+"'\n"), 0700))
	cfg.Bin = script

	// Private/loopback target is rejected before git runs or any key is written.
	req.URL = "ssh://git@127.0.0.1:2222/acme/repo"
	_, err := New(cfg).Push(context.Background(), req)
	var me *domain.MirrorError
	require.ErrorAs(t, err, &me)
	require.Equal(t, domain.MirrorClassInternal, me.Class)
	require.NoFileExists(t, ran)
	require.NoDirExists(t, cfg.TempDir)

	// Public target runs with ProxyCommand set to the dial helper.
	req.URL = "git@github.com:acme/repo.git"
	_, err = New(cfg).Push(context.Background(), req)
	require.NoError(t, err)
	require.FileExists(t, ran)
	env, err := os.ReadFile(report)
	require.NoError(t, err)
	require.Contains(t, string(env), "ProxyCommand="+quote(quote("/usr/local/bin/ermite") + " mirror-dial -- %h %p")[1:len(quote(quote("/usr/local/bin/ermite")+" mirror-dial -- %h %p"))-1])

	// AllowPrivateAddrs disables ProxyCommand and allows loopback targets (for tests).
	cfg.AllowPrivateAddrs = true
	req.URL = "ssh://git@127.0.0.1:2222/acme/repo"
	_, err = New(cfg).Push(context.Background(), req)
	require.NoError(t, err)
	env, err = os.ReadFile(report)
	require.NoError(t, err)
	require.NotContains(t, string(env), "ProxyCommand=")
}
