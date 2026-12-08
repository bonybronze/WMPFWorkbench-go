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
func New(c *core.Service) (*mcp.Server, error) {
	tools, resources, err := contract.Catalog()
	if err != nil {
		return nil, err
	}
	// The wechat source only exists when the optional sidecar is installed.
	wechatReady := c != nil && c.WechatSearchAvailable()
	s := mcp.NewServer(&mcp.Implementation{Name: "wmpf", Version: "0.1.0-native"}, &mcp.ServerOptions{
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
				return result(nil, errors.New("工具参数类型、必填字段或枚举值不正确")), nil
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
