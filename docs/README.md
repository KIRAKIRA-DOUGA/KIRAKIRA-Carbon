# KIRAKIRA-Carbon 开发文档

## 一、前言

KIRAKIRA-Carbon（下文简称 “Carbon”）是配合 KIRAKIRA-Rosales（下文简称 “Rosales”）使用的按需视频压制服务，运行在 GPU 集群（NVIDIA GPU 节点）或标准容器节点上。

各组件职责划分如下：

* **Carbon**：从私有原片桶下载原片，按任务档位（`540p` / `720p` / `1080p`）压制单文件 DASH 产物并上传至 DASH 桶，同时向 Rosales 续租、申请临时存储凭证与回报结果。
* **Rosales**：负责分片上传签名、任务队列持久化、按需调度 GPU 压制节点、签发临时存储凭证、合并主 MPD、投稿审核与播放签名。
* **图片与封面**：继续由原有图片/对象存储服务负责，Carbon 不参与图片处理。

### 目录结构

```
◌
├ cmd
│  ├ carbon            - 压制服务入口与信号处理
│  ├ carbon-smoke      - Docker 构建期编码器冒烟检查
│  └ mock-job-api      - 本地命令行模拟 Job API
├ docs
│  └ README.md         - 开发与集成文档（本文档）
├ internal
│  ├ api               - Rosales 任务接口客户端与响应校验
│  ├ config            - 环境变量解析与安全校验
│  ├ media             - FFmpeg / FFprobe 压制与单文件 DASH 校验
│  ├ worker            - 存储传输、租约续租、原片缓存、磁盘预算与主循环
│  ├ testsupport       - 内存版 Job API 与 S3 模拟服务
│  └ acceptance        - 端到端本地验收测试
├ scripts              - GPU 节点入口脚本、NVENC 自检与运维辅助脚本
├ .env.example         - 环境变量模板
├ Dockerfile           - 标准 CPU 镜像构建配置
├ Dockerfile.gpu       - GPU 集群硬件编码镜像构建配置
└ go.mod / go.sum      - Go 模块与依赖锁定
```

## 二、安装与本地运行

### 1. 环境要求

* **Go 1.27+**
* `PATH` 中可用的 `ffprobe` 与支持 `libsvtav1`、`libopus` 的 `ffmpeg`（GPU 集群另需支持 `av1_nvenc` 与兼容的 NVIDIA 驱动）

### 2. 环境变量

> [!IMPORTANT]
> 生产环境必须使用 HTTPS 且禁止重定向；仅本地联调可将 `CARBON_ALLOW_LOCAL_HTTP` 设为 `true`（仅放行 `127.0.0.1` 或 `::1`）。
> 完整模板见 [`.env.example`](../.env.example)。

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `ROSALES_BASE_URL` | 必填 | Rosales 任务接口根地址 |
| `ROSALES_WORKER_TOKEN` | 必填 | 服务间 Bearer 鉴权密钥 |
| `R2_ENDPOINT_URL` | 处理 R2 任务时必填 | R2 API 端点 |
| `R2_SOURCE_BUCKET` | 处理 R2 任务时必填 | 私有原片桶名称（不可与 DASH 桶相同） |
| `R2_DASH_BUCKET` | 处理 R2 任务时必填 | DASH 产物桶名称 |
| `CARBON_R2_CREDENTIALS` | `static` | `static` 使用下方长期 R2 密钥；`rosales` 每个租约向 Rosales 申请 R2 或 COS 短期凭证，此时下方四个长期密钥必须留空 |
| `R2_SOURCE_ACCESS_KEY_ID` / `R2_SOURCE_SECRET_ACCESS_KEY` | `static` 必填 | 原片桶只读凭证 |
| `R2_PLAYBACK_ACCESS_KEY_ID` / `R2_PLAYBACK_SECRET_ACCESS_KEY` | `static` 必填 | DASH 桶写入凭证 |
| `CARBON_COS_ENDPOINT_TEMPLATE` | `https://cos.{region}.myqcloud.com` | COS 区域端点，`{region}` 来自租约凭证。本地测试可用 `CARBON_ALLOW_LOCAL_HTTP=true` 配合回环 HTTP 地址 |
| `CARBON_VIDEO_ENCODER` | `libsvtav1` | 视频编码器：`libsvtav1`（CPU）或 `av1_nvenc`（NVIDIA RTX 40 / 50 系硬件 AV1） |
| `CARBON_NVENC_PROFILE` | `balanced` | `av1_nvenc` 参数档：`fast` / `balanced` / `quality` |
| `CARBON_REQUIRE_NVENC` | `false` | `true` 时只允许 `av1_nvenc`，启动后实测 2 秒硬件编码，失败以退出码 `3` 退出，不回退 CPU |
| `CARBON_SKIP_STARTUP_PROBE` | `false` | GPU 入口脚本通过启动自检后设为 `true`，跳过 Go 侧探测 |
| `CARBON_NODE_REJECT_URL` | 空 | 可选，NVENC 自检失败或下载过慢时请求的节点本地元数据地址，让集群把实例迁移到其他节点 |
| `CARBON_MIN_DOWNLOAD_BYTES_PER_SECOND` | 空（不检查） | 原片下载最低平均速度（字节/秒）；下载满宽限期后仍低于该值，回报可重试的 `slow_network`、请求换节点并以退出码 `4` 退出 |
| `CARBON_DOWNLOAD_GRACE_SECONDS` | `60` | 开始判断下载速度前的宽限时间（秒） |
| `CARBON_WORK_DIR` | `/data/work` | 临时工作目录，启动时加锁隔离 |
| `CARBON_MAX_SOURCE_BYTES` | `8589934592`（8 GiB） | 原片大小上限 |
| `CARBON_MAX_OUTPUT_BYTES` | `8589934592`（8 GiB） | 单档产物总大小上限 |
| `CARBON_MIN_FREE_BYTES` | `2147483648`（2 GiB） | 工作盘保留最小可用空间 |
| `CARBON_MAX_SOURCE_SECONDS` | `10800`（3 小时） | 原片时长上限 |
| `CARBON_MAX_JOB_SECONDS` | `21600`（6 小时） | 单任务处理超时上限 |
| `CARBON_MAX_JOBS` | 空（不限） | 单进程最多领取的任务数，空或 `0` 表示不限 |
| `CARBON_TIER` | 空（不限） | 领取指定档位，支持逗号分隔的 `540p`、`720p`、`1080p` |
| `CARBON_IDLE_POLL_SECONDS` | `0` | 空队列等待间隔（秒），`0` 表示退出，GPU 部署设为 `5` |
| `CARBON_RENEW_SECONDS` | `20` | 租约续租间隔（秒） |
| `CARBON_HTTP_TIMEOUT_SECONDS` | `10` | Rosales 与存储单次请求超时（秒） |
| `CARBON_ALLOW_LOCAL_HTTP` | `false` | 是否允许访问 `127.0.0.1` / `::1` 的 HTTP 服务 |

### 3. 本地测试与调试

运行完整单元测试与验收套件（自动构建 `./cmd/carbon` 并拉起环回模拟服务）：

```bash
go test ./... -timeout 30m
```

如需手动联调，先启动模拟 Job API（`jobs.json` 中的 `outputPrefix` 须以 `dash/` 开头、以 `/<leaseId>/` 结尾），再运行服务：

```powershell
# 终端 1
go run ./cmd/mock-job-api -port 8081 -lease-seconds 90 -fail-results-before-commit 1 -fail-results-after-commit 1 jobs.json

# 终端 2
$env:ROSALES_BASE_URL="http://127.0.0.1:8081"
$env:ROSALES_WORKER_TOKEN="carbon-local-test-token"
$env:CARBON_ALLOW_LOCAL_HTTP="true"
$env:CARBON_WORK_DIR="$PWD\.carbon-work"
go run ./cmd/carbon
```

## 三、转码规则与运行机制

### 1. 编码与分档规则

* **编码格式**：视频统一输出 AV1（10 bit 4:2:0，6 秒关键帧与 DASH 分片）。GPU 集群使用 `av1_nvenc`（`p010le`，强制关键帧为 IDR），CPU 环境使用 `libsvtav1`（`yuv420p10le`）；两者生成的 MPD 均为 `av01`，下游合并与播放链路一致。仅基础档 `540p` 在源片有音轨时压制 `libopus`（48 kHz）。
* **NVENC 参数**：集中定义在 [`internal/media/encoder.go`](../internal/media/encoder.go)。使用 `av1_nvenc -tune hq -rc vbr -b:v 0`，沿用下表的峰值码率与帧率上限，VBV 设为 2 倍峰值码率并开启 spatial AQ 与 32 帧 lookahead。基准 CQ 为 `1080p` 30 / `720p` 32 / `540p` 33，档位偏移分别为 `fast`（`p4`，+2）、`balanced`（`p5`，0）、`quality`（`p6`，−2）。启用 `-multipass qres`（首遍四分之一分辨率的两遍码控）。
* **GPU 解码与缩放**：使用 `av1_nvenc` 时，H.264 / HEVC / VP9 / AV1 / VP8 / MPEG-2 的 4:2:0（8 / 10 bit）源片走 NVDEC 硬件解码，并在显存内用 `scale_cuda`（lanczos，输出 `p010le`）缩放后直接送入 NVENC，不经过 CPU 拷贝；SAR 校正、偶数尺寸与帧率上限与 CPU 路径完全一致。其他源（4:2:2 / 4:4:4、ProRes、MPEG-4 等）继续使用 CPU 解码与缩放；硬件解码失败时自动用 CPU 解码重试一次。
* **尺寸计算**：先用有效 SAR（`N:D`，缺失或无效按 `1:1`）算出显示宽度，取显示短边：
  * 源短边 ≥ 档位目标：缩放到档位目标（最高 `1080`）。
  * 源短边 < 档位目标：`540p` 直接保留源尺寸；`720p` / `1080p` 仅当 `源短边 ≥ 下一档目标 × 1.15` 时保留源尺寸，否则回报 `skipped`。
  * 保留源尺寸时不放大，短边向下对齐至 8 的倍数（小于 8 时按偶数对齐，最小为 2），长边按显示比例取偶数，输出统一为 `1:1` SAR。
* **码率限制**：输出帧率大于 32 fps 时取高帧率峰值码率；缩减输出尺寸时按 `(输出短边 / 档位目标)²` 等比缩减峰值码率（四舍五入至整数 kbps，最低 `300 kbps`）。
* **前端标签**：档位名仅作内部标识，前端应读取 MPD 中视频 `Representation` 的 `width`、`height`，按 `min(width, height) + "P"` 显示画质标签（如 `1280×960` 显示为 `960P`）。

| 档位 | 目标短边 | CRF | 常规 / 高帧率峰值码率（kbps） | Preset | 最大帧率 | 最大 QP |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `1080p` | 1080 | 30 | 4000 / 6000 | 6 | 60 | 48 |
| `720p` | 720 | 32 | 2000 / 3000 | 6 | 60 | 48 |
| `540p` | 540 | 33 | 1200 / 1500 | 6 | 29.97（`30000/1001`） | 50 |

<details>
<summary>常见分辨率选档示例</summary>

| 源显示短边（像素） | `1080p` 输出短边 | `720p` 输出短边 | `540p` 输出短边 |
| --- | ---: | ---: | ---: |
| 2160 / 1440 / 1080 | 1080 | 720 | 540 |
| 1079 | 1072 | 720 | 540 |
| 960 | 960 | 720 | 540 |
| 828 | 824 | 720 | 540 |
| 827 / 800 / 720 | 跳过 | 720 | 540 |
| 650 | 跳过 | 648 | 540 |
| 621 | 跳过 | 616 | 540 |
| 620 / 600 / 540 | 跳过 | 跳过 | 540 |
| 400 | 跳过 | 跳过 | 400 |
| 180 | 跳过 | 跳过 | 176 |
| 6 | 跳过 | 跳过 | 6 |

</details>

### 2. 单文件 DASH 输出

* 每档不切零散 `.m4s` 文件，每个轨道只生成一个 fragmented MP4（视频 `media-<tier>-0.mp4`、音频 `media-<tier>-1.mp4`）和一份 `manifest-<tier>.mpd`。
* MPD 通过相对 `BaseURL` 指向媒体文件，并用 `SegmentList`（`Initialization@range` + `SegmentURL@mediaRange`）标注 6 秒分片字节范围，播放器通过 HTTP `Range` 请求（返回 `206`）按需读取。
* 上传前会校验：文件名合法、初始化范围从 0 开始、各分段首尾相连覆盖整个文件且均以 `moof` box 开头。

### 3. 单机缓存与租约管理

* 每个节点实例串行处理任务，并在工作目录缓存当前原片（下载时以 `If-Match` 校验 `ETag` 与文件大小）。
* 领取下一任务时携带当前缓存的 `sourceKey`。Rosales 优先分配允许的 `540p`，其余档位优先分配同源任务，以复用原片缓存（日志记录 `download/cache_hit`）。切换原片或退出时清理缓存。
* 压制与上传期间按 `CARBON_RENEW_SECONDS` 定期续租。收到 `SIGTERM` 或租约失效时终止 FFmpeg 并清理临时目录，收到 `SIGTERM` 时尝试释放租约。
* 小于 64 MiB 的产物直接上传，64 MiB 至 8 GiB 的产物按 64 MiB 分片上传。每片上传前检查短期凭证，剩余有效期不足 10 分钟时更新。分片上传失败或租约失效时尝试中止该上传会话。

## 四、Rosales 任务接口

所有接口均使用 `POST`、`Content-Type: application/json`，携带请求头 `Authorization: Bearer <ROSALES_WORKER_TOKEN>`。生产环境强制 HTTPS 且禁止重定向，单次成功响应上限为 `16 KiB`。

### 1. `POST /video/asset/carbon/jobs/claim`

请求体默认是 `{}`。本地有缓存原片时加上 `"sourceKey": "source/..."`。凭证模式为 `rosales` 时加上 `"cos": true`，允许 Rosales 分配 COS 任务。若配置了 `CARBON_TIER`，会附加请求头 `X-Carbon-Tier`。

* **`204`**：无可用任务。`CARBON_IDLE_POLL_SECONDS` 为 `0` 时正常退出，否则等待相应秒数后再领取。
* **`200`**：返回任务与租约信息：

```json
{
  "jobId": "job-01",
  "assetId": "0123456789abcdef0123456789abcdef",
  "tier": "540p",
  "sourceKey": "source/0123456789abcdef0123456789abcdef/upload-01/input",
  "sourceSize": 4839201,
  "sourceEtag": "\"e2fc714c4727ee9395f324cd2e7f331f\"",
  "leaseId": "lease-01",
  "leaseUntil": 1775000000000,
  "outputPrefix": "dash/0123456789abcdef0123456789abcdef/upload-01/540p/lease-01/"
}
```

字段约束：
* `jobId`、`assetId`、`leaseId`：1–128 位 `[A-Za-z0-9_-]`；`tier` 为 `540p` / `720p` / `1080p`。
* `sourceKey`：须以 `source/` 开头（最多 1024 字节），禁止 `.`、`..`、反斜杠与控制字符。
* `outputPrefix`：须以 `dash/` 开头、`<leaseId>/` 结尾（最多 900 字符），每次领取隔离。
* `leaseUntil`：Unix 毫秒时间戳，建议生产租期不低于 90 秒。

### 2. `POST /video/asset/carbon/jobs/renew`

请求体为 `{ "jobId": "job-01", "leaseId": "lease-01" }`。

* **`200`**：返回 `{ "leaseUntil": 1775000060000 }`，刷新本地租约截止时间。
* **`409`**：任务已取消或租约已失效。Carbon 终止当前 FFmpeg、清理当前任务的临时产物，按工作模式继续领任务。此响应不会触发 GPU 节点释放。
* **`404`、`410` 和其他不可重试的 `4xx`**：Carbon 以非零状态退出，不会释放租约。Rosales 必须用 `409` 表示任务取消或租约失效。

### 3. `POST /video/asset/carbon/jobs/result`

* **成功（`ready`）**，包含实测时长与上传对象键（MPD 固定排在最后）：

```json
{
  "jobId": "job-01",
  "leaseId": "lease-01",
  "status": "ready",
  "durationMs": 3600,
  "manifestKey": "dash/0123456789abcdef0123456789abcdef/upload-01/540p/lease-01/manifest-540p.mpd",
  "objectKeys": [
    "dash/0123456789abcdef0123456789abcdef/upload-01/540p/lease-01/media-540p-0.mp4",
    "dash/0123456789abcdef0123456789abcdef/upload-01/540p/lease-01/media-540p-1.mp4",
    "dash/0123456789abcdef0123456789abcdef/upload-01/540p/lease-01/manifest-540p.mpd"
  ]
}
```

* **跳过（`skipped`）**，高档位源短边不满足条件时返回：

```json
{
  "jobId": "job-01",
  "leaseId": "lease-01",
  "status": "skipped",
  "reason": "source_resolution"
}
```

* **失败（`failed`）**，返回错误码及是否可重试：

```json
{
  "jobId": "job-01",
  "leaseId": "lease-01",
  "status": "failed",
  "error": { "code": "invalid_video", "retryable": false }
}
```

| `retryable` | 错误码 |
| --- | --- |
| `true` | `storage_unavailable`、`storage_access`、`slow_network`、`encoder_unavailable`、`disk_space`、`local_io`、`invalid_output` |
| `false` | `source_too_large`、`source_duration_limit`、`source_mismatch`、`source_not_found`、`invalid_video`、`job_timeout`、`output_too_large`、`storage_access`（同一租约的存储服务、桶或区域发生变化） |

### 4. `POST /video/asset/carbon/jobs/credentials`（`CARBON_R2_CREDENTIALS=rosales`）

请求体为 `{ "jobId": "job-01", "leaseId": "lease-01" }`，在下载原片前与上传产物前各请求一次。

* **`200`**：返回两组作用域受限的短期凭证（有效期 1 小时）。`source` 仅允许读取当前 `sourceKey`，`output` 仅允许写入当前 `outputPrefix`。每组含 `accessKeyId`、`secretAccessKey`、`sessionToken`、`expiresAt`（Unix 毫秒）。
* R2 响应可省略 `storageProvider`，也可返回 `"storageProvider": "r2"`。COS 响应返回 `"storageProvider": "cos"`、`bucket`（含 APPID 后缀）和 `region`。同一租约内凭证刷新必须保留存储服务、桶和区域。
* **`409`**：租约已失效，中止当前任务。
* 凭证不会写入日志；过期或越权返回 `403` 时，回报可重试的 `storage_access`。

### 5. `POST /video/asset/carbon/jobs/release`

收到 `SIGTERM` 时，Carbon 在 5 秒内尝试发送 `{ "jobId": "job-01", "leaseId": "lease-01" }`。

* **`204`**：任务重新入队，释放的租约不计为一次尝试。
* **`409`**：服务端已结束或替换此租约。

### 错误与重试约定

* `claim` 失败直接以非零退出码退出，等待下一轮调度。
* `result` 遇 `408`、`429`、`5xx` 或网络错误时，指数退避重放同一载荷最多 5 次；Rosales 需对同一租约的重复回报返回 `204`，对过期租约返回 `409`。
* 遇 `400`、`401`、`403`、`404` 或重定向时立即退出。

## 五、对象存储与 CDN 集成

### 1. R2 双桶与 COS 单桶

| 桶 | 路径前缀 | 访问方式 |
| --- | --- | --- |
| 原片桶（私有） | `source/<assetId>/<uploadId>/input` | 关闭公网访问；前端通过预签名分片直传，Carbon 使用只读凭证校验 `If-Match` 下载 |
| DASH 桶 | `dash/<assetId>/<uploadId>/<tier>/<leaseId>/...` | Carbon 使用写入凭证上传；绑定 HTTPS 自定义域名供 CDN 回源，开启 `Range` 与播放 CORS |

COS 的 `source/` 和 `dash/` 前缀在同一个私有桶中，用两组短期凭证隔离读写权限。Carbon 以虚拟主机地址 `https://<bucket>.cos.<region>.myqcloud.com` 访问该桶。

处理 COS 任务的节点必须使用 `CARBON_R2_CREDENTIALS=rosales`。为 Carbon 设置 `VIDEO_UPLOAD_STORAGE_PROVIDER=cos` 或自定义 `CARBON_COS_ENDPOINT_TEMPLATE` 时，`static` 模式会在启动时退出。只处理 COS 的部署可以省略 R2 端点与桶配置。迁移期间仍需处理 R2 任务的节点应保留全部三项配置，直到待处理的 R2 任务清空。

### 2. 主 MPD 合并与鉴权

1. 基础档（新投稿 `540p`，历史素材 `480p`）就绪后，Rosales 以其为基础按档位从高到低合并已就绪档位，生成版本化主 MPD（`dash/<assetId>/<uploadId>/manifest-<revision>.mpd`）。
2. 合并时将各档 `BaseURL` 改写为相对主 MPD 的路径（`<tier>/<leaseId>/media-<tier>-*.mp4`），原样保留字节范围。
3. 播放接口 `/video/asset/:assetId/manifest` 为每个媒体文件 `BaseURL` 生成 CDN **Type D** 签名 URL（`?sign=md5(key + encodedPath + t)&t=<十进制签发秒>`），CDN 控制台有效时长须与 Rosales 的 `VIDEO_CDN_TTL_SECONDS`（默认 `14400`）一致。
4. CDN 回源 DASH 桶时保留 `Range` 头并附加自定义请求头 `x-auth-origin`，源站拦截未携带该请求头的直连请求。

具体实现参阅 Rosales 仓库：[VideoAssetService.ts](https://github.com/KIRAKIRA-DOUGA/KIRAKIRA-Rosales/blob/develop/src/service/VideoAssetService.ts) 与 [TencentCdnPlaybackService.ts](https://github.com/KIRAKIRA-DOUGA/KIRAKIRA-Rosales/blob/develop/src/service/TencentCdnPlaybackService.ts)。

## 六、GPU 集群部署与运行

### 运行模型

* GPU 集群使用单个容器组 `kirakira-carbon`（Rosales 的 `CARBON_CLUSTER_GROUP`），不设置 `CARBON_TIER`，同一节点按队列顺序领取 `540p`、`720p`、`1080p` 全部档位，避免某一档分配不到节点时其他档位也无法压制。该组设置 `CARBON_IDLE_POLL_SECONDS=5`、`CARBON_VIDEO_ENCODER=av1_nvenc`、`CARBON_REQUIRE_NVENC=true` 与 `CARBON_R2_CREDENTIALS=rosales`。
* 容器镜像使用支持运行时加载宿主机 NVIDIA 驱动的 glibc FFmpeg 8.1 构建（见 [`Dockerfile.gpu`](../Dockerfile.gpu)），以非 root 用户 `10001` 运行，工作目录为 `/data/work`。
* **硬件编码自检**。入口脚本调用 `check-nvenc.sh` 检查 `nvidia-smi`，用 `p5` 做 2 秒 `av1_nvenc` 编码。失败时以退出码 `3` 退出，通过后跳过 Go 侧探测。该自检固定使用 `p5`，实际压制使用 `CARBON_NVENC_PROFILE`。
* **按需启停与抢占**。没有可领取任务或有效租约时，Rosales 停止相应的 GPU 容器组。收到 `SIGTERM` 时 Carbon 中止 FFmpeg、清理临时目录并尝试释放租约。释放失败时由 Rosales 在租约到期后处理。

### 构建与上线核对

```bash
# 标准 CPU 镜像
docker build -t <registry>/kirakira-carbon:latest .

# GPU 集群硬件编码镜像
docker build -f Dockerfile.gpu -t <registry>/kirakira-carbon:gpu .
```

上线前建议核对以下链路：

1. 私有原片桶不可公网直连，分片直传暴露 `ETag`；使用 `CARBON_R2_CREDENTIALS=rosales` 时节点不持有长期存储密钥。
2. GPU 节点启动自检通过且实际压制走 `av1_nvenc`；异常节点返回退出码 `3` 而不回退 CPU。
3. 收到 `SIGTERM` 或租约失效时临时目录能立即清理，旧租约提交被 `409` 拒绝。
4. `540p` 提前就绪可播、高档完成后主 MPD 版本递增，前端按 `min(width, height) + "P"` 显示画质标签。
5. CDN Type D 签名与 `Range`（`206`）响应正常，伪造签名与无 `x-auth-origin` 直连源站返回 `403`。

## 七、开源与安全

* 本项目采用 [GNU Affero General Public License v3.0 only（AGPL-3.0）](../LICENSE)。
* 一般问题请创建 Issue，涉及隐私或报告安全问题请前往 [Discord 频道](https://discord.gg/maveEWn6VP)。
