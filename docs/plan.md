# 开发计划

## 总则

- **接口先行**：以 `api/openapi.yaml`、`docs/agent-protocol.md`、各模块 `module.go` 中的接口为准。各任务据此并行，不等对方实现。
- **一个文件只有一个负责任务。** 需要改别人的文件时，向负责人提出，不要自行修改。
- 每个任务一个分支、一个 PR。对应阶段的测试通过后才进入下一阶段的合并；标了“可提前”的任务可以先开发。
- 未完成的功能返回 501，不伪造数据。
- 新增测试与实现放在同一目录，由实现者负责；跨模块的端到端测试由 T 系列负责。

### 公共文件

| 文件 | 谁能改 | 避免冲突的方法 |
|---|---|---|
| `api/openapi.yaml`、`web/src/api/schema.d.ts` | O2 负责人（契约管理员） | 其他任务提出需求，由其单独提 PR；合并后各分支同步 |
| `backend/internal/agent/protocol/` | O1 | 同上 |
| `backend/internal/app/`、`httpapi/`、`store/*.go`、`events/`、`config/` 等基础包 | O1 | 依赖均已注入，后台任务用 `app.Runner` 自动启动，正常情况下无需修改 |
| 各模块 `module.go` 中供他人使用的接口 | 该模块负责人 | 只增不改；改签名须先通知使用方 |
| 路由 | 各模块在自己的 `Routes` 中注册 | 没有公共路由表；`app/contract_test.go` 会核对路由与 openapi 一致 |
| `backend/go.mod`、`go.sum` | O1 | 阶段 1 所需依赖已锁定；冲突时不要手工合并，合入 main 后运行 `remote.sh gen` |
| `backend/internal/deps/` | O1 | 依赖被业务代码使用后再清理，不必各自修改 |
| `web/` 全部（除 `schema.d.ts`） | Gemini | 前端内部按 G 任务划分 |
| `deploy/`、`.dockerignore` | O1（基础设施）；O5（安装与部署，限 `deploy/`） | 顺序交接 |
| `tests/e2e/` | T 系列 | |
| `docs/` | 对应内容的负责人 | 架构与协议 O1，数据库 S1 |

### 迁移编号

各任务只用自己的编号段，且只做与顺序无关的改动（新建自己的表、索引，或给自己的表加列）。
修改或回填已有数据、涉及其他模块的表时，使用 1000 以上的顺序编号，由 S1 分配，规则见 [database.md](database.md)。
0001–0007 随阶段 0 合并后不得修改。

| 编号段 | 任务 | 编号段 | 任务 |
|---|---|---|---|
| 0100–0119 | O1 | 0200–0219 | S1 |
| 0120–0139 | O2 | 0220–0239 | S2 |
| 0140–0159 | O3 | 0240–0259 | S3 |
| 0160–0179 | O4 | 0260–0279 | S4 |

### 测试服务器

本机不编译、不安装依赖。复制 `deploy/test/.env.example` 为 `deploy/test/.env`（不提交），然后：

```sh
deploy/test/remote.sh check          # 接口校验、Go 检查与测试、前端检查与构建
deploy/test/remote.sh backend        # 只检查后端
deploy/test/remote.sh image up smoke # 镜像、启动、冒烟测试
deploy/test/remote.sh down clean     # 清理本任务
```

- 首次使用新的根目录时先运行 `remote.sh init`；它只接受不存在或空的目录。
- 每个任务使用自己的子目录和 `zfrp-<任务名>` 名称，用 `ZFRP_TEST_TASK` 指定，默认由分支名生成。
  任务归当前 worktree 所有，其他 worktree 使用同名任务会被拒绝。旧版脚本建立的目录先运行一次 `remote.sh claim`。
- 同一任务同时只能有一次调用；从同步到拷回结果全程加锁，每次调用使用自己的源码快照。
- 创建、复用和清理前都核对归属：同名资源不属于本任务时，`up`、`image` 报错退出，`clean` 跳过并提示；修改脚本后用 `remote.sh selftest` 验证。
- **所有构建和重负载测试必须持有主构建锁**，脚本已用 `flock` 自动排队；只在真正构建和测试时持锁。
  锁固定在主机的 `/run/lock/zfrp-test/build.lock`，所有测试根目录共用；脚本还会先取 `<根目录>/.build.lock`，与旧版脚本互斥。
  `gen`、`fmt`、`api` 是轻量步骤，另用同目录的 `light.lock`，限 0.5 核、512 MB，不等待构建。
  自己写的命令也要按同样的顺序取锁：`flock <根目录>/.build.lock flock /run/lock/zfrp-test/build.lock <命令>`。
- 每次持锁最多用 2 核、3 GB 内存，`check` 中并行的步骤合计不超过此数；限额只针对容器，不含拉取镜像、传输文件和 Docker 自身的开销。Go 与 pnpm 的下载缓存由所有任务共用。
- 面板只绑定 `127.0.0.1`，端口在 27080–27179 中按任务自动分配，`up` 会显示；用完执行 `down`。
- 不得停止、重启或清理服务器上的其他服务，不得执行全局清理命令。

## 阶段 1：接入、进程管理、登录、隧道

目标：装好面板和两个 agent，能在界面上建立一条可用的隧道。

阶段 1 的 O1、O2、S1、S2、G1、G2、T1 **同时开工**，互不等待。

### O1 agent 连接与多节点（Opus 5.6）

- 目录：`backend/internal/node/`、`agent/link/`、`agent/state/`、`agent/agent.go`、`agent/protocol/`、基础包、`deploy/`。
- 依赖：无。S1 合并前，测试用假的 `Auditor` 和鉴权。
- 内容：注册、凭证吊销与更换、WebSocket、命令持久化与重发、事件、安装脚本与 agent 下载。
- 验收：
  - 断网、面板重启、消息重复时，命令只执行一次且最终得到结果；
  - 吊销后立即断开且无法重连；注册码过期、重用被拒；
  - 相同凭证同时连接两次时，旧连接断开并有警告事件；
  - 协议版本不兼容时明确报错。

### O2 实例、frps/frpc 与配置下发（Opus 5.6）

- 目录：`backend/internal/{instance,frps,frpc}/`、`agent/supervisor/`、`agent/frpbin/`；兼任契约管理员。
- 依赖：接口上依赖 `node.Gateway`、`frpc.ProxySource`、`instance.AssetResolver`，先用假实现；与 O1 合并后联调。
  基准版本的下载地址和校验值先写在 `frpbin` 的测试数据中，O4 完成后改为动态获取。
- 内容：渲染、修订、对账、frp 进程管理、下发与回滚。
- 验收（使用官方 frp v0.72.1）：
  - 新建 frps 和 frpc 后隧道可用；仅改隧道时 frpc 进程号不变；
  - 错误配置在 `verify` 阶段被拒，原进程不受影响；切换后失败能恢复上一份配置并继续工作；
  - 切换中途强制结束 agent，重启后状态一致；
  - 面板关闭时重启 agent，隧道自动恢复；
  - 含 `{{`、引号、换行的输入能原样生效；
  - SHA256 不符时拒绝安装。

### S1 登录与安全、存储（GPT-6.2 Sol）

- 目录：`backend/internal/{auth,settings}/`、`docs/database.md`。
- 依赖：无。**优先合并 `AuthenticateAdmin` 与 `Auditor`**，其他模块靠它们解除 501。
- 内容：初始化、登录、会话、两步验证、限速、审计、全局设置。
- 验收：
  - 没有初始化码不能创建管理员，并发初始化只有一个成功；
  - 数据库中没有明文密码、会话令牌或两步验证密钥；
  - 限速生效，且伪造 `X-Forwarded-For` 无法绕过；验证码不能重放；改密码后其他会话失效；
  - 审计中不含敏感值。

### S2 隧道与冲突检查、总览（GPT-6.2 Sol）

- 目录：`backend/internal/{tunnel,overview}/`。
- 依赖：接口上依赖 `frps.Service`、`frpc.Service`、`instance.Service`，先用假实现。
  总览中的流量与告警在 S3 完成前返回 501 会影响整页，因此**总览可以先开发，但在 S3 之后合并**。
- 内容：隧道与访问端增删改查、端口分配、冲突检查、批量操作、`ProxiesFor`、运行状态更新。
- 验收：
  - 八种类型都能生成通过官方 `verify` 的配置；
  - 两个请求同时抢同一端口时只有一个成功；
  - 允许范围、frps 自身端口、子域名、路径、负载均衡组的冲突都有明确错误码；
  - 改显示名不触发下发。

### G1 前端框架、登录与设置（Gemini Hydrogen）

- 目录：`web/` 下除 G2 列出的页面以外的公共部分：`layouts/`、`router/`、`stores/`、`components/`、`api/client.ts`、
  `api/realtime.ts`、`package.json`、lockfile，以及登录、初始化、设置页面。
- 依赖：无，按 openapi 开发。接口未完成时显示后端返回的 501 提示，不在代码中内置假数据。
- 验收：
  - 桌面端侧边栏、手机端（宽 360px）抽屉导航；深色与浅色模式；键盘可操作；
  - 401 跳转登录并在登录后返回原页面；WebSocket 断线自动重连；
  - 类型检查与构建通过。

### G2 核心业务页面（Gemini Hydrogen）

- 目录：`web/src/views/{Overview,Frps,Devices,Tunnels}View.vue` 与 `web/src/views/{overview,frps,devices,tunnels}/`。
- 依赖：G1 的布局与公共组件（先约定，可并行）。
- 验收：
  - 能完成“创建注册码 → 复制安装命令 → 新建 frps → 设备连接 → 新建隧道 → 复制访问地址”全过程；
  - 清楚区分“已保存”“下发中”“已生效”“下发失败”和“隧道错误”；
  - 隧道表单按类型显示字段，保存前检查冲突；手机端用卡片代替宽表格。

### T1 阶段 1 测试（GPT-6.1 Terra）

- 目录：`tests/e2e/`。环境搭建**现在即可进行**，用例随接口完成逐步启用。
- 环境：面板、frps 节点、两台 frpc 设备、目标服务，全部为 `zfrp-` 前缀的容器和独立网络。
- 通过条件：O1、O2、S1、S2、G1、G2 的验收项全部有自动化用例并通过；完成一次从空环境开始的完整流程；
  openapi 中阶段 1 的接口不再返回 501。

## 阶段 2：日志、流量、告警、版本管理

以下任务都可**提前开发**，只需接口而不需等阶段 1 全部完成；合并在 T1 通过之后。

| 任务 | 负责模型 | 目录 | 依赖 | 验收 |
|---|---|---|---|---|
| O3 日志与实时推送 | Opus 5.6 | `backend/internal/{logs,realtime}/`、`agent/frplog/` | O1 | 翻页无重复和遗漏，日志轮转后仍正确；token 不出现在输出中；每秒数千行时面板内存稳定；会话失效后 WebSocket 断开。`realtime` 的事件部分不依赖 O1，**可最先做** |
| O4 版本升级与回退 | Opus 5.6 | `backend/internal/release/`；在 O2 完成后修改 `agent/frpbin/`、`supervisor/`、`instance/` 中的升级部分 | O2 | 校验失败不切换；新版本启动失败时自动恢复旧版本且隧道恢复；中断后状态一致；批量时部分失败互不影响。版本列表与校验值获取**可提前** |
| S3 流量统计与总览 | GPT-6.2 Sol | `backend/internal/stats/`、`agent/collector/` | 面板侧累计逻辑无依赖，**可提前**；采集依赖 O2 | 重启、跨日、重复与乱序样本下累计正确；与实际传输量误差在一个采样周期内 |
| S4a 告警 | GPT-6.2 Sol | `backend/internal/alert/` | 渠道发送无依赖，**可提前**；规则依赖 O1、S3 的事件 | 三种渠道成功与失败重试；抖动时不重复通知；恢复通知；错误信息不含密钥；Webhook 默认拒绝访问本机与内网元数据地址 |
| G3 日志、流量、告警、版本页面 | Gemini Hydrogen | `web/src/views/{Logs,Stats,Alerts,Releases}View.vue` 及同名子目录 | 仅依赖 openapi，**可提前** | 实时日志可暂停、筛选且不卡顿；缺失数据不画成 0；升级进度与回退原因清楚；手机端可用 |
| T2 阶段 2 测试 | GPT-6.1 Terra | `tests/e2e/` | 以上全部 | 含故障注入：断网、结束进程、篡改下载内容、模拟通知服务。用例编写**可提前** |

## 阶段 3：备份恢复、完善与发布准备

| 任务 | 负责模型 | 目录 | 依赖 | 验收 |
|---|---|---|---|---|
| S4b 备份恢复 | GPT-6.2 Sol | `backend/internal/backup/` | S1。**可提前**，不依赖其他任务 | 错误口令、损坏文件、更新版本的备份不影响当前数据；恢复中途断电后可启动；恢复到新机器后节点能继续管理 |
| O5 安装与多架构 | GPT-6.2 Sol | `deploy/`、`node/` 的安装部分、`README.md`、`docs/install.md` | O1，安装脚本框架**可提前** | linux/amd64、arm64 镜像；单文件 agent 的安装、升级、卸载；systemd 服务 |
| O6 稳定性 | GPT-6.2 Sol | O 系列目录 | T2 | 100 个节点、1000 条隧道时接口响应正常；连续运行 24 小时无内存增长 |
| G4 备份页面与整体打磨 | Gemini Hydrogen | `web/` | 备份页面**可提前** | 主要页面在 360、768、1440px 下无溢出；无障碍检查通过 |
| T3 发布验收 | GPT-6.1 Terra | `tests/e2e/` | 以上全部 | 全量回归；旧版本数据库升级；按文档从零安装；安全检查（越权、跨站、注入、日志泄露）；预览并导入现有 frps/frpc 配置，核对实例、隧道和实际连通性，未导入项有明确提示 |

## 并行安排

| 模型 | 现在 | 完成后接着做 |
|---|---|---|
| Opus 5.6 | O1、O2（两个分支） | O3 的 `realtime` → O4 |
| GPT-6.2 Sol | S1（先合并鉴权与审计）、S2 | S3 的累计逻辑、S4b → S4a → 总览；O5 → O6 |
| Gemini Hydrogen | G1、G2 | G3 → G4 |
| GPT-6.1 Terra | T1 环境 | T1 用例 → T2 → T3 |

建议合并顺序：S1 → O1 → O2 → S2，前端可随时合并。
