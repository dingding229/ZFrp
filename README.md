# ZFrp

frp 内网穿透的可视化管理面板，单管理员。Go + Vue 3 + SQLite，前后端分离，单一 Docker 镜像。

> 开发中：目前只有接口约定和代码骨架，业务功能尚未实现，接口返回 501。

## 文档

- [架构与安全设计](docs/architecture.md)
- [接口约定](api/openapi.yaml)
- [面板与 agent 协议](docs/agent-protocol.md)
- [数据库](docs/database.md)
- [开发计划](docs/plan.md)

## 目录

```
api/            接口约定（OpenAPI 3.1）
backend/        Go 后端与节点程序，同一个可执行文件
web/            Vue 前端
deploy/         Dockerfile、compose 示例
deploy/test/    测试服务器脚本
```

## 运行

```sh
cd deploy
cp .env.example .env
docker compose up -d --build
```

默认监听 `127.0.0.1:8080`，请在前面放置提供 HTTPS 的反向代理。
数据卷包含数据库和主密钥 `secret.key`，两者缺一不可。

## 许可证

[MIT](LICENSE)
