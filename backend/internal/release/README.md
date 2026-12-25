# O4 第一部分：版本目录与面板切换任务

- 基准/最低版本为 `0.72.1`，和 O2 的 `Resolve(ctx, version, os, arch)` 兼容。低版本只供辨识，不能安装；新版本标记为 `untested`，创建任务需显式确认。预发布排在正式版之后，不作为默认推荐。每台设备的实际运行版本仍以实例接口为准。缓存只公开 O2 下载器目前可用且有官方校验值的 Linux 平台。
- 每次发现最近 20 个发布，若基准版不在其中且未缓存则单独查一次。已经缓存但滑出窗口的版本保留。启动及每六小时尝试刷新；失败后退避，手动刷新与定时刷新互斥。ETag 和 Last-Modified 只在完整、可用的数据提交后更新。断网、限流和异常数据都不清空缓存。`GET /frp-releases` 的 JSON 契约不变；响应头 `X-Frp-Release-Status` 为 `empty` / `fresh` / `rate_limited` / `unavailable` / `invalid_response`，`X-Frp-Release-Last-Success` 记录上次成功时间。手动失败返回契约规定的 `502 upstream_unavailable`；限流与退避带 `Retry-After`，请继续读 GET 缓存。首次联网前没有可用的校验值时不提供未校验下载。
- 面板只对官方 GitHub API 和官方校验文件发请求，允许官方发布资产 CDN 重定向；不传令牌，不访问自定义镜像。已有契约的 `frp_download_mirror`（可选 HTTP(S) 前缀）只改变交给 agent 的下载地址，不改变文件名和官方 SHA-256。
- 升级通过 `UpgradeEnqueuer` 事务接口登记持久 `instance.upgrade`，不走一次性调用；任务项与命令 ID 在同一事务提交。每节点逐个处理实例，不同节点不互相等待。面板重启后用已登记的命令 ID 对账，不重复 enqueue；仅接收来自已关联命令与节点的进度，并以网关落库的结果为终态依据。`upgrade.changed` 包含 `job_id`、`instance_id`、`status`，其中子项终态为 `succeeded`、`failed`、`rolled_back`；`UpgradeOutcomes` 供告警读取持久的任务终态。总线发送不保证送达。任务运行快照不随实例删除，后台对账处理完成前会保留对应命令，使网关的定期清理不会抢先清除结果。
- 第一部分只用假命令实现验证面板编排；主线未装配实际切换时，创建升级接口不启用。O2 已准备返回命令 ID 的接口，但实际 `instance.upgrade` 入队（包括分配修订与序号）、agent 替换、健康检查、失败恢复及屏障的完整联调留给 O1/O2 合并后的第二部分。升级、配置合并与发包次序由实例和节点模块依协议实现，本模块不会另行发包或绕过屏障。

## 官方素材手工核对

使用 `gh release view v0.72.1 --repo fatedier/frp` 核对发布附件名称，再用 `gh release download v0.72.1 --repo fatedier/frp --pattern frp_sha256_checksums.txt --output -` 读取官方校验清单，确认以下附件与校验行匹配（未下载或执行二进制）：

| 官方附件 | SHA-256 |
| --- | --- |
| `frp_0.72.1_linux_amd64.tar.gz` | `2cd1ea94ad059d457d52a74a5346fa7807ed196187405e834f5547df20ee4394` |
| `frp_0.72.1_linux_arm64.tar.gz` | `3e871c34999cc25a20078fe3ccd3e58c6bdd339abe7a07320c5431cb08f0ce2d` |
