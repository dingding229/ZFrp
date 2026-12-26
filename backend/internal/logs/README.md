# O3 日志接线与运行边界

## 接线

- 面板：O1 网关可用、实例模块实现 `Get` 后，由 `app` 在启动阶段调用 `logs.Module.WireGateway()`。它通过现有 `Gateway.Handle`、`OnConnect` 注册 `logs.chunk`、`logs.ended` 和重连接线。新连接登记后到 `OnConnect` 之前，`Gateway.Call` 已经可能走新连接；因此代次变化、关闭、订阅超时都对旧 ID 发退订，未知 ID 的日志块也会触发限频补偿。网关回调不等待结果，`Gateway.Call` 按 `ReplyTo` 返回实际的 `result`，并遵守调用期限。
- 会话：把 auth 模块传入 `realtime.Deps.Sessions`。S1 的 `SessionValid(context.Context, string) (bool, error)` 已合入 main。它按会话 ID 查询持久状态，不修改活跃时间；定时检查无需会话事件。改密码使其他会话失效，发起改密码的当前会话不受影响。未接线仍返回 `501 not_implemented`，不会把日志未接线当成空日志。
- Agent：注册 `protocol.CapLogs`，将 `logs.query`、`logs.unsubscribe` 分别接到 `frplog.Service.HandleQuery`、`HandleUnsubscribe`，将 `logs.subscribe` 接到 `HandleSubscribe`。O1 需要以下两个接口，建议以新入口接入，不修改现有 `CommandFunc`：

  ```go
  // 绑定收到命令的连接和版本，不通过 Link.Send 查找当前连接。
  type SessionSend func(context.Context, protocol.Type, any) error

  // 注册后，O1 在匹配的 result 写完后调用 afterResult(true)，
  // 写失败或连接中断则调用 afterResult(false)；回调只调用一次。
  type TransientCommandFunc func(sessionCtx context.Context, cmd protocol.Envelope,
      send SessionSend) (payload any, afterResult func(written bool), err error)
  func (l *Link) HandleTransient(t protocol.Type, h TransientCommandFunc)
  ```

  `sessionCtx` 必须在原连接结束时取消；订阅写完 `result` 后不能取消它。`SessionSend` 必须同时受调用方 context 和原连接的会话 context 约束，任一取消都要停止等待或写入；并使用 O1 默认 30 秒的写入期限，不得在重连后跨会话发送。无论 `logs.subscribe` 和 `logs.unsubscribe` 是从哪个入口注册，都必须进入同一个 `runSubscriptions` 串行队列。`Prepare` 只读活动文件尾部和最多 64 KiB 的上下文，不扫描历史正文；`logs.query` 不进入该串行队列。设备查询尊重传入的命令 context；当前 O1 共享连接上没有单命令的取消信号，因此 HTTP 调用提前取消不会立刻取消设备扫描，设备的独立预算会停止扫描，断开设备会话也会取消。若要求提前取消立即跨链路生效，还需协调者批准 O1 的取消传递机制。
- Agent 文件来源：supervisor 校验实例 ID，给出该实例独占目录下的绝对日志路径（如 `logs/frp.log`）和仍可能出现在留存日志里的实际凭据，包括旧配置中的值。先更新来源再让新进程开始写日志；不要在错误中回传凭据。默认发现 golib 真实的 `frp.YYYYMMDD-HHMMSS.log`（保留原扩展名），按文件名时间排序，不看 mtime；其他未压缩命名需由 supervisor 提供从旧到新的有序列表。

## 上限与失败语义

- 历史按块从文件尾部倒读：每次正文与上下文合计最多 4 MiB，扫描时间预算 900 ms；解析来源和文件元数据另有 900 ms 预算（单次操作系统文件调用无法强制中断）。超限返回已完成的结果以及不透明的独占 `next_cursor`，可能是空页加游标；只有游标为空才表示到底。返回按物理顺序排列。续行级别及敏感值上下文最多向前找 64 KiB，找不到级别则留空。使用脱敏后的文本匹配筛选词。超过 2 KiB 或编码修复后超限的行只将正文替换为占位，仍尝试解析行首的时间和级别。普通凭据仅替换值，PEM 私钥正文和凭据续行不回传原值；不解析 YAML 块标量（如 `token: |`）和跨行 JSON 数组，请勿将此类多行密钥写入日志。
- 面板 WebSocket：每会话 4 条连接、跨连接 100 个订阅，每连接 50 个主题，全局 64 条连接；输入帧最大 16 KiB。每连接 16 个日志帧并预留 50 个控制帧，日志块最大 256 KiB，日志数据排队及发送中每连接最多 512 KiB、全局 16 MiB。探测等待 pong 不阻塞发送循环；慢连接以 1013 关闭。普通事件只发 ID 和时间，不转发总线任意 `Data`。
- 面板共享设备订阅：同一实例的网页订阅共享一个设备流，共最多 128 个。确认前每个流最多缓存 16 帧、共 256 KiB，超出的行计入 `dropped`；历史查询最多并行 16 个；同一实例一次处理一个查询，额外请求最多短暂等待 350 ms（受请求 context 约束，候补全局最多 16 个），超限返回 429。最后一个浏览器离开即摘除转发，等在途订阅命令终止再发退订。未知订阅按节点限频退订且全局限制补偿并发；无效或过大日志块写限频诊断，不记录正文。
- Agent：每设备最多 32 个活跃/待确认订阅，每流滚动一秒最多发送 200 行。发送失败计入丢弃并继续；读取失败重试并计入丢弃（无法精确数行时作为补齐信号），连续失败 30 秒停止读盘并尝试发送 `logs.ended`。面板终止该流并向浏览器发送带原 `request_id` 的主题错误。一个实例的读取和索引锁不串行阻塞其他实例。常态轮询只检查活动文件；只在新建索引、建立首个非空锚点或文件代次/集合变化时落盘，不随追加或无变化的重启持续写盘。磁盘空间或配额耗尽时，仍从当前日志文件读取并在内存中维护代次，间隔重试落盘；落盘前重启可能使新代次的游标失效。
- 代次索引保存在设备日志目录；不新增面板迁移。Linux 稳定 inode 标签不包含易变的设备号；无标签时用可用的出生时间或 inode 及内容锚点。发现索引损坏会保留副本并重建，旧游标随旧索引失效。正常改名轮转不改变行 ID；已经被文件系统删除的日志无法补读，不读取压缩归档。外部 `copytruncate` 可能在两次轮询之间丢失尚未读取的行且无法计数；frp 原生轮转不是这个方式。若订阅开始时已有一个超过上下文窗口的未完成行，实时完成时计入丢弃，历史仍会用其真实偏移返回超长占位。不要清理正在保留的代次元数据。

## 已知限制

- 面板流量采集每 30 秒查询一次 frps 的本机管理接口，会在 frps 日志留下查询记录。frp 的日志不区分调用方，日志页保留这些行，不按路径静默删除。
- 设备保留接线后使用过的凭据供历史脱敏；旧设备首次升级时只能补录仍保存在本机配置中的凭据。本机管理口令按实例生成并以 0600 权限留在设备，重启复用，移除实例时一起删除。历史凭据文件不可读或损坏时，仅停用该实例的日志读取；frp 和流量采集继续运行。不会用当前配置重建损坏的历史；发现损坏后会持久保存 `log-secrets.disabled`，停用期间的新凭据不会让日志重新开放。仅恢复原文件或改回权限不足以恢复日志：先停 agent（frp 也会随之停止），删除该实例 `logs/` 中的全部旧日志（包括轮转和归档），将 `log-secrets.json` 重置为权限 0600 的空 JSON 数组 `[]`，最后删除停用标记并启动 agent。启动会补录现存配置的凭据；若无法持久保存停用标记，则不使用新的凭据。`admin-password` 内容无效或权限不对时会原子更新为 0600 的新口令，能读取的旧口令和新口令都会登记脱敏；旧口令无法读取时按上述规则停用日志。
