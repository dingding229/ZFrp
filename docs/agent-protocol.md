# 面板与 agent 协议

Go 类型在 [`backend/internal/agent/protocol`](../backend/internal/agent/protocol/)，双方共用；字段以代码为准。

## 接入

`POST /api/v1/agent/enroll`，请求 `EnrollRequest`，响应 `EnrollResponse`。

- agent 先生成 32 字节随机密钥并写盘（0600），只提交其 SHA-256。
- 注册码只能用一次。相同注册码加相同哈希的重试返回相同结果；哈希不同则返回 401。
- 收到 401 时停止并提示更换注册码；网络错误按重连规则重试。
- 注册成功后，agent 忽略 `ZFRP_ENROLL_CODE`，除非本地没有凭证。

## 连接

`GET /api/v1/agent/ws`，WebSocket，请求头 `Authorization: Bearer <node_id>.<secret>`，密钥为无填充 base64url。

1. agent 在 10 秒内发送 `hello`，它必须是第一条消息。
2. 面板协商版本，回复 `welcome`；无共同版本则以 4426 关闭。
3. 同一节点有新连接时，旧连接以 4409 关闭。
4. agent 每 `heartbeat_seconds` 发送 `heartbeat`；双方也使用 WebSocket ping/pong。
   面板 3 个周期未收到任何消息即判定离线。

单条消息不超过 4 MiB，均为文本 JSON。

| 关闭码 | 含义 | agent 的处理 |
|---|---|---|
| 4400 | 消息不符合协议 | 退避重连 |
| 4401 | 凭证已吊销 | 每 15 分钟重试一次 |
| 4409 | 被新连接取代 | 60 秒后重连；反复出现说明同一凭证被复制到多台设备，面板记录警告事件 |
| 4426 | 版本不兼容 | 每 15 分钟重试一次 |

握手阶段的 HTTP 401 按 4401 处理。

**重连**：初始 1 秒，每次翻倍，最长 60 秒，再乘以 0.5–1.5 的随机系数；连接稳定 60 秒后重置。
任何连接状态都不影响正在运行的 frp，包括凭证吊销。

## 消息外层

```json
{
  "id": "cmd_01jabc…",
  "type": "instance.apply",
  "reply_to": "",
  "sent_at": "2026-01-01T00:00:00Z",
  "payload": {},
  "error": null
}
```

- `id` 由发送方生成，全局唯一，重发时不变。
- `reply_to` 用于 `result`、`progress`、`ack`，指向原消息。
- `result` 有 `error` 即为失败。
- 未知字段忽略。未知命令回复 `unsupported`；未知的其他消息忽略并记录日志。

| 方向 | 类型 | payload | 说明 |
|---|---|---|---|
| A→P | `hello` | `Hello` | 版本范围、能力、全部实例的实际状态 |
| P→A | `welcome` | `Welcome` | 协商结果与周期 |
| A→P | `heartbeat` | `Heartbeat` | |
| A→P | `instance.status` | `InstanceStatus` | 变化时发送，另每 60 秒发送一次全量 |
| A→P | `stats.batch` | `StatsBatch` | 需要 ack |
| A→P | `event` | `Event` | 需要 ack |
| P→A | `ack` | 无 | 面板已持久化 |
| P→A | `instance.apply` | `InstanceApply` | 结果 `ApplyResult` |
| P→A | `instance.control` | `InstanceControl` | 结果 `InstanceReport` |
| P→A | `instance.remove` | `InstanceRemove` | 停止进程并删除其文件；不存在也算成功 |
| P→A | `instance.upgrade` | `InstanceUpgrade` | 期间发送 `progress`，结果 `ApplyResult` |
| P→A | `logs.query` | `LogsQuery` | 结果 `LogsResult` |
| P→A | `logs.subscribe` `logs.unsubscribe` | 同名类型 | 随后发送 `logs.chunk`；断线即失效 |
| P→A | `credential.rotate` | `CredentialRotate` | 结果 `CredentialRotateResult` |
| A→P | `progress` | `Progress` | 命令进度 |
| A→P | `result` | 见各命令 | 命令最终结果 |

## 版本协商

- `hello` 携带支持的最小和最大版本，取双方都支持的最高版本（`protocol.Negotiate`）。
- 只有不兼容的改动才提高版本号，且面板至少同时支持前一个版本，保证可以先升级面板、再逐台升级 agent。
- 新增可选字段不提高版本；新增命令或功能通过 `capabilities` 声明，面板不向缺少该能力的 agent 下发。

## 幂等

**命令**

- `instance.*`（除日志外）和 `credential.rotate` 持久保存在 `node_commands`，未得到结果前在每次重连后以相同 `id` 重发。
- agent 把每条持久命令的 `id` 和最终结果写盘，保留最近 500 条且不少于 7 天。收到重复的 `id` 时直接返回保存的结果；
  正在执行时不重复执行，完成后回复一次。
- 日志类命令不持久、不重发。
- 同一实例的命令串行执行；不同实例可并行，但同一时间只下载一个 frp 文件。

**配置修订**

- `revision` 必须大于该实例见过的最大修订号，否则返回 `stale_revision` 并附带当前最大值；
  例外：修订号与摘要都等于当前已应用的，直接返回成功。
- `digest` 由 `protocol.ConfigDigest` 计算，不符返回 `digest_mismatch`。
- 面板恢复旧备份后修订号可能偏小：收到 `stale_revision`，或 `hello` 中的 `highest_revision` 更大时，
  从该值加 1 重新生成修订。

**上报**

- `stats.batch`、`event` 在收到 `ack` 前保留，重连后以相同 `id` 重发。
- 事件以 `id` 作主键去重；流量样本以 `sampled_at` 判断，不晚于游标的忽略。
- agent 离线缓存：事件最多 1000 条，超出丢弃最旧的并在补发时附一条说明；流量只保留每个实例的最新样本，
  但日期或 `epoch` 变化前的最后一份样本也要保留。

## 对账

面板收到 `hello` 后逐个实例比较：

| 情况 | 处理 |
|---|---|
| 摘要、期望状态、版本都一致 | 更新状态，关闭已完成的命令 |
| 面板有更新的修订 | 下发最新修订，跳过中间的 |
| 最新修订已在 agent 上失败（`highest_revision` 等于它） | 保持失败，不自动重试 |
| agent 缺少某实例 | 下发当前修订 |
| agent 多出某实例 | 下发 `instance.remove` 并记录事件 |

## agent 本地状态

```
/var/lib/zfrp-agent/
├── identity.json                 节点 ID、密钥（0600）
├── commands.json                 已处理命令的结果
├── outbox/                       待确认的事件与样本
├── versions/<版本>/{frps,frpc}
└── instances/<实例 ID>/
    ├── state.json                期望状态、当前与最大修订号、版本
    ├── current/{config.json,token}
    ├── previous/{config.json,token}
    ├── candidate/                下发过程中的临时目录
    └── logs/
```

- 目录权限 0700，文件 0600；写入均为“临时文件 + fsync + 改名”。
- 切换前先在 `state.json` 记录“正在切换”。启动时发现该标记，说明上次中途中断：
  恢复 `previous`，并对原命令返回 `interrupted`。
- 启动时不等面板，直接按本地状态拉起期望为 running 的实例。
- frp 进程异常退出时按 1、2、4……最长 60 秒退避重启，并上报事件。

## 凭证更换

1. 面板发送 `credential.rotate`；agent 生成新密钥，与旧密钥一并写盘，返回新密钥的哈希。
2. 面板把新哈希存为 `pending` 并确认；agent 断开后用新密钥重连。
3. 面板把新凭证改为 `active`、旧凭证改为 `revoked`；agent 删除旧密钥。
4. 新密钥被拒绝时，agent 用旧密钥重连，更换视为失败。

## 日志

- agent 读取 frp 日志文件，上传前替换 token、密码、`Authorization` 等内容，并去除终端颜色代码。
- 实时日志每个订阅每秒最多 200 行，超出计入 `dropped`；浏览器断开后面板立即取消订阅。
