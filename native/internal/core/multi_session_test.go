package core

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"wmpfworkbench/internal/cdp"
	"wmpfworkbench/internal/dynamic"
)

type stubDynamicCDP struct {
	mu    sync.Mutex
	calls []string
	reply string
}

func (c *stubDynamicCDP) Send(_ context.Context, method string, _ any, _ string) (json.RawMessage, error) {
	c.mu.Lock()
	c.calls = append(c.calls, method)
	c.mu.Unlock()
	return json.RawMessage(`{"result":{"value":"` + c.reply + `"}}`), nil
}

func TestDynamicWithCDPIsolatesSessionEvaluation(t *testing.T) {
	cDefault := &stubDynamicCDP{reply: "default"}
	cA := &stubDynamicCDP{reply: "appA"}
	cB := &stubDynamicCDP{reply: "appB"}

	mgr := dynamic.New(t.TempDir(), func() dynamic.CDP { return cDefault })
	vA, err := mgr.WithCDP(cA).Eval(context.Background(), "1")
	if err != nil || vA != "appA" {
		t.Fatalf("WithCDP(cA): val=%v err=%v", vA, err)
	}
	vB, err := mgr.WithCDP(cB).Eval(context.Background(), "1")
	if err != nil || vB != "appB" {
		t.Fatalf("WithCDP(cB): val=%v err=%v", vB, err)
	}
	vDef, err := mgr.Eval(context.Background(), "1")
	if err != nil || vDef != "default" {
		t.Fatalf("default Eval: val=%v err=%v", vDef, err)
	}
	if len(cA.calls) != 1 || len(cB.calls) != 1 || len(cDefault.calls) != 1 {
		t.Fatalf("unexpected call counts: A=%d B=%d def=%d", len(cA.calls), len(cB.calls), len(cDefault.calls))
	}
}

type stubSharedRuntime struct {
	mu           sync.Mutex
	sessions     []map[string]any
	jumpAcquired int
	jumpReleased int
	routeSet     map[string]string // sid -> appid
	windowHidden map[string]bool   // sid+":"+appid -> hidden
	closedApps   []string
	closedSids   []string
}

func (r *stubSharedRuntime) Launch(_ context.Context, appid, _ string, _ int, _ *bool) (any, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	row := map[string]any{"session_id": "sid-1", "appid": appid, "active_appid": appid, "state": "running", "cdp_websocket": "ws://127.0.0.1:62001"}
	r.sessions = append(r.sessions, row)
	return row, nil
}
func (r *stubSharedRuntime) CloseSession(_ context.Context, sid string) (any, error) {
	r.mu.Lock()
	r.closedSids = append(r.closedSids, sid)
	r.mu.Unlock()
	return map[string]any{"ok": true, "session_id": sid}, nil
}
func (r *stubSharedRuntime) Sessions() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]map[string]any, len(r.sessions))
	copy(out, r.sessions)
	return out
}
func (r *stubSharedRuntime) Close()                                  {}
func (r *stubSharedRuntime) IsSharedHostSession(string) bool         { return true }
func (r *stubSharedRuntime) HostControlID(string) string             { return "host-abc" }
func (r *stubSharedRuntime) AcquireBridgeJump(context.Context, string) (func(), error) {
	r.mu.Lock()
	r.jumpAcquired++
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		r.jumpReleased++
		r.mu.Unlock()
	}, nil
}
func (r *stubSharedRuntime) SetRoutePort(sid, appid string, _ int) error {
	r.mu.Lock()
	if r.routeSet == nil {
		r.routeSet = map[string]string{}
	}
	r.routeSet[sid] = appid
	r.mu.Unlock()
	return nil
}
func (r *stubSharedRuntime) ClearRoutePort(string, string) error { return nil }
func (r *stubSharedRuntime) SetAppWindowHidden(sid, appid string, hidden bool) (bool, error) {
	r.mu.Lock()
	if r.windowHidden == nil {
		r.windowHidden = map[string]bool{}
	}
	r.windowHidden[sid+":"+appid] = hidden
	r.mu.Unlock()
	return true, nil
}
func (r *stubSharedRuntime) CloseAppletOnHost(_, appid string) (bool, error) {
	r.mu.Lock()
	r.closedApps = append(r.closedApps, appid)
	r.mu.Unlock()
	return true, nil
}

func TestPerSessionToolIsolationPreservesStateAcrossSwitch(t *testing.T) {
	rt := &stubSharedRuntime{
		sessions: []map[string]any{
			{"session_id": "sidA", "appid": "wx1111111111111111", "active_appid": "wx1111111111111111", "state": "running", "cdp_websocket": "ws://127.0.0.1:62001"},
			{"session_id": "sidB", "appid": "wx2222222222222222", "active_appid": "wx2222222222222222", "state": "running", "cdp_websocket": "ws://127.0.0.1:62002"},
		},
	}
	connA := &cdp.Session{}
	connB := &cdp.Session{}
	svc := &Service{
		Runtime: rt,
		cdpPool: map[string]*cdp.Session{
			"ws://127.0.0.1:62001": connA,
			"ws://127.0.0.1:62002": connB,
		},
		activeWS: "ws://127.0.0.1:62001",
		session:  connA,
		twoHop:   map[string]twoHopSession{},
	}

	netA := svc.networkFor(connA, "ws://127.0.0.1:62001")
	netB := svc.networkFor(connB, "ws://127.0.0.1:62002")
	if netA == netB {
		t.Fatal("expected distinct NetworkTool instances per session")
	}
	netA.enabled = true
	netA.cursor = "curA"
	netB.enabled = true
	netB.cursor = "curB"

	bpA := svc.breakpointsFor(connA, "ws://127.0.0.1:62001")
	bpB := svc.breakpointsFor(connB, "ws://127.0.0.1:62002")
	if bpA == bpB {
		t.Fatal("expected distinct BreakpointTool instances per session")
	}
	bpA.breakpoints["bp-1"] = map[string]any{"id": "bp-1"}

	fetchA := svc.fetchFor(connA, "ws://127.0.0.1:62001")
	fetchB := svc.fetchFor(connB, "ws://127.0.0.1:62002")
	if fetchA == fetchB {
		t.Fatal("expected distinct FetchTool instances per session")
	}

	// Switch active session to B: A's tool states must remain untouched!
	svc.mu.Lock()
	svc.activeWS = "ws://127.0.0.1:62002"
	svc.session = connB
	svc.mu.Unlock()

	if !netA.enabled || netA.cursor != "curA" {
		t.Fatalf("switching to B corrupted A's NetworkTool: enabled=%v cursor=%q", netA.enabled, netA.cursor)
	}
	if _, ok := bpA.breakpoints["bp-1"]; !ok {
		t.Fatal("switching to B lost A's breakpoints")
	}
	if netA.connOf(svc) != connA || netB.connOf(svc) != connB {
		t.Fatal("boundConn did not isolate NetworkTool connections from active session")
	}

	// Close session A: only A's tools should be removed; B's must survive.
	_, _ = svc.closeSessionResources(context.Background(), "sidA")
	svc.mu.Lock()
	_, aHasNet := svc.networks["ws://127.0.0.1:62001"]
	_, bHasNet := svc.networks["ws://127.0.0.1:62002"]
	_, aHasBP := svc.breakpointsMap["ws://127.0.0.1:62001"]
	_, bHasBP := svc.breakpointsMap["ws://127.0.0.1:62002"]
	svc.mu.Unlock()
	if aHasNet || aHasBP {
		t.Fatalf("closing sidA left stale tools behind: net=%v bp=%v", aHasNet, aHasBP)
	}
	if !bHasNet || !bHasBP {
		t.Fatalf("closing sidA accidentally removed sidB tools: net=%v bp=%v", bHasNet, bHasBP)
	}
}

func TestSharedHostWindowVisibilityAndFinishTwoHop(t *testing.T) {
	rt := &stubSharedRuntime{
		sessions: []map[string]any{
			{"session_id": "sid-hop", "appid": "wx1644df8e4fe6f725", "active_appid": "wx9999999999999999", "state": "running"},
		},
	}
	svc := &Service{Runtime: rt, twoHop: map[string]twoHopSession{}}
	hop := twoHopSession{
		RequestedAppID: "wx9999999999999999",
		LauncherAppID:  "wx1644df8e4fe6f725",
		ListingState:   "unlisted",
		BridgeHidden:   true,
		UserHideWindow: false,
	}
	svc.rememberTwoHop("sid-hop", hop)

	// finishTwoHopWindow should close bridge on shared host and reveal ONLY target appid.
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // skip the 350ms sleep in unit test
	svc.finishTwoHopWindow(ctx, "sid-hop", &hop)

	if len(rt.closedApps) != 1 || rt.closedApps[0] != "wx1644df8e4fe6f725" {
		t.Fatalf("expected CloseAppletOnHost for bridge appid, got %v", rt.closedApps)
	}
	if hidden, ok := rt.windowHidden["sid-hop:wx9999999999999999"]; !ok || hidden {
		t.Fatalf("expected target appid revealed (hidden=false), got ok=%v hidden=%v map=%+v", ok, hidden, rt.windowHidden)
	}

	// Now toggle visibility to hidden via SetSessionWindowHidden.
	if err := svc.SetSessionWindowHidden("sid-hop", true); err != nil {
		t.Fatal(err)
	}
	if hidden := rt.windowHidden["sid-hop:wx9999999999999999"]; !hidden {
		t.Fatalf("expected target appid hidden=true after toggle, got %+v", rt.windowHidden)
	}
}

func TestSetWindowVisibilityMCPTool(t *testing.T) {
	rt := &stubSharedRuntime{
		sessions: []map[string]any{
			{"session_id": "sidA", "appid": "wx1111111111111111", "active_appid": "wx1111111111111111", "state": "debug_ready", "cdp_websocket": "ws://127.0.0.1:62001"},
			{"session_id": "sidB", "appid": "wx2222222222222222", "active_appid": "wx2222222222222222", "state": "debug_ready", "cdp_websocket": "ws://127.0.0.1:62002"},
			{"session_id": "sidClosed", "appid": "wx3333333333333333", "active_appid": "wx3333333333333333", "state": "closed"},
		},
	}
	svc := &Service{
		Runtime:  rt,
		activeWS: "ws://127.0.0.1:62001",
		twoHop:   map[string]twoHopSession{},
	}

	// Explicit session_id targets sidB only.
	res, err := svc.Call(context.Background(), "set_window_visibility", map[string]any{"session_id": "sidB", "hide": true})
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	if m["ok"] != true || m["session_id"] != "sidB" || m["appid"] != "wx2222222222222222" || m["hide_window"] != true || m["visible"] != false {
		t.Fatalf("unexpected set_window_visibility response: %+v", m)
	}
	if !rt.windowHidden["sidB:wx2222222222222222"] {
		t.Fatalf("expected sidB hidden=true, got %+v", rt.windowHidden)
	}
	if _, touchedA := rt.windowHidden["sidA:wx1111111111111111"]; touchedA {
		t.Fatalf("toggling sidB must not touch sidA: %+v", rt.windowHidden)
	}

	// Omitted session_id targets the currently selected activeWS session (sidA).
	res, err = svc.Call(context.Background(), "set_window_visibility", map[string]any{"hide": false})
	if err != nil {
		t.Fatal(err)
	}
	m = res.(map[string]any)
	if m["ok"] != true || m["session_id"] != "sidA" || m["visible"] != true {
		t.Fatalf("unexpected default-session response: %+v", m)
	}
	if hidden, ok := rt.windowHidden["sidA:wx1111111111111111"]; !ok || hidden {
		t.Fatalf("expected sidA hidden=false, got ok=%v hidden=%v", ok, hidden)
	}

	// Closed or unknown session_id must fail cleanly.
	res, err = svc.Call(context.Background(), "set_window_visibility", map[string]any{"session_id": "sidClosed", "hide": true})
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]any)["ok"] != false {
		t.Fatalf("expected ok=false for closed session, got %+v", res)
	}
}

func TestAppIDForArgsResolvesSessionAccurately(t *testing.T) {
	rt := &stubSharedRuntime{
		sessions: []map[string]any{
			{"session_id": "sidA", "appid": "wx1111111111111111", "active_appid": "wx1111111111111111", "state": "debug_ready", "cdp_websocket": "ws://127.0.0.1:62001"},
			{"session_id": "sidB", "appid": "wx2222222222222222", "active_appid": "wx2222222222222222", "state": "debug_ready", "cdp_websocket": "ws://127.0.0.1:62002"},
		},
	}
	svc := &Service{
		Runtime:  rt,
		activeWS: "ws://127.0.0.1:62001",
		twoHop:   map[string]twoHopSession{},
	}

	if got := svc.appIDForArgs(map[string]any{"session_id": "sidA"}); got != "wx1111111111111111" {
		t.Fatalf("sidA -> %q, want wx1111111111111111", got)
	}
	if got := svc.appIDForArgs(map[string]any{"session_id": "sidB"}); got != "wx2222222222222222" {
		t.Fatalf("sidB -> %q, want wx2222222222222222", got)
	}
	// Unknown explicit session_id must NOT fall back to another running session.
	if got := svc.appIDForArgs(map[string]any{"session_id": "sidUnknown"}); got != "" {
		t.Fatalf("unknown session_id -> %q, want empty", got)
	}
	// Omitted appid & session_id prefers the currently selected activeWS session (sidA, not last sidB).
	if got := svc.appIDForArgs(map[string]any{}); got != "wx1111111111111111" {
		t.Fatalf("default activeWS -> %q, want wx1111111111111111", got)
	}
	// Explicit appid wins over session_id.
	if got := svc.appIDForArgs(map[string]any{"appid": "wx9999999999999999", "session_id": "sidA"}); got != "wx9999999999999999" {
		t.Fatalf("explicit appid -> %q", got)
	}
}

func TestValidateJumpArgsSessionID(t *testing.T) {
	parsed, err := validateJumpArgs(map[string]any{
		"target_appid": "wx1234567890abcdef",
		"session_id":   "sid-abc_123",
	})
	if err != nil || parsed.SessionID != "sid-abc_123" {
		t.Fatalf("expected valid session_id, got %+v err=%v", parsed, err)
	}
	if _, err := validateJumpArgs(map[string]any{
		"target_appid": "wx1234567890abcdef",
		"session_id":   "../escape",
	}); err == nil {
		t.Fatal("expected invalid session_id to be rejected")
	}
}
