// SPDX-License-Identifier: Apache-2.0

package nfs

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

const (
	progNFS   = 100003
	progMount = 100005

	acceptSuccess      = 0
	acceptProgMismatch = 2
)

// TestGatewayServesOnlyNFSv3 drives the real Serve over loopback with raw ONC RPC calls and
// asserts what a client negotiating a version sees: v3 NFS and MOUNT answer, and NFSv4 -- which
// go-nfs v0.1.0 serves by default -- gets PROG_MISMATCH naming 3..3, so a client mounting
// without vers=3 falls back to v3 rather than landing on an implementation lith has never
// exercised. See servedNFSVersions.
//
// Through Serve, not a hand-built go-nfs Server: the pin lives in Serve, and a test that
// constructed its own server would pass with the pin deleted (the newGateway comment is the
// history of exactly that).
func TestGatewayServesOnlyNFSv3(t *testing.T) {
	h, _ := testGateway(t, map[string][]byte{"a.txt": []byte("hello")})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, ln, h.cfg) }()
	// A mounted client holds its TCP connection open between requests, and go-nfs v0.1.0's
	// Serve now closes and waits for every connection when the listener closes (v0.0.4 returned
	// at once). Keep one open and idle across the cancel -- after a round trip, so the server
	// has accepted it and is blocked reading -- to prove shutdown does not wait on it forever.
	idle := dialGateway(t, ln.Addr().String())
	if stat, _, _ := rpcOn(t, idle, 0x0fff, progNFS, 3, 0); stat != acceptSuccess {
		t.Fatalf("idle connection NULL: accept_stat = %d", stat)
	}
	_ = idle.SetDeadline(time.Time{})
	t.Cleanup(func() { _ = idle.Close() }) // runs after the cancel below: cleanups are LIFO
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			// Cancel closes the listener, so Serve ends on Accept's error.
			if err != nil && !errors.Is(err, net.ErrClosed) {
				t.Errorf("Serve after cancel: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Serve did not return after cancel")
		}
	})

	cases := []struct {
		name            string
		prog, vers, prc uint32
		wantStat        uint32
	}{
		{"nfs v3 NULL", progNFS, 3, 0, acceptSuccess},
		{"mount v3 NULL", progMount, 3, 0, acceptSuccess},
		{"nfs v4 NULL", progNFS, 4, 0, acceptProgMismatch},
		{"nfs v4 COMPOUND", progNFS, 4, 1, acceptProgMismatch},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stat, low, high := rpcCall(t, ln.Addr().String(), uint32(0x1000+i), c.prog, c.vers, c.prc)
			if stat != c.wantStat {
				t.Fatalf("accept_stat = %d, want %d", stat, c.wantStat)
			}
			if stat == acceptProgMismatch && (low != 3 || high != 3) {
				t.Fatalf("PROG_MISMATCH names %d..%d, want 3..3", low, high)
			}
		})
	}
}

// rpcCall makes one call on a fresh connection; see rpcOn.
func rpcCall(t *testing.T, addr string, xid, prog, vers, proc uint32) (stat, low, high uint32) {
	t.Helper()
	conn := dialGateway(t, addr)
	defer func() { _ = conn.Close() }()
	return rpcOn(t, conn, xid, prog, vers, proc)
}

func dialGateway(t *testing.T, addr string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return conn
}

// rpcOn sends one ONC RPC call (RFC 5531) with AUTH_NULL credentials on conn and returns the
// reply's accept_stat, plus the mismatch range when it is PROG_MISMATCH. It fails the test on
// anything but an accepted reply to this xid.
func rpcOn(t *testing.T, conn net.Conn, xid, prog, vers, proc uint32) (stat, low, high uint32) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	// xid, CALL, rpcvers 2, prog, vers, proc, cred AUTH_NULL (flavor, len), verf AUTH_NULL.
	body := make([]byte, 0, 40)
	for _, w := range []uint32{xid, 0, 2, prog, vers, proc, 0, 0, 0, 0} {
		body = binary.BigEndian.AppendUint32(body, w)
	}
	rec := binary.BigEndian.AppendUint32(nil, 0x80000000|uint32(len(body)))
	if _, err := conn.Write(append(rec, body...)); err != nil {
		t.Fatalf("write: %v", err)
	}

	var mark [4]byte
	if _, err := io.ReadFull(conn, mark[:]); err != nil {
		t.Fatalf("read record mark: %v", err)
	}
	reply := make([]byte, binary.BigEndian.Uint32(mark[:])&^0x80000000)
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("read reply: %v", err)
	}
	word := func() uint32 {
		if len(reply) < 4 {
			t.Fatal(errors.New("reply truncated"))
		}
		w := binary.BigEndian.Uint32(reply)
		reply = reply[4:]
		return w
	}
	if got := word(); got != xid {
		t.Fatalf("reply xid = %#x, want %#x", got, xid)
	}
	if mt := word(); mt != 1 {
		t.Fatalf("msg_type = %d, want REPLY", mt)
	}
	if rs := word(); rs != 0 {
		t.Fatalf("reply_stat = %d, want MSG_ACCEPTED", rs)
	}
	_ = word() // verifier flavor
	if n := word(); n > 0 {
		pad := (n + 3) &^ 3
		if uint32(len(reply)) < pad {
			t.Fatal("verifier truncated")
		}
		reply = reply[pad:]
	}
	stat = word()
	if stat == acceptProgMismatch {
		low, high = word(), word()
	}
	return stat, low, high
}
