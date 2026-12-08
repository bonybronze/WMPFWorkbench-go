# Phase 0 真机先导探测（Spike）实测报告

- **日期**：2026-12-09
- **实测环境**：WMPF `5.10.7300.414` + `wmpf-gui.exe`（`-mcp stdio` 共享宿主并发模式）
- **测试对象**：
  - App A：`wx23c4513414660371`（`hide_window=false`，可见窗口）
  - App B：`wxde8ac0a21135c07d`（`hide_window=true`，后台隐藏/cloaked 窗口）

---

## 实测结论摘要

| 验证项 | 实测结果 | 架构决策 |
|---|---|---|
| **S1. `AppIndex` 内部 iframe 与执行上下文** | `AppIndex` 内全部页面帧与逻辑帧均为**同源 iframe**（`sameOrigin: true`）：`page-frame_<webviewId>`（如 `page-frame_100`）、预加载空帧 `page-frame_101`（`wxEls: 0`）、`mainContext`、`appContext`；同时 `Runtime.executionContextCreated` 为每个 frame 上报独立 `contextId`（`id=1..5`）与 `auxData.frameId` / `origin` | 常规小程序页面直接按 `iframe[name="page-frame_${webviewId}"]` 精确锁定栈顶活跃渲染帧（绝不误点预加载空帧或栈底隐藏页）；同时 `ContextTracker` 持续追踪 `Runtime.executionContextCreated` 以覆盖跨域 `<web-view>` H5 |
| **S2. 活跃页面 `webviewId` 与框架识别** | App A：`pages[0].webviewId = 100` 精确对应 `page-frame_100`（`wxEls: 554`），`hasVM=true, hasE=true` → 实锤 **uni-app**；App B：`pages[0].webviewId = 100` 精确对应 `page-frame_100`（`wxEls: 102`），`hasVM=false, hasE=false, hasEh=false` → 实锤 **原生小程序**（含 `cityInfo` / `showPrivacyPop`） | 证实“渲染层真实交互为主引擎、逻辑层直操为加速器”的必要性与框架探测准确性 |
| **S3 & S4a. 完整 HWND 截屏（含隐藏窗口）** | Win32 `PrintWindow(hwnd, hdc, PW_RENDERFULLCONTENT=2)`：<br>• 可见窗口 A（`430x790`）：`printOk=True`, `nonZero=1243/1350`, `mean=169.7`, `std=83.5`<br>• **隐藏/cloaked 窗口 B（`430x790`）**：`printOk=True`, `nonZero=1300/1350`, `mean=222.6`, `std=61.1`<br>• 子窗口结构：`Chrome_RenderWidgetHostHWND`（`416x784`）+ `Intermediate D3D Window`（`416x783`） | **`applet.screenshot(mode="window")` 在可见与后台隐藏模式下均可 100% 无闪烁截取完整窗口（含 `flue.dll` 原生标题栏/弹窗/控件 + WebView/Canvas）**；全窗口坐标点击通过 `ChildWindowFromPointEx` / `MapWindowPoints` + `PostMessageW`（支持后台隐藏点击）并支持 `os`（`SendInput`）与 `cdp` 模式 |
| **S4b. CDP 截屏与反调试免疫** | `Page.captureScreenshot` 可见 A（90.7KB）与隐藏 B（53.9KB）均成功；`Debugger.setSkipAllPauses({skip:true})` 返回 `ok: true` | `bridge/server.go` 启动默认开启 `setSkipAllPauses(true)` 免疫无限 `debugger;`，`cdp.breakpoint` 设置断点时自动切为 `false` 并附带暂停超时保护 |
