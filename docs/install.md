# 安装、升级与卸载

ZFrp 有两部分：**面板**管理配置；**设备程序（agent）**运行 frps 或 frpc。面板建议在一台长期运行的 Linux 主机上安装。面板镜像支持 Linux amd64/arm64，安装脚本可下载 Linux amd64、arm64、ARMv6/v7 的 agent。ARMv6/v7 只提供单文件 agent，不提供 ARM 32 位面板镜像。

HTTP 会明文传输密码和设备凭证；长期公网使用请配置 HTTPS。

## 安装面板

在装有 Docker 和 Docker Compose v2 的 Linux 主机上，建目录并下载文件，默认不用填写任何配置：

```sh
mkdir -p zfrp && cd zfrp
curl -fLO https://raw.githubusercontent.com/dingding229/ZFrp/main/deploy/docker-compose.yml
docker compose up -d
docker compose logs --tail 50 zfrp
```

默认镜像为 `dingding229/zfrp:latest`，Docker 会选择 amd64 或 arm64；想固定版本，在文件里将 `image` 改为对应标签（例如 `dingding229/zfrp:1.0.1`，精简模板需要 1.0.1 或更高版本）。面板数据在 Compose 文件旁的 `./data`，**旧版命名卷安装请先看[迁移说明](#从旧版命名卷迁移)**，不要直接用新文件启动。

### 初始化管理员

打开 `http://服务器IP:8080`，尽快用 `docker compose logs --tail 50 zfrp` 输出的初始化码创建管理员。密码须为 8–128 个字符（按 Unicode 码点计）。若自行设置 `ZFRP_SETUP_TOKEN`，用至少 16 字符的随机值，配置文件权限设为 `600`，初始化后可移除该项。

默认发布 TCP 8080。云服务器请在安全组放行该端口，并尽量限制为管理员或设备的来源 IP；Docker 发布的端口可能绕过 ufw 等主机防火墙。只需本机访问时，将 `ports` 改成 `127.0.0.1:8080:8080`。

面板以 `10001:10001` 运行。启动时镜像只为需要接管的可读空目录设置 `10001:10001` 和 `0700`；非空且属主不符会报错，不改动数据。`./data` 包含数据库 `zfrp.db`、主密钥 `secret.key` 及备份；不要把目录权限放宽，也不要手工改数据库。

高级选项可在 `environment` 中加入 `ZFRP_LOG_LEVEL`（默认 `info`）；通常不必设置 `ZFRP_SETUP_TOKEN`，留空时会生成随机初始化码并写入日志。

## 通过 HTTPS 远程访问

以下以**反向代理装在同一宿主机、面板在 Compose 内**为例。请用实际域名和证书替换 `panel.example.com` 等示例；用独立的面板域名，不要与 frp 隧道共用主机名。

将 `ports` 改回 `127.0.0.1:8080:8080`，避免绕过 HTTPS 代理。设置 `ZFRP_PUBLIC_URL` 后，浏览器直接用 IP 登录会因 Origin 与公开地址不符而被拒绝。启动面板后，用下面的命令取得面板可见的代理来源地址：

```sh
docker network inspect zfrp_default --format '{{range .IPAM.Config}}{{println .Gateway}}{{end}}'
```

在 `docker-compose.yml` 的 `services.zfrp` 下加入以下配置；把可信代理替换成实际网关地址：

```yaml
    environment:
      ZFRP_PUBLIC_URL: "https://panel.example.com"
      ZFRP_TRUSTED_PROXIES: "<实际的网桥网关 IPv4>/32"
```

若使用 IPv6，填 `<实际 IPv6>/128`；多个地址用逗号分隔。改了 Compose 项目名，查询时用实际网络名。重建网络后应重新查询。若代理本身也在容器里，给它与面板配置专用共享网络，代理上游改用 `zfrp:8080`，并信任代理在该网络中的固定地址，不能填代理容器自身的环回地址。不要信任 `0.0.0.0/0`、`::/0` 或有不可信容器的共享网段。

**Nginx 方案**：将 `map` 和 `limit_req_zone` 放在 `http` 层，`server` 中填写自己的证书路径。示例代理是公网流量进入面板的第一跳，因此直接覆盖客户端提供的转发头。

```nginx
map $http_upgrade $zfrp_connection {
    default upgrade;
    '' close;
}
limit_req_zone $binary_remote_addr zone=zfrp_agent_bootstrap:10m rate=10r/s;

server {
    listen 443 ssl;
    server_name panel.example.com;
    ssl_certificate /path/to/fullchain.pem;
    ssl_certificate_key /path/to/privkey.pem;
    client_max_body_size 1g;

    proxy_http_version 1.1;
    proxy_set_header Host $http_host;
    proxy_set_header X-Forwarded-For $remote_addr;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $zfrp_connection;
    proxy_read_timeout 120s;
    proxy_request_buffering off;

    # 只为大备份恢复放宽等待时间，不改变常规 API 或 WebSocket 的超时。
    location = /api/v1/backups/restore {
        proxy_read_timeout 15m;
        proxy_pass http://127.0.0.1:8080;
    }

    # 同一来源 IP 的下载与注册共用额度，允许同一 NAT 后数十台设备并行安装。
    location ~ ^/api/v1/agent/(download/|enroll$) {
        limit_req zone=zfrp_agent_bootstrap burst=120 nodelay;
        limit_req_status 429;
        proxy_pass http://127.0.0.1:8080;
    }

    location / {
        proxy_pass http://127.0.0.1:8080;
    }
}
```

**Caddy 方案**：在 Caddyfile 中配置。Caddy 的 `reverse_proxy` 自动处理 WebSocket 以及 `X-Forwarded-For`、`X-Forwarded-Proto`；不用再手工添加 Upgrade 请求头。标准 Caddy 的 `reverse_proxy` 默认不做这些接口的限流；如需同等控制，请在入口侧限流。若 Caddy 前还有一层代理，另按 Caddy 的可信代理设置精确指定来源，不要信任任意传入的转发头。

```caddyfile
panel.example.com {
    reverse_proxy 127.0.0.1:8080
}
```

代理不要删除 `Origin`、`Sec-Fetch-Site`、`Cookie` 或 `Authorization`，也不要只代理首页。浏览器的 `/api/v1/ws` 和设备的 `/api/v1/agent/ws` 都需要 WebSocket。保存 Compose 文件后执行 `docker compose up -d`，再通过 HTTPS 登录。

## 接入设备

在面板的设备页面生成一次性注册码，区分新设备和已经存在的设备重新接入。注册码短时有效，用过即失效，请勿贴到公开记录里。**同一设备选下面一种方式，不要同时运行两份 agent。**

### 方式一：Linux 安装脚本（推荐）

在设备上复制并运行面板给的安装命令，按提示输入注册码。需要 `sh`、`curl`（或下载二进制时使用 GNU wget）和 `sha256sum`。自动化可先下载脚本，再用权限 `0600` 的私有文件传入注册码：

```sh
curl --proto '=https' --proto-redir '=https' -fsSL https://panel.example.com/api/v1/agent/install.sh -o install.sh
sudo sh install.sh --panel https://panel.example.com --enroll --code-file /path/to/private-enrollment-code
```

确认设备在面板显示在线后，删除私有注册码文件。systemd 会在安装后启动 agent，服务非 root 运行，仅授予监听低位端口所需的能力。使用 `systemctl status zfrp-agent` 和 `journalctl -u zfrp-agent` 排查问题。没有 systemd 的系统按脚本输出手动运行，并在接入成功后从 `/etc/zfrp-agent/agent.env` 中删除注册码；不要让其他人读取该文件。

### 方式二：Docker Compose

把面板生成的 Compose 示例保存为 `docker-compose.agent.yml`，示例已经填好面板地址和一次性注册码。也可以下载模板，直接填入 `ZFRP_PANEL_URL` 和 `ZFRP_ENROLL_CODE`：

```sh
curl -fLO https://raw.githubusercontent.com/dingding229/ZFrp/main/deploy/docker-compose.agent.yml
```

面板地址留空时，agent 会在日志中提示必须设置有效的 `ZFRP_PANEL_URL`，不会连接示例地址。设为 `600`，不要提交包含注册码的文件，然后启动设备程序：

```sh
chmod 600 docker-compose.agent.yml
docker compose -f docker-compose.agent.yml up -d
```

面板显示在线后，编辑文件删除 `ZFRP_ENROLL_CODE`，再执行 `docker compose -f docker-compose.agent.yml up -d --force-recreate`，清除容器配置中的注册码。不要删除 `./agent-data` 目录；它与面板的 `./data` 相互独立。容器健康检查只检查本地身份文件；**设备是否在线以面板为准**。

设备通过 `http://服务器IP:8080` 接入时，在生成注册码的页面勾选「允许通过 HTTP 传输注册码和凭证」；手工填写 Compose 时，将 `ZFRP_ALLOW_INSECURE` 设为 `"true"`，脚本方式使用 `--allow-insecure`。只在可信网络内启用。

agent 使用 Linux **host 网络**：frpc 可以访问设备的 `127.0.0.1` 本地服务，frps 直接占用宿主机端口，不用再写 `ports:`。端口与宿主进程共享，不要与已有服务冲突；此方式不依赖 Docker Desktop 的 host 网络兼容性。设备主进程默认不保留 capability，在通常的 Linux 配置下不能绑定低位端口（如 80、443）；请用高位端口或改用 systemd 方式，不要为此直接以特权容器运行。若从旧版 root agent 容器升级，先停机并备份；旧 root 创建的数据须按下文处理。

## 升级和回退

### 从旧长模板换成精简模板

旧长模板可继续使用。若要换成精简模板，请先备份数据和旧 Compose 文件；以下命令在原安装目录执行，适用于已绑定 `./data` 或 `./agent-data` 的安装。**必须先用旧文件执行 `down`（不要加 `-v`），并确认成功，再下载新文件。** 新旧项目名或容器名可能不同，直接覆盖后执行 `up` 不会自动停掉旧容器：旧面板可能继续占用端口，**两个 host 网络的 agent 不会因端口冲突而自动互斥，可能同时使用同一份凭证和数据目录。** 1.0.2 起支持目录锁，但 1.0.1 及更早的设备不取锁，新旧混跑无法靠锁发现，因此仍须先停旧容器。

面板：

```sh
docker compose down &&
  curl -fL https://raw.githubusercontent.com/dingding229/ZFrp/main/deploy/docker-compose.yml -o docker-compose.yml.new &&
  mv docker-compose.yml.new docker-compose.yml
```

确认前一步成功后，如需保留 HTTPS 代理、自定义端口、`user` 等配置，先编辑新文件，再运行：

```sh
docker compose pull && docker compose up -d
```

设备：先用旧文件停机，再下载替换；如果已接入，沿用旧面板地址及 HTTP 设置，注册码留空：

```sh
docker compose -f docker-compose.agent.yml down &&
  curl -fL https://raw.githubusercontent.com/dingding229/ZFrp/main/deploy/docker-compose.agent.yml -o docker-compose.agent.yml.new &&
  mv docker-compose.agent.yml.new docker-compose.agent.yml
```

确认前一步成功后，编辑新设备文件，再运行：

```sh
docker compose -f docker-compose.agent.yml pull && docker compose -f docker-compose.agent.yml up -d
```

若设备用了自定义 `user` 或其他设置，也应在启动前抄到新文件。同一目录若使用面板生成的设备示例，两份 Compose 文件可能同属一个项目，出现孤儿容器提示时**不要用 `--remove-orphans`**；建议把示例放在单独的设备目录，或明确设置不同的项目名。

### 日常升级与回退

1. **面板升级前**：在「备份恢复」创建手动加密备份，下载并独立保存口令；停机备份整份 `./data`、Compose 配置和能启动的旧镜像。使用 `latest` 时运行 `docker compose pull && docker compose up -d`。固定版本时先改 `image`，再执行同一命令。不要换数据目录。
2. 新版启动时若需要迁移已有数据库，会先生成 `pre_migration` 备份；备份失败就不会迁移。它由原主密钥保护，不能代替可移机的手动备份。升级后确认面板健康、能登录、设备在线。
3. **回退面板**：旧镜像不认识新数据库迁移时会拒绝启动。先停新版，将当前 `./data` 整体挪到备用位置，再将升级前的数据库和主密钥连同其余数据一起恢复到 `./data`，改回旧镜像启动。不要删除迁移记录或只替换数据库。回退会丢失升级后的新增数据，部分设备可能需要重新接入。
4. **升级 agent**：脚本方式用相同 `--panel` 重新运行脚本，不加 `--enroll`；从旧 root 服务升级时，[systemd 236 起会自动迁移](https://github.com/systemd/systemd/blob/v236/src/core/execute.c#L2082-L2114)到私有目录，235 由安装脚本停服迁移，更旧版本须先升级 systemd。Compose 方式运行 `docker compose -f docker-compose.agent.yml pull && docker compose -f docker-compose.agent.yml up -d`，保留 `./agent-data`。两种方式都会短暂中断隧道；Compose 本身不比较版本，不要直接降级。

## 可选：容器加固

确认默认用户的面板已启动、数据目录权限正确后，可在 `services.zfrp` 下加入以下配置（设备是 `services.agent`）。`cap_drop: [ALL]` 会禁用空目录自动初始化，不要在首次启动前加入，除非已准备好 `10001:10001` 的数据目录。

```yaml
    read_only: true
    tmpfs: ["/tmp:rw,noexec,nosuid,nodev,mode=1777"]
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
```

## 从旧版命名卷迁移

**不要直接替换旧文件再启动**：新文件默认用绑定目录，直接启动会像新装一样看不到旧数据。可以继续用旧 Compose 文件（保留 `data`/`agent` 命名卷挂载，仅按需改镜像），或停机后复制原卷。下面以面板为例：先备份，保留旧文件，在旧项目上执行 `docker compose down`，**不要加 `-v`**。在新 Compose 文件所在目录执行：

```sh
# 如旧项目改过名称，将 zfrp_data 换成实际的旧卷名。
docker volume inspect zfrp_data >/dev/null
mkdir -m 700 data.migrating

docker run --rm --network none --read-only --user 0:0 --entrypoint /bin/sh \
  --mount type=volume,source=zfrp_data,target=/old,readonly \
  --mount "type=bind,source=$PWD/data.migrating,target=/new" \
  dingding229/zfrp:latest -ec 'test -s /old/zfrp.db; test -s /old/secret.key; cp -a /old/. /new/; chmod 0700 /new; chown 10001:10001 /new'
```

确认复制命令成功且当前目录没有 `./data`（如果已经误启动过，先停面板并将该目录另存），再执行 `mv data.migrating data` 和 `docker compose up -d`。确认管理员能登录、设备仍在线后，再决定如何归档旧卷；迁移过程不修改旧卷。旧 Compose agent 也可停机复制，卷通常为 `zfrp-agent_agent`，目标换成 `agent-data.migrating` 并最终改名为 `agent-data`，复制前检查 `/old/identity.json` 而不是数据库和主密钥。旧 root 容器留下的文件若仍由 root 所有，先停机备份，再仅在确认属于 ZFrp 的数据目录内将旧文件和目录的属主改为 `10001:10001`；镜像不会递归修改已有数据。

## 备份、恢复与忘记密码

- 正常备份用面板的「备份恢复」，把可移机的归档和口令分开保管并定期试恢复。若备份 `./data` 文件，请先用 `docker compose stop zfrp` 让 SQLite 停止写入，再完整复制 `./data`（包含主密钥）；不要只复制一个正在写入的数据库文件。
- 面板仍可登录时可在「备份恢复」上传、预览、确认恢复。恢复会退回备份时的账号密码和两步验证设置；检查恢复点之后接入的设备及配置。
- **离线恢复**：先停面板；用能读取该备份版本的镜像。下例的归档须可由容器内的 UID `10001` 读取，口令文件只留在宿主机并设为 `0600`；改为自己的绝对路径。

  ```sh
  docker compose stop zfrp
  docker compose run --rm --no-deps -T \
    -v /path/to/restore-input:/restore:ro zfrp \
    restore-offline /restore/backup.zfrpbak < /path/to/private-passphrase.txt
  docker compose up -d
  ```

  若使用本机自动备份，原主密钥必须存在，将归档路径换成 `/data/backups/<文件名>`，将输入重定向改为 `< /dev/null`。如果要回退旧镜像，优先用升级前的完整 `./data` 恢复，而不是让旧镜像打开新数据库。
- 忘了两步验证器但还记得密码：登录时使用一条未使用的恢复码（它不能重置密码）。忘了管理员密码：初始化码不能重置已初始化的账号，目前也没有独立的密码重置命令。可离线恢复到仍知道旧密码且可解密的备份。如果没有这样的备份，先停机并另存完整旧 `./data`，再用新目录重新初始化；原配置不会自动迁移，设备需要重新接入。不要手工改 SQLite 密码字段。

## 卸载

- 面板：`docker compose down` 保留数据，重新 `up` 可以恢复。只有确认已备份且不再需要数据时，才在停机后删除本项目的 `./data` 目录。
- Compose agent：`docker compose -f docker-compose.agent.yml down` 保留凭证和配置；先备份，确认不再需要后才删除 `./agent-data`。
- 脚本安装的 agent：用可信来源下载的 `install.sh` 执行 `sudo sh install.sh --uninstall`，默认保留凭证与配置；`sudo sh install.sh --uninstall --purge` 也删除设备数据。永久下线时按面板提示先处理关联实例，并撤销不再使用的凭证。

## 常见问题

- **服务器 IP 打不开？** 检查面板健康、`ports` 绑定和安全组。配置了 HTTPS 代理时，请使用公开的 HTTPS 域名。
- **页面可打开但设备不在线？** 检查设备是否能访问面板的 HTTPS 地址、证书是否可信、代理是否放行 `/api/v1/agent/ws`，以及注册码是否已过期。不要为了绕过证书错误而关闭校验。
- **安装提示下载失败、跳转或校验不符？** 使用面板最终的 HTTPS 地址（不要经过登录跳转），再检查代理和下载完整性；不要跳过 SHA-256 校验。
- **安装提示端口占用或权限不足？** 核对宿主机已有监听、容器是否使用 host 网络，以及 frps 是否试图使用低位端口。更换端口或使用 systemd 安装。
- **实例停在「下载中」？** 设备访问原地址不稳定时，可在下载仍在进行时，在面板设置中更新 frp 下载镜像前缀，点该实例的「重新下发」，然后重启 `zfrp-agent`。设备重连后面板不再重发旧下载命令，而是按当前设置下发新修订；隧道可能短暂中断。不重启且设备保持连接时，或此前点过启动、停止或重启且该操作仍排在下发之后时，须等旧下载结束（包括失败或超时，单次下载最长约 15 分钟）。仅改设置、未点「重新下发」就重启，仍可能重试旧地址。
- **启动后一直不健康？** 先看相应服务日志，再检查数据目录权限、磁盘空间、反向代理地址与可信来源设置。不确定数据是否还要用时，不要删除数据目录。

## 备选：从源码构建

在完整源码的根目录构建本地镜像：

```sh
docker build -f deploy/Dockerfile -t zfrp:local .
```

将 `docker-compose.yml`（或设备的 `docker-compose.agent.yml`）的 `image` 改成 `zfrp:local`，然后按上文启动，不执行 `pull`。需要备份旧镜像时，可以为新版指定另一个本地标签。

## 维护者：发布 Docker Hub 镜像

在 GitHub 仓库设置中配置 Actions 变量 `DOCKERHUB_USERNAME`（Docker Hub 命名空间）和 Actions 密钥 `DOCKERHUB_TOKEN`（对 `zfrp` 有推送权限的令牌）。不要将令牌写入仓库。镜像相关改动的 PR 只构建，不登录 Docker Hub；合并或推送到 `main` 不发布镜像。

发布时，由维护者在已进入 `main` 的提交上创建并推送严格的 `vX.Y.Z` 正式标签，例如 `v1.0.1`。流程推送 `X.Y.Z`，验证镜像摘要、两种平台与 amd64 启动；仅当该标签是仓库最高的正式版本时才更新 `latest`。请勿重用或移动已发布的标签。需要重新发布已有标签时，运行 `gh workflow run docker-publish.yml --ref v1.0.1`；不支持从分支或预发布标签手动运行，也不会用旧版本覆盖 `latest`。
