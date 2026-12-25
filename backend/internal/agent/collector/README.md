# frps 本机采集

frp v0.72.1 的 [`server/http/controller.go`](https://github.com/fatedier/frp/blob/v0.72.1/server/http/controller.go) 和 [`pkg/metrics/mem/server.go`](https://github.com/fatedier/frp/blob/v0.72.1/pkg/metrics/mem/server.go) 定义 `/api/proxy/:type`：返回含离线代理的未分页列表、当天双向累计字节、当前连接数。代理统计被清除后该代理消失，而非返回一个零点。`DateCounter` 只向前推进自然日；同一进程内，采集队列将回拨的本地日期限制在此前观测到的最大日期。

`Source` 由 supervisor 适配：只返回运行中的 frps，使用进程代次、回环 dashboard 地址和认证信息。整个采样任一接口失败、跨越 frps 当地午夜或发现进程变更时不写入样本。跨多个统计接口并非原子快照；在代理恰好变更类型等极短时间内可能推迟到下次采样。

`Queue` 使用 `streams.json` 原子保存流状态和待发样本；删除该文件重建流时，不会补发旧流的待确认样本。`Streams` 给握手的 `InstanceReport.stream_id` 使用，`Ready` 只返回调用方指定可发送的流，每实例最多一条（连接期间新建的 frps 可用首个样本建流，已有的 frps 只可经 `hello` 换流）；收到匹配 ACK 后 `Confirm`。在重启和断线重试时保留消息 ID 与序号。发送过的批次不可覆盖；未发送的同日同进程连续快照可压缩，代理出现/消失或计数回退会保留边界。默认每 30 秒采一次。离线容量为 64 批、每批 ≤512 KiB、文件 ≤36 MiB、最多 256 条流；记录数达到上限时驱逐最早尚未发送的批次，`Dropped` 记录损失。如果全部仍在等 ACK，拒绝继续入队，不驱逐已发送项。永久移除实例且待发队列结清后可 `Forget`。

压缩后的流量归到最后保留的样本时间；中间桶可能缺失。frps 重启、日期归零或代理计数被清掉后无法从当天累计恢复两次采样之间已丢的计数。长时间离线超容量时也不能承诺一个采样周期内的误差。

接线前不要同时使用 collector 队列与 node link 的另一套流量序号/待确认队列：两处都生成序号会破坏握手绑定与幂等性。supervisor/agent、node/link 和 app 的生产注入不在本目录中。
