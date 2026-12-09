package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"wmpfworkbench/internal/cdp"
	"wmpfworkbench/internal/netdb"
)

// NetworkTool captures CDP Network.* events and persists them through netdb.
// Only in-flight requests are kept in memory for event merging; completed
// history lives in SQLite so it survives restarts and queries stay fast.
type NetworkTool struct {
	mu             sync.Mutex
	collectMu      sync.Mutex
	boundConn      *cdp.Session
	boundWS        string
	connKey        string
	cursor         string
	started        bool
	enabled        bool
	lastCollectErr string
	session        string
	appid          string
	active         map[string]*netdb.Record
	bodyCh         chan string
	bodyStop       chan struct{}
	stopOnce       sync.Once
	bodyOnce       sync.Once
	caching        atomic.Uint64
	policy         cachePolicy
	wsURLs         map[string]string // webSocket requestId -> url
	wsPending      []netdb.WSFrame
}

func newNetworkTool() *NetworkTool {
	return &NetworkTool{active: map[string]*netdb.Record{}, bodyCh: make(chan string, 512),
		bodyStop: make(chan struct{}),
		policy:   defaultCachePolicy(), wsURLs: map[string]string{}}
}

func (n *NetworkTool) Stop() {
	if n == nil {
		return
	}
	n.stopOnce.Do(func() {
		if n.bodyStop != nil {
			close(n.bodyStop)
		}
	})
}

func (n *NetworkTool) activeContext() (string, string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.session, n.appid
}

func (n *NetworkTool) resetFor(conn *cdp.Session) {
	key := ""
	if conn != nil {
		key = keyOf(conn)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.connKey != key {
		n.connKey = key
		n.cursor, n.started, n.enabled = "", false, false
		n.active = map[string]*netdb.Record{}
		n.wsURLs = map[string]string{}
	}
}

func keyOf(conn *cdp.Session) string {
	if conn == nil {
		return ""
	}
	return fmt.Sprintf("%p", conn)
}

func (n *NetworkTool) connOf(svc *Service) *cdp.Session {
	if n != nil {
		n.mu.Lock()
		c := n.boundConn
		n.mu.Unlock()
		if c != nil {
			return c
		}
	}
	if svc == nil {
		return nil
	}
	return svc.current()
}

func (n *NetworkTool) send(ctx context.Context, svc *Service, method string, params map[string]any) (map[string]any, error) {
	return sendOnConn(ctx, n.connOf(svc), method, params)
}

func (n *NetworkTool) ensureEnabled(ctx context.Context, svc *Service) error {
	n.mu.Lock()
	enabled := n.enabled
	n.mu.Unlock()
	if enabled {
		return nil
	}
	if _, err := n.send(ctx, svc, "Network.enable", nil); err != nil {
		return err
	}
	n.mu.Lock()
	n.enabled = true
	n.mu.Unlock()
	return nil
}

func (n *NetworkTool) Call(ctx context.Context, svc *Service, args map[string]any) (any, error) {
	action := strings.TrimSpace(str(args, "action"))
	if action == "" {
		action = "list"
	}
	store := svc.networkStore()
	if store == nil {
		return map[string]any{"ok": false, "error": "网络数据库未初始化"}, nil
	}
	conn := n.connOf(svc)
	if conn == nil {
		// Allow offline read/manage queries against persisted network.db when the
		// caller targets a specific session_id, appid, request_id, diff, or clear.
		hasTarget := strings.TrimSpace(str(args, "session_id")) != "" ||
			strings.TrimSpace(str(args, "appid")) != "" ||
			strings.TrimSpace(str(args, "request_id")) != "" ||
			boolArg(args, "all")
		switch action {
		case "list", "search", "summary":
			if !hasTarget {
				return map[string]any{"ok": false, "code": "not_connected", "error": "先调用 cdp_connect（或传 session_id/appid 查询历史抓包）"}, nil
			}
		case "get", "body", "delete", "clear":
			if !hasTarget {
				return map[string]any{"ok": false, "code": "not_connected", "error": "先调用 cdp_connect"}, nil
			}
		case "diff":
			// diff compares persisted request IDs directly in SQLite.
		default:
			return map[string]any{"ok": false, "code": "not_connected", "error": "先调用 cdp_connect"}, nil
		}
	} else {
		n.resetFor(conn)
		n.mu.Lock()
		ws := n.boundWS
		n.mu.Unlock()
		sess, appid := svc.launchForWS(ws)
		if ws == "" {
			sess, appid = svc.activeLaunch()
		}
		n.mu.Lock()
		n.session, n.appid = sess, appid
		n.mu.Unlock()
		n.bodyOnce.Do(func() { go n.bodyWorker(svc, store) })
		if err := n.ensureEnabled(ctx, svc); err != nil {
			return map[string]any{"ok": false, "error": "Network.enable 失败: " + err.Error()}, nil
		}
	}
	switch action {
	case "list":
		return n.list(ctx, conn, store, args)
	case "summary":
		return n.summary(ctx, conn, store, args)
	case "get":
		return n.get(ctx, svc, store, args)
	case "search":
		return n.search(ctx, svc, store, args)
	case "body":
		return n.body(ctx, svc, store, args)
	case "diff":
		return n.diff(ctx, store, args)
	case "config":
		return n.config(args), nil
	case "ws":
		return n.ws(ctx, svc, store, args)
	case "clear":
		// Explicit all=true wipes every captured request and WebSocket frame.
		// Search results are a cache and survive, so they stay reusable.
		if all, _ := args["all"].(bool); all {
			deleted, err := store.ClearAll(ctx)
			if err != nil {
				return map[string]any{"ok": false, "error": err.Error()}, nil
			}
			return map[string]any{"ok": true, "deleted": deleted, "scope": "all",
				"note": "已清空全部抓包与 WebSocket 帧；搜索结果缓存保留"}, nil
		}
		appid := strings.TrimSpace(str(args, "appid"))
		session := strings.TrimSpace(str(args, "session_id"))
		if appid == "" && session == "" {
			n.mu.Lock()
			appid = n.appid
			n.mu.Unlock()
		}
		if appid == "" && session == "" {
			return map[string]any{"ok": false,
				"error": "clear 需要 appid 或 session_id；要清空全部请显式传 all=true"}, nil
		}
		deleted, err := store.Clear(ctx, appid, session)
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
		return map[string]any{"ok": true, "deleted": deleted, "appid": appid, "session_id": session}, nil
	case "delete":
		id := strings.TrimSpace(str(args, "request_id"))
		if id == "" {
			return map[string]any{"ok": false, "error": "request_id 必填"}, nil
		}
		if err := store.Delete(ctx, id); err != nil {
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
		return map[string]any{"ok": true, "deleted": id}, nil
	default:
		return map[string]any{"ok": false, "error": "未知 action: " + action}, nil
	}
}

// collect drains new Network.* events into the active map and the database.
func (n *NetworkTool) collect(ctx context.Context, conn *cdp.Session, store *netdb.Store, session string) {
	n.collectMu.Lock()
	defer n.collectMu.Unlock()
	for {
		n.mu.Lock()
		since := ""
		if n.started {
			since = n.cursor
		}
		n.mu.Unlock()
		page, err := conn.Buffer.Read(ctx, cdp.ReadOptions{
			Methods: []string{"Network.requestWillBeSent", "Network.responseReceived",
				"Network.loadingFinished", "Network.loadingFailed",
				"Network.webSocketCreated", "Network.webSocketFrameSent",
				"Network.webSocketFrameReceived", "Network.webSocketClosed"},
			Limit: 200, Since: since, WaitMS: 0, MaxBytes: 40000,
		})
		if err != nil {
			n.mu.Lock()
			n.lastCollectErr = err.Error()
			n.mu.Unlock()
			return
		}
		n.mu.Lock()
		n.lastCollectErr = ""
		n.mu.Unlock()
		if len(page.Events) == 0 {
			n.mu.Lock()
			n.cursor = page.NextCursor
			n.started = true
			n.mu.Unlock()
			return
		}
		var snapshots []*netdb.Record
		n.mu.Lock()
		for _, ev := range page.Events {
			method, _ := ev["method"].(string)
			if strings.HasPrefix(method, "Network.webSocket") {
				n.handleWS(ev)
				continue
			}
			if rec := n.applyLocked(ev, session, n.appid); rec != nil {
				snapshots = append(snapshots, rec)
			}
		}
		n.cursor = page.NextCursor
		n.started = true
		n.mu.Unlock()
		for _, rec := range snapshots {
			store.Enqueue(rec)
		}
		// Persist any WebSocket frames captured above (outside the lock).
		n.flushWS(ctx, store)
		if !page.HasMore {
			return
		}
	}
}

func (n *NetworkTool) applyLocked(ev map[string]any, session, appid string) *netdb.Record {
	method, _ := ev["method"].(string)
	params, _ := ev["params"].(map[string]any)
	if params == nil {
		return nil
	}
	id, _ := params["requestId"].(string)
	if id == "" {
		return nil
	}
	rec, ok := n.active[id]
	if !ok {
		rec = &netdb.Record{RequestID: id, SessionID: session, AppID: appid}
		n.active[id] = rec
	}
	now := time.Now().UnixMilli()
	switch method {
	case "Network.requestWillBeSent":
		if r, ok := params["request"].(map[string]any); ok {
			rec.URL, _ = r["url"].(string)
			rec.Method, _ = r["method"].(string)
			rec.RequestHeaders = netdb.HeadersJSON(r["headers"])
			if pd, ok := r["postData"].(string); ok {
				rec.PostData = pd
				rec.ReqBody = []byte(pd)
				rec.ReqKind = bodyKind(rec.ReqBody, firstHeader(rec.RequestHeaders, "content-type"))
				rec.ReqSize = int64(len(rec.ReqBody))
			}
			// postDataEntries carries base64-encoded chunks, which is the only
			// way to recover binary request bodies that postData mangles.
			if entries, ok := r["postDataEntries"].([]any); ok {
				if raw := joinPostDataEntries(entries); len(raw) > 0 {
					rec.ReqBody = raw
					rec.ReqKind = bodyKind(raw, firstHeader(rec.RequestHeaders, "content-type"))
					rec.ReqSize = int64(len(raw))
					if rec.PostData == "" {
						rec.PostData = string(raw)
					}
				}
			}
		}
		if t, ok := params["type"].(string); ok {
			rec.ResourceType = t
		}
		// A redirect reuses the requestId; count how many times it restarted.
		if _, ok := params["redirectResponse"]; ok && rec.URL != "" {
			rec.RedirectIndex++
		}
		rec.StartedMS = now
	case "Network.responseReceived":
		if r, ok := params["response"].(map[string]any); ok {
			if s, ok := r["status"].(float64); ok {
				rec.Status = int(s)
			}
			rec.StatusText, _ = r["statusText"].(string)
			rec.MimeType, _ = r["mimeType"].(string)
			rec.ResponseHeaders = netdb.HeadersJSON(r["headers"])
		}
		if t, ok := params["type"].(string); ok {
			rec.ResourceType = t
		}
	case "Network.loadingFinished":
		if b, ok := params["encodedDataLength"].(float64); ok {
			rec.Bytes = int64(b)
		}
		rec.FinishedMS = now
		rec.DurationMS = rec.FinishedMS - rec.StartedMS
		delete(n.active, id)
		// Caller already holds n.mu; evaluate policy directly to avoid re-locking.
		if n.policy.allows(rec) {
			select {
			case n.bodyCh <- id:
			default:
			}
		}
	case "Network.loadingFailed":
		rec.Failed = true
		rec.ErrorText, _ = params["errorText"].(string)
		rec.FinishedMS = now
		rec.DurationMS = rec.FinishedMS - rec.StartedMS
		delete(n.active, id)
	}
	snapshot := *rec
	return &snapshot
}

func (n *NetworkTool) list(ctx context.Context, conn *cdp.Session, store *netdb.Store, args map[string]any) (any, error) {
	curSession, curAppID := n.activeContext()
	session := strings.TrimSpace(str(args, "session_id"))
	appid := strings.TrimSpace(str(args, "appid"))
	if conn != nil {
		if session == "" && appid == "" {
			session = curSession
			appid = curAppID
		}
		n.collect(ctx, conn, store, curSession)
	}
	// Writes are batched; wait for the queue to drain so a just-captured
	// request is visible in this same call.
	store.Flush(2 * time.Second)
	q := netdb.Query{
		SessionID:      session,
		AppID:          appid,
		URLRegex:       str(args, "url_regex"),
		URLContains:    str(args, "url_contains"),
		Method:         str(args, "method"),
		Type:           str(args, "type"),
		BodyKind:       str(args, "body_kind"),
		ExternalOnly:   boolArg(args, "external_only"),
		MinSize:        int64(integer(args, "min_size")),
		StatusMin:      integer(args, "status_min"),
		OnlyFailed:     boolArg(args, "only_failed"),
		SinceMS:        int64(integer(args, "since_ms")),
		UntilMS:        int64(integer(args, "until_ms")),
		HeaderContains: str(args, "header_contains"),
		Intercepted:    boolArg(args, "intercepted"),
		SortBy:         str(args, "sort_by"),
		Desc:           strings.EqualFold(str(args, "order"), "desc"),
		Offset:         integer(args, "offset"),
		Limit:          integer(args, "limit"),
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	if q.Limit < 1 || q.Limit > 1000 {
		q.Limit = 100
	}
	records, total, err := store.List(ctx, q)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	items := make([]any, 0, len(records))
	for i := range records {
		items = append(items, recordSummary(&records[i]))
	}
	next := q.Offset + len(records)
	if next > total {
		next = total
	}
	out := map[string]any{"ok": true, "total": total, "offset": q.Offset, "limit": q.Limit,
		"next_offset": next, "items": items, "dropped": store.Dropped(), "written": store.Written(),
		"storage": "sqlite+files", "inline_limit_bytes": netdb.MaxInlineBody,
		"note": "元信息持久化在 data/desktop/network.db，超过 64KB 的文本/二进制载荷自动存本地 data/desktop/bodies/ 并在库内只记文件路径"}
	n.mu.Lock()
	if n.lastCollectErr != "" {
		out["collect_error"] = n.lastCollectErr
	}
	n.mu.Unlock()
	return out, nil
}

func (n *NetworkTool) summary(ctx context.Context, conn *cdp.Session, store *netdb.Store, args map[string]any) (any, error) {
	curSession, curAppID := n.activeContext()
	session := strings.TrimSpace(str(args, "session_id"))
	appid := strings.TrimSpace(str(args, "appid"))
	if conn != nil {
		if session == "" && appid == "" {
			session = curSession
			appid = curAppID
		}
		n.collect(ctx, conn, store, curSession)
	}
	store.Flush(2 * time.Second)
	maxEp := integer(args, "limit")
	if maxEp <= 0 || maxEp > 200 {
		maxEp = 50
	}
	recs, total, err := store.List(ctx, netdb.Query{
		SessionID:   session,
		AppID:       appid,
		URLContains: str(args, "url_contains"),
		Method:      str(args, "method"),
		Type:        str(args, "type"),
		SinceMS:     int64(integer(args, "since_ms")),
		UntilMS:     int64(integer(args, "until_ms")),
		Limit:       1000,
		Desc:        true,
	})
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	endpoints, kept, filtered, breakdown := summarizeBusinessEndpoints(recs, boolArg(args, "include_noise"), maxEp)
	return map[string]any{
		"ok":                      true,
		"total_captured":          total,
		"sampled_requests":        len(recs),
		"kept_requests":           kept,
		"filtered_noise_requests": filtered,
		"filtered_breakdown":      breakdown,
		"unique_endpoints":        len(endpoints),
		"endpoints":               endpoints,
	}, nil
}

func (n *NetworkTool) get(ctx context.Context, svc *Service, store *netdb.Store, args map[string]any) (any, error) {
	id := strings.TrimSpace(str(args, "request_id"))
	if id == "" {
		return map[string]any{"ok": false, "error": "request_id 必填（从 list/search 获取）"}, nil
	}
	// Pull any new events first so a just-finished request is visible.
	if conn := n.connOf(svc); conn != nil {
		curSession, _ := n.activeContext()
		n.collect(ctx, conn, store, curSession)
	}
	store.Flush(2 * time.Second)
	rec, err := store.GetMeta(ctx, id)
	if err != nil {
		return map[string]any{"ok": false, "error": "未找到该 request_id: " + err.Error()}, nil
	}
	out := map[string]any{"ok": true, "request": recordDetail(rec)}
	includeBody := boolArg(args, "include_body")
	if includeBody && len(rec.Body) == 0 && rec.BodyFile == "" {
		if body, isBase64, err := n.fetchResponseBodyRaw(ctx, svc, id); err == nil {
			rec.Body = body
			rec.BodyKind = bodyKind(body, rec.MimeType)
			if isBase64 && rec.BodyKind == "text" {
				rec.BodyKind = "binary"
			}
			rec.BodySize = int64(len(rec.Body))
			store.Enqueue(rec) // cache (and externalise if >64KB) for later searches
			store.Flush(2 * time.Second)
			if refreshed, rerr := store.GetMeta(ctx, id); rerr == nil {
				rec = refreshed
				out["request"] = recordDetail(rec)
			}
		} else {
			out["response_body_error"] = err.Error()
		}
	}
	if includeBody {
		headBytes, tailBytes := previewWindowArgs(args, rec.BodyKind, 512, 256)
		hb, tb, total, _, rerr := netdb.ReadBodyHeadTail(rec.Body, rec.BodyFile, headBytes, tailBytes)
		if rerr != nil {
			out["response_body_error"] = rerr.Error()
		} else {
			out["response_body"] = previewHeadTail(hb, tb, total, rec.MimeType, rec.BodyKind, rec.BodyFile)
		}
	}
	if boolArg(args, "include_post_data") {
		if len(rec.ReqBody) == 0 && rec.ReqFile == "" && rec.PostData == "" {
			if data, err := n.fetchPostData(ctx, svc, id); err == nil && data != "" {
				rec.PostData = data
				rec.ReqBody = []byte(data)
				rec.ReqKind = bodyKind(rec.ReqBody, firstHeader(rec.RequestHeaders, "content-type"))
				rec.ReqSize = int64(len(rec.ReqBody))
				store.Enqueue(rec)
				store.Flush(2 * time.Second)
				if refreshed, rerr := store.GetMeta(ctx, id); rerr == nil {
					rec = refreshed
					out["request"] = recordDetail(rec)
				}
			} else if err != nil {
				out["post_data_error"] = err.Error()
			}
		}
		inlineReq := rec.ReqBody
		if len(inlineReq) == 0 && rec.PostData != "" {
			inlineReq = []byte(rec.PostData)
		}
		if len(inlineReq) > 0 || rec.ReqFile != "" {
			reqMime := firstHeader(rec.RequestHeaders, "content-type")
			headBytes, tailBytes := previewWindowArgs(args, rec.ReqKind, 512, 256)
			hb, tb, total, _, rerr := netdb.ReadBodyHeadTail(inlineReq, rec.ReqFile, headBytes, tailBytes)
			if rerr != nil {
				out["post_data_error"] = rerr.Error()
			} else {
				out["post_data"] = previewHeadTail(hb, tb, total, reqMime, rec.ReqKind, rec.ReqFile)
			}
		}
	}
	return out, nil
}

func (n *NetworkTool) search(ctx context.Context, svc *Service, store *netdb.Store, args map[string]any) (any, error) {
	pattern := str(args, "pattern")
	if pattern == "" {
		return map[string]any{"ok": false, "error": "pattern 必填"}, nil
	}
	scope := strings.ToLower(strings.TrimSpace(str(args, "scope")))
	if scope == "" {
		scope = "url"
	}
	switch scope {
	case "url", "request", "response", "all":
	default:
		return map[string]any{"ok": false, "error": "scope 只能是 url/request/response/all"}, nil
	}
	limit := integer(args, "limit")
	if limit < 1 || limit > 100 {
		limit = 20
	}
	n.mu.Lock()
	curSession, curAppID := n.session, n.appid
	n.mu.Unlock()
	if conn := n.connOf(svc); conn != nil {
		n.collect(ctx, conn, store, sessionOr(args, curSession))
	}
	store.Flush(2 * time.Second)
	explicitSession := strings.TrimSpace(str(args, "session_id"))
	explicitAppID := strings.TrimSpace(str(args, "appid"))
	searchSession, searchAppID := explicitSession, explicitAppID
	if searchSession == "" && searchAppID == "" {
		searchSession = curSession
		searchAppID = curAppID
	}
	records, err := store.Search(ctx, searchSession, searchAppID, pattern, scope,
		boolArg(args, "regex"), limit)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	items := make([]any, 0, len(records))
	for i := range records {
		items = append(items, recordSummary(&records[i]))
	}
	return map[string]any{"ok": true, "count": len(items), "scope": scope,
		"regex": boolArg(args, "regex"), "items": items,
		"note": "支持库内内联与本地落盘大文件（data/desktop/bodies/）的流式全文/正则检索；未缓存响应可先用 get?include_body=true 拉取"}, nil
}

// cachePolicy controls background response body capture.
type cachePolicy struct {
	enabled  bool
	maxBytes int64
	types    []string // lowercase content-type substrings; empty means all
}

func (p cachePolicy) allows(rec *netdb.Record) bool {
	if !p.enabled || rec == nil {
		return false
	}
	if p.maxBytes > 0 && rec.Bytes > p.maxBytes {
		return false
	}
	if len(p.types) == 0 {
		return true
	}
	mime := strings.ToLower(rec.MimeType)
	for _, t := range p.types {
		if strings.Contains(mime, t) {
			return true
		}
	}
	return false
}

const maxCaptureBodyBytes = 64 << 20 // 64MB hard memory safety cap; >64KB goes to file

func defaultCachePolicy() cachePolicy {
	return cachePolicy{enabled: true, maxBytes: 16 * 1024 * 1024}
}

// bodyWorker caches response bodies in the background with bounded concurrency.
func (n *NetworkTool) bodyWorker(svc *Service, store *netdb.Store) {
	sem := make(chan struct{}, 2)
	for {
		var id string
		select {
		case <-n.bodyStop:
			return
		case id = <-n.bodyCh:
		}
		if n.connOf(svc) == nil || svc.networkStore() == nil {
			continue
		}
		select {
		case <-n.bodyStop:
			return
		case sem <- struct{}{}:
		}
		go func(id string) {
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			if svc.networkStore() == nil {
				return
			}
			rec, err := store.GetMeta(ctx, id)
			if err != nil || len(rec.Body) > 0 || rec.BodyFile != "" {
				return
			}
			body, isBase64, err := n.fetchResponseBodyRaw(ctx, svc, id)
			if err != nil {
				return
			}
			if len(body) > maxCaptureBodyBytes {
				body = body[:maxCaptureBodyBytes]
				rec.BodyTruncated = true
			}
			rec.Body = body
			rec.BodyKind = bodyKind(body, rec.MimeType)
			rec.BodySize = int64(len(body))
			if isBase64 && rec.BodyKind == "text" {
				rec.BodyKind = "binary"
			}
			store.Enqueue(rec)
			n.caching.Add(1)
		}(id)
	}
}

// fetchResponseBodyRaw returns bytes and whether the runtime reported base64.
func (n *NetworkTool) fetchResponseBodyRaw(ctx context.Context, svc *Service, id string) ([]byte, bool, error) {
	result, err := n.send(ctx, svc, "Network.getResponseBody", map[string]any{"requestId": id})
	if err != nil {
		return nil, false, err
	}
	body, _ := result["body"].(string)
	isBase64, _ := result["base64Encoded"].(bool)
	if isBase64 {
		decoded, derr := base64Decode(body)
		if derr != nil {
			return []byte(body), true, nil
		}
		return decoded, true, nil
	}
	return []byte(body), false, nil
}

// body returns a byte range, a line range, or a head/tail preview of one side
// of a request. Externalised payloads are read via ReadAt/streaming without
// loading multi-megabyte files into memory.
func (n *NetworkTool) body(ctx context.Context, svc *Service, store *netdb.Store, args map[string]any) (any, error) {
	id := strings.TrimSpace(str(args, "request_id"))
	if id == "" {
		return map[string]any{"ok": false, "error": "request_id 必填（从 list/search 获取）"}, nil
	}
	side := strings.ToLower(strings.TrimSpace(str(args, "side")))
	if side == "" {
		side = "response"
	}
	if side != "request" && side != "response" {
		return map[string]any{"ok": false, "error": "side 只能是 request 或 response"}, nil
	}
	if conn := n.connOf(svc); conn != nil {
		curSession, _ := n.activeContext()
		n.collect(ctx, conn, store, curSession)
	}
	store.Flush(2 * time.Second)
	rec, err := store.GetMeta(ctx, id)
	if err != nil {
		return map[string]any{"ok": false, "error": "未找到该 request_id: " + err.Error()}, nil
	}
	inline := rec.Body
	file := rec.BodyFile
	mime := rec.MimeType
	kind := rec.BodyKind
	size := rec.BodySize
	truncated := rec.BodyTruncated
	if side == "request" {
		inline = rec.ReqBody
		if len(inline) == 0 && rec.PostData != "" {
			inline = []byte(rec.PostData)
		}
		file = rec.ReqFile
		mime = firstHeader(rec.RequestHeaders, "content-type")
		kind = rec.ReqKind
		size = rec.ReqSize
		truncated = rec.ReqTruncated
	}
	// Fetch lazily when this side was not cached yet, and persist so >64KB goes to file.
	if len(inline) == 0 && file == "" {
		if side == "response" {
			if raw, isBase64, ferr := n.fetchResponseBodyRaw(ctx, svc, id); ferr == nil && len(raw) > 0 {
				rec.Body = raw
				rec.BodyKind = bodyKind(raw, rec.MimeType)
				if isBase64 && rec.BodyKind == "text" {
					rec.BodyKind = "binary"
				}
				rec.BodySize = int64(len(raw))
				store.Enqueue(rec)
				store.Flush(2 * time.Second)
				if refreshed, rerr := store.GetMeta(ctx, id); rerr == nil {
					rec = refreshed
					inline, file, kind, size = rec.Body, rec.BodyFile, rec.BodyKind, rec.BodySize
				} else {
					inline, kind, size = raw, rec.BodyKind, rec.BodySize
				}
			}
		} else if data, ferr := n.fetchPostData(ctx, svc, id); ferr == nil && data != "" {
			rec.PostData = data
			rec.ReqBody = []byte(data)
			rec.ReqKind = bodyKind(rec.ReqBody, mime)
			rec.ReqSize = int64(len(rec.ReqBody))
			store.Enqueue(rec)
			store.Flush(2 * time.Second)
			if refreshed, rerr := store.GetMeta(ctx, id); rerr == nil {
				rec = refreshed
				inline, file, kind, size = rec.ReqBody, rec.ReqFile, rec.ReqKind, rec.ReqSize
			} else {
				inline, kind, size = rec.ReqBody, rec.ReqKind, rec.ReqSize
			}
		}
	}
	if len(inline) == 0 && file == "" {
		return map[string]any{"ok": false, "error": "该侧没有可用的 body（未响应、未缓存或运行时已释放）",
			"request_id": id, "side": side, "truncated": truncated}, nil
	}

	// Probe leading bytes cheaply if kind/magic is unknown.
	probeHead, _, probedTotal, _, perr := netdb.ReadBodyHeadTail(inline, file, 1024, 0)
	if perr != nil {
		return map[string]any{"ok": false, "error": "读取本地载荷文件失败: " + perr.Error(),
			"request_id": id, "side": side, "file": file}, nil
	}
	if probedTotal > 0 {
		size = probedTotal
	}
	if kind == "" {
		kind = bodyKind(probeHead, mime)
	}
	out := map[string]any{"ok": true, "request_id": id, "side": side, "kind": kind,
		"size": size, "truncated": truncated}
	if file != "" {
		out["file"] = file
		out["external"] = true
	}
	if mime != "" {
		out["content_type"] = mime
	}
	if magic := magicOf(probeHead); magic != "" {
		out["magic"] = magic
	}

	// Line range mode (text only).
	if lines, ok := args["lines"].([]any); ok && len(lines) == 2 {
		start := intValue(lines[0])
		end := intValue(lines[1])
		pretty := boolArg(args, "pretty")
		text, hasMore, err := netdb.ReadBodyLines(inline, file, start, end, pretty)
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
		out["lines"] = []any{start, end}
		out["pretty"] = pretty
		out["content"] = text
		out["has_more"] = hasMore
		return out, nil
	}

	// Byte range mode.
	if _, ok := args["offset"]; ok {
		offset := integer(args, "offset")
		length := integer(args, "length")
		if length < 1 || length > 1024*1024 {
			length = 4096
		}
		chunk, totalSize, hasMore, rerr := netdb.ReadBodyRange(inline, file, int64(offset), int64(length))
		if rerr != nil {
			return map[string]any{"ok": false, "error": "读取字节范围失败: " + rerr.Error()}, nil
		}
		out["size"] = totalSize
		out["offset"] = offset
		out["length"] = len(chunk)
		out["has_more"] = hasMore
		if kind == "text" {
			out["content"] = string(chunk)
		} else {
			out["hex"] = hexLines(chunk, offset)
		}
		return out, nil
	}

	// Default: symmetric head/tail preview for both oversized text and binary.
	headBytes, tailBytes := previewWindowArgs(args, kind, 1024, 128)
	hb, tb, totalSize, _, rerr := netdb.ReadBodyHeadTail(inline, file, headBytes, tailBytes)
	if rerr != nil {
		return map[string]any{"ok": false, "error": "读取首尾预览失败: " + rerr.Error()}, nil
	}
	for k, v := range previewHeadTail(hb, tb, totalSize, mime, kind, file) {
		out[k] = v
	}
	return out, nil
}

func previewWindowArgs(args map[string]any, kind string, defaultText, defaultBinary int) (int, int) {
	def := defaultBinary
	if kind == "" || kind == "text" {
		def = defaultText
	}
	head := integer(args, "head_bytes")
	tail := integer(args, "tail_bytes")
	if head <= 0 || head > 64*1024 {
		head = def
	}
	if tail <= 0 || tail > 64*1024 {
		tail = def
	}
	return head, tail
}

// firstHeader looks up a header value from the stored JSON header map.
func firstHeader(headersJSON, name string) string {
	if headersJSON == "" {
		return ""
	}
	var headers map[string]any
	if err := jsonUnmarshal(headersJSON, &headers); err != nil {
		return ""
	}
	for k, v := range headers {
		if strings.EqualFold(k, name) {
			if s, ok := v.(string); ok {
				return s
			}
		}
	}
	return ""
}

func jsonUnmarshal(text string, out any) error {
	return json.Unmarshal([]byte(text), out)
}

// joinPostDataEntries decodes request.postDataEntries (base64 chunks) back into
// raw bytes. Each entry is {bytes: "<base64>"}.
func joinPostDataEntries(entries []any) []byte {
	var out []byte
	for _, item := range entries {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		encoded, _ := entry["bytes"].(string)
		if encoded == "" {
			continue
		}
		if raw, err := base64.StdEncoding.DecodeString(encoded); err == nil {
			out = append(out, raw...)
		}
	}
	return out
}

func base64Decode(text string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(text)
}

// config reads or updates the background body cache policy.
func (n *NetworkTool) config(args map[string]any) map[string]any {
	n.mu.Lock()
	defer n.mu.Unlock()
	if v, ok := args["cache_body"]; ok {
		n.policy.enabled = v == true
	}
	if v, ok := args["cache_max_bytes"]; ok {
		n.policy.maxBytes = int64(intValue(v))
	}
	if list, ok := args["cache_types"].([]any); ok {
		types := make([]string, 0, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok && s != "" {
				types = append(types, strings.ToLower(s))
			}
		}
		n.policy.types = types
	}
	return map[string]any{"ok": true, "cache_body": n.policy.enabled,
		"cache_max_bytes": n.policy.maxBytes, "cache_types": n.policy.types,
		"cached_bodies": n.caching.Load(),
		"note": "cache_types 为空表示缓存所有类型；只影响后台自动缓存，get?include_body 仍可按需抓取"}
}

// shouldCacheBodyFor applies the live policy.
func (n *NetworkTool) shouldCacheBodyFor(rec *netdb.Record) bool {
	n.mu.Lock()
	policy := n.policy
	n.mu.Unlock()
	return policy.allows(rec)
}

// handleWS turns WebSocket events into pending frames. Caller holds n.mu.
func (n *NetworkTool) handleWS(ev map[string]any) {
	method, _ := ev["method"].(string)
	params, _ := ev["params"].(map[string]any)
	if params == nil {
		return
	}
	id, _ := params["requestId"].(string)
	if id == "" {
		return
	}
	switch method {
	case "Network.webSocketCreated":
		if url, ok := params["url"].(string); ok {
			n.wsURLs[id] = url
		}
	case "Network.webSocketClosed":
		delete(n.wsURLs, id)
	case "Network.webSocketFrameSent", "Network.webSocketFrameReceived":
		resp, _ := params["response"].(map[string]any)
		if resp == nil {
			return
		}
		direction := "sent"
		if method == "Network.webSocketFrameReceived" {
			direction = "received"
		}
		opcode := intValue(resp["opcode"])
		payload, _ := resp["payloadData"].(string)
		var raw []byte
		// Binary frames (opcode 2) arrive base64-encoded.
		if opcode == 2 {
			if decoded, err := base64Decode(payload); err == nil {
				raw = decoded
			} else {
				raw = []byte(payload)
			}
		} else {
			raw = []byte(payload)
		}
		n.wsPending = append(n.wsPending, netdb.WSFrame{
			RequestID: id, URL: n.wsURLs[id], Direction: direction,
			Opcode: opcode, Payload: raw, TSMS: time.Now().UnixMilli(),
		})
	}
}

// flushWS writes pending frames through the store.
func (n *NetworkTool) flushWS(ctx context.Context, store *netdb.Store) {
	n.mu.Lock()
	frames := n.wsPending
	n.wsPending = nil
	n.mu.Unlock()
	for _, f := range frames {
		_ = store.AddWSFrame(ctx, f)
	}
}

// ws lists captured WebSocket frames.
func (n *NetworkTool) ws(ctx context.Context, svc *Service, store *netdb.Store, args map[string]any) (any, error) {
	id := strings.TrimSpace(str(args, "request_id"))
	url := strings.TrimSpace(str(args, "url"))
	if id == "" && url == "" {
		return map[string]any{"ok": false, "error": "需要 request_id 或 url"}, nil
	}
	if conn := n.connOf(svc); conn != nil {
		curSession, _ := n.activeContext()
		n.collect(ctx, conn, store, curSession)
	}
	limit := integer(args, "limit")
	includePayload := boolArg(args, "include_payload")
	frames, err := store.ListWSFrames(ctx, id, url, limit, includePayload)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	items := make([]any, 0, len(frames))
	for _, f := range frames {
		row := map[string]any{"request_id": f.RequestID, "url": f.URL,
			"direction": f.Direction, "opcode": f.Opcode, "size": f.Size, "ts_ms": f.TSMS}
		if f.PayloadFile != "" {
			row["payload_file"] = f.PayloadFile
			row["external"] = true
		}
		if includePayload {
			kind := "binary"
			if isTextPayload(f.Opcode) {
				kind = "text"
			}
			headBytes, tailBytes := previewWindowArgs(args, kind, 512, 128)
			hb, tb, totalSize, _, rerr := netdb.ReadBodyHeadTail(f.Payload, f.PayloadFile, headBytes, tailBytes)
			if rerr != nil {
				row["payload_error"] = rerr.Error()
			} else if len(tb) == 0 {
				if kind == "text" {
					row["payload"] = string(hb)
				} else {
					row["payload_hex"] = hexLines(hb, 0)
				}
			} else {
				row["payload_preview"] = previewHeadTail(hb, tb, totalSize, "", kind, f.PayloadFile)
			}
		}
		items = append(items, row)
	}
	return map[string]any{"ok": true, "count": len(items), "frames": items,
		"note": "opcode 1=text，2=binary；超过 64KB 的帧自动存本地并在 include_payload=true 时只展示首尾预览"}, nil
}

// isTextPayload reports whether the frame opcode carries UTF-8 text.
func isTextPayload(opcode int) bool {
	return opcode == 1 || opcode == 0
}

func (n *NetworkTool) fetchResponseBody(ctx context.Context, svc *Service, id string) (string, error) {
	result, err := n.send(ctx, svc, "Network.getResponseBody", map[string]any{"requestId": id})
	if err != nil {
		return "", err
	}
	body, _ := result["body"].(string)
	if b64, _ := result["base64Encoded"].(bool); b64 {
		return body + " (base64)", nil
	}
	return body, nil
}

func (n *NetworkTool) fetchPostData(ctx context.Context, svc *Service, id string) (string, error) {
	result, err := n.send(ctx, svc, "Network.getRequestPostData", map[string]any{"requestId": id})
	if err != nil {
		return "", err
	}
	data, _ := result["postData"].(string)
	return data, nil
}

func boolArg(args map[string]any, key string) bool {
	v, _ := args[key].(bool)
	return v
}

func sessionOr(args map[string]any, fallback string) string {
	if s := strings.TrimSpace(str(args, "session_id")); s != "" {
		return s
	}
	return fallback
}

func recordSummary(r *netdb.Record) map[string]any {
	row := map[string]any{
		"request_id": r.RequestID, "method": r.Method, "url": r.URL,
		"type": r.ResourceType, "status": r.Status,
		"finished": r.FinishedMS > 0, "failed": r.Failed,
	}
	if r.Bytes > 0 {
		row["bytes"] = r.Bytes
	}
	if r.DurationMS > 0 {
		row["duration_ms"] = r.DurationMS
	}
	if r.StartedMS > 0 {
		row["started_ms"] = r.StartedMS
	}
	if r.BodyKind != "" {
		row["body_kind"] = r.BodyKind
	}
	if r.BodySize > 0 {
		row["body_size"] = r.BodySize
	}
	if r.BodyFile != "" {
		row["body_file"] = r.BodyFile
	}
	if r.ReqFile != "" {
		row["req_file"] = r.ReqFile
	}
	if r.Intercepted {
		row["intercepted"] = true
	}
	return row
}

func recordDetail(r *netdb.Record) map[string]any {
	out := recordSummary(r)
	if r.StatusText != "" {
		out["status_text"] = r.StatusText
	}
	if r.MimeType != "" {
		out["mime_type"] = r.MimeType
	}
	if r.RequestHeaders != "" {
		out["request_headers"] = r.RequestHeaders
	}
	if r.ResponseHeaders != "" {
		out["response_headers"] = r.ResponseHeaders
	}
	if r.PostData != "" {
		out["post_data"] = r.PostData
	}
	if r.ErrorText != "" {
		out["error"] = r.ErrorText
	}
	// Symmetric body metadata so callers can see both sides and any external
	// file path without fetching the payload.
	out["request_body"] = bodyMeta(r.ReqKind, r.ReqSize, r.ReqTruncated, r.ReqFile)
	out["response_body"] = bodyMeta(r.BodyKind, r.BodySize, r.BodyTruncated, r.BodyFile)
	out["redirect_index"] = r.RedirectIndex
	return out
}

func bodyMeta(kind string, size int64, truncated bool, file string) map[string]any {
	if kind == "" && size == 0 && file == "" {
		return map[string]any{"kind": "none"}
	}
	if kind == "" {
		kind = "unknown"
	}
	meta := map[string]any{"kind": kind, "size": size, "truncated": truncated, "external": file != ""}
	if file != "" {
		meta["file"] = file
	}
	return meta
}
