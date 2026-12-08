# 单宿主多小程序并发调试与两级 HostPool 架构规划（2026-12-08）

- **日期**：2026-12-08
- **分支**：`release/1.0.9`
- **范围**：`hostcpp`、`tools/*.js`、`native/worker`、`native/internal/hostruntime`、`native/internal/core`、`native/internal/launch`、`native/internal/account`、`native/cmd/workbench-gui`
- **前置实证**：[2026-11-29-window-screencast-multibridge-acceptance.md](2026-11-29-window-screencast-multibridge-acceptance.md)

---

## 1. 背景与根因

多桥（多端口 `9421/62000`、`9422/62001`、多 `cdpPool`）在端口与 CDP 协议层已支持并发，但实际同一微信账号并发打开多个小程序时仍会掉线/互踢，根因有三层叠加：

1. **一会话一宿主导致 `ilink` 同账号互踢**：当前每次 `Launch` 都新分配 `runtime-profile-slot-N` 并拉起一套独立的 `wmpfhost_integrated.exe` + `WeChatAppEx.exe` + `ilink` 长连。实测证据表明，Session B 完成 `ilink.ThirdAppLogin.result` 后仅 0.4 秒，Session A 的 `WeChatAppEx` 即被上游踢线关闭。
2. **`WMPF_FORCE_LOGIN=1` 放大互踢**：worker 固定注入 `WMPF_FORCE_LOGIN=1`，导致每次新会话都强制重新调用 `/pc_yyb_auth/pcyyb_get_wx_login_buffer_auth` 拉取新 `login_buffer` 并执行 `ThirdAppLogin`。
3. **上层状态单实例耦合**：
   - `worker/main.cpp` 按进程 PID 隐藏全部窗口，同进程多小程序会误隐藏其他小程序窗口；
   - `tools/activate_reused_runtime.js` 把进程内所有 `runtime+0x258` 写死为单一 `launchConfig.targetPort`；
   - `core.Service` 中 `NetworkTool`、`FetchTool`、`BreakpointTool`、`OnSetup`、`Dynamic` 存在单会话假设，多会话并行时会互清状态或跳过自动注入；
   - 并发 `MintLaunch` 在 `access_token` 过期时可能同时触发 `refreshAndApply` 导致旧 token 失效。

---

## 2. 目标架构：两级 `HostPool -> AppletSession` 模型

将**宿主（Host）生命周期**与**小程序会话（AppletSession）生命周期**解耦：

```text
HostPool（按 account_openid + game_type_group 索引）
│
├── Host[账号A]（常驻：1 wmpfhost + 1 WeChatAppEx + 1 worker + 1 ilink 登录态）
│    ├── cmdDir/          （宿主串行命令队列：LAUNCH / CLOSE / SHUTDOWN）
│    ├── port-routes.json （动态路由表：appid -> targetPort）
│    ├── window-policy.json（精细窗口策略：appid -> hide|show）
│    ├── jumpMu           （跳板独占锁，仅覆盖二跳“借板→跳转→关板”数秒窗口）
│    │
│    ├── AppletSession s1 (wxAAA，直启) ──→ Bridge 9421/62000 ──→ cdpPool[s1] + NetworkTool[s1]
│    ├── AppletSession s2 (wxBBB，二跳) ──→ Bridge 9422/62001 ──→ cdpPool[s2] + NetworkTool[s2]
│    └── AppletSession s3 (wxCCC，二跳) ──→ Bridge 9423/62002 ──→ cdpPool[s3] + NetworkTool[s3]
│
└── Host[账号B]（多账号扩展位：不同 openid 自动落到独立宿主与独立 profile）
     └── AppletSession s4 (wxAAA，双账号对比) ──→ Bridge 9424/62003 ──→ cdpPool[s4]
```

### 核心不变式
- **同账号零重复登录**：同一 `Host` 仅在首次冷启动时完成 `ThirdAppLogin`，第 2..N 个小程序仅调用 `MintLaunch`（生成 `launch.bin`）并通过控制通道在已登录宿主内调用 `LaunchApplet`，零踢线且冷启动从 ~25 秒降至数秒。
- **独立调试桥隔离**：每个 `AppletSession` 独享一对 `(targetPort, cdpPort)` 和独立的 `bridge.Server`，互不覆盖 `activeTarget`、互不丢事件。
- **100% 精确窗口归属（方案 2）**：通过 Frida 在 `flue.dll` 窗口创建/绑定处直接上报 `{event: "window.bind", appid, hwnd}`，按 HWND 精确隐显，彻底杜绝异步乱序与误伤其他窗口。
- **完全向后兼容**：所有现有单会话模式、fixture 测试、MCP 工具契约与 GUI 交互保持兼容。

---

## 3. 分层详细设计

### 3.1 C++ 宿主常驻命令循环（`hostcpp/main.cpp`）
- 新增可选环境变量 `WMPF_CMD_DIR`。未设置时保持原有单小程序行为 100% 不变。
- 设置 `WMPF_CMD_DIR` 时，宿主完成 `IBC` + 登录 + 首个 `LaunchApplet(kAppId)` 后，在 `Pump(100)` 主循环中按文件名顺序轮询 `WMPF_CMD_DIR\*.cmd`（由 Go 侧原子写临时文件再 `Rename` 为 `.cmd` 投递）：
  - `LAUNCH\n<req_id>\n<appid>\n<cfg_path>`：读取 `cfg_path` 二进制，设置 `g_activeLaunchAppid = appid`，调用 `mvt[3](mgr, appid, cfg.data(), cfg.size(), launchCb)`，打印 `[applet_cmd] op=launch req=<req_id> appid=<appid> ret=0x...`。
  - `CLOSE\n<req_id>\n<appid>`：调用 `mvt[4](mgr, appid)`，打印 `[applet_cmd] op=close req=<req_id> appid=<appid> ret=0x...`。
  - `SHUTDOWN\n<req_id>`：打印 `[applet_cmd] op=shutdown req=<req_id>` 并正常退出循环。
- `OnAppletEvent` 回调打印 `[applet_ev] code=<c> appid=<g_activeLaunchAppid> msg=<msg>`，配合 Go 侧串行提交，消除多小程序回调归属歧义。

### 3.2 Frida 动态端口分流与精确 `window.bind` Hook（`tools/`）

#### A. 动态端口分流（`tools/activate_reused_runtime.js`）
- 扩展 `applyTargetUrl(runtime, appid)`：
  1. 若 `launchConfig.portRoutesFile` 非空，安全读取 JSON（`File.readText()` + `finally { f.close() }`），按 `appid` 查找端口；
  2. 命中有效端口（`1..65535`）则将 `ws://127.0.0.1:<port>` 原地写入 `runtime+0x258`（24B inline SSO）；
  3. 未配置或未命中时回落至 `launchConfig.targetPort`（完全兼容旧单会话模式与单测）。

#### B. 精确 `window.bind` / `window.unbind` Hook（`tools/native_window_hook.js`）
基于对 `flue.dll`（`5.10.7300.414`）反汇编的实证验证：
- **`applet::AppletRuntime::ShowAppletWindow(bool, bool)`**：RVA `0x25a8e40`（`rcx = AppletRuntime*`，`[rcx+0x98]` 为 `appid` SSO 字符串，`[rcx+0x58]` 为 `AppletWindowImpl*`）。
- **`AppletWindowImpl::Show()`**：RVA `0x28c90d0`（`rcx = AppletWindowImpl*`，`[rcx+0x408]` 写入 `appid`，随后在同一 UI 线程同步调用 `views::Widget::Init` `0x28A2BB0` → `CreateWindowExW` 创建 Win32 顶层 `HWND`）。
- **Hook 协同机制**：
  1. 在 `ShowAppletWindow` (`0x25a8e40`) `onEnter` 推入 `pendingAppidByTid[tid] = {appid, runtime}`；在 `AppletWindowImpl::Show` (`0x28c90d0`) `onEnter` 作为补充兜底（读取 `[this+0x408]` 或继承外层栈顶 `appid`）；各自在 `onLeave` 弹出。
  2. Hook `user32.dll!CreateWindowExW`：
     - `onEnter` 记录 `dwStyle = a[3]`、`hwndParent = a[8]`；
     - `onLeave(hwnd)` 当 `hwnd != 0`、非子窗口 `(dwStyle & 0x40000000) == 0`、非 `HWND_MESSAGE`（`hwndParent != -3`）且当前 `tid` 栈顶有有效 `appid` 时：
       - 记录 `hwndToAppid[hwnd] = appid`、`runtimeToHwnd[runtime] = hwnd`；
       - 立即在 `ShowWindow` 绘制第一帧**之前**上报 `{event: "window.bind", appid, hwnd, runtime, source: "create"}`！
  3. 若 `ShowAppletWindow` 复用已有窗口未触发 `CreateWindowExW`，在 `onLeave` 若命中 `runtimeToHwnd[runtime]`，补发 `{event: "window.bind", appid, hwnd, runtime, source: "reuse"}`。
  4. Hook `user32.dll!DestroyWindow`：释放已追踪 `hwnd` 时上报 `{event: "window.unbind", appid, hwnd}`。

### 3.3 Worker 精确 HWND 隐显控制（`native/worker/main.cpp`）
- `Config` 新增可选字段：`cmd_dir`、`port_routes_file`、`window_policy_file`。
- `launchConfig` 注入 `portRoutesFile`；宿主环境变量注入 `WMPF_CMD_DIR`；内嵌脚本追加 `NATIVE_WINDOW_HOOK_SOURCE`。
- `Observer::message()` 解析 `window.bind` / `window.unbind`，在 `windowMutex` 保护下维护 `hwndToAppid` 表。
- 窗口隐显策略：
  - **共享宿主模式（配置了 `window_policy_file`）**：
    - 轮询读取 `window_policy_file`（每行 `<appid>=hide` 或 `<appid>=show`，原子更新）；
    - 仅对 `hwndToAppid` 中已精确绑定的 `(hwnd, appid)` 执行隐显决策：
      - `policy[appid] == "hide"` → `cloakOneWindow(hwnd, pid)`；
      - `policy[appid] == "show"` 且在 `cloakedWindows` 中 → `restoreOneWindow(hwnd)`（独立恢复单个窗口，绝不影响同进程其他小程序窗口！）；
    - `window.bind` 到来时立即按当前策略处理，实现零闪烁隐藏。
  - **传统单会话模式（未配置 `window_policy_file`）**：100% 沿用原有 `shouldHideWindow()` + `EnumWindows(hideWindow)` 逻辑。

### 3.4 并发 Token 刷新防护与账号标识（`native/internal/launch` & `native/internal/account`）
- `launch.Client` 对 `refreshAndApply` 增加按 `openid` 分组的进程内单飞合并（singleflight），防止并发 `MintLaunch` 在 `access_token` 临界过期时重复刷新互踢。
- `account.Client` 增加 `AccountKey(ctx)`（返回当前账号 `openid`，用于 `HostPool` 分桶，不暴露敏感凭据）及 `SessionFor(ctx, accountID)` 扩展位。

### 3.5 两级 HostPool 与共享宿主运行时（`native/internal/hostruntime`）
- 新增 `sharedHost` 结构与 `Manager.hosts map[string]*sharedHost`：
  - 首次针对某 `accountKey` 启动小程序时创建 `sharedHost`（分配 1 个 profile slot、创建 `cmdDir`/`port-routes.json`/`window-policy.json`、启动 1 个 `wmpf-observer.exe`），登录一次并启动首个小程序。
  - 同一 `accountKey` 启动第 2..N 个不同小程序时：
    - 复用已登录 `sharedHost`，仅调 `MintLaunch` 生成 `launch.bin`（**零登录票据请求、零 `ThirdAppLogin`**）；
    - 分配独立 `(targetPort, cdpPort)` 并启动独立 `bridge.Server`；
    - 原子更新 `port-routes.json` 与 `window-policy.json`，通过 `cmdDir` 串行投递 `LAUNCH`；
    - 等待本会话独立的 `bridge.Server` `miniapp.setup` 就绪。
  - 同一 `accountKey` 下重复启动已在运行中的同一 `appid`（非跳板二跳），明确返回可读错误避免 `WeChatAppEx` 复用冲突。
  - `CloseSession(sid)`：在共享宿主上仅关闭该 `appid`（移除路由表、投递 `CLOSE`、关闭该会话独立 `bridge.Server`）；仅当该宿主下最后一个活跃会话关闭（或 `Manager.Close()`）时关闭常驻宿主并验证进程树清理。
  - 异常联动：常驻宿主进程意外退出或收到 `ilink.Logout.result` 时，级联终止该宿主下所有活跃 `AppletSession` 并释放全部端口与槽位。
  - 暴露供 `core.Service` 编排二跳和窗口控制的方法：`AcquireBridgeJump`、`SetRoutePort`、`ClearRoutePort`、`SetAppWindowHidden`、`CloseAppletOnHost`。

### 3.6 Core 多会话编排与上层工具隔离（`native/internal/core`）
- **共享宿主二跳并发编排**：
  - `twoHop` 启动前通过 `AcquireBridgeJump` 获取宿主级 `jumpMu`（只锁“借板→跳转→关板”数秒，结束后立即释放）。
  - 跳转前同时将 `bridgeAppID -> targetPort` 与 `targetAppID -> targetPort` 写入 `port-routes.json`，并将两者窗口策略设为 `hide`；跳到目标后调用 `CloseAppletOnHost(sid, bridgeAppID)` 关掉跳板、移除跳板路由，再按 `UserHideWindow` 将 `targetAppID` 设为 `show`（全程零影响同宿主其他运行中的小程序）。
- **上层单实例组件按会话隔离**：
  - `OnSetup(ctx, sessionID, appid)`：精准连接到该 `sessionID` 自己的 `cdp.Session` 注入 Userscript / CloudCapture / WxapiCapture，不再因其他会话处于活动态而跳过新会话。
  - `NetworkTool`：`s.networks map[string]*NetworkTool`，支持多会话独立并行抓包落库 `netdb`，`SelectSession` 切换焦点不再清空其他会话内存态。
  - `FetchTool` 与 `BreakpointTool`：改为按 `sessionID` 索引的 map（默认路由当前活动会话，兼容全部现有 MCP 参数，支持可选 `session_id`）。
  - `Dynamic`：增加 `WithCDP(conn)`，支持对任意指定会话定向执行 Userscript / Wxapi / Cloud / Route 操作。

### 3.7 GUI 桌面端适配（`native/cmd/workbench-gui`）
- `SetSessionWindowHidden(session, hidden)` 在共享宿主下通过 `SetAppWindowHidden` 精确控制对应小程序的 `HWND`，不影响其他运行中会话。
- `Shutdown()` 干净关闭所有常驻宿主与附属会话。

---

## 4. 实施步骤与本地 Git 提交计划

| 步骤 | 内容 | 验证方式 |
|---|---|---|
| Step 1 | 提交本规划文档 `docs/plans/2026-12-08-shared-host-multi-applet-plan.md` | 文档评审 |
| Step 2 | `hostcpp/main.cpp` 常驻命令队列（`LAUNCH`/`CLOSE`/`SHUTDOWN` + `[applet_ev]` 带 `appid`） | `hostcpp/build.bat` MSVC 编译通过 |
| Step 3 | `tools/activate_reused_runtime.js` 动态 `port-routes.json` + `tools/native_window_hook.js` (`window.bind`/`window.unbind`) + `native/worker/build.ps1` | `node --test tools/*.test.cjs` 全部通过 |
| Step 4 | `native/worker/main.cpp` 按 `window.bind` + `window-policy.json` 实现精确 HWND 隐显与共享宿主配置透传 | `native/worker/build.ps1` MSVC 编译通过 |
| Step 5 | `native/internal/launch` `singleflight` 刷新防护 + `native/internal/account` `AccountKey` / 多账号扩展位 | `go test ./internal/launch ./internal/account` |
| Step 6 | `native/internal/hostruntime` 两级 `HostPool` + 共享宿主多小程序调度与单测 | `go test ./internal/hostruntime` |
| Step 7 | `native/internal/core` 共享宿主二跳 `jumpMu` + Per-Session `NetworkTool`/`FetchTool`/`BreakpointTool`/`OnSetup`/`Dynamic` | `go test ./internal/core ./internal/dynamic` |
| Step 8 | `native/cmd/workbench-gui` 精确窗口隐显与退出清理适配 | `go test ./cmd/workbench-gui` |
| Step 9 | 全量测试 + 重新编译所有原生组件与 `wmpf-gui.exe` + 部署至 `E:\wxxcx\_中文路径验证\WMPF工作台\trim` | 全仓 Go/JS 单测 + SHA-256 校验 |

---

## 5. 兼容性与风险防线

1. **所有现有单测 100% 保持通过**：fixture 模式与旧单会话测试路径保留完整兼容，不破坏既有契约。
2. **端口与 SSO 长度约束**：`ws://127.0.0.1:65535` 仅 20 字节（`<= 22`），安全落在 `runtime+0x258` inline SSO 内；`mark < 0` 时拒绝写入并打诊断事件。
3. **`window.bind` 精确过滤**：过滤 `WS_CHILD` 与 `HWND_MESSAGE`（`-3`），避免绑定 Chromium 内部不可见辅助窗口。
4. **崩溃与踢线兜底**：常驻宿主若被外部踢线（`ilink.Logout.result`）或崩溃，级联回收其下所有逻辑会话、释放端口与锁，防止产生僵尸会话。
