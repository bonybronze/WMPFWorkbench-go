// Package hostruntime orchestrates the owned C++ host and native Frida worker.
package hostruntime

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"wmpfworkbench/internal/account"
	"wmpfworkbench/internal/app"
	"wmpfworkbench/internal/bridge"
	"wmpfworkbench/internal/cdp"
	"wmpfworkbench/internal/config"
	"wmpfworkbench/internal/launch"
	"wmpfworkbench/internal/process"
)

func portFromAddress(addr string) int {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 0
	}
	value, err := strconv.Atoi(port)
	if err != nil {
		return 0
	}
	return value
}

type MintFunc func(context.Context, string, string, string) (map[string]any, error)
type MintLoginBufferFunc func(context.Context, string, bool) error
type Manager struct {
	Paths                                   app.Paths
	Config                                  *config.Store
	Account                                 *account.Client
	Worker, Host, TargetAddress, CDPAddress string
	Mint                                    MintFunc
	MintFresh                               MintFunc
	MintLaunch                              MintFunc
	MintLoginBuffer                         MintLoginBufferFunc
	// Logf, when set, receives lifecycle failures (including early mint
	// failures that never reach the observer's events.jsonl). Nil-safe.
	Logf func(string, ...any)
	// CDPProbe verifies that the owned CDP websocket can actually answer a
	// Runtime.evaluate request. Tests can replace it; production uses the
	// default websocket probe.
	CDPProbe func(context.Context, string) bool
	// OnSetup runs after a mini program setupContext. The service uses it to
	// re-apply matching userscripts when a new runtime/context is created.
	OnSetup func(context.Context, string)
	// OnSetupSession is the session-aware form of OnSetup used in multi-applet
	// mode so setup callbacks always target the owning session's CDP bridge.
	OnSetupSession func(context.Context, string, string)
	// SharedHostEnabled enables the two-tier HostPool keyed by account identity
	// so multiple applets on the same WeChat account share one WMPF host and
	// never trigger ilink same-account kicks.
	SharedHostEnabled bool
	mu                sync.Mutex
	rows              map[string]*session
	hosts             map[string]*sharedHost
	jumpLocks         map[string]chan struct{}
	closing           bool
	fixture           bool
	validate          func(context.Context) error
	sharedWorkerFn    func(*sharedHost, *session, string)
}
type session struct {
	id, appid, entry, dir, state, message string
	// activeAppid is the applet currently rendered by the host. It differs from
	// appid when the launched mini program jumps to another one in-app: that
	// target is loaded by the runtime itself, so it never went through the
	// app-store launch path and is invisible to session bookkeeping unless we
	// track the appid reported by the runtime's own devtools events.
	activeAppid                                    string
	seconds                                        int
	created                                        time.Time
	hide, login, launched, debug, started, cleanup bool
	websocket, target                              string
	targetAddr, cdpAddr                            string
	targetPort, cdpPort                            int
	profileSlot                                    int
	profileDir                                     string
	ctx                                            context.Context
	probing                                        bool
	cancel                                         context.CancelFunc
	done                                           chan struct{}
	cleanupState                                   string
	attemptErrorCode                               int
	cleanupDone                                    chan struct{}
	cleanupOnce                                    sync.Once
	pids                                           []int
	ready, readyFailed, readyChanged               chan struct{}
	readyOnce, readyFailOnce                       sync.Once
	readyErr                                       error
	readyFailReason                                string
	appStartSeen, setupSeen, loginOK, cdpOK        bool
	observedAppid                                  string
	hostConnected                                  bool
	lastLoginCode                                  int
	preloadSlot                                    string
	inputsDir         string
	manualMintStarted bool
	mintWG            sync.WaitGroup
	disconnectGen     uint64
	resetCount, recentResetCount                   int
	resetTimes                                     []time.Time
	workerPID, hostPID, initialHostPID             int
	hostRebindSeen                                 bool
	hwnd                                           uint64
	recentEvents                                   []string
	host                                           *sharedHost
	accountKey                                     string
	routedAppIDs                                   []string
	keepHostWarm                                   bool
}

func New(p app.Paths, cfg *config.Store, a *account.Client) *Manager {
	worker := filepath.Join(p.Root, "build", "wmpf-observer.exe")
	if v := os.Getenv("WMPF_OBSERVER_PATH"); v != "" {
		worker = v
	}
	host := filepath.Join(p.Root, "hostcpp", "wmpfhost_integrated.exe")
	if v := os.Getenv("WMPF_HOST_PATH"); v != "" {
		host = v
	}
	values, _ := cfg.Read()
	targetPort := config.Int(values, "target_port")
	if targetPort < 1 || targetPort > 65535 {
		targetPort = 9421
	}
	cdpPort := config.Int(values, "cdp_port")
	if cdpPort < 1 || cdpPort > 65535 {
		cdpPort = 62000
	}
	m := &Manager{Paths: p, Config: cfg, Account: a, Worker: worker, Host: host, TargetAddress: fmt.Sprintf("127.0.0.1:%d", targetPort), CDPAddress: fmt.Sprintf("127.0.0.1:%d", cdpPort), SharedHostEnabled: true, rows: map[string]*session{}, hosts: map[string]*sharedHost{}, jumpLocks: map[string]chan struct{}{}}
	launcher := launch.New(a)
	m.Mint = launcher.Mint
	m.MintFresh = launcher.MintFresh
	m.MintLaunch = launcher.MintLaunch
	m.MintLoginBuffer = launcher.MintLoginBuffer
	m.validate = func(ctx context.Context) error { return ValidateRuntime(ctx, p.Runtime) }
	return m
}
func terminal(s *session) bool { return s.state == "closed" || s.state == "error" }

// holdsResources reports whether a session may still own a profile lock, bridge
// listener, or worker process. A session marked "error" by failReady can still
// be tearing down asynchronously until run() closes s.done.
func holdsResources(s *session) bool {
	if s == nil {
		return false
	}
	if !terminal(s) {
		return true
	}
	return s.done != nil && !channelClosed(s.done)
}

// ValidateSessionSeconds treats zero as an unlimited session. Explicit time
// limits retain a short-duration guard but have no application-level maximum.
func ValidateSessionSeconds(seconds int) error {
	if seconds < 0 || (seconds > 0 && seconds < 60) {
		return errors.New("seconds 必须为 0（不限制）或至少 60 秒")
	}
	return nil
}

// sessionTimeoutChannel returns nil for an unlimited session. Long explicit
// durations are waited in time.Duration-sized chunks to avoid overflow.
func sessionTimeoutChannel(seconds int) (<-chan time.Time, func()) {
	if seconds <= 0 {
		return nil, func() {}
	}
	out := make(chan time.Time, 1)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		remaining := uint64(seconds) + 15 // allow the worker its cleanup window
		const maxChunk = uint64(1<<63-1) / uint64(time.Second)
		for remaining > 0 {
			chunk := remaining
			if chunk > maxChunk {
				chunk = maxChunk
			}
			timer := time.NewTimer(time.Duration(chunk) * time.Second)
			select {
			case fired := <-timer.C:
				remaining -= chunk
				if remaining == 0 {
					out <- fired
					return
				}
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return
			}
		}
	}()
	return out, cancel
}

// validAppid reports whether s looks like a real mini-program appid
// ("wx" + 16 lowercase hex). Preload placeholders such as "preload-xxx" and
// the observer's "invalid"/"other" sentinels must be ignored.
func validAppid(s string) bool {
	if len(s) != 18 || !strings.HasPrefix(s, "wx") {
		return false
	}
	for _, c := range s[2:] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
func (m *Manager) public(s *session) map[string]any {
	state := s.state
	if state == "running" && s.debug {
		state = "debug_ready"
	}
	var ws any
	// The websocket is the stable bridge port, not the current page target.
	// Keep it visible while the session is running so cdp_connect can retry
	// after an in-app jump replaces the old runtime target.
	if s.state == "running" && s.websocket != "" {
		ws = s.websocket
	}
	cleanupState := s.cleanupState
	if cleanupState == "" {
		cleanupState = "unconfirmed"
	}
	active := s.activeAppid
	if active == "" {
		active = s.appid
	}
	row := map[string]any{"session_id": s.id, "appid": s.appid, "active_appid": active, "jumped": active != "" && active != s.appid, "preload_slot": s.preloadSlot, "host_connected": s.hostConnected, "login_ok": s.loginOK, "app_start_seen": s.appStartSeen, "setup_seen": s.setupSeen, "cdp_ok": s.cdpOK, "ready_failure": s.readyFailReason, "state": state, "created_at": float64(s.created.UnixMilli()) / 1000, "seconds": s.seconds, "time_limit_enabled": s.seconds > 0, "hide_window": s.hide, "error": s.message, "login_confirmed": s.login, "launch_confirmed": s.launched, "debug_connected": s.debug && s.state == "running", "worker_started": s.started, "cleanup_verified": s.cleanup, "cleanup_state": cleanupState, "cdp_websocket": ws, "target_port": s.targetPort, "cdp_port": s.cdpPort, "profile_slot": s.profileSlot}
	if s.hwnd > 0 {
		row["window_hwnd"] = s.hwnd
	}
	if s.host != nil {
		row["shared_host"] = true
		row["host_id"] = s.host.id
		if s.accountKey != "" {
			row["account_key"] = s.accountKey
		}
		activeCount := 0
		for _, peer := range s.host.applets {
			if !terminal(peer) {
				activeCount++
			}
		}
		if activeCount > 5 {
			row["concurrent_warning"] = fmt.Sprintf("同一共享宿主当前已并发运行 %d 个小程序，建议控制在 5 个以内以降低浏览器进程内存压力", activeCount)
		}
	}
	return row
}
func (m *Manager) Sessions() []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []map[string]any{}
	for _, s := range m.rows {
		out = append(out, m.public(s))
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["created_at"].(float64) < out[j]["created_at"].(float64) })
	return out
}

// ProcessInventory reports pids the native observer explicitly took ownership
// of (process.seen events), with provenance. It is not a system-wide process
// listing and must not be presented as one.
func (m *Manager) ProcessInventory() []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []map[string]any{}
	for _, s := range m.rows {
		if terminal(s) && s.cleanupState != "failed" && (s.cleanup || !holdsResources(s)) {
			continue
		}
		for _, pid := range s.pids {
			out = append(out, map[string]any{"pid": pid, "session_id": s.id, "appid": s.appid, "state": s.state, "source": "observer"})
		}
	}
	return out
}

func (m *Manager) preflight(ctx context.Context, id, entry string, seconds int) error {
	if !app.AppID.MatchString(id) || len(entry) > 4096 {
		return errors.New("appid 或 path 不合法")
	}
	if err := ValidateSessionSeconds(seconds); err != nil {
		return err
	}
	for _, exe := range []string{m.Worker, m.Host} {
		st, err := os.Stat(exe)
		if err != nil || !st.Mode().IsRegular() {
			return errors.New("原生 worker 或自产宿主未构建")
		}
	}
	if err := m.validate(ctx); err != nil {
		return err
	}
	if strings.ContainsAny(entry, "\x00\r\n") {
		return errors.New("入口路径包含非法控制字符")
	}
	return nil
}
func (m *Manager) Launch(ctx context.Context, id, entry string, seconds int, hide *bool) (any, error) {
	if err := m.preflight(ctx, id, entry, seconds); err != nil {
		return nil, err
	}
	values, err := m.Config.Read()
	if err != nil {
		return nil, err
	}
	hidden, _ := values["hide_miniapp_window"].(bool)
	if hide != nil {
		hidden = *hide
	}
	if m.SharedHostEnabled && !m.fixture {
		return m.launchShared(ctx, id, entry, seconds, hidden)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closing {
		return nil, errors.New("程序正在关闭")
	}
	if err = os.MkdirAll(m.Paths.Data, 0700); err != nil {
		return nil, err
	}
	slot, profileDir, release, err := m.allocateSlotLocked(ctx)
	if err != nil {
		return nil, err
	}
	targetAddr, targetPort, err := m.allocateBridgeAddressLocked(m.TargetAddress, true)
	if err != nil {
		release()
		return nil, err
	}
	cdpAddr, cdpPort, err := m.allocateBridgeAddressLocked(m.CDPAddress, false)
	if err != nil {
		release()
		return nil, err
	}
	var key [8]byte
	if _, err = rand.Read(key[:]); err != nil {
		release()
		return nil, err
	}
	ident := hex.EncodeToString(key[:])
	dir := filepath.Join(m.Paths.Data, "desktop", "sessions", ident)
	if err = os.MkdirAll(filepath.Join(dir, "observation"), 0700); err != nil {
		release()
		return nil, err
	}
	runCtx, stop := context.WithCancel(context.Background())
	s := &session{id: ident, appid: id, entry: entry, seconds: seconds, hide: hidden, created: time.Now(), dir: dir, state: "starting", targetAddr: targetAddr, cdpAddr: cdpAddr, targetPort: targetPort, cdpPort: cdpPort, profileSlot: slot, profileDir: profileDir, ctx: runCtx, cancel: stop, done: make(chan struct{}), cleanupDone: make(chan struct{}), ready: make(chan struct{}), readyFailed: make(chan struct{}), readyChanged: make(chan struct{}, 1)}
	m.rows[ident] = s
	// Bound in-memory terminal history; keep sessions that are still tearing
	// down so their ports/locks remain reserved and Manager.Close awaits them.
	old := []*session{}
	for _, r := range m.rows {
		if !holdsResources(r) {
			old = append(old, r)
		}
	}
	sort.Slice(old, func(i, j int) bool { return old[i].created.Before(old[j].created) })
	for len(old) > 5 {
		delete(m.rows, old[0].id)
		old = old[1:]
	}
	go func() { defer release(); m.run(runCtx, s) }()
	return m.public(s), nil
}

const maxConcurrentSessions = 16

func (m *Manager) allocateSlotLocked(ctx context.Context) (int, string, func(), error) {
	used := map[int]bool{}
	for _, r := range m.rows {
		if holdsResources(r) {
			used[r.profileSlot] = true
		}
	}
	for _, h := range m.hosts {
		if h != nil && !h.terminated {
			used[h.profileSlot] = true
		}
	}
	for slot := 0; slot < maxConcurrentSessions; slot++ {
		if used[slot] {
			continue
		}
		lockName := "native-runtime.lock"
		profileDir := m.Paths.Profile
		if slot > 0 {
			lockName = fmt.Sprintf("native-runtime-slot-%d.lock", slot)
			profileDir = filepath.Join(m.Paths.Data, fmt.Sprintf("runtime-profile-slot-%d", slot))
		}
		lockCtx, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
		release, err := config.AcquireLock(lockCtx, filepath.Join(m.Paths.Data, lockName))
		cancel()
		if err != nil {
			continue
		}
		return slot, profileDir, release, nil
	}
	return 0, "", nil, fmt.Errorf("并发调试会话数已达上限（%d 个），请先关闭部分会话", maxConcurrentSessions)
}

func (m *Manager) allocateBridgeAddressLocked(baseAddr string, isTarget bool) (string, int, error) {
	host, portStr, err := net.SplitHostPort(baseAddr)
	if err != nil {
		return "", 0, fmt.Errorf("无效的调试端口配置：%s", baseAddr)
	}
	basePort, err := strconv.Atoi(portStr)
	if err != nil || basePort < 0 || basePort > 65535 {
		return "", 0, fmt.Errorf("无效的调试端口配置：%s", baseAddr)
	}
	if basePort == 0 {
		return baseAddr, 0, nil
	}
	reserved := map[int]bool{}
	for _, r := range m.rows {
		if !holdsResources(r) {
			continue
		}
		if r.targetPort > 0 {
			reserved[r.targetPort] = true
		}
		if r.cdpPort > 0 {
			reserved[r.cdpPort] = true
		}
	}
	for offset := 0; offset < 64; offset++ {
		candidate := basePort + offset
		if candidate > 65535 || reserved[candidate] {
			continue
		}
		addr := net.JoinHostPort(host, strconv.Itoa(candidate))
		probe, e := net.Listen("tcp", addr)
		if e != nil {
			continue
		}
		probe.Close()
		return addr, candidate, nil
	}
	message := fmt.Sprintf("调试端口已占用：%s（连续 64 个端口均不可用）", baseAddr)
	if owner := listenerOwner(basePort); owner != "" {
		message += "（" + owner + "）"
	}
	return "", 0, errors.New(message)
}
func (m *Manager) signalCleanup(s *session) {
	if s.cleanupDone == nil {
		return
	}
	s.cleanupOnce.Do(func() { close(s.cleanupDone) })
}

// ReadyFailure is the typed readiness error used by callers to decide whether
// a launch should be restarted and to report a concrete reason.
type ReadyFailure struct {
	Reason           string
	Detail           string
	PreloadSlot      string
	ObservedAppid    string
	Phase            string
	ResetCount       int
	RecentResetCount int
	LoginOK          bool
	HostConnected    bool
	AppStartSeen     bool
	SetupSeen        bool
	HostRebindSeen   bool
	LastLoginCode    int
	WorkerPID        int
	HostPID          int
	InitialHostPID   int
	LastEvents       []string
}

// noteEventLocked keeps a short, payload-free tail of the event stream so a
// failed launch can say what actually happened immediately before the failure.
// Script events are labelled with their inner event name because that is the
// level operators recognise from observation/events.jsonl.
func noteEventLocked(s *session, event string, payload map[string]any) {
	if s == nil {
		return
	}
	label := event
	if inner, ok := payload["event"].(string); ok && inner != "" {
		label = event + ":" + inner
	}
	s.recentEvents = append(s.recentEvents, label)
	if len(s.recentEvents) > 5 {
		s.recentEvents = append([]string(nil), s.recentEvents[len(s.recentEvents)-5:]...)
	}
}

func optionalPID(payload map[string]any, key string) int {
	if payload == nil {
		return 0
	}
	switch v := payload[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	}
	return 0
}

func eventPID(payload map[string]any) int {
	if pid := optionalPID(payload, "pid"); pid > 0 {
		return pid
	}
	return optionalPID(payload, "host_pid")
}

// scriptPID reads a host PID from either the flattened payload used by tests
// or the nested {"payload":{...}} shape emitted by the native script bridge.
func scriptPID(payload map[string]any) int {
	if pid := eventPID(payload); pid > 0 {
		return pid
	}
	if inner, ok := payload["payload"].(map[string]any); ok {
		return eventPID(inner)
	}
	return 0
}

// noteHostPIDLocked adopts the current host PID while preserving the first PID
// observed for the session: a ReLaunch replaces the process, not the original
// host identity recorded at worker start.
func noteHostPIDLocked(s *session, pid int) {
	if s == nil || pid <= 0 {
		return
	}
	if s.initialHostPID == 0 {
		s.initialHostPID = pid
	}
	s.hostPID = pid
}

// noteHostRebuildLocked marks the ReLaunch -> InitCore -> ReBind ->
// LaunchAndBind chain as real progress so a reset after it is not reported as
// "host_bootstrap / 尚未进入登录". ReLaunch also carries the new host PID.
func noteHostRebuildLocked(s *session, inner string, payload map[string]any) {
	if s == nil {
		return
	}
	s.hostRebindSeen = true
	if inner == "host.ReLaunch" {
		noteHostPIDLocked(s, scriptPID(payload))
	}
}

func (m *Manager) logFailure(format string, args ...any) {
	if m == nil || m.Logf == nil {
		return
	}
	m.Logf(format, args...)
}

func failurePhase(s *session) string {
	if s == nil {
		return "unknown"
	}
	switch {
	case s.setupSeen || s.cdpOK:
		return "setup"
	case s.appStartSeen:
		return "app_start"
	case s.loginOK:
		return "login_ready"
	case s.hostRebindSeen:
		return "host_rebind"
	case s.hostConnected:
		return "host_connected"
	case s.started:
		return "worker_started"
	default:
		return "host_bootstrap"
	}
}

func resetAdvice(phase string) string {
	switch phase {
	case "host_bootstrap", "worker_started":
		return "请完全退出工作台与宿主进程，校验发行包完整性，必要时备份并重置运行数据；此时尚未进入登录与应用启动，请勿通过切换目标排查"
	case "host_rebind":
		return "宿主已执行 ReLaunch/InitCore/ReBind/LaunchAndBind 重建链但未完成登录；请按 host_pid 排查该宿主并保留 observation/events.jsonl，重新扫码登录或检查账号授权后重试"
	case "host_connected":
		return "宿主通道已建立但未完成登录；请重新扫码登录或检查账号授权状态后重试"
	default:
		return "必要时重新扫码登录或更换目标重试"
	}
}

func (e *ReadyFailure) Error() string {
	if e == nil {
		return "未知启动失败"
	}
	if e.Reason == "repeated_reset" {
		yesNo := func(v bool) string {
			if v {
				return "是"
			}
			return "否"
		}
		parts := []string{fmt.Sprintf("WMPF 宿主在启动阶段 30 秒内累计重置 %d 次（其中 10 秒内 %d 次），目标未进入可调试状态", e.ResetCount, e.RecentResetCount)}
		parts = append(parts, fmt.Sprintf("阶段=%s，登录态=%s，宿主连接=%s，应用启动=%s，setup=%s",
			e.Phase, yesNo(e.LoginOK), yesNo(e.HostConnected), yesNo(e.AppStartSeen), yesNo(e.SetupSeen)))
		if e.LastLoginCode != 0 {
			parts = append(parts, fmt.Sprintf("登录码=%d", e.LastLoginCode))
		}
		if e.HostPID != 0 {
			parts = append(parts, fmt.Sprintf("host_pid=%d", e.HostPID))
		}
		if e.InitialHostPID != 0 && e.InitialHostPID != e.HostPID {
			parts = append(parts, fmt.Sprintf("initial_host_pid=%d", e.InitialHostPID))
		}
		if e.WorkerPID != 0 {
			parts = append(parts, fmt.Sprintf("worker_pid=%d", e.WorkerPID))
		}
		if len(e.LastEvents) > 0 {
			parts = append(parts, "最后事件="+strings.Join(e.LastEvents, "→"))
		}
		if e.PreloadSlot != "" {
			parts = append(parts, "preload="+e.PreloadSlot)
		}
		if e.ObservedAppid != "" {
			parts = append(parts, "observed_appid="+e.ObservedAppid)
		}
		parts = append(parts, "请查看会话 observation/events.jsonl；"+resetAdvice(e.Phase))
		return strings.Join(parts, "；")
	}
	parts := []string{e.Reason}
	if e.Detail != "" {
		parts = append(parts, e.Detail)
	}
	if e.PreloadSlot != "" {
		parts = append(parts, "preload="+e.PreloadSlot)
	}
	if e.ObservedAppid != "" {
		parts = append(parts, "observed_appid="+e.ObservedAppid)
	}
	return strings.Join(parts, ": ")
}
func channelClosed(ch chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
func (m *Manager) notifyReadyLocked(s *session) {
	if s.readyChanged == nil {
		return
	}
	select {
	case s.readyChanged <- struct{}{}:
	default:
	}
}
func (m *Manager) signalReady(s *session) {
	if s == nil || s.ready == nil {
		return
	}
	if !s.loginOK || !s.appStartSeen || (!s.setupSeen && !s.cdpOK) {
		return
	}
	s.readyOnce.Do(func() { close(s.ready) })
	m.notifyReadyLocked(s)
}

// noteResetLocked records a native host reset and reports whether the launch
// is unhealthy enough to fail. Three quick resets before any progress are a
// hard failure; after progress, allow a short burst and fail only on a larger
// repeated pattern.
func (m *Manager) noteResetLocked(s *session) bool {
	if s == nil {
		return false
	}
	now := time.Now()
	s.resetTimes = append(s.resetTimes, now)
	cutoff := now.Add(-30 * time.Second)
	kept := s.resetTimes[:0]
	for _, at := range s.resetTimes {
		if at.After(cutoff) {
			kept = append(kept, at)
		}
	}
	s.resetTimes = kept
	s.resetCount = len(s.resetTimes)
	recent := 0
	recentCutoff := now.Add(-10 * time.Second)
	for _, at := range s.resetTimes {
		if at.After(recentCutoff) {
			recent++
		}
	}
	s.recentResetCount = recent
	progress := s.loginOK || s.hostConnected || s.appStartSeen || s.setupSeen || s.cdpOK || s.hostRebindSeen
	return (!progress && recent >= 3) || len(s.resetTimes) >= 5
}

func (m *Manager) failReady(s *session, reason string, detail ...string) {
	if s == nil || s.readyFailed == nil || channelClosed(s.ready) || channelClosed(s.readyFailed) {
		return
	}
	text := strings.Join(detail, " ")
	s.readyFailReason = reason
	s.readyErr = &ReadyFailure{
		Reason: reason, Detail: text, PreloadSlot: s.preloadSlot,
		ObservedAppid: s.observedAppid,
		Phase:         failurePhase(s), ResetCount: s.resetCount,
		RecentResetCount: s.recentResetCount,
		LoginOK:          s.loginOK, HostConnected: s.hostConnected,
		AppStartSeen: s.appStartSeen, SetupSeen: s.setupSeen || s.cdpOK,
		HostRebindSeen: s.hostRebindSeen,
		LastLoginCode:  s.lastLoginCode,
		WorkerPID:      s.workerPID, HostPID: s.hostPID,
		InitialHostPID: s.initialHostPID,
		LastEvents:     append([]string(nil), s.recentEvents...),
	}
	if s.message == "" {
		s.message = s.readyErr.Error()
	}
	if s.state != "stopping" && s.state != "closed" {
		s.state = "error"
	}
	s.readyFailOnce.Do(func() { close(s.readyFailed) })
	m.notifyReadyLocked(s)
	// The first failure is the incident. Persist it immediately, before a
	// later event or the run defer can change state or evict the session.
	m.recordFailure(s, s.readyErr)
	// Cancel the session context immediately so a failed launch tears down its
	// bridge listeners, worker/host processes, and profile slot lock instead of
	// staying alive in the background while s.state is "error".
	if s.cancel != nil {
		s.cancel()
	}
}
func (m *Manager) noteStartEvent(s *session, appid string) {
	if s == nil || appid == "" {
		return
	}
	s.observedAppid = appid
	if strings.HasPrefix(appid, "preload-") {
		if s.preloadSlot != appid {
			s.preloadSlot = appid
			m.notifyReadyLocked(s)
		}
		return
	}
	if appid == s.appid && !s.appStartSeen {
		s.appStartSeen = true
		s.observedAppid = ""
		m.signalReady(s)
		m.notifyReadyLocked(s)
		return
	}
	if !validAppid(appid) {
		s.observedAppid = appid
		m.notifyReadyLocked(s)
	}
}
func defaultCDPProbe(ctx context.Context, ws string) bool {
	if ws == "" {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	conn, err := cdp.Dial(probeCtx, ws)
	if err != nil {
		return false
	}
	defer conn.Close()
	raw, err := conn.Send(probeCtx, "Runtime.evaluate", map[string]any{"expression": "1+1", "returnByValue": true}, "")
	if err != nil {
		return false
	}
	var response struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &response) != nil {
		return false
	}
	switch v := response.Result.Value.(type) {
	case float64:
		return v == 2
	case int:
		return v == 2
	case string:
		return v == "2"
	default:
		return false
	}
}
func (m *Manager) probeCDP(ctx context.Context, ws string) bool {
	probe := m.CDPProbe
	if probe == nil {
		probe = defaultCDPProbe
	}
	return probe(ctx, ws)
}

// requestManualLoginBufferLocked starts the single lazy ticket mint after the
// host reports that WMPF requires manual login. It must be called with m.mu held.
func (m *Manager) requestManualLoginBufferLocked(s *session) {
	if s == nil || s.manualMintStarted || s.inputsDir == "" || terminal(s) {
		return
	}
	if m.MintLoginBuffer == nil {
		m.failReady(s, "manual_login_failed", "缺少按需 mint 登录票据的启动器")
		return
	}
	s.manualMintStarted = true
	dir := s.inputsDir
	parentCtx := s.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	s.mintWG.Add(1)
	go func() {
		defer s.mintWG.Done()
		ctx, cancel := context.WithTimeout(parentCtx, 95*time.Second)
		defer cancel()
		if err := m.MintLoginBuffer(ctx, dir, true); err != nil {
			m.mu.Lock()
			if !terminal(s) {
				s.message = "按需登录票据获取失败：" + err.Error()
				m.failReady(s, "manual_login_failed", s.message)
			}
			m.mu.Unlock()
			return
		}
		m.mu.Lock()
		if !terminal(s) {
			s.message = ""
		}
		m.mu.Unlock()
	}()
}

// WaitReady blocks until the event stream proves that the launched appid has
// a devtools.Start plus either miniapp.setup or a working CDP evaluate. It
// intentionally does not use fixed sleeps for success; ctx is only a safety
// watchdog and concrete failure events produce typed ReadyFailure reasons.
func (m *Manager) WaitReady(ctx context.Context, id string) (any, error) {
	m.mu.Lock()
	s := m.rows[id]
	if s == nil {
		m.mu.Unlock()
		return nil, errors.New("找不到此会话")
	}
	ready, failed, changed := s.ready, s.readyFailed, s.readyChanged
	m.mu.Unlock()
	if ready == nil || failed == nil || changed == nil {
		return nil, errors.New("会话没有事件等待通道")
	}
	for {
		m.mu.Lock()
		if channelClosed(ready) {
			out := m.public(s)
			m.mu.Unlock()
			return out, nil
		}
		if channelClosed(failed) {
			err := s.readyErr
			m.mu.Unlock()
			if err == nil {
				err = errors.New("未知启动事件失败")
			}
			return nil, err
		}
		ws := s.websocket
		loginOK, appStartSeen, cdpOK := s.loginOK, s.appStartSeen, s.cdpOK
		m.mu.Unlock()

		if loginOK && appStartSeen && !cdpOK && ws != "" && m.probeCDP(ctx, ws) {
			m.mu.Lock()
			if !s.cdpOK {
				s.cdpOK = true
				s.debug = true
			}
			m.signalReady(s)
			m.mu.Unlock()
			continue
		}

		m.mu.Lock()
		if channelClosed(ready) {
			out := m.public(s)
			m.mu.Unlock()
			return out, nil
		}
		if channelClosed(failed) {
			err := s.readyErr
			m.mu.Unlock()
			if err == nil {
				err = errors.New("未知启动事件失败")
			}
			return nil, err
		}
		ready, failed, changed = s.ready, s.readyFailed, s.readyChanged
		slot := s.preloadSlot
		observed := s.observedAppid
		appStarted := s.appStartSeen
		shouldRetryProbe := s.loginOK && s.appStartSeen && !s.cdpOK && s.websocket != ""
		m.mu.Unlock()
		var retryC <-chan time.Time
		var retryTimer *time.Timer
		if shouldRetryProbe {
			retryTimer = time.NewTimer(300 * time.Millisecond)
			retryC = retryTimer.C
		}
		select {
		case <-ready:
		case <-failed:
		case <-changed:
		case <-retryC:
		case <-ctx.Done():
			if retryTimer != nil {
				retryTimer.Stop()
			}
			reason := "watchdog"
			detail := ctx.Err().Error()
			if !appStarted && slot != "" {
				reason = "preload_only"
				detail = fmt.Sprintf("runtime 仅报告预加载槽位 %s，目标 %s 从未上报：%v", slot, s.appid, ctx.Err())
			} else if !appStarted && observed != "" {
				reason = "appid_other"
				detail = fmt.Sprintf("runtime 报告了非目标 appid %s，目标 %s 从未上报：%v", observed, s.appid, ctx.Err())
			}
			m.mu.Lock()
			m.failReady(s, reason, detail)
			err := s.readyErr
			m.mu.Unlock()
			if err == nil {
				err = &ReadyFailure{Reason: reason, Detail: detail, PreloadSlot: slot, ObservedAppid: observed}
			}
			return nil, err
		}
		if retryTimer != nil {
			retryTimer.Stop()
		}
	}
}

func (m *Manager) event(s *session, event string, payload map[string]any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if terminal(s) {
		return
	}
	noteEventLocked(s, event, payload)
	switch event {
	case "worker.started":
		s.started = true
		if pid := eventPID(payload); pid > 0 {
			noteHostPIDLocked(s, pid)
		}
		if pid := optionalPID(payload, "worker_pid"); pid > 0 {
			s.workerPID = pid
		}
		if s.state != "stopping" {
			s.state = "running"
		}
	case "login.confirmed":
		s.login = true
		s.loginOK = true
		s.message = ""
		m.notifyReadyLocked(s)
	case "miniapp.connected":
		if !s.hostConnected {
			s.hostConnected = true
			m.notifyReadyLocked(s)
		}
	case "host.applet_event":
		if payload["code"] == float64(0) {
			s.launched = true
		}
	case "miniapp.setup":
		// setupContext means the applet's devtools channel is live. Treat that
		// as debug-ready instead of waiting for an evaluate round-trip: in-app
		// jumps replace the applet (and its runtime) mid-session, and the old
		// "1+1 == 2" gate kept debug_connected false for those sessions even
		// though the channel worked. probe is kept only to refine the appid.
		s.setupSeen = true
		s.debug = true
		m.signalReady(s)
		m.notifyReadyLocked(s)
		if m.OnSetupSession != nil || m.OnSetup != nil {
			appid := s.activeAppid
			if appid == "" {
				appid = s.appid
			}
			sid := s.id
			setupCtx := s.ctx
			if setupCtx == nil {
				setupCtx = context.Background()
			}
			if cb := m.OnSetupSession; cb != nil {
				go cb(setupCtx, sid, appid)
			} else if cb := m.OnSetup; cb != nil {
				go cb(setupCtx, appid)
			}
		}
		if !s.probing {
			s.probing = true
			go m.probe(s)
		}
	case "miniapp.disconnected":
		// The upstream target is gone; a successful earlier evaluate probe or
		// setup frame is no longer proof of a live debugging connection.
		s.disconnectGen++
		s.setupSeen = false
		s.debug = false
		s.cdpOK = false
		m.notifyReadyLocked(s)
	case "process.seen":
		pid := eventPID(payload)
		if pid > 0 {
			noteHostPIDLocked(s, pid)
			seen := false
			for _, existing := range s.pids {
				if existing == pid {
					seen = true
					break
				}
			}
			if !seen {
				s.pids = append(s.pids, pid)
			}
		}
	case "cleanup.verified":
		s.cleanup = true
		s.cleanupState = "verified"
		m.signalCleanup(s)
	case "cleanup.failed":
		s.cleanup = false
		s.cleanupState = "failed"
		if s.message == "" {
			s.message = "原生进程清理核验失败，详见 observation/events.jsonl"
		}
		m.signalCleanup(s)
	case "host.stdout":
		line, _ := payload["line"].(string)
		if strings.Contains(line, "auth_state=manual_login_required") {
			m.requestManualLoginBufferLocked(s)
		}
		// Official login flow can succeed through AutoLogin without ever
		// producing ilink.ThirdAppLogin.result. Accept the typed host callback
		// and the post-AutoLogin GetUserInfo result as authoritative login state.
		if strings.Contains(line, "[authcb] Login") && strings.Contains(line, "error=0") ||
			strings.Contains(line, "[authcb] GetUserInfo status=0") ||
			(strings.Contains(line, "[login] GetUserInfo(after AutoLogin") && strings.Contains(line, "recovered=1")) {
			if !s.loginOK {
				s.loginOK = true
				s.login = true
				s.message = ""
				m.notifyReadyLocked(s)
			}
		}
	case "script":
		// Frida payloads arrive wrapped as {"event":"script","payload":{"event":...}};
		// the runtime's login verdict lives in the inner event, not the top level.
		// ilink.ThirdAppLogin with logged_in=0 is the normal pre-login state and
		// must not set an error. A .result with any non-zero code is a failure;
		// -10 is reported as login_required instead of being swallowed.
		if inner, ok := payload["event"].(string); ok {
			switch inner {
			case "ilink.ThirdAppLogin.result":
				if code, ok := payload["error_code"].(float64); ok {
					s.lastLoginCode = int(code)
					if code == 0 {
						s.loginOK = true
						s.login = true
						s.message = ""
						m.notifyReadyLocked(s)
					} else {
						s.attemptErrorCode = int(code)
						if int(code) == -10 {
							s.message = "登录票据无效或需要重新扫码（error_code=-10）；请重新扫码或检查账号授权"
							m.failReady(s, "login_required", s.message)
						} else {
							s.message = fmt.Sprintf("账号登录失败（error_code=%v）", int(code))
							m.failReady(s, "login_failed", s.message)
						}
					}
				}
			case "host.EnsureConnected.timeout":
				m.failReady(s, "host_timeout", inner)
			case "host.Reset":
				if m.noteResetLocked(s) {
					m.failReady(s, "repeated_reset", fmt.Sprintf("count=%d", s.resetCount))
				}
			case "host.ReLaunch", "host.InitCore", "host.ReBind", "host.LaunchAndBind":
				noteHostRebuildLocked(s, inner, payload)
				m.notifyReadyLocked(s)
			case "devtools.Start", "devtools.SetupContext", "runtime.Construct", "runtime.ReusePreload":
				// The observer reads the runtime's appid straight out of memory
				// (runtimeInfo). An in-app jump to a mini program that is not in
				// the app store shows up here as a new appid while the session
				// stays alive — that is the only reliable signal we have for it.
				if id, ok := payload["appid"].(string); ok {
					m.noteStartEvent(s, id)
					if validAppid(id) && s.activeAppid != id {
						s.activeAppid = id
						if m.Logf != nil {
							m.Logf("会话 %s 当前小程序切换为 %s", s.id, id)
						}
					}
				}
			}
		}
	case "host.EnsureConnected.timeout":
		m.failReady(s, "host_timeout", event)
	case "host.Reset":
		if m.noteResetLocked(s) {
			m.failReady(s, "repeated_reset", fmt.Sprintf("count=%d", s.resetCount))
		}
	case "host.ReLaunch", "host.InitCore", "host.ReBind", "host.LaunchAndBind":
		noteHostRebuildLocked(s, event, payload)
		m.notifyReadyLocked(s)
	case "script.error", "host.spawn_error", "host.job_error", "session.attach_error", "script.create_error", "script.load_error":
		s.message = "原生观测或宿主启动失败: " + event
		m.failReady(s, "observer_failed", s.message)
	}
}

// appidExpr asks the applet for its own appid. It is only a fallback: the
// observer already reports the appid from runtime memory, which works even when
// this expression is unavailable (e.g. games with a restricted globals surface).
const appidExpr = `(function(){try{if(typeof wx!=='undefined'&&wx.getAccountInfoSync){var a=wx.getAccountInfoSync();if(a&&a.miniProgram&&a.miniProgram.appId)return a.miniProgram.appId}}catch(e){}try{if(typeof __wxConfig!=='undefined'&&__wxConfig.appId)return __wxConfig.appId}catch(e){}return ''})()`

func (m *Manager) probe(s *session) {
	defer func() {
		m.mu.Lock()
		s.probing = false
		m.mu.Unlock()
	}()
	m.mu.Lock()
	address, ctx := s.websocket, s.ctx
	m.mu.Unlock()
	if ctx == nil {
		return
	}
	// Keep probing for the whole session. An in-app jump replaces the old page
	// target; debug_connected must be restored by the next successful evaluate
	// instead of staying false forever after miniapp.disconnected.
	for ctx.Err() == nil {
		m.mu.Lock()
		done := terminal(s)
		gen := s.disconnectGen
		m.mu.Unlock()
		if done {
			break
		}
		attempt, c := context.WithTimeout(ctx, 3*time.Second)
		conn, err := cdp.Dial(attempt, address)
		if err == nil {
			raw, e := conn.Send(attempt, "Runtime.evaluate", map[string]any{"expression": appidExpr, "returnByValue": true}, "")
			conn.Close()
			if e == nil {
				var r struct {
					Result struct {
						Value any `json:"value"`
					} `json:"result"`
				}
				if json.Unmarshal(raw, &r) == nil {
					if id, ok := r.Result.Value.(string); ok && validAppid(id) {
						m.mu.Lock()
						if !terminal(s) && s.disconnectGen == gen {
							if s.activeAppid != id {
								s.activeAppid = id
							}
							s.debug = true
							s.cdpOK = true
							m.notifyReadyLocked(s)
						}
						m.mu.Unlock()
					}
				}
			}
		}
		c()
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// startBridge owns the diagnostic log and the private-protocol bridge. Every
// callback is persisted before it reaches the state machine, so unhandled
// events remain available for post-mortem analysis.
func (m *Manager) startBridge(ctx context.Context, s *session) (*bridge.Server, *eventLog, error) {
	blog, err := newEventLog(filepath.Join(s.dir, "observation", "bridge.jsonl"))
	if err != nil {
		return nil, nil, err
	}
	targetAddr := s.targetAddr
	if targetAddr == "" {
		targetAddr = m.TargetAddress
	}
	cdpAddr := s.cdpAddr
	if cdpAddr == "" {
		cdpAddr = m.CDPAddress
	}
	b, err := bridge.Start(ctx, targetAddr, cdpAddr, func(e string, p map[string]any) {
		blog.Log(e, p)
		m.event(s, e, p)
	})
	if err != nil {
		blog.Close()
		return nil, nil, err
	}
	m.mu.Lock()
	s.websocket = "ws://" + b.CDPAddress()
	s.target = "ws://" + b.TargetAddress()
	s.targetPort = portFromAddress(b.TargetAddress())
	s.cdpPort = portFromAddress(b.CDPAddress())
	m.mu.Unlock()
	return b, blog, nil
}

func (m *Manager) run(ctx context.Context, s *session) {
	var runErr error
	defer func() {
		if s.cancel != nil {
			s.cancel()
		}
		// Wait for any lazy manual-login mint goroutine before deleting login.txt
		// so credentials cannot be written back to disk after teardown.
		s.mintWG.Wait()
		os.Remove(filepath.Join(s.dir, "inputs", "login.txt"))
		os.Remove(filepath.Join(s.dir, "attempt-2", "inputs", "login.txt"))
		m.mu.Lock()
		defer m.mu.Unlock()
		// A ReadyFailure is the first, concrete reason. Keep it even when the
		// worker exits cleanly afterwards (runErr == nil) or a close was asked.
		hasReadyFailure := s.readyErr != nil || channelClosed(s.readyFailed)
		if hasReadyFailure && s.state != "error" {
			s.state = "error"
			if s.message == "" {
				if s.readyErr != nil {
					s.message = s.readyErr.Error()
				} else {
					s.message = failureReason(s, runErr)
				}
			}
		} else if s.state == "stopping" {
			s.state = "closed"
		} else if s.state != "error" && runErr != nil {
			s.state = "error"
			if s.message == "" {
				s.message = runErr.Error()
			}
		} else if s.state != "error" {
			s.state = "closed"
		}
		// Persist terminal failures so the reason survives process restarts and
		// in-memory history eviction. Early mint failures happen before the
		// bridge/worker start, so observation/bridge.jsonl and events.jsonl do
		// not exist in that case — this file is the only post-mortem evidence.
		if s.state == "error" {
			m.recordFailure(s, runErr)
			if !channelClosed(s.ready) {
				m.failReady(s, "session_error", failureReason(s, runErr))
			}
			if m.Logf != nil {
				m.Logf("会话 %s (%s) 启动失败：%s", s.id, s.appid, failureReason(s, runErr))
			}
		}
		close(s.done)
	}()
	for attempt := 0; attempt < 2; attempt++ {
		m.mu.Lock()
		s.attemptErrorCode = 0
		if attempt > 0 {
			s.state = "starting"
			s.message = ""
		}
		m.mu.Unlock()
		retry, err := m.attempt(ctx, s, attempt+1, attempt == 1)
		runErr = err
		if !retry || ctx.Err() != nil {
			return
		}
		if attempt == 0 {
			if err := m.refreshTicket(ctx); err != nil {
				m.mu.Lock()
				s.state = "starting"
				s.message = "票据刷新失败：" + err.Error()
				m.mu.Unlock()
				return
			}
			m.mu.Lock()
			s.state = "starting"
			s.message = fmt.Sprintf("账号登录失败（error_code=%v），正在刷新账号票据后重试", s.attemptErrorCode)
			m.mu.Unlock()
		}
	}
	// Both attempts hit the runtime's ticket rejection (or the second mint
	// failed while cooling down): the final error must say so.
	m.mu.Lock()
	if s.state != "error" && !strings.Contains(s.message, "仍失败") {
		s.message += "；重试后仍失败，请稍后重试或重新扫码"
	}
	m.mu.Unlock()
}

// refreshTicket asks the login service to renew the selected account ticket.
// It is only called after a -10 rejection, never on normal launches.
func (m *Manager) refreshTicket(ctx context.Context) error {
	if m.Account == nil {
		return errors.New("缺少账号客户端")
	}
	values, err := m.Config.Read()
	if err != nil {
		return err
	}
	ref := config.String(values, "selected_account")
	if ref == "" {
		return errors.New("未选择账号")
	}
	result, err := m.Account.Request(ctx, "/accounts/refresh", "POST", map[string]any{"ref": ref})
	if err != nil {
		return err
	}
	state, ok := result.(map[string]any)
	if !ok || state["status"] != "alive" {
		return errors.New("账号刷新未确认有效，不能使用旧票据重试")
	}
	return nil
}

// attemptPaths gives every retry its own inputs/gate/worker config. Reusing
// the first attempt's directory made the worker fail its preflight, so the
// "retry" never actually started a second runtime.
type attemptPaths struct {
	dir          string
	inputs       string
	gate         string
	workerConfig string
}

func pathsForAttempt(root string, number int) attemptPaths {
	dir := root
	if number > 1 {
		dir = filepath.Join(root, fmt.Sprintf("attempt-%d", number))
	}
	return attemptPaths{
		dir:          dir,
		inputs:       filepath.Join(dir, "inputs"),
		gate:         filepath.Join(dir, "go"),
		workerConfig: filepath.Join(dir, "worker.json"),
	}
}

// attempt runs one mint/bridge/worker cycle. A runtime -10 rejection is
// reported as retryable so run() can refresh the ticket once and try again.
func (m *Manager) attempt(ctx context.Context, s *session, number int, freshTicket bool) (retry bool, runErr error) {
	paths := pathsForAttempt(s.dir, number)
	if err := os.MkdirAll(paths.dir, 0700); err != nil {
		return false, err
	}
	mintCtx, cancel := context.WithTimeout(ctx, 95*time.Second)
	mint := m.MintLaunch
	if mint == nil {
		cancel()
		return false, errors.New("缺少仅生成启动参数的启动器")
	}
	_, runErr = mint(mintCtx, s.appid, s.entry, paths.inputs)
	cancel()
	if runErr != nil {
		return false, runErr
	}
	if ctx.Err() != nil {
		return false, runErr
	}
	m.mu.Lock()
	s.inputsDir = paths.inputs
	s.manualMintStarted = false
	m.mu.Unlock()
	bridgeCtx, bridgeCancel := context.WithCancel(ctx)
	defer bridgeCancel()
	b, blog, err := m.startBridge(bridgeCtx, s)
	if err != nil {
		// Another process may have grabbed the probed port while mint() ran;
		// re-allocate a fresh pair once before giving up.
		m.mu.Lock()
		reallocated := false
		if tAddr, tPort, tErr := m.allocateBridgeAddressLocked(m.TargetAddress, true); tErr == nil {
			if cAddr, cPort, cErr := m.allocateBridgeAddressLocked(m.CDPAddress, false); cErr == nil {
				s.targetAddr, s.targetPort = tAddr, tPort
				s.cdpAddr, s.cdpPort = cAddr, cPort
				reallocated = true
			}
		}
		m.mu.Unlock()
		if reallocated {
			b, blog, err = m.startBridge(bridgeCtx, s)
		}
	}
	if err != nil {
		return false, fmt.Errorf("无法启动原生调试桥: %w", err)
	}
	defer blog.Close()
	defer b.Close()
	profileDir := s.profileDir
	if profileDir == "" {
		profileDir = m.Paths.Profile
	}
	if err := os.MkdirAll(profileDir, 0700); err != nil {
		return false, err
	}
	m.mu.Lock()
	hideWindow := s.hide
	targetPort := s.targetPort
	m.mu.Unlock()
	cfg := map[string]any{"appid": s.appid, "session_id": s.id, "host": m.Host, "runtime": m.Paths.Runtime, "data_root": profileDir, "input_dir": paths.inputs, "out": filepath.Join(s.dir, "observation"), "stop_file": filepath.Join(s.dir, "stop"), "gate_file": paths.gate, "close_appid_file": filepath.Join(os.TempDir(), "wmpf-close-bridge-"+s.id+".txt"), "seconds": s.seconds, "target_port": targetPort, "hide_window": hideWindow, "fixture": m.fixture}
	cfgPath := paths.workerConfig
	if runErr = app.WriteJSON(cfgPath, cfg); runErr != nil {
		return false, runErr
	}
	cmd := exec.Command(m.Worker, "--config", cfgPath)
	cmd.Dir = filepath.Dir(m.Worker)
	// Use an explicit os.Pipe instead of cmd.StdoutPipe so process.Start's
	// concurrent cmd.Wait goroutine never closes the reader before the scanner
	// drains final events such as cleanup.verified.
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return false, err
	}
	cmd.Stdout = stdoutW
	owned, err := process.Start(cmd)
	_ = stdoutW.Close()
	if err != nil {
		_ = stdoutR.Close()
		return false, errors.New("原生观测 worker 无法启动")
	}
	defer func() {
		closeCtx, close := context.WithTimeout(context.Background(), 4*time.Second)
		defer close()
		owned.Stop(closeCtx)
	}()
	scanned := make(chan struct{})
	go func() {
		defer close(scanned)
		defer stdoutR.Close()
		scanner := bufio.NewScanner(stdoutR)
		scanner.Buffer(make([]byte, 4096), 2<<20)
		for scanner.Scan() {
			var r struct {
				Event   string         `json:"event"`
				PID     int            `json:"pid"`
				Payload map[string]any `json:"payload"`
			}
			if json.Unmarshal(scanner.Bytes(), &r) == nil {
				if r.PID > 0 {
					if r.Payload == nil {
						r.Payload = map[string]any{}
					}
					r.Payload["pid"] = r.PID
				}
				m.event(s, r.Event, r.Payload)
			}
		}
		if serr := scanner.Err(); serr != nil {
			m.logFailure("会话 %s worker 输出读取异常: %v", s.id, serr)
		}
	}()
	if runErr = os.WriteFile(paths.gate, nil, 0600); runErr != nil {
		return false, runErr
	}
	timeout, stopTimeout := sessionTimeoutChannel(s.seconds)
	defer stopTimeout()
	select {
	case <-owned.Done():
		runErr = owned.Err()
	case <-ctx.Done():
		os.WriteFile(filepath.Join(s.dir, "stop"), nil, 0600)
		// Wait for the worker's explicit cleanup verdict instead of a fixed
		// 2s grace: native cleanup allows 3s and writes its verdict last.
		select {
		case <-owned.Done():
		case <-s.cleanupDone:
			select {
			case <-owned.Done():
			case <-time.After(time.Second):
			}
		case <-time.After(4 * time.Second):
		}
	case <-timeout:
		// Session duration reached: ask the worker to finish its own cleanup
		// instead of marking a normally expiring session as an error.
		os.WriteFile(filepath.Join(s.dir, "stop"), nil, 0600)
		select {
		case <-owned.Done():
		case <-s.cleanupDone:
			select {
			case <-owned.Done():
			case <-time.After(time.Second):
			}
		case <-time.After(4 * time.Second):
		}
	}
	stopCtx, stop := context.WithTimeout(context.Background(), 4*time.Second)
	err = owned.Stop(stopCtx)
	stop()
	if err != nil {
		runErr = fmt.Errorf("原生进程清理超时: %w", err)
	}
	select {
	case <-scanned:
	case <-time.After(2 * time.Second):
	}
	m.mu.Lock()
	code := s.attemptErrorCode
	m.mu.Unlock()
	retry = ticketRejected(code)
	return retry, runErr
}

// ticketRejected is retained as a diagnostic hook. Runtime ticket rejection is
// no longer a blind refresh signal: the host now reports manual_login_required
// and the manager mints a fresh buffer only for that explicit state.
func ticketRejected(code int) bool {
	return false
}

// SetWindowHidden updates the recorded effective visibility state of a session
// after runtime-level show/hide toggling or post-two-hop target reveal.
func (m *Manager) SetWindowHidden(id string, hidden bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.rows[id]
	if s == nil {
		return false
	}
	s.hide = hidden
	return true
}

// CloseSession's ok=true means the close flow finished. It is NOT a claim that
// native cleanup was verified; see cleanup_verified and cleanup_state.
func (m *Manager) CloseSession(ctx context.Context, id string) (any, error) {
	m.mu.Lock()
	s := m.rows[id]
	if s == nil {
		m.mu.Unlock()
		return map[string]any{"ok": false, "session_id": id, "state": "unknown", "reason": "找不到此会话"}, nil
	}
	if !terminal(s) {
		s.state = "stopping"
	}
	if s.cancel != nil {
		s.cancel()
	}
	done := s.done
	m.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.public(s)
	out["ok"] = true
	return out, nil
}

// closeBudget must cover the worst case inside run(): waiting for the cleanup
// verdict (4s), owned.Stop (4s) and the scanner drain (2s), plus margin.
const closeBudget = 12 * time.Second

func (m *Manager) Close() {
	m.mu.Lock()
	m.closing = true
	rows := []*session{}
	for _, s := range m.rows {
		if holdsResources(s) {
			if !terminal(s) {
				s.state = "stopping"
			}
			if s.cancel != nil {
				s.cancel()
			}
			if s.done != nil {
				rows = append(rows, s)
			}
		}
	}
	hosts := []*sharedHost{}
	for _, h := range m.hosts {
		if h != nil && !h.terminated {
			h.stopping = true
			if h.cancel != nil {
				h.cancel()
			}
			hosts = append(hosts, h)
		}
	}
	m.mu.Unlock()
	for _, h := range hosts {
		h.requestShutdown()
	}
	ctx, cancel := context.WithTimeout(context.Background(), closeBudget)
	defer cancel()
	for _, s := range rows {
		select {
		case <-s.done:
		case <-ctx.Done():
			return
		}
	}
	for _, h := range hosts {
		if h.done == nil {
			continue
		}
		select {
		case <-h.done:
		case <-ctx.Done():
			return
		}
	}
}

// failureReason builds the full, human-readable reason from the session state
// and the terminal error. Callers must hold m.mu (the session fields are read
// directly). It never includes cookies, tickets or CDP payloads.
func failureReason(s *session, runErr error) string {
	parts := []string{}
	if s.message != "" {
		parts = append(parts, s.message)
	}
	if runErr != nil {
		msg := runErr.Error()
		if len(parts) == 0 || !strings.Contains(parts[0], msg) {
			parts = append(parts, msg)
		}
	}
	if len(parts) == 0 {
		return "未知原因"
	}
	return strings.Join(parts, "；")
}

// recordFailure writes observation/failure.json for a terminal error session.
// Callers must hold m.mu. Failures here are best-effort and never change the
// session state — the reason is still exposed via Sessions() and Logf. Every
// write failure is reported through Logf instead of being swallowed.
func (m *Manager) recordFailure(s *session, runErr error) {
	if s == nil || s.dir == "" {
		return
	}
	dir := filepath.Join(s.dir, "observation")
	if err := os.MkdirAll(dir, 0700); err != nil {
		m.logFailure("会话 %s 失败记录目录创建失败: %v", s.id, err)
		return
	}
	reason := failureReason(s, runErr)
	phase := failurePhase(s)
	if failure, ok := s.readyErr.(*ReadyFailure); ok && failure != nil {
		reason = failure.Error()
		phase = failure.Phase
	}
	row := map[string]any{
		"event": "session.failed", "session_id": s.id, "appid": s.appid,
		"state": s.state, "reason": reason,
		"failure_reason":     s.readyFailReason,
		"phase":              phase,
		"reset_count":        s.resetCount,
		"recent_reset_count": s.recentResetCount,
		"host_pid":           s.hostPID,
		"initial_host_pid":   s.initialHostPID,
		"worker_pid":         s.workerPID,
		"last_events":        append([]string(nil), s.recentEvents...),
		"host_rebind_seen":   s.hostRebindSeen,
		"login_confirmed":    s.login, "launch_confirmed": s.launched,
		"debug_connected": s.debug, "worker_started": s.started,
		"preload_slot": s.preloadSlot, "observed_appid": s.observedAppid,
		"cleanup_state": s.cleanupState, "failed_at": time.Now().Format(time.RFC3339),
	}
	data, err := json.MarshalIndent(row, "", "  ")
	if err != nil {
		m.logFailure("会话 %s 失败记录序列化失败: %v", s.id, err)
		return
	}
	final := filepath.Join(dir, "failure.json")
	tmp := final + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0600); err != nil {
		m.logFailure("会话 %s 失败记录临时文件写入失败: %v", s.id, err)
		return
	}
	if err := os.Rename(tmp, final); err != nil {
		os.Remove(tmp)
		m.logFailure("会话 %s 失败记录落盘失败: %v", s.id, err)
	}
}
