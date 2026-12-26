# 备份与恢复页面绑定层回归测试

本目录包含不依赖额外 npm 依赖的 Playwright 端到端页面绑定测试（使用测试服务器预装的 `mcr.microsoft.com/playwright:v1.52.0-noble` 与 `node:24-alpine` 运行，由 `run.mjs` 启动内置模拟 HTTP/WebSocket 服务并驱动真实构建产物 `web/dist`）。

## 测试覆盖范围

1. **上传后不确定响应（规则 B）**：上传结束后代理返回 `503`、`408`、HTML `502` 或无匹配 `X-Request-Id` 的 JSON `401`，页面进入“结果待确认”，无直接重试按钮、不自动跳转，且提交时全局 WebSocket 已断开。
2. **无 202 暂停保护与路由离开恢复（规则 A / F）**：失去 `202` 后点击“核实面板状态”且旧会话有效，切回“备份列表”仍保留“恢复结果待确认”提示，随后重连 WS 收到 `4401` 与列表刷新收到 `401` 均不登出或跳转；导航离开备份页面后，其他页面的真实 `401` 恢复正常跳至 `/login`。
3. **POST 可验证 401（规则 C）**：返回 `X-Request-Id` 与 `error.request_id` 一致的 ZFrp `401` 时，不重连实时连接、不自动跳转，仅提示登录已过期并提供手动登录按钮。
4. **202 后探测与 422 明确拒绝恢复 WS（规则 A / E）**：`202` 后先遇到代理 `502` 而旧进程仍返回 `200` 时继续探测；旧会话返回可验证 ZFrp `401` 后提示由用户手动点击前往登录页；`422` 明确拒绝后自动重连全局 WS。
5. **两段计时器注入时钟验证（规则 D）**：上传 14 分钟 + 上传结束后处理 10 分钟（共 24 分钟）不被客户端中断；上传结束后处理超过 20 分钟自动中止并进入“结果待确认”。
6. **360px 视口与纯键盘操作**：`360×800` 视口下无横向溢出，第 3 步“下一步：最终确认”按钮不截断，全程通过 `Tab` / 方向键 / `Space` / `Enter` 与键盘输入完成向导提交。
7. **待确认切换备份列表强刷与过期提示**：恢复结果待确认期间服务器新增 `pre_restore` 备份，点击“前往备份列表核实”立即重新加载并显示新备份；列表加载失败时显示“列表可能不是最新”。
8. **定时备份表单脏状态保护**：修改定时设置、输入口令或仅填写确认口令后收到 WebSocket `resync` / 重连均不覆盖表单，提示“服务器上的设置可能已更新”并提供“放弃修改并重新加载”；干净状态照常刷新。

## 在测试服务器上运行

1. 先构建前端产物（通过任务锁与 `remote.sh`）：

   ```sh
   deploy/test/remote.sh check
   ```

2. 运行纯逻辑单元测试（将 `<web-volume>` 替换为本任务的 `zfrp-<task>-<hash>-web` 卷名）：

   ```sh
   flock <root>/.build.lock flock /run/lock/zfrp-test/build.lock \
     docker run --rm --cpus 2 --memory 3g --memory-swap 3g \
     -v <web-volume>:/work:ro \
     node:24-alpine node --test /work/web/src/views/backups/restoreState.test.mjs
   ```

3. 运行 Playwright 页面绑定层测试：

   ```sh
   flock <root>/.build.lock flock /run/lock/zfrp-test/build.lock \
     docker run --rm --cpus 2 --memory 3g --memory-swap 3g \
     -v <web-volume>:/work:ro -v zfrp-nodecache:/cache \
     -e npm_config_cache=/cache/npm -e DIST_DIR=/work/web/dist -e PW_DIR=/tmp/pw \
     mcr.microsoft.com/playwright:v1.52.0-noble bash -eo pipefail -c '
       mkdir -p /tmp/pw && cd /tmp/pw
       npm init -y >/dev/null 2>&1
       npm install --no-save playwright-core@1.52.0 >/dev/null 2>&1
       node /work/web/tests/backup-restore/run.mjs
     '
   ```
