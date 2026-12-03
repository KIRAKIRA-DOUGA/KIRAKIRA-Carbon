# KIRAKIRA-Carbon 开发与集成文档

## 一、前言

KIRAKIRA-Carbon（下文简称 “Carbon”）是配合 KIRAKIRA-Rosales（下文简称 “Rosales”）使用的按需视频转码 Worker，运行在 Fly.io 临时 Machine 上。

* **Carbon 职责**：从私有 Cloudflare R2 原片桶下载并校验原片，依次压制 `480p` / `720p` / `1080p` 分档 DASH 产物，上传至 R2 DASH 桶并向 Rosales 回报结果。
* **Rosales 职责**：负责素材上传、任务持久化、Fly 临时 Machine 调度、主 MPD 渐进合并、投稿审核与腾讯云 CDN 播放签名。
* **图片与封面**：仍由腾讯云 COS 与 Cloudflare Images 负责，Carbon 不参与图片处理。

### 目录结构

```
◌
├ docs
│  └ README.md         - 开发与集成文档（本文档）
├ src
│  ├ __main__.py       - 进程入口与信号处理
│  ├ api.py            - Rosales 任务接口客户端与请求校验
│  ├ config.py         - 环境变量解析与安全约束
│  ├ image_smoke.py    - Docker 构建期编码器冒烟测试
│  ├ media.py          - FFmpeg / FFprobe 压制与 DASH 清单校验
│  ├ storage.py        - R2 原片条件下载与 DASH 产物上传
│  ├ worker.py         - 租约续租、单机原片缓存与主循环
│  └ workspace.py      - 工作目录锁与磁盘空间预算检查
├ tests
│  ├ mock_job_api.py   - 本地模拟 Rosales 任务接口
│  ├ mock_s3.py        - 本地模拟 R2 / S3 服务
│  └ test_acceptance.py - 端到端本地验收测试
├ .env.example         - 环境变量模板
├ Dockerfile           - 容器镜像构建配置
├ fly.toml             - Fly.io 临时 Machine 规格配置
└ requirements.txt     - Python 依赖清单
```

## 二、转码规则与运行限制

### 编码规则

编码参数与验证规则同步自 [Rosales `scripts/video/dash.py`](https://github.com/KIRAKIRA-DOUGA/KIRAKIRA-Rosales/blob/develop/scripts/video/dash.py)：

* 视频统一使用 `libsvtav1`（AV1，6 秒静态 DASH 分片）。
* `480p` 作为基础档：源片包含音轨时编码 `libopus` 音频；源短边不足 480 时按偶数短边向下回退。
* `720p`、`1080p`：仅编码视频轨；源短边不足目标分辨率时直接跳过并回报 `skipped`。
* 产物输出为 `manifest-<tier>.mpd`、`init-<tier>-*.m4s` 与 `chunk-<tier>-*.m4s`，上传前校验所有引用的分片非空且路径合法。

### 单机缓存与运行配置

每台 Machine 同时只处理一个任务，并在临时目录缓存一份通过大小与 ETag 校验的原片：

* 领取任务时优先请求同源的其余档位，命中缓存时日志输出 `download/cache_hit`，无需重复下载。
* 切换原片或进程退出时自动清理缓存；若任务因故障移交其他 Machine，新实例会重新下载原片。
* 压制过程中按 `CARBON_RENEW_SECONDS` 持续续租；收到 `SIGTERM` 或租约失效时立即终止 FFmpeg 并清理临时目录。

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `CARBON_WORK_DIR` | `/data/work` | 临时工作目录，各任务独立隔离并加锁 |
| `CARBON_MAX_SOURCE_BYTES` | `8589934592`（8 GiB） | 原片大小上限 |
| `CARBON_MAX_OUTPUT_BYTES` | `8589934592`（8 GiB） | 单档产物总大小上限 |
| `CARBON_MIN_FREE_BYTES` | `2147483648`（2 GiB） | 磁盘保留最小可用空间 |
| `CARBON_MAX_SOURCE_SECONDS` | `10800`（3 小时） | 原片时长上限 |
| `CARBON_MAX_JOB_SECONDS` | `21600`（6 小时） | 单任务处理总时长上限 |
| `CARBON_RENEW_SECONDS` | `20` | 租约续租间隔（秒） |
| `CARBON_HTTP_TIMEOUT_SECONDS` | `10` | Rosales 与 R2 单次请求超时（秒） |
| `CARBON_ALLOW_LOCAL_HTTP` | `false` | 仅本地验收设为 `true`，允许访问 `127.0.0.1` / `::1` 的 HTTP |

## 三、与 Rosales 的接口约定

所有接口均使用 `POST`、`Content-Type: application/json`，携带 `Authorization: Bearer <ROSALES_WORKER_TOKEN>`。生产环境强制使用 HTTPS 且禁止重定向，单次成功 JSON 响应上限为 16 KiB。

### 1. `POST /video/asset/carbon/jobs/claim`

首次请求体为 `{}`；本地已缓存原片时发送 `{"sourceKey": "source/..."}` 以优先领取同源任务。

* **返回 `204`**：队列为空，Carbon 立即以退出码 `0` 结束并由 Fly 自动销毁。
* **返回 `200`**：返回已加锁的任务与租约信息：

```json
{
  "jobId": "job-01",
  "assetId": "0123456789abcdef0123456789abcdef",
  "tier": "480p",
  "sourceKey": "source/0123456789abcdef0123456789abcdef/upload-01/input",
  "sourceSize": 4839201,
  "sourceEtag": "\"e2fc714c4727ee9395f324cd2e7f331f\"",
  "leaseId": "lease-01",
  "leaseUntil": 1775000000000,
  "outputPrefix": "dash/0123456789abcdef0123456789abcdef/upload-01/480p/lease-01/"
}
```

* `jobId`、`assetId`、`leaseId` 仅允许 1–128 位 `[A-Za-z0-9_-]`；`tier` 为 `480p` / `720p` / `1080p`。
* `sourceKey` 必须以 `source/` 开头（最多 1024 UTF-8 字节），禁止 `..`、`.`、反斜杠及控制字符。
* `outputPrefix` 必须以 `dash/` 开头、以 `<leaseId>/` 结尾（最多 900 字符），每次领取分配独立前缀。
* `leaseUntil` 为 Unix 毫秒时间戳；建议生产租期不低于 90 秒，为续租和网络抖动留出余量。

### 2. `POST /video/asset/carbon/jobs/renew`

请求体为 `{ "jobId": "job-01", "leaseId": "lease-01" }`。

* **返回 `200`**：`{ "leaseUntil": 1775000060000 }`，更新本地截止时间。
* **返回 `409`**：租约过期、被接管或任务已结束，Carbon 立即中止 FFmpeg 并清理临时目录。

### 3. `POST /video/asset/carbon/jobs/result`

> [!IMPORTANT]
> 请确保 Rosales 结果接口的请求体上限能够容纳长视频密钥列表：双轨 3 小时视频约有 3600 个媒体分片，完整 `objectKeys` 可能超过常规默认限制。

* **成功（`ready`）**：包含实测时长与本次租约写入的完整 R2 对象键（分档 MPD 置于最后）：

```json
{
  "jobId": "job-01",
  "leaseId": "lease-01",
  "status": "ready",
  "durationMs": 3600,
  "manifestKey": "dash/0123456789abcdef0123456789abcdef/upload-01/480p/lease-01/manifest-480p.mpd",
  "objectKeys": [
    "dash/0123456789abcdef0123456789abcdef/upload-01/480p/lease-01/init-480p-480p.m4s",
    "dash/0123456789abcdef0123456789abcdef/upload-01/480p/lease-01/chunk-480p-480p-1.m4s",
    "dash/0123456789abcdef0123456789abcdef/upload-01/480p/lease-01/manifest-480p.mpd"
  ]
}
```

* **跳过（`skipped`）**：仅 `720p` / `1080p` 在源短边不足时返回：

```json
{
  "jobId": "job-01",
  "leaseId": "lease-01",
  "status": "skipped",
  "reason": "source_resolution"
}
```

* **失败（`failed`）**：返回错误码与是否可重试标记，供 Rosales 决定退避重排或标记失败：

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
| `true` | `storage_unavailable`、`storage_access`、`disk_space`、`local_io`、`invalid_output` |
| `false` | `source_too_large`、`source_duration_limit`、`source_mismatch`、`source_not_found`、`invalid_video`、`job_timeout`、`output_too_large` |

### HTTP 状态码与重试约定

* **领取（`claim`）**：每次只请求一次，遇到错误直接以非零码退出，等待 Rosales 下一轮调度。
* **回报（`result`）**：遇到 `408`、`429`、`5xx` 或网络异常时，原样重放同一载荷最多 5 次（指数退避）；Rosales 需对已提交的相同租约重放返回 `204`，对过期或冲突租约返回 `409`。
* **配置或凭证异常**：收到 `400`、`401`、`403`、`404` 或重定向时立即退出。

## 四、R2 存储、主 MPD 与腾讯云 CDN

### 1. 双 R2 桶与权限隔离

| 桶角色 | 路径前缀 | 访问方式与凭证 |
| --- | --- | --- |
| 原片桶（私有） | `source/<assetId>/<uploadId>/input` | 关闭 `r2.dev` 与公网域名；前端用预签名分片直传，Carbon 用只读凭证通过 `If-Match` 下载并校验 `ContentLength` 与 `ETag` |
| DASH 桶 | `dash/<assetId>/<uploadId>/<tier>/<leaseId>/...` | Carbon 使用写入凭证上传分档产物；绑定独立 HTTPS 自定义域名供腾讯云 CDN 回源，开启 Range 与播放 CORS |

### 2. 主 MPD 合并与腾讯云 CDN Type D 鉴权

1. `480p` 就绪后，Rosales 以 `480p` 清单为基础保留音频组与时间轴，按 `1080p`、`720p`、`480p` 顺序合并已就绪档位并写入版本化主 MPD（`dash/<assetId>/<uploadId>/manifest-<revision>.mpd`）。高档位随后就绪时递增版本并推进发布指针。
2. 播放时，Rosales 通过 `/video/asset/:assetId/manifest` 将 `SegmentTemplate` 展开为 `SegmentList`，为每个初始化文件与媒体分片生成腾讯云 CDN Type D 签名 URL（`?sign=md5(key + encodedPath + t)&t=<十进制签发秒>`）。
3. 腾讯云 CDN 控制台需开启 **Type D 鉴权**（参数名 `sign` / `t`、十进制时间戳），且控制台配置的有效时长必须与 Rosales 的 `VIDEO_CDN_TTL_SECONDS`（默认 `3600`）一致。
4. CDN 通过 HTTPS 回源至 DASH 桶自定义域名时保留路径与 `Range` 请求头，并附加自定义回源头 `x-auth-origin`，由 Cloudflare WAF 在源站拦截未携带正确请求头的直连请求。

相关实现可对照 Rosales 仓库的 [VideoAssetService.ts](https://github.com/KIRAKIRA-DOUGA/KIRAKIRA-Rosales/blob/develop/src/service/VideoAssetService.ts) 与 [TencentCdnPlaybackService.ts](https://github.com/KIRAKIRA-DOUGA/KIRAKIRA-Rosales/blob/develop/src/service/TencentCdnPlaybackService.ts)。

## 五、构建与 Fly.io 部署

### 按需调度机制

* Rosales 配置 `FLY_APP_NAME`、`FLY_API_TOKEN`、`FLY_IMAGE_REF` 及可选的 `FLY_REGION`（默认 `sin`）后，后台调度器每 15 秒扫描待处理、退避到期或租约过期的任务。
* 发现可领任务且不存在 `carbon-transcode` 实例时，通过 Fly Machines API 创建临时 Machine（`shared-cpu-2x`、4 GB 内存、25 GB 临时 `rootfs`、`auto_destroy = true`）。
* 25 GB 临时空间用于满足 8 GiB 原片 + 8 GiB 单档产物 + 2 GiB 余量与镜像开销。新建实例不使用持久 Volume；如曾创建过旧 Volume，移除挂载后请手动删除以免产生闲置存储费用。

### 部署与上线核对

1. 按 [README](../README.md#部署至-flyio) 在 Fly App 注入 R2 与 `ROSALES_WORKER_TOKEN` Secrets，构建并推送镜像。
2. 将推送得到的镜像地址写入 Rosales 的 `FLY_IMAGE_REF`。若此前存在常驻试跑 Machine，确认队列清空后使用 `flyctl machine destroy <MACHINE_ID> --app kirakira-carbon` 清理。
3. 上线前建议核对以下核心链路：
   * 前端分片直传 `ETag` 校验与私有原片桶不可公网直连。
   * 单台 Machine 连续领取同源多档任务时复用缓存原片，且队列清空后自动销毁。
   * 失租、`SIGTERM` 与重试回报的幂等及清理行为正常。
   * `480p` 提前就绪可播放，高档完成后主 MPD 版本递增。
   * 腾讯云 CDN Type D 签名与 `Range`（`206`）正常响应，过期/伪造签名与源站无 `x-auth-origin` 直连返回 `403`。

## 六、开源与安全

* 本项目采用 [GNU Affero General Public License v3.0 only（AGPL-3.0）](../LICENSE)。
* 如需报告问题或反馈建议，请在仓库创建 Issue，或前往 KIRAKIRA 官方 [Discord 频道](https://discord.gg/maveEWn6VP)。
