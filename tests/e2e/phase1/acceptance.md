# 阶段一验收矩阵

**测试基线：** 除另注外，正式面板镜像、真实 agent 与官方 frp 0.72.1 均取自产品提交 `29fc4c8`；测试驱动与记录在本 PR 分支。已合入 main `d3f1553`（页面变更），其受影响项必须单独重测，不能把旧镜像通过等同于新页面通过。下面的“未验证”包括部分通过但尚未覆盖该条完整要求；测试代码存在不代表执行通过。

## O1：接入和多节点

| 验收项 | 状态及证据 |
|---|---|
| 断网、面板重启、消息重复时命令仅执行一次并最终得到结果 | **未验证完整组合**：`agents` 实测断网重连及面板重启；`TestCommandIdempotency`、节点模块及 `TestE2EO2` 分别覆盖幂等和真实结果重放，但未在同一次跨节点故障中验证全部条件（`29fc4c8`）。 |
| 吊销后立即断开、不能重连；注册码过期、重用拒绝 | **通过**：`enrollment` 等待真实过期并测重用与吊销，`TestE2EO2` 验证真实 agent 旧凭证 401（`29fc4c8`）。 |
| 同一凭证同时连接，旧连接断开并产生警告 | **通过（模块集成）**：`node.TestDuplicateConnection` 断言关闭旧连接、警告事件和新连接可用；非两个独立 agent 进程（`29fc4c8`）。 |
| 不兼容协议明确报错 | **通过（模块集成）**：`node.TestProtocolVersion` 检查拒绝及错误事件；非真实旧版 agent（`29fc4c8`）。 |

## O2：实例、进程与配置

| 验收项 | 状态及证据 |
|---|---|
| 创建 frps/frpc 后隧道可用；仅改隧道时 frpc PID 不变 | **通过**：`TestE2ES2TunnelBinaries` 使用正式镜像提取的程序和官方 frp 测真实流量及 PID；独立镜像容器 `traffic-real` 另测真实流量（`29fc4c8`）。 |
| verify 拒绝错误配置不影响原进程；切换失败回滚后继续工作 | **通过（supervisor 集成）**：`TestInvalidConfigDoesNotTouchProcess`、`TestFailedSwitchRollsBack`；独立多容器跨模块回滚未单独验证（`29fc4c8`）。 |
| 切换中强杀 agent，重启后一致 | **通过（supervisor 集成）**：`TestKilledDuringSwitch` 对切换阶段注入中断并验证恢复；未在独立多容器面板流程中重复（`29fc4c8`）。 |
| 面板关闭时重启 agent，隧道恢复 | **通过**：`TestE2ES2TunnelBinaries` 核对面板关闭时重启 agent 后 TCP、HTTP、STCP 流量恢复（`29fc4c8`）。 |
| `{{`、引号、换行原样生效 | **通过（supervisor 集成）**：`TestSpecialCharactersReachFrpUnchanged` 通过真实 frp 的 HTTP 认证及配置查询检查原值；未经过面板 API（`29fc4c8`）。 |
| SHA256 不符拒绝安装 | **通过**：`agent/frpbin.TestEnsureRejectsChecksumMismatch`（`29fc4c8`）。 |

补充：`lifecycle-real` 在隔离容器真实验证 frps/frpc 新建、修改、启停、重启、杀进程恢复、端口冲突、离线修改后重连生效及删除（`29fc4c8`）。

## S1：登录与安全

| 验收项 | 状态及证据 |
|---|---|
| 初始化码必需，并发初始化只有一个成功 | **通过**：正式镜像 `auth` 与 `auth.TestSetupRequiresCodeAndHasSingleWinner`（`29fc4c8`）。 |
| 数据库没有明文密码、会话 token、两步密钥 | **通过（已知测试值）**：`auth` 与 `secrets` 检查数据库及 WAL；扫描并非对所有可能秘密的穷举（`29fc4c8`）。 |
| 限速、转发头伪造、验证码重放、改密后其他会话失效 | **通过**：`auth`、隔离代理套件和 `security`（`29fc4c8`）。 |
| 审计无敏感值 | **通过（已知测试值）**：`auth`、`security`、`secrets`；不代表所有未枚举的秘密和日志都已扫描（`29fc4c8`）。 |

## S2：隧道与冲突

| 验收项 | 状态及证据 |
|---|---|
| 八种类型配置通过官方 verify | **通过**：`tunnel.TestOfficialFRPCVerify` 八种类型均通过（`29fc4c8`）。 |
| 同一端口并发争抢只有一个成功 | **通过**：`tunnel.TestConcurrentPortClaims`（`29fc4c8`）。 |
| 范围、frps 自身端口、子域名、路径和负载均衡组冲突错误码 | **通过（模块集成）**：`tunnel.TestConflictCodesAndGrouping` 等；`traffic-real` 另测保存冲突与整组修改（`29fc4c8`）。 |
| 修改显示名不触发下发 | **通过（模块集成）**：`tunnel.TestRenameSecretsVisitorCascadeAndAtomicRollback`（`29fc4c8`）。 |

补充：`traffic-real` 验证 TCP、UDP、HTTP、HTTPS、STCP 真实流量、访问端和批量操作；`xtcp` 在同机隔离容器中真实传输成功，不证明跨主机复杂 NAT；`cross` 覆盖 hybrid 设备离线解除管理、重新接入与手动移除遗留实例（均 `29fc4c8`）。

## G1：框架、登录与设置

| 验收项 | 状态及证据 |
|---|---|
| 桌面侧边栏、360px 抽屉、深浅色与键盘 | **未验证完整项**：`browser-full` 覆盖两种尺寸、一次主题切换及基本键盘；未完整核查侧边栏/抽屉和全部键盘操作（`29fc4c8`）。 |
| 401 跳登录并返回原页；WebSocket 断线重连 | **未验证完整项**：`browser-full` 验证失效后恢复原页；`/api/v1/ws` 已知 501，按协调者指示暂不作为本阶段缺陷，重连待日志模块完成（`29fc4c8`）。 |
| 类型检查与构建 | **通过**：`d3f1553` 正式镜像生产构建、`typecheck` 均退出码 0；`web-tests` 21 项通过（含 #25 解除管理规则测试）。 |

## G2：核心业务页面

| 验收项 | 状态及证据 |
|---|---|
| 注册码、复制安装命令、建 frps、设备连接、建隧道、复制访问地址的完整流程 | **未验证完整项**：`browser-full` 在桌面和 360px 从页面创建注册码、接入真实 agent、创建 frps/frpc/HTTP 隧道并打开访问地址，但未验证两个复制按钮的真实剪贴板结果（`29fc4c8`）。 |
| 区分已保存、下发中、已生效、下发失败和隧道错误 | **未验证完整项**：`browser-offline` 覆盖离线已保存与重连生效，未逐一构造失败及错误状态（`29fc4c8`）。 |
| 表单按类型显示、保存前检查冲突；手机卡片 | **未验证完整项**：`browser-ops` 验证域名冲突、桌面/手机操作；没有逐一检查所有类型和手机卡片布局（`29fc4c8`）。 |

补充：`browser-offline` 在 `d3f1553` 的 1440px 与 360px 均通过真实设备离线修改、解除管理及节点删除：先验证存在实例时删除返回 409，解除管理后确认遗留实例数量、节点删除及遗留接口 404，且真实 frpc 仍运行；退出码 0，项目资源清理检查通过。`browser-ops` 验证编辑、非重叠并发合并、批量停用/启用、确认文本与流量；`browser-deletes` 的加强版在两种尺寸验证占用中 frps 删除被拒、批量删除及实例删除（`29fc4c8`，驱动 `4ffb996`，退出码 0）。`browser-controls` 加强版在 `d3f1553` 的两种尺寸均通过：断言重启返回 202、启停状态与真实流量，退出码 0，项目资源清理检查通过。

## T1 结论、已知待完成与产品问题

**阶段一尚不能判定通过。** 空环境真实浏览器核心流程已执行，但上表仍有未验证项，且阶段一接口未做全面成功路径的逐项覆盖。`api-surface` 对 `29fc4c8` 的 47 个安全读/负向探针中，其余 45 个无 5xx；不存在资源返回 404 不能证明所有正常路径非 501。

`GET /overview` 与 `GET /system/info` 实测 501，协调者明确两项随阶段三交付，**阶段一已知未完成、不计失败**；探针保留，阶段三必须验证两项返回 200。`GET /api/v1/ws` 的 501 是已明确暂缓事项。**除此之外，本轮未确认新的产品缺陷**；范围与复现见 [issues.md](issues.md)。

每个套件在独立项目标签下清理容器、网络和卷；可复用 T1 镜像与编译产物在测试期间保留，结束时按所有权清理。
