# 1.0.2 专项稳定性测试（隔离测试服务器）

使用独立任务资源，不在开发机编译或运行测试；远端连接从被忽略的 `deploy/test/.env` 读取。需要本机 GNU `timeout`、SSH、tar；服务器需要 Docker、Python 3、Node 基础镜像与正式产品镜像。正式镜像按固定摘要拉取，所有新资源名为 `zfrp-t3-s102-<随机128位运行令牌>-...`，并带该令牌的归属标签。容器和网络按创建返回的 ID 核验、删除；卷在挂载、读取数据库、写入数据库及删除前校验本运行标签和挂载点。无法证明归属或证据缺失时拒绝清理并保留现场。

```sh
# 预检至少 3 分钟，之后正式 20 分钟；正式四小时可将参数换为 14400。
tests/e2e/soak102/remote.sh start 1200
# 查看是否 running、failed、result-written，以及清理回执（如有）。
tests/e2e/soak102/remote.sh status
# 只收集该运行允许的文件，验证 tar 后原子替换以下本地归档。
tests/e2e/soak102/remote.sh collect
# 默认 /tmp/zfrp-102-soak-raw.tar.gz，可用 ZFRP_SOAK_ARCHIVE 自定义。
```

运行令牌保存在本机权限受限的 `/tmp/zfrp-102-soak.active`，可用 `ZFRP_SOAK_RUN` 指定历史运行；不要把令牌、连接参数、测试凭证或完整私有日志放进公开 PR。`result.json` 的 `execution_status` 表示可观测断言和证据完整性；`coverage_status` 表示预期不可取得的指标，不代表证据丢失。`cleanup.json` 的 complete 才表示核验和清理有回执；failure 或缺回执时保留现场。正式镜像不公开存活堆、goroutine 和阶段表专属内存，因此整体覆盖只能是部分；短测不评价长期增长。

升级屏障在正式计时外独立测试：正常 API 拒绝在未结束 apply 后排入升级；先用真实 API 创建有效控制命令，停止独立测试设备和面板后临时改其类型为 upgrade，经 SQLite 完整性检查后重启并核对旧 apply 未被取代；随后停机还原类型，再做完整性检查，然后恢复和清理。人工 upgrade 的载荷仍为控制命令，测试并不执行它，不能当作真实升级完成。其他停止和删除屏障通过公开 API 测试。

启动时先在独立、有限额容器内执行探测器自检：双通道完整响应应成功，TCP 空 EOF、TCP 半包、TCP 超时及 HTTP 响应中断均必须非零退出。正式采样逐次读取面板的完整节点列表，并记录操作期间允许的短暂离线；固定业务节点或非预期临时节点离线属于失败。探测线程和 Docker 事件流必须完成启动握手并干净退出；短测通过不证明长期趋势或未暴露的堆指标。
