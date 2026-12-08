package dynamic

import (
	"context"
	"encoding/json"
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
