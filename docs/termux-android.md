# Running CLIProxyAPI on Android / Termux

## Build / Download

Prebuilt `android/arm64` (`CGO_ENABLED=0`) binaries are built in GitHub Actions (`android-termux-ci.yml`) and tagged releases (`CLIProxyAPI_<version>_android_aarch64_no-plugin.tar.gz`).

```bash
gh run download --repo SklUpp/CLIProxyAPI -n cli-proxy-api-android-arm64
tar -xzf cli-proxy-api-android-arm64.tar.gz
install -m 0755 cli-proxy-api "$PREFIX/bin/cli-proxy-api"
```

## Recommended `config.yaml` (v8)

```yaml
config-version: 8

server:
  host: "127.0.0.1"
  port: 8317
  # Keep mDNS discovery disabled (default) on Android 11+ where netlink interface
  # enumeration is restricted by SELinux.
  discovery:
    enabled: false

access:
  api-keys:
    - "sk-local-cliproxy"

routing:
  retry:
    # Avoid stacked retries when fronted by another agent/client:
    request-retry: 0

oauth:
  auth-dir: "~/.cli-proxy-api/auths"
```

## Long-Running Sessions (`termux-wake-lock`)

Acquire Termux's wake lock before starting the server so Android does not suspend the process or drop active SSE/network connections when the screen turns off:

```bash
termux-wake-lock
cli-proxy-api
```

`cli-proxy-api` reads `./config.yaml` if present in the working directory, otherwise falls back to `~/.cli-proxy-api/config.yaml` (or pass `-config <path>` explicitly).
## Runtime Notes

- **TLS & Temp Dir**: On `GOOS=android`, `internal/androidenv` automatically sets `SSL_CERT_FILE` (`$PREFIX/etc/tls/cert.pem`), `SSL_CERT_DIR` (`/apex/com.android.conscrypt/cacerts`, `/system/etc/security/cacerts`), and writable `TMPDIR` after `.env` is loaded, unless already set.
- **DNS**: If `/etc/resolv.conf` is absent, `net.DefaultResolver` uses `PreferGo` with failover across `$PREFIX/etc/resolv.conf` (30s TTL), Android `getprop net.dns1`/`net.dns2` (3m TTL, invalidated immediately on DNS failure), and `1.1.1.1:53` / `8.8.8.8:53`.
- **OAuth & Clipboard**: Browser login uses `termux-open-url`, `am start`, or `xdg-open`; pass `-no-browser` for headless/remote login. TUI key copy uses `termux-clipboard-set` on demand (requires Termux:API).
