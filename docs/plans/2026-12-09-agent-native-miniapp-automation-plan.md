# Agent-Native 多小程序并发自动化调试与测试架构规划

- **日期**：2026-12-09
- **适用分支**：`release/1.0.9`（基于已完成的多小程序共享宿主 `HostPool`、按 `appid` 窗口隐藏、`stdio ↔ HTTP` 自动汇聚代理与每 MCP 客户端默认会话隔离架构）
- **状态**：规划评审稿（待确认后先执行 Phase 0 真机 Spike）

---

## 1. 背景、目标与明确非目标

### 1.1 问题背景
当前工作台已完成：
- 同账号共享单宿主多小程序并发（零互踢、独立 `target_port`/`cdp_port`、`flue.dll` `window.bind` 按 `appid` 隐藏窗口）；
- 多 Agent 并发 MCP 接入（`stdio ↔ HTTP` 单例代理汇聚 + 按 MCP 客户端隔离默认会话 + 51 个工具全量适配 `session_id`）。

但在**“让 AI Agent 自动化操作、调试和测试小程序”**这一层，目前仍主要依赖裸 CDP（`cdp_evaluate` / `cdp_send`）与零散路由/抓包工具，存在六类现实瓶颈：
1. **源码供给与调试节奏不匹配**：运行态 `decrypt_wxapkg` 只能解已渐进加载的残缺分包；内置 `export_mini_program` 能拉全量包但耗时长（30s~数分钟），不能阻塞动态调试启动。
2. **跨端框架与混淆导致“纯逻辑直调”不可靠**：70%~80% 的真实商用小程序由 uni-app（`bindtap="__e"`）、Taro（`bindtap="eh"`）、深层自定义组件或混淆包构建，且 `open-type="getPhoneNumber"` 等特权按钮强制要求真实用户手势，不能假设反编译后可直接逻辑调用。
3. **WMPF PC 底层不是标准 Chrome 多 Target 模型**：实查 `native/internal/bridge/server.go` 可知，WMPF 通过微信自研 XWeb protobuf 通道接入，`AppIndex` 容器内以 iframe + 执行上下文组织逻辑层与页面渲染层（且 `Page.getFrameTree` 会崩溃被禁用），不能直接照搬 `Target.setAutoAttach`。
4. **动作与观测割裂、噪声大**：Agent 执行一次交互后仍需手动查路由、查 `network`、查 `wxapi`、查 `console`，极易陷入多轮拼图与 Token 爆炸。
5. **真实页面生态复杂**：`<web-view>` 内嵌 H5、Skyline/Canvas 无 DOM 页、无限 `debugger;` 反调试陷阱、隐私/定位/授权/验证码门槛普遍存在。
6. **多 Agent 并发约束**：必须 100% 后台无焦点可运行（不能互相抢 OS 窗口焦点）、按 `session_id` 隔离状态与弹窗/定位策略、对共享宿主截屏和断点做好防 OOM / 防锁死保护。

### 1.2 核心设计目标
1. **三层渐进源码供给（永不阻塞）**：内存态（0s）→ 运行态增量包（按需）→ 后台全量导出（异步补齐）。
2. **自适应双引擎交互**：先识别渲染类型与前端框架；以**活跃渲染帧无焦点真实交互**作为通吃主引擎，以**逻辑层直操**作为加速器，以 **H5 / 坐标 / 单帧截屏**作为兜底。
3. **高内聚、低工具膨胀**：严格收敛 MCP 工具面，仅新增 **4 个复合工具**（`applet.inspect` / `applet.act` / `applet.screenshot` / `applet.trace`），避免把 51 个工具膨胀到 65+。
4. **动作自带因果证据包（Causal Trace）**：每次 `applet.act` 自动返回降噪后的路由变化、`page.data` diff、本次新触发的 HTTP/WS/`wxapi`/云函数、弹窗文案与异常，把 4~5 轮调用压缩为 1 轮。
5. **多小程序 & 多 Agent 并发原生安全**：全部状态按 `session_id` 隔离，单小程序动作串行互斥、跨小程序完全并行；需要人工介入或直观观察界面时，直接复用已有 `set_window_visibility(session_id, hide)` 切显单窗口，不重复造轮子。

### 1.3 明确非目标（Scope Boundary）
- **工具保持中立，不做业务红线硬拦截，也不做反风控/人机校验绕过辅助**：工具层只提供通用、标准的观察与交互原语；不内置业务安全审批拦截器（如不拦截 `wx.requestPayment` 或按按钮文案阻断），也不内置任何验证码/人机校验/生物核身破解模块。
- **不新增冗余窗口协同原语**：窗口显示与隐藏统一由已有的 `set_window_visibility` 工具承担，`applet.act` 不额外引入 `request_human` / `resume_headless`。

---

## 2. 总体架构设计

### 2.1 分层架构图

```mermaid
flowchart TD
    A1["Agent 1 (stdio proxy / HTTP)"] --> M["MCP Server (per-client default session)"]
    A2["Agent 2 (stdio proxy / HTTP)"] --> M

    M --> T1["applet.inspect"]
    M --> T2["applet.act (per-session actionMu)"]
    M --> T3["applet.screenshot (host semaphore)"]
    M --> T4["applet.trace"]

    T1 & T2 & T3 & T4 --> SA["SessionAutomationState[session_id]"]

    subgraph SA_BOX["Per-Session 隔离状态 (core/automation.go)"]
        SA --> CT["ContextTracker (executionContextId <-> appContext / page webviewId / web-view H5)"]
        SA --> REF["UIRefTable (@e1..@eN + pageGen)"]
        SA --> POL["DialogPolicy + LocationMock (注入各自 appContext)"]
        SA --> CUR["CausalCursors (net/wxapi/cloud/console 水位线)"]
        SA --> TR["ActionTraceRing (最近 N 步复现轨迹)"]
    end

    SA --> ENG1["主引擎: 活跃渲染帧无焦点交互 (DOM/Shadow/Touch/Input)"]
    SA --> ENG2["加速引擎: AppService 逻辑直驱 (navigate/back/set_data/invoke)"]
    SA --> ENG3["兜底引擎: <web-view> H5 / 坐标手势 / 限流单帧截屏"]

    ENG1 & ENG2 & ENG3 --> BRIDGE["Per-Session CDP Bridge (cdp_port 62000+N)"]
    BRIDGE --> HOST["Shared WMPF Host (单登录态 + 按 appid 隐藏窗口)"]

    SRC["三层渐进源码: L0 内存 __wxConfig+cdp_scripts / L1 运行态解密 / L2 后台全量 export"] -.-> T1
    SRC -.-> T4
```

### 2.2 为什么必须按 `session_id` 建立独立的 `SessionAutomationState`
在共享单宿主多小程序并发模式下，一个 `core.Service` 内会同时存活多个活跃小程序（各自拥有独立 `cdp_port` 与 `cdp.Session`）：
- `cdpPool[ws]`、`networks[ws]`、`fetches[ws]`、`breakpointsMap[ws]` 已完成按会话隔离；
- 新增 `automations map[string]*SessionAutomation`（以 `ws` / `session_id` 为键），并在 `closeSessionResources(ctx, sid)` 时同步清理释放：
  - **绝不把 `@eN` 元素表、弹窗策略、虚拟定位、因果水位线放在全局单例上**；
  - 每个 `SessionAutomation` 自带 `actionMu sync.Mutex`：不同小程序的 `applet.act` 完全并行；如果两个 Agent 通过 `reuse_if_running=true` 共享同一个 `session_id`，它们的写操作自动串行排队，防止把页面状态搅乱。

### 2.3 三层渐进源码供给机制（解决“残缺包 vs 导出慢”）

| 层级 | 来源 | 就绪耗时 | 覆盖范围 | 典型用途 |
|---|---|---|---|---|
| **L0（内存态）** | `iframe[name=appContext]` 的 `__wxConfig` + CDP `cdp_scripts`（V8 已加载脚本）+ 当前渲染帧 DOM | **0s（随 `debug_ready` 即刻可用）** | 全量路由表（含未下载分包路径）、已加载分包真实 JS、当前页状态与控件 | 立即开始动态探索、路由直达、接口抓包、断点调试 |
| **L1（运行态磁盘包）** | `runtime-profile` 已渐进落盘的分包 + `decrypt_wxapkg` | **2~10s（按需触发）** | 已访问过的主包/分包（含二跳未收录小程序） | 需要查看某个已访问页面的 WXML/WXSS 源码 |
| **L2（全量权威包）** | `export_mini_program(all_packages=true, unpack=true, beautify=true)` 后台异步任务 | **30s~3min（完全后台异步，不阻塞动态流程）** | 全部主包/分包/独立分包源码 | 全量静态扫描（`scan.run`）、生成未访问页面的静态路由-接口图谱（`source.page_map`） |

**衔接方式**：
- 扩展现有 `get_app_detail` / `package.resolve` 的返回字段，增加 `source_readiness`:
  ```json
  {
    "l0_memory_ready": true,
    "l0_routes_count": 187,
    "l0_loaded_scripts": 42,
    "l1_runtime_packages": ["__APP__.wxapkg", "_sub_order.wxapkg"],
    "l2_full_export": { "available": false, "task_id": "exp-xxx", "state": "running", "unpacked_dir": "" }
  }
  ```
- Agent 永远不需要卡死等待 L2；L2 后台完成后即可按需调用静态图谱或全量扫描。

---

## 3. Phase 0 先导技术验证（Spike，实施前必做）

在写正式业务代码前，先用只读探针在真机 WMPF（5.10.7300.414）上对 **3 类真实小程序**（① 原生小程序、② uni-app/Taro 小程序、③ 含 `<web-view>` H5 的小程序）做 4 项实测，彻底消除底层猜测：

| 验证项 | 验证方法 | 决策分支 |
|---|---|---|
| **S1. 执行上下文与渲染帧可见性** | 监听 `Runtime.executionContextCreated`，打印每个 `contextId` 的 `name`/`origin`/`auxData`，并对比顶层 `AppIndex` 直接读 `iframe.contentDocument` 与按 `contextId` 调 `Runtime.evaluate` | 若 `contentDocument` 存在跨域或隔离限制，统一以 `ContextTracker` 按 `contextId` 执行；若同源可用则双路径支持并以 `contextId` 为权威 |
| **S2. 活跃页面 `webviewId` 精确匹配** | 连续 `navigateTo` 3 层页面，比对栈顶 `getCurrentPages().slice(-1)[0].__wxWebviewId__` 与各页面 iframe / executionContext 的映射规则（URL query、frame name、`__wxWebviewId__` 全局变量） | 固化 100% 精确的栈顶活跃页定位算法，杜绝误命中栈底隐藏页 |
| **S3. 后台隐藏窗口（Cloaked）手势有效性** | 在 `hide_window=true` 下实测 `Input.dispatchTouchEvent` vs `Input.dispatchMouseEvent` vs `Input.insertText` 对原生 `<wx-button>`、uni-app `__e`、Taro `eh`、`<wx-input>` 及 `open-type="getPhoneNumber"` 的触发结果 | 确定各控件类型的标准事件序列及 Exparser 同步校验逻辑 |
| **S4. 隐藏窗口完整 HWND 截屏、全窗口坐标点击与反调试** | 在 `hide_window=true`（cloaked/layered）与可见状态下，实测 Win32 `PrintWindow(PW_RENDERFULLCONTENT)` 截屏是否产出真实非黑帧（含 `flue.dll` 标题栏/原生控件 + WebView），实测子窗口 `PostMessage` 与 `SendInput` 点击原生返回键/WebView 按钮的效果，并验证 `Debugger.setSkipAllPauses({skip:true})` | 确定完整窗口截屏与全窗口坐标点击的精确实现路径（后台优先、按需无缝回退） |

---

## 4. 新增 4 个高内聚 MCP 工具详细契约

> 全部 4 个工具均声明可选 `session_id` 参数；省略时自动路由至当前 MCP 客户端绑定的默认会话（兼容多 Agent 并发）。

### 4.1 `applet.inspect` — 分层观察原语

**职责**：一次性看清“当前处于什么渲染环境/框架、在哪个页面、有哪些状态、界面上有哪些可交互元素、有没有拦截到弹窗或报错”。

**入参 Schema**：
| 字段 | 类型 | 默认值 | 说明 |
|---|---|---|---|
| `session_id` | `string` | 省略取当前 Agent 默认会话 | 目标会话 ID |
| `depth` | `enum("light","ui","full")` | `"light"` | `light` 仅状态与摘要（<500 tokens）；`ui` 附带活跃页交互元素树 `@eN`；`full` 附带裁剪后的完整 `page.data` 与 Storage 键 |
| `max_elements` | `integer` | `60`（上限 `150`） | `depth="ui"` 时最多返回的视口内可见交互元素数 |
| `include_storage` | `boolean` | `false` | 是否返回当前小程序 Storage 键清单与摘要 |
| `include_hidden_elements` | `boolean` | `false` | 默认过滤不可见/被遮挡元素；排障时可打开 |

**返回结构示例（`depth="ui"`）**：
```json
{
  "ok": true,
  "session_id": "6c2fd048bf65b33b",
  "appid": "wx23c4513414660371",
  "window_hidden": true,
  "renderer_type": "webview",
  "framework": "uni-app",
  "page_generation": 4,
  "page_stack": [
    { "index": 0, "route": "pages/index/index", "webview_id": 1 },
    { "index": 1, "route": "pages/goods/detail", "options": { "id": "10086" }, "webview_id": 3, "active": true }
  ],
  "active_page": {
    "route": "pages/goods/detail",
    "webview_id": 3,
    "data_keys": ["goodsInfo", "skuList", "selectedSku", "loading"],
    "data_preview": { "loading": false, "selectedSku": "M", "skuList": "[Array(6)]" },
    "data_truncated": true
  },
  "webview_frames": [],
  "ui": {
    "viewport": { "width": 414, "height": 736, "dpr": 2 },
    "scroll": { "top": 0, "height": 1820 },
    "elements": [
      {
        "ref": "@e1",
        "tag": "wx-input",
        "role": "input",
        "text": "",
        "placeholder": "请输入搜索关键词",
        "value": "",
        "rect": { "x": 16, "y": 52, "w": 320, "h": 36 },
        "in_viewport": true,
        "disabled": false,
        "open_type": "",
        "event_hint": "__e"
      },
      {
        "ref": "@e2",
        "tag": "wx-button",
        "role": "button",
        "text": "手机号一键登录",
        "rect": { "x": 24, "y": 640, "w": 366, "h": 44 },
        "in_viewport": true,
        "disabled": false,
        "open_type": "getPhoneNumber",
        "event_hint": "native:getPhoneNumber"
      }
    ],
    "total_matched": 28,
    "truncated": false
  },
  "dialogs": {
    "policy": { "modal": "observe", "action_sheet": "observe", "authorize": "allow", "privacy": "allow" },
    "recent_toasts": [{ "title": "已加入购物车", "at_ms": 1796735012000 }],
    "recent_modals": []
  },
  "console_error_count": 0
}
```

**关键实现细节**：
1. **渲染类型探测（`renderer_type`）**：
   - 检查栈顶页面是否含 `<web-view>` 元素且存在有效 H5 `src` → `"webview-h5"`（并在 `webview_frames` 返回 `{ src, context_id, title }`）；
   - 检查页面路由配置/渲染器标记是否为 Skyline → `"skyline"`；
   - 检查是否为主画布占据 >80% 视口且无可交互 WXML 节点（小游戏/Canvas 页）→ `"canvas"`；
   - 否则为 `"webview"`。
2. **前端框架探测（`framework`）**：
   - `page.$vm` 存在或 DOM 大量 `data-event-opts` / `bindtap="__e"` → `"uni-app"`；
   - `w.Taro` / 节点 `uid` + `eh` 特征 → `"taro"`；
   - 否则为 `"native"` 或 `"unknown"`。
3. **活跃渲染帧与 Shadow DOM 穿透算法**：
   - 仅扫描与栈顶 `webview_id` 匹配的渲染上下文，彻底排除栈底已隐藏页面；
   - 递归遍历 `el.shadowRoot` 与常规子节点，收集语义可交互元素（`<wx-button>`, `<wx-input>`, `<wx-textarea>`, `<wx-navigator>`, `<wx-picker>`, `<wx-switch>`, `<wx-checkbox>`, `<wx-radio>`, `<a>`, `<button>`, `<input>`, 带 `role="button"` / `cursor:pointer` / 绑定点击事件属性的可点击 `<wx-view>`）；
   - 过滤 `display:none` / `visibility:hidden` / `opacity:0` / 零宽高节点，并用中心点 `elementFromPoint` 过滤被弹窗蒙层遮挡的底层元素；
   - 将命中节点映射存入当前会话的 `UIRefTable`（同时记录 `page_generation` 与稳定定位路径，避免切页后误点失效 `@eN`）。

---

### 4.2 `applet.act` — 双轨执行 + 自动因果证据包

**职责**：统一承载小程序的全部交互、导航、逻辑直操、门槛治理与等待动作，每次调用自动持有 `session.actionMu` 并在执行完毕后返回**降噪后的因果证据包**。

#### A. 支持动作矩阵

| 轨道 | `action` | 核心参数 | 说明与适用场景 |
|---|---|---|---|
| **渲染层主轨道**（通吃所有框架） | `tap` | `ref` \| `text` \| `selector`, `index` | 在活跃 Page 帧（或 `frame: "webview"` H5 帧）定位节点 → 自动滚入视口 → 派发真实无焦点 Touch/Mouse 事件；支持 `open-type` 原生按钮 |
| | `input` | `ref` \| `text` \| `selector`, `value`, `clear` (默认 `true`), `submit` (默认 `false`) | 聚焦节点 → 清空 → `Input.insertText` + 触发 Exparser `input`/`confirm` → 读回实际值校验是否同步生效 |
| | `scroll` | `direction` (`up`/`down`/`left`/`right`), `distance`, `to_text`, `container_ref`, `pull_refresh` | 支持整页滚动、`<wx-scroll-view>` 容器内滚动、滚动至指定文本出现、下拉刷新 |
| | `tap_xy` | `x`, `y`, `coord_space` (`window`\|`viewport_ratio`\|`webview`), `input_mode` (`auto`\|`message`\|`os`\|`cdp`) | **全窗口真实坐标点击**：`window`/`viewport_ratio` 可直接命中 `flue.dll` 渲染的原生标题栏/返回键/胶囊/原生弹窗以及 WebView/Canvas/Skyline 任意区域，效果与真人点击整个小程序窗口一致；`webview` 走纯 CDP 坐标 |
| | `swipe` | `from_x`, `from_y`, `to_x`, `to_y`, `duration_ms`, `coord_space` (`window`\|`viewport_ratio`\|`webview`) | 全窗口拖拽/滑动（支持原生控件、轮播图、滚轮、小游戏画布） |
| **逻辑层加速轨道** | `navigate` | `path`, `method` | 复用现有 `route.navigate`（`reLaunch`→`switchTab`→`redirectTo`→`navigateTo`）并附带因果证据包 |
| | `back` | `delta` (默认 `1`) | 调用 `wx.navigateBack({ delta })`，免去点原生返回箭头 |
| | `set_data` | `data` (object), `component_selector` (可选) | 修改栈顶页面或指定自定义组件的 `data`（仅在 `native` 或明确路径下推荐使用） |
| | `invoke_handler` | `handler` (函数名), `event` (可选 mock event), `component_selector` (可选) | 直接调用栈顶 Page 或组件方法；若在 uni-app/Taro 上找不到该方法，返回清晰原因提示改用 `tap` |
| **门槛治理与协同轨道** | `set_dialog_policy` | `modal` (`observe`\|`confirm`\|`cancel`), `action_sheet` (`observe`\|`index:N`\|`cancel`), `authorize` (`observe`\|`allow`\|`deny`), `privacy` (`observe`\|`allow`\|`deny`) | **按 `session_id` 隔离**，在当前小程序 `appContext` 内拦截 `wx.showModal` / `wx.showActionSheet` / `wx.showToast` / `wx.authorize` / `wx.onNeedPrivacyAuthorization` |
| | `mock_location` | `enabled`, `latitude`, `longitude`, `speed`, `accuracy` | **按 `session_id` 隔离**，Mock `wx.getLocation` / `wx.getFuzzyLocation`，解决 LBS 门店/城市围栏 |
| | `clear_storage` | `keys` (可选，省略则清全部) | 调用 `wx.clearStorageSync()` / `wx.removeStorageSync()` 重置当前小程序业务态 |
| | `wait` | `wait_for` 对象 | 纯等待条件达成（路由变化 / 文本出现或消失 / 指定 URL 接口返回 / 网络静默） |

#### B. 动作后等待条件（`wait_for`）与默认静默策略
```json
{
  "idle_ms": 400,
  "timeout_ms": 8000,
  "route_change": false,
  "url_contains": "/api/order/create",
  "text_appear": "提交成功",
  "text_disappear": "加载中"
}
```
- 省略 `wait_for` 时：默认执行一个轻量的短静默等待（最少 `250ms`，若检测到正在飞行的业务请求则最多等到 `1500ms` 静默），兼顾速度与证据完整性。
- 指定 `url_contains` 时：直接联动该会话独立的 `NetworkTool` / `wxapi` 队列，接口一旦返回即刻结束等待，比盲目 `sleep` 快且准。

#### C. 因果证据包（Causal Trace）输出格式与智能降噪规则
每次 `applet.act` 均返回统一结构：
```json
{
  "ok": true,
  "session_id": "6c2fd048bf65b33b",
  "action": "tap",
  "elapsed_ms": 612,
  "target": { "ref": "@e2", "text": "立即查询", "point": { "x": 180, "y": 510 } },
  "causal_trace": {
    "route": { "before": "pages/index/index", "after": "pages/result/index", "changed": true },
    "data_diff": {
      "added_keys": ["resultList"],
      "changed_keys": ["loading"],
      "removed_keys": []
    },
    "new_requests": [
      { "request_id": "12045.88", "method": "POST", "url": "https://api.example.com/v1/query", "status": 200, "duration_ms": 184, "bytes": 1420 }
    ],
    "filtered_noise_requests": 14,
    "new_wxapi": [
      { "id": "wx-42-1796735", "category": "request", "api": "wx.request", "url": "https://api.example.com/v1/query" }
    ],
    "new_cloud": [],
    "dialogs": [
      { "type": "toast", "title": "查询成功" }
    ],
    "console_errors": []
  },
  "trace_step_id": 7
}
```
**内置降噪规则（防止 Token 爆炸）**：
1. `new_requests` 默认过滤静态资源后缀（`.png/.jpg/.jpeg/.webp/.gif/.svg/.ico/.woff/.woff2/.ttf/.css/.mp3/.mp4`）及微信统计/监控埋点域名（如 `badjs.weixinbridge.com`、`report.weixin.qq.com` 等），仅统计过滤条数到 `filtered_noise_requests`；设 `include_noise: true` 可关闭过滤。
2. `new_requests` 单次最多返回 20 条摘要（按业务 API 优先排序），完整请求体/响应体由 Agent 按需用 `network({ action: "get", request_id, include_body: true })` 拉取。
3. `data_diff` 仅返回键级 diff（新增/变更/删除的顶层键名），不回传完整巨型 `page.data` 或 Base64 字符串。

---

### 4.3 `applet.screenshot` — 完整小程序窗口截屏（原生 HWND + CDP 双模）

**定位**：支持截取**整个小程序窗口的完整画面**（包含 `flue.dll` 渲染的原生标题栏、返回键、胶囊按钮、原生弹窗、原生 TabBar 以及内部 WebView/Skyline/Canvas），并保留纯 WebView CDP 模式作为轻量备选；绝不开启常驻 Screencast。

**入参 Schema**：
| 字段 | 类型 | 默认值 | 说明 |
|---|---|---|---|
| `session_id` | `string` | 当前 Agent 默认会话 | 目标会话 ID |
| `mode` | `enum("window","cdp")` | `"window"` | `window`（默认）：基于 `window.bind` 精确绑定的每会话 HWND 执行 Win32 `PrintWindow(PW_RENDERFULLCONTENT)` 完整窗口合成截屏（坐标与 `tap_xy(coord_space="window")` 1:1 严格对齐）；`cdp`：仅截 WebView 渲染区 |
| `annotate` | `boolean` | `false` | `true` 时在图上叠加最近一次 `@eN` 交互元素编号框（Set-of-Mark），返回图宽高与坐标系映射供视觉模型直接决策 |
| `format` | `enum("jpeg","png")` | `"jpeg"` | 默认 JPEG 控制体积 |
| `quality` | `integer` | `80` | JPEG 质量（30~95） |
| `max_width` | `integer` | `960` | 最大输出宽度（等比缩放），同时返回原始 `window_width/window_height` 与 `scale` 便于坐标精确还原 |
| `return_base64` | `boolean` | `false` | 默认落盘 `<data>/desktop/sessions/<sid>/screenshots/<ts>.jpg` 并返回路径、分辨率、像素熵/非黑校验结果，避免撑爆 MCP 50KB 文本上限 |

**共享宿主并发保护**：
- 在 `sharedHost` 级别维护容量为 `1` 的 `screenshotSem chan struct{}`（支持 ctx 超时退出），确保同一 `WeChatAppEx.exe` 进程内同一时刻最多执行 1 帧截屏，杜绝多 Agent 并发截屏引发 GPU/内存抖动或 `host.Reset`。
- **可量化防黑屏校验**：每次截屏计算图像亮度方差/非单一色占比（`non_blank: bool`, `variance: float`）；若 `window` 模式下检测到纯黑帧（如部分显卡驱动在特定 cloaked 状态下的边界情况），记录诊断信息并支持明确反馈或自动回退策略。

---

### 4.4 `applet.trace` — 轻量复现轨迹与证据链导出

**职责**：按 `session_id` 自动记录每次 `applet.act` 的最小复现链（环形缓冲，默认保留最近 200 步），支持 Agent 在发现功能缺陷或接口问题后一键整理可复现步骤与关联 `request_id`。

**入参 Schema**：
- `action`: `"list"`（默认）| `"export"`（落盘 JSON/Markdown 轨迹文件并返回路径）| `"clear"`
- `session_id`: 可选，默认当前 Agent 绑定会话
- `limit`: 默认 `50`

**单步记录结构**：
```json
{
  "step": 7,
  "at_ms": 1796735012345,
  "action": "tap",
  "params_summary": { "ref": "@e2", "text": "立即查询" },
  "route_before": "pages/index/index",
  "route_after": "pages/result/index",
  "request_ids": ["12045.88"],
  "dialogs": ["toast:查询成功"],
  "ok": true
}
```

---

## 5. 底层稳定性、反调试与多并发专项加固

### 5.1 反调试免疫与断点防锁死（解决坑 5 & 坑 6）
1. **默认开启 `Debugger.setSkipAllPauses`**：
   - 在 `native/internal/bridge/server.go` 的 `setupContext` 流程中，紧随 `Debugger.enable` 之后自动发送 `Debugger.setSkipAllPauses({ skip: true })`；
   - 如此既保留 `Debugger.scriptParsed` 事件采集（`cdp_scripts` 正常工作），又默认免疫小程序内置的 `setInterval(() => { debugger; }, 100)` 反调试陷阱，防止一启动就白屏卡死。
2. **按需自动切换 & 断点超时保护**：
   - 当 Agent 调用 `cdp.breakpoint(action="set")` 时，自动对该会话发送 `Debugger.setSkipAllPauses({ skip: false })`；当全部断点移除时自动恢复 `skip: true`；
   - 为 `BreakpointTool` 增加暂停看门狗（默认 60s，可通过 `auto_resume_ms` 配置）：若某会话停在断点超过阈值且无任何 `step`/`eval`/`set_var`/`resume` 调用，自动下发 `Debugger.resume` 并在状态中标记 `auto_resumed: true`，避免单个 Agent 忘记放行导致共享宿主线程长期挂起。

### 5.2 执行上下文追踪器（`native/internal/cdp/contexts.go`）
- 在 `cdp.Session` 事件接收链路中，被动监听：
  - `Runtime.executionContextCreated`
  - `Runtime.executionContextDestroyed`
  - `Runtime.executionContextsCleared`
- 实时维护结构化上下文表：
  ```go
  type ExecutionContext struct {
      ID        int
      UniqueID  string
      Name      string
      Origin    string
      FrameID   string
      IsDefault bool
      Kind      string // "top" | "app_service" | "page_frame" | "webview_h5" | "unknown"
      WebviewID int    // 解析自页面帧上下文（若有）
  }
  ```
- 好处：
  1. `applet.inspect` / `applet.act` 能以 `O(1)` 找到 `appContext` 与栈顶活跃页面对应的 `contextId`；
  2. 遇到 `<web-view>` H5 时能直接发现跨域 H5 的 `contextId`，通过 `Runtime.evaluate({ contextId, expression })` 无障碍探测与操作 H5 页面，完全绕开 `Page.getFrameTree` 崩溃缺陷。

### 5.3 静态页面能力图谱（不新增独立工具，复用静态分析链路）
- 在 `native/internal/source/pagemap.go` 实现轻量静态提取器，对 L1/L2 已还原源码目录扫描：
  - 解析 `app.json`（主包 + `subPackages` 页面路由）
  - 扫描各页面 `.wxml` 提取 `bind*`/`catch*`/`open-type` 事件绑定与按钮文本
  - 扫描对应 `.js` 提取页面内引用的接口路径与云函数名
- 接入方式：扩展现有 `extract_api_surface`（新增可选参数 `include_page_map: true`），L2 全量导出完成后 Agent 可一键获得 `route → UI handler → API` 全局地图，实现静动态闭环，无需增加新的顶层 MCP 工具。

### 5.4 多 Agent 并发频控与共享宿主软保护
1. **单宿主并发小程序软上限**：`hostruntime.Manager` 增加可配置软上限 `max_applets_per_host`（默认 `5`）；超过时在 `launch` 返回中附带内存风险 warning（或允许用户配置硬限制），降低单宿主 OOM 连坐概率。
2. **原生 Hook 策略按 `appid` 演进（向后兼容）**：
   - 保持 `wmpf-phone-auto.flag` 与 `wmpf-mobile-platform.flag` 兼容现有全局单值格式（`"1"`/`"0"`、`"android"`/`"0"`）；
   - 后续按需支持多行 `appid=value` + `*=default` 格式（与现有 `window-policy.txt` 一致），实现极端场景下多小程序差异化手机弹窗与平台伪装策略。
3. **搜索/二跳防风控节流提示**：在共享宿主层记录同账号近 60 秒内的二跳与在线搜索频次，高频连续调用时在返回结果中附带 `rate_limit_hint`，协助上层 Agent 自主控速。

---

## 6. 代码模块与文件变更清单

| 模块 | 新增 / 修改文件 | 核心职责 |
|---|---|---|
| **CDP 层** | `native/internal/cdp/contexts.go`（新增） | `ContextTracker`：追踪 `executionContextCreated/Destroyed`，识别 `app_service` / `page_frame` / `webview_h5` |
| | `native/internal/cdp/events.go`（修改） | 将 `Runtime.executionContext*` 事件接入 `ContextTracker` |
| **Bridge 层** | `native/internal/bridge/server.go`（修改） | `setupContext` 默认下发 `Debugger.setSkipAllPauses({skip:true})` 免疫反调试 |
| **Core 自动化层** | `native/internal/core/automation.go`（新增） | `SessionAutomation`、`actionMu`、`UIRefTable`、`CausalCursors`、`ActionTraceRing`、会话关闭回收 |
| | `native/internal/core/automation_scripts.go`（新增） | 嵌入 JS 探针：框架/渲染类型检测、活跃帧 Shadow DOM 快照、per-session 弹窗拦截器、虚拟定位 Mock |
| | `native/internal/core/automation_inspect.go`（新增） | `applet.inspect`（`light`/`ui`/`full` 分层观察与智能裁剪） |
| | `native/internal/core/automation_act.go`（新增） | `applet.act`（渲染层主轨道 + 逻辑层加速轨道 + 等待器 + 因果证据包降噪） |
| | `native/internal/core/automation_screenshot.go`（新增） | `applet.screenshot`（单帧压缩、可选 `@eN` 标注、共享宿主截屏信号量） |
| | `native/internal/core/breakpoint.go`（修改） | 设置断点自动切换 `setSkipAllPauses(false)` + 暂停超时自动 resume 看门狗 |
| | `native/internal/core/service.go`（修改） | 注册 4 个新工具分发、接入 `automations` 生命周期清理、扩展 `get_app_detail`/`package.resolve` 的 `source_readiness` |
| **HostRuntime 层** | `native/internal/hostruntime/shared_host.go`（修改） | 共享宿主 `screenshotSem` 截屏并发信号量 + 软并发上限 warning |
| **Source 静态层** | `native/internal/source/pagemap.go`（新增） | 从 L1/L2 还原源码提取 `route → handler → api` 静态图谱，接入 `extract_api_surface` |
| **MCP 契约与 Skill** | `native/contract/data/tools.json`（修改） | 新增 `applet.inspect` / `applet.act` / `applet.screenshot` / `applet.trace` Schema |
| | `native/internal/mcpserver/server.go`（修改） | 更新 `ServerInstructions` 纳入新工作流 |
| | `.agents/skills/wmpf-miniapp-workbench/`（修改） | 更新 `SKILL.md` 与 `tool-cheatsheet.md` |

---

## 7. 分阶段实施路线图与验收标准

每阶段完成后独立创建本地 Git Commit，便于随时回溯与单独验收。

| 阶段 | 核心交付内容 | 单元测试 & 真机验收标准 |
|---|---|---|
| **Phase 0：真机 Spike** | 只读探测脚本在真机 WMPF 上实测原生、uni-app/Taro、`<web-view>` 三类小程序的 S1~S4 指标 | 输出实测结论记录（`docs/research/2026-12-09-wmpf-automation-spike.md`），确认 `contextId`、活跃 `webviewId` 匹配与 cloaked 手势/截屏行为 |
| **Phase 1：地基与反调试加固** | `ContextTracker` + `bridge` 默认 `setSkipAllPauses(true)` + 断点超时自动 resume + `SessionAutomation` 生命周期与 `actionMu` | 单测验证上下文增删分类、断点自动切换与超时恢复；真机验证带 `debugger;` 页面不卡死 |
| **Phase 2：观察、逻辑轨道与因果闭环** | `applet.inspect(light/full)` + `applet.act` 逻辑/门槛轨道（`navigate`/`back`/`set_data`/`invoke_handler`/`set_dialog_policy`/`mock_location`/`clear_storage`/`wait`）+ **因果证据包与智能降噪** + `applet.trace` | 单测覆盖多会话隔离、降噪规则与因果 diff；真机验证 1 次 `applet.act(navigate)` 直接带回新触发的业务请求且过滤掉图片/埋点 |
| **Phase 3：活跃渲染层主引擎 & `<web-view>`** | 栈顶活跃帧定位 + `applet.inspect(ui)`（Shadow DOM `@eN`）+ `applet.act` 渲染轨道（`tap`/`input`/`scroll`）+ `<web-view>` H5 识别与交互 | 真机在 `hide_window=true` 后台静默完成：**uni-app/Taro 小程序搜索输入框填值 + 点击按钮触发真实业务接口**，且不误点栈底隐藏页 |
| **Phase 4：视觉兜底与静动态联动** | `applet.screenshot`（单帧压缩 + 共享宿主信号量 + 可选 `@eN` 标注）+ `tap_xy`/`swipe` + 三层 `source_readiness` & `extract_api_surface(include_page_map=true)` | 真机验证后台 `export_mini_program` 不阻塞动态探索，截屏限流在双 Agent 并发下稳定无 OOM |
| **Phase 5：多 Agent 并发可量化基准与文档同步** | 双独立 `-mcp stdio` Agent 并发自动化 E2E + **可量化效能基准验证**（Token 压缩率、噪音过滤率、完整窗口非黑截屏率、原生+WebView 坐标点击实效、单步因果命中率、较裸 CDP 调用轮次减少比）+ 更新 `ServerInstructions` 与 `wmpf-miniapp-workbench` Skill + 重新打包部署 | 双 Agent 同时操作 2 个不同小程序并输出全套量化指标报告；零串台、零互踢、退出后 `remaining_pids: []` |

---

## 8. 风险清单与缓解预案

| 风险 | 影响 | 缓解预案 |
|---|---|---|
| **部分 WMPF 版本的 `page-frame` 在隐藏窗口下不响应 `Input.dispatchTouchEvent`** | `tap` 在 cloaked 窗口下点击无反应 | Phase 0 优先实测验证；若某控件依赖 Mouse 事件则 `tap` 内置 Touch→Mouse 兼容序列，且仅对确需合成的原生控件支持可选降级提示 |
| **`Input.insertText` 在 `<wx-input>` 上未同步触发 `bindinput`** | 表单提交时读到空值 | `input` 动作内嵌两段式校验：输入后读回元素值与页面状态变化，必要时补派 `input`/`change`/`blur` 或针对 `<wx-input>` 的 Exparser 通道 |
| **uni-app/Taro 复杂组件树导致 `data_diff` 噪音大或漏变化** | 因果证据包不准 | `data_diff` 仅作为辅助信号，不作为动作成败判定依据；成功判定以路由变化、网络请求、DOM/文本变化为主 |
| **多 Agent 并发对同一共享宿主连续截屏或开过多小程序引发 `WeChatAppEx.exe` OOM** | 触发 `host.Reset` 影响同宿主会话 | 单宿主强制截屏信号量 `1` + 默认 JPEG `max_width=720` + 并发软上限提醒 + 已落地的 `host.Reset` 快速驱逐与 `restart_on_failure` 恢复 |
| **长流程中 `UIRefTable` 引用过期导致点错控件** | 切页后旧 `@e3` 命中错元素 | `@eN` 绑定 `page_generation` 与 `webview_id`；一旦检测到页面跳转或 DOM 过期，直接返回 `stale_ref` 错误并提示重新 `applet.inspect(depth="ui")`，绝不盲点 |
