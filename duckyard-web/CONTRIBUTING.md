# Web 验证

在 `duckyard-web/` 运行 `npm ci` 安装锁定依赖。用 `npm test` 验证配置编解码与编辑行为，用 `npm run build` 检查类型并打包。

## 浏览器交互与布局

安装对应的 Playwright 浏览器后运行 `npm run test:browser`。默认使用 Chromium；`DUCKYARD_BROWSER` 可选 `firefox` 或 `webkit`。[CI](../.github/workflows/server-image.yml) 只运行 Chromium。

[浏览器规格](tests/browser.spec.mjs)使用 API 和终端 WebSocket 替身；验证真实链路按[端到端测试方案](../docs/colima-e2e.md)执行。
