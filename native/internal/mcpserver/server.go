package mcpserver

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"net/http"
	"strings"
	"time"
	"wmpfworkbench/contract"
	"wmpfworkbench/internal/core"
)

func sessionClientKey(sess *mcp.ServerSession) string {
	if sess == nil {
		return ""
	}
	if id := strings.TrimSpace(sess.ID()); id != "" {
		return "mcp:" + id
	}
	return fmt.Sprintf("mcp-ptr:%p", sess)
}

func result(value any, err error) *mcp.CallToolResult {
	if err != nil {
		if value != nil {
			if raw, e := json.Marshal(value); e == nil {
				var structured map[string]any
				if json.Unmarshal(raw, &structured) == nil && len(structured) > 0 {
					structured["ok"] = false
					if _, hasErr := structured["error"]; !hasErr {
						structured["error"] = err.Error()
					}
					if enriched, me := json.Marshal(structured); me == nil {
						return &mcp.CallToolResult{
							IsError:           true,
							Content:           []mcp.Content{&mcp.TextContent{Text: string(enriched)}},
							StructuredContent: structured,
						}
					}
				}
			}
		}
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}
	}
	raw, e := json.Marshal(value)
	if e != nil {
		return result(nil, errors.New("结果编码失败"))
	}
	var structured map[string]any
	if json.Unmarshal(raw, &structured) != nil {
		return result(nil, errors.New("工具结果必须是对象"))
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}, StructuredContent: structured}
}
// shapeSearchTool rewrites the search tool's description and source enum for
// the current capability set. Without the sidecar the wechat option must not
// appear at all, so an agent never tries a source that cannot exist.
func shapeSearchTool(tool contract.Tool, wechatReady bool) contract.Tool {
	var raw map[string]any
	if json.Unmarshal(tool.InputSchema, &raw) != nil {
		return tool
	}
	props, _ := raw["properties"].(map[string]any)
	if props == nil {
		return tool
	}
	source, _ := props["source"].(map[string]any)
	if source == nil {
		return tool
	}
	if wechatReady {
		source["enum"] = []any{"wechat", "yyb", "offline", "online", "local"}
		source["default"] = "wechat"
		source["description"] = "wechat=微信同源（默认，需 wx-search.exe）；yyb/online=应用宝；offline/local=本机索引"
		tool.Description = "搜索微信小程序/小游戏，返回 appid 供详情或启动使用。\nsource: wechat(微信同源，默认，需 wx-search.exe) / yyb(应用宝) / offline(本机索引)。\n结果缓存 10 分钟；limit 1–100（微信上限 50）。\n⚠ 联网来源使用真实账号，勿连续或批量调用，可能触发风控限制账号。\n细节见 resource wmpf://reference/search。"
	} else {
		source["enum"] = []any{"yyb", "offline", "online", "local"}
		source["default"] = "yyb"
		source["description"] = "yyb/online=应用宝；offline/local=本机索引"
		tool.Description = "搜索微信小程序/小游戏，返回 appid 供详情或启动使用。\nsource: yyb(应用宝，默认) / offline(本机索引)。\n结果缓存 10 分钟；limit 1–100。\n⚠ 联网来源使用真实账号，勿连续或批量调用，可能触发风控限制账号。\n细节见 resource wmpf://reference/search。"
	}
	if encoded, err := json.Marshal(raw); err == nil {
		tool.InputSchema = encoded
	}
	return tool
}

func retired(name string) string {
	switch name {
	case "source_export", "dump_source", "dump_source_via_cdp":
		return "Tool retired; refresh tools/list. Use decrypt_wxapkg for package source, get_app_detail/index for local materials, cdp_scripts for reported scripts."
	case "sdk_abi_notes", "xweb_relay_contract", "netlog_trigger_spec":
		return "Reference moved to MCP resources; refresh resources/list"
	case "search_local_mini_programs", "rebuild_index", "browse_indexed", "index_stats", "list_packages", "host_status", "runtime_sessions", "list_running", "cdp_enable", "cdp_get_script_source", "netlog_find_existing", "netlog_summarize", "netlog_api_surface":
		return "Tool retired; refresh tools/list"
	}
	return ""
}
// ServerInstructions is delivered to MCP clients in the initialize response so
// a cold-start agent immediately understands the standard workflows, async tool
// contracts, multi-applet concurrency, and WMPF-specific pitfalls.
const ServerInstructions = `WMPF 小程序工作台 MCP（微信小程序静态解包 + 动态调试/抓包/路由/Hook/多小程序并发/高吞吐自动化）。

【高效率标准工作流（优先用复合原语减少轮次）】
1. 纯静态源码分析（最快，无需启动小程序）：
   search_mini_programs(keyword) -> export_mini_program(appid, unpack=true, beautify=true) -> 轮询 export_status(action="status", task_id) -> 审计返回的 unpacked_dir；对本机已有/运行态包可直接 decrypt_wxapkg(action="start", wait=true) 一步等待解密完成。
2. 动态自动化调试 / 交互 / 抓包 / Hook：
   (1) login_status 确认账号在线（若未登录，提示用户在桌面 GUI「账号」页扫码）。
   (2) launch(appid, wait_ready=true, hide_window=true) 启动并等待就绪（内置应用宝 10 分钟缓存与瞬断自动二跳降级；默认已开启反调试免疫与 CDP 自动绑定）。
   (3) 一键侦察：首步推荐调 applet.recon()，单次返回「运行态 + @eN 控件 + 能力矩阵 + L0/L1/L2 源码就绪度 + 去重业务 API 端点汇总」。
   (4) 高吞吐交互：
       - 多步确定性流程直接用 applet.batch(steps=[...], after="ui"|"light"|"screenshot") 单次原子跑完并汇总因果证据；
       - 单步交互用 applet.act(..., after="ui"|"screenshot") 把动作与下一步观察合并成 1 轮（@eN 绑定活 DOM 节点，防广告异步插屏偏移）；
       - 小游戏/Canvas/原生弹窗用 applet.screenshot(mode="window", grid=true|annotate=true) 获取带 100px 坐标标尺、content_rect 与 geometry 的完整窗口截图，配合 applet.act(action="tap_xy", coord_space="window") 1:1 精准点击；
       - content_rect/geometry 均为窗口物理像素（含 DPI 缩放），与 tap_xy(window) 同一坐标空间；页面内容优先 applet.act(tap, ref/text)（CDP，不受 DPI/窗口偏移影响），窗口坐标只用于原生标题栏/胶囊/原生菜单/原生确认弹窗（如“即将打开小程序”）；
       - 页面切换后先看 geometry.stable：为 false 说明活动 page-frame 未覆盖渲染区（过渡/分屏），用 active_frame_rect 相对坐标，或传 require_stable=true 让工具直接返回 window_unstable 而不盲点；
       - 抓包汇总优先用 network(action="summary")（自动去重与过滤噪声，支持会话关闭后传 session_id 离线查库）；结束后可调 applet.trace(action="export") 导出复现轨迹。
   (5) 资源清理：连续切换测试多个小程序时，关闭前一个可传 close_runtime(session_id, keep_host_warm=true) 保持已登录宿主热保活（下一个小程序约 3-8s 热启，提速 4-10x）；全部结束务必调用 close_runtime(all=true) 或不带 keep_host_warm 彻底释放零残留。
3. 多小程序并发 / 多 Agent 协作：
   - 同账号可同时启动多个不同小程序（共享单宿主，不重复登录、不互踢），各会话独立调试端口并支持 set_window_visibility(session_id, hide) 独立实时显隐。
   - 多 Agent 并发时每个客户端自动隔离默认会话；同一 Agent 同时操作多个小程序时请显式传 session_id。如需复用已运行会话，launch 可传 reuse_if_running=true。

【高频避坑要点】
- launch 默认已开启失败自愈（restart_on_failure=true），推荐传 wait_ready=true；连续测试多款小程序用 close_runtime(session_id, keep_host_warm=true) 可省去 30s+ 重复冷启动。
- 错误判定约定：工具调用成败请统一检查 isError===true 或返回体 ok===false，并优先读取结构化 code（如 stale_ref / ref_mismatch / capability_unavailable / session_closed / upstream_network_timeout）与 hint；如需防止广告/导流卡弹出「即将打开其他小程序」确认框，可在 set_dialog_policy 传 navigate_mini_program="cancel"。
- 小程序业务上下文（wx、__wxConfig、getCurrentPages）位于 iframe[name=appContext] 内，不在顶层 window；用 console.eval / cdp_evaluate 时先取 document.querySelector('iframe[name=appContext]')?.contentWindow。
- decrypt_wxapkg 进度查询可直接传 wait=true 或调 decrypt_wxapkg(action="status", task_id=...)（不要盲轮询）。
- search_mini_programs 的 wechat/yyb 来源使用真实账号，严禁循环或批量高频调用（防风控）；本机已有包优先用 source="offline"。`

func New(c *core.Service) (*mcp.Server, error) {
	tools, resources, err := contract.Catalog()
	if err != nil {
		return nil, err
	}
	// The wechat source only exists when the optional sidecar is installed.
	wechatReady := c != nil && c.WechatSearchAvailable()
	s := mcp.NewServer(&mcp.Implementation{Name: "wmpf", Version: "0.1.0-native"}, &mcp.ServerOptions{
		Instructions: ServerInstructions,
		HasTools:     true,
		HasResources: true,
		InitializedHandler: func(_ context.Context, req *mcp.InitializedRequest) {
			if c == nil || req == nil || req.Session == nil {
				return
			}
			key := sessionClientKey(req.Session)
			if key == "" {
				return
			}
			go func(sess *mcp.ServerSession, cid string) {
				_ = sess.Wait()
				c.DropMCPClient(cid)
			}(req.Session, key)
		},
	})
	for _, frozen := range tools {
		tool := frozen
		if tool.Name == "search_mini_programs" {
			tool = shapeSearchTool(tool, wechatReady)
		}
		var schema jsonschema.Schema
		if err = json.Unmarshal(tool.InputSchema, &schema); err != nil {
			return nil, err
		}
		resolved, err := schema.Resolve(nil)
		if err != nil {
			return nil, err
		}
		s.AddTool(&mcp.Tool{Name: tool.Name, Description: tool.Description, InputSchema: tool.InputSchema}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args map[string]any
			raw := req.Params.Arguments
			if len(raw) == 0 {
				raw = []byte("{}")
			}
			if json.Unmarshal(raw, &args) != nil || args == nil {
				return result(nil, errors.New("arguments 必须是对象")), nil
			}
			if err := resolved.Validate(args); err != nil {
				return result(nil, fmt.Errorf("参数校验失败：%s", err.Error())), nil
			}
			// Apply the frozen defaults without re-inferring a schema from Go structs.
			var data map[string]any
			json.Unmarshal(tool.InputSchema, &data)
			props, _ := data["properties"].(map[string]any)
			for key, v := range props {
				if _, exists := args[key]; !exists {
					if p, ok := v.(map[string]any); ok {
						if value, ok := p["default"]; ok {
							args[key] = value
						}
					}
				}
			}
			// All tools return promptly: export_mini_program only enqueues a
			// task and export_status is a quick poll, so no long special-case.
			ctx, cancel := context.WithTimeout(ctx, 100*time.Second)
			defer cancel()
			if key := sessionClientKey(req.Session); key != "" {
				ctx = core.WithMCPClientID(ctx, key)
			}
			value, err := c.Call(ctx, tool.Name, args)
			return result(value, err), nil
		})
	}
	for _, entry := range resources {
		r := entry
		s.AddResource(&mcp.Resource{Name: r.Name, URI: r.URI, Title: r.Title, Description: r.Description, MIMEType: r.MIMEType}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			value, err := c.Resource(r.URI)
			if err != nil {
				return nil, err
			}
			raw, err := json.Marshal(value)
			if err != nil {
				return nil, err
			}
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: r.URI, MIMEType: r.MIMEType, Text: string(raw)}}}, nil
		})
	}
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/call" {
				call, ok := req.(*mcp.CallToolRequest)
				if !ok {
					return nil, errors.New("invalid tools/call")
				}
				if message := retired(call.Params.Name); message != "" {
					return result(nil, errors.New(message)), nil
				}
				if !c.Config.Enabled(call.Params.Name) {
					return result(nil, errors.New("Tool disabled by desktop configuration: "+call.Params.Name)), nil
				}
			}
			value, err := next(ctx, method, req)
			if method == "tools/list" && err == nil {
				if list, ok := value.(*mcp.ListToolsResult); ok {
					filtered := []*mcp.Tool{}
					for _, tool := range list.Tools {
						if c.Config.Enabled(tool.Name) {
							filtered = append(filtered, tool)
						}
					}
					copy := *list
					copy.Tools = filtered
					return &copy, nil
				}
			}
			return value, err
		}
	})
	return s, nil
}
func HTTP(c *core.Service, s *mcp.Server, token string, shutdown func()) (http.Handler, error) {
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("desktop MCP access token missing")
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil))
	write := func(w http.ResponseWriter, value any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(value)
	}
	mux.HandleFunc("GET /console/health", func(w http.ResponseWriter, r *http.Request) {
		tools, _, _ := contract.Catalog()
		count := 0
		for _, t := range tools {
			if c.Config.Enabled(t.Name) {
				count++
			}
		}
		write(w, map[string]any{"ok": true, "tools": count, "service": "wmpf-console"})
	})
	mux.HandleFunc("GET /console/tools", func(w http.ResponseWriter, r *http.Request) {
		tools, _, _ := contract.Catalog()
		rows := []any{}
		for _, t := range tools {
			rows = append(rows, map[string]any{"name": t.Name, "description": t.Description, "inputSchema": t.InputSchema, "enabled": c.Config.Enabled(t.Name)})
		}
		write(w, map[string]any{"tools": rows})
	})
	mux.HandleFunc("GET /console/sessions", func(w http.ResponseWriter, r *http.Request) { write(w, map[string]any{"sessions": c.Sessions()}) })
	mux.HandleFunc("POST /console/shutdown", func(w http.ResponseWriter, r *http.Request) {
		write(w, map[string]any{"stopping": true})
		if shutdown != nil {
			go shutdown()
		}
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			json.NewEncoder(w).Encode(map[string]any{"error": "unauthorized"})
			return
		}
		mux.ServeHTTP(w, r)
	}), nil
}
