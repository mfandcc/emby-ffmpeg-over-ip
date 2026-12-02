# emby-ffmpeg-over-ip

[![Go Version](https://img.shields.io/badge/Go-1.22%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Zero Dependencies](https://img.shields.io/badge/dependencies-0-brightgreen)](#)
[![Emby](https://img.shields.io/badge/Emby-4.8%20~%204.10%2B-52B54B?logo=emby&logoColor=white)](https://emby.media/)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

[简体中文](README.md) | **English**

A lightweight, zero-dependency remote FFmpeg proxy written in pure Go for **Emby Server (4.8 – 4.10+)**. Transparently offload `ffmpeg`, `ffprobe`, and `ffdetect` invocations from an Emby container to a remote compute or hardware-transcoding node **without NFS/SMB shared storage or external file-sync daemons**.

> Inspired by [steelbrain/ffmpeg-over-ip](https://github.com/steelbrain/ffmpeg-over-ip), independently implemented in Go for Emby's toolchain, exit-code semantics, and synchronous output-file delivery.

---

## Key Features

- **Full Emby Toolchain Support**: A single static client binary (~3.2 MB) mounted as `/bin/ffmpeg`, `/bin/ffprobe`, and `/bin/ffdetect`, automatically routing by `argv[0]`.
- **Exact Exit Codes & Full Stream Relay**: Real-time `stdin` / `stdout` / `stderr` streaming; drains pipes and flushes output files before sending `MsgExit(code)` and waiting for `MsgExitAck`, ensuring native behavior for Emby's validator, probes, and plugins (e.g., MediaInfoKeeper / StrmAssistant).
- **Built-in Synchronous File Transfer (No Shared Mounts)**:
  - Maps `/config/{cache,transcoding-temp,metadata,data}/...` and `/tmp/...` into an isolated per-job temp directory on the server and cleans up automatically on exit.
  - Streams active segments (e.g., HLS) during execution and atomically commits all outputs (e.g., Chromaprint fingerprints, thumbnails) before process exit; skips 0-byte empty outputs when a command fails (`exitCode != 0`).
  - Uploads small referenced local input files when needed; enforces strict output directory boundaries with atomic `rename` on the client.
- **Emby 4.10+ Ready Out of the Box**: Auto-detects Emby 4.10+'s relative ELF interpreter (`<APP_DIR>/lib/ld-linux-x86-64.so.2`), sets `cmd.Dir`, and populates missing GPU / Fontconfig / OpenCL / Vulkan / SSL runtime defaults automatically (with optional `env` overrides).
- **URL Argument Rewriting**: Rewrites container-internal URLs to remote-reachable addresses via `rewrites` rules (ideal for `.strm` / 302 setups).
- **Mutual HMAC-SHA256 Auth & Clean Cancellation**: 32-byte random nonce challenge-response handshake; client `SIGINT`/`SIGTERM` closes the connection and terminates the entire remote process group (`Setpgid` + `SIGKILL`).
- **Lightweight & Configurable**: Zero external dependencies, TCP and Unix Domain Socket support, optional `maxConcurrent` queueing, graceful shutdown, and automatic URL credential redaction in debug logs.

---

## Quick Start

### 1. Build & Test

```bash
git clone https://github.com/mfandcc/emby-ffmpeg-over-ip.git
cd emby-ffmpeg-over-ip

make test
make build-linux-amd64   # or: make build-linux-arm64
```

### 2. Server Setup (Remote Node)

Install Emby's official `.deb` package matching your Emby Server version to provide `/opt/emby-server/bin/{ffmpeg,ffprobe,ffdetect}` (masking the service if the node is dedicated to remote processing):

```bash
systemctl mask emby-server.service
wget https://github.com/MediaBrowser/Emby.Releases/releases/download/4.10.2.0/emby-server-deb_4.10.2.0_amd64.deb
dpkg -i emby-server-deb_4.10.2.0_amd64.deb
rm -f emby-server-deb_4.10.2.0_amd64.deb

install -m 755 dist/emby-ffmpeg-over-ip-server-linux-amd64 /usr/local/bin/emby-ffmpeg-over-ip-server
mkdir -p /etc/emby-ffmpeg-over-ip
cp deploy/ffmpeg-over-ip-server.example.jsonc /etc/emby-ffmpeg-over-ip/server.jsonc
chmod 600 /etc/emby-ffmpeg-over-ip/server.jsonc
# Set authSecret (generate with `openssl rand -hex 32`), then start systemd service:
cp deploy/emby-ffmpeg-over-ip.service /etc/systemd/system/emby-ffmpeg-over-ip.service
systemctl daemon-reload && systemctl enable --now emby-ffmpeg-over-ip.service
```

### 3. Client Setup (Emby Docker Host)

See [deploy/docker-compose.emby.example.yaml](deploy/docker-compose.emby.example.yaml) and [deploy/ffmpeg-over-ip.client.example.jsonc](deploy/ffmpeg-over-ip.client.example.jsonc):

```yaml
    volumes:
      - /data/emby/config:/config
      - /data/emby-ffmpeg-over-ip/emby-ffmpeg-over-ip-client:/bin/ffmpeg:ro
      - /data/emby-ffmpeg-over-ip/emby-ffmpeg-over-ip-client:/bin/ffprobe:ro
      - /data/emby-ffmpeg-over-ip/emby-ffmpeg-over-ip-client:/bin/ffdetect:ro
      - /data/emby-ffmpeg-over-ip/ffmpeg-over-ip.client.jsonc:/etc/ffmpeg-over-ip/ffmpeg-over-ip.client.jsonc:ro
```

## Security Notice

The binary protocol uses mutual HMAC-SHA256 authentication without transport-layer TLS encryption to keep overhead minimal. Always run it over a trusted private network (LAN, Tailscale, or WireGuard) and never expose the listening port directly to the public internet.

## Acknowledgments & License

- Inspired by [steelbrain/ffmpeg-over-ip](https://github.com/steelbrain/ffmpeg-over-ip)
- [MIT License](LICENSE) © 2026 [mfandcc](https://github.com/mfandcc)
