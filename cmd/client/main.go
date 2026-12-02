package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mfandcc/emby-ffmpeg-over-ip/pkg/protocol"
	"github.com/mfandcc/emby-ffmpeg-over-ip/pkg/version"
)

// ClientConfig matches the legacy ffmpeg-over-ip.client.jsonc format while adding optional tuning knobs.
type ClientConfig struct {
	Log                any      `json:"log"`
	Address            string   `json:"address"`
	AuthSecret         string   `json:"authSecret"`
	SyncPrefixes       []string `json:"syncPrefixes"`
	DialTimeoutSeconds int      `json:"dialTimeoutSeconds"`
	Debug              bool     `json:"debug"`
}

const maxUploadInputFileBytes = 32 * 1024 * 1024 // 32 MiB

func detectTool(argv0 string) string {
	base := strings.ToLower(filepath.Base(argv0))
	switch {
	case strings.Contains(base, "ffprobe"):
		return "ffprobe"
	case strings.Contains(base, "ffdetect"):
		return "ffdetect"
	default:
		return "ffmpeg"
	}
}

func isDirectClientInvocation(argv0 string) bool {
	base := strings.ToLower(filepath.Base(argv0))
	return strings.Contains(base, "client") || strings.Contains(base, "foip")
}

func loadClientConfig() (*ClientConfig, error) {
	var cfg ClientConfig
	if envAddr := os.Getenv("FFMPEG_OVER_IP_CLIENT_ADDRESS"); envAddr != "" {
		cfg.Address = envAddr
		cfg.AuthSecret = os.Getenv("FFMPEG_OVER_IP_CLIENT_AUTH_SECRET")
		cfg.Debug = strings.EqualFold(os.Getenv("FFMPEG_OVER_IP_CLIENT_DEBUG"), "true")
	} else {
		var candidates []string
		if envCfg := os.Getenv("FFMPEG_OVER_IP_CLIENT_CONFIG"); envCfg != "" {
			candidates = append(candidates, envCfg)
		}
		if exe, err := os.Executable(); err == nil {
			dir := filepath.Dir(exe)
			candidates = append(candidates,
				filepath.Join(dir, "ffmpeg-over-ip.client.jsonc"),
				filepath.Join(dir, ".ffmpeg-over-ip.client.jsonc"),
			)
		}
		candidates = append(candidates,
			"./ffmpeg-over-ip.client.jsonc",
			"/etc/ffmpeg-over-ip/ffmpeg-over-ip.client.jsonc",
			"/etc/ffmpeg-over-ip.client.jsonc",
		)

		var cfgPath string
		for _, p := range candidates {
			if _, err := os.Stat(p); err == nil {
				cfgPath = p
				break
			}
		}
		if cfgPath == "" {
			return nil, errors.New("no client config found")
		}

		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			return nil, fmt.Errorf("read config %s: %w", cfgPath, err)
		}
		if err := protocol.UnmarshalJSONC(raw, &cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", cfgPath, err)
		}
	}

	if cfg.Address == "" || cfg.AuthSecret == "" {
		return nil, errors.New("address and authSecret are required in client config")
	}
	if len(cfg.SyncPrefixes) == 0 {
		cfg.SyncPrefixes = protocol.DefaultSyncPrefixes
	}
	if cfg.DialTimeoutSeconds <= 0 {
		cfg.DialTimeoutSeconds = 10
	}
	return &cfg, nil
}

func setupClientLogger(cfg *ClientConfig) io.Closer {
	// Never log to stdout (stdout is reserved for ffmpeg/ffprobe/ffdetect output, e.g. JSON).
	if !cfg.Debug {
		if s, ok := cfg.Log.(string); ok {
			low := strings.ToLower(strings.TrimSpace(s))
			if low != "" && low != "stdout" && low != "stderr" && low != "false" && low != "none" {
				if f, err := os.OpenFile(s, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644); err == nil {
					log.SetOutput(f)
					return f
				}
			}
		}
		log.SetOutput(io.Discard)
		return nil
	}
	log.SetOutput(os.Stderr)
	return nil
}

func main() {
	os.Exit(run())
}

func run() int {
	// Only expose --foip-version when invoked directly as the client binary (never intercept ffmpeg flags).
	if isDirectClientInvocation(os.Args[0]) && len(os.Args) == 2 && os.Args[1] == "--foip-version" {
		fmt.Printf("emby-ffmpeg-over-ip-client %s\n", version.String())
		return 0
	}

	tool := detectTool(os.Args[0])
	args := os.Args[1:]

	cfg, err := loadClientConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ffmpeg-over-ip-client: %v\n", err)
		return 1
	}
	if closer := setupClientLogger(cfg); closer != nil {
		defer closer.Close()
	}

	network, addr := "tcp", cfg.Address
	if strings.HasPrefix(cfg.Address, "unix:") {
		network = "unix"
		addr = strings.TrimPrefix(cfg.Address, "unix:")
	} else if strings.HasPrefix(cfg.Address, "/") {
		network = "unix"
	}

	rawConn, err := net.DialTimeout(network, addr, time.Duration(cfg.DialTimeoutSeconds)*time.Second)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ffmpeg-over-ip-client: dial %s failed: %v\n", addr, err)
		return 1
	}
	if tc, ok := rawConn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(30 * time.Second)
	}
	c := protocol.NewConn(rawConn)
	defer c.Close()

	writers := make(map[string]*pendingFile)
	defer cleanupPendingFiles(writers)

	// Forward termination signals by closing TCP connection so remote server kills process group immediately.
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	var sigExitCode atomic.Int32
	go func() {
		sig := <-sigCh
		if sig == nil {
			return
		}
		if sig == syscall.SIGTERM {
			sigExitCode.Store(143)
		} else {
			sigExitCode.Store(130)
		}
		_ = c.Close()
	}()

	// 1. Handshake: receive nonce
	_ = rawConn.SetDeadline(time.Now().Add(15 * time.Second))
	mt, nonce, err := c.ReadFrame()
	if err != nil || mt != protocol.MsgNonce || len(nonce) != 32 {
		fmt.Fprintf(os.Stderr, "ffmpeg-over-ip-client: handshake nonce failed: type=0x%02x err=%v\n", mt, err)
		return 1
	}

	// 2. Send MsgExec with HMAC proof
	req := protocol.ExecRequest{
		Version: protocol.ProtoVersion,
		Tool:    tool,
		Args:    args,
		MAC:     protocol.ComputeClientMAC(cfg.AuthSecret, nonce, tool, args),
	}
	reqBytes, err := json.Marshal(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ffmpeg-over-ip-client: marshal exec: %v\n", err)
		return 1
	}
	if err := c.WriteFrame(protocol.MsgExec, reqBytes); err != nil {
		fmt.Fprintf(os.Stderr, "ffmpeg-over-ip-client: send exec failed: %v\n", err)
		return 1
	}

	// 3. Verify server mutual-auth proof
	mt, srvMac, err := c.ReadFrame()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ffmpeg-over-ip-client: auth response failed: %v\n", err)
		return 1
	}
	if mt == protocol.MsgError {
		fmt.Fprintf(os.Stderr, "ffmpeg-over-ip-client: server error: %s\n", string(srvMac))
		return 1
	}
	if mt != protocol.MsgAuthOK || !protocol.VerifyServerMAC(cfg.AuthSecret, nonce, srvMac) {
		fmt.Fprintf(os.Stderr, "ffmpeg-over-ip-client: server authentication failed\n")
		return 1
	}

	_ = rawConn.SetDeadline(time.Time{})

	// 4. Upload any existing small local input files referenced in args, then send MsgInputDone
	if err := uploadReferencedInputFiles(c, tool, args, cfg.SyncPrefixes); err != nil {
		fmt.Fprintf(os.Stderr, "ffmpeg-over-ip-client: upload input file failed: %v\n", err)
		return 1
	}
	if err := c.WriteFrame(protocol.MsgInputDone, nil); err != nil {
		fmt.Fprintf(os.Stderr, "ffmpeg-over-ip-client: send MsgInputDone failed: %v\n", err)
		return 1
	}

	// Build strict allowed output directories from our own argv.
	allowedDirs := collectAllowedOutputDirs(args, cfg.SyncPrefixes)

	// 5. Forward stdin in background (if stdin is not a terminal / char device)
	go forwardStdin(c)

	// 6. Receive stdout / stderr / synced output files / exact exit code
	for {
		mt, payload, err := c.ReadFrame()
		if err != nil {
			if sc := sigExitCode.Load(); sc != 0 {
				return int(sc)
			}
			fmt.Fprintf(os.Stderr, "ffmpeg-over-ip-client: connection read error: %v\n", err)
			return 1
		}
		switch mt {
		case protocol.MsgStdout:
			if len(payload) > 0 {
				_, _ = os.Stdout.Write(payload)
			}
		case protocol.MsgStderr:
			if len(payload) > 0 {
				_, _ = os.Stderr.Write(payload)
			}
		case protocol.MsgFileChunk:
			if herr := handleFileChunk(payload, allowedDirs, writers); herr != nil {
				fmt.Fprintf(os.Stderr, "ffmpeg-over-ip-client: file sync error: %v\n", herr)
			}
		case protocol.MsgError:
			fmt.Fprintf(os.Stderr, "ffmpeg-over-ip-client: server error: %s\n", string(payload))
			return 1
		case protocol.MsgExit:
			if len(payload) != 4 {
				fmt.Fprintf(os.Stderr, "ffmpeg-over-ip-client: invalid exit frame\n")
				return 1
			}
			code := int(int32(binary.BigEndian.Uint32(payload)))
			_ = c.WriteFrame(protocol.MsgExitAck, nil)
			return code
		}
	}
}

func forwardStdin(c *protocol.Conn) {
	fi, err := os.Stdin.Stat()
	if err != nil || (fi.Mode()&os.ModeCharDevice) != 0 {
		_ = c.WriteFrame(protocol.MsgStdinEOF, nil)
		return
	}
	buf := make([]byte, 64*1024)
	for {
		n, rerr := os.Stdin.Read(buf)
		if n > 0 {
			if err := c.WriteFrame(protocol.MsgStdin, buf[:n]); err != nil {
				return
			}
		}
		if rerr != nil {
			_ = c.WriteFrame(protocol.MsgStdinEOF, nil)
			return
		}
	}
}

func uploadReferencedInputFiles(c *protocol.Conn, tool string, args []string, prefixes []string) error {
	uploaded := make(map[string]struct{})
	for i := 0; i < len(args); i++ {
		raw := args[i]
		p := strings.TrimPrefix(raw, "file:")
		if strings.Contains(p, "://") {
			continue
		}
		matched := false
		for _, pre := range prefixes {
			if strings.HasPrefix(p, pre) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		// For ffmpeg, skip the final positional output argument unless preceded by an input flag.
		if tool == "ffmpeg" && i == len(args)-1 {
			prev := ""
			if i > 0 {
				prev = args[i-1]
			}
			if prev != "-i" && prev != "-filter_script" && prev != "-filter_complex_script" {
				continue
			}
		}
		clean := filepath.Clean(p)
		if _, done := uploaded[clean]; done {
			continue
		}
		info, err := os.Stat(clean)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxUploadInputFileBytes {
			continue
		}
		if _, err := protocol.StreamFile(c, protocol.MsgInputFile, clean, clean, protocol.DefaultFileChunkSize); err != nil {
			return err
		}
		uploaded[clean] = struct{}{}
	}
	return nil
}

func collectAllowedOutputDirs(args []string, prefixes []string) []string {
	seen := make(map[string]struct{})
	var dirs []string
	for _, raw := range args {
		p := strings.TrimPrefix(raw, "file:")
		if strings.Contains(p, "://") {
			continue
		}
		for _, pre := range prefixes {
			if strings.HasPrefix(p, pre) {
				dir := filepath.Clean(filepath.Dir(p))
				if _, ok := seen[dir]; !ok {
					seen[dir] = struct{}{}
					dirs = append(dirs, dir)
				}
				break
			}
		}
	}
	return dirs
}

func isAllowedTarget(absPath string, allowedDirs []string) bool {
	if !filepath.IsAbs(absPath) {
		return false
	}
	clean := filepath.Clean(absPath)
	if clean != absPath || strings.Contains(clean, "..") {
		return false
	}
	dir := filepath.Dir(clean)
	for _, allowed := range allowedDirs {
		if dir == allowed || strings.HasPrefix(dir, allowed+"/") {
			return true
		}
	}
	return false
}

type pendingFile struct {
	f       *os.File
	tmpPath string
	dstPath string
}

func handleFileChunk(payload []byte, allowedDirs []string, writers map[string]*pendingFile) error {
	relPath, _, flags, data, err := protocol.DecodeFileChunk(payload)
	if err != nil {
		return err
	}
	dst := filepath.Clean("/" + strings.TrimPrefix(relPath, "/"))
	if !isAllowedTarget(dst, allowedDirs) {
		return fmt.Errorf("rejected disallowed target path: %s", dst)
	}

	if flags&protocol.FileFlagStart != 0 {
		if old, exists := writers[dst]; exists {
			_ = old.f.Close()
			_ = os.Remove(old.tmpPath)
			delete(writers, dst)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			return err
		}
		tmp := fmt.Sprintf("%s.foip.%d.tmp", dst, os.Getpid())
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
		if err != nil {
			return err
		}
		writers[dst] = &pendingFile{f: f, tmpPath: tmp, dstPath: dst}
	}

	pf, ok := writers[dst]
	if !ok {
		return fmt.Errorf("missing start chunk for %s", dst)
	}
	if len(data) > 0 {
		if _, err := pf.f.Write(data); err != nil {
			return err
		}
	}
	if flags&protocol.FileFlagFinal != 0 {
		if err := pf.f.Close(); err != nil {
			_ = os.Remove(pf.tmpPath)
			delete(writers, dst)
			return err
		}
		if err := os.Rename(pf.tmpPath, pf.dstPath); err != nil {
			_ = os.Remove(pf.tmpPath)
			delete(writers, dst)
			return err
		}
		delete(writers, dst)
	}
	return nil
}

func cleanupPendingFiles(writers map[string]*pendingFile) {
	for k, pf := range writers {
		_ = pf.f.Close()
		_ = os.Remove(pf.tmpPath)
		delete(writers, k)
	}
}
