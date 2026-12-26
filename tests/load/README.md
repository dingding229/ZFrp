# O6 规模与稳定性工具

只在独占的测试任务 `o6` 运行。按 `deploy/test/.env.example` 配置本地忽略的环境文件，不在仓库或报告中提供 SSH 参数。不要在生产库运行：模拟拓扑通过真实 API 创建，但历史造数直接写入**本次测试容器的专用数据库**：先让面板退出，持有面板数据锁再写历史，最后重启并重新确认在线节点和流量样本。

```sh
deploy/test/remote.sh image o6-build
deploy/test/remote.sh o6-scale   # 同步等待；合格线失败时仍可下载结果
deploy/test/remote.sh o6-report  # tests/load/results/，本地不入 Git
deploy/test/remote.sh o6-profile # 单独取得空闲 CPU 采样的 pprof 汇总
deploy/test/remote.sh o6-stop    # 保存报告后再删测试容器和数据

deploy/test/remote.sh o6-short   # 后台 30 分钟，自准备完成后计时
deploy/test/remote.sh o6-status # 随时查看
deploy/test/remote.sh o6-wait   # 可选，等待自然退出并输出结论
# 结束后下载报告并执行 o6-stop；最后执行 clean。
```

正式运行须获准，在最终代码上先重建 `image o6-build`，然后用 `deploy/test/remote.sh o6-soak`。30 分钟只验证运转和采样链路，不能得出 24 小时结论。样本为 JSON Lines：开始、每分钟、以及结束各采集一次；自然结束后主动停止面板和 agent，保留报告，异常则以非零退出并尽量写 `failure.json`。`o6-status` 查看退出码、OOM 与最后样本，`o6-report` 只下载白名单报告，不传数据库、密钥或诊断日志。下一次运行前先保存结果到不同位置，避免同名报告覆盖。

## 测量范围

- 一个 Go 进程经真实注册和 WebSocket 协议运行 100 个模拟节点，含 2 个 frps、118 个 frpc，创建 1000 条 TCP 隧道，不运行 frp。模拟器不持久保存在进程内的命令结果；面板重启时模拟进程仍在线等待重连。用 Go overlay 重用 `internal/agent/protocol`；`check` 编译、vet 和测试模拟器。发布镜像只构建现有的 `cmd/zfrp`，运行时另挂载两个测试二进制。
- 历史夹具：约 216 万条每隧道小时流量（当天只填已结束小时），日汇总与 30,000 条事件、30,000 条审计、4,000 条已恢复告警。历史是确定性的合成数据，不是生产采样。实时流量由模拟 frps 通过累加样本上报。
- 15 个 REST 请求形态，每种 100 次，最多五个同时请求；百分位取 nearest rank，包含完整响应读取、无自动重试。同时从五个独立会话建立浏览器协议连接（一组变更主题和一个共享日志主题；不是五个运行前端渲染的 Chromium 实例）。空闲窗口：连续 3 × 30 秒不发 REST，保留 100 台节点的心跳、状态、流量和五个会话的日志；报告各窗 CPU 以及完整 90 秒均值（合格线使用此均值）。另取独立的 30 秒面板 CPU 剖析，不污染合格线。另测批量停用 100、frps 端口变化触发批量下发、面板重启和 10% 模拟失联。报告区分 API 返回与实例收敛。
- 限额：规模 1.5 核 / 2 GB，混合 1 核 / 1.5 GB，含面板、模拟器、真实 agent/frp 的同一容器；无对外端口，全体以镜像的非 root 用户 `10001:10001` 运行。容器日志轮转 2 × 4 MB；每两秒查专用数据目录大小与文件系统空闲量，数据到 2.7 GB 或空闲小于 5 GB 取消（采样保护，不是文件系统硬配额）。构建用共享锁，负载不占构建锁。
- 混合连续运行以 3 个真实 agent、官方 frps 和两个官方 frpc 替代对应模拟角色；两条真实隧道每三秒各验证一次 1 KiB 往返。为避免混入模拟的 frps 数据，真实服务与模拟服务各用一个 frps，混合模式 100 节点、100 实例、1000 隧道。真实 agent 首次部署需要下载校验官方 frp，失败不改用模拟。短跑/长跑沿用真实设置的保留任务。
- CPU 来自面板进程累计用户态/内核态时间，除以采样间隔；RSS/FD 来自 procfs，存活堆来自最近一次 GC，另保留当前堆和 goroutine、DB/WAL 字节数。`sqlite_busy_log_lines` 只计面板可观察到的 SQLITE_BUSY / database is locked 日志行，并非 SQLite 驱动内被重试或未记录的底层争用次数。报告分记夹具准备和正式采样阶段的可见日志。
- 24h 判定：排除预热 1h，至少采到其余时间 95% 的样本；后续分成 6 个等长窗口比较中位数。5 个相邻窗口中至少 4 个上升且首尾超过阈值（RSS 8 MiB、live heap 4 MiB、goroutine/FD 各 5）视为持续增长。检查实际保留年龄、小时/日行数上界、真实流量、HTTP、日志活动；工作负载没跑起来不会判通过。文件尺寸仍可因 SQLite 页复用或 WAL checkpoint 波动，不能仅用文件尾减文件头判断泄漏。
