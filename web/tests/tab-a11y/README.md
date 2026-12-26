# 日志、告警与版本页面标签页无障碍测试

本目录使用容器内 Playwright 对真实构建产物 `web/dist` 验证 `/logs`、`/alerts`、`/releases` 三个多页签页面的 WAI-ARIA 标签角色、roving `tabindex`、`aria-selected` 及键盘方向键 / `Home` / `End` 切换与焦点移动。
