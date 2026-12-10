# WMPF Workbench MCP 工具速查与脚本模板

## 1. 工具分类总览（57 个工具）

| 分类 | 工具列表 | 说明 |
|---|---|---|
| 自动化交互与观察 | `applet.inspect`, `applet.act`, `applet.batch`, `applet.recon`, `applet.screenshot`, `applet.trace` | 分层观察（渲染/框架/Shadow DOM `@eN`）、双轨交互+因果证据包、批量流水线、一键侦察、完整窗口截屏与窗口坐标点击、复现轨迹 |
| 账号与发现 | `login_status`, `search_mini_programs`, `get_app_detail`, `index`, `package.resolve` | 账号状态、搜索 `appid`、本地包索引与三层 `source_readiness` |
| 生命周期与窗口 | `launch`, `close_runtime`, `set_window_visibility`, `runtime_status`, `jump_mini_program`, `confirm_phone_dialog`, `platform.spoof` | 启动/关闭/显隐/二跳/弹窗/平台伪装 |
| CDP 基础调试 | `cdp_local_targets`, `cdp_connect`, `cdp_select`, `cdp_evaluate`, `cdp_send`, `cdp_events`, `cdp_scripts`, `console.list`, `console.eval`, `cdp.breakpoint` | 底层求值、脚本读取、事件流、控制台、断点 |
| 流量抓包与拦截 | `network`, `fetch`, `netlog` | HTTP/WS 抓包查询与对比、请求拦截改包、离线 NetLog |
| 运行态 Hook 与路由 | `wxapi.capture/list/replay/delete`, `cloud_capture.install/list/replay/delete`, `route.list/navigate/guard`, `userscript.add/list/get/update/remove/enable/disable/reload` | 微信 JSAPI、云函数、路由导航、持久 Userscript |
| 静态导出与扫描 | `export_mini_program`, `export_status`, `decrypt_wxapkg`, `extract_api_surface`, `scan.rules`, `scan.run`, `scan.report` | 任意包导出解包、运行态包解密、接口面提取、敏感扫描 |

> 所有运行时会话工具均支持可选 `session_id` 参数；省略时自动路由到当前 Agent 绑定的默认会话。

---

## 2. 常用 `iframe[name=appContext]` JS 求值模板

### 读取当前小程序 AppID 与基础配置
```javascript
(() => {
  const w = document.querySelector('iframe[name=appContext]')?.contentWindow;
  if (!w) return { ok: false, error: 'appContext iframe not ready' };
  const cfg = w.__wxConfig || {};
  return {
    ok: true,
    appId: (cfg.accountInfo && cfg.accountInfo.appId) || cfg.appid || '',
    envVersion: cfg.envVersion || '',
    entryPagePath: cfg.entryPagePath || '',
    pageCount: Array.isArray(cfg.pages) ? cfg.pages.length : 0
  };
})()
```

### 读取当前页面栈与当前页面 data
```javascript
(() => {
  const w = document.querySelector('iframe[name=appContext]')?.contentWindow;
  if (!w || typeof w.getCurrentPages !== 'function') return { ok: false };
  return w.getCurrentPages().map(p => ({
    route: p.route,
    options: p.options,
    dataKeys: p.data ? Object.keys(p.data) : []
  }));
})()
```

### 读取小程序本地 Storage 键值
```javascript
(() => {
  const w = document.querySelector('iframe[name=appContext]')?.contentWindow;
  if (!w || !w.wx || typeof w.wx.getStorageInfoSync !== 'function') return { ok: false };
  const info = w.wx.getStorageInfoSync();
  const entries = {};
  for (const k of (info.keys || []).slice(0, 50)) {
    try { entries[k] = w.wx.getStorageSync(k); } catch (e) { entries[k] = '<err>'; }
  }
  return { keys: info.keys, entries };
})()
```

---

## 3. 常用操作组合速查

### 抓包定位接口并对比两次请求
1. `network({ action: "list", session_id, url_contains: "/api/", limit: 30 })`
2. `network({ action: "get", session_id, request_id: "...", include_body: true, include_post_data: true, pretty: true })`
3. `network({ action: "diff", session_id, request_id_a: "...", request_id_b: "..." })`

### 动态改包测试越权 / 参数篡改
1. `fetch({ action: "enable", session_id, patterns: ["*order*"], auto_continue_ms: 15000 })`
2. 触发小程序请求（或 `route.navigate`）
3. `fetch({ action: "list", session_id })` 获取暂停的 `request_id`
4. `fetch({ action: "continue", session_id, request_id, post_data: "..." })` 或 `fulfill` 返回伪造响应
5. 测试完毕务必 `fetch({ action: "disable", session_id })`

### 逆向签名函数（断点 + 求值）
1. `cdp_scripts({ session_id })` 查找业务脚本 `script_id`
2. `cdp_scripts({ session_id, script_id, offset: 0, max_bytes: 20000 })` 读取代码定位行号
3. `cdp.breakpoint({ action: "set", session_id, script_id, line: 123 })`
4. 触发请求后 `cdp.breakpoint({ action: "wait", session_id, wait_ms: 8000 })`
5. 命中后 `cdp.breakpoint({ action: "eval", session_id, frame: 0, expression: "JSON.stringify(params)" })`
6. `cdp.breakpoint({ action: "resume", session_id })` 与 `remove` 清理断点

### 窗口坐标点击与原生弹层
1. `applet.screenshot({ session_id, mode: "window", grid: true })`
2. 读返回的 `content_rect` / `geometry`（均为窗口物理像素，`dpi_scale` 给出缩放）：
   - `geometry.stable == true`：可直接用截图坐标；
   - `stable == false`：活动页偏移（页面过渡/分屏），用 `active_frame_rect` 取相对坐标，或等过渡结束。
3. 页面内容优先 `applet.act({ action: "tap", session_id, ref: "@e1" })`（CDP，不受 DPI/偏移影响）。
4. 原生标题栏/返回键/胶囊/胶囊菜单/`wx.showModal`/“即将打开…”确认框：
   `applet.act({ action: "tap_xy", session_id, x, y, coord_space: "window", require_stable: true })`
5. `input_mode` 默认 `auto`（PostMessage，不移动光标）；`os` 默认禁用，只有 `WMPF_ALLOW_OS_INPUT=1` 且窗口在最顶层才可用。

### 触发并取消“即将打开小程序”确认框（验证原生弹层坐标点击）
1. 在 `iframe[name=appContext]` 内调用 `w.wx.navigateToMiniProgram({ appId: "wx...", envVersion: "release", fail: e => w.__jump = e })`（不要启动 native jump hook）
2. `applet.inspect` 的 `dialogs.recent_modals` 出现 `title: "即将打开“…”小程序"`
3. `applet.screenshot` 取“取消”坐标 → `applet.act(tap_xy, coord_space="window")`
4. `cdp_evaluate` 读回 `w.__jump`，应为 `navigateToMiniProgram:fail cancel`

---

## 4. 常见排障

| 现象 | 原因与处理 |
|---|---|
| `launch` 立即返回 `state: "starting"` | 未传 `wait_ready: true`；重新等待或改用 `wait_ready: true` |
| `console.eval` 报 `wx is not defined` | 误在顶层 `window` 求值；改从 `iframe[name=appContext]` 的 `contentWindow` 读取 |
| `launch` 返回登录错误 / `login_required` | 账号未登录或会话过期；先调 `login_status`，提示用户在桌面 GUI「账号」页重新扫码 |
| `launch` 报错 `该账号下小程序 xxx 已在运行中` | 已有会话在跑同一 `appid`；改调 `runtime_status` 获取已有 `session_id`，或传 `reuse_if_running: true` |
| 遇到手机号授权弹窗卡住 | 原生 Views 弹窗，直接调 `confirm_phone_dialog({ action: "allow" })` 或 `deny` |
| 偶尔遇到 `host_reset` / `bad_preload` | 传 `restart_on_failure: true` 自动重建一次即可恢复 |
| `tap_xy` 返回 `code: "window_unstable"` | 活动 page-frame 未覆盖渲染区（页面过渡/分屏）；等过渡结束、改用 `active_frame_rect` 相对坐标，或改用元素点击 |
| `tap_xy` 返回 `input_mode=os` 被拒绝 | 默认禁用；改用 `message`/`cdp`，确需硬件级输入时设 `WMPF_ALLOW_OS_INPUT=1` 并确保窗口在最顶层 |
| 旧版工具把 `content_rect` 当 CSS 像素 | 新版 `content_rect`/`geometry` 是窗口物理像素；按 `dpi_scale` 换算，或直接使用窗口坐标 |
