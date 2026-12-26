# 导入现有 frp 配置页面绑定层测试

本目录包含使用模拟 HTTP 服务与 Playwright 容器驱动真实构建产物 `web/dist` 的端到端测试（不增加额外 npm 依赖）。

## 验证范围

- 设备页（`/devices`）与服务端页（`/frps`）均具备“导入现有配置”入口并打开同一个抽屉组件（360px 视口全屏、无横向溢出）。
- 配置读取与边界说明、预览 `422`（TOML 结构超限）时保留已填内容并在输入处显示 `error.issues` 中文原因、未提交关闭确认、节流合并与旧响应丢弃、敏感字段脱敏显示（`已填写`）、五类问题分组与定位。
- 导入确认的停机防抢端口说明、token 变更提示、明确拒绝保留输入与逐条错误展示、结果不明禁用直接重试、完成后清空敏感数据并跳转。

## 在测试服务器上运行

```sh
deploy/test/remote.sh check

flock <root>/.build.lock flock /run/lock/zfrp-test/build.lock \
  timeout 180 docker run --rm --cpus 2 --memory 3g --memory-swap 3g \
  -v <web-volume>:/work:ro -v zfrp-nodecache:/cache \
  -e npm_config_cache=/cache/npm -e DIST_DIR=/work/web/dist -e PW_DIR=/tmp/pw \
  mcr.microsoft.com/playwright:v1.52.0-noble bash -eo pipefail -c '
    mkdir -p /tmp/pw && cd /tmp/pw
    npm init -y >/dev/null 2>&1
    npm install --no-save playwright-core@1.52.0 >/dev/null 2>&1
    timeout 120 node /work/web/tests/import/run.mjs
  '
```
