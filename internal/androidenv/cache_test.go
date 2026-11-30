package androidenv

import (
	"context"
	"net"
	"os"
	"slices"
	"testing"
	"time"
)

func TestFailoverDialerSetServersPreservesIdxWhenUnchanged(t *testing.T) {
	t.Parallel()

	var dialed []string
	d := newFailoverDialer([]string{"192.0.2.1:53", "1.1.1.1:53"}, func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		if addr == "192.0.2.1:53" {
			return &stubConn{readErr: os.ErrDeadlineExceeded}, nil
		}
		return &stubConn{data: []byte("ok")}, nil
	})

	conn1, err := d.DialContext(context.Background(), "udp")
	if err != nil {
		t.Fatalf("first DialContext failed: %v", err)
	}
	buf := make([]byte, 8)
	_, _ = conn1.Read(buf)
	_ = conn1.Close()

	// Refresh with identical servers must keep idx pointing at 1.1.1.1:53.
	d.setServers([]string{"192.0.2.1:53", "1.1.1.1:53"}, 0, false)

	conn2, err := d.DialContext(context.Background(), "udp")
	if err != nil {
		t.Fatalf("second DialContext failed: %v", err)
	}
	_ = conn2.Close()

	if len(dialed) != 2 || dialed[1] != "1.1.1.1:53" {
		t.Fatalf("dialed = %v, want second dial to stay on 1.1.1.1:53", dialed)
	}
}

func TestNameserverCacheSplitsResolvAndGetpropTTLs(t *testing.T) {
	t.Parallel()

	now := time.Unix(1000, 0)
	resolvCalls := 0
	getpropCalls := 0
	getpropReply := []string{"192.0.2.10:53"}

	c := newNameserverCache(
		func() []string {
			resolvCalls++
			return []string{"10.0.0.1:53"}
		},
		func() []string {
			getpropCalls++
			return append([]string(nil), getpropReply...)
		},
		[]string{"1.1.1.1:53"},
	)
	c.now = func() time.Time { return now }

	// First refresh reads both resolv and getprop.
	c.refreshIfExpired()
	if resolvCalls != 1 || getpropCalls != 1 {
		t.Fatalf("initial calls = (%d,%d), want (1,1)", resolvCalls, getpropCalls)
	}

	// After 31s: only resolv refreshes; getprop stays cached for 3m.
	now = now.Add(31 * time.Second)
	c.refreshIfExpired()
	if resolvCalls != 2 || getpropCalls != 1 {
		t.Fatalf("after 31s calls = (%d,%d), want (2,1)", resolvCalls, getpropCalls)
	}

	// After 3m1s from start: getprop refreshes too.
	now = now.Add(150 * time.Second)
	c.refreshIfExpired()
	if resolvCalls != 3 || getpropCalls != 2 {
		t.Fatalf("after 3m1s calls = (%d,%d), want (3,2)", resolvCalls, getpropCalls)
	}

	// DNS failure invalidates getprop cache immediately even within TTL.
	getpropReply = []string{"192.0.2.20:53"}
	_, _, gen := c.dialer.stateSnapshot()
	c.dialer.markFailed(gen)

	now = now.Add(1 * time.Second)
	c.refreshIfExpired()
	if getpropCalls != 3 {
		t.Fatalf("getpropCalls after failure invalidation = %d, want 3", getpropCalls)
	}
	got, _, _ := c.dialer.stateSnapshot()
	want := []string{"10.0.0.1:53", "192.0.2.20:53", "1.1.1.1:53"}
	if !slices.Equal(got, want) {
		t.Fatalf("servers = %v, want %v", got, want)
	}
}

func TestNameserverCacheInvalidatesOnInterfaceChange(t *testing.T) {
	t.Parallel()

	now := time.Unix(2000, 0)
	fp := "10.0.0.2/24"
	resolvCalls := 0
	getpropCalls := 0

	c := newNameserverCache(
		func() []string {
			resolvCalls++
			return []string{"10.0.0.1:53"}
		},
		func() []string {
			getpropCalls++
			return []string{"192.0.2.1:53"}
		},
		[]string{"1.1.1.1:53"},
	)
	c.now = func() time.Time { return now }
	c.ifaceFingerprint = func() string { return fp }

	c.refreshIfExpired()
	now = now.Add(5 * time.Second)
	c.refreshIfExpired()
	if resolvCalls != 1 || getpropCalls != 1 {
		t.Fatalf("same interface calls = (%d,%d), want (1,1)", resolvCalls, getpropCalls)
	}

	// Simulate failover having advanced off the first server.
	c.dialer.mu.Lock()
	c.dialer.idx = 1
	c.dialer.consecutiveFails = 1
	genBefore := c.dialer.gen
	c.dialer.mu.Unlock()
	serversBefore, _, _ := c.dialer.stateSnapshot()

	// Interface change must reset selection even though the merged server
	// list is identical to the previous one.
	fp = "172.16.0.2/16"
	now = now.Add(1 * time.Second)
	c.refreshIfExpired()
	if resolvCalls != 2 || getpropCalls != 2 {
		t.Fatalf("after interface change calls = (%d,%d), want (2,2)", resolvCalls, getpropCalls)
	}
	serversAfter, idx, genAfter := c.dialer.stateSnapshot()
	if !slices.Equal(serversBefore, serversAfter) {
		t.Fatalf("servers = %v, want unchanged %v", serversAfter, serversBefore)
	}
	if idx != 0 {
		t.Fatalf("after interface change idx = %d, want 0", idx)
	}
	if genAfter == genBefore {
		t.Fatalf("after interface change gen = %d, want increment", genAfter)
	}
	c.dialer.mu.Lock()
	fails := c.dialer.consecutiveFails
	c.dialer.mu.Unlock()
	if fails != 0 {
		t.Fatalf("after interface change consecutiveFails = %d, want 0", fails)
	}
}
