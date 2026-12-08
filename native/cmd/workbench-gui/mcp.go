package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"wmpfworkbench/internal/app"
	"wmpfworkbench/internal/bundle"
	"wmpfworkbench/internal/config"
	"wmpfworkbench/internal/core"
	"wmpfworkbench/internal/hostruntime"
	"wmpfworkbench/internal/mcpserver"
	"wmpfworkbench/internal/portconflict"
)

func resolveMCPConfigPath(p app.Paths, cfgPath string) string {
	if cfgPath != "" {
		return cfgPath
	}
	if env := os.Getenv("WMPF_CONSOLE_CONFIG"); env != "" {
		return env
	}
	return filepath.Join(p.Data, "desktop", "config.json")
}

func resolveMCPPortAndToken(cfg *config.Store, overridePort int) (int, string) {
	port := overridePort
	token := ""
	if cfg != nil {
		if values, err := cfg.Read(); err == nil {
			if port == 0 {
				port = config.Int(values, "mcp_port")
			}
			token = config.String(values, "mcp_token")
		}
	}
	if port < 1 || port > 65535 {
		port = 18767
	}
	return port, token
}

func waitAndProxyStdio(ctx context.Context, cfg *config.Store, overridePort int, wait time.Duration) (bool, error) {
	deadline := time.Now().Add(wait)
	for {
		port, token := resolveMCPPortAndToken(cfg, overridePort)
		baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
		if token != "" && mcpserver.ProbeHTTP(ctx, baseURL, token) {
			return true, mcpserver.RunStdioProxy(ctx, baseURL+"/mcp", token)
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// runMCP serves the same core.Service in MCP mode. The stdio transport must be
// started by the MCP client (it owns the pipes), but it can live in this single
// executable because the SDK only needs stdin/stdout.
func runMCP(root, transport string, port int, cfgPath string) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return runMCPWithContext(ctx, root, transport, port, cfgPath)
}

// runMCPWithContext is the cancelable form used when this process is the MCP
// server itself (the -mcp flag). In stdio mode, if a primary HTTP MCP instance
// (such as the desktop GUI or an earlier primary stdio process) is already
// listening for this installation root, this process transparently proxies
// stdio traffic to it so all concurrent agents share a single HostPool and
// never kick each other's WeChat account.
func runMCPWithContext(ctx context.Context, root, transport string, port int, cfgPath string) error {
	p, err := app.Resolve(root)
	if err != nil {
		return err
	}
	resolvedCfg := resolveMCPConfigPath(p, cfgPath)
	cfgStore := config.New(resolvedCfg)
	var releaseOwner func()
	startPrimaryHTTP := false
	primaryPort := port

	if transport == "stdio" && os.Getenv("WMPF_STDIO_NO_PROXY") != "1" {
		listenPort, token := resolveMCPPortAndToken(cfgStore, port)
		baseURL := fmt.Sprintf("http://127.0.0.1:%d", listenPort)
		// Fast path: desktop GUI or an existing primary stdio instance is already up.
		if token != "" && mcpserver.ProbeHTTP(ctx, baseURL, token) {
			return mcpserver.RunStdioProxy(ctx, baseURL+"/mcp", token)
		}
		lockPath := filepath.Join(filepath.Dir(resolvedCfg), "mcp-owner.lock")
		if cfgPath != "" {
			lockPath = resolvedCfg + ".owner.lock"
		}
		release, acquired, lockErr := tryAcquireOwnerLock(lockPath)
		if lockErr == nil && !acquired {
			// Another stdio process won the race and is initializing the HTTP server.
			if proxied, perr := waitAndProxyStdio(ctx, cfgStore, port, 6*time.Second); proxied {
				return perr
			}
			// Retry acquiring once in case the earlier process exited before listening.
			release, acquired, _ = tryAcquireOwnerLock(lockPath)
		}
		if acquired {
			// Re-check once after acquiring the lock (e.g. desktop GUI came up first).
			listenPort, token = resolveMCPPortAndToken(cfgStore, port)
			baseURL = fmt.Sprintf("http://127.0.0.1:%d", listenPort)
			if token != "" && mcpserver.ProbeHTTP(ctx, baseURL, token) {
				release()
				return mcpserver.RunStdioProxy(ctx, baseURL+"/mcp", token)
			}
			releaseOwner = release
			startPrimaryHTTP = true
			primaryPort = listenPort
		}
	}
	if releaseOwner != nil {
		defer releaseOwner()
	}

	helpers, err := bundle.Ensure(p.Data)
	if err != nil {
		return fmt.Errorf("释放内置辅助程序失败：%w", err)
	}
	bundle.Apply(helpers)
	service := core.New(p)
	defer service.Close()
	if cfgPath != "" {
		service.Config = config.New(cfgPath)
		service.Account.Config = service.Config
		service.Runtime = hostruntime.New(p, service.Config, service.Account)
	}
	if startPrimaryHTTP {
		httpCtx, httpCancel := context.WithCancel(ctx)
		httpDone := make(chan struct{})
		go func() {
			defer close(httpDone)
			_ = serveMCP(httpCtx, service, "http", primaryPort)
		}()
		defer func() {
			httpCancel()
			select {
			case <-httpDone:
			case <-time.After(3 * time.Second):
			}
		}()
	}
	return serveMCP(ctx, service, transport, port)
}

// serveMCP serves an existing Service over the requested transport. The GUI
// calls this with its own Service so the MCP endpoint and the GUI share one
// login service, one runtime session table and one config store. Creating a
// second Service here used to make the GUI and MCP fight over the login port
// (each Ensure could stop and restart the other's service mid-scan).
func serveMCP(ctx context.Context, service *core.Service, transport string, port int) error {
	server, err := mcpserver.New(service)
	if err != nil {
		return err
	}
	switch transport {
	case "stdio":
		return server.Run(ctx, &mcp.StdioTransport{})
	case "http":
		values, err := service.Config.Read()
		if err != nil {
			return err
		}
		if port == 0 {
			port = config.Int(values, "mcp_port")
		}
		if port < 1 || port > 65535 {
			return fmt.Errorf("invalid port")
		}
		bind := config.String(values, "mcp_bind")
		if bind == "" {
			bind = "127.0.0.1"
		}
		if bind != "127.0.0.1" && bind != "0.0.0.0" {
			return fmt.Errorf("invalid mcp_bind: %s", bind)
		}
		token, tokErr := service.Config.EnsureToken(context.Background(), "mcp_token")
		if tokErr != nil {
			return tokErr
		}
		stop := make(chan struct{}, 1)
		handler, err := mcpserver.HTTP(service, server, token, func() {
			select {
			case stop <- struct{}{}:
			default:
			}
		})
		if err != nil {
			return err
		}
		listener, err := mcpListen(bind, port)
		if err != nil {
			return portconflict.Describe(fmt.Sprintf("%s:%d", bind, port), err)
		}
		httpServer := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
		done := make(chan error, 1)
		go func() { done <- httpServer.Serve(listener) }()
		select {
		case err := <-done:
			if err != http.ErrServerClosed {
				return err
			}
		case <-ctx.Done():
		case <-stop:
		}
		shutdownCtx, close := context.WithTimeout(context.Background(), 5*time.Second)
		defer close()
		httpServer.Shutdown(shutdownCtx)
		return nil
	}
	return fmt.Errorf("transport must be stdio or http")
}

// mcpListen is the single place that turns the configured bind address into a
// listener. Kept separate so a test can prove 127.0.0.1 vs 0.0.0.0 actually
// changes which interfaces accept connections.
func mcpListen(bind string, port int) (net.Listener, error) {
	if bind == "" {
		bind = "127.0.0.1"
	}
	if bind != "127.0.0.1" && bind != "0.0.0.0" {
		return nil, fmt.Errorf("invalid mcp_bind: %s", bind)
	}
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("invalid port")
	}
	return net.Listen("tcp", fmt.Sprintf("%s:%d", bind, port))
}
