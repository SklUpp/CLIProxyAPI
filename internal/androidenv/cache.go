package androidenv

import (
	"context"
	"net"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	resolvCacheTTL  = 30 * time.Second
	getpropCacheTTL = 3 * time.Minute
)

type nameserverCache struct {
	mu               sync.Mutex
	resolvExpiry     time.Time
	getpropExpiry    time.Time
	resolvServers    []string
	getpropServers   []string
	fallback         []string
	readResolv       func() []string
	readGetprop      func() []string
	ifaceFingerprint func() string
	lastIfaceFP      string
	now              func() time.Time
	dialer           *failoverDialer
}

func newNameserverCache(readResolv, readGetprop func() []string, fallback []string) *nameserverCache {
	c := &nameserverCache{
		fallback:         append([]string(nil), fallback...),
		readResolv:       readResolv,
		readGetprop:      readGetprop,
		ifaceFingerprint: defaultIfaceFingerprint,
		now:              time.Now,
		dialer:           newFailoverDialer(fallback, nil),
	}
	c.dialer.onFail = c.invalidateGetprop
	return c
}

func defaultIfaceFingerprint() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil || len(addrs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		parts = append(parts, addr.String())
	}
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

func (c *nameserverCache) invalidateGetprop() {
	c.mu.Lock()
	c.getpropExpiry = time.Time{}
	c.mu.Unlock()
}

func (c *nameserverCache) dial(ctx context.Context, network string) (net.Conn, error) {
	c.refreshIfExpired()
	return c.dialer.DialContext(ctx, network)
}

func (c *nameserverCache) refreshIfExpired() {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	changed := false

	if c.ifaceFingerprint != nil {
		if fp := c.ifaceFingerprint(); fp != "" {
			if c.lastIfaceFP != "" && fp != c.lastIfaceFP {
				c.resolvExpiry = time.Time{}
				c.getpropExpiry = time.Time{}
			}
			c.lastIfaceFP = fp
		}
	}
	if c.resolvExpiry.IsZero() || !now.Before(c.resolvExpiry) {
		if c.readResolv != nil {
			c.resolvServers = c.readResolv()
		} else {
			c.resolvServers = nil
		}
		c.resolvExpiry = now.Add(resolvCacheTTL)
		changed = true
	}

	if c.getpropExpiry.IsZero() || !now.Before(c.getpropExpiry) {
		if c.readGetprop != nil {
			c.getpropServers = c.readGetprop()
		} else {
			c.getpropServers = nil
		}
		c.getpropExpiry = now.Add(getpropCacheTTL)
		changed = true
	}

	if !changed {
		return
	}

	c.dialer.setServers(mergeNameservers(c.resolvServers, c.getpropServers, c.fallback))
}

func mergeNameservers(groups ...[]string) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, 8)
	for _, group := range groups {
		for _, server := range group {
			if server == "" {
				continue
			}
			if _, ok := seen[server]; ok {
				continue
			}
			seen[server] = struct{}{}
			out = append(out, server)
		}
	}
	return out
}
