# T2 与 T3 备份回归验收矩阵

`ceff320`（导入功能合入前）已完成首轮；`422fcb3` 加入配置导入后完成主要回归。升级修复已合入 `a646afe`，对应完整后端回归已通过。状态仅对应已明确标注的提交；旧基线通过不等于新基线通过。

| 范围 | 状态 | 实际证据和剩余 |
|---|---|---|
| 原始完整 check | 未验证 | `ceff320` 的 OpenAPI 验证成功，但原始 check 在锁内同时跑测试且容器限额合计 2 核/3 GiB，不符合本任务；已中止，`a646afe` 的 `build-check` 完成 Go 格式、模块一致性、vet 和 build，`typecheck` 与前端 62 项单测同版本通过；`backend-all` 在 `a646afe` 退出 0，全部二进制 E2E 用例包括升级已通过。`a646afe` 的 OpenAPI 校验及类型生成一致性检查通过；`a646afe` 原回归容器缺少 curl/GNU wget 而跳过的 `TestInstallScript` 和 `TestInstallCommandRefusesDowngrade` 已在安装依赖的受限容器单独运行且均 PASS。标准 check 原样命令未通过，按同一 `a646afe` 基线将相应步骤分拆执行，全部实际通过。 |
| 阶段一从零登录、设备、隧道与真实流量 | 通过 | `browser-full` 在 `ceff320` 的 1440、360 两种尺寸通过；`browser-import` 在 `422fcb3` 从零执行同一流程及真实流量，1440px 通过，退出码 0。 |
| O3 翻页、轮转、泄密、吞吐与会话失效 | 通过（模块及真实程序） | `backend-known` 在 `422fcb3` 的 `TestE2EStage3Logs`、`TestPositionOracleRandomAppendRotationRestartAndPagedFilters`、`TestCredentialIntervalsHistoryLiveAndSearch`、`TestPanelHeapUnderSustainedIngress`、`TestS1SessionLifecycle` 均 PASS；高吞吐为模块模拟 2400 行/秒而非真实 frp 压测。 |
| O4 升级校验、失败回滚、中断、批量 | 通过（真实程序及模块） | `422fcb3` 的 `TestE2EO4PanelUpgrade`、`TestUpgradeRecoversAfterSIGKILL` 和批量模块用例通过；上游修复合入后 `upgrade-only` 在 `a646afe` 的 `TestE2EO4Upgrade` PASS，官方 0.72.0 → 0.72.1、校验失败、启动失败回滚及真实隧道均验证。 |
| S3 流量与跨日 | 通过（真实程序及模块） | `422fcb3` 的 `TestE2ES3Traffic` 实际 TCP/HTTP 字节比对、跨日、断线补报、面板重启及 agent 强杀输出 PASS；累计与乱序等另由 stats 模块测试覆盖。 |
| S4a 三种通知、重试、抖动、恢复与 SSRF | 通过（模块集成） | `422fcb3` 的 `TestRealTransportsAndPersistentRetry` 用本地 SMTP/Telegram/Webhook 模拟接收端，`TestDebounceRecoveryRestart` 与 `TestPrivateTargets` 输出 PASS。 |
| G3 新页面操作及实时更新 | 部分通过 | `422fcb3` 的 `browser-monitor` 覆盖真实面板主要操作；`4dafb8b` 的 `browser-final` 在三种宽度验证标签键盘、合成高频日志和会话失效，详见末尾。768px 告警表滚动区有无障碍失败；高频日志由测试写入真实 agent 文件，非真实 frp 高速业务输出。 |
| S4b 错误备份、崩溃恢复和新面板接管 | 通过（真实程序及模块） | `422fcb3` 的 `TestE2EStage3Restore`、`TestRestoreCrashRecovery` 等 PASS，测试层级为真实面板/agent 程序及模块；`migration` 在真实 `d3f1553` 初始化数据库并写入设置后替换成 `422fcb3` 面板，校验账号、设置和成功登记的自动迁移前备份，退出码 0；`portable-isolated` 在恢复前隔离设备，恢复后接通网络，五台设备 22 秒内重新上线，真实管理命令与 TCP 流量通过；旧版非隔离时五台需 887.7–889.7 秒自动上线；主线 `52944b0` 先初始化后在线恢复，五台 0.5–48.5 秒上线，管理命令及 TCP 流量通过，吊销设备仍被拒绝，详见 issues。 |
| G4 多宽度、无障碍 | 未通过 | `4dafb8b` 的 `browser-final` 三种宽度标签语义与键盘通过，但 768px 告警记录空表滚动区 axe serious；所有宽度公共头部 region 为 moderate，见 issues。屏幕阅读器实机和其他页面完整无障碍未验证。 |
| 总览、系统信息与实时更新 | 通过（真实面板与浏览器） | `TestE2EStage3Restore` 在 `422fcb3` 核对真实实例、隧道和总览；`browser-phase2` 在真实面板上验证 WebSocket 人为断开后重连、API 创建备份后页面无需刷新出现、注销后连接关闭。`overview` 在 `422fcb3` 的独立五 agent 环境核对节点计数、空实例和系统信息，退出码 0。 |
| 配置导入 | 通过 | `browser-import`（`422fcb3`，驱动 `d9a1c48`）真实 frps/frpc 预览、默认停止、手动启动、TCP 流量及预览页端口冲突提示均通过，退出码 0，项目资源清理完成；桌面 1440px。 |

补充：`backend-all` 在 `a646afe` 实际运行并通过全部二进制 E2E；容器缺工具跳过的两个安装用例已在同一版本单独运行通过。未完成项不能算通过。

**结论：本轮尚未通过。** 恢复重连问题已在主线复测通过；G4 标签无障碍问题及浏览器高频日志流畅度待 #33 合入后复测。

## 资源与待复测

测试结束后仅删除已校验归属的 T2 容器、网络、卷、镜像及编译产物；核验 T2 容器、网络、卷、镜像和临时构建/测试目录为空。共享缓存及基础镜像未清理，T2 串行锁文件保留。`build-server.sh` 的锁排队已实测两种锁占用方向，取消等待后临时资源清理通过；恢复重连修复已在主线复测；标签无障碍修复合入后仍需重测。

## PR #35 恢复回归（未合入主线）

正式镜像与五台真实 agent 均为 `f170ab0`，测试从恢复后验证探针启动计时。未初始化的新面板直接对设备握手返回 503，随后离线恢复备份：frpc3 0.9 秒、frps2 0.9 秒、frpc2 4.9 秒、frpc1 10.9 秒、frps1 10.9 秒在线。先初始化管理员并确认五台设备均收到凭证拒绝，再在线恢复：frpc2 4.6 秒、frpc3 4.6 秒、frps1 10.7 秒、frpc1 16.7 秒、frps2 16.7 秒在线；两种场景均验证真实管理命令与 TCP 流量，吊销设备后拒绝连接并离线，套件退出码 0。

构建锁排队在真实服务器上按两个相反锁占用方向验证：等待其中一把锁期间另一把锁可用，取消等待后的临时资源已清除；锁空闲时 `f170ab0` 正式镜像和测试程序构建通过。首次构建因 SSH 断开中断，确认资源未遗留后重跑成功；不将中断计为产品失败。

## 主线恢复与脚本安装复测

产品 `52944b0`（含 #34、#35）使用正式镜像：`pr35-initialized` 在先启动新面板并初始化管理员、设备先收到凭证拒绝后恢复，五台设备从恢复验证开始分别在 0.5、4.5、22.5、22.5、48.5 秒重新上线；实际控制、TCP 流量及吊销拒绝均通过。`installed-agent` 在独立容器运行面板提供的安装脚本，下载官方面板提供的 agent 并使用生成的注册信息真实接入；核对持久身份及进程确为安装产物，两套件均退出码 0。该安装使用容器内 `DESTDIR`，未操作或验证宿主 systemd。

## 日志用例间歇超时排查

产品 `23e7b7e` 的正式程序在 0.35 核重现：未插桩首轮失败、插桩重复 20 次中 2 次失败；1.5 核插桩 20/20 通过。失败现场保存了面板和设备日志、goroutine 栈，进一步确认目标 marker 在活动文件和轮转文件中均不存在；问题为测试外部写入与 frp 非追加文件句柄竞争，详见 issues。测试修复 `6155a87` 对应产品主线 `4dafb8b`，0.35 核、2 GiB 运行 `logs-limited` 20/20 通过、退出 0，未增加 WebSocket 读取超时。

## #33 合入后的真实浏览器复测

产品 `4dafb8b`，测试构建 `6155a87`，`browser-final` 使用真实面板、真实 frps/frpc 和 TCP 目标，三种宽度各新建环境。日志、告警、frp 版本页面的标签角色、焦点、选中、关联面板、Home/End 和左右方向键在 1440、768、360 均通过；axe-core 4.10 扫描覆盖上述三页和三种宽度：768px 告警空表的横向滚动区出现 serious `scrollable-region-focusable`，其余两宽无 serious/critical，所有宽度均有公共头部 moderate `region`，详见 issues。整套 `browser-final` 因 768px 扫描失败退出 1，因此 G4 **仍未通过**，不能据此宣称 #31 已达到合并条件。

每种宽度在真实 agent 的日志文件注入 15,000 行模拟高频日志，文件实际保留 14,994 行；浏览器验证滚动窗口上限或丢弃提示可见、暂停/继续可操作。10 秒 requestAnimationFrame 采样分别为 1440px 599 帧、最大间隔 50ms；768px 595 帧、83.3ms；360px 598 帧、50ms。这是受限单次合成负载而非真实 frp 产生数千条业务日志的性能保证。

在另一浏览器会话修改密码使原会话失效，原页面持有未提交导入草稿时，1440、768、360 分别在约 887、989、1006ms 返回登录页，显示导入内容需要重新填写，草稿输入不再存在。只验证以上真实浏览器路径；尚未做屏幕阅读器实机检查，也未证明所有页面的完整无障碍性。
