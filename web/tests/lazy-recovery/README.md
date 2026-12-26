# 懒加载失败与恢复浏览器测试

本目录使用容器内 Playwright 对真实构建产物 `web/dist` 验证三类懒加载 chunk 404 场景的可见错误提示、草稿保护与恢复重试能力（不向 `web/package.json` 添加依赖）：

1. 按需加载弹窗/抽屉（如 `CreateBackupModal`）chunk 404 时弹出可见错误与重试入口，恢复 200 后点击“重试加载”正常打开。
2. 路由 chunk（如 `LogsView`）404 时展示错误提示并保留当前页导入抽屉草稿，不清空输入，恢复 200 后点击“重试打开”完成跳转。
3. `TrafficChart` 的 `Chart.js` chunk 404 时不缓存被拒绝的 Promise，展示可见错误提示，恢复 200 后点击“重试加载”成功渲染折线图。
