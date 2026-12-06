# KIRAKIRA-Carbon

KIRAKIRA-Carbon，一个按需运行的视频转码 Worker（配合 [KIRAKIRA-Rosales](https://github.com/KIRAKIRA-DOUGA/KIRAKIRA-Rosales) 与 Fly.io）。

[![Go](https://img.shields.io/badge/-Go%201.27-00ADD8?style=flat-square&logo=go&logoColor=white)](https://go.dev/)
[![FFmpeg](https://img.shields.io/badge/-FFmpeg%208.1-007808?style=flat-square&logo=ffmpeg&logoColor=white)](https://ffmpeg.org/)
[![Docker](https://img.shields.io/badge/-Docker-2496ED?style=flat-square&logo=docker&logoColor=white)](https://www.docker.com/)
[![Fly.io](https://img.shields.io/badge/-Fly.io-7B3FE4?style=flat-square&logo=fly.io&logoColor=white)](https://fly.io/)
[![Cloudflare R2](https://img.shields.io/badge/-Cloudflare%20R2-F6821F?style=flat-square&logo=cloudflare&logoColor=white)](https://developers.cloudflare.com/r2/)
[![License](https://img.shields.io/badge/LICENSE-AGPL--3.0-green?style=flat-square)](LICENSE)

## 贡献

想要参与贡献？请参阅 [开发文档](docs/README.md)。

遇到问题？你可以在 [此处](https://github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/issues) 查找可能的解决方案，或创建一个议题。

## 工作流程

```mermaid
flowchart LR
    Browser["前端投稿"] -->|"分片直传原片"| R2Source["R2 原片桶 (source/)"]
    Rosales["KIRAKIRA-Rosales"] -->|"按档位拉起临时 Machine"| Fly["Fly.io Carbon Worker"]
    Fly -->|"下载原片"| R2Source
    Fly -->|"claim / renew / result"| Rosales
    Fly -->|"上传分档 MPD 与单文件媒体"| R2Dash["R2 DASH 桶 (dash/)"]
    Rosales -->|"合并主 MPD 与签名"| CDN["腾讯云 CDN (Type D)"]
    CDN -->|"回源读取"| R2Dash
```

Carbon 从 R2 下载原片，按 `540p`、`720p`、`1080p` 档位压制单文件 AV1 DASH 视频（`540p` 附带 Opus 音轨）并上传回 R2，完成后主动退出。

* 默认会连续领取任务并复用同源原片缓存，队列为空时退出。
* 由 Rosales 按档位拉起临时 Machine 时，通过 `CARBON_MAX_JOBS=1` 让实例跑完单任务后退出并由 Fly 自动销毁。

## 开发

运行本地开发或测试需要 **Go 1.27+**，以及在 `PATH` 中可用的 `ffprobe` 和支持 `libsvtav1`、`libopus` 的 `ffmpeg`。

### 安装

克隆本存储库，在项目根目录拉取依赖并构建：

```bash
git clone https://github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon.git
cd KIRAKIRA-Carbon
go mod download
go build -o carbon ./cmd/carbon
```

> [!TIP]
> 若无法访问 `proxy.golang.org`，可临时设置 `GOPROXY=https://goproxy.cn,direct`。

### 设置环境变量

> [!IMPORTANT]
> 下方示例未包含全部环境变量。生产环境必须使用 HTTPS，仅本地联调时可将 `CARBON_ALLOW_LOCAL_HTTP` 设为 `true`（仅放行 `127.0.0.1` / `::1`）。
> 全部环境变量及默认值请参阅 [`.env.example`](.env.example)。

如果你使用的是 `Windows` 操作系统（PowerShell）：

```powershell
$env:ROSALES_BASE_URL="http://127.0.0.1:8081"
$env:ROSALES_WORKER_TOKEN="carbon-local-test-token"
$env:CARBON_ALLOW_LOCAL_HTTP="true"
$env:CARBON_WORK_DIR="$PWD\.carbon-work"
...
```

如果你使用的是 `Linux` 操作系统：

```bash
export ROSALES_BASE_URL="http://127.0.0.1:8081"
export ROSALES_WORKER_TOKEN="carbon-local-test-token"
export CARBON_ALLOW_LOCAL_HTTP="true"
export CARBON_WORK_DIR="$PWD/.carbon-work"
...
```

### 运行测试与本地联调

#### 运行全量验收测试

测试会自动启动模拟 Job API 与 S3 服务，并调用本机 FFmpeg 完成端到端校验：

```bash
go test ./... -timeout 30m
```

#### 手动联调

可用内置的模拟 Job API 配合本地队列文件（`jobs.json`）单独调试 Worker：

```powershell
# 终端 1：启动模拟 Job API（故障注入参数可选）
go run ./cmd/mock-job-api -port 8081 -lease-seconds 90 jobs.json

# 终端 2：配置好环境变量后启动 Worker
go run ./cmd/carbon
```

## 构建 / 自托管

### 构建容器镜像

[`Dockerfile`](Dockerfile) 会编译静态二进制并打包进包含 FFmpeg 8.1.2 的运行镜像，同时在构建阶段运行编码冒烟检查（`carbon-smoke`）：

```bash
docker build --pull -t kirakira-carbon:local .
docker run --rm -e CARBON_SMOKE_DIR=/data/work kirakira-carbon:local carbon-smoke
```

### 部署至 Fly.io

[`fly.toml`](fly.toml) 默认配置为新加坡区域（`sin`）、8 共享 vCPU / 4 GB 内存及临时根文件系统，Worker 仅主动外连 Rosales 与 R2，无需暴露公网端口。

```powershell
flyctl auth login
flyctl apps create kirakira-carbon

flyctl secrets set --app kirakira-carbon `
  "ROSALES_BASE_URL=$env:ROSALES_BASE_URL" `
  "ROSALES_WORKER_TOKEN=$env:ROSALES_WORKER_TOKEN" `
  "R2_ENDPOINT_URL=$env:R2_ENDPOINT_URL" `
  "R2_SOURCE_BUCKET=$env:R2_SOURCE_BUCKET" `
  "R2_DASH_BUCKET=$env:R2_DASH_BUCKET" `
  "R2_SOURCE_ACCESS_KEY_ID=$env:R2_SOURCE_ACCESS_KEY_ID" `
  "R2_SOURCE_SECRET_ACCESS_KEY=$env:R2_SOURCE_SECRET_ACCESS_KEY" `
  "R2_PLAYBACK_ACCESS_KEY_ID=$env:R2_PLAYBACK_ACCESS_KEY_ID" `
  "R2_PLAYBACK_SECRET_ACCESS_KEY=$env:R2_PLAYBACK_SECRET_ACCESS_KEY"

flyctl deploy --app kirakira-carbon --build-only --push
```

> [!NOTE]
> 推送镜像后，把输出的镜像引用填入 Rosales 的 `FLY_IMAGE_REF`，并在 Rosales 配置 `FLY_APP_NAME`、`FLY_API_TOKEN` 与 `FLY_REGION`。接口与 CDN 细节请参阅 [开发文档](docs/README.md)。

## License

[GNU Affero General Public License v3.0 only (AGPL-3.0)](LICENSE).
