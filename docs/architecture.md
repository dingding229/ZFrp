# 架构

ZFrp 是 frp 的可视化管理面板，单管理员。不修改 frp 源码，只管理官方 frps/frpc 程序。

```
浏览器 ──HTTPS──▶ zfrp server（面板：API + 前端静态文件 + SQLite）
                       ▲
                       │ WebSocket，由 agent 主动建立
          ┌────────────┴────────────┐
     zfrp agent                 zfrp agent
     └─ frps 进程（公网服务器）  └─ frpc 进程（内网设备，每台 frps 一个）
```

- 同一个程序、同一个镜像，用子命令区分：`zfrp server` 与 `zfrp agent`。
- 设备不开放管理端口。frp 自带的管理接口只监听 `127.0.0.1`，由本机 agent 使用。
- 面板离线时隧道继续工作；agent 重启后直接用本地保存的配置拉起 frp，不等待面板。

## 核心概念

| 名称 | 含义 |
|---|---|
| 节点（node） | 一台装了 agent 的机器，用途为 frps、frpc 或两者兼有 |
| 实例（instance） | 节点上的一个 frps 或 frpc 进程，有期望状态、版本和配置修订 |
| 修订（revision） | 一次完整的下发内容，按实例从 1 递增，写入后不变 |
| 隧道（tunnel） | frpc 的一个代理。frp 中的代理名固定为隧道 ID，改显示名不断线、不影响统计 |
| 访问端（visitor） | 访问 stcp、sudp、xtcp 隧道的一侧 |

一台设备要连多台 frps 时，每台 frps 对应一个独立的 frpc 实例，互不影响。

## 模块

后端位于 `backend/internal/`。

| 模块 | 职责 | 数据表 |
|---|---|---|
| `auth` | 登录、会话、两步验证、审计 | `admin` `admin_recovery_codes` `sessions` `login_attempts` `audit_logs` |
| `settings` | 可在界面修改的全局设置 | `settings` |
| `node` | 节点、注册、凭证、agent 连接、命令、事件 | `nodes` `node_credentials` `enrollments` `node_commands` `node_events` |
| `instance` | 实例状态、修订、下发与对账 | `instances` `orphan_instances` `config_revisions` |
| `frps` | frps 参数与配置渲染 | `frps_servers` `frps_allow_ports` |
| `frpc` | frpc 公共参数与配置渲染 | `frpc_clients` |
| `tunnel` | 隧道、访问端、冲突检查 | `tunnels` `tunnel_domains` `visitors` |
| `logs` | 从 agent 读取和转发 frp 日志 | 无 |
| `stats` | 流量累计与查询 | `traffic_streams` `traffic_cursors` `traffic_hourly` `traffic_daily` |
| `alert` | 告警规则、渠道、发送 | `alert_*` |
| `backup` | 备份、定时、恢复 | `backups` `backup_schedule` |
| `release` | frp 官方版本、校验值、版本切换任务 | `frp_releases` `frp_release_assets` `frp_release_refresh` `frp_release_issues` `upgrade_jobs` `upgrade_job_items` `upgrade_item_runs` |
| `overview` | 总览汇总，只读 | 无 |
| `realtime` | 把进程内事件转发给浏览器 | 无 |
| `agent` | 节点程序；`agent/protocol` 为双方共用的消息类型 | 无（使用本地文件） |

基础包：`app`（组装与启停）、`httpapi`（路由、鉴权入口、错误格式、静态文件）、`store`（SQLite、迁移）、
`secret`（加密）、`events`（事件总线）、`config`、`logging`、`apierr`、`id`、`version`、`deps`（锁定依赖）。

相对最初目录增加了 `instance`、`settings`、`overview`、`realtime` 和上述基础包：frps 与 frpc 的启停、修订、下发完全相同，
抽成 `instance` 可避免写两遍；其余是为了让每张表、每个文件只有一个负责模块。

### 依赖方向

只能依赖箭头左侧的模块，不允许反向或循环（Go 编译器会拒绝循环导入）：

```
基础包 → auth → settings → node → instance → frps → frpc → tunnel → stats → alert → overview
                              node、instance、realtime → logs
                              settings、node、instance → release
                              settings → backup
```

需要反向调用时，由被依赖方定义接口，`app` 在启动时注入：

| 接口 | 定义在 | 实现者 | 用途 |
|---|---|---|---|
| `instance.Renderer` | instance | frps、frpc | 生成配置 |
| `instance.AssetResolver` | instance | release | 下载地址与官方校验值 |
| `frpc.ProxySource` | frpc | tunnel | 提供隧道与访问端配置 |
| `realtime.LogStreamer` | realtime | logs | 实时日志 |

规则：

1. 不直接读写其他模块的表，只调用其接口。需要同一事务时，把 `store.Querier` 传过去。
2. `events` 只作通知，可能丢失；可靠数据先写库。事件在事务提交后发布。
3. 每个模块在自己的 `Routes` 中注册路由，并声明鉴权方式（`Public`、`Admin`、`Agent`），没有默认值。
4. 需要后台任务的模块实现 `app.Runner`（`Run(ctx) error`），`app` 会自动启动，无需修改 `app`。

## 关键流程

### 注册

1. 管理员创建注册码（默认 30 分钟有效，只显示一次，库中只存哈希）。
2. agent 生成 32 字节随机密钥并先写盘，再把注册码和密钥的 SHA-256 提交给面板。
3. 面板创建节点、保存哈希，返回节点 ID。响应丢失时，用相同内容重试得到相同结果。
4. agent 以 `<node_id>.<secret>` 建立 WebSocket。

密钥原文不在注册时传输，面板数据库泄露也不能冒充节点。

### 配置下发与回滚

1. 业务模块在一个事务里改自己的表，并调用 `instance.RequestDeploy`。
2. `instance` 合并短时间内的多次请求，调用 `Renderer` 生成完整配置，写成新修订并创建命令。
   渲染结果与当前修订一致则不下发。
3. 在线则立即发送；离线则等重连。尚未发送的较旧修订标记为 `superseded`，
   但不跨越中间的启停、移除或升级命令。
4. agent 依次执行：
   1. 核对摘要与修订号；
   2. 写入候选配置，用目标版本的 `frps/frpc verify` 校验。失败则结束，运行中的进程不受影响；
   3. 先持久记录旧配置、旧版本和旧期望状态，再切换（切换日志见 [agent-protocol.md](agent-protocol.md)）；
   4. 生效：frpc 仅隧道或访问端变化时调用 `/api/reload`；frpc 公共字段变化、frps 任何变化都重启进程；
   5. 健康检查：进程稳定运行、本地接口可用；frpc 还需已登录 frps（frps 不可达不算失败，见下）；
   6. 失败则恢复备份并重新生效，返回 `rolled_back`；恢复也失败返回 `rollback_failed`。
5. 面板更新修订状态。失败后不自动重试同一修订，由管理员修改或点“重新下发”；
   唯一例外是 `interrupted`（agent 中途重启，与配置无关），自动以新修订重试一次。

**一次改动可能影响多个 frpc。** 删除或修改隧道会影响指向它的访问端，这些访问端可能在其他设备上。
必须在同一事务中先查出全部受影响的 frpc（隧道所属的，加上所有目标为它的访问端所属的），
再执行删除或修改，最后对每一个调用 `RequestDeploy`。先删后查会因级联删除而漏掉其他设备。

判断标准：

- **reload 返回 200 不代表已生效。** 实测 v0.72.1 修改 `serverPort` 后 reload 返回 200，但没有重新连接，
  因此公共字段一律重启。
- **单条隧道失败不回滚整份配置。** 例如端口被 frps 拒绝时，`/api/status` 中该条为 `start error`，其余正常。
  此时修订算已应用，错误显示在该隧道上，避免一条隧道的问题撤销其他隧道的改动。
- **frps 不可达不回滚。** 只要新旧配置的服务器地址、端口、协议和 token 相同，连接失败就与本次修改无关。
  这些字段有变化且新配置在期限内无法登录时才回滚。

### 配置渲染

- 使用 frp 支持的 JSON 格式，由 `encoding/json` 生成，不拼接字符串。
- frp 加载配置前会先当作 Go 模板渲染。用户输入中的 `{{` 必须写成 `\u007b\u007b`；
  已用官方程序验证，未转义时会被当作模板执行。agent 在写文件前统一处理。
- `strictConfig` 保持开启，未知字段直接报错。
- 面板负责业务字段；agent 补充本机字段：`webServer`（127.0.0.1、随机端口和口令）、`log`、
  `auth.tokenSource`（指向 0600 权限的 token 文件）、frpc 的 `loginFailExit=false`。

### 版本升级与回退

1. 面板从 frp 官方 Release 获取版本与 `frp_sha256_checksums.txt`。
2. 每个实例依次：下载 → 核对 SHA256 → 解压到独立版本目录 → 用新版本 `verify` 当前配置 → 切换并启动 → 健康检查。
3. 切换后失败则恢复旧版本和旧配置，状态为 `rolled_back`。旧版本目录至少保留一个。
4. 可设置下载镜像前缀，但校验值始终取自官方，镜像被篡改会被发现。
5. 降级走同一流程。未测试过的版本需要用户明确确认。

### 流量统计

frps 的流量计数保存在内存中，按该进程启动时的本机时区计算日期，到零点或重启时归零。agent 定期上报当日累计值、日期和进程启动标识，
面板与上次样本比较：日期和标识都相同且数值未变小时取差值，否则取当前值。
样本按 agent 持久保存的序号去重和排序，设备时钟回拨不会丢数据；去重、游标、汇总在同一事务中更新，提交后才回复 ack。
TCP 等长连接在关闭时才计入字节，HTTP 在工作连接关闭时计入。关闭前面板看不到这部分流量；frps 重启会丢失尚未关闭连接的全部未计字节。
最后一次采样至重启或零点之间已经计入、但尚未采集的增量也会丢失。一个采样周期的误差上限仅适用于 frps 已计入且能及时采样的流量。

### 备份与恢复

- 备份包含数据库快照（`VACUUM INTO`）和主密钥，用管理员输入的口令经 argon2id 派生密钥后加密。
- `pre_restore`、`pre_migration` 自动备份无人输入口令，用主密钥加密，只能在本机恢复。
- 恢复：完整校验 → 备份当前数据 → 写入 `restore-pending` → 面板在进程内重启 → 打开数据库前替换文件。
- 恢复时把数据库中所有未结束的命令标记为 `expired`，不重发备份时刻的旧命令；
  同一事务中把所有 `pending` 凭证改为 `revoked`，因为对应的更换命令已经结束。
- 恢复后，备份之后接入或更换过凭证的节点需要重新注册。面板按 agent 上报的最大序号和修订号提高自己的计数，再重新下发。
- 备份之后新建的实例在面板中没有记录，但仍在设备上运行。它们列为“未记录的实例”，由管理员确认后才移除，不会自动删除。

## 安全设计

| 项目 | 做法 |
|---|---|
| 初始化 | 必须提供启动日志中的一次性随机初始化码，或自行设置的 `ZFRP_SETUP_TOKEN`（至少 16 个字符的随机值），防止他人抢先创建管理员 |
| 密码 | argon2id |
| 会话 | 随机令牌，库中只存 SHA-256；HttpOnly、SameSite=Strict，对外地址为 HTTPS 时带 Secure；改密码后其他会话失效 |
| 登录保护 | 按来源 IP 限速；可选 TOTP 与一次性恢复码，验证码不可重复使用 |
| 跨站请求 | 拒绝浏览器的跨站写请求；WebSocket 用相同规则核对 Origin，见“对外地址” |
| 真实 IP | 仅当直接来源在 `ZFRP_TRUSTED_PROXIES` 中才采用 `X-Forwarded-For` |
| 隧道的头 | 请求头、响应头的值可能是密钥，一律加密存储、只写不读，接口、修订详情和审计只显示名称 |
| 敏感字段 | AES-256-GCM，附带用途标识防止密文挪用；主密钥为 `secret.key`（0600） |
| 主密钥缺失 | 数据库已存在但密钥不在时拒绝启动，不会生成新密钥 |
| 数据目录 | 面板运行期间独占加锁，第二个进程直接报错退出 |
| 节点凭证 | 每台独立，可单独吊销；默认要求 HTTPS |
| 日志 | 按字段名脱敏；不记录查询参数与请求体；frp 日志由 agent 脱敏后再上传 |
| frp 程序 | 核对官方 SHA256 后才解压，解压时拒绝越界路径与链接 |
| 容器 | 默认以 UID/GID `10001` 运行；镜像入口初始化空数据目录后放弃能力。只读根文件系统等设置见[可选加固](install.md#可选容器加固) |

**吊销节点凭证不等于断开隧道。** 设备仍持有 frp token。要彻底阻止一台设备，应同时更换对应 frps 的 token。

### 对外地址

`ZFRP_PUBLIC_URL` 是浏览器访问面板的地址，不含路径。

| | 已设置 | 未设置（直接连接） |
|---|---|---|
| Cookie 的 Secure | 地址为 `https` 时带 | 本次连接为 TLS 时带 |
| 写请求与 WebSocket 的 Origin | 必须与该地址完全相同，不看 Host | 与请求的 Host 相同 |

不根据 `X-Forwarded-Proto` 或 `X-Forwarded-Host` 判断。WebSocket 请求必须带 Origin。
经反向代理提供 HTTPS 时必须设置它，否则 Cookie 不带 Secure。未设置时面板启动会输出一条告警，
直接访问面板可以忽略，在 HTTPS 反向代理后面则应立即补上并重启。设置后用 IP 直接登录会因 Origin 不匹配而被拒绝。

### 反向代理

- 面板使用**独立的主机名**和 HTTPS。不要与不可信的隧道共用主机名，端口不同也不行：Cookie 不按端口隔离，
  同一主机名上的其他服务能收到面板的会话 Cookie。
- 默认发布 `8080:8080`，可打开 `http://服务器IP:8080`。HTTP 明文传输密码和设备凭证，长期公网使用 HTTPS；设备经 HTTP 接入需启用 `ZFRP_ALLOW_INSECURE`。云安全组应只向必要来源放行；Docker 发布端口可能绕过 ufw。首次启动后尽快用日志中的初始化码设置管理员。
- 配置 HTTPS 代理时，将 `ports` 改回 `127.0.0.1:8080:8080`，避免绕过代理；只需本机访问也用该绑定。
- 设置 HTTPS 的 `ZFRP_PUBLIC_URL` 时必须填写 `ZFRP_TRUSTED_PROXIES`，否则程序在监听或改动数据前退出。遗漏它会使登录限速将所有访问者当作一个代理来源。
- 只信任面板看到的直接来源，按部署方式填写：
  1. **都在宿主机直接运行**：若转发走环回，填 `127.0.0.1/32,::1/128`。
  2. **面板在 Compose、代理在宿主机**（下面的 nginx 示例）：转发到宿主机发布的环回端口时，面板看到的是 Docker 网桥网关，不是 `127.0.0.1`。查询实际网关后填入它的 `/32`（IPv6 用 `/128`）：
     ```sh
     docker network inspect zfrp_default --format '{{range .IPAM.Config}}{{println .Gateway}}{{end}}'
     ```
     自定义 Compose 项目名或网络时换成实际网络名；不要照抄别人的网段。重建 Docker 网络后，网关地址可能变化，须重新查询并在需要时更新 `ZFRP_TRUSTED_PROXIES`、重启面板。
  3. **代理也在容器中**：填面板实际看到的固定代理地址（`/32` 或 `/128`），或仅接入可信代理的专用网段；不要信任含任意其他容器的共享网段。代理应与面板共享可解析服务名的 Docker 网络，并用面板的服务名和容器端口，例如 `proxy_pass http://zfrp:8080;`。不要使用代理容器自身的 `127.0.0.1` 或宿主机发布端口。
- 禁止填 `0.0.0.0/0` 或 `::/0`。未配置公开地址的本机直连不受影响。配置了公开地址而带转发头的请求来自不可信对端时，面板限频记录直接来源；不会记录头的内容。

nginx 示例：

```nginx
map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      close;
}

server {
    listen 443 ssl;
    server_name panel.example.com;   # 对应 ZFRP_PUBLIC_URL=https://panel.example.com
    # ssl_certificate、ssl_certificate_key 略

    client_max_body_size 1g;         # 上传备份

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $http_host;   # 不用 $host，它会丢掉端口
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $connection_upgrade;
        proxy_read_timeout 120s;            # 大于 30 秒的 ping 间隔
        proxy_request_buffering off;
    }
}
```

不要删除或改写 `Origin`、`Sec-Fetch-Site`、`Cookie`、`Authorization`。

## 配置项

| 变量 | 默认值 | 说明 |
|---|---|---|
| `ZFRP_LISTEN` | `:8080` | 面板监听地址 |
| `ZFRP_DATA_DIR` | `./data`，镜像内 `/data` | 数据库、主密钥、备份 |
| `ZFRP_WEB_DIR` | 空，镜像内 `/app/web` | 前端目录，空则只提供接口 |
| `ZFRP_AGENT_BIN_DIR` | 空 | 供下载的 agent 程序目录，文件名为 `zfrp-<os>-<arch>`；空则只提供与面板相同平台的 |
| `ZFRP_PUBLIC_URL` | 空 | 浏览器访问面板的地址，使用反向代理时必填 |
| `ZFRP_SETUP_TOKEN` | 空 | 初始化码，至少 16 个字符；空则随机生成并写入启动日志 |
| `ZFRP_TRUSTED_PROXIES` | 空 | 可信反向代理网段 |
| `ZFRP_LOG_LEVEL` | `info` | `debug`、`info`、`warn`、`error`，两种模式通用 |
| `ZFRP_PANEL_URL` | 必填 | agent：面板地址 |
| `ZFRP_ENROLL_CODE` | 空 | agent：首次接入的注册码 |
| `ZFRP_AGENT_DIR` | `/var/lib/zfrp-agent` | agent：本地状态目录 |
| `ZFRP_ALLOW_INSECURE` | `false` | agent：允许 `http://` 面板地址 |

`GET /healthz` 表示进程存活，`GET /readyz` 表示数据库可用。

## 取舍

- **agent 停止时一并停止 frp。** 不会留下无人管理的进程，容器和 systemd 下行为一致；代价是升级或重启 agent 时隧道会短暂中断。
- **frp 日志留在设备上。** 不占用面板数据库；代价是节点离线时看不到它的日志。节点事件和审计保存在面板。
- **前端文件放在镜像内而不嵌入程序。** agent 单文件更小，后端测试也不依赖前端构建。
- **面板单进程、SQLite 单写者。** 符合单管理员场景，不支持多副本。
- **互相依赖的两台永久离线设备不能直接解除管理。** 若两台设备的 frpc 各自连接对方的 frps，跨节点依赖会阻止解除管理，
  即使两个 frpc 都已等待删除。可在一台可上线的主机上用**空数据目录**启动新 agent，使用面板为其中一个原节点生成的重新接入码，
  按该节点身份接入（不是新建节点），再按正常顺序删除有关实例。不要清空任何原设备的数据目录。

## frp v0.72.1 已核实的行为

来自官方源码或实际运行官方程序：

- 支持 JSON 配置、`auth.tokenSource` 的 `file` 类型、`clientID`；`tokenSource` 与 `token` 不能同时设置。
- `verify -c` 失败时退出码为 1；但不带 `-c` 时只提示并返回 0，因此必须始终传入 `-c`。
- frpc：`GET /api/reload?strictConfig=true`、`GET /api/status`；frps 没有 reload。
- frps：`/api/serverinfo`、`/api/proxy/{type}`、`/api/v2/clients`、`/api/v2/proxies` 等。
- frps 会清除离线超过 7 天的代理统计。
- `http`、`https`、`tcpmux` 需要 frps 启用对应端口；`subdomain` 需要 `subDomainHost`，且不含点和星号；
  `customDomains` 不能属于 `subDomainHost`。
- frpc 只在使用 kcp 或 quic 时对 SIGTERM 做优雅关闭。
