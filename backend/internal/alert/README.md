# S4a 告警

- 渠道只回显配置的非密钥字段（Webhook 只显示主机名，不含路径、查询或端口）；完整配置按渠道 ID 加密。PATCH 省略密钥保留原值。SMTP 支持 STARTTLS、隐式 TLS 和无认证明文模式；用户名和密码只能用于 TLS。Telegram 使用 Bot API。Webhook 以十六进制 `HMAC-SHA256`（原始 JSON 请求体）发送 `X-ZFrp-Signature`，不跟随重定向或使用环境代理。不允许添加私网例外。
- 持续状态按规则和对象去重、持久化候选起始时间和未恢复记录。状态未知不代表恢复，也不能从未知期间累计新一轮持续时间。`cooldown_seconds` 限制同对象两次触发间的最小间隔，不抑制已发事件的恢复；停用或删除规则结束记录，不发送恢复。待发任务按渠道独立重试，最多五次；进程在外部接收方确认后、写入本地结果前退出时可能重发，Webhook 的 `id` 在重试时保持不变。
- `login_failed` 按全局最近十分钟的实际凭证校验失败计数（默认 5）；429、第二步验证挑战和过载不计。S1 限速后单一来源不再生成事件，高于 5 的规则不保证由单一来源触发。进程内总线不保证送达；已接收并写入的计数与 revision 状态可跨重启，未写入的瞬时信号不能补回。
- `traffic_threshold` 对指定隧道、节点、frps 或全局的入站加出站流量，用统计时区的自然日（默认）或自然月。未记录实例用 `instance_down`，对象类型 `orphan_instance`，对象键为 `节点 ID/实例 ID`。不同节点上相同的实例 ID 独立去重。

## 接线条件

基础 `Node.List`、`Instance.List`、`Tunnel.List`、`Stats.Total` 与总线已通过现有依赖引入。以下数据源未接线时，启动日志会明确提示对应能力不可用：

- O2：用 `OrphanInstances(ctx)` 的权威清单适配 `alert.Deps.Orphans`，包含等待移除确认的实例；清单中消失代表确认移除或不再上报。不要把读取失败转换为空清单。
- S3：在统计服务上暴露 `Location(ctx)`，与统计窗口的时区一致。
- S4b/O4：将模块自己的持久备份和升级状态清单适配到 `alert.Deps.Backups` / `Upgrades`，传真实 ID 和状态，不传原始错误消息。`BackupChanged` / `UpgradeChanged` 只唤醒对账；不依赖通知本身获取状态，因而可以在重启、事件漏送后重新发现失败或恢复。`failed`（以及升级 `rolled_back`）表示失败，`succeeded` 表示恢复；非终态不能提前发送恢复。
