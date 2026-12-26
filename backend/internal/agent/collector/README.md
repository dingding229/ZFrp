# frps 本机采集

frp v0.72.1 的 [`server/http/controller.go`](https://github.com/fatedier/frp/blob/v0.72.1/server/http/controller.go) 和 [`pkg/metrics/mem/server.go`](https://github.com/fatedier/frp/blob/v0.72.1/pkg/metrics/mem/server.go) 定义 `/api/proxy/:type`：返回含离线代理的未分页列表、当天双向累计字节、当前连接数。被清除统计的代理从列表消失，不代表测得零；旧连接结束后出现的负连接数按零处理。`DateCounter` 只向前推进自然日，同一进程内回拨后的采集日期沿用已观测的最大日期。

`Source` 由 supervisor 适配，使用实际进程代次、启动时固定的时区、回环 dashboard 地址和认证信息。任一接口失败、跨 frps 当地午夜或进程变更时丢弃整次采样，不产生假零。不同代理类型的列表不是原子快照。

**接线：** agent 通过 supervisor 枚举 frps 的本机管理接口，`PrepareHello` 用完整实例清单填充流 ID（包括已停止的 frps）。发送方使用当次连接实际宣告的流绑定，未确认批次按原消息 ID 重发；只处理对应发送会话的 ACK。出现未宣告的待发流时请求新握手；只有 link 接受请求，队列才标记已请求，受限频拒绝后仍会重试。打开队列失败只停用流量采集，并上报一次节点事件，不影响 frp 和面板连接。实例完成移除后清理其流与不可再归属的待发样本；被拒绝的新流不会影响已有流上报。

上限为 64 批、单批 ≤512 KiB、文件 ≤36 MiB、最多 256 条流。已发批次保留到 ACK，未发的同日同进程快照可压缩；观察到的代理出现、消失或计数回退保留边界。总容量不足时，优先驱逐占用最多的实例的最旧未发样本；若全部待 ACK，则拒绝新样本。容量损失计数持久化并限频上报。极端离线积压仍可能丢失自然日或进程代次边界；压缩后的流量归到最后保留的样本桶。删除 `streams.json` 会同时放弃旧流待确认样本。

**frp 自身的计数限制：** [`server/proxy/proxy.go`](https://github.com/fatedier/frp/blob/v0.72.1/server/proxy/proxy.go) 在 TCP 等连接结束时计入字节；[HTTP](https://github.com/fatedier/frp/blob/v0.72.1/server/proxy/http.go) 在工作连接关闭时计入。长连接传输中可显示实测 0，关闭时才整体计入，归到之后的采样桶。frps 重启会丢失尚未结束的连接内全部未计字节，以及已计但未采到的增量。UDP 按包计数；XTCP 直连不经过 frps，因此面板不会显示这部分流量。**一个采样周期内的误差**只适用于已被 frps 计入且及时采样的流量，不适用于未关闭的长连接、进程重启丢失的计数或 XTCP 直连。
