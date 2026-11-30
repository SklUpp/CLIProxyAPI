package androidenv

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
)

type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

type failoverDialer struct {
	mu      sync.Mutex
	servers []string
	idx     int
	gen     uint64
	dial    dialFunc
	onFail  func()
}

func newFailoverDialer(servers []string, dial dialFunc) *failoverDialer {
	if dial == nil {
		var d net.Dialer
		dial = d.DialContext
	}
	return &failoverDialer{
		servers: append([]string(nil), servers...),
		dial:    dial,
	}
}

func (f *failoverDialer) setServers(servers []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if slices.Equal(f.servers, servers) {
		return
	}
	f.servers = append([]string(nil), servers...)
	f.idx = 0
	f.gen++
}

func (f *failoverDialer) stateSnapshot() ([]string, int, uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.servers...), f.idx, f.gen
}

func (f *failoverDialer) DialContext(ctx context.Context, network string) (net.Conn, error) {
	servers, start, dialGen := f.stateSnapshot()
	n := len(servers)
	if n == 0 {
		return nil, errors.New("androidenv: no DNS servers available")
	}

	var firstErr error
	for offset := range n {
		i := (start + offset) % n
		conn, err := f.dial(ctx, network, servers[i])
		if err == nil {
			connGen := f.commitDialSelection(dialGen, i)
			fc := &failoverConn{Conn: conn, dialer: f, gen: connGen}
			if pc, ok := conn.(net.PacketConn); ok {
				return &failoverPacketConn{failoverConn: fc, pc: pc}, nil
			}
			return fc, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, firstErr
}

func (f *failoverDialer) commitDialSelection(dialGen uint64, selectedIdx int) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gen != dialGen {
		// Another lookup already advanced or refreshed servers while this dial was in flight.
		return dialGen
	}
	if len(f.servers) > 0 && selectedIdx != f.idx {
		f.idx = selectedIdx
		f.gen++
	}
	return f.gen
}

func (f *failoverDialer) markFailed(connGen uint64) {
	f.mu.Lock()
	if len(f.servers) <= 1 || f.gen != connGen {
		f.mu.Unlock()
		return
	}
	f.idx = (f.idx + 1) % len(f.servers)
	f.gen++
	onFail := f.onFail
	f.mu.Unlock()

	if onFail != nil {
		onFail()
	}
}

type failoverConn struct {
	net.Conn
	dialer        *failoverDialer
	gen           uint64
	once          sync.Once
	streamMu      sync.Mutex
	streamBuf     [14]byte
	streamN       int
	streamChecked bool
}

func (c *failoverConn) triggerFailover() {
	c.once.Do(func() { c.dialer.markFailed(c.gen) })
}

func (c *failoverConn) noteErr(err error) {
	if err != nil {
		c.triggerFailover()
	}
}

func (c *failoverConn) checkTCPDNSHeader(chunk []byte) {
	c.streamMu.Lock()
	defer c.streamMu.Unlock()
	if c.streamChecked || len(chunk) == 0 {
		return
	}
	copied := copy(c.streamBuf[c.streamN:], chunk)
	c.streamN += copied
	if c.streamN < len(c.streamBuf) {
		return
	}
	c.streamChecked = true
	msgLen := int(c.streamBuf[0])<<8 | int(c.streamBuf[1])
	if msgLen >= 12 && isDNSServerFailurePacket(c.streamBuf[2:14]) {
		c.triggerFailover()
	}
}

func (c *failoverConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if err != nil {
		c.triggerFailover()
	} else if n > 0 {
		c.checkTCPDNSHeader(b[:n])
	}
	return n, err
}

func (c *failoverConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	c.noteErr(err)
	return n, err
}

type failoverPacketConn struct {
	*failoverConn
	pc net.PacketConn
}

func isDNSServerFailurePacket(pkt []byte) bool {
	if len(pkt) < 12 {
		return false
	}
	if pkt[2]&0x80 == 0 {
		return false
	}
	rcode := pkt[3] & 0x0f
	return rcode != 0 && rcode != 3
}

func (c *failoverPacketConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if err != nil || isDNSServerFailurePacket(b[:n]) {
		c.triggerFailover()
	}
	return n, err
}

func (c *failoverPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, addr, err := c.pc.ReadFrom(p)
	if err != nil || isDNSServerFailurePacket(p[:n]) {
		c.triggerFailover()
	}
	return n, addr, err
}

func (c *failoverPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	n, err := c.pc.WriteTo(p, addr)
	c.noteErr(err)
	return n, err
}
