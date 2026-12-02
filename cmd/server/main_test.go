package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mfandcc/emby-ffmpeg-over-ip/pkg/protocol"
)

func TestRewriteArgs(t *testing.T) {
	jobDir := t.TempDir()
	rewrites := [][]string{
		{"http://172.17.0.2:3000", "http://192.168.1.10:3000"},
	}
	args := []string{
		"-i", "http://172.17.0.2:3000/api/redirect?id=1",
		"-f", "chromaprint",
		"-y", "/config/cache/temp/fp_abc",
		"file:/config/transcoding-temp/hls/seg_%d.ts",
		"/usr/share/untouched.txt",
	}

	got, mapped := rewriteArgs(args, rewrites, protocol.DefaultSyncPrefixes, jobDir)
	if got[1] != "http://192.168.1.10:3000/api/redirect?id=1" {
		t.Fatalf("URL rewrite failed: %q", got[1])
	}
	wantFP := filepath.Join(jobDir, "config/cache/temp/fp_abc")
	if got[5] != wantFP {
		t.Fatalf("path mapping failed: got %q want %q", got[5], wantFP)
	}
	wantSeg := "file:" + filepath.Join(jobDir, "config/transcoding-temp/hls/seg_%d.ts")
	if got[6] != wantSeg {
		t.Fatalf("file: prefix mapping failed: got %q want %q", got[6], wantSeg)
	}
	if got[7] != "/usr/share/untouched.txt" {
		t.Fatalf("unrelated path should stay untouched: %q", got[7])
	}
	if len(mapped) != 2 {
		t.Fatalf("expected 2 mapped outputs, got %d: %v", len(mapped), mapped)
	}
}

func TestSanitizeRelPath(t *testing.T) {
	rel, err := sanitizeRelPath("/config/cache/temp/a.fp")
	if err != nil || rel != "config/cache/temp/a.fp" {
		t.Fatalf("unexpected rel=%q err=%v", rel, err)
	}
	// Traversal attempts are neutralized inside root, and root/empty paths are rejected.
	if _, err := sanitizeRelPath("/"); err == nil {
		t.Fatal("expected error for root path")
	}
	if _, err := sanitizeRelPath(""); err == nil {
		t.Fatal("expected error for empty path")
	}
}

func TestConfigureEmbyRuntime(t *testing.T) {
	// Fake Emby 4.10+ directory layout
	appDir := t.TempDir()
	for _, sub := range []string{"bin", "lib/dri", "etc/fonts", "etc/OpenCL/vendors"} {
		if err := os.MkdirAll(filepath.Join(appDir, sub), 0755); err != nil {
			t.Fatalf("mkdir %s: %v", sub, err)
		}
	}
	if err := os.WriteFile(filepath.Join(appDir, "lib", "ld-linux-x86-64.so.2"), []byte("ld"), 0755); err != nil {
		t.Fatalf("write ld: %v", err)
	}
	toolBin := filepath.Join(appDir, "bin", "ffmpeg")

	cmd := exec.Command(toolBin, "-version")
	configureEmbyRuntime(cmd, toolBin, map[string]string{"CUSTOM_VAR": "hello"})

	if cmd.Dir != appDir {
		t.Fatalf("expected cmd.Dir=%q, got %q", appDir, cmd.Dir)
	}
	envMap := make(map[string]string)
	for _, kv := range cmd.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	if envMap["LIBVA_DRIVERS_PATH"] != filepath.Join(appDir, "lib/dri") {
		t.Fatalf("unexpected LIBVA_DRIVERS_PATH=%q", envMap["LIBVA_DRIVERS_PATH"])
	}
	if envMap["FONTCONFIG_PATH"] != filepath.Join(appDir, "etc/fonts") {
		t.Fatalf("unexpected FONTCONFIG_PATH=%q", envMap["FONTCONFIG_PATH"])
	}
	if envMap["NEOReadDebugKeys"] != "1" || envMap["OverrideGpuAddressSpace"] != "48" {
		t.Fatalf("Intel kernel 6.8+ defaults missing: NEO=%q Override=%q", envMap["NEOReadDebugKeys"], envMap["OverrideGpuAddressSpace"])
	}
	if envMap["CUSTOM_VAR"] != "hello" {
		t.Fatalf("extraEnv not applied")
	}

	// Non-Emby binary should not alter cmd.Dir
	plain := exec.Command("/usr/bin/ffmpeg", "-version")
	configureEmbyRuntime(plain, "/usr/bin/ffmpeg", nil)
	if plain.Dir != "" {
		t.Fatalf("expected empty cmd.Dir for plain binary, got %q", plain.Dir)
	}
}

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "server.jsonc")
	err := os.WriteFile(valid, []byte(`{
		// comment
		"authSecret": "s3cr3t",
		"maxConcurrent": 4,
	}`), 0600)
	if err != nil {
		t.Fatalf("write cfg: %v", err)
	}
	cfg, err := loadConfig(valid)
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if cfg.Address != "0.0.0.0:5050" || cfg.MaxConcurrent != 4 || len(cfg.Tools) != 3 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}

	bad := filepath.Join(dir, "missing-secret.jsonc")
	_ = os.WriteFile(bad, []byte(`{"address":"127.0.0.1:5050"}`), 0600)
	if _, err := loadConfig(bad); err == nil {
		t.Fatal("expected error when authSecret is missing")
	}
}
