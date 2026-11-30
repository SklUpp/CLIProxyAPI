//go:build android && !noplugin

package pluginhost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	log "github.com/sirupsen/logrus"
)

const (
	androidShimHeaderSize     = 24
	androidShimMaxMethodLen   = 64 * 1024
	androidShimMaxPayloadLen  = 128 * 1024 * 1024
	androidShimMaxStderrBytes = 64 * 1024
	androidShimStartupTimeout = 30 * time.Second
	androidShimShutdownGrace  = 20 * time.Second

	androidShimMsgReady          uint32 = 1
	androidShimMsgPluginCallReq  uint32 = 2
	androidShimMsgPluginCallResp uint32 = 3
	androidShimMsgHostCallReq    uint32 = 4
	androidShimMsgHostCallResp   uint32 = 5
	androidShimMsgShutdownReq    uint32 = 6
	androidShimMsgShutdownResp   uint32 = 7
)

var (
	androidShimExtractMu sync.Mutex
	androidShimExecPath  string
)

type androidShimLoader struct{}

type androidShimCallResult struct {
	rc      int32
	payload []byte
	err     error
}

type androidShimClient struct {
	pluginID     string
	tempPath     string
	host         *Host
	instance     *hostCallbackInstance
	releaseGuard func()

	cmd      *exec.Cmd
	conn     net.Conn
	stderr   *androidLimitedBuffer
	waitDone chan struct{}
	waitErr  error

	writeMu sync.Mutex

	mu          sync.Mutex
	pending     map[uint64]chan androidShimCallResult
	shutdownCh  map[uint64]chan struct{}
	nextID      atomic.Uint64
	closed      atomic.Bool
	closeOnce   sync.Once
	cleanupOnce sync.Once
	readerDone  chan struct{}
	readerErr   error
	readyCh     chan struct{}
	readyOnce   sync.Once
	callbackWG  sync.WaitGroup
}

type androidLimitedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func newAndroidLimitedBuffer(limit int) *androidLimitedBuffer {
	if limit <= 0 {
		limit = androidShimMaxStderrBytes
	}
	return &androidLimitedBuffer{limit: limit}
}

func (b *androidLimitedBuffer) Write(p []byte) (int, error) {
	total := len(p)
	if b == nil || b.limit <= 0 {
		return total, nil
	}
	b.mu.Lock()
	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		if len(p) > remaining {
			p = p[:remaining]
		}
		_, _ = b.buf.Write(p)
	}
	b.mu.Unlock()
	return total, nil
}

func (b *androidLimitedBuffer) String() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func defaultPluginLoader() pluginLoader {
	return androidShimLoader{}
}

func ensureAndroidShimBinary() (string, error) {
	if len(androidPluginShimBinary) == 0 {
		return "", fmt.Errorf("android plugin shim binary is not embedded for this architecture")
	}

	androidShimExtractMu.Lock()
	defer androidShimExtractMu.Unlock()

	if androidShimExecPath != "" {
		if info, errStat := os.Stat(androidShimExecPath); errStat == nil &&
			info.Mode().IsRegular() &&
			info.Size() == int64(len(androidPluginShimBinary)) &&
			info.Mode()&0o111 != 0 {
			return androidShimExecPath, nil
		}
		androidShimExecPath = ""
	}

	sum := sha256.Sum256(androidPluginShimBinary)
	name := "cliproxy-plugin-shim-" + hex.EncodeToString(sum[:8])
	dirs := []string{shadowPluginBaseDir(), os.TempDir()}
	var lastErr error
	for _, dir := range dirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		if errMkdir := os.MkdirAll(dir, 0o700); errMkdir != nil {
			lastErr = errMkdir
			continue
		}
		target := filepath.Join(dir, name)
		if info, errStat := os.Stat(target); errStat == nil &&
			info.Mode().IsRegular() &&
			info.Size() == int64(len(androidPluginShimBinary)) &&
			info.Mode()&0o111 != 0 {
			androidShimExecPath = target
			return target, nil
		}

		tmp, errTemp := os.CreateTemp(dir, ".cliproxy-shim-*")
		if errTemp != nil {
			lastErr = errTemp
			continue
		}
		tmpName := tmp.Name()
		_, errWrite := tmp.Write(androidPluginShimBinary)
		errChmod := tmp.Chmod(0o700)
		errClose := tmp.Close()
		if errWrite != nil || errChmod != nil || errClose != nil {
			_ = os.Remove(tmpName)
			lastErr = errors.Join(errWrite, errChmod, errClose)
			continue
		}
		if errRename := os.Rename(tmpName, target); errRename != nil {
			_ = os.Remove(tmpName)
			if info, errStat := os.Stat(target); errStat == nil &&
				info.Mode().IsRegular() &&
				info.Size() == int64(len(androidPluginShimBinary)) &&
				info.Mode()&0o111 != 0 {
				androidShimExecPath = target
				return target, nil
			}
			lastErr = errRename
			continue
		}
		androidShimExecPath = target
		return target, nil
	}
	if lastErr != nil {
		return "", fmt.Errorf("extract android plugin shim: %w", lastErr)
	}
	return "", fmt.Errorf("extract android plugin shim: no writable temp directory")
}

func (androidShimLoader) Open(file pluginFile, host *Host) (pluginClient, error) {
	shimPath, errShim := ensureAndroidShimBinary()
	if errShim != nil {
		return nil, errShim
	}

	loadPath, releaseGuard, errShadow := acquireShadowPluginLoad(file)
	if errShadow != nil {
		return nil, errShadow
	}

	client, errOpen := startAndroidShimClient(shimPath, file, loadPath, releaseGuard, host)
	if errOpen == nil {
		return client, nil
	}
	if releaseGuard != nil {
		releaseGuard()
	}
	removeShadowPlugin(loadPath)

	fallbackPath, fallbackGuard, errFallback := acquireShadowPluginFallbackLoad(file, loadPath)
	if errFallback != nil {
		return nil, errOpen
	}
	clientFallback, errOpenFallback := startAndroidShimClient(shimPath, file, fallbackPath, fallbackGuard, host)
	if errOpenFallback != nil {
		if fallbackGuard != nil {
			fallbackGuard()
		}
		removeShadowPlugin(fallbackPath)
		return nil, errOpen
	}
	return clientFallback, nil
}

func startAndroidShimClient(
	shimPath string,
	file pluginFile,
	loadPath string,
	releaseGuard func(),
	host *Host,
) (*androidShimClient, error) {
	fds, errPair := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if errPair != nil {
		return nil, fmt.Errorf("create plugin shim socketpair: %w", errPair)
	}
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])

	parentFile := os.NewFile(uintptr(fds[0]), "plugin-shim-parent")
	childFile := os.NewFile(uintptr(fds[1]), "plugin-shim-child")
	if parentFile == nil || childFile == nil {
		if parentFile != nil {
			_ = parentFile.Close()
		} else {
			_ = syscall.Close(fds[0])
		}
		if childFile != nil {
			_ = childFile.Close()
		} else {
			_ = syscall.Close(fds[1])
		}
		return nil, fmt.Errorf("wrap plugin shim socketpair")
	}

	conn, errConn := net.FileConn(parentFile)
	_ = parentFile.Close()
	if errConn != nil {
		_ = childFile.Close()
		return nil, fmt.Errorf("attach plugin shim socket: %w", errConn)
	}

	devNull, errNull := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if errNull != nil {
		_ = conn.Close()
		_ = childFile.Close()
		return nil, fmt.Errorf("open %s: %w", os.DevNull, errNull)
	}

	stderrBuf := newAndroidLimitedBuffer(androidShimMaxStderrBytes)
	cmd := exec.Command(shimPath, loadPath, "3")
	cmd.Env = androidShimEnv(os.Environ())
	cmd.Stdout = devNull
	cmd.Stderr = stderrBuf
	cmd.ExtraFiles = []*os.File{childFile}
	instance := &hostCallbackInstance{}
	if host != nil {
		host.registerHostCallbackInstance(file.ID, instance)
	}

	errStart := cmd.Start()
	_ = devNull.Close()
	_ = childFile.Close()
	if errStart != nil {
		_ = conn.Close()
		instance.closed.Store(true)
		if host != nil {
			host.closeHostHTTPCallbackInstance(file.ID, instance)
		}
		return nil, fmt.Errorf("start plugin shim for %s: %w", file.Path, errStart)
	}

	client := &androidShimClient{
		pluginID:     file.ID,
		tempPath:     loadPath,
		host:         host,
		instance:     instance,
		releaseGuard: releaseGuard,
		cmd:          cmd,
		conn:         conn,
		stderr:       stderrBuf,
		waitDone:     make(chan struct{}),
		pending:      make(map[uint64]chan androidShimCallResult),
		shutdownCh:   make(map[uint64]chan struct{}),
		readerDone:   make(chan struct{}),
		readyCh:      make(chan struct{}),
	}

	go func() {
		client.waitErr = cmd.Wait()
		close(client.waitDone)
	}()

	go client.readLoop()

	timer := time.NewTimer(androidShimStartupTimeout)
	defer timer.Stop()

	select {
	case <-client.readyCh:
		return client, nil
	case <-client.readerDone:
		errInit := client.readerErr
		client.forceKillAndCleanup()
		detail := strings.TrimSpace(stderrBuf.String())
		if detail != "" {
			return nil, fmt.Errorf("dlopen %s: %s", file.Path, detail)
		}
		if errInit != nil {
			return nil, fmt.Errorf("dlopen %s: %w", file.Path, errInit)
		}
		return nil, fmt.Errorf("dlopen %s: plugin shim exited during startup", file.Path)
	case <-timer.C:
		client.forceKillAndCleanup()
		detail := strings.TrimSpace(stderrBuf.String())
		if detail != "" {
			return nil, fmt.Errorf("dlopen %s: startup timed out: %s", file.Path, detail)
		}
		return nil, fmt.Errorf("dlopen %s: plugin shim startup timed out", file.Path)
	}
}

func (c *androidShimClient) forceKillAndCleanup() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		if c.conn != nil {
			_ = c.conn.Close()
		}
		if c.cmd != nil && c.cmd.Process != nil {
			select {
			case <-c.waitDone:
			default:
				_ = c.cmd.Process.Kill()
				<-c.waitDone
			}
		}
		c.cleanupOnExit()
	})
}

// cleanupOnExit releases every per-client resource exactly once. It runs both
// from Shutdown and from readLoop when the subprocess exits unexpectedly, so
// abandoned clients do not leak the socket, callback registration, shadow
// plugin, or guard.
func (c *androidShimClient) cleanupOnExit() {
	if c == nil {
		return
	}
	c.cleanupOnce.Do(func() {
		if c.instance != nil {
			c.instance.closed.Store(true)
		}
		if c.host != nil {
			c.host.closeHostHTTPCallbackInstance(c.pluginID, c.instance)
		}
		if c.conn != nil {
			_ = c.conn.Close()
		}
		c.failAllPending(errors.New("plugin client is closed"))
		c.callbackWG.Wait()
		if c.releaseGuard != nil {
			c.releaseGuard()
			c.releaseGuard = nil
		}
		removeShadowPlugin(c.tempPath)
	})
}

func (c *androidShimClient) callbackInstance() *hostCallbackInstance {
	if c == nil {
		return nil
	}
	return c.instance
}

func (c *androidShimClient) Call(ctx context.Context, method string, request []byte) ([]byte, error) {
	if c == nil || c.closed.Load() {
		return nil, fmt.Errorf("plugin client is closed")
	}
	if ctx != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
	}
	if len(method) > androidShimMaxMethodLen {
		return nil, fmt.Errorf("plugin method name too long (%d bytes)", len(method))
	}
	if len(request) > androidShimMaxPayloadLen {
		return nil, fmt.Errorf("plugin request too large (%d bytes)", len(request))
	}

	id := c.nextID.Add(1)
	ch := make(chan androidShimCallResult, 1)

	c.mu.Lock()
	if c.closed.Load() {
		c.mu.Unlock()
		return nil, fmt.Errorf("plugin client is closed")
	}
	c.pending[id] = ch
	c.mu.Unlock()

	if errSend := c.writeFrame(androidShimMsgPluginCallReq, 0, id, method, request); errSend != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, fmt.Errorf("send plugin call %s: %w", method, errSend)
	}

	var doneCh <-chan struct{}
	if ctx != nil {
		doneCh = ctx.Done()
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return nil, res.err
		}
		if res.rc != 0 {
			if isPluginErrorEnvelope(res.payload) {
				return res.payload, nil
			}
			return nil, fmt.Errorf("plugin call %s returned %d: %s", method, int(res.rc), string(res.payload))
		}
		return res.payload, nil
	case <-doneCh:
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *androidShimClient) Shutdown() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		c.closed.Store(true)

		id := c.nextID.Add(1)
		ackCh := make(chan struct{})
		c.mu.Lock()
		c.shutdownCh[id] = ackCh
		c.mu.Unlock()

		go func() {
			_ = c.writeFrame(androidShimMsgShutdownReq, 0, id, "", nil)
		}()

		timer := time.NewTimer(androidShimShutdownGrace)
		select {
		case <-ackCh:
		case <-c.waitDone:
		case <-timer.C:
		}
		timer.Stop()

		c.mu.Lock()
		delete(c.shutdownCh, id)
		c.mu.Unlock()

		if c.conn != nil {
			_ = c.conn.Close()
		}
		if c.cmd != nil && c.cmd.Process != nil {
			waitTimer := time.NewTimer(2 * time.Second)
			select {
			case <-c.waitDone:
			case <-waitTimer.C:
				_ = c.cmd.Process.Kill()
				<-c.waitDone
			}
			waitTimer.Stop()
		}
		<-c.readerDone
		c.cleanupOnExit()
	})
}

func androidShimEnv(base []string) []string {
	maxProcs := "4"
	if override := strings.TrimSpace(os.Getenv("CLIPROXY_PLUGIN_GOMAXPROCS")); override != "" {
		maxProcs = override
	} else if cur := strings.TrimSpace(os.Getenv("GOMAXPROCS")); cur != "" {
		if n, errParse := strconv.Atoi(cur); errParse == nil && n > 0 && n <= 4 {
			maxProcs = cur
		}
	}
	memLimit := "64MiB"
	if override := strings.TrimSpace(os.Getenv("CLIPROXY_PLUGIN_GOMEMLIMIT")); override != "" {
		memLimit = override
	}
	gogc := "75"
	if override := strings.TrimSpace(os.Getenv("CLIPROXY_PLUGIN_GOGC")); override != "" {
		gogc = override
	}

	out := make([]string, 0, len(base)+3)
	for _, kv := range base {
		if strings.HasPrefix(kv, "GOMAXPROCS=") ||
			strings.HasPrefix(kv, "GOMEMLIMIT=") ||
			strings.HasPrefix(kv, "GOGC=") {
			continue
		}
		out = append(out, kv)
	}
	out = append(out,
		"GOMAXPROCS="+maxProcs,
		"GOMEMLIMIT="+memLimit,
		"GOGC="+gogc,
	)
	return out
}

func (c *androidShimClient) writeFrame(kind uint32, rc int32, id uint64, method string, payload []byte) error {
	var hdr [androidShimHeaderSize]byte
	binary.LittleEndian.PutUint32(hdr[0:4], kind)
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(rc))
	binary.LittleEndian.PutUint64(hdr[8:16], id)
	binary.LittleEndian.PutUint32(hdr[16:20], uint32(len(method)))
	binary.LittleEndian.PutUint32(hdr[20:24], uint32(len(payload)))

	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	if c.conn == nil {
		return errors.New("plugin shim connection closed")
	}
	bufs := make(net.Buffers, 0, 3)
	bufs = append(bufs, hdr[:])
	if len(method) > 0 {
		bufs = append(bufs, []byte(method))
	}
	if len(payload) > 0 {
		bufs = append(bufs, payload)
	}
	for len(bufs) > 0 {
		n, errWrite := bufs.WriteTo(c.conn)
		if errWrite != nil {
			return errWrite
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func (c *androidShimClient) readLoop() {
	defer close(c.readerDone)

	var hdr [androidShimHeaderSize]byte
	for {
		if _, errRead := io.ReadFull(c.conn, hdr[:]); errRead != nil {
			c.readerErr = errRead
			break
		}

		kind := binary.LittleEndian.Uint32(hdr[0:4])
		rc := int32(binary.LittleEndian.Uint32(hdr[4:8]))
		id := binary.LittleEndian.Uint64(hdr[8:16])
		methodLen := binary.LittleEndian.Uint32(hdr[16:20])
		payloadLen := binary.LittleEndian.Uint32(hdr[20:24])

		if methodLen > androidShimMaxMethodLen || payloadLen > androidShimMaxPayloadLen {
			c.readerErr = fmt.Errorf("invalid shim frame header: method=%d payload=%d", methodLen, payloadLen)
			break
		}

		var method string
		if methodLen > 0 {
			methodBytes := make([]byte, methodLen)
			if _, errMethod := io.ReadFull(c.conn, methodBytes); errMethod != nil {
				c.readerErr = errMethod
				break
			}
			method = string(methodBytes)
		}

		var payload []byte
		if payloadLen > 0 {
			payload = make([]byte, payloadLen)
			if _, errPayload := io.ReadFull(c.conn, payload); errPayload != nil {
				c.readerErr = errPayload
				break
			}
		}

		switch kind {
		case androidShimMsgReady:
			c.readyOnce.Do(func() {
				close(c.readyCh)
			})
		case androidShimMsgPluginCallResp:
			c.mu.Lock()
			ch := c.pending[id]
			delete(c.pending, id)
			c.mu.Unlock()
			if ch != nil {
				ch <- androidShimCallResult{rc: rc, payload: payload}
			}
		case androidShimMsgHostCallReq:
			c.callbackWG.Add(1)
			go func(reqID uint64, reqMethod string, reqPayload []byte) {
				defer c.callbackWG.Done()
				c.handleHostCall(reqID, reqMethod, reqPayload)
			}(id, method, payload)
		case androidShimMsgShutdownResp:
			c.mu.Lock()
			ackCh := c.shutdownCh[id]
			delete(c.shutdownCh, id)
			c.mu.Unlock()
			if ackCh != nil {
				close(ackCh)
			}
		}
	}

	<-c.waitDone
	errMsg := "plugin subprocess exited"
	if c.waitErr != nil {
		errMsg = fmt.Sprintf("plugin subprocess exited: %v", c.waitErr)
	}
	c.failAllPending(errors.New(errMsg))
	c.cleanupOnExit()
}

func (c *androidShimClient) handleHostCall(id uint64, method string, payload []byte) {
	if c.closed.Load() || c.host == nil {
		_ = c.writeFrame(androidShimMsgHostCallResp, 1, id, "", nil)
		return
	}
	ctx := withHostCallbackIdentity(context.Background(), c.pluginID, c.instance)
	resp, errCall := c.host.callFromPlugin(ctx, method, payload)
	if errCall != nil {
		resp = marshalRPCError("host_call_failed", errCall.Error(), clienterror.HTTPStatusFromError(errCall))
	}
	if errSend := c.writeFrame(androidShimMsgHostCallResp, 0, id, "", resp); errSend != nil {
		log.WithError(errSend).Debug("pluginhost: failed to send android shim host call response")
	}
}

func (c *androidShimClient) failAllPending(err error) {
	c.mu.Lock()
	c.closed.Store(true)
	pending := c.pending
	c.pending = make(map[uint64]chan androidShimCallResult)
	c.mu.Unlock()
	for _, ch := range pending {
		ch <- androidShimCallResult{err: err}
	}
}
