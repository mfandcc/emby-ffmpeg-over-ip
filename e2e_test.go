package e2e_test

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func getFreeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
		t.Fatalf("write script %s: %v", name, err)
	}
	return p
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func waitForDial(t *testing.T, network, addr string, logs *syncBuffer) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if conn, err := net.DialTimeout(network, addr, 100*time.Millisecond); err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("server failed to listen on %s %s:\n%s", network, addr, logs.String())
}

func TestEndToEnd(t *testing.T) {
	binDir := t.TempDir()
	srvBin := filepath.Join(binDir, "emby-ffmpeg-over-ip-server")
	cliBin := filepath.Join(binDir, "emby-ffmpeg-over-ip-client")
	ffmpegBin := filepath.Join(binDir, "ffmpeg")
	probeBin := filepath.Join(binDir, "ffprobe")
	detectBin := filepath.Join(binDir, "ffdetect")

	if out, err := exec.Command("go", "build", "-o", srvBin, "./cmd/server").CombinedOutput(); err != nil {
		t.Fatalf("build server: %v\n%s", err, out)
	}
	if out, err := exec.Command("go", "build", "-o", cliBin, "./cmd/client").CombinedOutput(); err != nil {
		t.Fatalf("build client: %v\n%s", err, out)
	}
	for _, link := range []string{ffmpegBin, probeBin, detectBin} {
		if err := os.Symlink(cliBin, link); err != nil {
			t.Fatalf("symlink %s: %v", link, err)
		}
	}

	fakeDir := t.TempDir()
	fakeFFmpeg := writeScript(t, fakeDir, "fake-ffmpeg", `
case "$1" in
  --exit)
    echo "stdout-line"
    echo "stderr-line" >&2
    exit "$2"
    ;;
  --write-size)
    size="$2"
    out="$3"
    if [ "$size" -eq 0 ]; then
      : > "$out"
    else
      head -c "$size" /dev/urandom > "$out"
    fi
    exit 0
    ;;
  --fail-empty-output)
    : > "$2"
    echo "simulated decode error" >&2
    exit 1
    ;;
  --write-multi)
    dir=$(dirname "$2")
    printf 'img1-data' > "$dir/img_00001.jpg"
    printf 'img2-data' > "$dir/img_00002.jpg"
    exit 0
    ;;
  --live-hls)
    dir=$(dirname "$2")
    printf 'seg0-bytes' > "$dir/seg_0.ts"
    printf '#EXTM3U\nseg_0.ts\n' > "$2"
    sleep 0.5
    printf 'seg1-bytes' > "$dir/seg_1.ts"
    printf '#EXTM3U\nseg_0.ts\nseg_1.ts\n#EXT-X-ENDLIST\n' > "$2"
    exit 0
    ;;
  --copy-in-out)
    tr 'a-z' 'A-Z' < "$3" > "$4"
    exit 0
    ;;
  --read-stdin)
    cat
    exit 0
    ;;
  --sleep-short)
    sleep 0.2
    echo "done-$2"
    exit 0
    ;;
  --sleep)
    pidfile="$2"
    echo $$ > "$pidfile"
    sleep 30
    exit 0
    ;;
esac
exit 99
`)
	fakeFFprobe := writeScript(t, fakeDir, "fake-ffprobe", `
printf '{"tool":"ffprobe","arg1":"%s"}\n' "$1"
exit 0
`)

	addr := getFreeAddr(t)
	secret := "e2e-test-secret-0123456789"
	srvCfgPath := filepath.Join(binDir, "server.jsonc")
	srvCfg := map[string]any{
		"log":           "stderr",
		"address":       addr,
		"authSecret":    secret,
		"maxConcurrent": 2,
		"tools": map[string]string{
			"ffmpeg":  fakeFFmpeg,
			"ffprobe": fakeFFprobe,
		},
		"rewrites": [][]string{
			{"http://172.17.0.2:3000", "http://192.168.1.10:3000"},
		},
		"debug": true,
	}
	srvCfgBytes, _ := json.MarshalIndent(srvCfg, "", "  ")
	if err := os.WriteFile(srvCfgPath, srvCfgBytes, 0600); err != nil {
		t.Fatalf("write server cfg: %v", err)
	}

	srvCmd := exec.Command(srvBin, "--config", srvCfgPath)
	var srvLogs syncBuffer
	srvCmd.Stderr = &srvLogs
	if err := srvCmd.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	defer func() {
		_ = srvCmd.Process.Signal(syscall.SIGTERM)
		_ = srvCmd.Wait()
	}()
	waitForDial(t, "tcp", addr, &srvLogs)

	baseEnv := func(sec string) []string {
		return append(os.Environ(),
			"FFMPEG_OVER_IP_CLIENT_ADDRESS="+addr,
			"FFMPEG_OVER_IP_CLIENT_AUTH_SECRET="+sec,
		)
	}

	t.Run("VersionFlags", func(t *testing.T) {
		out, err := exec.Command(srvBin, "--version").CombinedOutput()
		if err != nil || !strings.Contains(string(out), "emby-ffmpeg-over-ip-server") {
			t.Fatalf("server --version failed: %v %s", err, out)
		}
		out, err = exec.Command(cliBin, "--foip-version").CombinedOutput()
		if err != nil || !strings.Contains(string(out), "emby-ffmpeg-over-ip-client") {
			t.Fatalf("client --foip-version failed: %v %s", err, out)
		}
	})

	t.Run("ExitCodeZero", func(t *testing.T) {
		cmd := exec.Command(ffmpegBin, "--exit", "0")
		cmd.Env = baseEnv(secret)
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			t.Fatalf("expected exit 0, got %v (stderr=%s)", err, errBuf.String())
		}
		if strings.TrimSpace(outBuf.String()) != "stdout-line" {
			t.Fatalf("unexpected stdout: %q", outBuf.String())
		}
		if strings.TrimSpace(errBuf.String()) != "stderr-line" {
			t.Fatalf("unexpected stderr: %q", errBuf.String())
		}
	})

	t.Run("ExitCodeNonZero", func(t *testing.T) {
		cmd := exec.Command(ffmpegBin, "--exit", "42")
		cmd.Env = baseEnv(secret)
		err := cmd.Run()
		ee, ok := err.(*exec.ExitError)
		if !ok || ee.ExitCode() != 42 {
			t.Fatalf("expected exit 42, got %v", err)
		}
	})

	t.Run("FFprobeAndRewrite", func(t *testing.T) {
		cmd := exec.Command(probeBin, "http://172.17.0.2:3000/media/movie.mkv")
		cmd.Env = baseEnv(secret)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("ffprobe failed: %v", err)
		}
		want := `{"tool":"ffprobe","arg1":"http://192.168.1.10:3000/media/movie.mkv"}`
		if strings.TrimSpace(string(out)) != want {
			t.Fatalf("got %q want %q", strings.TrimSpace(string(out)), want)
		}
	})

	t.Run("UnsupportedToolRejected", func(t *testing.T) {
		// ffdetect is intentionally omitted from server tools map in this test
		cmd := exec.Command(detectBin, "-version")
		cmd.Env = baseEnv(secret)
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "unsupported tool") {
			t.Fatalf("expected unsupported tool error, got err=%v out=%s", err, out)
		}
	})

	t.Run("SyncOutputFiles", func(t *testing.T) {
		workDir := fmt.Sprintf("/tmp/foip-e2e-%d", time.Now().UnixNano())
		if err := os.MkdirAll(workDir, 0755); err != nil {
			t.Fatalf("mkdir %s: %v", workDir, err)
		}
		defer os.RemoveAll(workDir)

		sizes := []int{0, 128, 256 * 1024, 600 * 1024}
		for _, sz := range sizes {
			target := filepath.Join(workDir, fmt.Sprintf("out_%d.bin", sz))
			if sz == 128 {
				// Pre-create a 0-byte placeholder to verify overwrite works.
				if err := os.WriteFile(target, nil, 0644); err != nil {
					t.Fatalf("precreate placeholder: %v", err)
				}
			}
			cmd := exec.Command(ffmpegBin, "--write-size", fmt.Sprintf("%d", sz), target)
			cmd.Env = baseEnv(secret)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("size=%d failed: %v\n%s", sz, err, out)
			}
			info, err := os.Stat(target)
			if err != nil {
				t.Fatalf("size=%d output missing immediately after exit 0: %v", sz, err)
			}
			if info.Size() != int64(sz) {
				t.Fatalf("size=%d mismatch: got %d", sz, info.Size())
			}
		}

		// Multi-file pattern (e.g. thumbnail extraction img_%05d.jpg)
		thumbDir := filepath.Join(workDir, "thumbs")
		if err := os.MkdirAll(thumbDir, 0755); err != nil {
			t.Fatalf("mkdir thumbs: %v", err)
		}
		cmd := exec.Command(ffmpegBin, "--write-multi", filepath.Join(thumbDir, "img_%05d.jpg"))
		cmd.Env = baseEnv(secret)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("write-multi failed: %v\n%s", err, out)
		}
		for _, name := range []string{"img_00001.jpg", "img_00002.jpg"} {
			if _, err := os.Stat(filepath.Join(thumbDir, name)); err != nil {
				t.Fatalf("missing synced thumb %s: %v", name, err)
			}
		}
	})

	t.Run("SkipZeroByteOutputOnFailure", func(t *testing.T) {
		workDir := fmt.Sprintf("/tmp/foip-e2e-fail-%d", time.Now().UnixNano())
		if err := os.MkdirAll(workDir, 0755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		defer os.RemoveAll(workDir)

		target := filepath.Join(workDir, "failed.fp")
		cmd := exec.Command(ffmpegBin, "--fail-empty-output", target)
		cmd.Env = baseEnv(secret)
		err := cmd.Run()
		if err == nil {
			t.Fatal("expected non-zero exit")
		}
		if _, statErr := os.Stat(target); statErr == nil {
			t.Fatalf("0-byte output from failed command should NOT be synced back")
		}
	})

	t.Run("LiveHLSSyncWhileRunning", func(t *testing.T) {
		workDir := fmt.Sprintf("/tmp/foip-e2e-hls-%d", time.Now().UnixNano())
		if err := os.MkdirAll(workDir, 0755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		defer os.RemoveAll(workDir)

		playlist := filepath.Join(workDir, "index.m3u8")
		cmd := exec.Command(ffmpegBin, "--live-hls", playlist)
		cmd.Env = baseEnv(secret)
		if err := cmd.Start(); err != nil {
			t.Fatalf("start live-hls: %v", err)
		}
		// Verify seg_0.ts lands during live execution before process finishes.
		sawLive := false
		for i := 0; i < 20; i++ {
			if b, err := os.ReadFile(filepath.Join(workDir, "seg_0.ts")); err == nil && string(b) == "seg0-bytes" {
				sawLive = true
				break
			}
			time.Sleep(40 * time.Millisecond)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatalf("live-hls failed: %v", err)
		}
		if !sawLive {
			t.Fatalf("expected seg_0.ts to sync during live execution")
		}
		pl, err := os.ReadFile(playlist)
		if err != nil || !strings.Contains(string(pl), "#EXT-X-ENDLIST") {
			t.Fatalf("final playlist incomplete: %v %q", err, string(pl))
		}
		seg1, err := os.ReadFile(filepath.Join(workDir, "seg_1.ts"))
		if err != nil || string(seg1) != "seg1-bytes" {
			t.Fatalf("seg_1.ts mismatch: %v %q", err, string(seg1))
		}
	})

	t.Run("InputUploadAndOutputSync", func(t *testing.T) {
		workDir := fmt.Sprintf("/tmp/foip-e2e-io-%d", time.Now().UnixNano())
		if err := os.MkdirAll(workDir, 0755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		defer os.RemoveAll(workDir)

		inFile := filepath.Join(workDir, "input.txt")
		outFile := filepath.Join(workDir, "output.txt")
		if err := os.WriteFile(inFile, []byte("hello emby world"), 0644); err != nil {
			t.Fatalf("write input: %v", err)
		}

		cmd := exec.Command(ffmpegBin, "--copy-in-out", "-i", inFile, outFile)
		cmd.Env = baseEnv(secret)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("copy-in-out failed: %v\n%s", err, out)
		}
		got, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatalf("read output: %v", err)
		}
		if string(got) != "HELLO EMBY WORLD" {
			t.Fatalf("got %q want %q", string(got), "HELLO EMBY WORLD")
		}
	})

	t.Run("StdinForward", func(t *testing.T) {
		payload := make([]byte, 128*1024)
		_, _ = rand.Read(payload)
		cmd := exec.Command(ffmpegBin, "--read-stdin")
		cmd.Env = baseEnv(secret)
		cmd.Stdin = bytes.NewReader(payload)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("stdin test failed: %v", err)
		}
		if !bytes.Equal(out, payload) {
			t.Fatalf("stdin/stdout byte mismatch: got %d bytes want %d", len(out), len(payload))
		}
	})

	t.Run("MaxConcurrentQueuing", func(t *testing.T) {
		// Server maxConcurrent=2; launch 4 jobs taking 200ms each -> all 4 should succeed cleanly.
		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				cmd := exec.Command(ffmpegBin, "--sleep-short", fmt.Sprintf("%d", idx))
				cmd.Env = baseEnv(secret)
				out, err := cmd.Output()
				if err != nil {
					errs <- fmt.Errorf("job %d: %w", idx, err)
					return
				}
				if strings.TrimSpace(string(out)) != fmt.Sprintf("done-%d", idx) {
					errs <- fmt.Errorf("job %d unexpected out %q", idx, out)
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
	})

	t.Run("BadAuthRejected", func(t *testing.T) {
		cmd := exec.Command(ffmpegBin, "--exit", "0")
		cmd.Env = baseEnv("wrong-secret")
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "authentication failed") {
			t.Fatalf("expected auth failure, got err=%v out=%s", err, out)
		}
	})

	t.Run("CancelKillsRemote", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "remote.pid")
		cmd := exec.Command(ffmpegBin, "--sleep", pidFile)
		cmd.Env = baseEnv(secret)
		if err := cmd.Start(); err != nil {
			t.Fatalf("start sleep: %v", err)
		}
		var remotePid int
		for i := 0; i < 40; i++ {
			if b, err := os.ReadFile(pidFile); err == nil && len(strings.TrimSpace(string(b))) > 0 {
				fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &remotePid)
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if remotePid <= 0 {
			t.Fatalf("remote process did not start")
		}
		_ = cmd.Process.Signal(syscall.SIGTERM)
		err := cmd.Wait()
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 143 {
			t.Fatalf("expected exit 143 on SIGTERM, got %v", err)
		}

		dead := false
		for i := 0; i < 30; i++ {
			if err := syscall.Kill(remotePid, 0); err != nil {
				dead = true
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !dead {
			_ = syscall.Kill(remotePid, syscall.SIGKILL)
			t.Fatalf("remote pid %d was NOT killed after client SIGTERM", remotePid)
		}
	})

	t.Run("UnixDomainSocket", func(t *testing.T) {
		sockPath := fmt.Sprintf("/tmp/foip-e2e-%d.sock", time.Now().UnixNano())
		defer os.Remove(sockPath)

		unixCfgPath := filepath.Join(binDir, "server-unix.jsonc")
		unixCfg := map[string]any{
			"log":        "stderr",
			"address":    "unix:" + sockPath,
			"authSecret": secret,
			"tools":      map[string]string{"ffmpeg": fakeFFmpeg},
		}
		b, _ := json.Marshal(unixCfg)
		_ = os.WriteFile(unixCfgPath, b, 0600)

		var uLogs syncBuffer
		uSrv := exec.Command(srvBin, "--config", unixCfgPath)
		uSrv.Stderr = &uLogs
		if err := uSrv.Start(); err != nil {
			t.Fatalf("start unix server: %v", err)
		}
		defer func() {
			_ = uSrv.Process.Signal(syscall.SIGTERM)
			_ = uSrv.Wait()
		}()
		waitForDial(t, "unix", sockPath, &uLogs)

		cmd := exec.Command(ffmpegBin, "--exit", "0")
		cmd.Env = append(os.Environ(),
			"FFMPEG_OVER_IP_CLIENT_ADDRESS=unix:"+sockPath,
			"FFMPEG_OVER_IP_CLIENT_AUTH_SECRET="+secret,
		)
		out, err := cmd.Output()
		if err != nil || strings.TrimSpace(string(out)) != "stdout-line" {
			t.Fatalf("unix socket exec failed: err=%v out=%q", err, out)
		}
	})
}
