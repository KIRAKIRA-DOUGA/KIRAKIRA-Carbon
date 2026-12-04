# KIRAKIRA-Carbon

KIRAKIRA-Carbon，一个按需运行的视频转码 Worker（配合 KIRAKIRA-Rosales 与 Fly.io）。

[![Python](https://img.shields.io/badge/-Python%203.12-3776AB?style=flat-square&logo=python&logoColor=white)](https://www.python.org/)
[![FFmpeg](https://img.shields.io/badge/-FFmpeg%208.1-007808?style=flat-square&logo=ffmpeg&logoColor=white)](https://ffmpeg.org/)
[![Docker](https://img.shields.io/badge/-Docker-2496ED?style=flat-square&logo=docker&logoColor=white)](https://www.docker.com/)
[![Fly.io](https://img.shields.io/badge/-Fly.io-7B3FE4?style=flat-square&logo=fly.io&logoColor=white)](https://fly.io/)
[![Cloudflare R2](https://img.shields.io/badge/-Cloudflare%20R2-F6821F?style=flat-square&logo=cloudflare&logoColor=white)](https://developers.cloudflare.com/r2/)
[![License](https://img.shields.io/badge/LICENSE-AGPL--3.0-green?style=flat-square)](LICENSE)

## 工作流程

```mermaid
flowchart LR
    Browser["前端投稿"] -->|"分片直传原片"| R2Source["R2 原片桶 (source/)"]
    Rosales["KIRAKIRA-Rosales"] -->|"创建临时 Machine"| Fly["Fly.io Carbon Worker"]
    Fly -->|"If-Match 下载原片"| R2Source
    Fly -->|"claim / renew / result"| Rosales
    Fly -->|"上传分档 MPD 与分片"| R2Dash["R2 DASH 桶 (dash/)"]
    Rosales -->|"合并主 MPD 与签名"| CDN["腾讯云 CDN (Type D)"]
    CDN -->|"x-auth-origin 回源"| R2Dash
```

Carbon 按 `540p`、`720p`、`1080p` 档位处理视频，以校正 SAR 后的显示短边选择输出尺寸。短于档位目标时，符合条件的源保留原生分辨率并对齐短边。基础档 `540p` 在源片有音轨时输出音频。

Carbon 默认连续领取任务并复用同源原片缓存，队列清空后自动退出。Rosales 可为每档任务启动一台 Machine 并注入 `CARBON_MAX_JOBS=1`，使 Carbon 处理一个任务后正常退出。Fly 销毁退出的临时 Machine，Rosales 负责投稿审核、主 MPD 合成与播放签名。

## 文档

详细集成规范、接口字段、错误码及 CDN 配置，请参阅 [开发与集成文档](docs/README.md)。  
全部环境变量说明，请参阅 [环境变量模板](.env.example)。

## 开发与本地验收

### 1. 环境准备

需要 **Python 3.11 或更新版本**，以及在 `PATH` 中可用的 `ffprobe` 与包含 `libsvtav1`、`libopus` 的 `ffmpeg`。容器使用 Python 3.12。

```sh
python -m venv .venv
```

在项目根目录安装依赖：

* **Windows PowerShell**
  ```powershell
  .\.venv\Scripts\python.exe -m pip install -r requirements.txt
  ```
* **Linux / macOS**
  ```bash
  ./.venv/bin/python -m pip install -r requirements.txt
  ```

### 2. 设置环境变量

> [!IMPORTANT]
> 生产环境必须使用 HTTPS；仅本地验收可将 `CARBON_ALLOW_LOCAL_HTTP` 设为 `true`（只允许 `127.0.0.1` 或 `::1`）。
> 全部环境变量及默认值请参阅 [`.env.example`](.env.example)。

### 3. 运行本地验收

```powershell
# Windows PowerShell
.\.venv\Scripts\python.exe -m unittest -v tests.test_acceptance
```

```bash
# Linux / macOS
./.venv/bin/python -m unittest -v tests.test_acceptance
```

验收套件会自动启动环回 Job API 与 S3 模拟服务，使用真实 FFmpeg 验证 `540p` / `720p` / `1080p` 分档、原生分辨率保留、横竖屏缩放、SAR 校正与 6 秒 DASH 分片。套件还覆盖单任务退出、原片缓存复用、租约续租与失效中断、重试幂等、异常重启与临时目录清理。

如需单独联调，可手动启动内置模拟 Job API（`jobs.json` 中的 `outputPrefix` 以 `dash/` 开头、以 `/<tier>/` 结尾）：

```powershell
# 终端 1：启动模拟 Job API（故障注入参数可选）
python -m tests.mock_job_api jobs.json --port 8081 --lease-seconds 90 --fail-results-before-commit 1 --fail-results-after-commit 1

# 终端 2：指向本机服务并启动 worker
$env:ROSALES_BASE_URL = 'http://127.0.0.1:8081'
$env:ROSALES_WORKER_TOKEN = 'carbon-local-test-token'
$env:CARBON_ALLOW_LOCAL_HTTP = 'true'
$env:CARBON_WORK_DIR = "$PWD\.carbon-work"
python -m src
```

## 构建与部署

### 构建镜像

[`Dockerfile`](Dockerfile) 基于 `python:3.12.12-slim-bookworm` 与 `ffmpeg 8.1.2`，以非特权用户 `10001:10001` 运行，并在构建阶段自动执行编码器冒烟检查（`src.image_smoke`）。

```powershell
docker build --pull -t kirakira-carbon:local .
docker run --rm -e CARBON_SMOKE_DIR=/data/work kirakira-carbon:local python -m src.image_smoke
docker run --rm --mount "type=bind,source=$($PWD.Path)\tests,target=/app/tests,readonly" kirakira-carbon:local python -m unittest -v tests.test_acceptance
```

### 部署至 Fly.io

[`fly.toml`](fly.toml) 配置了新加坡区域（`sin`）、临时 `rootfs`（`persist_rootfs = "never"`）及 `restart.policy = "never"`。Rosales 通过 Fly Machines API 按档位创建临时实例，每台使用 8 个共享 vCPU 和 4 GB 内存，最多同时运行 3 台。Worker 仅主动外连 Rosales 与 R2，无需暴露公网端口。

```powershell
flyctl auth login
flyctl apps create kirakira-carbon

# 建议通过环境变量注入 Secrets，避免本地文件编码问题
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
> 推送镜像后，将输出的镜像引用填入 Rosales 的 `FLY_IMAGE_REF`，并确保在 Rosales 中配置 `FLY_APP_NAME`、`FLY_API_TOKEN` 与 `FLY_REGION`。更多调度、R2 与腾讯云 CDN 配置请参阅 [开发与集成文档](docs/README.md)。

## License

[GNU Affero General Public License v3.0 only (AGPL-3.0)](LICENSE).
