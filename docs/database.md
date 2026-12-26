# 数据库

SQLite，纯 Go 驱动（`modernc.org/sqlite`），无需 CGO。文件为 `$ZFRP_DATA_DIR/zfrp.db`，
启用 WAL、外键、5 秒忙等待；写事务一开始就取写锁。

字段定义以 [`backend/internal/store/migrations/`](../backend/internal/store/migrations/) 中的 SQL 为准，这里说明用途和关系。

## 约定

- 主键为带前缀的文本 ID（如 `tun_…`），按时间大致有序，由 `internal/id` 生成。
- 时间为 UTC 毫秒整数；布尔为 0/1；`options`、`params`、`detail` 为 JSON 文本，结构见 `api/openapi.yaml`。
- `*_enc` 为密文，用途标识格式为 `表名.列名:行ID`（去掉 `_enc`），如 `frps_servers.auth_token:ins_…`。
- `*_hash` 为 SHA-256，只用于高熵随机值；密码用 argon2id。
- 所有表使用 `STRICT`。

## 关系

```
nodes ─┬─ node_credentials / enrollments / node_commands / node_events / orphan_instances
       └─ instances ─┬─ config_revisions
                     ├─ frps_servers ─┬─ frps_allow_ports
                     │                └─ traffic_streams / traffic_cursors
                     └─ frpc_clients（节点 × frps 唯一）
                           ├─ tunnels ── tunnel_domains
                           └─ visitors ─▶ tunnels（必须在同一台 frps）
alert_rules ─ alert_rule_channels ─ alert_channels
      └─ alert_events ─ alert_deliveries
frp_releases ─ frp_release_assets / frp_release_issues
upgrade_jobs ─┬─ upgrade_item_runs ─▶ node_commands（仅未对账时）
              └─ upgrade_job_items ─▶ instances
```

`frps_servers.id` 和 `frpc_clients.id` 就是 `instances.id`。

## 数据表

| 表 | 用途 |
|---|---|
| `settings` | 全局设置，键值形式 |
| `admin` | 唯一的管理员，`id` 固定为 1 |
| `admin_recovery_codes` | 两步验证恢复码 |
| `sessions` | 登录会话 |
| `login_attempts` | 登录尝试，用于限速，定期清理 |
| `audit_logs` | 审计，按设置的天数保留 |
| `nodes` | 节点。是否在线由内存中的连接判断，不落库 |
| `node_credentials` | 节点凭证。每个节点最多一个生效、一个待启用 |
| `enrollments` | 一次性注册码 |
| `node_commands` | 发给 agent 的持久命令，主键就是协议命令 ID |
| `node_events` | 节点与实例事件，主键沿用 agent 的消息 ID 以去重 |
| `instances` | frp 进程的期望状态与实际状态 |
| `orphan_instances` | agent 上有、面板没有记录的实例，等管理员确认 |
| `config_revisions` | 配置修订，内容加密 |
| `frps_servers` `frps_allow_ports` | frps 参数、允许的端口范围 |
| `frpc_clients` | 设备与 frps 的连接 |
| `tunnels` `tunnel_domains` `visitors` | 隧道、自定义域名、访问端 |
| `traffic_streams` | 每台 frps 的流量流：一个当前流及已处理的序号，其余已退役 |
| `traffic_cursors` | 每个代理上次采样的累计值 |
| `traffic_hourly` `traffic_daily` | 按小时（UTC）、按天（面板时区）汇总 |
| `alert_channels` `alert_rules` `alert_rule_channels` | 通知渠道、规则及其关联 |
| `alert_events` `alert_deliveries` | 告警记录、逐渠道发送状态与重试 |
| `backups` `backup_schedule` | 备份记录、定时设置 |
| `frp_releases` `frp_release_assets` | frp 版本与官方校验值。同一版本和平台的校验值写入后不再改变；基准版以内置值为准 |
| `frp_release_refresh` `frp_release_issues` | 版本目录的刷新状态与退避；版本异常标记。`checksum_changed` 对非基准版永久禁止新安装和升级到该版本，对基准版仅作为警告 |
| `upgrade_jobs` `upgrade_item_runs` | 版本切换任务及每个实例的进度，以此为准；实例删除后仍保留 |
| `upgrade_job_items` | `upgrade_item_runs` 的同步副本，兼容旧结构，不用于决定是否下发 |
| `schema_migrations` | 已执行的迁移 |

## 由数据库保证的约束

- 同一台 frps 上，同类型（tcp 或 udp）的远程端口不重复。停用的隧道仍占用端口；负载均衡组除外。
- frpc 所属节点与其实例一致，同一节点对同一 frps 只有一个 frpc。
- 隧道、访问端所属的 frps 与其 frpc 一致；访问端与目标隧道在同一台 frps。
- frps 仍有 frpc、frpc 仍有隧道、节点仍有实例时不能删除。
- 待启用的凭证必须有对应的更换命令 ID；每台 frps 最多一个当前流量流。
- 同一规则、同一对象最多一条未恢复告警；同一实例最多一个进行中的版本切换。

以下由业务代码在写事务内检查：端口是否在允许范围、是否与 frps 自身端口冲突、域名与路径冲突
（`locations`、`route_by_http_user` 不同时允许同域名）、负载均衡组成员类型和密钥一致。

## 迁移

- 文件名为 `NNNN_说明.sql`，内嵌在程序中，启动时自动执行，每个文件一个事务。
- **已合并的迁移不能修改**，校验和不符会拒绝启动。需要调整时新增文件。
  `0001`–`0007` 在 PR #2 合并前有过修改，此前建立的测试库会被拒绝启动，不做兼容，换新的数据卷即可。
- 是否执行取决于“有没有执行过”，不看编号大小，因此并行分支可使用各自的编号段（见 [plan.md](plan.md)）。
- **并行编号段内只允许与顺序无关的改动**：新建自己的表和索引，或给自己的表增加带默认值的列。
  以下改动必须使用 **1000 以上的顺序编号**，由数据库文档负责人（S1）逐个分配，按编号先后合并，
  并在文件开头用注释写明依赖的迁移：修改或回填已有数据、改动其他模块的表、依赖其他编号段的结果。
  编号空着不代表可以插入；否则升级安装与全新安装会得到不同结果。
- 每个迁移在写锁内重新读取已执行记录再执行，多个进程同时启动也不会重复执行。
- 已有数据的数据库在执行迁移前先备份，备份失败则不迁移并退出（备份模块接入后生效）。
- 数据库中有程序不认识的迁移时拒绝启动，防止旧版本打开新数据库。
- 优先用 `ALTER TABLE ADD COLUMN` 或新建表。迁移在事务中执行，无法关闭外键，而 `DROP TABLE` 会触发
  `ON DELETE CASCADE` 删除子表数据，因此**不要重建被其他表引用的表**；确有必要时先扩展迁移执行器。

## 清理

`login_attempts` 保留 24 小时；`node_commands` 完成后保留 7 天，升级任务尚未对账的除外；每个实例保留最近 50 个修订，
始终保留正在使用的；版本切换任务结束后保留 90 天，并始终保留现存实例最近一次的结果；其余按 `settings` 中的天数。各模块清理自己的表。

### 管理员与设置（S1）

- `admin.password_hash` 使用 Argon2id PHC 格式；会话与恢复码只存 256 位 SHA-256 摘要。恢复码由密码学随机数生成（128 位），使用后记录 `used_at`。
- `admin.totp_secret_enc` 与 `admin.totp_pending_enc` 分别用不同用途标识加密；待确认密钥绑定发起会话，10 分钟后失效，同一 TOTP 时间步不能再次消费。启用或停用两步验证、修改密码时会吊销其他会话。
- 会话签发后 7 天绝对过期（不因访问续期）；过期会话和待确认密钥每小时清理。`last_seen_at` 只用于展示，写入失败不影响已有会话的读取。
- 未登录失败按入口已验证的 IPv4 地址或 IPv6 `/64` 限额，已登录的二次确认按会话单独限额；10 分钟最多 5 次。在慢哈希前取消、503 和未校验冲突不计入；开始验证后中止的登录仍计入。跨进程异常中断的在途占位 30 秒后失效。仅缺两步验证码有单独的来源限额，不计入已验证失败。跨来源累计 8 次错误的数字验证码后，全局退避从 30 秒逐步增加至最多 15 分钟；连续 30 分钟无错误或正确验证后复位。退避期间重复请求短验证码另按来源（已登录时按会话）限额，以保护慢哈希队列；仍可使用恢复码，现有会话不受全局退避影响。
- 失败审计每来源（IPv6 `/64`）每滚动分钟最多保留 3 条、全局 120 条，行中的 IP 保留完整地址。成功审计不受影响。每分钟汇总省略、限速拒绝和来源数；来源数超界时标记下界，异常终止可能丢失尚未刷新的汇总。`auth.login_failed` 只为实际失败的凭证校验发布，不包含 429、两步验证挑战或过载；单一来源已被限速后，应通过汇总了解持续攻击，告警阈值高于 5 不保证由单一来源单独触发。
- 系统时钟向后跳时，限速窗口忽略未来时间戳，可能暂时少计；TOTP 仍拒绝已经消费的时间步，时钟追上前可使用恢复码。
- 通用设置存为 `general.<字段名>` 的独立 JSON 值；未持久化的默认值为 `public_url`、`frp_download_mirror` 空字符串，时区 `UTC`，事件/审计/小时统计/日统计分别保留 30/90/30/365 天。用于 agent 的 `general.public_url` 为空时回退到 `ZFRP_PUBLIC_URL`，但不会反向改变浏览器来源信任配置。
- `settings` 按其保留天数调用 `auth` 分批清理审计，修改设置与其审计同事务且只审计字段名，不审计设置值。无效存量字段按默认值读取并告警，管理员可再次保存修复。
