package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearerTransport struct {
	base  http.RoundTripper
	token string
}

func (b *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if b.token != "" {
		clone.Header.Set("Authorization", "Bearer "+b.token)
	}
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

func bearerHTTPClient(token string, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: &bearerTransport{base: http.DefaultTransport, token: token},
	}
}

// ProbeHTTP checks whether a primary WMPF MCP HTTP server is already serving on
// baseURL with the configured bearer token.
func ProbeHTTP(ctx context.Context, baseURL, token string) bool {
	if strings.TrimSpace(baseURL) == "" || strings.TrimSpace(token) == "" {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/console/health", nil)
	if err != nil {
		return false
	}
	resp, err := bearerHTTPClient(token, 500*time.Millisecond).Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var payload struct {
		OK      bool   `json:"ok"`
		Service string `json:"service"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return false
	}
	return payload.OK && payload.Service == "wmpf-console"
}

// NewProxyServer constructs an MCP server that transparently forwards tools and
// resources requests to an upstream MCP ClientSession. Because each proxy owns
// its own upstream ClientSession, the primary server automatically assigns it a
// distinct Mcp-Session-Id for per-agent default session isolation.
func NewProxyServer(upstream *mcp.ClientSession) *mcp.Server {
	instructions := ServerInstructions
	if upstream != nil && upstream.InitializeResult() != nil && upstream.InitializeResult().Instructions != "" {
		instructions = upstream.InitializeResult().Instructions
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "wmpf", Version: "0.1.0-native"}, &mcp.ServerOptions{
		Instructions: instructions,
		HasTools:     true,
		HasResources: true,
	})
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			switch method {
			case "tools/list":
				var params *mcp.ListToolsParams
				if r, ok := req.(*mcp.ListToolsRequest); ok && r != nil {
					params = r.Params
				}
				return upstream.ListTools(ctx, params)
			case "tools/call":
				call, ok := req.(*mcp.CallToolRequest)
				if !ok || call == nil || call.Params == nil {
					return nil, errors.New("invalid tools/call")
				}
				var args any = map[string]any{}
				if len(call.Params.Arguments) > 0 {
					var parsed any
					if err := json.Unmarshal(call.Params.Arguments, &parsed); err != nil {
						return result(nil, errors.New("arguments 必须是合法 JSON")), nil
					}
					if parsed != nil {
						args = parsed
					}
				}
				return upstream.CallTool(ctx, &mcp.CallToolParams{
					Name:      call.Params.Name,
					Arguments: args,
				})
			case "resources/list":
				var params *mcp.ListResourcesParams
				if r, ok := req.(*mcp.ListResourcesRequest); ok && r != nil {
					params = r.Params
				}
				return upstream.ListResources(ctx, params)
			case "resources/read":
				readReq, ok := req.(*mcp.ReadResourceRequest)
				if !ok || readReq == nil || readReq.Params == nil {
					return nil, errors.New("invalid resources/read")
				}
				return upstream.ReadResource(ctx, readReq.Params)
			}
			return next(ctx, method, req)
		}
	})
	return s
}

// RunStdioProxy connects to an already-running primary WMPF MCP HTTP endpoint
// and bridges local stdio JSON-RPC traffic to it.
func RunStdioProxy(ctx context.Context, endpoint, token string) error {
	if strings.TrimSpace(endpoint) == "" {
		return errors.New("MCP HTTP endpoint 不能为空")
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "wmpf-stdio-proxy", Version: "1.0.0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:   endpoint,
		HTTPClient: bearerHTTPClient(token, 0),
	}
	upstream, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return fmt.Errorf("连接主 MCP HTTP 服务失败: %w", err)
	}
	defer upstream.Close()
	return NewProxyServer(upstream).Run(ctx, &mcp.StdioTransport{})
}
