# 导入现有 frp 配置页面绑定层测试

本目录包含使用模拟 HTTP 服务与 Playwright 容器驱动真实构建产物 `web/dist` 的端到端测试（不增加额外 npm 依赖）。

## 验证范围

- 设备页（`/devices`）与服务端页（`/frps`）均具备“导入现有配置”入口并打开同一个抽屉组件（360px 视口全屏、无横向溢出）。
- `/nodes` 严格校验 `1 <= page_size <= 100` 并测试 105 台设备的分页全量拉取，以及每次打开抽屉重新加载 `frps` 列表。
- 预览 `422`（TOML 结构超限）与第 1 步语法错误展示中文原因且保留已填内容；预览 A 后改贴 B 彻底清理旧预览与条目修改。
- TOML / YAML / INI 三种格式脱敏检查（去掉原文片段，仅展示行号与字段名，断言无明文密钥）。
- 未完成/失败预览禁用下一步与提交、标题“可导入 x / 共 y”、不可导入标签、空名称校验、TCP/UDP 空端口发 `0` 自动分配、`already_connected` 错误代码说明、`token_replaced`/`token_changed` 区分说明、结果不明确认保护及完成后清空跳转。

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
