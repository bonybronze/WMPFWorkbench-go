---
name: wmpf-miniapp-workbench
description: >-
  Use this skill when analyzing, debugging, unpacking, or auditing WeChat
  mini-programs (微信小程序) through the WMPF Workbench MCP server — including
  searching appids, exporting/decrypting wxapkg source code, launching one or
  multiple mini-programs concurrently, capturing HTTP/WebSocket/wxAPI/cloud
  function traffic, exploring routes, setting JS breakpoints, intercepting
  requests, toggling mini-program windows, or running multi-agent parallel
  mini-program investigations.
---

# WMPF 小程序工作台 MCP 操作指南

本 Skill 用于指导 Agent 高效、无踩坑地使用 **WMPF Workbench MCP** 完成微信小程序的静态解包与动态分析（支持同账号多小程序并发与多 Agent 协作）。

详细工具参数速查与 JS 代码模板见 [tool-cheatsheet.md](./references/tool-cheatsheet.md)。

---

## 1. 先选路径：不要动辄启动小程序

| 目标 | 推荐路径 | 是否需要 `launch` |
|---|---|---|
| 只看源码 / 搜接口 / 扫敏感信息 | **工作流 A（纯静态导出）** | 否（最快） |
| 动态抓包 / 路由探测 / 逆向加密签名 / 云函数重放 / 断点调试 | **工作流 B（动态会话）** | 是 |
| 同时分析多个不同小程序 / 多 Agent 并行任务 | **工作流 C（多小程序并发）** | 是（共享单宿主） |

---

## 2. 工作流 A：纯静态源码获取与审计（无需启动）

1. **获取 `appid`**（如用户尚未提供）：
   - 优先查本机索引：`search_mini_programs({ keyword, source: "offline" })`；
   - 本机没有时再联网搜索（`source: "wechat"` 或 `"yyb"`），**严禁循环或批量高频搜索**（真实账号接口，容易触发风控）。
2. **导出并解包源码（异步任务）**：
   - 调用 `export_mini_program({ appid, unpack: true, beautify: true, all_packages: true })` 获取 `task_id`；
   - 轮询 `export_status({ action: "status", task_id })` 直到 `state == "done"`，从结果读取 `unpacked_dir`。
3. **静态接口与敏感扫描**：
   - 可调用 `extract_api_surface({ appid })`、`get_app_detail({ appid })` 或 `scan.run({ path: unpacked_dir })`（再读 `scan.report`）。
   - 如果目标是刚刚动态二跳打开的未收录小程序，本地包已落在 `runtime-profile`，直接调 `decrypt_wxapkg({ action: "start", appid })` + `decrypt_wxapkg({ action: "status", task_id })` 即可，无需重复 `export_mini_program`。

---

## 3. 工作流 B：动态启动与运行期分析

### Step 1：检查登录状态
- 调用 `login_status`。
- 若无在线账号，**立即停止并提示用户在桌面 GUI「账号」页扫码登录**（MCP 无法直接扫码）。

### Step 2：启动小程序并等待就绪
```json
{
  "appid": "wx1234567890abcdef",
  "wait_ready": true,
  "hide_window": true,
  "restart_on_failure": true
}
```
- **务必传 `wait_ready: true`**（默认 `false` 会立刻返回 `starting`，此时 CDP 尚未就绪）。
- 首次冷启动约 25~35 秒，同账号后续热启动约 3~5 秒；未收录小程序会自动走 `two_hop`（跳板二跳），无需手动配置跳板。
- 就绪后（`state == "debug_ready"`），**后端已自动建立 CDP 连接、安装捕获 Hook 并绑定当前 Agent 的默认会话**，直接调用后续工具即可，无需手动调用 `cdp_local_targets` / `cdp_connect`。

### Step 3：开展自动化交互与分析（高层闭环 + 深度逆向）
- **分层观察 (`applet.inspect`)**：
  - 先调 `applet.inspect({ depth: "light" })`（<500 tokens）看清 `renderer_type`（`webview`/`webview-h5`/`skyline`/`canvas`）、`framework`（`native`/`uni-app`/`taro`）、页面栈与状态摘要；
  - 需要点击/输入时调 `applet.inspect({ depth: "ui" })` 获取栈顶活跃页（含 Shadow DOM 与 `<web-view>` H5）的 `@eN`/`@hN` 可交互元素。
- **双轨动作 + 因果证据包 (`applet.act`)**：
  - **渲染层主轨道**（通吃 native/uni-app/taro/`open-type` 按钮）：`tap`、`input`、`scroll`、`tap_xy`（`coord_space="window"` 可直接点中 `flue.dll` 原生标题栏/返回键/弹窗及 WebView/Canvas）、`swipe`；
  - **逻辑层与门槛轨道**：`navigate`、`back`、`set_data`、`invoke_handler`、`set_dialog_policy`（按会话隔离）、`mock_location`（虚拟定位）、`clear_storage`、`wait`；
  - 每次 `applet.act` 自动返回降噪后的 **`causal_trace`**（路由变化、`data_diff`、本次新触发的业务请求/`wxapi`/云函数、弹窗与报错），一步顶四步。
- **完整窗口截屏 (`applet.screenshot`)**：
  - `applet.screenshot({ mode: "window", annotate: true })` 截取完整原生窗口（含 `flue.dll` 标题栏/弹窗 + WebView/Canvas，隐藏窗口亦支持无闪烁截屏），坐标与 `applet.act({ action: "tap_xy", coord_space: "window" })` 1:1 对齐。
- **操作轨迹导出 (`applet.trace`)**：随时 `list`/`export` 复现步骤与关联 `request_ids`。
- **深度抓包/改包/断点**：`network`、`fetch`、`wxapi.list`/`replay`、`cloud_capture.list`/`replay`、`console.eval`、`cdp_scripts`、`cdp.breakpoint`（默认开启反调试免疫 `setSkipAllPauses`，设断点自动解除并带超时保护）。
- **手机号授权弹窗**：遇到 `wx.getPhoneNumber` 原生弹窗可用 `confirm_phone_dialog({ action: "allow" })` 或 `applet.screenshot` + `tap_xy(coord_space="window")`。
- **实时显隐窗口**：随时调用 `set_window_visibility({ hide: false | true })`。

### Step 4：清理会话
- 分析结束后务必调用 `close_runtime({ session_id })` 释放小程序进程（仅关闭目标小程序，不影响共享宿主上其他并发会话；最后一个会话关闭时会自动清理全部宿主进程）。

---

## 4. 工作流 C：多小程序并发与多 Agent 协作

1. **零互踢并发**：同一微信账号可同时启动多个不同小程序（共享单宿主，全程仅登录 1 次，各自独立 `cdp_port` 与独立窗口显隐控制）。
2. **多 Agent 隔离**：
   - 每个独立连接的 MCP 客户端（包括多个并行 `-mcp stdio` 进程，底层已自动通过单例代理汇聚到同一主实例）都拥有独立的默认会话绑定；
   - **单 Agent 同时管理多个小程序时**，请在每次工具调用中显式传入 `session_id`，避免依赖默认焦点；
   - 若两个任务需要查看同一个已在运行的小程序，调用 `launch({ appid, reuse_if_running: true, wait_ready: true })` 直接复用现有 `session_id`。
3. **禁止随意改全局开关**：并发任务期间不要随意切换 `platform.spoof` 或 `confirm_phone_dialog({ auto: ... })`，以免影响其他同时分析的小程序。

---

## 5. 必知避坑清单

1. **业务 JS 在 `iframe[name=appContext]` 内，不在顶层 `window`**
   - 直接在 `console.eval` / `cdp_evaluate` 执行 `wx.xxx` 或 `getCurrentPages()` 会报 `ReferenceError`。
   - 正确写法：先取 `const w = document.querySelector('iframe[name=appContext]')?.contentWindow`，再访问 `w.wx`、`w.__wxConfig`、`w.getCurrentPages()`。
2. **全窗口视觉与坐标对齐**
   - `applet.screenshot({ mode: "window" })` 截取的是完整原生窗口（含 `flue.dll` 渲染的标题栏、返回键、胶囊与原生弹窗），其像素坐标与 `applet.act({ action: "tap_xy", coord_space: "window" })` / `swipe` 严格 1:1 对应；需要硬件级鼠标输入时可传 `input_mode: "os"`（需窗口可见）。
3. **搜索防风控**
   - `search_mini_programs` 的 `wechat` / `yyb` 源均使用登录账号请求线上服务，结果缓存 10 分钟；切勿在循环里批量搜词。
4. **验证与收尾**
   - 遇到异常或会话无响应时，先调 `runtime_status({ include_processes: true })` 确认各会话 `state`、`active_appid`、`cdp_port` 与宿主状态，不要盲目重复 `launch`。
