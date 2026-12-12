# KIRAKIRA-Carbon

KIRAKIRA-Carbon，一个配合 [KIRAKIRA-Rosales](https://github.com/KIRAKIRA-DOUGA/KIRAKIRA-Rosales) 的按需视频压制服务，运行在 GPU 集群上。

[![Go](https://img.shields.io/badge/-Go%201.27-00ADD8?style=flat-square&logo=go&logoColor=white)](https://go.dev/)
[![FFmpeg](https://img.shields.io/badge/-FFmpeg%208.1-007808?style=flat-square&logo=ffmpeg&logoColor=white)](https://ffmpeg.org/)
[![Docker](https://img.shields.io/badge/-Docker-2496ED?style=flat-square&logo=docker&logoColor=white)](https://www.docker.com/)
[![License](https://img.shields.io/badge/LICENSE-AGPL--3.0-green?style=flat-square)](LICENSE)

## 贡献

想要参与贡献？请参阅 [开发文档](docs/README.md)。

遇到问题？你可以在 [此处](https://github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/issues) 查找可能的解决方案，或创建一个议题。

## 工作流程

```mermaid
flowchart LR
    Browser["前端投稿"] -->|"分片直传原片"| Source["对象存储 原片桶 (source/)"]
    Rosales["KIRAKIRA-Rosales"] -->|"按档位调度"| GPU["GPU 集群（Carbon 压制服务）"]
    GPU -->|"下载原片"| Source
    GPU -->|"claim / renew / release / result"| Rosales
    GPU -->|"上传分档 MPD 与单文件媒体"| Dash["对象存储 DASH 桶 (dash/)"]
    Rosales -->|"合并主 MPD 与签名"| CDN["CDN"]
    CDN -->|"回源读取"| Dash
```

Carbon 从原片桶下载视频，按 `540p`、`720p`、`1080p` 档位压制单文件 AV1 DASH 视频（`540p` 附带 Opus 音轨）并上传回 DASH 桶。默认支持 NVIDIA GPU 硬件编码（`av1_nvenc`）与 CPU 编码（`libsvtav1`）。

* 连续领取模式下会复用同源原片缓存。命令行默认在队列为空时退出。
* 默认 GPU 部署使用一个覆盖全部档位的容器组。基础档积压时先出 540p，队列空闲时同源档位共享一次解码。空闲时每 5 秒尝试领取任务，由 Rosales 停止空闲容器组。

## 开发

运行本地开发或测试需要 **Go 1.27+**，以及在 `PATH` 中可用的 `ffprobe` 和支持 `libsvtav1`、`libopus` 的 `ffmpeg`（使用 GPU 硬件编码还需支持 `av1_nvenc` 与 NVIDIA 驱动）。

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

可用内置的模拟 Job API 配合本地队列文件（`jobs.json`）单独调试压制服务：

```powershell
# 终端 1：启动模拟 Job API（故障注入参数可选）
go run ./cmd/mock-job-api -port 8081 -lease-seconds 90 jobs.json

# 终端 2：配置好环境变量后启动 Carbon
go run ./cmd/carbon
```

## 构建 / 自托管

### 构建容器镜像

使用 [`Dockerfile`](Dockerfile) 构建标准 CPU 镜像（内置 FFmpeg 8.1.2 与冒烟检查 `carbon-smoke`）：

```bash
docker build --pull -t kirakira-carbon:local .
docker run --rm -e CARBON_SMOKE_DIR=/data/work kirakira-carbon:local carbon-smoke
```

使用 [`Dockerfile.gpu`](Dockerfile.gpu) 构建用于 GPU 集群的硬件编码镜像（默认启用 `av1_nvenc`、`CARBON_REQUIRE_NVENC=true` 与动态临时凭证模式）：

```bash
docker build -f Dockerfile.gpu -t kirakira-carbon:gpu .
```

### 发布镜像

推送 `v*.*.*` 标签后，GitHub Actions（[`release-image.yml`](.github/workflows/release-image.yml)）会自动构建两个 `linux/amd64` 镜像并推送到 GHCR：

| 镜像 | 标签 |
| --- | --- |
| CPU（`Dockerfile`） | `ghcr.io/kirakira-douga/kirakira-carbon:<版本>`、`:<主>.<次>`、`:latest` |
| GPU 集群（`Dockerfile.gpu`） | `ghcr.io/kirakira-douga/kirakira-carbon:<版本>-gpu`、`:<主>.<次>-gpu`、`:gpu` |

```bash
git tag v1.0.0 && git push origin v1.0.0
```

预发布标签（如 `v1.0.0-rc.1`）只推送精确版本，不更新 `latest` / `gpu`。也可在 Actions 页面手动运行并指定已有标签重新发布。

### GPU 集群运行说明

GPU 节点启动时注入 `ROSALES_BASE_URL`、`ROSALES_WORKER_TOKEN`、`R2_ENDPOINT_URL`、`R2_SOURCE_BUCKET`、`R2_DASH_BUCKET` 与 `CARBON_TIER` 等配置，由 Rosales 按任务队列调度节点启停并按租约下发临时存储凭证。详细配置与接口规范请参阅 [开发文档](docs/README.md)。

## License

[GNU Affero General Public License v3.0 only (AGPL-3.0)](LICENSE).
