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

1. agent 在 10 秒内发送 `hello`，它必须是第一条消息。面板在处理 `hello` 的事务中重新核对本连接所用的那一条凭证
   （不能只信升级为 WebSocket 时的结果，期间可能已被吊销或重新注册），不再有效则以 4401 关闭。
2. 面板协商版本，回复 `welcome`；无共同版本则以 4426 关闭。
3. `hello` 的事务提交后，新连接才成为该节点的有效连接，旧连接以 4409 关闭。在此之前不得取代旧连接、
   处理业务消息或发送命令。旧连接已开始处理的消息先完成，尚未处理的全部忽略，两个连接的处理不交叉。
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
| P→A | `ack` | 无 | 面板已在事务中持久化所指消息 |
| P→A | `instance.apply` | `InstanceApply` | 结果 `ApplyResult` |
| P→A | `instance.control` | `InstanceControl` | 结果 `InstanceReport` |
| P→A | `instance.remove` | `InstanceRemove` | 停止进程、删除其文件并留下墓碑；不存在也算成功 |
| P→A | `instance.upgrade` | `InstanceUpgrade` | 期间发送 `progress`，结果 `ApplyResult` |
| P→A | `logs.query` | `LogsQuery` | 结果 `LogsResult` |
| P→A | `logs.subscribe` `logs.unsubscribe` | 同名类型 | 结果无 payload；订阅成功后发送 `logs.chunk`，断线即失效，见“日志”一节 |
| P→A | `credential.rotate` | `CredentialRotate` | 结果 `CredentialRotateResult` |
| A→P | `progress` | `Progress` | 命令进度 |
| A→P | `result` | 见各命令 | 命令最终结果 |

## 版本协商

- `hello` 携带支持的最小和最大版本，取双方都支持的最高版本（`protocol.Negotiate`）。
- 只有不兼容的改动才提高版本号，且面板至少同时支持前一个版本，保证可以先升级面板、再逐台升级 agent。
- 协议尚未发布，首次发布前的修改不提高版本，仍为 1；面板与 agent 须用同一次构建联调。
- 新增可选字段不提高版本；新增命令或功能通过 `capabilities` 声明，面板不向缺少该能力的 agent 下发。

## 命令

持久命令（`Type.Durable()`）为 `instance.*` 和 `credential.rotate`，保存在 `node_commands`。日志类命令不持久、不重发。

### 发送

- 同一节点按创建顺序（`rowid`）发送，一次连接内每条只发一次；重连后，未结束的以相同 `id` 重发。
- 没有结果、且本次连接尚未发送的 `instance.apply`，若已有同一实例更新的 `apply`，不再发送，由面板生成错误码为 `superseded` 的结果。
  **只有 `apply` 会被取代**，且只被 `apply` 取代。`control`、`remove`、`upgrade` 必须得到自己的结果。
- 未结束的 `control`、`remove`、`upgrade` 是该实例的**合并屏障**：只有两条 `apply` 之间没有屏障时，前一条才能被取代。
  例如 `apply(A)`、`restart`、`apply(B)` 三条都要依次发送，否则重启的就不是排队时的配置。
- 有效期 30 天，到期由面板生成错误码为 `expired` 的结果；`restart` 为 10 分钟，避免很久以后才意外重启；`upgrade` 为 1 小时。
  过期只表示没有收到结果，不代表没有执行过，界面文字应如实说明。
- `instance.upgrade` 未结束时，面板暂缓该实例的 `apply`；某条命令被暂缓时，同一实例其后的命令一并暂缓，
  保证 agent 按 `seq` 的顺序收到。其他实例不受影响。
- 升级成功的结果写入时，面板在同一事务中更新该实例的 `desired_version`；失败、回退或过期时不更新。

### 结果

- 持久命令只凭 `result`（来自 agent，或由面板在上述情况下生成）结束，不根据对账推断：
  `restart` 前后摘要、期望状态和版本完全相同，无法推断是否执行过。
- 面板只接受属于该节点、尚未结束的命令的 `result`，且必须来自该节点当前有效的连接，其他忽略。
- `result` 失败时也可以带 `payload`，类型与成功时相同。

### 只执行一次

- agent 把最终结果写盘后才发送。收到重复 `id`：有结果则直接返回；正在执行则完成后回复一次。
- 结果至少保留到命令不可能再重发为止：超过 500 条时，只删除 **37 天以前**的（有效期 30 天加余量）。
- 只有真正的最终结果才写盘。**agent 启动时，对没有结果的命令不得自行填写 `interrupted`**；
  等面板重发后重新交给处理函数，由处理函数按命令 ID 识别上次做到哪一步。各处理函数的要求：

| 命令 | 中断后收到同一 `id` 时 |
|---|---|
| `credential.rotate` | 待启用密钥的 `command_id` 相同则返回同一哈希，不再生成 |
| `instance.apply`、`instance.upgrade` | 切换开始前中断：重新执行。切换中中断：启动时已恢复旧配置，返回 `interrupted`。已完成：返回原结果 |
| `control` 的 `start`、`stop` | 再次设定，无副作用 |
| `control` 的 `restart` | 执行前先把命令 ID 写入 `state.json`；发现已记录则直接返回成功，因为 agent 重启本身已重新拉起进程 |
| `instance.remove` | 继续删除直至完成 |

### 实例命令的顺序

同一实例的所有命令共用递增序号 `seq`（面板保存在 `instances.latest_seq`）；`revision` 只表示配置内容的版本。
它防止结果记录丢失、面板恢复旧备份等情况下，迟到的旧命令覆盖新状态。

- agent 执行前先把 `seq` 与命令 ID 一起写入 `state.json`。判断顺序：
  1. 已有该 `id` 的结果：返回结果。`id` 与墓碑中的命令 ID 相同：按“移除”一节处理；
  2. `seq` 等于最大值且命令 ID 相同：继续上次未完成的执行；
  3. `seq` 不大于最大值：返回 `stale_revision`；
  4. `apply`、`upgrade` 的 `revision` 不大于最大值：返回 `stale_revision`。
     例外：修订号和摘要都与当前生效的相同，只更新期望状态并返回成功，`method` 为 `none`。
- 返回 `stale_revision` 时**必须**附带 `payload`，其中的 `InstanceReport` 含 `highest_seq` 和 `highest_revision`
  （`apply`、`upgrade` 在 `ApplyResult.report` 中，`control`、`remove` 直接为 `InstanceReport`）。
- 面板收到后，或发现上报的最大值大于自己的计数时，先把计数提高到该值，再按数据库中**当前的目标**重新协调：
  `deleting_at` 或 `removing_at` 非空则下发新的 `remove`，否则渲染当前配置，连同当前 `desired_state` 下发新的 `apply`。
  被拒绝的那条命令以失败结束，**不得换上新的 `seq` 重发**，以免旧的启停、移除或升级意图重新生效。
- 同一实例串行执行；不同实例可并行，但同一时间只下载一个 frp 文件。
- `digest` 由 `protocol.ConfigDigest` 计算，不符返回 `digest_mismatch`。

### 移除

墓碑含实例 ID、最大 `seq` 与修订号、命令 ID 和阶段，不自动清理。

1. 写入阶段为 `removing` 的墓碑；
2. 停止进程、删除实例目录；
3. 阶段改为 `done`，然后保存并发送结果。

- **墓碑优先于实例目录**：`state.json` 的 `seq` 不大于墓碑时，目录只是残留，无论期望状态是什么都不得拉起。
- agent 启动时，先处理墓碑，再拉起其他实例。实例目录不存在，或水位已知且不大于墓碑时，完成 `removing` 并改为 `done`；
  较新的实例不受旧墓碑影响。删除失败则保留 `removing`，不拉起该实例，收到同一 `id` 时再继续。
- 目录还在而 `state.json` 缺失、损坏或没有有效的 `highest_seq` 时，无论墓碑处于哪个阶段，都不启动、不删除、不推进墓碑，
  并上报 `failed` 和原因。此时不大于墓碑水位的命令均返回 `stale_revision`；更大的 `apply` 或 `remove` 可以接管，
  但先将未知目录整体移到隔离位置 `instances/.quarantine-<实例 ID>`，写日志说明位置。隔离目录不会被启动扫描加载，
  每个实例最多保留最近一份；启停和重启不接管，返回 `internal`。上报的序号只反映可确认的墓碑水位。
- 写入墓碑出错时重读文件确认是否已写入；确认之前不执行该实例的任何命令，返回 `internal`。
- 除了上述水位未知的情况，收到墓碑中的同一 `id`：`removing` 则继续删除，`done` 则直接成功。两种情况返回相同的结果，
  由墓碑生成：状态为 `stopped`，带最大 `seq` 与修订号。结果记录丢失也不影响。
- 其他 `id` 且 `seq` 不大于墓碑的，返回 `stale_revision`，迟到的 `apply` 不会让实例复活。
- `seq` 更大的命令须等删除完成后再执行：`apply` 重新建立实例，`remove` 更新墓碑并返回成功。
- 实例不存在也没有墓碑时，`remove` 同样写墓碑并返回成功。

面板恢复备份后确实需要该实例时，会按上面的规则用更大的 `seq` 重新下发。

## 上报

- `stats.batch`、`event` 先写盘再发送，收到 `ack` 前保留，重连后以相同 `id` 重发。面板在事务提交后才回复 `ack`。
- 事件以 `id` 作主键去重。离线最多缓存 1000 条，超出丢弃最旧的，并在补发时附一条说明。

**流量样本**

- 每个 frps 实例有一个 `stream_id`（随 agent 本地状态创建，重启和重新下发都不变）和从 1 递增的 `sequence`。
  最后使用的序号单独写盘，不能由待发样本推算：样本全部确认后重启，序号不得重新开始。
- 同一实例的样本必须按 `sequence` 升序处理：前一个收到 `ack` 之前，不发送后一个。允许跳号。
- 离线时合并：日期和 `epoch` 都相同的只留最新一个；日期或 `epoch` 变化前的最后一个必须保留，并排在新样本之前。
- 面板在同一事务中比较序号、更新游标、累加汇总，提交后才回复 `ack`。`sequence` 不大于
  `last_sequence` 时为重复，直接回复 `ack`。
- `sampled_at` 只用于归入时间段，不参与去重和排序；比面板时间晚 10 分钟以上时改用收到的时间。

**换流**：agent 本地状态重建后会产生新的 `stream_id`。

- **只有 `hello` 能换流，样本不能。** agent 在 `InstanceReport.stream_id` 中上报各 frps 的流；面板对账时在一个事务中，
  把与当前流不同的旧流标为退役，并以 `last_sequence = 0` 建立新流。只处理属于该节点的 frps，未上报的不变。
- 样本只接受来自当前有效连接、且 `stream_id` 等于当前流的，在更新累计的同一事务中核对。
  唯一例外是该 frps 还没有任何流（连接期间新建），此时由第一个样本建立。
- 其他流的样本不计入，并记录警告。来自当前有效连接的仍回复 `ack`，让 agent 清除它；来自旧连接的直接忽略。
- 已退役的流不能再成为当前流。`hello` 上报了已退役的流，说明设备被还原到旧快照：保持当前流不变，产生警告事件，
  提示删除该设备的 `streams.json` 并重启 agent。
- agent 换流时丢弃旧流未确认的样本。样本是当日累计值，同一日期和 `epoch` 的量由下一个样本补上。
- **换流不清空 `traffic_cursors`。** 流只用于去重，差值仍按 `epoch` 和日期计算：两者都相同且数值未变小，说明 frps 没有重启，
  取差值，不会重复计入；否则取当前值。因此 `epoch` 必须对应实际的 frps 进程，同一进程不得更换 `epoch`；
  agent 无法确认时应重启 frps。

## 对账

面板收到 `hello` 后，先按上报的最大值提高自己的计数，再逐个实例比较：

| 情况 | 处理 |
|---|---|
| 与期望一致 | 更新状态 |
| 有未结束的命令 | 重发，等待结果 |
| 面板有更新的修订 | 下发最新修订；中间的按“发送”的规则取代 |
| 最新修订已在 agent 上失败 | 保持失败，不自动重试 |
| 没有未结束的命令，但摘要、期望状态或版本不一致 | 重新下发 |
| agent 缺少某实例 | 以新的修订重新下发 |
| 面板没有该实例的记录 | **不删除**。写入 `orphan_instances` 并产生警告事件，实例继续运行 |

未记录的实例由管理员在界面确认后，面板以 `highest_seq + 1` 下发 `instance.remove`。
正常删除不会走到这里：`instances` 行在 agent 确认移除之前一直保留。

## agent 本地状态

```
/var/lib/zfrp-agent/
├── identity.json                 节点 ID、当前密钥、待启用密钥
├── commands.json                 持久命令的最终结果
├── outbox/                       待确认的事件与样本
├── streams.json                  各 frps 实例的 stream_id 与最后序号
├── tombstones.json               正在移除和已移除实例的墓碑
├── versions/<版本>-<安装包 SHA256>/{frps,frpc}
└── instances/<实例 ID>/
    ├── state.json                期望状态、当前修订与版本、最大修订号与序号、执行中的命令、切换标记、最近结果
    ├── current/{source.json,config.json,token}
    ├── previous/{source.json,config.json,token}
    ├── candidate/                下发过程中的临时目录
    └── logs/
```

- 目录权限 0700，文件 0600。写入均为：临时文件 → fsync 文件 → 改名 → fsync 父目录。目录改名后也要 fsync 父目录。
- `source.json` 含该目录对应的修订号，用来判断目录属于哪一次切换，不靠“目录是否存在”推断。
- 启动时不等面板：先补完未完成的移除，再完成中断的切换恢复，最后拉起期望为 running 的实例。
- frp 进程异常退出时按 1、2、4……最长 60 秒退避重启，并上报事件。

### 切换与崩溃恢复

`apply` 与 `upgrade` 按以下顺序执行。前三步失败或中断，运行中的实例不受影响。

1. 记录 `seq`、修订号和命令 ID；
2. 下载并校验 frp，写入 `candidate`；
3. 用目标版本执行 `verify`；
4. 在 `state.json` 写入切换标记：命令 ID、目标修订号、**切换前是否有 `current`**、切换前的期望状态；
5. 删除旧的 `previous`，`current` 改名为 `previous`，`candidate` 改名为 `current`；
6. 重载或重启进程并做健康检查；
7. 一次写入 `state.json`：新的修订、版本、期望状态、最近结果，同时清除切换标记；
8. 保存命令结果并发送。

启动时发现切换标记，说明第 4 至 7 步之间中断，恢复到切换前：

| 磁盘状态 | 处理 |
|---|---|
| `current` 不是目标修订 | 尚未换入，或已经恢复，不用动 |
| `current` 是目标修订，或不存在；切换前有配置 | `previous` 改回 `current` |
| 同上；切换前没有配置（首次安装） | 删除 `current`，实例没有可用配置，状态为 `stopped`，不启动进程 |

恢复后在同一次写入中清除标记，并把该命令的最近结果记为 `interrupted`。每一步都可重复执行，恢复过程中再次中断也一样。
第 7 步之后、第 8 步之前中断时，最近结果已在 `state.json` 中，重发后返回同一结果。

切换失败（非中断）时恢复 `previous`：还没有通知或停止原进程的，只恢复文件；`reload` 没有得到答复的，先确认原进程已退出，
再用旧配置启动，因为 frpc 可能稍后才应用已读入的新配置。完成后返回 `rolled_back`；恢复也失败则返回 `rollback_failed`，保留两份文件供人工处理。

## 凭证更换

agent 可同时持有当前密钥与待启用密钥（`identity.json` 的 `next`）；面板对应为 `active` 与 `pending`，各最多一个。
更换以命令 ID 为标识。

1. 面板创建 `credential.rotate`。已有未结束的更换时不创建第二个。
2. agent 把新密钥、命令 ID 和 `confirmed=false` 一次写盘，**之后**才返回哈希。
3. 面板在事务中确认来源凭证仍为 `active`、命令未结束且未过期，保存 `pending` 和命令 ID（`rotation_id`），再对该 `result` 回复 `ack`。命令**保持未结束**。
4. agent 收到 `ack`，把 `confirmed` 置为真并写盘，然后断开重连。
5. agent 用新密钥连接，面板在 `hello` 的同一事务中依次执行，任何一步失败则全部回滚，不回复 `welcome`：
   1. 确认本连接的凭证仍为 `pending`，且 `rotation_id` 对应的命令未结束、未过期；
   2. 旧的 `active` 改为 `revoked`（必须先撤旧，唯一索引不允许同时有两个 `active`）；
   3. `pending` 改为 `active`；
   4. 命令标记为 `succeeded`。

   提交后才回复 `welcome`。第 1 步找不到对应命令时，改为只作废该 `pending`，保留旧凭证，并以 4401 关闭。
6. agent 收到 `welcome` 后才删除旧密钥。

`pending` 凭证只能用于建立 WebSocket 并发送 `hello`。激活提交之前，该连接不得取代旧连接，也不处理任何业务消息。

**选用规则**：`confirmed` 为假时先试旧密钥，为真时先试新密钥；只有 401 或关闭码 4401 才换另一个，网络错误不算拒绝。
两个都被拒绝才视为已吊销，此时两个都保留，每 15 分钟重试。

| 中断位置 | 恢复方式 |
|---|---|
| 新密钥写盘之前 | 命令重发，生成新密钥 |
| 写盘之后、保存命令结果之前 | 命令重发，按命令 ID 找到已有的新密钥，返回同一哈希 |
| 面板保存 `pending` 之前 | 用旧密钥连上，命令重发，返回同一哈希 |
| `ack` 丢失 | 用旧密钥连上，命令重发，面板再次确认 |
| 面板启用之后、`welcome` 丢失 | `confirmed` 已为真，先用新密钥，可以连上 |
| 新密钥被拒绝，旧密钥可用 | `confirmed` 改回假；命令仍未结束则继续，否则保留到下一次更换时覆盖 |

- 更换因过期或失败而结束时，面板在同一事务中把 `pending` 改为 `revoked`，不留下没有用处的有效凭证。
- 吊销，以及用注册码重新接入，都同时作废 `active` 与 `pending` 并结束未完成的更换。此后到达的更换结果不得再写入 `pending`。

### 注册码

- 注册码为至少 128 位随机数。消费注册码、创建或换绑节点、写入凭证在同一事务中完成。
- 相同注册码加相同哈希的重试，仅在注册码未过期、节点仍存在且该凭证仍为 `active` 时返回原结果，否则一律 401。

## 日志

- agent 读取 frp 日志文件，上传前替换 token、密码、`Authorization` 等内容，并去除终端颜色代码。
- 每行必须带 `id`：由 agent 按日志文件代次和该行的字节偏移生成，同一实例内唯一且稳定。历史查询与实时推送对同一行
  返回相同的 `id`，日志轮转、agent 重启后也不重复、不改变。接收方只比较是否相等，不解析，也不比较大小。
- `level` 表示该级别及以上，如 `warn` 包含 `error`；不传则返回全部。没有级别的行（堆栈等续行）由 agent 填入
  上一条有级别的行的级别，随它一起显示或过滤；找不到上一条时留空，只在不按级别过滤时返回。
- `contains` 按纯文本包含匹配，不区分大小写，不支持正则。实时推送不带筛选条件，由前端按同样规则过滤。
- **订阅确认**：agent 收到 `logs.subscribe` 后，先固定读取位置并开始缓存此后的新行，再回复成功的 `result`；失败则回复错误。
  `result` 必须先于该订阅的第一条 `logs.chunk` 发出。因此收到确认后再查历史，两者按 `id` 合并不会漏行。
- 断线后订阅失效，agent 丢弃它的缓存。重新连接后由面板以新的 `subscription_id` 重新订阅，成功后再次通知浏览器补齐历史。
- 实时日志每个订阅每秒最多 200 行，超出计入 `dropped`；浏览器断开后面板立即取消订阅。
