# T2 与备份恢复回归

详见 [验收矩阵](acceptance.md) 和 [问题记录](issues.md)。仅在隔离测试服务器运行，连接信息放在忽略的 `deploy/test/.env`。构建与测试按提交隔离；每次测试在 T2 专用锁内运行，资源总量不超过 1.5 CPU、2 GiB，构建单独使用共享构建锁。所有服务均使用独立网络且不发布宿主机端口。

```sh
tests/e2e/phase2/remote-build.sh <产品提交>
tests/e2e/phase2/remote-run.sh <产品提交> backend-known
tests/e2e/phase2/remote-run.sh <产品提交> browser-import
tests/e2e/phase2/remote-run.sh <产品提交> browser-phase2
tests/e2e/phase2/remote-run.sh <产品提交> browser-monitor
# migration 需先构建旧基线 d3f1553 的 T2 镜像
tests/e2e/phase2/remote-build.sh d3f1553
tests/e2e/phase2/remote-run.sh <产品提交> migration
tests/e2e/phase2/remote-run.sh <产品提交> portable-isolated
tests/e2e/phase2/remote-run.sh <产品提交> portable-wait
```

`build-server.sh` 的锁排队已在服务器验证：共享构建锁占用时 T2 套件锁可用；T2 套件锁占用时共享构建锁可用，取消等待后临时资源已清理；正式镜像构建亦通过。

`backend-known` 显式跳过协调者交由他人排查的 `TestE2EO4Upgrade`，不能当作无遗漏全量回归。`portable-wait` 需要完整等待约 15 分钟，启动一个低资源模块测试并行执行，另有总看门狗及标签校验清理；它不应与其他额外套件手工并发运行。测试结果以实际退出、日志和清理核验为准。`remote-run.sh` 运行时不要修改它自身：本机 shell 的读取和收尾可能受到影响。
