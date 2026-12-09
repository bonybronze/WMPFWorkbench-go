package hostruntime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"wmpfworkbench/internal/app"
	"wmpfworkbench/internal/config"
)

func newMockSharedHostManager(t *testing.T) (*Manager, *atomic.Int32, *[]string, *sync.Mutex) {
	t.Helper()
	root := t.TempDir()
	paths, _ := app.Resolve(root)
	cfg := config.New(filepath.Join(root, "config.json"))
	fakeExe := filepath.Join(root, "fake.exe")
	if err := os.WriteFile(fakeExe, []byte("exe"), 0600); err != nil {
		t.Fatal(err)
	}

	m := New(paths, cfg, nil)
	m.SharedHostEnabled = true
	m.Worker = fakeExe
	m.Host = fakeExe
	m.TargetAddress = "127.0.0.1:0"
	m.CDPAddress = "127.0.0.1:0"
	m.validate = func(context.Context) error { return nil }
	m.CDPProbe = func(context.Context, string) bool { return true }
	m.MintLaunch = func(ctx context.Context, id, entry, dest string) (map[string]any, error) {
		if err := os.MkdirAll(dest, 0700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(dest, "launch.bin"), []byte("cfg-"+id), 0600); err != nil {
			return nil, err
		}
		return map[string]any{"appid": id}, nil
	}

	var workerCount atomic.Int32
	var mu sync.Mutex
	var ops []string
	record := func(op string) {
		mu.Lock()
		ops = append(ops, op)
		mu.Unlock()
	}

	m.sharedWorkerFn = func(h *sharedHost, first *session, firstInputs string) {
		workerCount.Add(1)
		defer func() {
			m.mu.Lock()
			h.terminated = true
			if m.hosts[h.accountKey] == h {
				delete(m.hosts, h.accountKey)
			}
			m.mu.Unlock()
			h.signalLoginReady()
			h.signalCleanup()
			close(h.done)
			h.releaseSlotOnce()
		}()

		record("WORKER_START:" + first.appid)
		m.hostEvent(h, "worker.started", map[string]any{"worker_pid": 1001, "host_pid": 2002})
		m.hostEvent(h, "login.confirmed", map[string]any{})
		m.hostEvent(h, "host.applet_event", map[string]any{"code": float64(0), "appid": first.appid})
		m.hostEvent(h, "script", map[string]any{"event": "devtools.Start", "appid": first.appid})

		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-h.ctx.Done():
				record("HOST_STOP")
				m.hostEvent(h, "cleanup.verified", map[string]any{})
				return
			case <-ticker.C:
				entries, _ := os.ReadDir(h.cmdDir)
				names := []string{}
				for _, e := range entries {
					if !e.IsDir() && strings.HasSuffix(e.Name(), ".cmd") {
						names = append(names, e.Name())
					}
				}
				sort.Strings(names)
				for _, name := range names {
					full := filepath.Join(h.cmdDir, name)
					data, err := os.ReadFile(full)
					_ = os.Remove(full)
					if err != nil {
						continue
					}
					lines := strings.Split(strings.TrimSpace(string(data)), "\n")
					if len(lines) == 0 {
						continue
					}
					switch strings.TrimSpace(lines[0]) {
					case "LAUNCH":
						if len(lines) >= 4 {
							aid := strings.TrimSpace(lines[2])
							record("CMD_LAUNCH:" + aid)
							m.hostEvent(h, "host.applet_event", map[string]any{"code": float64(0), "appid": aid})
							m.hostEvent(h, "script", map[string]any{"event": "devtools.Start", "appid": aid})
						}
					case "CLOSE":
						if len(lines) >= 3 {
							aid := strings.TrimSpace(lines[2])
							record("CMD_CLOSE:" + aid)
						}
					case "SHUTDOWN":
						record("CMD_SHUTDOWN")
						m.hostEvent(h, "cleanup.verified", map[string]any{})
						return
					}
				}
			}
		}
	}

	t.Cleanup(m.Close)
	return m, &workerCount, &ops, &mu
}

func TestSharedHostConcurrentLaunchReusesSingleHostAndRoutesByAppID(t *testing.T) {
	m, workerCount, ops, opsMu := newMockSharedHostManager(t)

	appA := "wx1111111111111111"
	appB := "wx2222222222222222"
	hideTrue := true
	hideFalse := false

	rawA, err := m.Launch(context.Background(), appA, "", 0, &hideTrue)
	if err != nil {
		t.Fatalf("launch A: %v", err)
	}
	rowA := rawA.(map[string]any)
	sidA := rowA["session_id"].(string)
	if rowA["shared_host"] != true {
		t.Fatalf("expected shared_host=true, got %+v", rowA)
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	readyA, err := m.WaitReady(waitCtx, sidA)
	cancel()
	if err != nil {
		t.Fatalf("WaitReady A: %v", err)
	}
	readyAMap := readyA.(map[string]any)

	// Duplicate launch of A on same account must be rejected clearly.
	if _, err := m.Launch(context.Background(), appA, "", 0, &hideTrue); err == nil || !strings.Contains(err.Error(), "已在运行中") {
		t.Fatalf("expected duplicate appA rejection, got %v", err)
	}

	// Launch B on the same account: must reuse the same shared host (still 1 worker!).
	rawB, err := m.Launch(context.Background(), appB, "", 0, &hideFalse)
	if err != nil {
		t.Fatalf("launch B: %v", err)
	}
	rowB := rawB.(map[string]any)
	sidB := rowB["session_id"].(string)
	waitCtx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	readyB, err := m.WaitReady(waitCtx2, sidB)
	cancel2()
	if err != nil {
		t.Fatalf("WaitReady B: %v", err)
	}
	readyBMap := readyB.(map[string]any)

	if workerCount.Load() != 1 {
		t.Fatalf("expected exactly 1 shared host worker, got %d", workerCount.Load())
	}
	if readyAMap["host_id"] != readyBMap["host_id"] {
		t.Fatalf("expected same host_id: A=%v B=%v", readyAMap["host_id"], readyBMap["host_id"])
	}
	if readyAMap["target_port"] == readyBMap["target_port"] || readyAMap["cdp_port"] == readyBMap["cdp_port"] {
		t.Fatalf("expected independent ports: A=%+v B=%+v", readyAMap, readyBMap)
	}

	// Verify port-routes.json and window-policy.txt contain BOTH A and B accurately.
	m.mu.Lock()
	h := m.hosts["default"]
	routesPath := h.portRoutesFile
	policyPath := h.windowPolicyFile
	m.mu.Unlock()

	routesRaw, err := os.ReadFile(routesPath)
	if err != nil {
		t.Fatal(err)
	}
	routes := map[string]int{}
	if err := json.Unmarshal(routesRaw, &routes); err != nil {
		t.Fatal(err)
	}
	if routes[appA] != readyAMap["target_port"].(int) || routes[appB] != readyBMap["target_port"].(int) {
		t.Fatalf("port-routes mismatch: got %+v", routes)
	}

	policyRaw, err := os.ReadFile(policyPath)
	if err != nil {
		t.Fatal(err)
	}
	policyStr := string(policyRaw)
	if !strings.Contains(policyStr, appA+"=hide") || !strings.Contains(policyStr, appB+"=show") {
		t.Fatalf("window-policy mismatch:\n%s", policyStr)
	}

	// Toggle ONLY A to visible and ensure B remains show.
	handled, err := m.SetAppWindowHidden(sidA, "", false)
	if err != nil || !handled {
		t.Fatalf("SetAppWindowHidden(A, false): handled=%v err=%v", handled, err)
	}
	policyRaw2, _ := os.ReadFile(policyPath)
	if !strings.Contains(string(policyRaw2), appA+"=show") || !strings.Contains(string(policyRaw2), appB+"=show") {
		t.Fatalf("window-policy after reveal A:\n%s", string(policyRaw2))
	}

	// Close A: host MUST stay alive for B, and CMD_CLOSE:<appA> must be sent.
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	resA, err := m.CloseSession(closeCtx, sidA)
	closeCancel()
	if err != nil || resA.(map[string]any)["ok"] != true {
		t.Fatalf("CloseSession A: res=%v err=%v", resA, err)
	}

	// Wait briefly for mock worker to consume CMD_CLOSE.
	deadline := time.Now().Add(2 * time.Second)
	sawCloseA := false
	for time.Now().Before(deadline) {
		opsMu.Lock()
		for _, op := range *ops {
			if op == "CMD_CLOSE:"+appA {
				sawCloseA = true
			}
		}
		opsMu.Unlock()
		if sawCloseA {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !sawCloseA {
		t.Fatalf("expected CMD_CLOSE:%s, ops=%v", appA, *ops)
	}
	m.mu.Lock()
	hostStillAlive := m.hosts["default"] != nil && !m.hosts["default"].terminated
	m.mu.Unlock()
	if !hostStillAlive {
		t.Fatalf("shared host prematurely terminated while session B still active")
	}

	// Close B (last session): must shut down shared host and verify cleanup.
	closeCtx2, closeCancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	resB, err := m.CloseSession(closeCtx2, sidB)
	closeCancel2()
	if err != nil || resB.(map[string]any)["ok"] != true {
		t.Fatalf("CloseSession B: res=%v err=%v", resB, err)
	}
	if resB.(map[string]any)["cleanup_verified"] != true {
		t.Fatalf("expected cleanup_verified=true on last session close, got %+v", resB)
	}
	m.mu.Lock()
	remainingHosts := len(m.hosts)
	m.mu.Unlock()
	if remainingHosts != 0 {
		t.Fatalf("expected 0 remaining hosts after closing last session, got %d", remainingHosts)
	}
}

func TestSharedHostTwoHopRoutingAndJumpSerialization(t *testing.T) {
	m, _, _, _ := newMockSharedHostManager(t)

	// 1. Same-account jump locks serialize cleanly and honor context cancellation.
	release1, err := m.AcquireBridgeJump(context.Background(), "acc1")
	if err != nil {
		t.Fatal(err)
	}
	shortCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	_, err = m.AcquireBridgeJump(shortCtx, "acc1")
	cancel()
	if err == nil {
		t.Fatal("expected second same-account AcquireBridgeJump to block until timeout")
	}
	// Distinct account acquires immediately without blocking.
	releaseOther, err := m.AcquireBridgeJump(context.Background(), "acc2")
	if err != nil {
		t.Fatalf("distinct account AcquireBridgeJump failed: %v", err)
	}
	releaseOther()
	release1()

	// 2. Two-hop route registration and bridge closure on shared host.
	bridgeID := "wx1644df8e4fe6f725"
	targetID := "wx9999999999999999"
	hideTrue := true
	raw, err := m.Launch(context.Background(), bridgeID, "", 0, &hideTrue)
	if err != nil {
		t.Fatal(err)
	}
	sid := raw.(map[string]any)["session_id"].(string)
	wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	ready, err := m.WaitReady(wctx, sid)
	wcancel()
	if err != nil {
		t.Fatal(err)
	}
	targetPort := ready.(map[string]any)["target_port"].(int)

	if err := m.SetRoutePort(sid, targetID, targetPort); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetAppWindowHidden(sid, targetID, true); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	h := m.hosts["default"]
	m.mu.Unlock()

	// Simulate runtime switching to targetID after jump.
	m.hostEvent(h, "script", map[string]any{"event": "devtools.Start", "appid": targetID})

	// Close bridge appid on shared host without closing target.
	handled, err := m.CloseAppletOnHost(sid, bridgeID)
	if err != nil || !handled {
		t.Fatalf("CloseAppletOnHost: handled=%v err=%v", handled, err)
	}
	if _, err := m.SetAppWindowHidden(sid, targetID, false); err != nil {
		t.Fatal(err)
	}

	// Verify port-routes now maps targetID -> targetPort and no longer contains bridgeID.
	rawRoutes, err := os.ReadFile(h.portRoutesFile)
	if err != nil {
		t.Fatal(err)
	}
	routes := map[string]int{}
	_ = json.Unmarshal(rawRoutes, &routes)
	if routes[targetID] != targetPort {
		t.Fatalf("expected targetID routed to %d, got %+v", targetPort, routes)
	}
	if _, exists := routes[bridgeID]; exists {
		t.Fatalf("bridgeID should have been removed from routes: %+v", routes)
	}
	// Verify bridgeID can now be reused by a second two-hop without duplicate error!
	m.mu.Lock()
	_, bridgeBusy := h.byAppID[bridgeID]
	m.mu.Unlock()
	if bridgeBusy {
		t.Fatal("bridgeID still marked busy after CloseAppletOnHost")
	}
}

func TestSharedHostLogoutCascadesToAllApplets(t *testing.T) {
	m, _, _, _ := newMockSharedHostManager(t)
	appA := "wxaaaaaaaaaaaaaaaa"
	appB := "wxbbbbbbbbbbbbbbbb"

	rawA, err := m.Launch(context.Background(), appA, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	sidA := rawA.(map[string]any)["session_id"].(string)
	wctxA, wcA := context.WithTimeout(context.Background(), 5*time.Second)
	if _, err := m.WaitReady(wctxA, sidA); err != nil {
		t.Fatal(err)
	}
	wcA()

	rawB, err := m.Launch(context.Background(), appB, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	sidB := rawB.(map[string]any)["session_id"].(string)
	wctxB, wcB := context.WithTimeout(context.Background(), 5*time.Second)
	if _, err := m.WaitReady(wctxB, sidB); err != nil {
		t.Fatal(err)
	}
	wcB()

	m.mu.Lock()
	h := m.hosts["default"]
	m.mu.Unlock()

	// Simulate ilink logout / kick.
	m.hostEvent(h, "script", map[string]any{"event": "ilink.Logout.result", "error_code": float64(0)})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rows := m.Sessions()
		errCount := 0
		for _, r := range rows {
			if r["state"] == "error" {
				errCount++
			}
		}
		if errCount == 2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected both applets to transition to error on ilink logout, got %+v", m.Sessions())
}

func TestDiagnoseWorkerExitIncludesStderrAndObsDir(t *testing.T) {
	got := diagnoseWorkerExit(errors.New("exit status 1"), "frida init failed\n", "", `C:\tmp\obs`)
	msg := got.Error()
	if !strings.Contains(msg, "stderr=frida init failed") || !strings.Contains(msg, `observation_dir=C:\tmp\obs`) {
		t.Fatalf("unexpected diagnosed error: %s", msg)
	}
}

func TestSharedHostPostLoginResetFailsReadyAppletsAndShutsDownHost(t *testing.T) {
	m, _, _, _ := newMockSharedHostManager(t)
	appA := "wxaaaaaaaaaaaaaaaa"

	rawA, err := m.Launch(context.Background(), appA, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	sidA := rawA.(map[string]any)["session_id"].(string)
	wctx, wc := context.WithTimeout(context.Background(), 5*time.Second)
	if _, err := m.WaitReady(wctx, sidA); err != nil {
		t.Fatal(err)
	}
	wc()

	m.mu.Lock()
	h := m.hosts["default"]
	s := m.rows[sidA]
	s.setupSeen = true
	s.cdpOK = true
	m.mu.Unlock()
	if h == nil {
		t.Fatal("expected active shared host")
	}

	// Simulate post-login WeChatAppEx crash/reset after A is already debug_ready.
	m.hostEvent(h, "script", map[string]any{"event": "host.Reset"})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		evicted := m.hosts["default"] == nil
		state := s.state
		hTerm := h.terminated
		m.mu.Unlock()
		if evicted && state == "error" && hTerm {
			// Also verify ProcessInventory skips verified-closed/dead sessions cleanly.
			s.cleanup = true
			if inv := m.ProcessInventory(); len(inv) != 0 {
				t.Fatalf("expected empty ProcessInventory after terminated+cleaned session, got %+v", inv)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected evicted host, error session, and terminated host on post-login host.Reset")
}

func TestSharedHostKeepWarmReusesSingleWorkerAcrossSequentialLaunches(t *testing.T) {
	m, workerCount, _, _ := newMockSharedHostManager(t)
	appA := "wx1111111111111111"
	appB := "wx2222222222222222"

	rawA, err := m.Launch(context.Background(), appA, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	sidA := rawA.(map[string]any)["session_id"].(string)
	wctx, wc := context.WithTimeout(context.Background(), 5*time.Second)
	if _, err := m.WaitReady(wctx, sidA); err != nil {
		t.Fatal(err)
	}
	wc()

	// Close A with keepHostWarm=true so the logged-in host stays warm in the idle pool.
	m.SetSessionKeepHostWarm(sidA, true)
	if _, err := m.CloseSession(context.Background(), sidA); err != nil {
		t.Fatal(err)
	}

	// Sequential launch of B must reuse the warm host without spawning a second worker!
	rawB, err := m.Launch(context.Background(), appB, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	sidB := rawB.(map[string]any)["session_id"].(string)
	wctx2, wc2 := context.WithTimeout(context.Background(), 5*time.Second)
	if _, err := m.WaitReady(wctx2, sidB); err != nil {
		t.Fatal(err)
	}
	wc2()

	if workerCount.Load() != 1 {
		t.Fatalf("expected warm host reuse (workerCount=1), got %d", workerCount.Load())
	}

	// Stop B normally (keepHostWarm=false) must cleanly shut down the shared host.
	if _, err := m.CloseSession(context.Background(), sidB); err != nil {
		t.Fatal(err)
	}
	if stopped := m.ShutdownIdleHosts(context.Background()); stopped != 0 {
		t.Fatalf("expected no lingering idle hosts after normal stop, got %d", stopped)
	}
}
