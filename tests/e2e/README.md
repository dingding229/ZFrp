# 无面板 frp 基线

在隔离测试服务器运行 `tests/e2e/run.sh`，需要 Docker Compose、openssl、flock 和联网构建。脚本以 `zfrp-e2e-baseline` 为固定项目名，请勿并行执行；资源限制总计 1.5 CPU、768 MiB，不发布宿主机端口。构建使用官方 v0.72.1 release 归档，并以 release API 中的 SHA256 固定校验（支持 amd64/arm64）。测试随机生成 token，日志写入 `artifacts/`；退出时删除本项目容器、网络及运行时配置，保留构建镜像与日志供排障。测试不得指向生产环境。
