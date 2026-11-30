//go:build android

package androidenv

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	termuxResolvConf = "/data/data/com.termux/files/usr/etc/resolv.conf"
	systemResolvConf = "/etc/resolv.conf"
	dnsCacheTTL      = 30 * time.Second
	getpropTimeout   = 500 * time.Millisecond
)

var (
	configureOnce sync.Once
	dnsCache      = &nameserverCache{dialer: newFailoverDialer(nil, nil)}
)

var fallbackDNS = []string{
	net.JoinHostPort("1.1.1.1", dnsPort),
	net.JoinHostPort("8.8.8.8", dnsPort),
}

// Configure applies Android/Termux TLS, temp-dir, and DNS workarounds once.
func Configure() {
	configureOnce.Do(configureAndroid)
}

func configureAndroid() {
	prefix := strings.TrimSpace(os.Getenv("PREFIX"))
	home := strings.TrimSpace(os.Getenv("HOME"))

	if os.Getenv("SSL_CERT_FILE") == "" {
		if certFile := PickCertFile(prefix, isRegularFile); certFile != "" {
			_ = os.Setenv("SSL_CERT_FILE", certFile)
		}
	}

	if os.Getenv("SSL_CERT_DIR") == "" {
		if dirs := PickCertDirs(prefix, isDir); len(dirs) > 0 {
			_ = os.Setenv("SSL_CERT_DIR", strings.Join(dirs, string(os.PathListSeparator)))
		}
	}

	if os.Getenv("TMPDIR") == "" && !isWritableDir("/tmp") {
		if tmpDir := PickTempDir(prefix, home, isWritableDir, ensureDir); tmpDir != "" {
			_ = os.Setenv("TMPDIR", tmpDir)
		}
	}

	if _, err := os.Stat(systemResolvConf); !os.IsNotExist(err) {
		return
	}

	net.DefaultResolver.PreferGo = true
	net.DefaultResolver.Dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dnsCache.dial(ctx, network, prefix)
	}
}

type nameserverCache struct {
	mu     sync.Mutex
	expiry time.Time
	dialer *failoverDialer
}

func (c *nameserverCache) dial(ctx context.Context, network, prefix string) (net.Conn, error) {
	c.refreshIfExpired(prefix)
	return c.dialer.DialContext(ctx, network)
}

func (c *nameserverCache) refreshIfExpired(prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	if !c.expiry.IsZero() && now.Before(c.expiry) {
		return
	}

	c.dialer.setServers(resolveNameservers(prefix))
	c.expiry = now.Add(dnsCacheTTL)
}

func resolveNameservers(prefix string) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, 8)

	add := func(servers ...string) {
		for _, server := range servers {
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

	if prefix != "" {
		add(ParseResolvConf(readFileString(filepath.Join(prefix, "etc", "resolv.conf")))...)
	}
	add(ParseResolvConf(readFileString(termuxResolvConf))...)
	add(ParseGetpropDNS(runGetprop("net.dns1"), runGetprop("net.dns2"))...)
	add(fallbackDNS...)
	return out
}

func runGetprop(key string) string {
	ctx, cancel := context.WithTimeout(context.Background(), getpropTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "getprop", key)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func readFileString(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func isWritableDir(path string) bool {
	if !isDir(path) {
		return false
	}
	f, err := os.CreateTemp(path, ".cliproxyapi-write-check-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

func ensureDir(path string) error {
	return os.MkdirAll(path, 0o700)
}
