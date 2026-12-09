package hostruntime

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"wmpfworkbench/internal/app"
	"wmpfworkbench/internal/process"
)

// sharedHost owns one WMPF host process (wmpfhost_integrated.exe + WeChatAppEx)
// and one Frida observer (wmpf-observer.exe) for a single WeChat account.
// Multiple mini-program sessions on the same account share this host, avoiding
// duplicate ilink logins and same-account kicks while keeping each applet's
// CDP bridge, port route, and HWND window visibility strictly isolated.
type sharedHost struct {
	id               string
	accountKey       string
	dir              string
	cmdDir           string
	portRoutesFile   string
	windowPolicyFile string
	stopFile         string
	gateFile         string
	obsDir           string
	inputsDir        string

	profileSlot int
	profileDir  string
	releaseSlot func()
	releaseOnce sync.Once

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	loginReady           chan struct{}
	loginReadyOnce       sync.Once
	firstAppletReady     chan struct{}
	firstAppletReadyOnce sync.Once

	cleanup      bool
	cleanupState string
	cleanupDone  chan struct{}
	cleanupOnce  sync.Once
	screenshotSem chan struct{}

	started        bool
	login          bool
	loginOK        bool
	hostRebindSeen bool
	lastLoginCode  int
	workerPID      int
	hostPID        int
	initialHostPID int
	pids           []int
	resetTimes     []time.Time
	resetCount     int
	recentReset    int
	recentEvents   []string

	portRoutes   map[string]int
	windowPolicy map[string]string
	applets      map[string]*session
	byAppID      map[string]*session

	manualMintStarted bool
	mintWG            sync.WaitGroup

	cmdSeq       uint64
	shutdownOnce sync.Once
	stopping     bool
	terminated   bool
	termErr      error
	idleTimer    *time.Timer
	keptWarm     bool
}

func (h *sharedHost) cancelIdleTimerLocked() {
	if h == nil {
		return
	}
	if h.idleTimer != nil {
		h.idleTimer.Stop()
		h.idleTimer = nil
	}
	h.keptWarm = false
}

func (h *sharedHost) releaseSlotOnce() {
	if h == nil || h.releaseSlot == nil {
		return
	}
	h.releaseOnce.Do(h.releaseSlot)
}

func (h *sharedHost) signalLoginReady() {
	if h == nil || h.loginReady == nil {
		return
	}
	h.loginReadyOnce.Do(func() { close(h.loginReady) })
}

func (h *sharedHost) signalFirstAppletReady() {
	if h == nil || h.firstAppletReady == nil {
		return
	}
	h.firstAppletReadyOnce.Do(func() { close(h.firstAppletReady) })
}

func (h *sharedHost) signalCleanup() {
	if h == nil || h.cleanupDone == nil {
		return
	}
	h.cleanupOnce.Do(func() { close(h.cleanupDone) })
}

func (h *sharedHost) nextCmdSeqLocked() uint64 {
	h.cmdSeq++
	return h.cmdSeq
}

func (h *sharedHost) requestShutdown() {
	if h == nil {
		return
	}
	h.shutdownOnce.Do(func() {
		if h.cmdDir != "" {
			_ = writeHostCommand(h.cmdDir, 999999, "shutdown", "SHUTDOWN", "shutdown")
		}
		if h.stopFile != "" {
			_ = os.WriteFile(h.stopFile, nil, 0600)
		}
		if h.cancel != nil {
			h.cancel()
		}
	})
}

func policyValue(hidden bool) string {
	if hidden {
		return "hide"
	}
	return "show"
}

func atomicWriteFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	var renameErr error
	for i := 0; i < 5; i++ {
		if renameErr = os.Rename(tmpName, path); renameErr == nil {
			return nil
		}
		time.Sleep(15 * time.Millisecond)
	}
	os.Remove(tmpName)
	return renameErr
}

func writeHostCommand(cmdDir string, seq uint64, reqID string, lines ...string) error {
	if cmdDir == "" {
		return errors.New("宿主命令目录未配置")
	}
	if err := os.MkdirAll(cmdDir, 0700); err != nil {
		return err
	}
	name := fmt.Sprintf("%06d-%s.cmd", seq, reqID)
	body := strings.Join(lines, "\n") + "\n"
	return atomicWriteFile(filepath.Join(cmdDir, name), []byte(body))
}

func (h *sharedHost) writePortRoutesLocked() error {
	if h == nil || h.portRoutesFile == "" {
		return nil
	}
	payload := map[string]int{}
	for k, v := range h.portRoutes {
		if k != "" && v > 0 {
			payload[k] = v
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return atomicWriteFile(h.portRoutesFile, raw)
}

func (h *sharedHost) writeWindowPolicyLocked() error {
	if h == nil || h.windowPolicyFile == "" {
		return nil
	}
	keys := make([]string, 0, len(h.windowPolicy))
	for k := range h.windowPolicy {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("*=show\n")
	for _, k := range keys {
		v := h.windowPolicy[k]
		if k != "" && (v == "hide" || v == "show") {
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(v)
			b.WriteByte('\n')
		}
	}
	return atomicWriteFile(h.windowPolicyFile, []byte(b.String()))
}

func randomHexID() (string, error) {
	var key [8]byte
	if _, err := rand.Read(key[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(key[:]), nil
}

func (m *Manager) resolveAccountKey(ctx context.Context) string {
	if m.Account != nil {
		if key := strings.TrimSpace(m.Account.AccountKey(ctx)); key != "" {
			return key
		}
	}
	return "default"
}

func (m *Manager) launchShared(ctx context.Context, id, entry string, seconds int, hidden bool) (any, error) {
	accountKey := m.resolveAccountKey(ctx)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closing {
		return nil, errors.New("程序正在关闭")
	}
	if err := os.MkdirAll(m.Paths.Data, 0700); err != nil {
		return nil, err
	}
	if m.hosts == nil {
		m.hosts = map[string]*sharedHost{}
	}
	if m.rows == nil {
		m.rows = map[string]*session{}
	}

	h := m.hosts[accountKey]
	if h != nil && (h.stopping || h.terminated) {
		h = nil
	}
	if h != nil {
		h.cancelIdleTimerLocked()
		if existing := h.byAppID[id]; existing != nil && !terminal(existing) {
			return nil, fmt.Errorf("该账号下小程序 %s 已在运行中（session_id=%s），请直接复用该会话、传 reuse_if_running=true 或先关闭后再启动", id, existing.id)
		}
	}

	isFirst := h == nil
	if isFirst {
		slot, profileDir, release, err := m.allocateSlotLocked(ctx)
		if err != nil {
			return nil, err
		}
		hostID, err := randomHexID()
		if err != nil {
			release()
			return nil, err
		}
		hostDir := filepath.Join(m.Paths.Data, "desktop", "hosts", hostID)
		cmdDir := filepath.Join(hostDir, "commands")
		obsDir := filepath.Join(hostDir, "observation")
		if err := os.MkdirAll(cmdDir, 0700); err != nil {
			release()
			return nil, err
		}
		if err := os.MkdirAll(obsDir, 0700); err != nil {
			release()
			return nil, err
		}
		hostCtx, hostCancel := context.WithCancel(context.Background())
		h = &sharedHost{
			id:               hostID,
			accountKey:       accountKey,
			dir:              hostDir,
			cmdDir:           cmdDir,
			portRoutesFile:   filepath.Join(hostDir, "port-routes.json"),
			windowPolicyFile: filepath.Join(hostDir, "window-policy.txt"),
			stopFile:         filepath.Join(hostDir, "stop"),
			gateFile:         filepath.Join(hostDir, "go"),
			obsDir:           obsDir,
			profileSlot:      slot,
			profileDir:       profileDir,
			releaseSlot:      release,
			ctx:              hostCtx,
			cancel:           hostCancel,
			done:             make(chan struct{}),
			loginReady:       make(chan struct{}),
			firstAppletReady: make(chan struct{}),
			cleanupDone:      make(chan struct{}),
			screenshotSem:    make(chan struct{}, 1),
			portRoutes:       map[string]int{},
			windowPolicy:     map[string]string{},
			applets:          map[string]*session{},
			byAppID:          map[string]*session{},
		}
		m.hosts[accountKey] = h
	}

	targetAddr, targetPort, err := m.allocateBridgeAddressLocked(m.TargetAddress, true)
	if err != nil {
		if isFirst {
			delete(m.hosts, accountKey)
			h.terminated = true
			close(h.done)
			h.signalLoginReady()
			h.signalFirstAppletReady()
			h.releaseSlotOnce()
		}
		return nil, err
	}
	cdpAddr, cdpPort, err := m.allocateBridgeAddressLocked(m.CDPAddress, false)
	if err != nil {
		if isFirst {
			delete(m.hosts, accountKey)
			h.terminated = true
			close(h.done)
			h.signalLoginReady()
			h.signalFirstAppletReady()
			h.releaseSlotOnce()
		}
		return nil, err
	}
	ident, err := randomHexID()
	if err != nil {
		if isFirst {
			delete(m.hosts, accountKey)
			h.terminated = true
			close(h.done)
			h.signalLoginReady()
			h.signalFirstAppletReady()
			h.releaseSlotOnce()
		}
		return nil, err
	}
	dir := filepath.Join(m.Paths.Data, "desktop", "sessions", ident)
	if err := os.MkdirAll(filepath.Join(dir, "observation"), 0700); err != nil {
		if isFirst {
			delete(m.hosts, accountKey)
			h.terminated = true
			close(h.done)
			h.signalLoginReady()
			h.signalFirstAppletReady()
			h.releaseSlotOnce()
		}
		return nil, err
	}
	runCtx, stop := context.WithCancel(context.Background())
	s := &session{
		id:           ident,
		appid:        id,
		entry:        entry,
		seconds:      seconds,
		hide:         hidden,
		created:      time.Now(),
		dir:          dir,
		state:        "starting",
		targetAddr:   targetAddr,
		cdpAddr:      cdpAddr,
		targetPort:   targetPort,
		cdpPort:      cdpPort,
		profileSlot:  h.profileSlot,
		profileDir:   h.profileDir,
		ctx:          runCtx,
		cancel:       stop,
		done:         make(chan struct{}),
		cleanupDone:  make(chan struct{}),
		ready:        make(chan struct{}),
		readyFailed:  make(chan struct{}),
		readyChanged: make(chan struct{}, 1),
		host:         h,
		accountKey:   accountKey,
		routedAppIDs: []string{id},
	}
	if h.started {
		s.started = true
		s.state = "running"
		s.workerPID = h.workerPID
		s.hostPID = h.hostPID
		s.initialHostPID = h.initialHostPID
		s.pids = append([]int(nil), h.pids...)
	}
	if h.loginOK {
		s.login = true
		s.loginOK = true
	}

	h.applets[ident] = s
	h.byAppID[id] = s
	m.rows[ident] = s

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

	go m.runSharedSession(runCtx, h, s, isFirst)
	return m.public(s), nil
}

func (m *Manager) runSharedSession(ctx context.Context, h *sharedHost, s *session, isFirst bool) {
	var runErr error
	workerLaunched := false
	defer func() {
		if s.cancel != nil {
			s.cancel()
		}

		// If this was the first session and failed before spawning the host worker,
		// tear down the unstarted sharedHost immediately so waiting peer launches wake up.
		if isFirst && !workerLaunched {
			m.mu.Lock()
			h.stopping = true
			h.terminated = true
			h.cleanup = true
			h.cleanupState = "verified"
			if runErr != nil {
				h.termErr = runErr
			}
			if m.hosts[h.accountKey] == h {
				delete(m.hosts, h.accountKey)
			}
			m.mu.Unlock()
			h.signalLoginReady()
			h.signalFirstAppletReady()
			select {
			case <-h.done:
			default:
				close(h.done)
			}
			h.releaseSlotOnce()
		}

		var closeAppIDs []string
		var shutDownHost bool
		var hostCmdSeqs []uint64
		m.mu.Lock()
		ownedAppIDs := map[string]bool{}
		if s.appid != "" {
			ownedAppIDs[s.appid] = true
		}
		if s.activeAppid != "" {
			ownedAppIDs[s.activeAppid] = true
		}
		for _, aid := range s.routedAppIDs {
			if aid != "" {
				ownedAppIDs[aid] = true
			}
		}
		for aid := range ownedAppIDs {
			if h.byAppID[aid] == s {
				delete(h.byAppID, aid)
				delete(h.portRoutes, aid)
				delete(h.windowPolicy, aid)
				closeAppIDs = append(closeAppIDs, aid)
				hostCmdSeqs = append(hostCmdSeqs, h.nextCmdSeqLocked())
			}
		}
		delete(h.applets, s.id)
		_ = h.writePortRoutesLocked()
		_ = h.writeWindowPolicyLocked()
		if len(h.applets) == 0 && !h.terminated {
			if s.keepHostWarm && h.loginOK && !h.stopping {
				// Keep the authenticated shared host warm so the next launch
				// skips the ~30s host+WeChatAppEx+ilink bootstrap (~2.8s warm launch).
				// A safety idle timer guarantees the host auto-shuts down if unused.
				ttl := 5 * time.Minute
				h.cancelIdleTimerLocked()
				h.keptWarm = true
				targetHost := h
				h.idleTimer = time.AfterFunc(ttl, func() {
					m.mu.Lock()
					if !targetHost.terminated && !targetHost.stopping && len(targetHost.applets) == 0 {
						targetHost.stopping = true
						targetHost.keptWarm = false
						if m.hosts[targetHost.accountKey] == targetHost {
							delete(m.hosts, targetHost.accountKey)
						}
						m.mu.Unlock()
						targetHost.requestShutdown()
						return
					}
					m.mu.Unlock()
				})
			} else {
				h.cancelIdleTimerLocked()
				h.stopping = true
				if m.hosts[h.accountKey] == h {
					delete(m.hosts, h.accountKey)
				}
				shutDownHost = true
			}
		}
		hostAlive := !h.terminated && !h.stopping
		m.mu.Unlock()

		if shutDownHost {
			h.requestShutdown()
			waitCtx, waitCancel := context.WithTimeout(context.Background(), closeBudget)
			select {
			case <-h.done:
			case <-waitCtx.Done():
			}
			waitCancel()
			m.mu.Lock()
			s.cleanup = h.cleanup
			s.cleanupState = h.cleanupState
			m.signalCleanup(s)
			m.mu.Unlock()
		} else if hostAlive {
			sort.Strings(closeAppIDs)
			for i, aid := range closeAppIDs {
				reqID := fmt.Sprintf("close-%s-%d", s.id[:min(8, len(s.id))], i)
				_ = writeHostCommand(h.cmdDir, hostCmdSeqs[i], reqID, "CLOSE", reqID, aid)
			}
			m.mu.Lock()
			if s.cleanupState == "" {
				s.cleanup = true
				s.cleanupState = "verified"
			}
			m.signalCleanup(s)
			m.mu.Unlock()
		}

		m.mu.Lock()
		defer m.mu.Unlock()
		if s.cleanupState == "" && !s.started && s.workerPID == 0 && len(s.pids) == 0 {
			s.cleanup = true
			s.cleanupState = "verified"
			m.signalCleanup(s)
		}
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

	paths := pathsForAttempt(s.dir, 1)
	if err := os.MkdirAll(paths.dir, 0700); err != nil {
		runErr = err
		return
	}
	mint := m.MintLaunch
	if mint == nil {
		runErr = errors.New("缺少仅生成启动参数的启动器")
		return
	}
	mintCtx, mintCancel := context.WithTimeout(ctx, 95*time.Second)
	_, runErr = mint(mintCtx, s.appid, s.entry, paths.inputs)
	mintCancel()
	if runErr != nil || ctx.Err() != nil {
		return
	}

	bridgeCtx, bridgeCancel := context.WithCancel(ctx)
	defer bridgeCancel()
	b, blog, err := m.startBridge(bridgeCtx, s)
	if err != nil {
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
		runErr = fmt.Errorf("无法启动原生调试桥: %w", err)
		return
	}
	defer blog.Close()
	defer b.Close()

	m.mu.Lock()
	s.inputsDir = paths.inputs
	h.portRoutes[s.appid] = s.targetPort
	h.windowPolicy[s.appid] = policyValue(s.hide)
	if err := h.writePortRoutesLocked(); err != nil {
		m.mu.Unlock()
		runErr = err
		return
	}
	if err := h.writeWindowPolicyLocked(); err != nil {
		m.mu.Unlock()
		runErr = err
		return
	}
	if isFirst {
		h.inputsDir = paths.inputs
	}
	m.mu.Unlock()

	if isFirst {
		workerLaunched = true
		if m.sharedWorkerFn != nil {
			go m.sharedWorkerFn(h, s, paths.inputs)
		} else {
			go m.runSharedHostWorker(h, s, paths.inputs)
		}
	} else {
		// Wait until the shared host finishes both initial ilink login AND its
		// first applet launch (code=0 / devtools setup) before dispatching a
		// concurrent LAUNCH via cmd_dir, preventing simultaneous cold ilink
		// LaunchApplet contention (code=106/200) while keeping warm launches instant.
		select {
		case <-h.firstAppletReady:
		case <-h.done:
			m.mu.Lock()
			err := h.termErr
			m.mu.Unlock()
			if err != nil {
				runErr = err
			} else {
				runErr = errors.New("共享宿主在登录完成前已退出")
			}
			return
		case <-ctx.Done():
			return
		}
		m.mu.Lock()
		if h.terminated || h.stopping {
			err := h.termErr
			m.mu.Unlock()
			if err != nil {
				runErr = err
			} else {
				runErr = errors.New("共享宿主已停止")
			}
			return
		}
		seq := h.nextCmdSeqLocked()
		m.mu.Unlock()
		reqID := fmt.Sprintf("launch-%s", s.id[:min(8, len(s.id))])
		cfgPath := filepath.Join(paths.inputs, "launch.bin")
		if err := writeHostCommand(h.cmdDir, seq, reqID, "LAUNCH", reqID, s.appid, cfgPath); err != nil {
			runErr = fmt.Errorf("无法向共享宿主下发启动指令: %w", err)
			return
		}
	}

	timeout, stopTimeout := sessionTimeoutChannel(s.seconds)
	defer stopTimeout()
	select {
	case <-ctx.Done():
		return
	case <-timeout:
		m.mu.Lock()
		if !terminal(s) {
			s.state = "stopping"
		}
		m.mu.Unlock()
		return
	case <-h.done:
		m.mu.Lock()
		err := h.termErr
		stopping := s.state == "stopping"
		m.mu.Unlock()
		if !stopping {
			if err != nil {
				runErr = err
			} else {
				runErr = errors.New("共享宿主进程已退出")
			}
		}
		return
	}
}

func (m *Manager) runSharedHostWorker(h *sharedHost, firstSession *session, firstInputsDir string) {
	var hostErr error
	defer func() {
		h.mintWG.Wait()
		if h.inputsDir != "" {
			_ = os.Remove(filepath.Join(h.inputsDir, "login.txt"))
		}
		m.mu.Lock()
		h.terminated = true
		if hostErr != nil && h.termErr == nil {
			h.termErr = hostErr
		}
		if m.hosts[h.accountKey] == h {
			delete(m.hosts, h.accountKey)
		}
		for _, s := range h.applets {
			if !terminal(s) && s.state != "stopping" {
				msg := "共享宿主进程意外退出"
				if h.termErr != nil {
					msg = h.termErr.Error()
				}
				m.failReady(s, "host_exited", msg)
			}
		}
		m.mu.Unlock()
		h.signalLoginReady()
		h.signalFirstAppletReady()
		h.signalCleanup()
		close(h.done)
		h.releaseSlotOnce()
	}()

	profileDir := h.profileDir
	if profileDir == "" {
		profileDir = m.Paths.Profile
	}
	if err := os.MkdirAll(profileDir, 0700); err != nil {
		hostErr = err
		return
	}
	m.mu.Lock()
	firstPort := firstSession.targetPort
	firstAppID := firstSession.appid
	m.mu.Unlock()

	// Shared host worker always runs with seconds=0 (per-applet timers are
	// enforced individually in runSharedSession) and per-appid window_policy_file.
	cfg := map[string]any{
		"appid":              firstAppID,
		"session_id":         h.id,
		"host":               m.Host,
		"runtime":            m.Paths.Runtime,
		"data_root":          profileDir,
		"input_dir":          firstInputsDir,
		"out":                h.obsDir,
		"stop_file":          h.stopFile,
		"gate_file":          h.gateFile,
		"close_appid_file":   filepath.Join(os.TempDir(), "wmpf-close-bridge-"+h.id+".txt"),
		"cmd_dir":            h.cmdDir,
		"port_routes_file":   h.portRoutesFile,
		"window_policy_file": h.windowPolicyFile,
		"seconds":            0,
		"target_port":        firstPort,
		"hide_window":        false,
		"fixture":            m.fixture,
	}
	cfgPath := filepath.Join(h.dir, "worker.json")
	if err := app.WriteJSON(cfgPath, cfg); err != nil {
		hostErr = err
		return
	}
	cmd := exec.Command(m.Worker, "--config", cfgPath)
	cmd.Dir = filepath.Dir(m.Worker)
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		hostErr = err
		return
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &cappedWriter{buf: &stderrBuf, max: 16 << 10}
	cmd.Stdout = stdoutW
	owned, err := process.Start(cmd)
	_ = stdoutW.Close()
	if err != nil {
		_ = stdoutR.Close()
		hostErr = errors.New("原生观测 worker 无法启动")
		return
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		owned.Stop(closeCtx)
	}()

	var rawOutBuf bytes.Buffer
	rawOutW := &cappedWriter{buf: &rawOutBuf, max: 4 << 10}
	scanned := make(chan struct{})
	go func() {
		defer close(scanned)
		defer stdoutR.Close()
		scanner := bufio.NewScanner(stdoutR)
		scanner.Buffer(make([]byte, 4096), 2<<20)
		for scanner.Scan() {
			line := scanner.Bytes()
			var r struct {
				Event   string         `json:"event"`
				PID     int            `json:"pid"`
				Payload map[string]any `json:"payload"`
			}
			if json.Unmarshal(line, &r) == nil {
				if r.PID > 0 {
					if r.Payload == nil {
						r.Payload = map[string]any{}
					}
					r.Payload["pid"] = r.PID
				}
				m.hostEvent(h, r.Event, r.Payload)
			} else if len(bytes.TrimSpace(line)) > 0 {
				_, _ = rawOutW.Write(line)
				_, _ = rawOutW.Write([]byte{'\n'})
			}
		}
		if serr := scanner.Err(); serr != nil {
			m.logFailure("共享宿主 %s worker 输出读取异常: %v", h.id, serr)
		}
	}()

	if err := os.WriteFile(h.gateFile, nil, 0600); err != nil {
		hostErr = err
		return
	}

	select {
	case <-owned.Done():
		hostErr = owned.Err()
		<-scanned
		stderrText := strings.TrimSpace(stderrBuf.String())
		rawOutText := strings.TrimSpace(rawOutBuf.String())
		if stderrText != "" {
			_ = os.WriteFile(filepath.Join(h.obsDir, "worker-stderr.log"), []byte(stderrText+"\n"), 0600)
		}
		if hostErr != nil {
			hostErr = diagnoseWorkerExit(hostErr, stderrText, rawOutText, h.obsDir)
		}
	case <-h.ctx.Done():
		_ = os.WriteFile(h.stopFile, nil, 0600)
		select {
		case <-owned.Done():
		case <-h.cleanupDone:
			select {
			case <-owned.Done():
			case <-time.After(time.Second):
			}
		case <-time.After(4 * time.Second):
		}
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	err = owned.Stop(stopCtx)
	cancel()
	if err != nil {
		hostErr = fmt.Errorf("原生进程清理超时: %w", err)
	}
	select {
	case <-scanned:
	case <-time.After(2 * time.Second):
	}
}

func (m *Manager) resolveHostAppletLocked(h *sharedHost, appid string) *session {
	if h == nil {
		return nil
	}
	if appid != "" {
		if s := h.byAppID[appid]; s != nil && !terminal(s) {
			return s
		}
		for _, s := range h.applets {
			if !terminal(s) && (s.appid == appid || s.activeAppid == appid) {
				return s
			}
		}
	}
	var single *session
	count := 0
	for _, s := range h.applets {
		if !terminal(s) {
			single = s
			count++
		}
	}
	if count == 1 {
		return single
	}
	return nil
}

func (m *Manager) failHostAppletsLocked(h *sharedHost, reason, detail string) {
	if h == nil {
		return
	}
	if h.termErr == nil && detail != "" {
		h.termErr = errors.New(detail)
	}
	for _, s := range h.applets {
		if !terminal(s) {
			if detail != "" && s.message == "" {
				s.message = detail
			}
			m.failReady(s, reason, detail)
		}
	}
}

func (m *Manager) noteHostResetLocked(h *sharedHost) bool {
	if h == nil {
		return false
	}
	now := time.Now()
	h.resetTimes = append(h.resetTimes, now)
	cutoff := now.Add(-30 * time.Second)
	kept := h.resetTimes[:0]
	for _, at := range h.resetTimes {
		if at.After(cutoff) {
			kept = append(kept, at)
		}
	}
	h.resetTimes = kept
	h.resetCount = len(h.resetTimes)
	recent := 0
	recentCutoff := now.Add(-10 * time.Second)
	for _, at := range h.resetTimes {
		if at.After(recentCutoff) {
			recent++
		}
	}
	h.recentReset = recent
	progress := h.loginOK || h.hostRebindSeen
	for _, s := range h.applets {
		if s.hostConnected || s.appStartSeen || s.setupSeen || s.cdpOK {
			progress = true
		}
		s.resetCount = h.resetCount
		s.recentResetCount = h.recentReset
	}
	return (!progress && recent >= 3) || len(h.resetTimes) >= 5
}

func (m *Manager) requestHostManualLoginBufferLocked(h *sharedHost) {
	if h == nil || h.manualMintStarted || h.inputsDir == "" || h.stopping || h.terminated {
		return
	}
	if m.MintLoginBuffer == nil {
		m.failHostAppletsLocked(h, "manual_login_failed", "缺少按需 mint 登录票据的启动器")
		return
	}
	h.manualMintStarted = true
	dir := h.inputsDir
	parentCtx := h.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	h.mintWG.Add(1)
	go func() {
		defer h.mintWG.Done()
		ctx, cancel := context.WithTimeout(parentCtx, 95*time.Second)
		defer cancel()
		if err := m.MintLoginBuffer(ctx, dir, true); err != nil {
			m.mu.Lock()
			m.failHostAppletsLocked(h, "manual_login_failed", "按需登录票据获取失败："+err.Error())
			m.mu.Unlock()
			h.requestShutdown()
			return
		}
	}()
}

func (m *Manager) hostEvent(h *sharedHost, event string, payload map[string]any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if h == nil {
		return
	}
	label := event
	if inner, ok := payload["event"].(string); ok && inner != "" {
		label = event + ":" + inner
	}
	h.recentEvents = append(h.recentEvents, label)
	if len(h.recentEvents) > 5 {
		h.recentEvents = append([]string(nil), h.recentEvents[len(h.recentEvents)-5:]...)
	}

	markLoginOK := func() {
		h.login = true
		h.loginOK = true
		h.signalLoginReady()
		for _, s := range h.applets {
			if !terminal(s) {
				s.login = true
				s.loginOK = true
				s.message = ""
				m.signalReady(s)
				m.notifyReadyLocked(s)
			}
		}
	}

	switch event {
	case "worker.started":
		h.started = true
		if pid := eventPID(payload); pid > 0 {
			if h.initialHostPID == 0 {
				h.initialHostPID = pid
			}
			h.hostPID = pid
		}
		if pid := optionalPID(payload, "worker_pid"); pid > 0 {
			h.workerPID = pid
		}
		for _, s := range h.applets {
			if !terminal(s) {
				noteEventLocked(s, event, payload)
				s.started = true
				if h.hostPID > 0 {
					noteHostPIDLocked(s, h.hostPID)
				}
				if h.workerPID > 0 {
					s.workerPID = h.workerPID
				}
				if s.state != "stopping" {
					s.state = "running"
				}
			}
		}
	case "login.confirmed":
		markLoginOK()
	case "host.applet_event":
		appid, _ := payload["appid"].(string)
		if s := m.resolveHostAppletLocked(h, appid); s != nil {
			noteEventLocked(s, event, payload)
			if code, ok := payload["code"].(float64); ok {
				if code == 0 {
					s.launched = true
					h.signalFirstAppletReady()
				} else if (int(code) == 101 || int(code) == 200 || int(code) == 106) && !s.setupSeen && !s.cdpOK {
					otherReady := false
					for _, peer := range h.applets {
						if peer != s && !terminal(peer) && (peer.setupSeen || peer.cdpOK) {
							otherReady = true
							break
						}
					}
					if int(code) == 101 || !otherReady {
						h.loginOK = false
						if m.hosts[h.accountKey] == h {
							delete(m.hosts, h.accountKey)
						}
						go h.requestShutdown()
					}
					reason := "host_reset"
					if int(code) == 106 {
						reason = "host_timeout"
					}
					m.failReady(s, reason, fmt.Sprintf("host.applet_event code=%d", int(code)))
				}
			}
		}
	case "process.seen":
		pid := eventPID(payload)
		if pid > 0 {
			if h.initialHostPID == 0 {
				h.initialHostPID = pid
			}
			h.hostPID = pid
			seen := false
			for _, existing := range h.pids {
				if existing == pid {
					seen = true
					break
				}
			}
			if !seen {
				h.pids = append(h.pids, pid)
			}
			for _, s := range h.applets {
				if !terminal(s) {
					noteHostPIDLocked(s, pid)
					sSeen := false
					for _, existing := range s.pids {
						if existing == pid {
							sSeen = true
							break
						}
					}
					if !sSeen {
						s.pids = append(s.pids, pid)
					}
				}
			}
		}
	case "cleanup.verified":
		h.cleanup = true
		h.cleanupState = "verified"
		h.signalCleanup()
	case "cleanup.failed":
		h.cleanup = false
		h.cleanupState = "failed"
		h.signalCleanup()
	case "host.stdout":
		line, _ := payload["line"].(string)
		if strings.Contains(line, "auth_state=manual_login_required") {
			m.requestHostManualLoginBufferLocked(h)
		}
		if strings.Contains(line, "[authcb] Login") && strings.Contains(line, "error=0") ||
			strings.Contains(line, "[authcb] GetUserInfo status=0") ||
			(strings.Contains(line, "[login] GetUserInfo(after AutoLogin") && strings.Contains(line, "recovered=1")) {
			if !h.loginOK {
				markLoginOK()
			}
		}
	case "script":
		inner, ok := payload["event"].(string)
		if !ok {
			return
		}
		switch inner {
		case "ilink.ThirdAppLogin.result":
			if code, ok := payload["error_code"].(float64); ok {
				h.lastLoginCode = int(code)
				if code == 0 {
					markLoginOK()
				} else {
					var reason, msg string
					if int(code) == -10 {
						reason = "login_required"
						msg = "登录票据无效或需要重新扫码（error_code=-10）；请重新扫码或检查账号授权"
					} else {
						reason = "login_failed"
						msg = fmt.Sprintf("账号登录失败（error_code=%v）", int(code))
					}
					for _, s := range h.applets {
						s.lastLoginCode = int(code)
						s.attemptErrorCode = int(code)
					}
					m.failHostAppletsLocked(h, reason, msg)
					go h.requestShutdown()
				}
			}
		case "ilink.Logout.result":
			m.logFailure("共享宿主 %s 收到 ilink.Logout.result，终止该账号下全部会话", h.id)
			m.failHostAppletsLocked(h, "login_kicked", "账号登录态已退出或被其他客户端踢下线，请重新扫码登录")
			go h.requestShutdown()
		case "host.EnsureConnected.timeout":
			m.failHostAppletsLocked(h, "host_timeout", inner)
		case "host.Reset":
			wasLoggedIn := h.loginOK
			if wasLoggedIn {
				// After WeChatAppEx crashes and relaunches, the fresh browser
				// process starts with ilink logged_in=0 and every existing
				// applet window/CDP connection on this host is destroyed.
				// Evict the host, fail ALL non-terminal applets (including
				// already-ready ones), and shut down the orphaned host so no
				// zombie processes or ghost "running" sessions remain.
				h.loginOK = false
				if m.hosts[h.accountKey] == h {
					delete(m.hosts, h.accountKey)
				}
				m.failHostAppletsLocked(h, "host_reset", "共享宿主浏览器进程意外重置，窗口与调试会话已失效")
				go h.requestShutdown()
			}
			if m.noteHostResetLocked(h) {
				m.failHostAppletsLocked(h, "repeated_reset", fmt.Sprintf("count=%d", h.resetCount))
			}
		case "host.ReLaunch", "host.InitCore", "host.ReBind", "host.LaunchAndBind":
			h.hostRebindSeen = true
			if inner == "host.ReLaunch" {
				if pid := scriptPID(payload); pid > 0 {
					if h.initialHostPID == 0 {
						h.initialHostPID = pid
					}
					h.hostPID = pid
				}
			}
			for _, s := range h.applets {
				if !terminal(s) {
					noteHostRebuildLocked(s, inner, payload)
					m.notifyReadyLocked(s)
				}
			}
		case "window.bind":
			id, _ := payload["appid"].(string)
			hwndDec := uint64(0)
			switch v := payload["hwnd_dec"].(type) {
			case float64:
				if v > 0 {
					hwndDec = uint64(v)
				}
			case int64:
				if v > 0 {
					hwndDec = uint64(v)
				}
			case int:
				if v > 0 {
					hwndDec = uint64(v)
				}
			}
			if hwndDec > 0 {
				if s := m.resolveHostAppletLocked(h, id); s != nil {
					s.hwnd = hwndDec
				}
			}
		case "devtools.Start", "devtools.SetupContext", "runtime.Construct", "runtime.ReusePreload":
			id, _ := payload["appid"].(string)
			if id == "" {
				return
			}
			if strings.HasPrefix(id, "preload-") {
				for _, s := range h.applets {
					if !terminal(s) && !s.appStartSeen {
						m.noteStartEvent(s, id)
					}
				}
				return
			}
			if s := m.resolveHostAppletLocked(h, id); s != nil {
				noteEventLocked(s, event, payload)
				m.noteStartEvent(s, id)
				if validAppid(id) && s.activeAppid != id {
					s.activeAppid = id
					h.byAppID[id] = s
					if m.Logf != nil {
						m.Logf("会话 %s 当前小程序切换为 %s", s.id, id)
					}
				}
			}
		}
	case "host.EnsureConnected.timeout":
		m.failHostAppletsLocked(h, "host_timeout", event)
	case "host.Reset":
		if m.noteHostResetLocked(h) {
			m.failHostAppletsLocked(h, "repeated_reset", fmt.Sprintf("count=%d", h.resetCount))
		}
	case "host.ReLaunch", "host.InitCore", "host.ReBind", "host.LaunchAndBind":
		h.hostRebindSeen = true
		for _, s := range h.applets {
			if !terminal(s) {
				noteHostRebuildLocked(s, event, payload)
				m.notifyReadyLocked(s)
			}
		}
	case "script.error", "host.spawn_error", "host.job_error", "session.attach_error", "script.create_error", "script.load_error":
		m.failHostAppletsLocked(h, "observer_failed", "原生观测或宿主启动失败: "+event)
		go h.requestShutdown()
	}
}

// IsSharedHostSession reports whether the given session runs inside a shared HostPool.
func (m *Manager) IsSharedHostSession(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.rows[sessionID]
	return s != nil && s.host != nil
}

// SessionHWND returns the native Win32 HWND bound to sessionID via flue.dll
// window.bind, or 0 if not yet bound.
func (m *Manager) SessionHWND(sessionID string) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.rows[sessionID]
	if s == nil {
		return 0
	}
	return s.hwnd
}

// AcquireScreenshot serializes screenshot capture per shared host so concurrent
// agents do not spike GPU/memory usage inside a single WeChatAppEx browser.
func (m *Manager) AcquireScreenshot(ctx context.Context, sessionID string) (func(), error) {
	m.mu.Lock()
	s := m.rows[sessionID]
	var sem chan struct{}
	if s != nil && s.host != nil {
		if s.host.screenshotSem == nil {
			s.host.screenshotSem = make(chan struct{}, 1)
		}
		sem = s.host.screenshotSem
	}
	m.mu.Unlock()
	if sem == nil {
		return func() {}, nil
	}
	select {
	case sem <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-sem }) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// HostControlID returns the worker session_id used for Frida control files
// (such as wmpf-jump-target-<id>.txt and wmpf-phone-action-<id>.txt). For
// shared-host sessions this is the host ID; for legacy sessions it is sessionID.
func (m *Manager) HostControlID(sessionID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.rows[sessionID]
	if s != nil && s.host != nil && s.host.id != "" {
		return s.host.id
	}
	return sessionID
}

// AcquireBridgeJump serializes two-hop bridge launches per account so two
// concurrent unlisted launches never collide on the same bridge appid inside
// one shared WMPF host.
func (m *Manager) AcquireBridgeJump(ctx context.Context, accountKey string) (func(), error) {
	if strings.TrimSpace(accountKey) == "" {
		accountKey = m.resolveAccountKey(ctx)
	}
	m.mu.Lock()
	if m.jumpLocks == nil {
		m.jumpLocks = map[string]chan struct{}{}
	}
	sem, ok := m.jumpLocks[accountKey]
	if !ok {
		sem = make(chan struct{}, 1)
		m.jumpLocks[accountKey] = sem
	}
	m.mu.Unlock()

	select {
	case sem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-sem })
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// SetRoutePort registers an appid -> targetPort route for a shared-host session
// (for example, pre-registering the two-hop target appid on the session's own
// bridge port before calling navigateToMiniProgram).
func (m *Manager) SetRoutePort(sessionID, appid string, targetPort int) error {
	if appid == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.rows[sessionID]
	if s == nil || s.host == nil {
		return nil
	}
	if targetPort <= 0 {
		targetPort = s.targetPort
	}
	if targetPort <= 0 {
		return nil
	}
	h := s.host
	h.portRoutes[appid] = targetPort
	h.byAppID[appid] = s
	tracked := false
	for _, existing := range s.routedAppIDs {
		if existing == appid {
			tracked = true
			break
		}
	}
	if !tracked {
		s.routedAppIDs = append(s.routedAppIDs, appid)
	}
	return h.writePortRoutesLocked()
}

// ClearRoutePort removes an appid's route and window policy entry if it belongs
// to sessionID on a shared host.
func (m *Manager) ClearRoutePort(sessionID, appid string) error {
	if appid == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.rows[sessionID]
	if s == nil || s.host == nil {
		return nil
	}
	h := s.host
	if h.byAppID[appid] == s {
		delete(h.byAppID, appid)
		delete(h.portRoutes, appid)
		delete(h.windowPolicy, appid)
	}
	if err := h.writePortRoutesLocked(); err != nil {
		return err
	}
	return h.writeWindowPolicyLocked()
}

// SetAppWindowHidden updates the per-appid window visibility policy on a shared
// host (or updates the recorded session visibility on a legacy host).
func (m *Manager) SetAppWindowHidden(sessionID, appid string, hidden bool) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.rows[sessionID]
	if s == nil {
		return false, nil
	}
	s.hide = hidden
	if s.host == nil {
		return false, nil
	}
	target := strings.TrimSpace(appid)
	if target == "" {
		target = s.activeAppid
	}
	if target == "" {
		target = s.appid
	}
	h := s.host
	h.windowPolicy[target] = policyValue(hidden)
	return true, h.writeWindowPolicyLocked()
}

// CloseAppletOnHost asks the shared host to call IAppletManagerV3::CloseApplet
// for one specific appid (such as closing the temporary two-hop bridge applet
// without affecting the target applet or sibling sessions). Returns (false, nil)
// when sessionID is not running on a shared host.
func (m *Manager) CloseAppletOnHost(sessionID, appid string) (bool, error) {
	if appid == "" {
		return false, nil
	}
	m.mu.Lock()
	s := m.rows[sessionID]
	if s == nil || s.host == nil {
		m.mu.Unlock()
		return false, nil
	}
	h := s.host
	if h.byAppID[appid] == s {
		delete(h.byAppID, appid)
		delete(h.portRoutes, appid)
		// Keep the closing applet's window policy pinned to "hide" until its
		// HWND is actually destroyed by CloseApplet, so the 30ms observer loop
		// never falls back to "*=show" and flashes the bridge window.
		h.windowPolicy[appid] = "hide"
	}
	_ = h.writePortRoutesLocked()
	_ = h.writeWindowPolicyLocked()
	seq := h.nextCmdSeqLocked()
	cmdDir := h.cmdDir
	m.mu.Unlock()

	reqID := fmt.Sprintf("close-%s-%d", sessionID[:min(8, len(sessionID))], seq)
	return true, writeHostCommand(cmdDir, seq, reqID, "CLOSE", reqID, appid)
}

// SetSessionKeepHostWarm marks whether closing sessionID (when it is the last
// applet on a shared host) should keep the authenticated host warm in an idle
// pool for fast ~2.8s reuse by the next launch instead of shutting it down.
func (m *Manager) SetSessionKeepHostWarm(sessionID string, keep bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.rows[sessionID]; s != nil {
		s.keepHostWarm = keep
	}
}

// ShutdownIdleHosts immediately stops all warm idle shared hosts that currently
// have zero running applets, waiting up to ctx for clean exit.
func (m *Manager) ShutdownIdleHosts(ctx context.Context) int {
	m.mu.Lock()
	idle := []*sharedHost{}
	for k, h := range m.hosts {
		if h != nil && !h.terminated && len(h.applets) == 0 {
			h.cancelIdleTimerLocked()
			h.stopping = true
			delete(m.hosts, k)
			idle = append(idle, h)
		}
	}
	m.mu.Unlock()
	for _, h := range idle {
		h.requestShutdown()
	}
	for _, h := range idle {
		select {
		case <-h.done:
		case <-ctx.Done():
			return len(idle)
		}
	}
	return len(idle)
}

type cappedWriter struct {
	mu  sync.Mutex
	buf *bytes.Buffer
	max int
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if rem := w.max - w.buf.Len(); rem > 0 {
		if len(p) > rem {
			w.buf.Write(p[:rem])
		} else {
			w.buf.Write(p)
		}
	}
	return len(p), nil
}

func tailText(s string, maxChars int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxChars {
		return s
	}
	return "..." + s[len(s)-maxChars:]
}

func diagnoseWorkerExit(err error, stderrText, rawOutText, obsDir string) error {
	if err == nil {
		return nil
	}
	var parts []string
	var exitErr *exec.ExitError
	exitCode := -1
	if errors.As(err, &exitErr) {
		exitCode = exitErr.ExitCode()
	}
	if exitCode == 5 {
		if sb := detectExternalSandbox(); sb != "" {
			parts = append(parts, fmt.Sprintf("检测到外部沙箱注入(%s)以 ERROR_ACCESS_DENIED(5) 拦截了观测进程；请先在沙箱外启动桌面 GUI 或 wmpf-gui.exe -mcp http，再由 stdio 自动代理连接", sb))
		} else {
			parts = append(parts, "Windows ERROR_ACCESS_DENIED(5)，常见于外部沙箱/安全软件拦截了观测进程或 JobObject")
		}
	}
	if stderrText != "" {
		parts = append(parts, "stderr="+tailText(stderrText, 400))
	} else if rawOutText != "" {
		parts = append(parts, "stdout="+tailText(rawOutText, 300))
	}
	if obsDir != "" {
		parts = append(parts, "observation_dir="+obsDir)
	}
	if len(parts) == 0 {
		return err
	}
	return fmt.Errorf("%w (%s)", err, strings.Join(parts, "; "))
}
