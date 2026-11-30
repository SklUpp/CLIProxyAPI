package androidenv

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestParseResolvConf(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		content string
		want    []string
	}{
		{
			name:    "empty",
			content: "",
			want:    nil,
		},
		{
			name: "ipv4 and comments",
			content: `
# primary
nameserver 1.1.1.1
; secondary style comment
nameserver 8.8.8.8
search example.com
`,
			want: []string{"1.1.1.1:53", "8.8.8.8:53"},
		},
		{
			name: "ipv6 bracketed hostport",
			content: `
nameserver 2001:4860:4860::8888
nameserver ::1
`,
			want: []string{"[2001:4860:4860::8888]:53", "[::1]:53"},
		},
		{
			name: "dedupe and invalid",
			content: `
nameserver 8.8.8.8
nameserver not-an-ip
nameserver 8.8.8.8
NAMESERVER 1.0.0.1
`,
			want: []string{"8.8.8.8:53", "1.0.0.1:53"},
		},
		{
			name: "blank and options ignored",
			content: `

options ndots:2
nameserver
nameserver 9.9.9.9 extra
`,
			want: []string{"9.9.9.9:53"},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := ParseResolvConf(tt.content)
			assertStringSlice(t, got, tt.want)
		})
	}
}

func TestPickCertFile(t *testing.T) {
	t.Parallel()

	prefix := "/data/data/com.termux/files/usr"
	prefixCert := filepath.Join(prefix, "etc", "tls", "cert.pem")

	t.Run("nil predicate", func(t *testing.T) {
		t.Parallel()
		if got := PickCertFile(prefix, nil); got != "" {
			t.Fatalf("PickCertFile(nil) = %q, want empty", got)
		}
	})

	t.Run("prefers prefix", func(t *testing.T) {
		t.Parallel()
		got := PickCertFile(prefix, func(path string) bool {
			return path == prefixCert || path == termuxCertFile
		})
		if got != prefixCert {
			t.Fatalf("got %q, want %q", got, prefixCert)
		}
	})

	t.Run("falls back to termux path", func(t *testing.T) {
		t.Parallel()
		got := PickCertFile(prefix, func(path string) bool {
			return path == termuxCertFile
		})
		if got != termuxCertFile {
			t.Fatalf("got %q, want %q", got, termuxCertFile)
		}
	})

	t.Run("empty prefix still checks termux", func(t *testing.T) {
		t.Parallel()
		got := PickCertFile("", func(path string) bool {
			return path == termuxCertFile
		})
		if got != termuxCertFile {
			t.Fatalf("got %q, want %q", got, termuxCertFile)
		}
	})

	t.Run("none found", func(t *testing.T) {
		t.Parallel()
		got := PickCertFile(prefix, func(string) bool { return false })
		if got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})
}

func TestPickCertDirs(t *testing.T) {
	t.Parallel()

	prefix := "/custom/prefix"
	prefixCerts := filepath.Join(prefix, "etc", "tls", "certs")

	t.Run("nil predicate", func(t *testing.T) {
		t.Parallel()
		if got := PickCertDirs(prefix, nil); got != nil {
			t.Fatalf("PickCertDirs(nil) = %v, want nil", got)
		}
	})

	t.Run("collects existing including prefix", func(t *testing.T) {
		t.Parallel()
		existing := map[string]bool{
			"/apex/com.android.conscrypt/cacerts": true,
			"/system/etc/security/cacerts":        true,
			prefixCerts:                           true,
		}
		got := PickCertDirs(prefix, func(path string) bool { return existing[path] })
		want := []string{
			"/apex/com.android.conscrypt/cacerts",
			"/system/etc/security/cacerts",
			prefixCerts,
		}
		assertStringSlice(t, got, want)
	})

	t.Run("skips prefix when empty", func(t *testing.T) {
		t.Parallel()
		got := PickCertDirs("", func(path string) bool {
			return path == "/data/misc/keychain/certs-added"
		})
		want := []string{"/data/misc/keychain/certs-added"}
		assertStringSlice(t, got, want)
	})

	t.Run("dedupes identical candidates", func(t *testing.T) {
		t.Parallel()
		// prefix that would not collide with android paths in practice;
		// ensure each path appears once even if isDir always true.
		got := PickCertDirs("/x", func(string) bool { return true })
		want := []string{
			"/apex/com.android.conscrypt/cacerts",
			"/system/etc/security/cacerts",
			"/data/misc/keychain/certs-added",
			filepath.Join("/x", "etc", "tls", "certs"),
		}
		assertStringSlice(t, got, want)
	})
}

func TestParseGetpropDNS(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		vals []string
		want []string
	}{
		{name: "empty", vals: nil, want: nil},
		{name: "mixed", vals: []string{" 8.8.8.8 ", "bad", "2001:db8::1", "8.8.8.8"}, want: []string{"8.8.8.8:53", "[2001:db8::1]:53"}},
		{name: "all invalid", vals: []string{"", " ", "dns"}, want: nil},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := ParseGetpropDNS(tt.vals...)
			assertStringSlice(t, got, tt.want)
		})
	}
}

func TestPickTempDir(t *testing.T) {
	t.Parallel()

	prefix := "/data/data/com.termux/files/usr"
	home := "/data/data/com.termux/files/home"
	prefixTmp := filepath.Join(prefix, "tmp")
	homeTmp := filepath.Join(home, ".cache", "cliproxyapi-tmp")

	t.Run("nil writable predicate", func(t *testing.T) {
		t.Parallel()
		if got := PickTempDir(prefix, home, nil, func(string) error { return nil }); got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})

	t.Run("prefers prefix tmp", func(t *testing.T) {
		t.Parallel()
		got := PickTempDir(prefix, home, func(path string) bool {
			return path == prefixTmp || path == termuxTempDir || path == homeTmp
		}, func(string) error { return nil })
		if got != prefixTmp {
			t.Fatalf("got %q, want %q", got, prefixTmp)
		}
	})

	t.Run("falls back to termux tmp", func(t *testing.T) {
		t.Parallel()
		got := PickTempDir(prefix, home, func(path string) bool {
			return path == termuxTempDir
		}, func(string) error { return nil })
		if got != termuxTempDir {
			t.Fatalf("got %q, want %q", got, termuxTempDir)
		}
	})

	t.Run("creates home cache tmp", func(t *testing.T) {
		t.Parallel()
		ensured := ""
		got := PickTempDir("", home, func(path string) bool {
			return path == homeTmp
		}, func(path string) error {
			ensured = path
			return nil
		})
		if ensured != homeTmp {
			t.Fatalf("ensureDir called with %q, want %q", ensured, homeTmp)
		}
		if got != homeTmp {
			t.Fatalf("got %q, want %q", got, homeTmp)
		}
	})

	t.Run("ensureDir failure returns empty", func(t *testing.T) {
		t.Parallel()
		got := PickTempDir("", home, func(path string) bool {
			return path == homeTmp
		}, func(string) error {
			return errors.New("mkdir failed")
		})
		if got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})

	t.Run("nil ensureDir still checks home", func(t *testing.T) {
		t.Parallel()
		got := PickTempDir("", home, func(path string) bool {
			return path == homeTmp
		}, nil)
		if got != homeTmp {
			t.Fatalf("got %q, want %q", got, homeTmp)
		}
	})

	t.Run("none writable", func(t *testing.T) {
		t.Parallel()
		got := PickTempDir(prefix, home, func(string) bool { return false }, func(string) error { return nil })
		if got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})
}

func assertStringSlice(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("len=%d got=%v want=%v", len(got), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("index %d: got %q want %q (full got=%v want=%v)", i, got[i], want[i], got, want)
		}
	}
}
