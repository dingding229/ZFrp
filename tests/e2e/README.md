# 无面板 frp 基线

在隔离测试服务器运行 `tests/e2e/run.sh`，需要 Docker Compose、openssl、flock、GNU timeout 和联网构建。每次运行生成工作目录内的私有临时配置目录和唯一 Compose 项目，不发布宿主机端口；构建与执行使用 `E2E_LOCK_FILE` 指定的锁（默认 `/root/docker/ZFrp/.build.lock`），支持并发调用但串行运行，锁等待上限 300 秒。全流程默认上限 600 秒，可用 `E2E_TIMEOUT` 调整；每个 Docker Compose 调用上限 45 秒，受限的单次镜像构建上限 120 秒。资源限制总计 1.5 CPU、768 MiB。构建使用官方 v0.72.1 release 归档，并以 release API 中的 SHA256 固定校验（支持 amd64/arm64）。随机 token 仅写私有配置；每次诊断日志存放在独立 `artifacts/<project>/` 中。退出时删除本次容器、网络和运行时配置；若 Docker 清理失败则明确报错并保留配置供恢复，构建镜像与日志供排障。测试不得指向生产环境。
