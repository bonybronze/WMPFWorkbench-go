package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"wmpfworkbench/internal/cdp"
)

// scriptedCDP stands in for the debug bridge: it answers Runtime.evaluate with
// a canned value (or a CDP error) and records Input.dispatchMouseEvent so tests
// can assert whether a click was dispatched and where it landed.
type scriptedCDP struct {
	mu        sync.Mutex
	methods   []string
	params    []map[string]any
	evalValue any
	evalError bool
}

func (s *scriptedCDP) record(method string, params map[string]any) {
	s.mu.Lock()
	s.methods = append(s.methods, method)
	s.params = append(s.params, params)
	s.mu.Unlock()
}

func (s *scriptedCDP) find(method string, match map[string]any) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, m := range s.methods {
		if m != method {
			continue
		}
		ok := true
		for k, v := range match {
			if s.params[i][k] != v {
				ok = false
				break
			}
		}
		if ok {
			return s.params[i]
		}
	}
	return nil
}

func startScriptedCDP(t *testing.T, script *scriptedCDP) *cdp.Session {
	t.Helper()
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for {
			_, raw, readErr := ws.ReadMessage()
			if readErr != nil {
				return
			}
			var msg struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(raw, &msg) != nil {
				continue
			}
			script.record(msg.Method, msg.Params)
			var reply any
			switch msg.Method {
			case "Runtime.evaluate":
				if script.evalError {
					reply = map[string]any{"id": msg.ID, "error": map[string]any{"code": -32000, "message": "Execution context was destroyed"}}
				} else {
					reply = map[string]any{"id": msg.ID, "result": map[string]any{"result": map[string]any{"value": script.evalValue}}}
				}
			default:
				reply = map[string]any{"id": msg.ID, "result": map[string]any{}}
			}
			out, _ := json.Marshal(reply)
			if ws.WriteMessage(websocket.TextMessage, out) != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := cdp.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/browser")
	if err != nil {
		t.Fatalf("dial scripted cdp: %v", err)
	}
	t.Cleanup(conn.Close)
	return conn
}

func refFixture(t *testing.T, script *scriptedCDP) (*Service, *cdp.Session, *SessionAutomation) {
	t.Helper()
	conn := startScriptedCDP(t, script)
	svc := &Service{automations: map[string]*SessionAutomation{}}
	auto := svc.automationFor("ws://scripted", conn)
	auto.setRefs(1, []uiRef{{
		Ref:       "@e1",
		FrameName: "page-frame_100",
		Route:     "pages/index/index",
		WebviewID: 100,
		PageGen:   1,
		Tag:       "wx-button",
		Text:      "立即查询",
		X:         10,
		Y:         20,
		W:         100,
		H:         40,
		FrameX:    0,
		FrameY:    0,
	}})
	return svc, conn, auto
}

// The live-ref resolver returns {ok:false, fallback:true} when the page frame
// or its __wmpfRefNodes registry is gone (frame recreated, concurrent
// applet.inspect rebuilding the registry, or a transient evaluate failure).
// actTap must fail closed instead of clicking the coordinates captured at
// inspect time.
func TestActTapFallbackFailsClosed(t *testing.T) {
	script := &scriptedCDP{evalValue: map[string]any{"ok": false, "fallback": true}}
	svc, conn, auto := refFixture(t, script)

	res, err := svc.actTap(context.Background(), conn, auto, causalSnap{Route: "pages/index/index", WebviewID: 100}, map[string]any{"ref": "@e1"})
	if err != nil {
		t.Fatalf("actTap: %v", err)
	}
	if res["ok"] != false || res["code"] != "stale_ref" {
		t.Fatalf("expected fail-closed stale_ref, got %+v", res)
	}
	if res["fallback"] != true {
		t.Fatalf("expected fallback=true marker, got %+v", res)
	}
	if script.find("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed"}) != nil {
		t.Fatal("must not click stale coordinates when the live ref cannot be resolved")
	}
}

func TestActTapEvalErrorFailsClosed(t *testing.T) {
	script := &scriptedCDP{evalError: true}
	svc, conn, auto := refFixture(t, script)

	res, err := svc.actTap(context.Background(), conn, auto, causalSnap{Route: "pages/index/index", WebviewID: 100}, map[string]any{"ref": "@e1"})
	if err != nil {
		t.Fatalf("actTap: %v", err)
	}
	if res["ok"] != false || res["code"] != "stale_ref" {
		t.Fatalf("expected fail-closed stale_ref on evaluate error, got %+v", res)
	}
	if script.find("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed"}) != nil {
		t.Fatal("must not click when live verification could not run")
	}
}

func TestActTapUsesLiveCoordinatesWhenResolved(t *testing.T) {
	script := &scriptedCDP{evalValue: map[string]any{"ok": true, "x": 99.4, "y": 88.6, "rect": map[string]any{"x": 90, "y": 80, "w": 20, "h": 20}}}
	svc, conn, auto := refFixture(t, script)

	res, err := svc.actTap(context.Background(), conn, auto, causalSnap{Route: "pages/index/index", WebviewID: 100}, map[string]any{"ref": "@e1"})
	if err != nil {
		t.Fatalf("actTap: %v", err)
	}
	if res["ok"] != true || res["live_resolved"] != true {
		t.Fatalf("expected ok=true/live_resolved=true, got %+v", res)
	}
	pressed := script.find("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed"})
	if pressed == nil {
		t.Fatal("no mousePressed dispatched")
	}
	if pressed["x"] != 99.4 || pressed["y"] != 88.6 {
		t.Fatalf("click must use live coordinates, got %+v", pressed)
	}
}

func TestActTapRejectsOlderGeneration(t *testing.T) {
	script := &scriptedCDP{evalValue: map[string]any{"ok": true, "x": 1, "y": 2}}
	svc, conn, auto := refFixture(t, script)
	auto.setRefs(2, []uiRef{{Ref: "@e2", PageGen: 2, Tag: "wx-button", Text: "新按钮"}})

	res, err := svc.actTap(context.Background(), conn, auto, causalSnap{Route: "pages/index/index", WebviewID: 100}, map[string]any{"ref": "@e1"})
	if err != nil {
		t.Fatalf("actTap: %v", err)
	}
	if res["ok"] != false || res["code"] != "stale_ref" {
		t.Fatalf("expected stale_ref, got %+v", res)
	}
	if script.find("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed"}) != nil {
		t.Fatal("must not click when the generation guard rejects the ref")
	}
}
