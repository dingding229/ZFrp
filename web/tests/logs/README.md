# 日志页面容器化 Playwright 浏览器测试

本目录测试直接针对构建产物 `web/dist` 运行本地模拟 HTTP/WebSocket 服务，不向 `web/package.json` 添加任何依赖。

## 覆盖场景

1. **历史响应先于实时到达**：快照先行返回右侧区间后，迟到的更早实时行按 `pos` 与 `covered` 正确插入前方且无断档误报。
2. **15 秒请求超时与恢复**：快照请求超过 15 秒触发客户端超时中断，释放唯一在途槽后可通过「重新补齐」立即恢复。
3. **在途切换实例**：慢速实例响应未返回时切换至其他实例，旧响应到达后被会话隔离并丢弃。
4. **100ms 合批边界**：未满合批窗口的实时块在断线/重订阅边界前优先冲刷，避免与新连接事件合并，并在重连后正确对齐覆盖区间。
5. **设备上下线保留历史**：在独立历史视图中触发节点离线/上线元数据变更，保留已加载历史、游标及在途分页请求，恢复后可继续向前翻页。
6. **360px 移动端视口**：无横向溢出且无控制台未预期错误。

## 使用 Playwright 容器运行

先构建 `web/dist`，再使用 `mcr.microsoft.com/playwright:v1.52.0-noble` 容器运行（临时安装 `playwright-core` 到容器内 `/tmp/pw`，不改动仓库依赖）：

```sh
docker run --rm --cpus 2 --memory 3g --memory-swap 3g \
  -v "$(pwd)/web/dist:/dist:ro" \
  -v "$(pwd)/web/tests/logs:/tests:ro" \
  -e DIST_DIR=/dist \
  mcr.microsoft.com/playwright:v1.52.0-noble \
  sh -ec 'npm install --prefix /tmp/pw --no-save --no-audit --no-fund --silent playwright-core@1.52.0 && PLAYWRIGHT_CORE=/tmp/pw/node_modules/playwright-core/index.mjs node /tests/logs.browser.test.mjs'
```
