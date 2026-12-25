# 无面板 frp 基线

在隔离测试服务器运行 `tests/e2e/run.sh`，需要 Docker Compose、openssl、flock、GNU timeout 和联网构建。每次运行生成工作目录内的私有临时配置目录和唯一 Compose 项目，不发布宿主机端口；构建与执行使用 `E2E_LOCK_FILE` 指定的锁（默认 `$ZFRP_TEST_ROOT/.build.lock`，须设置 `ZFRP_TEST_ROOT`），支持并发调用但串行运行，按根目录锁后主机锁的顺序等待，每把锁等待至少 30 分钟并每分钟报告；等待不计入测试时限。全流程默认上限 600 秒，可用 `E2E_TIMEOUT` 调整；每个 Docker Compose 调用上限 45 秒，受限的单次镜像构建上限 120 秒。常驻容器资源上限共 1.5 CPU、768 MiB。构建使用官方 v0.72.1 release 归档，并以 release API 中的 SHA256 固定校验（支持 amd64/arm64）。随机 token 仅写私有配置；每次诊断日志存放在独立 `artifacts/<project>/` 中。退出时删除本次容器、网络和运行时配置；若 Docker 清理失败则明确报错并保留配置供恢复，构建镜像与日志供排障。测试不得指向生产环境。

需要支持 `buildx build --resource` 的 Docker Buildx 和 BuildKit，及提供 `setsid` 的 util-linux；主任务取消后由独立监督进程停止工作进程组，限时收集日志并执行清理，清理不受重复 TERM/INT 中断。常驻 6 个容器合计上限为 1.5 CPU、768 MiB；错误 token 用例短暂增加第 7 个容器，峰值为 1.75 CPU、896 MiB；主任务时限不包含另行限时的日志收集和清理。热删除需连续 5 轮明确拒连，每轮同时验证现有 TCP、UDP 和 HTTP 流量。

需要 Bash 5.1 或更高版本；启动时禁用作业控制。清理先发送 TERM，最多等待约 3 秒后再发送 KILL；随后只检查本次项目标签，要求容器与网络连续 5 次为空，采样间隔 2 秒（最少跨越 8 秒，实际时间还包括 Docker 查询），并在最多约 90 秒的采样窗口内处理迟到资源；失败时保留配置并输出手动清理命令。
