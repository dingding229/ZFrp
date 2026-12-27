# ZFrp

ZFrp 是 frp 内网穿透的可视化管理面板，适合用一个管理员账号管理多台设备。面板集中保存配置，设备上的轻量程序（agent）负责运行 frps 和 frpc；流量不经过面板。

- 管理设备、frps/frpc 实例和隧道；也可预览并导入现有 frp 配置。
- 在面板中查看运行状态、日志和流量，配置告警并管理 frp 版本。
- 支持管理员两步验证、操作审计和加密备份。

> 不要把面板直接以 HTTP 暴露到公网；远程访问请配置 HTTPS。

## 快速开始

在装有 Docker 和 Docker Compose v2 的 Linux 主机上，新建一个目录，下载配置文件即可安装，无需克隆仓库：

```sh
mkdir -p zfrp && cd zfrp
curl -fLO https://raw.githubusercontent.com/dingding229/ZFrp/main/deploy/docker-compose.yml
docker compose up -d
docker compose logs --tail 50 panel
```

本机安装无需填写配置，数据保存在 `./data`。默认使用 `dingding229/zfrp:latest`；需要固定版本可改 `image`，例如 `dingding229/zfrp:1.0.0`。旧版命名卷安装请先看[迁移说明](docs/install.md#从旧版命名卷迁移)，不要直接替换配置文件。

面板默认只监听本机 `127.0.0.1:8080`。从同机浏览器打开，使用日志中的初始化码设置管理员账号。如需从源码构建，见[安装指南](docs/install.md#备选从源码构建)。需要远程访问或接入其他机器时，先按[安装指南](docs/install.md#通过-https-远程访问)配置 HTTPS，然后在面板中创建设备注册码。

## 文档

- [安装、接入、升级与恢复](docs/install.md)
- [架构与安全设计](docs/architecture.md)、[数据库](docs/database.md)
- [HTTP 接口](api/openapi.yaml)、[设备协议](docs/agent-protocol.md)、[开发计划](docs/plan.md)

## 许可证

[MIT](LICENSE)
