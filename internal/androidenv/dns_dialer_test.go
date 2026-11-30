package androidenv

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

type stubConn struct {
	net.Conn
	readErr  error
	writeErr error
	data     []byte
}

func (s *stubConn) Read(b []byte) (int, error) {
	if s.readErr != nil {
		return 0, s.readErr
	}
	n := copy(b, s.data)
	return n, nil
}

func (s *stubConn) Write(b []byte) (int, error) {
	if s.writeErr != nil {
		return 0, s.writeErr
	}
	return len(b), nil
}

func (s *stubConn) Close() error                     { return nil }
func (s *stubConn) LocalAddr() net.Addr              { return nil }
func (s *stubConn) RemoteAddr() net.Addr             { return nil }
func (s *stubConn) SetDeadline(time.Time) error      { return nil }
func (s *stubConn) SetReadDeadline(time.Time) error  { return nil }
func (s *stubConn) SetWriteDeadline(time.Time) error { return nil }

type stubPacketConn struct {
	stubConn
}

func (s *stubPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, err := s.Read(p)
	return n, nil, err
}

func (s *stubPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	return s.Write(p)
}

func TestFailoverDialerAdvancesAfterUDPTimeout(t *testing.T) {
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
	if _, err := conn1.Read(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
	_ = conn1.Close()

	conn2, err := d.DialContext(context.Background(), "udp")
	if err != nil {
		t.Fatalf("second DialContext failed: %v", err)
	}
	n, err := conn2.Read(buf)
	if err != nil || string(buf[:n]) != "ok" {
		t.Fatalf("expected ok from fallback server, got %q err=%v", string(buf[:n]), err)
	}
	_ = conn2.Close()

	if len(dialed) != 2 || dialed[0] != "192.0.2.1:53" || dialed[1] != "1.1.1.1:53" {
		t.Fatalf("dial order = %v, want [192.0.2.1:53 1.1.1.1:53]", dialed)
	}

	conn3, err := d.DialContext(context.Background(), "udp")
	if err != nil {
		t.Fatalf("third DialContext failed: %v", err)
	}
	_ = conn3.Close()
	if dialed[2] != "1.1.1.1:53" {
		t.Fatalf("third dial = %s, want 1.1.1.1:53", dialed[2])
	}

	d.setServers([]string{"192.0.2.1:53", "1.1.1.1:53"}, 0, false)
	conn4, err := d.DialContext(context.Background(), "udp")
	if err != nil {
		t.Fatalf("fourth DialContext failed: %v", err)
	}
	_ = conn4.Close()
	if dialed[3] != "1.1.1.1:53" {
		t.Fatalf("fourth dial after unchanged refresh = %s, want 1.1.1.1:53", dialed[3])
	}

	d.setServers([]string{"192.0.2.9:53", "1.1.1.1:53"}, 0, false)
	conn5, err := d.DialContext(context.Background(), "udp")
	if err != nil {
		t.Fatalf("fifth DialContext failed: %v", err)
	}
	_ = conn5.Close()
	if dialed[4] != "192.0.2.9:53" {
		t.Fatalf("fifth dial after changed list = %s, want 192.0.2.9:53", dialed[4])
	}
}

func TestFailoverDialerSkipsDialErrors(t *testing.T) {
	t.Parallel()

	d := newFailoverDialer([]string{"192.0.2.1:53", "8.8.8.8:53"}, func(_ context.Context, _, addr string) (net.Conn, error) {
		if addr == "192.0.2.1:53" {
			return nil, errors.New("network unreachable")
		}
		return &stubConn{data: []byte("ok")}, nil
	})

	conn, err := d.DialContext(context.Background(), "udp")
	if err != nil {
		t.Fatalf("DialContext failed: %v", err)
	}
	defer conn.Close()

	buf := make([]byte, 8)
	n, err := conn.Read(buf)
	if err != nil || string(buf[:n]) != "ok" {
		t.Fatalf("expected ok from 8.8.8.8:53, got %q err=%v", string(buf[:n]), err)
	}
}

func TestFailoverDialerAdvancesAfterSkippedDialError(t *testing.T) {
	t.Parallel()

	var dialed []string
	d := newFailoverDialer([]string{"192.0.2.1:53", "192.0.2.2:53", "1.1.1.1:53"}, func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		switch addr {
		case "192.0.2.1:53":
			return nil, errors.New("network unreachable")
		case "192.0.2.2:53":
			return &stubConn{readErr: os.ErrDeadlineExceeded}, nil
		default:
			return &stubConn{data: []byte("ok")}, nil
		}
	})

	conn1, err := d.DialContext(context.Background(), "udp")
	if err != nil {
		t.Fatalf("first DialContext failed: %v", err)
	}
	buf := make([]byte, 8)
	if _, err := conn1.Read(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expected deadline exceeded from second server, got %v", err)
	}
	_ = conn1.Close()

	conn2, err := d.DialContext(context.Background(), "udp")
	if err != nil {
		t.Fatalf("second DialContext failed: %v", err)
	}
	n, err := conn2.Read(buf)
	if err != nil || string(buf[:n]) != "ok" {
		t.Fatalf("expected ok from third server, got %q err=%v", string(buf[:n]), err)
	}
	_ = conn2.Close()

	want := []string{"192.0.2.1:53", "192.0.2.2:53", "1.1.1.1:53"}
	if len(dialed) != len(want) {
		t.Fatalf("dialed = %v, want %v", dialed, want)
	}
	for i := range want {
		if dialed[i] != want[i] {
			t.Fatalf("dialed[%d] = %s, want %s (full=%v)", i, dialed[i], want[i], dialed)
		}
	}
}

func TestFailoverDialerIgnoresStaleConcurrentDial(t *testing.T) {
	t.Parallel()

	startedSlow := make(chan struct{})
	releaseSlow := make(chan struct{})

	d := newFailoverDialer([]string{"192.0.2.1:53", "1.1.1.1:53"}, func(ctx context.Context, _, addr string) (net.Conn, error) {
		if addr == "192.0.2.1:53" && ctx.Value("slow") != nil {
			close(startedSlow)
			<-releaseSlow
			return &stubConn{readErr: os.ErrDeadlineExceeded}, nil
		}
		if addr == "192.0.2.1:53" {
			return &stubConn{readErr: os.ErrDeadlineExceeded}, nil
		}
		return &stubConn{data: []byte("ok")}, nil
	})

	slowDone := make(chan net.Conn, 1)
	go func() {
		//nolint:staticcheck // local test sentinel key
		slowCtx := context.WithValue(context.Background(), "slow", true)
		c, err := d.DialContext(slowCtx, "udp")
		if err != nil {
			t.Errorf("slow DialContext failed: %v", err)
		}
		slowDone <- c
	}()

	<-startedSlow

	// Fast lookup fails over from 192.0.2.1:53 -> 1.1.1.1:53 while slow dial is in flight.
	fastConn, err := d.DialContext(context.Background(), "udp")
	if err != nil {
		t.Fatalf("fast DialContext failed: %v", err)
	}
	buf := make([]byte, 8)
	if _, err := fastConn.Read(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expected fast read failure, got %v", err)
	}
	_ = fastConn.Close()

	// Release delayed dial to server 0; neither its completion nor its read error may revert idx or advance past 1.1.1.1:53.
	close(releaseSlow)
	slowConn := <-slowDone
	_, _ = slowConn.Read(buf)
	_ = slowConn.Close()

	var nextAddr string
	d2 := newFailoverDialer(nil, nil)
	_ = d2
	servers, idx, _ := d.stateSnapshot()
	nextAddr = servers[idx]
	if nextAddr != "1.1.1.1:53" {
		t.Fatalf("active server after stale concurrent dial = %s, want 1.1.1.1:53", nextAddr)
	}
}

func TestFailoverDialerPreservesPacketConn(t *testing.T) {
	t.Parallel()

	pktDialer := newFailoverDialer([]string{"127.0.0.1:53"}, func(_ context.Context, _, _ string) (net.Conn, error) {
		return &stubPacketConn{}, nil
	})
	pktConn, err := pktDialer.DialContext(context.Background(), "udp")
	if err != nil {
		t.Fatalf("DialContext udp failed: %v", err)
	}
	if _, ok := pktConn.(net.PacketConn); !ok {
		t.Fatalf("expected wrapped UDP conn to implement net.PacketConn")
	}

	tcpDialer := newFailoverDialer([]string{"127.0.0.1:53"}, func(_ context.Context, _, _ string) (net.Conn, error) {
		return &stubConn{}, nil
	})
	tcpConn, err := tcpDialer.DialContext(context.Background(), "tcp")
	if err != nil {
		t.Fatalf("DialContext tcp failed: %v", err)
	}
	if _, ok := tcpConn.(net.PacketConn); ok {
		t.Fatalf("expected wrapped TCP conn NOT to implement net.PacketConn")
	}
}

func buildDNSReply(req []byte, rcode byte, truncated bool, answerIP *[4]byte) ([]byte, error) {
	if len(req) < 12 {
		return nil, errors.New("short DNS query")
	}
	qEnd := 12
	for qEnd < len(req) && req[qEnd] != 0 {
		qEnd += int(req[qEnd]) + 1
	}
	if qEnd+5 > len(req) {
		return nil, errors.New("malformed DNS query")
	}
	qtype := uint16(req[qEnd+1])<<8 | uint16(req[qEnd+2])
	qEnd += 5

	resp := make([]byte, 0, qEnd+16)
	resp = append(resp, req[:qEnd]...)
	resp[2] = 0x81 // QR=1, RD=1
	if truncated {
		resp[2] |= 0x02 // TC=1
	}
	resp[3] = 0x80 | (rcode & 0x0f)
	resp[4], resp[5] = 0, 1
	resp[8], resp[9] = 0, 0
	resp[10], resp[11] = 0, 0
	if rcode == 0 && !truncated && answerIP != nil && qtype == 1 {
		resp[6], resp[7] = 0, 1
		resp = append(resp,
			0xc0, 0x0c,
			0x00, 0x01,
			0x00, 0x01,
			0x00, 0x00, 0x00, 0x3c,
			0x00, 0x04,
			answerIP[0], answerIP[1], answerIP[2], answerIP[3],
		)
	} else {
		resp[6], resp[7] = 0, 0
	}
	return resp, nil
}

func startLocalDNSServer(t *testing.T, rcode byte, answerIP [4]byte) (string, <-chan error) {
	t.Helper()

	sock, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	t.Cleanup(func() { _ = sock.Close() })

	errCh := make(chan error, 1)
	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, err := sock.ReadFrom(buf)
			if err != nil {
				return
			}
			resp, err := buildDNSReply(buf[:n], rcode, false, &answerIP)
			if err != nil {
				select {
				case errCh <- err:
				default:
				}
				return
			}
			if _, err := sock.WriteTo(resp, addr); err != nil {
				return
			}
		}
	}()

	return sock.LocalAddr().String(), errCh
}

func startTruncatedUDPAndServFailTCPServer(t *testing.T) (string, <-chan error) {
	t.Helper()

	// Bind UDP and TCP on the exact same port by listening on UDP first, then matching port on TCP.
	// Note: if matching TCP port is unavailable, retry up to a few times.
	var udpSock net.PacketConn
	var tcpLn net.Listener
	var err error
	for range 10 {
		udpSock, err = net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("ListenPacket: %v", err)
		}
		tcpLn, err = net.Listen("tcp", udpSock.LocalAddr().String())
		if err == nil {
			break
		}
		_ = udpSock.Close()
	}
	if tcpLn == nil {
		t.Fatalf("failed to bind matching UDP+TCP port: %v", err)
	}
	t.Cleanup(func() {
		_ = udpSock.Close()
		_ = tcpLn.Close()
	})

	errCh := make(chan error, 2)
	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, err := udpSock.ReadFrom(buf)
			if err != nil {
				return
			}
			resp, err := buildDNSReply(buf[:n], 0, true, nil)
			if err != nil {
				select {
				case errCh <- err:
				default:
				}
				return
			}
			if _, err := udpSock.WriteTo(resp, addr); err != nil {
				return
			}
		}
	}()

	go func() {
		for {
			conn, err := tcpLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var lenBuf [2]byte
				if _, err := io.ReadFull(c, lenBuf[:]); err != nil {
					return
				}
				msgLen := binary.BigEndian.Uint16(lenBuf[:])
				req := make([]byte, msgLen)
				if _, err := io.ReadFull(c, req); err != nil {
					return
				}
				resp, err := buildDNSReply(req, 2, false, nil) // SERVFAIL over TCP
				if err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
				var outLen [2]byte
				binary.BigEndian.PutUint16(outLen[:], uint16(len(resp)))
				_, _ = c.Write(append(outLen[:], resp...))
			}(conn)
		}
	}()

	return udpSock.LocalAddr().String(), errCh
}

func TestFailoverResolverWithLocalUDP(t *testing.T) {
	t.Parallel()

	closedSock, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket closedSock: %v", err)
	}
	deadAddr := closedSock.LocalAddr().String()
	_ = closedSock.Close()

	liveAddr, errCh := startLocalDNSServer(t, 0, [4]byte{127, 0, 0, 42})

	d := newFailoverDialer([]string{deadAddr, liveAddr}, nil)
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return d.DialContext(ctx, network)
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	addrs, err := resolver.LookupHost(ctx, "example.test")
	select {
	case srvErr := <-errCh:
		t.Fatal(srvErr)
	default:
	}
	if err != nil {
		t.Fatalf("LookupHost failed: %v", err)
	}
	if len(addrs) != 1 || addrs[0] != "127.0.0.42" {
		t.Fatalf("LookupHost = %v, want [127.0.0.42]", addrs)
	}
}

func TestFailoverResolverAdvancesAfterServFail(t *testing.T) {
	t.Parallel()

	servFailAddr, errCh1 := startLocalDNSServer(t, 2, [4]byte{})
	liveAddr, errCh2 := startLocalDNSServer(t, 0, [4]byte{127, 0, 0, 43})

	d := newFailoverDialer([]string{servFailAddr, liveAddr}, nil)
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return d.DialContext(ctx, network)
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	addrs, err := resolver.LookupHost(ctx, "example.test")
	for _, ch := range []<-chan error{errCh1, errCh2} {
		select {
		case srvErr := <-ch:
			t.Fatal(srvErr)
		default:
		}
	}
	if err != nil {
		t.Fatalf("LookupHost after SERVFAIL failed: %v", err)
	}
	if len(addrs) != 1 || addrs[0] != "127.0.0.43" {
		t.Fatalf("LookupHost = %v, want [127.0.0.43]", addrs)
	}
}

func TestFailoverResolverAdvancesAfterTruncatedUDPAndTCPServFail(t *testing.T) {
	t.Parallel()

	truncServFailAddr, errCh1 := startTruncatedUDPAndServFailTCPServer(t)
	liveAddr, errCh2 := startLocalDNSServer(t, 0, [4]byte{127, 0, 0, 44})

	d := newFailoverDialer([]string{truncServFailAddr, liveAddr}, nil)
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return d.DialContext(ctx, network)
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	addrs, err := resolver.LookupHost(ctx, "example.test")
	for _, ch := range []<-chan error{errCh1, errCh2} {
		select {
		case srvErr := <-ch:
			t.Fatal(srvErr)
		default:
		}
	}
	if err != nil {
		t.Fatalf("LookupHost after truncated UDP + TCP SERVFAIL failed: %v", err)
	}
	if len(addrs) != 1 || addrs[0] != "127.0.0.44" {
		t.Fatalf("LookupHost = %v, want [127.0.0.44]", addrs)
	}
}

func TestFailoverDialerReachesFallbackWithinFourAttempts(t *testing.T) {
	t.Parallel()

	primaries := []string{
		"192.0.2.1:53", "192.0.2.2:53",
		"192.0.2.3:53", "192.0.2.4:53",
	}
	fallback := "8.8.8.8:53"

	var dialed []string
	d := newFailoverDialer(nil, func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		if addr == fallback {
			return &stubConn{data: []byte("ok")}, nil
		}
		return &stubConn{readErr: os.ErrDeadlineExceeded}, nil
	})
	servers := append(append([]string(nil), primaries...), fallback)
	d.setServers(servers, len(primaries), false)

	buf := make([]byte, 8)
	reachedAt := -1
	for attempt := 1; attempt <= 4; attempt++ {
		conn, err := d.DialContext(context.Background(), "udp")
		if err != nil {
			t.Fatalf("attempt %d dial failed: %v", attempt, err)
		}
		_, _ = conn.Read(buf)
		_ = conn.Close()
		if reachedAt < 0 && dialed[len(dialed)-1] == fallback {
			reachedAt = attempt
		}
	}

	if reachedAt < 0 || reachedAt > 4 {
		t.Fatalf("dialed = %v, want fallback %s reached within 4 attempts", dialed, fallback)
	}
}
