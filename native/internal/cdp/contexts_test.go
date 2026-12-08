package cdp

import "testing"

func TestContextTrackerLifecycleAndClassification(t *testing.T) {
	b := NewBuffer(128, 1<<20)
	b.Append(map[string]any{
		"method": "Runtime.executionContextCreated",
		"params": map[string]any{
			"context": map[string]any{
				"id":       float64(1),
				"origin":   "https://servicewechat.com",
				"uniqueId": "u1",
				"auxData":  map[string]any{"frameId": "F1", "isDefault": true},
			},
		},
	})
	b.Append(map[string]any{
		"method": "Runtime.executionContextCreated",
		"params": map[string]any{
			"context": map[string]any{
				"id":       float64(2),
				"origin":   "https://h5.example.com",
				"uniqueId": "u2",
				"auxData":  map[string]any{"frameId": "F2", "isDefault": true},
			},
		},
	})

	all := b.Contexts()
	if len(all) != 2 || all[0].Kind != "servicewechat" || all[1].Kind != "webview_h5" {
		t.Fatalf("unexpected contexts: %+v", all)
	}
	h5 := b.WebViewH5Contexts()
	if len(h5) != 1 || h5[0].ID != 2 || h5[0].Origin != "https://h5.example.com" {
		t.Fatalf("unexpected H5 contexts: %+v", h5)
	}

	b.Append(map[string]any{
		"method": "Runtime.executionContextDestroyed",
		"params": map[string]any{"executionContextId": float64(2)},
	})
	if len(b.WebViewH5Contexts()) != 0 || len(b.Contexts()) != 1 {
		t.Fatalf("context destroy not applied: %+v", b.Contexts())
	}

	b.Append(map[string]any{"method": "Runtime.executionContextsCleared", "params": map[string]any{}})
	if len(b.Contexts()) != 0 {
		t.Fatalf("contexts not cleared: %+v", b.Contexts())
	}
}
