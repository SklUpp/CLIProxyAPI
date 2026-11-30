//go:build android

package androidenv

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	termuxResolvConf     = "/data/data/com.termux/files/usr/etc/resolv.conf"
	systemResolvConf     = "/etc/resolv.conf"
	getpropTimeout       = 500 * time.Millisecond
	androidMaxProcs      = 4
	androidMemLimitBytes = 192 << 20
	androidGCPercent     = 75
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

	configureRuntimeTuning()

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
func configureRuntimeTuning() {
	if v := strings.TrimSpace(os.Getenv("GOMAXPROCS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			runtime.GOMAXPROCS(n)
		}
	} else if runtime.GOMAXPROCS(0) > androidMaxProcs {
		runtime.GOMAXPROCS(androidMaxProcs)
	}

	if v := strings.TrimSpace(os.Getenv("GOMEMLIMIT")); v != "" {
		if limit, ok := parseGoMemLimit(v); ok {
			debug.SetMemoryLimit(limit)
		}
	} else {
		debug.SetMemoryLimit(androidMemLimitBytes)
	}

	if v := strings.TrimSpace(os.Getenv("GOGC")); v != "" {
		if strings.EqualFold(v, "off") {
			debug.SetGCPercent(-1)
		} else if pct, err := strconv.Atoi(v); err == nil {
			debug.SetGCPercent(pct)
		}
	} else {
		debug.SetGCPercent(androidGCPercent)
	}
}

func parseGoMemLimit(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, false
	}
	val, err := strconv.ParseInt(s[:i], 10, 64)
	if err != nil || val < 0 {
		return 0, false
	}
	var mult int64
	switch s[i:] {
	case "", "B":
		mult = 1
	case "KiB":
		mult = 1 << 10
	case "MiB":
		mult = 1 << 20
	case "GiB":
		mult = 1 << 30
	case "TiB":
		mult = 1 << 40
	default:
		return 0, false
	}
	if val > (1<<63-1)/mult {
		return 0, false
	}
	return val * mult, true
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
