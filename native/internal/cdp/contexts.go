package cdp

import (
	"fmt"
	"sort"
	"strings"
)

// ExecutionContext captures a live V8 execution context reported by
// Runtime.executionContextCreated so automation layers can route Runtime.evaluate
// to cross-origin <web-view> H5 frames or page frames without calling the
// unstable Page.getFrameTree method.
type ExecutionContext struct {
	ID        int    `json:"id"`
	UniqueID  string `json:"unique_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Origin    string `json:"origin,omitempty"`
	FrameID   string `json:"frame_id,omitempty"`
	IsDefault bool   `json:"is_default"`
	Kind      string `json:"kind"` // "servicewechat" | "webview_h5" | "unknown"
}

func classifyContext(origin string) string {
	lower := strings.ToLower(strings.TrimSpace(origin))
	if lower == "" {
		return "unknown"
	}
	if strings.Contains(lower, "servicewechat.com") {
		return "servicewechat"
	}
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return "webview_h5"
	}
	return "unknown"
}

func contextInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	default:
		return 0
	}
}

func (b *Buffer) trackContextLocked(method string, message map[string]any) {
	switch method {
	case "Runtime.executionContextCreated":
		p, _ := message["params"].(map[string]any)
		ctxObj, _ := p["context"].(map[string]any)
		if ctxObj == nil {
			return
		}
		id := contextInt(ctxObj["id"])
		if id <= 0 {
			return
		}
		if b.contexts == nil {
			b.contexts = map[int]ExecutionContext{}
		}
		origin, _ := ctxObj["origin"].(string)
		name, _ := ctxObj["name"].(string)
		uniqueID, _ := ctxObj["uniqueId"].(string)
		frameID := ""
		isDefault := false
		if aux, ok := ctxObj["auxData"].(map[string]any); ok {
			frameID, _ = aux["frameId"].(string)
			isDefault, _ = aux["isDefault"].(bool)
		}
		b.contexts[id] = ExecutionContext{
			ID:        id,
			UniqueID:  uniqueID,
			Name:      name,
			Origin:    origin,
			FrameID:   frameID,
			IsDefault: isDefault,
			Kind:      classifyContext(origin),
		}
	case "Runtime.executionContextDestroyed":
		p, _ := message["params"].(map[string]any)
		if p == nil || b.contexts == nil {
			return
		}
		if id := contextInt(p["executionContextId"]); id > 0 {
			delete(b.contexts, id)
		}
		if uid, _ := p["executionContextUniqueId"].(string); uid != "" {
			for id, c := range b.contexts {
				if c.UniqueID == uid {
					delete(b.contexts, id)
				}
			}
		}
	case "Runtime.executionContextsCleared":
		b.contexts = map[int]ExecutionContext{}
	}
}

// Contexts returns a stable snapshot of all live execution contexts sorted by ID.
func (b *Buffer) Contexts() []ExecutionContext {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.contexts) == 0 {
		return []ExecutionContext{}
	}
	out := make([]ExecutionContext, 0, len(b.contexts))
	for _, c := range b.contexts {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// WebViewH5Contexts returns all live non-servicewechat HTTP/HTTPS execution
// contexts (embedded <web-view> H5 pages).
func (b *Buffer) WebViewH5Contexts() []ExecutionContext {
	all := b.Contexts()
	out := []ExecutionContext{}
	for _, c := range all {
		if c.Kind == "webview_h5" {
			out = append(out, c)
		}
	}
	return out
}

// LatestSeq returns the current monotonic event sequence number (for causal diffing).
func (b *Buffer) LatestSeq() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.seq
}

// LatestCursorString returns the cursor string pointing at the current event head.
func (b *Buffer) LatestCursorString() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return fmt.Sprintf("%s:%d", b.connection, b.seq)
}
