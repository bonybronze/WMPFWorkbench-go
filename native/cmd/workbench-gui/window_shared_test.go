package main

import (
	"context"
	"testing"
	"wmpfworkbench/internal/core"
)

type stubGUISharedRuntime struct {
	sessions     []map[string]any
	hiddenByApp  map[string]bool
	closedCalled bool
}

func (r *stubGUISharedRuntime) Launch(context.Context, string, string, int, *bool) (any, error) {
	return nil, nil
}
func (r *stubGUISharedRuntime) CloseSession(_ context.Context, sid string) (any, error) {
	return map[string]any{"ok": true, "session_id": sid}, nil
}
func (r *stubGUISharedRuntime) Sessions() []map[string]any             { return r.sessions }
func (r *stubGUISharedRuntime) Close()                                 { r.closedCalled = true }
func (r *stubGUISharedRuntime) IsSharedHostSession(string) bool        { return true }
func (r *stubGUISharedRuntime) HostControlID(string) string            { return "host-gui-1" }
func (r *stubGUISharedRuntime) AcquireBridgeJump(context.Context, string) (func(), error) {
	return func() {}, nil
}
func (r *stubGUISharedRuntime) SetRoutePort(string, string, int) error { return nil }
func (r *stubGUISharedRuntime) ClearRoutePort(string, string) error    { return nil }
func (r *stubGUISharedRuntime) SetAppWindowHidden(sid, appid string, hidden bool) (bool, error) {
	if r.hiddenByApp == nil {
		r.hiddenByApp = map[string]bool{}
	}
	r.hiddenByApp[sid+":"+appid] = hidden
	return true, nil
}
func (r *stubGUISharedRuntime) CloseAppletOnHost(string, string) (bool, error) { return true, nil }

func TestBackendSetSessionWindowHiddenTargetsActiveAppOnSharedHost(t *testing.T) {
	rt := &stubGUISharedRuntime{
		sessions: []map[string]any{
			{"session_id": "s1", "appid": "wx1111111111111111", "active_appid": "wx1111111111111111", "state": "debug_ready", "shared_host": true},
			{"session_id": "s2", "appid": "wx2222222222222222", "active_appid": "wx2222222222222222", "state": "debug_ready", "shared_host": true},
		},
	}
	svc := &core.Service{Runtime: rt}
	b := &Backend{svc: svc, ctx: context.Background(), skipMCP: true}

	res, err := b.SetSessionWindowHidden("s1", true)
	if err != nil {
		t.Fatalf("SetSessionWindowHidden(s1, true): %v", err)
	}
	if res["ok"] != true || res["hide_window"] != true {
		t.Fatalf("unexpected response: %+v", res)
	}
	if !rt.hiddenByApp["s1:wx1111111111111111"] {
		t.Fatalf("expected s1 appid hidden, got %+v", rt.hiddenByApp)
	}
	if _, touchedS2 := rt.hiddenByApp["s2:wx2222222222222222"]; touchedS2 {
		t.Fatalf("s2 visibility must not be touched when toggling s1: %+v", rt.hiddenByApp)
	}
}
