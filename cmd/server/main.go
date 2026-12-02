package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mfandcc/emby-ffmpeg-over-ip/pkg/protocol"
	"github.com/mfandcc/emby-ffmpeg-over-ip/pkg/version"
)

const (
	defaultMaxTotalInputBytes int64 = 64 * 1024 * 1024 // 64 MiB total input files per connection
	handshakeTimeout                = 15 * time.Second
	inputUploadTimeout              = 60 * time.Second
	exitAckTimeout                  = 3 * time.Second
	shutdownGracePeriod             = 5 * time.Second
)

// ServerConfig matches the legacy ffmpeg-over-ip-server.jsonc format while adding optional tuning knobs.
type ServerConfig struct {
	Log           any               `json:"log"`
	Address       string            `json:"address"`
	AuthSecret    string            `json:"authSecret"`
	Tools         map[string]string `json:"tools"`
	Rewrites      [][]string        `json:"rewrites"`
	SyncPrefixes  []string          `json:"syncPrefixes"`
	Env           map[string]string `json:"env"`
	MaxConcurrent int               `json:"maxConcurrent"`
	Debug         bool              `json:"debug"`
}

func loadConfig(path string) (*ServerConfig, error) {
	if path == "" {
		path = os.Getenv("FFMPEG_OVER_IP_SERVER_CONFIG")
	}
	if path == "" {
		candidates := []string{
			"./ffmpeg-over-ip-server.jsonc",
			"./ffmpeg-over-ip.server.jsonc",
			"/etc/ffmpeg-over-ip/ffmpeg-over-ip.server.jsonc",
			"/root/ffmpeg-over-ip-server.jsonc",
		}
		for _, c := range candidates {
			if _, err := os.Stat(c); err == nil {
				path = c
				break
			}
		}
	}
	if path == "" {
		return nil, errors.New("no server config file found (pass --config or set FFMPEG_OVER_IP_SERVER_CONFIG)")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	var cfg ServerConfig
	if err := protocol.UnmarshalJSONC(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	if cfg.Address == "" {
		cfg.Address = "0.0.0.0:5050"
	}
	if cfg.AuthSecret == "" {
		return nil, errors.New("authSecret is required")
	}
	if len(cfg.Tools) == 0 {
		cfg.Tools = map[string]string{
			"ffmpeg":   "/opt/emby-server/bin/ffmpeg",
			"ffprobe":  "/opt/emby-server/bin/ffprobe",
			"ffdetect": "/opt/emby-server/bin/ffdetect",
		}
	}
	if len(cfg.SyncPrefixes) == 0 {
		cfg.SyncPrefixes = protocol.DefaultSyncPrefixes
	}
	return &cfg, nil
}

func setupLogger(logCfg any) io.Closer {
	switch v := logCfg.(type) {
	case bool:
		if !v {
			log.SetOutput(io.Discard)
		}
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "", "stdout":
			log.SetOutput(os.Stdout)
		case "stderr":
			log.SetOutput(os.Stderr)
		case "false", "none", "off":
			log.SetOutput(io.Discard)
		default:
			f, err := os.OpenFile(v, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
			if err == nil {
				log.SetOutput(f)
				return f
			}
		}
	}
	return nil
}

func main() {
	cfgPath := flag.String("config", "", "Path to server jsonc config")
	showVersion := flag.Bool("version", false, "Print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("emby-ffmpeg-over-ip-server %s\n", version.String())
		return
	}

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("config error: %v", err)
	}
	if closer := setupLogger(cfg.Log); closer != nil {
		defer closer.Close()
	}

	network, addr := "tcp", cfg.Address
	if strings.HasPrefix(cfg.Address, "unix:") {
		network = "unix"
		addr = strings.TrimPrefix(cfg.Address, "unix:")
		_ = os.Remove(addr)
	} else if strings.HasPrefix(cfg.Address, "/") {
		network = "unix"
		_ = os.Remove(addr)
	}

	ln, err := net.Listen(network, addr)
	if err != nil {
		log.Fatalf("listen %s %s: %v", network, addr, err)
	}
	defer ln.Close()

	var sem chan struct{}
	if cfg.MaxConcurrent > 0 {
		sem = make(chan struct{}, cfg.MaxConcurrent)
	}

	log.Printf("emby-ffmpeg-over-ip-server %s listening on %s (%s), tools=%v, maxConcurrent=%d",
		version.Version, addr, network, toolNames(cfg.Tools), cfg.MaxConcurrent)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		log.Printf("shutting down listener...")
		_ = ln.Close()
	}()

	var connWg sync.WaitGroup
	for {
		rawConn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			log.Printf("accept error: %v", err)
			continue
		}
		if tc, ok := rawConn.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
			_ = tc.SetKeepAlive(true)
			_ = tc.SetKeepAlivePeriod(30 * time.Second)
		}
		connWg.Add(1)
		go func(nc net.Conn) {
			defer connWg.Done()
			handleConn(ctx, cfg, sem, nc)
		}(rawConn)
	}

	// Wait briefly for in-flight jobs to kill child process groups and clean up /tmp/foip-job-* dirs.
	done := make(chan struct{})
	go func() {
		connWg.Wait()
		close(done)
	}()
	select {
	case <-done:
		log.Printf("graceful shutdown complete")
	case <-time.After(shutdownGracePeriod):
		log.Printf("shutdown grace period elapsed, exiting")
	}
}

func toolNames(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func handleConn(parentCtx context.Context, cfg *ServerConfig, sem chan struct{}, rawConn net.Conn) {
	c := protocol.NewConn(rawConn)
	defer c.Close()
	remote := rawConn.RemoteAddr().String()
	startTime := time.Now()

	// 1. Send 32-byte random nonce
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		log.Printf("[%s] rand error: %v", remote, err)
		return
	}
	_ = rawConn.SetDeadline(time.Now().Add(handshakeTimeout))
	if err := c.WriteFrame(protocol.MsgNonce, nonce); err != nil {
		log.Printf("[%s] send nonce failed: %v", remote, err)
		return
	}

	// 2. Read MsgExec
	mType, payload, err := c.ReadFrame()
	if err != nil || mType != protocol.MsgExec {
		log.Printf("[%s] expected MsgExec, got type=0x%02x err=%v", remote, mType, err)
		return
	}
	var req protocol.ExecRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		_ = c.WriteFrame(protocol.MsgError, []byte("invalid exec request JSON"))
		return
	}
	if req.Version != protocol.ProtoVersion {
		_ = c.WriteFrame(protocol.MsgError, []byte(fmt.Sprintf("protocol version mismatch: got 0x%02x want 0x%02x", req.Version, protocol.ProtoVersion)))
		return
	}
	if !protocol.VerifyClientMAC(cfg.AuthSecret, nonce, req.Tool, req.Args, req.MAC) {
		log.Printf("[%s] authentication failed for tool=%s", remote, req.Tool)
		_ = c.WriteFrame(protocol.MsgError, []byte("authentication failed"))
		return
	}
	toolBin, ok := cfg.Tools[req.Tool]
	if !ok || toolBin == "" {
		_ = c.WriteFrame(protocol.MsgError, []byte("unsupported tool: "+req.Tool))
		return
	}

	// 3. Send server mutual-auth proof
	if err := c.WriteFrame(protocol.MsgAuthOK, protocol.ComputeServerMAC(cfg.AuthSecret, nonce)); err != nil {
		return
	}

	// 4. Create isolated per-job temp dir & receive any pre-uploaded small input files
	_ = rawConn.SetDeadline(time.Now().Add(inputUploadTimeout))
	jobDir, err := os.MkdirTemp("", "foip-job-*")
	if err != nil {
		_ = c.WriteFrame(protocol.MsgError, []byte("failed to create job dir: "+err.Error()))
		return
	}
	defer os.RemoveAll(jobDir)

	// Pre-uploaded input files are seeded into sentState with a backdated mtime.
	// If the tool only reads them, their stamp stays unchanged and they are NOT synced back.
	// If the tool overwrites them, their stamp changes and they ARE synced back.
	sentState := make(map[string]fileStamp)
	inputCount, err := receiveInputFiles(c, jobDir, sentState)
	if err != nil {
		log.Printf("[%s] receive input files failed: %v", remote, err)
		_ = c.WriteFrame(protocol.MsgError, []byte("input file upload error: "+err.Error()))
		return
	}

	// Remove deadline for long-running transcodes/probes.
	_ = rawConn.SetDeadline(time.Time{})

	// Optional concurrency cap (queues cleanly until a slot opens or shutdown triggers).
	if sem != nil {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-parentCtx.Done():
			_ = c.WriteFrame(protocol.MsgError, []byte("server shutting down"))
			return
		}
	}

	// 5. Rewrite arguments (URL rewrites + local /config/... sync paths -> jobDir)
	rewrittenArgs, mappedOutputs := rewriteArgs(req.Args, cfg.Rewrites, cfg.SyncPrefixes, jobDir)

	if cfg.Debug {
		sanitized := make([]string, len(rewrittenArgs))
		for i, a := range rewrittenArgs {
			sanitized[i] = protocol.SanitizeArgForLog(a)
		}
		log.Printf("[%s] exec %s %v (mappedOutputs=%d, inputFiles=%d)", remote, toolBin, sanitized, len(mappedOutputs), inputCount)
	} else {
		log.Printf("[%s] exec %s (args=%d, mappedOutputs=%d)", remote, req.Tool, len(rewrittenArgs), len(mappedOutputs))
	}

	// 6. Launch command with cancellable context and Emby 4.10+ runtime auto-detection
	cmdCtx, cancelCmd := context.WithCancel(parentCtx)
	defer cancelCmd()

	cmd := exec.CommandContext(cmdCtx, toolBin, rewrittenArgs...)
	configureEmbyRuntime(cmd, toolBin, cfg.Env)

	// Kill entire process group cleanly if cancelled.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 3 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		_ = c.WriteFrame(protocol.MsgError, []byte("stdin pipe: "+err.Error()))
		return
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = c.WriteFrame(protocol.MsgError, []byte("stdout pipe: "+err.Error()))
		return
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = c.WriteFrame(protocol.MsgError, []byte("stderr pipe: "+err.Error()))
		return
	}

	if err := cmd.Start(); err != nil {
		_ = c.WriteFrame(protocol.MsgError, []byte("start tool failed: "+err.Error()))
		return
	}

	// 7. Read client frames (stdin / cancel / ack) in background; NEVER closes conn!
	ackCh := make(chan struct{}, 1)
	cmdDone := make(chan struct{})
	go func() {
		defer func() {
			_ = stdinPipe.Close()
		}()
		for {
			mt, pl, rerr := c.ReadFrame()
			if rerr != nil {
				// Client disconnected unexpectedly while command is still running -> kill command.
				select {
				case <-cmdDone:
				default:
					cancelCmd()
				}
				return
			}
			switch mt {
			case protocol.MsgStdin:
				if len(pl) > 0 {
					_, _ = stdinPipe.Write(pl)
				}
			case protocol.MsgStdinEOF:
				_ = stdinPipe.Close()
			case protocol.MsgExitAck:
				select {
				case ackCh <- struct{}{}:
				default:
				}
				return
			}
		}
	}()

	// 8. Stream stdout & stderr concurrently
	var ioWg sync.WaitGroup
	streamPipe := func(r io.Reader, msgType byte) {
		defer ioWg.Done()
		buf := make([]byte, 64*1024)
		for {
			n, rerr := r.Read(buf)
			if n > 0 {
				if werr := c.WriteFrame(msgType, buf[:n]); werr != nil {
					cancelCmd()
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}
	ioWg.Add(2)
	go streamPipe(stdoutPipe, protocol.MsgStdout)
	go streamPipe(stderrPipe, protocol.MsgStderr)

	// 9. Optional live output file streaming (for HLS transcoding segments while running)
	syncedFiles := 0
	var syncStop chan struct{}
	var syncDone chan struct{}
	if len(mappedOutputs) > 0 {
		syncStop = make(chan struct{})
		syncDone = make(chan struct{})
		go func() {
			defer close(syncDone)
			ticker := time.NewTicker(150 * time.Millisecond)
			defer ticker.Stop()
			pending := make(map[string]fileStamp)
			for {
				select {
				case <-syncStop:
					return
				case <-ticker.C:
					n, _ := syncJobDir(c, jobDir, sentState, pending, false, true)
					syncedFiles += n
				}
			}
		}()
	}

	// 10. Drain stdout/stderr pipes FIRST, then Wait() for exact exit code
	ioWg.Wait()
	waitErr := cmd.Wait()
	close(cmdDone)

	if syncStop != nil {
		close(syncStop)
		<-syncDone
	}

	exitCode := 0
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			exitCode = ee.ExitCode()
		} else {
			exitCode = 1
		}
	}

	// 11. Final synchronous flush of ALL output files BEFORE sending MsgExit!
	// If the command failed (exitCode != 0), skip 0-byte empty output placeholders so Emby
	// doesn't cache broken 0-byte fingerprint (.fp) files on transient stream failures.
	if len(mappedOutputs) > 0 {
		n, err := syncJobDir(c, jobDir, sentState, nil, true, exitCode != 0)
		syncedFiles += n
		if err != nil {
			log.Printf("[%s] final output sync error: %v", remote, err)
		}
	}

	// 12. Send exact ExitCode and wait briefly for client ack before closing TCP
	var codeBuf [4]byte
	binary.BigEndian.PutUint32(codeBuf[:], uint32(int32(exitCode)))
	if err := c.WriteFrame(protocol.MsgExit, codeBuf[:]); err != nil {
		log.Printf("[%s] send MsgExit(%d) failed: %v", remote, exitCode, err)
		return
	}

	select {
	case <-ackCh:
	case <-time.After(exitAckTimeout):
	}
	log.Printf("[%s] %s finished exit=%d dur=%s (synced_files=%d)",
		remote, req.Tool, exitCode, time.Since(startTime).Round(time.Millisecond), syncedFiles)
}

// configureEmbyRuntime detects Emby 4.10+'s relocatable runtime layout (relative PT_INTERP
// "lib/ld-linux-x86-64.so.2") and sets cmd.Dir + missing GPU/Fontconfig/SSL env defaults automatically.
func configureEmbyRuntime(cmd *exec.Cmd, toolBin string, extraEnv map[string]string) {
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}

	appDir := filepath.Dir(filepath.Dir(toolBin))
	if appDir != "" && appDir != "/" && appDir != "." {
		if _, err := os.Stat(filepath.Join(appDir, "lib", "ld-linux-x86-64.so.2")); err == nil {
			cmd.Dir = appDir
			// Emby 4.10+ uses relative PT_INTERP + $ORIGIN/../lib RPATH; inherited LD_LIBRARY_PATH
			// pointing to bundled glibc can conflict with host tools.
			setDefaultPathEnv := func(key, rel string) {
				if _, exists := envMap[key]; exists {
					return
				}
				full := filepath.Join(appDir, rel)
				if _, err := os.Stat(full); err == nil {
					envMap[key] = full
				}
			}
			setDefaultPathEnv("AMDGPU_IDS_PATH", "share/libdrm/amdgpu.ids")
			setDefaultPathEnv("FONTCONFIG_PATH", "etc/fonts")
			setDefaultPathEnv("LIBVA_DRIVERS_PATH", "lib/dri")
			setDefaultPathEnv("OCL_ICD_VENDORS", "etc/OpenCL/vendors")
			setDefaultPathEnv("PCI_IDS_PATH", "share/hwdata/pci.ids")
			setDefaultPathEnv("SSL_CERT_FILE", "etc/ssl/certs/ca-certificates.crt")
			setDefaultPathEnv("VK_DRIVER_FILES", "share/vulkan/icd.d")
			setDefaultPathEnv("VK_LAYER_PATH", "share/vulkan/explicit_layer.d")
			setDefaultPathEnv("VK_IMPLICIT_LAYER_PATH", "share/vulkan/implicit_layer.d")
			// Official Emby workaround for Intel iGPUs on Linux kernel 6.8+.
			if _, exists := envMap["NEOReadDebugKeys"]; !exists {
				envMap["NEOReadDebugKeys"] = "1"
			}
			if _, exists := envMap["OverrideGpuAddressSpace"]; !exists {
				envMap["OverrideGpuAddressSpace"] = "48"
			}
		}
	}

	for k, v := range extraEnv {
		envMap[k] = v
	}

	if len(extraEnv) > 0 || cmd.Dir != "" {
		envList := make([]string, 0, len(envMap))
		for k, v := range envMap {
			envList = append(envList, k+"="+v)
		}
		sort.Strings(envList)
		cmd.Env = envList
	}
}

func receiveInputFiles(c *protocol.Conn, jobDir string, sentState map[string]fileStamp) (int, error) {
	openFiles := make(map[string]*os.File)
	defer func() {
		for _, f := range openFiles {
			_ = f.Close()
		}
	}()
	count := 0
	var totalBytes int64

	for {
		mt, pl, err := c.ReadFrame()
		if err != nil {
			return count, err
		}
		if mt == protocol.MsgInputDone {
			return count, nil
		}
		if mt != protocol.MsgInputFile {
			return count, fmt.Errorf("unexpected frame 0x%02x during input upload", mt)
		}
		relPath, _, flags, data, err := protocol.DecodeFileChunk(pl)
		if err != nil {
			return count, err
		}
		cleanRel, err := sanitizeRelPath(relPath)
		if err != nil {
			return count, err
		}
		target := filepath.Join(jobDir, cleanRel)
		if flags&protocol.FileFlagStart != 0 {
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return count, err
			}
			f, err := os.Create(target)
			if err != nil {
				return count, err
			}
			openFiles[cleanRel] = f
		}
		f, ok := openFiles[cleanRel]
		if !ok {
			return count, fmt.Errorf("chunk received without start flag for %s", cleanRel)
		}
		if len(data) > 0 {
			totalBytes += int64(len(data))
			if totalBytes > defaultMaxTotalInputBytes {
				return count, fmt.Errorf("input upload exceeds %d byte limit", defaultMaxTotalInputBytes)
			}
			if _, err := f.Write(data); err != nil {
				return count, err
			}
		}
		if flags&protocol.FileFlagFinal != 0 {
			if err := f.Close(); err != nil {
				return count, err
			}
			delete(openFiles, cleanRel)
			past := time.Now().Add(-2 * time.Second)
			_ = os.Chtimes(target, past, past)
			if info, err := os.Stat(target); err == nil {
				sentState[filepath.ToSlash(cleanRel)] = fileStamp{
					size:    info.Size(),
					modNano: info.ModTime().UnixNano(),
				}
			}
			count++
		}
	}
}

func sanitizeRelPath(p string) (string, error) {
	cleaned := filepath.Clean("/" + strings.TrimPrefix(p, "/"))
	rel := strings.TrimPrefix(cleaned, "/")
	if rel == "" || rel == "." || strings.HasPrefix(rel, "..") || strings.Contains(rel, "/../") {
		return "", fmt.Errorf("invalid path: %s", p)
	}
	return rel, nil
}

func rewriteArgs(args []string, rewrites [][]string, syncPrefixes []string, jobDir string) ([]string, []string) {
	out := make([]string, len(args))
	var mappedOutputs []string

	for i, raw := range args {
		arg := raw
		for _, rw := range rewrites {
			if len(rw) == 2 && rw[0] != "" {
				arg = strings.ReplaceAll(arg, rw[0], rw[1])
			}
		}

		// Map bare /config/... or file:/config/... paths under syncPrefixes into jobDir.
		prefix := ""
		pathPart := arg
		if strings.HasPrefix(arg, "file:") {
			prefix = "file:"
			pathPart = strings.TrimPrefix(arg, "file:")
		}

		if matchesAnyPrefix(pathPart, syncPrefixes) {
			if cleanRel, err := sanitizeRelPath(pathPart); err == nil {
				mapped := filepath.Join(jobDir, cleanRel)
				_ = os.MkdirAll(filepath.Dir(mapped), 0755)
				arg = prefix + mapped
				mappedOutputs = append(mappedOutputs, cleanRel)
			}
		}
		out[i] = arg
	}
	return out, mappedOutputs
}

func matchesAnyPrefix(p string, prefixes []string) bool {
	if strings.Contains(p, "://") {
		return false
	}
	for _, pre := range prefixes {
		if strings.HasPrefix(p, pre) {
			return true
		}
	}
	return false
}

type fileStamp struct {
	size    int64
	modNano int64
}

func syncJobDir(c *protocol.Conn, jobDir string, sent map[string]fileStamp, pending map[string]fileStamp, final bool, skipEmpty bool) (int, error) {
	sentCount := 0
	err := filepath.WalkDir(jobDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(jobDir, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if !final && strings.HasSuffix(rel, ".tmp") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		st := fileStamp{size: info.Size(), modNano: info.ModTime().UnixNano()}
		if prev, ok := sent[rel]; ok && prev == st {
			return nil
		}
		if skipEmpty && st.size == 0 {
			return nil
		}
		if !final {
			// During live execution (e.g. HLS), wait until size/mtime stabilizes across one tick.
			prevPend, seen := pending[rel]
			if !seen || prevPend != st {
				pending[rel] = st
				return nil
			}
			delete(pending, rel)
		}
		if _, err := protocol.StreamFile(c, protocol.MsgFileChunk, "/"+rel, path, protocol.DefaultFileChunkSize); err != nil {
			if !final && errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		sent[rel] = st
		sentCount++
		return nil
	})
	return sentCount, err
}
