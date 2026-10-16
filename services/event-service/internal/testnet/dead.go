// Package testnet holds the smallest network stand-ins a unit test needs: a
// listener that is up and says nothing back.
//
// It is a package of its own rather than part of internal/testutil for a
// dependency reason rather than a question of taste. testutil imports
// internal/app, and app imports internal/database and internal/service — so the
// tests belonging to those two packages cannot import testutil at all, the
// import being a cycle, and those are exactly the packages whose tests need a
// peer that hangs up. This one imports nothing but the standard library, so any
// package's tests can reach it.
package testnet

import (
	"net"
	"testing"
)

// DeadAddr returns the address of a TCP listener that accepts every connection
// and closes it at once.
//
// It is the shape of "the peer is gone" a test can produce without a peer, and
// it is a different failure from a port nothing is bound to: the socket is up,
// so the handshake is attempted and nothing comes back, and every command after
// it fails on the write or the read. A listener closed for good refuses one
// layer earlier, at the connect, where a client can see it before it has sent
// anything.
//
// What a caller wraps around the address is its own, because that is where the
// behaviour under test lives: a client carrying the caller's retry policy, or a
// URL for a constructor that opens one.
func DeadAddr(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	return listener.Addr().String()
}
