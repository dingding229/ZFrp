# T2 与 T3 备份回归验收矩阵

`ceff320`（导入功能合入前）已完成首轮；`422fcb3` 加入配置导入后是新的产品基线，正在重跑。状态仅对应已明确标注的提交；旧基线通过不等于新基线通过。

| 范围 | 状态 | 实际证据和剩余 |
|---|---|---|
| 原始完整 check | 未验证 | `ceff320` 的 OpenAPI 验证成功，但原始 check 在锁内同时跑测试且容器限额合计 2 核/3 GiB，不符合本任务；已中止，Go 格式、模块一致性、vet、build 随后单独完成。后端全量预编译测试和前端单测分别锁外运行；旧版测试入口运行中被编辑导致收尾报 shell 语法错误，需重新确认退出及清理。`422fcb3` 待回归。 |
| 阶段一从零登录、设备、隧道与真实流量 | 通过 | `browser-full` 在 `ceff320` 的 1440、360 两种尺寸通过；`browser-import` 在 `422fcb3` 从零执行同一流程及真实流量，1440px 通过，退出码 0。 |
| O3 翻页、轮转、泄密、吞吐与会话失效 | 通过（旧基线，模块及真实程序） | `backend-all` 中 `TestE2EStage3Logs`、`TestPositionOracleRandomAppendRotationRestartAndPagedFilters`、`TestCredentialIntervalsHistoryLiveAndSearch`、`TestPanelHeapUnderSustainedIngress`、`TestS1SessionLifecycle` 均输出 PASS；高吞吐为模块模拟 2400 行/秒而非真实 frp 压测。新基线待回归。 |
| O4 升级校验、失败回滚、中断、批量 | 部分通过（旧基线） | `TestE2EO4Upgrade` 与 `TestE2EO4PanelUpgrade`、`TestUpgradeRecoversAfterSIGKILL` 等实测 PASS；协调者告知当前 main 上 `TestE2EO4Upgrade` 已知失败，正由 Sol 排查，本任务不排查，待修复回归。 |
| S3 流量与跨日 | 通过（旧基线，真实程序及模块） | `TestE2ES3Traffic` 实际 TCP/HTTP 字节比对、跨日、断线补报、面板重启及 agent 强杀输出 PASS；累计与乱序等另由 stats 模块测试覆盖。新基线待回归。 |
| S4a 三种通知、重试、抖动、恢复与 SSRF | 通过（旧基线，模块集成） | `TestRealTransportsAndPersistentRetry` 用本地 SMTP/Telegram/Webhook 模拟接收端，`TestDebounceRecoveryRestart` 与 `TestPrivateTargets` 输出 PASS；新基线待回归。 |
| G3 新页面操作及实时更新 | 未验证 | `browser-phase2` 在 `422fcb3` 的 1440/768/360 实测页面及选项卡鼠标点击、无横向溢出通过；日志、告警与版本页 tab 缺少无障碍语义，详见 issues。更完整操作及实时更新未验证。 |
| S4b 错误备份、崩溃恢复和新面板接管 | 部分通过（旧基线） | `TestE2EStage3Restore`、`TestRestoreCrashRecovery` 等输出 PASS，测试层级为真实面板/agent 程序及模块；从实际 `d3f1553` 数据库迁移的独立测试已编写但未运行，新基线待回归。 |
| G4 多宽度、无障碍 | 未通过 |`browser-phase2` 发现日志、告警与版本页标签没有角色或焦点属性，见 issues；鼠标操作的三种宽度无横向溢出。完整辅助技术检查未完成。 |
| 总览、系统信息与实时更新 | 部分通过（旧基线） | `overview` 五台真实 agent 独立核对总览节点数、空实例数及系统信息，旧入口收尾语法错误待重跑；`TestE2EStage3Restore` 核对有真实实例/隧道时的统计。WebSocket 自动重连及无需刷新页面更新待验证。 |
| 配置导入 | 通过 | `browser-import`（`422fcb3`，驱动 `d9a1c48`）真实 frps/frpc 预览、默认停止、手动启动、TCP 流量及预览页端口冲突提示均通过，退出码 0，项目资源清理完成；桌面 1440px。 |

补充：旧基线 `backend-all` 因容器缺少 curl/GNU wget 跳过 `TestInstallScript` 和 `TestInstallCommandRefusesDowngrade`，不应宣称无遗漏的全量回归。未完成项不能算通过。

**结论：本轮未完成，不能判定通过。**
