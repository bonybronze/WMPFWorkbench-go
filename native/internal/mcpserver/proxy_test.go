package mcpserver

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"wmpfworkbench/internal/app"
	"wmpfworkbench/internal/core"
)

func TestStdioProxyForwardsToolsAndResourcesWithDistinctClientSessions(t *testing.T) {
	p, _ := app.Resolve(t.TempDir())
	p.Roots = nil
	c := core.New(p)
	defer c.Close()

	primarySrv, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	h, err := HTTP(c, primarySrv, "proxy-test-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if !ProbeHTTP(ctx, ts.URL, "proxy-test-token") {
		t.Fatal("ProbeHTTP failed against live primary server")
	}
	if ProbeHTTP(ctx, ts.URL, "wrong-token") {
		t.Fatal("ProbeHTTP accepted wrong token")
	}

	connectProxy := func(name string) (*mcp.ClientSession, *mcp.ClientSession, func()) {
		t.Helper()
		upClient := mcp.NewClient(&mcp.Implementation{Name: name + "-up", Version: "1"}, nil)
		upTransport := &mcp.StreamableClientTransport{
			Endpoint:   ts.URL + "/mcp",
			HTTPClient: bearerHTTPClient("proxy-test-token", 0),
		}
		upstream, err := upClient.Connect(ctx, upTransport, nil)
		if err != nil {
			t.Fatalf("upstream connect %s: %v", name, err)
		}
		proxySrv := NewProxyServer(upstream)
		st, ct := mcp.NewInMemoryTransports()
		ss, err := proxySrv.Connect(ctx, st, nil)
		if err != nil {
			upstream.Close()
			t.Fatalf("proxy connect %s: %v", name, err)
		}
		localClient := mcp.NewClient(&mcp.Implementation{Name: name + "-local", Version: "1"}, nil)
		cs, err := localClient.Connect(ctx, ct, nil)
		if err != nil {
			ss.Close()
			upstream.Close()
			t.Fatalf("local client connect %s: %v", name, err)
		}
		return cs, upstream, func() {
			cs.Close()
			ss.Close()
			upstream.Close()
		}
	}

	cs1, up1, close1 := connectProxy("agent1")
	defer close1()
	cs2, up2, close2 := connectProxy("agent2")
	defer close2()

	if up1.ID() == "" || up2.ID() == "" || up1.ID() == up2.ID() {
		t.Fatalf("expected distinct non-empty upstream session IDs, got up1=%q up2=%q", up1.ID(), up2.ID())
	}
	for _, initRes := range []*mcp.InitializeResult{up1.InitializeResult(), cs1.InitializeResult()} {
		if initRes == nil {
			t.Fatal("missing InitializeResult")
		}
		for _, want := range []string{"wait_ready=true", "iframe[name=appContext]", "close_runtime"} {
			if !strings.Contains(initRes.Instructions, want) {
				t.Fatalf("InitializeResult.Instructions missing %q", want)
			}
		}
	}

	tools, err := cs1.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) < 40 {
		t.Fatalf("proxy ListTools: len=%d err=%v", len(tools.Tools), err)
	}
	res, err := cs2.CallTool(ctx, &mcp.CallToolParams{Name: "index", Arguments: map[string]any{"action": "stats"}})
	if err != nil || res.IsError {
		t.Fatalf("proxy CallTool(index): res=%+v err=%v", res, err)
	}
	resources, err := cs1.ListResources(ctx, nil)
	if err != nil || len(resources.Resources) < 4 {
		t.Fatalf("proxy ListResources: len=%d err=%v", len(resources.Resources), err)
	}
	readRes, err := cs2.ReadResource(ctx, &mcp.ReadResourceParams{URI: "wmpf://status"})
	if err != nil || len(readRes.Contents) == 0 {
		t.Fatalf("proxy ReadResource: res=%+v err=%v", readRes, err)
	}
}
