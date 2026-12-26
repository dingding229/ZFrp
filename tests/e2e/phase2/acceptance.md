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
| G3 新页面操作及实时更新 | 部分通过 | `browser-phase2` 在 `422fcb3` 的 1440/768/360 实测页面及选项卡鼠标点击、无横向溢出通过；日志、告警与版本页 tab 缺少无障碍语义，详见 issues。`browser-monitor`（`422fcb3`）在三种宽度实际操作日志暂停/继续、过滤/历史、流量维度、告警规则弹窗、版本任务及页面发起备份；`browser-upgrade-ui` 在 `a646afe` 三种宽度验证进度与回退原因文案；仅升级列表响应为刻意注入的测试数据，不能代表真实浏览器升级任务，浏览器高频日志流畅度仍未验证。 |
| S4b 错误备份、崩溃恢复和新面板接管 | 通过（真实程序及模块） | `422fcb3` 的 `TestE2EStage3Restore`、`TestRestoreCrashRecovery` 等 PASS，测试层级为真实面板/agent 程序及模块；`migration` 在真实 `d3f1553` 初始化数据库并写入设置后替换成 `422fcb3` 面板，校验账号、设置和成功登记的自动迁移前备份，退出码 0；`portable-isolated` 在恢复前隔离设备，恢复后接通网络，五台设备 22 秒内重新上线，真实管理命令与 TCP 流量通过；旧版非隔离时五台需 887.7–889.7 秒自动上线；主线 `52944b0` 先初始化后在线恢复，五台 0.5–48.5 秒上线，管理命令及 TCP 流量通过，吊销设备仍被拒绝，详见 issues。 |
| G4 多宽度、无障碍 | 未通过 | `browser-phase2` 发现日志、告警与版本页标签没有角色或焦点属性，见 issues；主导航全部页面鼠标操作在 1440/768/360 无横向溢出（`browser-phase2`，驱动 `1f441c3`）；完整辅助技术检查未完成。 |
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
