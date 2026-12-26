# 设备连接扩展接口

注册 `Handle`、`HandleTransient`、`Reports`、`PrepareHello`、`OnAck` 和能力须在 `Run` 之前完成。接口本身不启动采集器，也不管理日志文件。

## 日志

```go
type SessionSend func(context.Context, protocol.Type, any) error
type TransientCommandFunc func(context.Context, protocol.Envelope, SessionSend) (any, func(bool), error)
func (*Link) HandleTransient(protocol.Type, TransientCommandFunc)
```

`logs.subscribe` 用 `HandleTransient` 注册。它在处理函数成功返回且对应的成功 `result` 已经写到原连接后，用 `afterResult(true)` 启动推送。处理函数返回错误时不调用回调；如果已经返回了回调但结果编码失败、超限、panic 或写入失败，则只调用一次 `afterResult(false)`。处理函数自身 panic 时没有可调用的返回值。写成功不代表面板已经处理或确认。回调应尽快返回，不能在此长期跑推送循环。

`logs.unsubscribe` 可以继续用 `Handle`，和 `logs.subscribe` 共用同一条串行队列；`logs.query` 仍使用独立的有界并发队列。处理函数收到的会话 context 在原连接结束时取消，不在 `result` 写出后取消。`SessionSend` 不查找新连接，受原会话、调用方 context 和默认 30 秒写入时限共同限制。取消正在写的 WebSocket 帧可能关闭原连接。不传递浏览器单条查询的取消信号。

## 流量

```go
func (*Link) PrepareHello(func([]protocol.InstanceReport) ([]protocol.InstanceReport, error))
func (*Link) TrafficSession() (TrafficSession, bool)
func (TrafficSession) Done() <-chan struct{}
func (TrafficSession) AnnouncedStreams() map[string]string
func (TrafficSession) SendBatch(context.Context, protocol.Envelope) error
func (*Link) OnAck(func(TrafficSession, string))
func (TrafficSession) RequestReconnect() bool
```

- 在 `Reports` 提供完整 frps 清单；在 `PrepareHello` 适配 collector 的 `Queue.PrepareHello`，返回准备好的报告（不使用它另外返回的绑定映射）。准备失败时记录错误并发送原报告。准备函数不参与周期状态上报。`streams.json`、样本 ID、序号、重发和确认落盘均由 collector 管理；原有持久事件 outbox 不变。
- 读取 `TrafficSession()` 得到收到 `welcome` 后的连接快照。把同一个快照的 `AnnouncedStreams()` 传给 `Queue.Ready`，再用该快照的 `SendBatch` 发送返回的原始信封。映射是本次 `hello` 实际宣告的 frps 绑定的副本；即使期间重连，它也不会变成下一次连接的映射。旧快照发送返回 `ErrOffline`，不会改送新连接。`SendBatch` 成功只表示写出，不能据此清除样本。
- `OnAck` 收到 ACK 的会话和原始消息 ID，凭证更换和事件 outbox 自己处理匹配的 ACK。剩余 ACK 由使用方交给 `Queue.Confirm`，忽略未知或重复 ID；ACK 在线上不带消息类型。回调在读循环中执行，不要等待另一帧，可以把通知交给自己的队列。
- `Queue.RequestReconnect` 判定需重连时，对该快照调用 `RequestReconnect`。过期会话请求无效；同一 Link 内两次接受至少间隔 30 秒，接受后仍走正常退避。返回 `false` 时请勿假定已重连。

面板侧 `node.ConnectionFromContext(ctx) (node.Connection, bool)` 供 `OnConnect` 和 `Handle` 比较同一连接；`Connection.Done() <-chan struct{}` 在连接的工作期结束时关闭，而不是在单个回调返回或超时时关闭。握手失败后的重试记录可以用 `node.Connection` 作键并在 `Done` 清理。事务写入仍要用当次回调的 context 和 `WithCurrentConnection` 检查；保存的身份不能替代连接检查。统计对账应注册 `node.Optional`，并响应传入 context 的取消。
