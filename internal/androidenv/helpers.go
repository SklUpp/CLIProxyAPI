package androidenv

import (
	"net"
	"net/netip"
	"path/filepath"
	"strings"
)

const (
	termuxCertFile = "/data/data/com.termux/files/usr/etc/tls/cert.pem"
	termuxTempDir  = "/data/data/com.termux/files/usr/tmp"
	dnsPort        = "53"
)

var androidCACertDirs = []string{
	"/apex/com.android.conscrypt/cacerts",
	"/system/etc/security/cacerts",
	"/data/misc/keychain/certs-added",
}

// ParseResolvConf extracts unique nameserver addresses from resolv.conf content.
// Invalid, blank, and comment lines are skipped. Each address is returned as host:53.
func ParseResolvConf(content string) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0)
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.EqualFold(fields[0], "nameserver") {
			continue
		}
		addr, err := netip.ParseAddr(fields[1])
		if err != nil {
			continue
		}
		hostPort := net.JoinHostPort(addr.String(), dnsPort)
		if _, ok := seen[hostPort]; ok {
			continue
		}
		seen[hostPort] = struct{}{}
		out = append(out, hostPort)
	}
	return out
}

// PickCertFile returns the first existing TLS CA bundle among
// <prefix>/etc/tls/cert.pem and the Termux default cert.pem path.
func PickCertFile(prefix string, isRegularFile func(string) bool) string {
	if isRegularFile == nil {
		return ""
	}
	candidates := make([]string, 0, 2)
	if prefix != "" {
		candidates = append(candidates, filepath.Join(prefix, "etc", "tls", "cert.pem"))
	}
	candidates = append(candidates, termuxCertFile)
	for _, path := range candidates {
		if isRegularFile(path) {
			return path
		}
	}
	return ""
}

// PickCertDirs collects existing Android/Termux CA certificate directories.
// When prefix is non-empty, <prefix>/etc/tls/certs is included if present.
func PickCertDirs(prefix string, isDir func(string) bool) []string {
	if isDir == nil {
		return nil
	}
	candidates := make([]string, 0, len(androidCACertDirs)+1)
	candidates = append(candidates, androidCACertDirs...)
	if prefix != "" {
		candidates = append(candidates, filepath.Join(prefix, "etc", "tls", "certs"))
	}
	seen := make(map[string]struct{}, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, dir := range candidates {
		if _, ok := seen[dir]; ok {
			continue
		}
		seen[dir] = struct{}{}
		if isDir(dir) {
			out = append(out, dir)
		}
	}
	return out
}

// ParseGetpropDNS parses getprop DNS values into unique host:53 entries.
func ParseGetpropDNS(vals ...string) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, len(vals))
	for _, raw := range vals {
		addr, err := netip.ParseAddr(strings.TrimSpace(raw))
		if err != nil {
			continue
		}
		hostPort := net.JoinHostPort(addr.String(), dnsPort)
		if _, ok := seen[hostPort]; ok {
			continue
		}
		seen[hostPort] = struct{}{}
		out = append(out, hostPort)
	}
	return out
}

// PickTempDir selects a writable temporary directory for Android/Termux.
// Order: <prefix>/tmp, Termux usr/tmp, then <home>/.cache/cliproxyapi-tmp (created via ensureDir).
func PickTempDir(prefix, home string, isWritableDir func(string) bool, ensureDir func(string) error) string {
	if isWritableDir == nil {
		return ""
	}
	if prefix != "" {
		candidate := filepath.Join(prefix, "tmp")
		if isWritableDir(candidate) {
			return candidate
		}
	}
	if isWritableDir(termuxTempDir) {
		return termuxTempDir
	}
	if home != "" {
		candidate := filepath.Join(home, ".cache", "cliproxyapi-tmp")
		if ensureDir != nil {
			if err := ensureDir(candidate); err != nil {
				return ""
			}
		}
		if isWritableDir(candidate) {
			return candidate
		}
	}
	return ""
}
