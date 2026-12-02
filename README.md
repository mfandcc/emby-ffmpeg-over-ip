# emby-ffmpeg-over-ip

[![Go Version](https://img.shields.io/badge/Go-1.22%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Zero Dependencies](https://img.shields.io/badge/dependencies-0-brightgreen)](#)
[![Emby](https://img.shields.io/badge/Emby-4.8%20~%204.10%2B-52B54B?logo=emby&logoColor=white)](https://emby.media/)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

**简体中文** | [English](README_EN.md)

专为 **Emby Server（4.8 ~ 4.10+）** 设计的轻量级、零外部依赖远程 FFmpeg 代理工具。采用纯 Go 标准库独立实现，可将 Emby 容器内的 `ffmpeg`、`ffprobe`、`ffdetect` 调用透明转发至远端计算/硬件转码节点，**无需 NFS/SMB 共享存储或外部文件同步工具**。

> 本项目灵感源自 [steelbrain/ffmpeg-over-ip](https://github.com/steelbrain/ffmpeg-over-ip)，面向 Emby 的工具链特性、退出码语义与临时文件回传需求进行了纯 Go 独立设计与实现。

---

## 核心特性

- **完整覆盖 Emby 工具链**：单客户端静态二进制（~3.2 MB）同时挂载为 `/bin/ffmpeg`、`/bin/ffprobe`、`/bin/ffdetect`，按 `argv[0]` 自动路由。
- **精确退出码与完整流透传**：实时双向透传 `stdin` / `stdout` / `stderr`；子进程结束后先排空输出管道并同步落盘文件，再发送精确 `MsgExit(code)` 并等待客户端确认后关闭连接，确保媒体信息提取、硬件探测与插件回调（如 MediaInfoKeeper / StrmAssistant）行为与本地执行一致。
- **内置双向文件同步（免共享挂载）**：
  - 将 `/config/{cache,transcoding-temp,metadata,data}/...` 与 `/tmp/...` 映射到服务端每任务隔离临时目录，任务结束自动清理；
  - 运行期间实时流式回传活跃分段（如 HLS 转码分片），结束前原子落盘全部输出文件（如 Chromaprint 片头指纹、缩略图等），并自动跳过失败命令产生的 0 字节空输出文件；
  - 支持自动上传参数中引用的本地小输入文件；客户端强制校验允许写入目录边界并采用临时文件 + 原子 `rename` 落盘。
- **Emby 4.10+ 开箱即用**：自动识别 Emby 4.10+ 的相对路径动态加载器（`<APP_DIR>/lib/ld-linux-x86-64.so.2`），自动设置工作目录并补齐缺失的 GPU / Fontconfig / OpenCL / Vulkan / SSL 等官方运行时环境变量，也支持配置自定义环境变量覆盖。
- **URL 参数改写**：支持通过 `rewrites` 规则将容器内网地址映射为远端节点可达地址，适配 `.strm` / 302 代理等场景。
- **双向 HMAC-SHA256 鉴权与干净取消**：每次连接使用 32 字节随机 Nonce 完成双向挑战-响应认证；客户端收到 `SIGINT`/`SIGTERM` 时断开连接并立即清理远端整个进程组（`Setpgid` + `SIGKILL`），避免僵尸进程残留。
- **轻量、可控**：零第三方依赖，支持 TCP 与 Unix Domain Socket、可选 `maxConcurrent` 并发排队限流、优雅停机与 URL 凭据日志自动脱敏。

---

## 架构与通信流程

```mermaid
flowchart LR
    subgraph EMBY["Emby 宿主机 (Docker)"]
        E["Emby Server"]
        C["emby-ffmpeg-over-ip-client<br/>(/bin/ffmpeg, /bin/ffprobe, /bin/ffdetect)"]
        CFG["/config/cache/temp/<br/>/config/transcoding-temp/"]
        E -->|"exec + stdin/stdout/stderr"| C
        C <-->|"原子读写输出文件"| CFG
    end

    subgraph WORKER["远端转码 / 计算节点"]
        S["emby-ffmpeg-over-ip-server<br/>(TCP / Unix Socket)"]
        JOB["/tmp/foip-job-*<br/>(每任务隔离目录)"]
        BIN["/opt/emby-server/bin/<br/>ffmpeg · ffprobe · ffdetect"]
        GPU["硬件加速设备 (可选)<br/>VAAPI / QuickSync / NVENC"]
        S -->|"URL 改写 + 路径映射"| BIN
        BIN <--> JOB
        BIN --> GPU
    end

    C <==>|"双向 HMAC-SHA256 + 长度前缀二进制帧<br/>(推荐运行在局域网 / Tailscale / WireGuard 内)"| S
```

一次完整调用的生命周期：
1. **双向鉴权**：服务端发送 32B 随机 `MsgNonce` → 客户端对 `(nonce, tool, args)` 计算 HMAC 发送 `MsgExec` → 服务端校验通过后回传 `MsgAuthOK`（客户端反向验证）。
2. **输入上传（按需）**：若参数引用了允许前缀下已存在的本地小文件，客户端先分块上传至服务端隔离 `jobDir` 并发送 `MsgInputDone`。
3. **远端执行与流式传输**：服务端应用 `rewrites` 与路径映射启动目标工具，并发转发 `stdin` / `stdout` / `stderr`，并在运行期间持续回传稳定的输出分段文件。
4. **同步落盘与退出确认**：子进程退出后排空标准输出/错误管道 → 同步回传全部新生成输出文件 → 发送精确 `MsgExit(exitCode)` → 客户端落盘确认并回复 `MsgExitAck` → 释放连接并清理 `jobDir`。

---

## 快速开始

### 1. 编译或获取二进制

要求 Go `1.22+`（也可直接从 Releases 下载预编译静态二进制）：

```bash
git clone https://github.com/mfandcc/emby-ffmpeg-over-ip.git
cd emby-ffmpeg-over-ip

# 运行单元测试与端到端竞态测试
make test

# 交叉编译 Linux amd64 / arm64 静态二进制（产物位于 dist/）
make build-linux-amd64
make build-linux-arm64
```

### 2. 部署远端节点（Server）

#### (1) 准备 Emby 工具链

在远端 Linux 节点安装与 Emby 版本匹配的官方 `emby-server` 包以获取 `/opt/emby-server/bin/{ffmpeg,ffprobe,ffdetect}`（若该节点仅作为转码/计算节点，可先 `mask` 服务防止自启）：

```bash
systemctl mask emby-server.service
wget https://github.com/MediaBrowser/Emby.Releases/releases/download/4.10.2.0/emby-server-deb_4.10.2.0_amd64.deb
dpkg -i emby-server-deb_4.10.2.0_amd64.deb
rm -f emby-server-deb_4.10.2.0_amd64.deb
```

#### (2) 安装并启动服务端

```bash
install -m 755 dist/emby-ffmpeg-over-ip-server-linux-amd64 /usr/local/bin/emby-ffmpeg-over-ip-server
mkdir -p /etc/emby-ffmpeg-over-ip
cp deploy/ffmpeg-over-ip-server.example.jsonc /etc/emby-ffmpeg-over-ip/server.jsonc
chmod 600 /etc/emby-ffmpeg-over-ip/server.jsonc

# 生成共享密钥并填入 server.jsonc 的 authSecret
openssl rand -hex 32
```

按需编辑 `/etc/emby-ffmpeg-over-ip/server.jsonc`（完整模板见 [deploy/ffmpeg-over-ip-server.example.jsonc](deploy/ffmpeg-over-ip-server.example.jsonc)），然后安装并启动 systemd 服务（模板见 [deploy/emby-ffmpeg-over-ip.service](deploy/emby-ffmpeg-over-ip.service)）：

```bash
cp deploy/emby-ffmpeg-over-ip.service /etc/systemd/system/emby-ffmpeg-over-ip.service
systemctl daemon-reload
systemctl enable --now emby-ffmpeg-over-ip.service
systemctl status emby-ffmpeg-over-ip.service
```

### 3. 部署 Emby 宿主机（Client）

将静态客户端二进制与配置文件放到宿主机目录（例如 `/data/emby-ffmpeg-over-ip/`）：

```bash
mkdir -p /data/emby-ffmpeg-over-ip
install -m 755 dist/emby-ffmpeg-over-ip-client-linux-amd64 /data/emby-ffmpeg-over-ip/emby-ffmpeg-over-ip-client
cp deploy/ffmpeg-over-ip.client.example.jsonc /data/emby-ffmpeg-over-ip/ffmpeg-over-ip.client.jsonc
chmod 644 /data/emby-ffmpeg-over-ip/ffmpeg-over-ip.client.jsonc
```

在 Emby 的 `docker-compose.yml` 中挂载客户端与配置（完整示例见 [deploy/docker-compose.emby.example.yaml](deploy/docker-compose.emby.example.yaml)）：

```yaml
    volumes:
      - /data/emby/config:/config
      - /data/emby-ffmpeg-over-ip/emby-ffmpeg-over-ip-client:/bin/ffmpeg:ro
      - /data/emby-ffmpeg-over-ip/emby-ffmpeg-over-ip-client:/bin/ffprobe:ro
      - /data/emby-ffmpeg-over-ip/emby-ffmpeg-over-ip-client:/bin/ffdetect:ro
      - /data/emby-ffmpeg-over-ip/ffmpeg-over-ip.client.jsonc:/etc/ffmpeg-over-ip/ffmpeg-over-ip.client.jsonc:ro
```

### 4. 验证部署

```bash
# 1. 验证远端 ffmpeg 版本与退出码（预期返回 0）
docker exec emby /bin/ffmpeg -hide_banner -version | head -n 3 && echo "EXIT=$?"

# 2. 验证远端硬件探测（如 VAAPI）
docker exec emby /bin/ffdetect -hide_banner -show_program_version vaencdec -print_format json | head -n 15

# 3. 检查 Emby 日志中的 FfmpegManager 自检均以 code 0 退出
grep -E 'FfmpegManager: ProcessRun|CodecProvider' /data/emby/config/logs/embyserver.txt | tail -n 20
```

---

## 配置参考

配置文件支持 JSONC（`//`、`/* */` 注释、尾随逗号与 UTF-8 BOM）。

### 服务端配置（`server.jsonc`）

配置查找顺序：`--config` → `FFMPEG_OVER_IP_SERVER_CONFIG` → `./ffmpeg-over-ip-server.jsonc` → `./ffmpeg-over-ip.server.jsonc` → `/etc/ffmpeg-over-ip/ffmpeg-over-ip.server.jsonc` → `/root/ffmpeg-over-ip-server.jsonc`。

| 字段 | 类型 | 必填 | 默认值 | 说明 |
| --- | --- | :---: | --- | --- |
| `address` | `string` | 否 | `"0.0.0.0:5050"` | TCP 监听地址，或 Unix Socket（`unix:/path/to.sock`） |
| `authSecret` | `string` | **是** | — | 与客户端共享的 HMAC 密钥 |
| `tools` | `map[string]string` | 否 | `/opt/emby-server/bin/{ffmpeg,ffprobe,ffdetect}` | 允许远端执行的工具白名单与二进制路径 |
| `rewrites` | `[][]string` | 否 | `[]` | 参数字符串替换规则 `[源前缀, 目标前缀]` |
| `syncPrefixes` | `[]string` | 否 | `/config/{cache,transcoding-temp,metadata,data}/`, `/tmp/` | 触发路径映射与同步回传的目录前缀 |
| `env` | `map[string]string` | 否 | `{}` | 额外注入或覆盖给子进程的环境变量 |
| `maxConcurrent` | `int` | 否 | `0`（不限） | 最大并发任务数，超出时平滑排队等待 |
| `log` | `string \| bool` | 否 | `"stdout"` | `"stdout"` / `"stderr"` / `"false"` / 日志文件路径 |
| `debug` | `bool` | 否 | `false` | 打印脱敏后的完整命令参数（URL 凭据、路径与 Query 自动替换为 `[REDACTED]`） |

### 客户端配置（`ffmpeg-over-ip.client.jsonc` 或环境变量）

配置查找顺序：`FFMPEG_OVER_IP_CLIENT_ADDRESS` 环境变量 → `FFMPEG_OVER_IP_CLIENT_CONFIG` → 可执行文件同目录 → `./ffmpeg-over-ip.client.jsonc` → `/etc/ffmpeg-over-ip/ffmpeg-over-ip.client.jsonc` → `/etc/ffmpeg-over-ip.client.jsonc`。

| 字段 / 环境变量 | 类型 | 必填 | 默认值 | 说明 |
| --- | --- | :---: | --- | --- |
| `address` / `FFMPEG_OVER_IP_CLIENT_ADDRESS` | `string` | **是** | — | 服务端地址（`host:port` 或 `unix:/path`） |
| `authSecret` / `FFMPEG_OVER_IP_CLIENT_AUTH_SECRET` | `string` | **是** | — | 与服务端一致的 HMAC 密钥 |
| `syncPrefixes` | `[]string` | 否 | 同服务端默认前缀 | 允许自动上传输入与原子写回输出的目录前缀 |
| `dialTimeoutSeconds` | `int` | 否 | `10` | 建连超时秒数 |
| `log` | `string \| bool` | 否 | `"false"` | 仅支持文件路径或关闭（不向 `stdout` 写日志，避免污染 `ffprobe`/`ffdetect` JSON） |
| `debug` / `FFMPEG_OVER_IP_CLIENT_DEBUG` | `bool` | 否 | `false` | 输出调试日志至 `stderr` |

---

## 协议帧概览

通信采用 `[1B MsgType][4B BigEndian Length][Payload]` 帧格式（单帧上限 `32 MiB`）：

| MsgType | 方向 | 名称 | 说明 |
| :---: | :---: | --- | --- |
| `0x01` | S → C | `MsgNonce` | 32 字节随机挑战值 |
| `0x02` | C → S | `MsgExec` | JSON `ExecRequest`（协议版本、工具名、参数数组、客户端 HMAC-SHA256） |
| `0x03` | S → C | `MsgAuthOK` | 32 字节服务端反向 HMAC-SHA256 证明 |
| `0x04` | 双向 | `MsgError` | UTF-8 错误信息 |
| `0x05` / `0x06` | C → S | `MsgInputFile` / `MsgInputDone` | 分块上传预引用小文件及结束标记 |
| `0x10` / `0x11` | C → S | `MsgStdin` / `MsgStdinEOF` | 标准输入流透传 |
| `0x20` / `0x21` | S → C | `MsgStdout` / `MsgStderr` | 实时流式透传标准输出与错误输出 |
| `0x30` | S → C | `MsgFileChunk` | 分块同步回传输出文件（`[2B pathLen][path][8B offset][1B flags][data]`） |
| `0x40` / `0x41` | S ↔ C | `MsgExit` / `MsgExitAck` | 4 字节精确 `int32` 退出码及客户端落盘确认 |

---

## 安全建议

- **网络隔离**：协议提供双向 HMAC-SHA256 认证，但传输层默认不额外叠加 TLS 以保持低延迟。**请仅在受信任的局域网、Tailscale 或 WireGuard 私有网络中使用，切勿将监听端口直接暴露在公网。**
- **凭据与权限**：使用高强度随机 `authSecret`（`openssl rand -hex 32`），服务端配置文件权限设为 `chmod 600`，`tools` 仅保留实际需要的工具路径。

---

## 常见问题

<details>
<summary><strong>1. Emby 4.10+ 工具链在远端报错 <code>cannot execute: required file not found</code>？</strong></summary>

Emby 4.10+ 使用相对路径动态加载器 `lib/ld-linux-x86-64.so.2`。本服务端会自动识别并设置工作目录为 `<APP_DIR>`；同时请避免在 systemd 中强制设置指向 `/opt/emby-server/lib` 的全局 `LD_LIBRARY_PATH`，以免影响宿主机系统命令。
</details>

<details>
<summary><strong>2. 远端节点无法访问容器内网 URL（如 <code>http://172.17.0.2:3000/...</code>）？</strong></summary>

在服务端配置的 `rewrites` 中添加映射规则，例如 `["http://172.17.0.2:3000", "http://192.168.1.10:3000"]`，服务端会在执行前自动改写参数中的地址。
</details>

<details>
<summary><strong>3. 如何查看编译版本？</strong></summary>

服务端运行 `emby-ffmpeg-over-ip-server --version`；客户端直接执行 `emby-ffmpeg-over-ip-client --foip-version`（挂载为 `ffmpeg`/`ffprobe`/`ffdetect` 时不会拦截 `-version` 等参数）。
</details>

---

## 致谢与协议

- 灵感源自 [steelbrain/ffmpeg-over-ip](https://github.com/steelbrain/ffmpeg-over-ip)
- [MIT License](LICENSE) © 2026 [mfandcc](https://github.com/mfandcc)
