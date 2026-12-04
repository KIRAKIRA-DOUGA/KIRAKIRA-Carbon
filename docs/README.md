# KIRAKIRA-Carbon 开发与集成文档

## 一、前言

KIRAKIRA-Carbon（下文简称 “Carbon”）是配合 KIRAKIRA-Rosales（下文简称 “Rosales”）使用的按需视频转码 Worker，运行在 Fly.io 临时 Machine 上。

* **Carbon** 从私有 Cloudflare R2 原片桶下载并校验原片，按领取任务的档位压制 `540p` / `720p` / `1080p` DASH 产物，上传至 R2 DASH 桶并向 Rosales 回报结果。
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

* 视频统一使用 `libsvtav1`（AV1，6 秒静态 DASH 分片）。仅基础档 `540p` 在源片有音轨时编码 `libopus` 音频。
* 以校正后的显示短边选档。有效的样本宽高比 `SAR=N:D` 必须满足 `N`、`D` 均大于 0，缺失或无效的 SAR 按 `1:1` 处理。显示宽度为编码宽度乘以 SAR，显示短边为显示宽度与高度的较小值，向下取整。
* 源显示短边达到本档目标时，输出短边为本档目标，最高档限制为 1080 像素。基础档在源短边低于目标时保留源尺寸。其他档位在低于本档目标时，若源短边达到下一档目标的 1.15 倍，也保留源尺寸，否则回报 `skipped`。
* 保留源尺寸时不放大，短边向下对齐至 8 的倍数。若对齐结果小于 8，则向下取偶数，最小为 2。横屏和竖屏均按短边缩放，长边按照源显示宽高比取偶数，输出统一使用 `1:1` SAR。MPD 中的 `width` 和 `height` 即实际显示尺寸。
* 输出帧率大于 32 fps 时采用高帧率峰值码率，其余使用常规峰值码率。输出短边低于本档目标时，峰值码率乘以 `(输出短边 / 本档目标短边)²` 并取最接近的整数 kbps，下限为 300 kbps。
* 产物输出为 `manifest-<tier>.mpd`、`init-<tier>-*.m4s` 与 `chunk-<tier>-*.m4s`，上传前校验所有引用的分片非空且路径合法。

| 档位 | 目标短边 | CRF | 常规 / 高帧率峰值码率（kbps） | Preset | 最大帧率 | 最大 QP |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `1080p` | 1080 | 30 | 4000 / 6000 | 6 | 60 | 48 |
| `720p` | 720 | 32 | 2000 / 3000 | 6 | 60 | 48 |
| `540p` | 540 | 33 | 1200 / 1500 | 6 | 30 | 50 |

| 源显示短边（像素） | `1080p` 输出短边 | `720p` 输出短边 | `540p` 输出短边 |
| --- | ---: | ---: | ---: |
| 2160、1440、1080 | 1080 | 720 | 540 |
| 1079 | 1072 | 720 | 540 |
| 960 | 960 | 720 | 540 |
| 828 | 824 | 720 | 540 |
| 827、800、720 | 跳过 | 720 | 540 |
| 650 | 跳过 | 648 | 540 |
| 621 | 跳过 | 616 | 540 |
| 620、600、540 | 跳过 | 跳过 | 540 |
| 400 | 跳过 | 跳过 | 400 |
| 180 | 跳过 | 跳过 | 176 |
| 6 | 跳过 | 跳过 | 6 |

档位名用作内部标识。前端播放器应读取每个视频 `Representation` 的 `width` 和 `height`，用 `min(width, height) + "P"` 生成画质标签。例如，`1080p` 档保留 1280×960 时显示 `960P`。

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
| `CARBON_MAX_JOBS` | 空（不限） | 单进程成功领取的任务数上限。空或 `0` 表示不限，正整数表示上限 |
| `CARBON_TIER` | 空（不限） | 限制 Worker 领取指定档位，由 Rosales 创建 Machine 时注入 |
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
  "tier": "540p",
  "sourceKey": "source/0123456789abcdef0123456789abcdef/upload-01/input",
  "sourceSize": 4839201,
  "sourceEtag": "\"e2fc714c4727ee9395f324cd2e7f331f\"",
  "leaseId": "lease-01",
  "leaseUntil": 1775000000000,
  "outputPrefix": "dash/0123456789abcdef0123456789abcdef/upload-01/540p/lease-01/"
}
```

* `jobId`、`assetId`、`leaseId` 仅允许 1–128 位 `[A-Za-z0-9_-]`。`tier` 为 `540p` / `720p` / `1080p`。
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
  "manifestKey": "dash/0123456789abcdef0123456789abcdef/upload-01/540p/lease-01/manifest-540p.mpd",
  "objectKeys": [
    "dash/0123456789abcdef0123456789abcdef/upload-01/540p/lease-01/init-540p-0.m4s",
    "dash/0123456789abcdef0123456789abcdef/upload-01/540p/lease-01/chunk-540p-0-1.m4s",
    "dash/0123456789abcdef0123456789abcdef/upload-01/540p/lease-01/manifest-540p.mpd"
  ]
}
```

* `720p` / `1080p` 的源显示短边低于下一档目标短边的 1.15 倍时，返回 `skipped`。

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

1. 基础档（新资源为 `540p`，历史资源为 `480p`）就绪后，Rosales 以该档清单为基础保留音频组与时间轴，按档位从高到低合并已就绪档位，保留各视频 `Representation` 的 `width` 和 `height`，并写入版本化主 MPD（`dash/<assetId>/<uploadId>/manifest-<revision>.mpd`）。高档位随后就绪时递增版本并推进发布指针。
2. 播放时，Rosales 通过 `/video/asset/:assetId/manifest` 将 `SegmentTemplate` 展开为 `SegmentList`，为每个初始化文件与媒体分片生成腾讯云 CDN Type D 签名 URL（`?sign=md5(key + encodedPath + t)&t=<十进制签发秒>`）。
3. 腾讯云 CDN 控制台需开启 **Type D 鉴权**（参数名 `sign` / `t`、十进制时间戳），且控制台配置的有效时长必须与 Rosales 的 `VIDEO_CDN_TTL_SECONDS`（默认 `3600`）一致。
4. CDN 通过 HTTPS 回源至 DASH 桶自定义域名时保留路径与 `Range` 请求头，并附加自定义回源头 `x-auth-origin`，由 Cloudflare WAF 在源站拦截未携带正确请求头的直连请求。

相关实现可对照 Rosales 仓库的 [VideoAssetService.ts](https://github.com/KIRAKIRA-DOUGA/KIRAKIRA-Rosales/blob/develop/src/service/VideoAssetService.ts) 与 [TencentCdnPlaybackService.ts](https://github.com/KIRAKIRA-DOUGA/KIRAKIRA-Rosales/blob/develop/src/service/TencentCdnPlaybackService.ts)。

## 五、构建与 Fly.io 部署

### 按需调度机制

* Rosales 配置 `FLY_APP_NAME`、`FLY_API_TOKEN`、`FLY_IMAGE_REF` 及可选的 `FLY_REGION`（默认 `sin`）后，后台调度器每 15 秒扫描待处理、退避到期或租约过期的任务。
* Rosales 以 Fly Machines API 实际查询到的实例数量为准，为有可领任务的档位创建临时 Machine。同一档位最多一台，并发上限通过 `FLY_MAX_MACHINES` 设为 1 到 3，默认为 3。
* 每台 Machine 使用 8 个共享 vCPU 和 4 GB 内存。Rosales 注入 `CARBON_TIER` 和 `CARBON_MAX_JOBS=1`，Worker 通过 `X-Carbon-Tier` 请求头指定领取档位。任务处理完成后 Worker 以退出码 `0` 结束，由 Fly 自动销毁（`auto_destroy = true`）。
* 未设置 `CARBON_MAX_JOBS`、留空或设为 `0` 时，Carbon 保持连续领取任务、复用同源原片缓存、队列为空后退出的行为。
* 25 GB 临时空间用于满足 8 GiB 原片 + 8 GiB 单档产物 + 2 GiB 余量与镜像开销。新建实例不使用持久 Volume；如曾创建过旧 Volume，移除挂载后请手动删除以免产生闲置存储费用。

### 部署与上线核对

1. 按 [README](../README.md#部署至-flyio) 在 Fly App 注入 R2 与 `ROSALES_WORKER_TOKEN` Secrets，构建并推送镜像。
2. 将推送得到的镜像地址写入 Rosales 的 `FLY_IMAGE_REF`，确认 Carbon 已使用新镜像后再由 Rosales 下发 `540p` 任务。若此前存在常驻试跑 Machine，确认队列清空后使用 `flyctl machine destroy <MACHINE_ID> --app kirakira-carbon` 清理。
3. 上线前建议核对以下核心链路：
   * 前端分片直传 `ETag` 校验与私有原片桶不可公网直连。
   * 单台 Machine 连续领取同源多档任务时复用缓存原片，且队列清空后自动销毁。
   * 单任务模式下每台 Machine 仅领取一个任务并正常退出，队列中其余任务仍可领取。
   * 失租、`SIGTERM` 与重试回报的幂等及清理行为正常。
   * `540p` 提前就绪可播放，高档完成后主 MPD 版本递增，并根据各 `Representation` 的尺寸显示画质标签。
   * 腾讯云 CDN Type D 签名与 `Range`（`206`）正常响应，过期/伪造签名与源站无 `x-auth-origin` 直连返回 `403`。

## 六、开源与安全

* 本项目采用 [GNU Affero General Public License v3.0 only（AGPL-3.0）](../LICENSE)。
* 如需报告问题或反馈建议，请在仓库创建 Issue，或前往 KIRAKIRA 官方 [Discord 频道](https://discord.gg/maveEWn6VP)。
