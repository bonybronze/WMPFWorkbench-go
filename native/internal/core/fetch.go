package core

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"time"

	"wmpfworkbench/internal/cdp"
	"wmpfworkbench/internal/netdb"
)

// FetchTool pauses matching requests through the CDP Fetch domain so an agent
// can inspect or rewrite them. To avoid leaving the mini program stuck, only
// requests matching the configured patterns are paused and every paused request
// is auto-continued after auto_continue_ms if the agent never decides on it.
type FetchTool struct {
	mu        sync.Mutex
	boundConn *cdp.Session
	boundWS   string
	pending   map[string]*fetchRequest
	order     []string
	autoMS    int
	running   bool
	stop      chan struct{}
	cursor    string
	started   bool
}

type fetchRequest struct {
	ID        string
	URL       string
	Method    string
	Type      string
	Stage     string
	PausedAt  time.Time
	PostData  string
	Headers   map[string]any
	Status    int
	ResHeaders []any
}

func newFetchTool() *FetchTool {
	return &FetchTool{pending: map[string]*fetchRequest{}, autoMS: 40000}
}

func (f *FetchTool) Call(ctx context.Context, svc *Service, args map[string]any) (any, error) {
	switch strings.TrimSpace(str(args, "action")) {
	case "enable":
		return f.enable(ctx, svc, args)
	case "disable":
		return f.disable(ctx, svc)
	case "list":
		return f.list(), nil
	case "continue":
		return f.continueRequest(ctx, svc, args)
	case "fail":
		return f.failRequest(ctx, svc, args)
	case "fulfill":
		return f.fulfillRequest(ctx, svc, args)
	case "":
		return map[string]any{"ok": false, "error": "action 必填：enable/disable/list/continue/fail/fulfill"}, nil
	default:
		return map[string]any{"ok": false, "error": "未知 action: " + str(args, "action")}, nil
	}
}

func (f *FetchTool) connOf(svc *Service) *cdp.Session {
	if f != nil {
		f.mu.Lock()
		c := f.boundConn
		f.mu.Unlock()
		if c != nil {
			return c
		}
	}
	if svc == nil {
		return nil
	}
	return svc.current()
}

func (f *FetchTool) send(ctx context.Context, svc *Service, method string, params map[string]any) (map[string]any, error) {
	return sendOnConn(ctx, f.connOf(svc), method, params)
}

func (f *FetchTool) enable(ctx context.Context, svc *Service, args map[string]any) (any, error) {
	conn := f.connOf(svc)
	if conn == nil {
		return map[string]any{"ok": false, "error": "CDP 未连接，先调用 cdp_connect"}, nil
	}
	autoMS := 40000
	if v, ok := args["auto_continue_ms"]; ok {
		autoMS = intValue(v)
	}
	if autoMS < 1000 || autoMS > 120000 {
		autoMS = 40000
	}
	patterns := []any{}
	if list, ok := args["patterns"].([]any); ok {
		for _, item := range list {
			switch v := item.(type) {
			case string:
				if v != "" {
					patterns = append(patterns, map[string]any{"urlPattern": v, "requestStage": "Request"})
				}
			case map[string]any:
				stage, _ := v["requestStage"].(string)
				if stage == "" {
					stage = "Request"
				}
				patterns = append(patterns, map[string]any{"urlPattern": v["urlPattern"], "requestStage": stage})
			}
		}
	}
	if len(patterns) == 0 {
		patterns = []any{map[string]any{"urlPattern": "*", "requestStage": "Request"}}
	}
	if _, err := f.send(ctx, svc, "Fetch.enable", map[string]any{
		"patterns": patterns, "handleAuthRequests": false,
	}); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	f.mu.Lock()
	f.autoMS = autoMS
	if f.stop != nil {
		close(f.stop)
	}
	f.stop = make(chan struct{})
	f.cursor = ""
	f.started = false
	stop := f.stop
	f.running = true
	f.mu.Unlock()
	go f.pump(conn, stop)
	return map[string]any{"ok": true, "patterns": patterns, "auto_continue_ms": autoMS,
		"hint": "只暂停匹配的请求；超时未处理会自动放行。用 action=list 查看挂起请求，continue/fail/fulfill 处理"}, nil
}

// pump consumes Fetch.requestPaused events and auto-continues expired requests.
func (f *FetchTool) pump(conn *cdp.Session, stop chan struct{}) {
	for {
		select {
		case <-stop:
			return
		default:
		}
		readCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		since := ""
		f.mu.Lock()
		if f.stop != stop {
			f.mu.Unlock()
			cancel()
			return
		}
		if !f.started {
			since = "now"
		} else {
			since = f.cursor
		}
		f.mu.Unlock()
		page, err := conn.Buffer.Read(readCtx, cdp.ReadOptions{
			Methods: []string{"Fetch.requestPaused"}, Limit: 20, Since: since,
			WaitMS: 1000, MaxBytes: 40000,
		})
		cancel()
		select {
		case <-stop:
			return
		default:
		}
		if err != nil {
			if errors.Is(err, cdp.ErrCursor) {
				f.mu.Lock()
				if f.stop == stop {
					f.cursor = ""
					f.started = false
				}
				f.mu.Unlock()
			}
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Millisecond):
			}
			continue
		}
		if page.ConnectionState == "closed" && len(page.Events) == 0 {
			f.mu.Lock()
			if f.stop == stop {
				f.running = false
			}
			f.mu.Unlock()
			return
		}
		f.mu.Lock()
		if f.stop != stop {
			f.mu.Unlock()
			return
		}
		f.cursor = page.NextCursor
		f.started = true
		for _, ev := range page.Events {
			f.addLocked(ev)
		}
		expired := f.expiredLocked(time.Now())
		f.mu.Unlock()
		for _, req := range expired {
			sendCtx, sendCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = conn.Send(sendCtx, "Fetch.continueRequest",
				map[string]any{"requestId": req.ID}, "")
			sendCancel()
			f.drop(req.ID)
		}
	}
}

func (f *FetchTool) addLocked(ev map[string]any) {
	params, _ := ev["params"].(map[string]any)
	if params == nil {
		return
	}
	id, _ := params["requestId"].(string)
	if id == "" {
		return
	}
	if _, exists := f.pending[id]; exists {
		return
	}
	req := &fetchRequest{ID: id, PausedAt: time.Now()}
	if r, ok := params["request"].(map[string]any); ok {
		req.URL, _ = r["url"].(string)
		req.Method, _ = r["method"].(string)
		if h, ok := r["headers"].(map[string]any); ok {
			req.Headers = h
		}
		if pd, ok := r["postData"].(string); ok {
			req.PostData = pd
		}
	}
	if t, ok := params["resourceType"].(string); ok {
		req.Type = t
	}
	if s, ok := params["responseStatusCode"].(float64); ok {
		req.Status = int(s)
		if rh, ok := params["responseHeaders"].([]any); ok {
			req.ResHeaders = rh
		}
		req.Stage = "Response"
	} else {
		req.Stage = "Request"
	}
	f.pending[id] = req
	f.order = append(f.order, id)
}

func (f *FetchTool) expiredLocked(now time.Time) []*fetchRequest {
	var out []*fetchRequest
	for id, req := range f.pending {
		if now.Sub(req.PausedAt) >= time.Duration(f.autoMS)*time.Millisecond {
			out = append(out, req)
			delete(f.pending, id)
		}
	}
	return out
}

func (f *FetchTool) list() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	items := []any{}
	for _, id := range f.order {
		req, ok := f.pending[id]
		if !ok {
			continue
		}
		row := map[string]any{"request_id": req.ID, "url": req.URL, "method": req.Method,
			"type": req.Type, "stage": req.Stage, "paused_ms": time.Since(req.PausedAt).Milliseconds()}
		if req.Status > 0 {
			row["status"] = req.Status
		}
		if req.PostData != "" {
			row["post_data"] = req.PostData
		}
		items = append(items, row)
	}
	return map[string]any{"ok": true, "count": len(items), "pending": items,
		"auto_continue_ms": f.autoMS, "running": f.running}
}

// markIntercepted records the pause in the network table so list can show it.
func (f *FetchTool) markIntercepted(svc *Service, id string) {
	store := svc.networkStore()
	if store == nil {
		return
	}
	f.mu.Lock()
	req, ok := f.pending[id]
	f.mu.Unlock()
	if !ok {
		return
	}
	f.mu.Lock()
	ws := f.boundWS
	f.mu.Unlock()
	session, appid := svc.launchForWS(ws)
	if ws == "" {
		session, appid = svc.activeLaunch()
	}
	rec := &netdb.Record{RequestID: id, SessionID: session, AppID: appid,
		URL: req.URL, Method: req.Method, StartedMS: req.PausedAt.UnixMilli(), Intercepted: true}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = store.MarkIntercepted(ctx, rec)
}

func (f *FetchTool) continueRequest(ctx context.Context, svc *Service, args map[string]any) (any, error) {
	id := strings.TrimSpace(str(args, "request_id"))
	if id == "" {
		return map[string]any{"ok": false, "error": "request_id 必填（从 list 获取）"}, nil
	}
	params := map[string]any{"requestId": id}
	if url := strings.TrimSpace(str(args, "url")); url != "" {
		params["url"] = url
	}
	if method := strings.TrimSpace(str(args, "method")); method != "" {
		params["method"] = method
	}
	if postData := str(args, "post_data"); postData != "" {
		params["postData"] = base64.StdEncoding.EncodeToString([]byte(postData))
	}
	if _, err := f.send(ctx, svc, "Fetch.continueRequest", params); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	f.markIntercepted(svc, id)
	f.drop(id)
	return map[string]any{"ok": true, "continued": id}, nil
}

func (f *FetchTool) failRequest(ctx context.Context, svc *Service, args map[string]any) (any, error) {
	id := strings.TrimSpace(str(args, "request_id"))
	if id == "" {
		return map[string]any{"ok": false, "error": "request_id 必填"}, nil
	}
	reason := strings.TrimSpace(str(args, "error_reason"))
	if reason == "" {
		reason = "Failed"
	}
	if _, err := f.send(ctx, svc, "Fetch.failRequest",
		map[string]any{"requestId": id, "errorReason": reason}); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	f.markIntercepted(svc, id)
	f.drop(id)
	return map[string]any{"ok": true, "failed": id, "reason": reason}, nil
}

func (f *FetchTool) fulfillRequest(ctx context.Context, svc *Service, args map[string]any) (any, error) {
	id := strings.TrimSpace(str(args, "request_id"))
	if id == "" {
		return map[string]any{"ok": false, "error": "request_id 必填"}, nil
	}
	code := 200
	if v, ok := args["status"]; ok {
		code = intValue(v)
	}
	if code < 100 || code > 599 {
		code = 200
	}
	headers := []any{}
	if list, ok := args["headers"].([]any); ok {
		headers = list
	}
	body := ""
	if b := str(args, "body"); b != "" {
		body = base64.StdEncoding.EncodeToString([]byte(b))
	}
	params := map[string]any{"requestId": id, "responseCode": code,
		"responseHeaders": headers, "body": body}
	if _, err := f.send(ctx, svc, "Fetch.fulfillRequest", params); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	f.markIntercepted(svc, id)
	f.drop(id)
	return map[string]any{"ok": true, "fulfilled": id, "status": code}, nil
}

func (f *FetchTool) drop(id string) {
	f.mu.Lock()
	delete(f.pending, id)
	if len(f.order) > 0 {
		kept := f.order[:0]
		for _, existing := range f.order {
			if existing != id {
				kept = append(kept, existing)
			}
		}
		f.order = kept
	}
	f.mu.Unlock()
}

func (f *FetchTool) disable(ctx context.Context, svc *Service) (any, error) {
	// Release anything still paused before turning the domain off.
	f.mu.Lock()
	ids := make([]string, 0, len(f.pending))
	for id := range f.pending {
		ids = append(ids, id)
	}
	f.mu.Unlock()
	for _, id := range ids {
		if _, err := f.send(ctx, svc, "Fetch.continueRequest",
			map[string]any{"requestId": id}); err == nil {
			f.drop(id)
		}
	}
	_, disableErr := f.send(ctx, svc, "Fetch.disable", nil)
	// Always stop the local pump even if the CDP connection is already gone so
	// an orphaned goroutine cannot keep spinning.
	f.mu.Lock()
	if f.stop != nil {
		close(f.stop)
		f.stop = nil
	}
	f.running = false
	f.pending = map[string]*fetchRequest{}
	f.order = nil
	f.mu.Unlock()
	if disableErr != nil {
		return map[string]any{"ok": false, "error": disableErr.Error()}, nil
	}
	return map[string]any{"ok": true, "disabled": true, "released": len(ids)}, nil
}

// Stop releases the pump goroutine and lets the domain go when the service closes.
func (f *FetchTool) Stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stop != nil {
		close(f.stop)
		f.stop = nil
	}
	f.running = false
}
