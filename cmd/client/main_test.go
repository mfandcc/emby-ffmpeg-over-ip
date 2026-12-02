package main

import (
	"testing"

	"github.com/mfandcc/emby-ffmpeg-over-ip/pkg/protocol"
)

func TestDetectTool(t *testing.T) {
	cases := map[string]string{
		"/bin/ffmpeg":                 "ffmpeg",
		"/bin/ffprobe":                "ffprobe",
		"/bin/ffdetect":               "ffdetect",
		"emby-ffmpeg-over-ip-client":  "ffmpeg",
		"/usr/local/bin/FFPROBE-test": "ffprobe",
	}
	for argv0, want := range cases {
		if got := detectTool(argv0); got != want {
			t.Errorf("detectTool(%q) = %q, want %q", argv0, got, want)
		}
	}
}

func TestAllowedOutputDirsAndTargetValidation(t *testing.T) {
	args := []string{
		"-i", "http://172.17.0.2:3000/media/ep1.mkv",
		"-hls_segment_filename", "/config/transcoding-temp/job1/seg_%d.ts",
		"file:/config/cache/temp/fp_123",
	}
	allowed := collectAllowedOutputDirs(args, protocol.DefaultSyncPrefixes)
	if len(allowed) != 2 {
		t.Fatalf("expected 2 allowed dirs, got %v", allowed)
	}

	allowCases := []string{
		"/config/transcoding-temp/job1/seg_0.ts",
		"/config/transcoding-temp/job1/sub/index.m3u8",
		"/config/cache/temp/fp_123",
	}
	for _, p := range allowCases {
		if !isAllowedTarget(p, allowed) {
			t.Errorf("expected %q to be allowed (allowed=%v)", p, allowed)
		}
	}

	denyCases := []string{
		"/etc/passwd",
		"/config/plugins/evil.dll",
		"/config/transcoding-temp/job2/seg_0.ts",
		"/config/cache/temp/../plugins/evil.dll",
		"relative/path.ts",
	}
	for _, p := range denyCases {
		if isAllowedTarget(p, allowed) {
			t.Errorf("expected %q to be rejected (allowed=%v)", p, allowed)
		}
	}
}

func TestLoadClientConfigEnvValidation(t *testing.T) {
	t.Setenv("FFMPEG_OVER_IP_CLIENT_ADDRESS", "127.0.0.1:5050")
	t.Setenv("FFMPEG_OVER_IP_CLIENT_AUTH_SECRET", "")
	if _, err := loadClientConfig(); err == nil {
		t.Fatal("expected error when FFMPEG_OVER_IP_CLIENT_AUTH_SECRET is empty")
	}

	t.Setenv("FFMPEG_OVER_IP_CLIENT_AUTH_SECRET", "top-secret")
	cfg, err := loadClientConfig()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Address != "127.0.0.1:5050" || cfg.DialTimeoutSeconds != 10 || len(cfg.SyncPrefixes) == 0 {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}
}
