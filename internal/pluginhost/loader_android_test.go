//go:build android && !noplugin

package pluginhost

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func buildAndroidTestGoPlugin(t *testing.T, version int, outPath string) {
	t.Helper()
	goTool, errGo := exec.LookPath("go")
	if errGo != nil {
		t.Skipf("go toolchain unavailable: %v", errGo)
	}
	sourceDir := filepath.Join("testdata", "loader_unix_reload_plugin")
	cmd := exec.Command(goTool, "build", "-buildmode=c-shared", "-o", outPath, ".")
	cmd.Dir = sourceDir
	cflags := fmt.Sprintf("-DPLUGIN_VERSION=%d", version)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=1", "CGO_CFLAGS="+cflags)
	if output, errBuild := cmd.CombinedOutput(); errBuild != nil {
		t.Fatalf("build android test plugin (v%d): %v\n%s", version, errBuild, output)
	}
}

func buildAndroidCallbackTestPlugin(t *testing.T, outPath string) {
	t.Helper()
	ccTool := ""
	for _, candidate := range []string{os.Getenv("CC"), "aarch64-linux-android-clang", "clang", "cc"} {
		if candidate == "" {
			continue
		}
		if resolved, errLook := exec.LookPath(candidate); errLook == nil {
			ccTool = resolved
			break
		}
	}
	if ccTool == "" {
		t.Skip("C compiler unavailable for android shim callback test")
	}

	srcPath := filepath.Join(t.TempDir(), "cb_plugin.c")
	src := `
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

typedef struct { void* ptr; size_t len; } cliproxy_buffer;
typedef int (*host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*host_free_fn)(void*, size_t);
typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	host_call_fn call;
	host_free_fn free_buffer;
} cliproxy_host_api;
typedef int (*plug_call_fn)(const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*plug_free_fn)(void*, size_t);
typedef void (*plug_shutdown_fn)(void);
typedef struct {
	uint32_t abi_version;
	plug_call_fn call;
	plug_free_fn free_buffer;
	plug_shutdown_fn shutdown;
} cliproxy_plugin_api;

static const cliproxy_host_api* g_host = NULL;

static int plug_call(const char* method, const uint8_t* req, size_t req_len, cliproxy_buffer* resp) {
	(void)req;
	(void)req_len;
	if (strcmp(method, "test.host_log") == 0 && g_host != NULL && g_host->call != NULL) {
		const char* body = "{\"level\":\"info\",\"message\":\"shim host callback ok\"}";
		cliproxy_buffer hresp = {NULL, 0};
		int rc = g_host->call(g_host->host_ctx, "host.log", (const uint8_t*)body, strlen(body), &hresp);
		if (hresp.ptr != NULL && g_host->free_buffer != NULL) {
			g_host->free_buffer(hresp.ptr, hresp.len);
		}
		const char* reply = (rc == 0) ? "host_ok" : "host_err";
		resp->len = strlen(reply);
		resp->ptr = malloc(resp->len);
		memcpy(resp->ptr, reply, resp->len);
		return 0;
	}
	const char* fallback = "unknown";
	resp->len = strlen(fallback);
	resp->ptr = malloc(resp->len);
	memcpy(resp->ptr, fallback, resp->len);
	return 0;
}

static void plug_free(void* ptr, size_t len) {
	(void)len;
	free(ptr);
}

static void plug_shutdown(void) {
	if (g_host != NULL && g_host->call != NULL) {
		const char* body = "{\"level\":\"info\",\"message\":\"shim shutdown callback ok\"}";
		cliproxy_buffer hresp = {NULL, 0};
		(void)g_host->call(g_host->host_ctx, "host.log", (const uint8_t*)body, strlen(body), &hresp);
		if (hresp.ptr != NULL && g_host->free_buffer != NULL) {
			g_host->free_buffer(hresp.ptr, hresp.len);
		}
	}
}

int cliproxy_plugin_init(const cliproxy_host_api* host, cliproxy_plugin_api* plug) {
	g_host = host;
	plug->abi_version = 1;
	plug->call = plug_call;
	plug->free_buffer = plug_free;
	plug->shutdown = plug_shutdown;
	return 0;
}
`
	if errWrite := os.WriteFile(srcPath, []byte(src), 0o600); errWrite != nil {
		t.Fatalf("write C test plugin: %v", errWrite)
	}
	cmd := exec.Command(ccTool, "-shared", "-fPIC", "-o", outPath, srcPath)
	if output, errBuild := cmd.CombinedOutput(); errBuild != nil {
		t.Fatalf("compile C test plugin: %v\n%s", errBuild, output)
	}
}

func TestAndroidShimPluginLifecycleAndReload(t *testing.T) {
	dir := t.TempDir()
	pluginPath := filepath.Join(dir, "alpha.so")
	buildAndroidTestGoPlugin(t, 1, pluginPath)

	host := New()
	loader := androidShimLoader{}
	file := pluginFile{ID: "alpha", Path: pluginPath, Version: "1"}
	client, errOpen := loader.Open(file, host)
	if errOpen != nil {
		t.Fatalf("Open() v1 error = %v", errOpen)
	}
	shimClient, okClient := client.(*androidShimClient)
	if !okClient {
		t.Fatalf("Open() client type = %T, want *androidShimClient", client)
	}

	resp, errCall := client.Call(context.Background(), "test.marker", nil)
	if errCall != nil {
		t.Fatalf("Call() v1 error = %v", errCall)
	}
	if string(resp) != "v1" {
		t.Fatalf("Call() v1 response = %q, want v1", resp)
	}

	tempPath := shimClient.tempPath
	client.Shutdown()

	if shimClient.instance == nil || !shimClient.instance.closed.Load() {
		t.Fatal("callback instance not closed on Shutdown()")
	}
	if _, errStat := os.Stat(tempPath); !os.IsNotExist(errStat) {
		t.Fatalf("shadow plugin file %s still exists after Shutdown(): %v", tempPath, errStat)
	}
	if _, errClosed := client.Call(context.Background(), "test.marker", nil); errClosed == nil {
		t.Fatal("Call() after Shutdown() succeeded, want error")
	}

	buildAndroidTestGoPlugin(t, 2, pluginPath)
	file.Version = "2"
	second, errOpenSecond := loader.Open(file, host)
	if errOpenSecond != nil {
		t.Fatalf("Open() v2 error = %v", errOpenSecond)
	}
	defer second.Shutdown()

	resp2, errCall2 := second.Call(context.Background(), "test.marker", nil)
	if errCall2 != nil {
		t.Fatalf("Call() v2 error = %v", errCall2)
	}
	if string(resp2) != "v2" {
		t.Fatalf("Call() v2 response = %q, want v2", resp2)
	}
}

func TestAndroidShimHostCallbackAndInvalidLibrary(t *testing.T) {
	dir := t.TempDir()
	pluginPath := filepath.Join(dir, "cb.so")
	buildAndroidCallbackTestPlugin(t, pluginPath)

	host := New()
	loader := androidShimLoader{}
	client, errOpen := loader.Open(pluginFile{ID: "cb", Path: pluginPath, Version: "1"}, host)
	if errOpen != nil {
		t.Fatalf("Open() cb.so error = %v", errOpen)
	}
	resp, errCall := client.Call(context.Background(), "test.host_log", nil)
	if errCall != nil {
		t.Fatalf("Call(test.host_log) error = %v", errCall)
	}
	if string(resp) != "host_ok" {
		t.Fatalf("Call(test.host_log) = %q, want host_ok", resp)
	}
	client.Shutdown()

	badPath := filepath.Join(dir, "bad.so")
	if errWrite := os.WriteFile(badPath, []byte("not-an-elf"), 0o600); errWrite != nil {
		t.Fatalf("write bad.so: %v", errWrite)
	}
	if _, errBad := loader.Open(pluginFile{ID: "bad", Path: badPath, Version: "1"}, host); errBad == nil || !strings.Contains(errBad.Error(), "dlopen") {
		t.Fatalf("Open(bad.so) error = %v, want dlopen error", errBad)
	}
}

func buildAndroidProtocolTestPlugin(t *testing.T, outPath string) {
	t.Helper()
	ccTool := ""
	for _, candidate := range []string{os.Getenv("CC"), "aarch64-linux-android-clang", "clang", "cc"} {
		if candidate == "" {
			continue
		}
		if resolved, errLook := exec.LookPath(candidate); errLook == nil {
			ccTool = resolved
			break
		}
	}
	if ccTool == "" {
		t.Skip("C compiler unavailable for android shim protocol test")
	}

	srcPath := filepath.Join(t.TempDir(), "protocol_plugin.c")
	src := `
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>

typedef struct { void* ptr; size_t len; } cliproxy_buffer;
typedef int (*host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*host_free_fn)(void*, size_t);
typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	host_call_fn call;
	host_free_fn free_buffer;
} cliproxy_host_api;
typedef int (*plug_call_fn)(const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*plug_free_fn)(void*, size_t);
typedef void (*plug_shutdown_fn)(void);
typedef struct {
	uint32_t abi_version;
	plug_call_fn call;
	plug_free_fn free_buffer;
	plug_shutdown_fn shutdown;
} cliproxy_plugin_api;

static int plug_call(const char* method, const uint8_t* req, size_t req_len, cliproxy_buffer* resp) {
	(void)req;
	(void)req_len;
	if (strcmp(method, "test.exit") == 0) {
		_exit(7);
	}
	if (strcmp(method, "test.huge") == 0) {
		resp->ptr = malloc(1);
		resp->len = (size_t)128 * 1024 * 1024 + 1;
		return 0;
	}
	if (strcmp(method, "test.sleep") == 0) {
		struct timespec ts;
		ts.tv_sec = 0;
		ts.tv_nsec = 300000000L;
		nanosleep(&ts, NULL);
	}
	const char* ok = "ok";
	resp->len = strlen(ok);
	resp->ptr = malloc(resp->len);
	memcpy(resp->ptr, ok, resp->len);
	return 0;
}

static void plug_free(void* ptr, size_t len) {
	(void)len;
	free(ptr);
}

int cliproxy_plugin_init(const cliproxy_host_api* host, cliproxy_plugin_api* plug) {
	(void)host;
	plug->abi_version = 1;
	plug->call = plug_call;
	plug->free_buffer = plug_free;
	plug->shutdown = NULL;
	return 0;
}
`
	if errWrite := os.WriteFile(srcPath, []byte(src), 0o600); errWrite != nil {
		t.Fatalf("write C protocol test plugin: %v", errWrite)
	}
	cmd := exec.Command(ccTool, "-shared", "-fPIC", "-o", outPath, srcPath)
	if output, errBuild := cmd.CombinedOutput(); errBuild != nil {
		t.Fatalf("compile C protocol test plugin: %v\n%s", errBuild, output)
	}
}

func TestAndroidShimUnexpectedExitCleansUp(t *testing.T) {
	dir := t.TempDir()
	pluginPath := filepath.Join(dir, "crash.so")
	buildAndroidProtocolTestPlugin(t, pluginPath)

	host := New()
	loader := androidShimLoader{}
	client, errOpen := loader.Open(pluginFile{ID: "crash", Path: pluginPath, Version: "1"}, host)
	if errOpen != nil {
		t.Fatalf("Open() crash.so error = %v", errOpen)
	}
	shimClient, okClient := client.(*androidShimClient)
	if !okClient {
		t.Fatalf("Open() client type = %T, want *androidShimClient", client)
	}
	instance := shimClient.instance
	tempPath := shimClient.tempPath

	if _, errCall := client.Call(context.Background(), "test.exit", nil); errCall == nil {
		t.Fatal("Call(test.exit) succeeded after shim crash, want error")
	}

	// No Shutdown() call: readLoop must release the shadow file and callback
	// instance on unexpected subprocess exit.
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, errStat := os.Stat(tempPath)
		shadowGone := os.IsNotExist(errStat)
		if instance != nil && instance.closed.Load() && shadowGone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("unexpected-exit cleanup incomplete: instanceClosed=%v shadowGone=%v (stat err=%v)",
				instance != nil && instance.closed.Load(), shadowGone, errStat)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, errClosed := client.Call(context.Background(), "test.marker", nil); errClosed == nil {
		t.Fatal("Call() after unexpected exit succeeded, want error")
	}
}

func TestAndroidShimOversizedAndCanceledCallSafety(t *testing.T) {
	dir := t.TempDir()
	pluginPath := filepath.Join(dir, "protocol.so")
	buildAndroidProtocolTestPlugin(t, pluginPath)

	host := New()
	loader := androidShimLoader{}
	client, errOpen := loader.Open(pluginFile{ID: "protocol", Path: pluginPath, Version: "1"}, host)
	if errOpen != nil {
		t.Fatalf("Open() protocol.so error = %v", errOpen)
	}
	defer client.Shutdown()

	resp, errCall := client.Call(context.Background(), "test.huge", nil)
	if errCall == nil {
		t.Fatalf("Call(test.huge) = %q, want oversized response error", resp)
	}
	if !strings.Contains(errCall.Error(), "plugin response exceeds maximum frame size") {
		t.Fatalf("Call(test.huge) error = %v, want frame size error", errCall)
	}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	respSleep, errSleep := client.Call(ctx, "test.sleep", nil)
	if errSleep == nil {
		t.Fatalf("Call(test.sleep) = %q, want canceled error", respSleep)
	}
	if !strings.Contains(errSleep.Error(), context.Canceled.Error()) {
		t.Fatalf("Call(test.sleep) error = %v, want context.Canceled", errSleep)
	}

	shutdownDone := make(chan struct{})
	go func() {
		client.Shutdown()
		close(shutdownDone)
	}()
	select {
	case <-shutdownDone:
	case <-time.After(20 * time.Second):
		t.Fatal("Shutdown() blocked after canceled call")
	}

	respAfter, errAfter := client.Call(context.Background(), "test.marker", nil)
	if errAfter == nil {
		t.Fatalf("Call() after Shutdown = %q, want error", respAfter)
	}
}

func TestAndroidShimEnvDefaultsAndOverrides(t *testing.T) {
	t.Setenv("GOMAXPROCS", "8")
	t.Setenv("GOMEMLIMIT", "192MiB")
	t.Setenv("GOGC", "100")
	t.Setenv("CLIPROXY_PLUGIN_GOMAXPROCS", "")
	t.Setenv("CLIPROXY_PLUGIN_GOMEMLIMIT", "")
	t.Setenv("CLIPROXY_PLUGIN_GOGC", "")

	env := androidShimEnv([]string{"PATH=/usr/bin", "GOMAXPROCS=8", "GOMEMLIMIT=192MiB", "GOGC=100"})
	got := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			got[k] = v
		}
	}
	if got["GOMAXPROCS"] != "4" || got["GOMEMLIMIT"] != "64MiB" || got["GOGC"] != "75" {
		t.Fatalf("unexpected default shim env: %v", got)
	}

	t.Setenv("CLIPROXY_PLUGIN_GOMAXPROCS", "2")
	t.Setenv("CLIPROXY_PLUGIN_GOMEMLIMIT", "96MiB")
	t.Setenv("CLIPROXY_PLUGIN_GOGC", "50")
	envOverride := androidShimEnv([]string{"PATH=/usr/bin"})
	gotOverride := make(map[string]string, len(envOverride))
	for _, kv := range envOverride {
		if k, v, ok := strings.Cut(kv, "="); ok {
			gotOverride[k] = v
		}
	}
	if gotOverride["GOMAXPROCS"] != "2" || gotOverride["GOMEMLIMIT"] != "96MiB" || gotOverride["GOGC"] != "50" {
		t.Fatalf("unexpected override shim env: %v", gotOverride)
	}
}
