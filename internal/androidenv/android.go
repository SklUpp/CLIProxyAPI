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
	getpropTimeout   = 500 * time.Millisecond
)

var (
	configureOnce sync.Once
	dnsCache      *nameserverCache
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

	dnsCache = newNameserverCache(
		func() []string { return readResolvNameservers(prefix) },
		readGetpropNameservers,
		fallbackDNS,
	)

	net.DefaultResolver.PreferGo = true
	net.DefaultResolver.Dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dnsCache.dial(ctx, network)
	}
}

func readResolvNameservers(prefix string) []string {
	var prefixServers []string
	if prefix != "" {
		prefixServers = ParseResolvConf(readFileString(filepath.Join(prefix, "etc", "resolv.conf")))
	}
	termuxServers := ParseResolvConf(readFileString(termuxResolvConf))
	return mergeNameservers(prefixServers, termuxServers)
}

func readGetpropNameservers() []string {
	return ParseGetpropDNS(runGetprop("net.dns1"), runGetprop("net.dns2"))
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
