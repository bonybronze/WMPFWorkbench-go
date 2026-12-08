package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"wmpfworkbench/internal/cdp"
)

// consoleList reads Runtime.consoleAPICalled events and returns them in a
// structured, ready-to-read shape: level, text, typed args and the call site.
// It is a convenience layer over cdp_events for the most common debugging task.
func (s *Service) consoleList(ctx context.Context, args map[string]any) (any, error) {
	conn := s.connForArgs(ctx, args)
	if conn == nil {
		return map[string]any{"ok": false, "code": "not_connected", "error": "当前无可用 CDP 会话：请先调用 launch(appid=..., wait_ready=true) 等待就绪，或传 session_id / 先调用 cdp_connect"}, nil
	}
	opts := cdp.ReadOptions{
		Methods:  []string{"Runtime.consoleAPICalled"},
		Limit:    integer(args, "limit"),
		Since:    str(args, "since"),
		WaitMS:   integer(args, "wait_ms"),
		MaxBytes: 40000,
	}
	if opts.Limit < 1 || opts.Limit > 200 {
		opts.Limit = 100
	}
	if opts.WaitMS < 0 || opts.WaitMS > 3000 {
		opts.WaitMS = 0
	}
	page, err := conn.Buffer.Read(ctx, opts)
	if err != nil {
		return map[string]any{"ok": false, "code": "read_failed", "error": err.Error()}, nil
	}
	messages := []any{}
	levelFilter := strings.ToLower(strings.TrimSpace(str(args, "level")))
	for _, ev := range page.Events {
		params, _ := ev["params"].(map[string]any)
		if params == nil {
			continue
		}
		row := shapeConsole(params)
		if levelFilter != "" && levelFilter != "all" {
			level, _ := row["level"].(string)
			if !matchesLevel(level, levelFilter) {
				continue
			}
		}
		messages = append(messages, row)
	}
	return map[string]any{
		"ok": true, "count": len(messages), "messages": messages,
		"level": levelFilter,
		"next_cursor": page.NextCursor, "cursor": page.NextCursor,
		"gap": page.Gap, "missed_events": page.MissedEvents,
		"note": "只返回目标实际发出的 console 调用；用 next_cursor 续读。Runtime 已由桥自动 enable",
	}, nil
}

// matchesLevel treats "error" as a superset of assertion and vice versa is not
// assumed; warn/info/debug are exact. "error" also includes "assert".
func matchesLevel(level, want string) bool {
	if level == want {
		return true
	}
	if want == "error" && level == "assert" {
		return true
	}
	if want == "warn" && level == "warning" {
		return true
	}
	return false
}

// shapeConsole converts a consoleAPICalled payload into a flat record.
func shapeConsole(params map[string]any) map[string]any {
	row := map[string]any{}
	if level, ok := params["type"].(string); ok {
		row["level"] = level
	}
	if ts, ok := params["timestamp"]; ok {
		row["timestamp"] = ts
	}
	parts := []string{}
	typed := []any{}
	if list, ok := params["args"].([]any); ok {
		for _, item := range list {
			obj, ok := item.(map[string]any)
			if !ok {
				continue
			}
			arg := normalizeRemoteObject(obj)
			typed = append(typed, arg)
			parts = append(parts, consoleText(obj))
		}
	}
	row["text"] = strings.Join(parts, " ")
	row["args"] = typed
	if stack, ok := params["stackTrace"].(map[string]any); ok {
		row["stack"] = shapeStack(stack)
	}
	return row
}

// consoleText renders one RemoteObject the way the console would.
func consoleText(obj map[string]any) string {
	if desc, ok := obj["description"].(string); ok && desc != "" {
		return desc
	}
	if v, ok := obj["value"]; ok {
		if text, ok := v.(string); ok {
			return text
		}
		return fmt.Sprint(v)
	}
	if subtype, ok := obj["subtype"].(string); ok {
		return "<" + subtype + ">"
	}
	if kind, ok := obj["type"].(string); ok {
		return "<" + kind + ">"
	}
	return ""
}

func shapeStack(stack map[string]any) []any {
	out := []any{}
	if frames, ok := stack["callFrames"].([]any); ok {
		for _, item := range frames {
			frame, ok := item.(map[string]any)
			if !ok {
				continue
			}
			row := map[string]any{}
			if fn, ok := frame["functionName"].(string); ok && fn != "" {
				row["function"] = fn
			}
			if url, ok := frame["url"].(string); ok && url != "" {
				row["url"] = url
			}
			row["line"] = frame["lineNumber"]
			row["column"] = frame["columnNumber"]
			out = append(out, row)
		}
	}
	return out
}

// consoleEval evaluates an expression in the page context and returns the
// console-style rendering plus the raw remote object. Handy for agents that
// want a value without parsing Runtime.evaluate themselves.
func (s *Service) consoleEval(ctx context.Context, args map[string]any) (any, error) {
	expression := strings.TrimSpace(str(args, "expression"))
	if expression == "" {
		return map[string]any{"ok": false, "error": "expression 必填"}, nil
	}
	conn := s.connForArgs(ctx, args)
	if conn == nil {
		return map[string]any{"ok": false, "code": "not_connected", "error": "当前无可用 CDP 会话：请先调用 launch(appid=..., wait_ready=true) 等待就绪，或传 session_id / 先调用 cdp_connect"}, nil
	}
	params, _ := json.Marshal(map[string]any{
		"expression": expression, "returnByValue": true, "generatePreview": true,
	})
	raw, err := conn.Send(ctx, "Runtime.evaluate", json.RawMessage(params), "")
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	var response map[string]any
	if err := json.Unmarshal(raw, &response); err != nil {
		return map[string]any{"ok": false, "error": "响应解析失败: " + err.Error()}, nil
	}
	out := map[string]any{"ok": true, "expression": expression}
	if obj, ok := response["result"].(map[string]any); ok {
		out["result"] = normalizeRemoteObject(obj)
		out["text"] = consoleText(obj)
	}
	if exc, ok := response["exceptionDetails"].(map[string]any); ok && exc != nil {
		out["ok"] = false
		out["exception"] = normalizeException(exc)
	}
	return out, nil
}
