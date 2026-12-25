# O4 第一部分：版本目录与面板切换任务

## 版本目录和校验值

- 最低/基准版本为 `0.72.1`；更旧的版本只供辨识。其他未测试版本和预发布需要显式确认，列表优先显示正式版。设备的当前版本以实例接口为准。
- 启动及每六小时尝试刷新，最新窗口为 20 个发布；基准版若不在窗口则先单独查询。GitHub API 与校验清单都限大小和超时，不使用令牌，HTTPS 重定向仅限官方附件 CDN。面板遵循管理员配置的 `HTTPS_PROXY`，不会访问 `frp_download_mirror`；后者仅影响发给 agent 的下载 URL。
- `GET /frp-releases` 与成功的手动刷新返回 `cache_status`（`empty` / `fresh` / `stale`）、`last_success_at`、`error_reason`。任一发布附件异常时，仍保存其他有效版本；片段刷新不更新校验器。整个上游不可用时，手动刷新返回 `502 upstream_unavailable`，请继续读取 GET 中的旧缓存。失败退避从一分钟递增至一小时，尊重 GitHub 指定的等待时间，浏览器断开不会清除冷却。
- 同版同平台的 SHA-256 不覆盖。官方清单或附件摘要改变时永久隔离该版本（不会因上游随后改回而自动解除），保留旧值并记录 `release.checksum_changed` 审计与内部事件；管理员应先核实官方情况，而不是绕过隔离。GitHub 提供的附件摘要还须与清单相符。基准版本的可信值来自 `frpbin.Baseline`（注入 `release.Deps.Baseline`，不复制 O2 常量）；它在冷启动或断网时仍可使用，检测到校验值改变则同样拒绝安装。在 O2 合入、注入函数前，未隔离基准版返回 501，让 O2 可以使用已有可信回退；绝不使用未经内置值核对的基准下载。

## 升级和恢复接线

- `UpgradeEnqueuer.CheckUpgrade` 必须是无副作用的就绪检查；未接入时 POST 在写库前返回 501。实际下发实现须在传入事务中登记一小时内有效的持久 `instance.upgrade`，返回命令 ID。创建任务时固定 SHA-256，入队前在同一写事务复核。O2 可使用 `ResolveAsset(ctx,q,…)` 读同一事务的官方资产；现有 `Resolve` 仍负责可选镜像。O2 在成功结果事务中更新 `desired_version`，失败或回退不更新；本模块只读该字段。命令合并屏障和发送顺序仍由实例及节点模块实现。
- 同节点同一时间只登记一条升级命令；其他节点不等待。离线暂停至多十分钟；没有有效凭证或前序命令过期时，立即结束该节点未入队子项。已入队命令只依据网关落库的结果结束。`waiting_dependency` / `port_occupied` 等待条件最多十分钟；其他下发临时错误最多尝试五次，取消和数据库繁忙不计入。
- 恢复备份时，S4b 应先在恢复事务内失效未结束的节点命令，随后调用 `release.ResetAfterRestore(ctx, q)`，不应只更新 0007 旧表。该函数清空未完成子项持有的命令引用并终止旧任务，可重复调用。运行时也不会从已结束的父任务重新入队。`upgrade.changed` 带 `job_id`、`instance_id`、`status`；`UpgradeOutcomes` 按实例返回最近一次终态（任务 `ID`、`InstanceID`、名称、`Status` 和 `FinishedAt`）。

## 数据库表和清理（0160）

| 表 | 用途 |
| --- | --- |
| `frp_release_refresh` | 目录校验器、完整刷新时间、退避状态 |
| `frp_release_issues` | 单版本校验异常标记；`checksum_changed` 为持久隔离 |
| `upgrade_item_runs` | 升级状态的权威记录：目标校验值、命令关联、重试时钟、实例快照和终态，实例删除后仍保留 |
| `upgrade_job_items`（0007） | 兼容旧恢复代码与旧约束的事务内投影，不用于决定是否下发 |

未对账的命令由 `open_command_id` 暂时保留，终态时清除这一引用但保留历史 `command_id`。如果 O1 的批量清理恰好撞到仍保留的命令，清理会延到下一轮；这样不会在长时间停机后丢失未对账的命令结果。完成任务通常保留 90 天；没有删掉的实例仍保留最近终态所属的任务，供告警重启后对账。

## 官方素材手工核对

使用 `gh release view v0.72.1 --repo fatedier/frp` 核对发布附件，再使用 `gh release download v0.72.1 --repo fatedier/frp --pattern frp_sha256_checksums.txt --output -` 读取官方清单，确认下列附件与校验行匹配（未下载或执行二进制）：

| 官方附件 | SHA-256 |
| --- | --- |
| `frp_0.72.1_linux_amd64.tar.gz` | `2cd1ea94ad059d457d52a74a5346fa7807ed196187405e834f5547df20ee4394` |
| `frp_0.72.1_linux_arm64.tar.gz` | `3e871c34999cc25a20078fe3ccd3e58c6bdd339abe7a07320c5431cb08f0ce2d` |
