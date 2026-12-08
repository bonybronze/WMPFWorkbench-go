package dynamic

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestCDPValue(t *testing.T) {
	raw := json.RawMessage(`{"result":{"value":{"ok":true,"items":[1,2]}}}`)
	value, err := cdpValue(raw)
	if err != nil {
		t.Fatal(err)
	}
	obj := value.(map[string]any)
	if obj["ok"] != true {
		t.Fatalf("value=%#v", obj)
	}
}

func TestNilTypedCDPDoesNotPanic(t *testing.T) {
	var session *fakeCDP
	m := New(t.TempDir(), func() CDP { return session })
	if _, err := m.AddScript(context.Background(), "1"); err == nil {
		t.Fatal("expected not connected error")
	}
}

func TestReplayStripsSessionID(t *testing.T) {
	cdp := &fakeCDP{}
	m := New(t.TempDir(), func() CDP { return cdp })

	cloudRes, err := m.CloudReplay(context.Background(), map[string]any{
		"name":       "getUser",
		"session_id": "sid-123",
		"foo":        "bar",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := cloudRes.(map[string]any)["request"].(map[string]any)
	if _, leaked := req["session_id"]; leaked {
		t.Fatalf("CloudReplay leaked session_id into request payload: %+v", req)
	}
	if req["foo"] != "bar" {
		t.Fatalf("CloudReplay dropped business payload: %+v", req)
	}

	wxRes, err := m.WxapiReplay(context.Background(), map[string]any{
		"api":        "wx.request",
		"session_id": "sid-123",
		"url":        "https://example.com/api",
	})
	if err != nil {
		t.Fatal(err)
	}
	wxReq := wxRes.(map[string]any)["request"].(map[string]any)
	if _, leaked := wxReq["session_id"]; leaked {
		t.Fatalf("WxapiReplay leaked session_id into request payload: %+v", wxReq)
	}
	if wxReq["url"] != "https://example.com/api" {
		t.Fatalf("WxapiReplay dropped business payload: %+v", wxReq)
	}
}

type captureExprCDP struct {
	exprs []string
}

func (c *captureExprCDP) Send(_ context.Context, _ string, params any, _ string) (json.RawMessage, error) {
	if m, ok := params.(map[string]any); ok {
		if expr, ok := m["expression"].(string); ok {
			c.exprs = append(c.exprs, expr)
		}
	}
	return json.RawMessage(`{"result":{"value":null}}`), nil
}

func TestReplayAndNavigateUseReqIDMaps(t *testing.T) {
	cap := &captureExprCDP{}
	m := New(t.TempDir(), func() CDP { return cap })
	_, _ = m.CloudReplay(context.Background(), map[string]any{"name": "fnA"})
	_, _ = m.WxapiReplay(context.Background(), map[string]any{"api": "wx.request", "url": "https://a.test"})
	_, _ = m.RouteNavigate(context.Background(), map[string]any{"path": "/pages/index/index"})
	if len(cap.exprs) != 3 {
		t.Fatalf("expected 3 evals, got %d", len(cap.exprs))
	}
	if !strings.Contains(cap.exprs[0], "__wmpfCloudReplayResults") || strings.Contains(cap.exprs[0], "window.__wmpfCloudReplay=") {
		t.Fatalf("CloudReplay did not use per-reqId map: %s", cap.exprs[0])
	}
	if !strings.Contains(cap.exprs[1], "__wmpfWxReplayResults") || strings.Contains(cap.exprs[1], "window.__wmpfWxReplay=") {
		t.Fatalf("WxapiReplay did not use per-reqId map: %s", cap.exprs[1])
	}
	if !strings.Contains(cap.exprs[2], "__wmpfRouteNavigateResults") || strings.Contains(cap.exprs[2], "window.__wmpfRouteNavigate=") {
		t.Fatalf("RouteNavigate did not use per-reqId map: %s", cap.exprs[2])
	}
}
