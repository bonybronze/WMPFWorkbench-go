package core

import (
	"context"
	"strings"
)

type mcpClientIDKey struct{}

// WithMCPClientID attaches a logical MCP client identifier to ctx so concurrent
// agents sharing one core.Service each maintain their own default session
// binding without stealing focus from other agents.
func WithMCPClientID(ctx context.Context, clientID string) context.Context {
	id := strings.TrimSpace(clientID)
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, mcpClientIDKey{}, id)
}

// MCPClientID extracts the logical MCP client identifier attached by mcpserver.
func MCPClientID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(mcpClientIDKey{}).(string)
	return id
}

func (s *Service) bindClientSession(ctx context.Context, sid string) {
	cid := MCPClientID(ctx)
	if cid == "" || !validSessionID(sid) {
		return
	}
	s.mu.Lock()
	if s.clientSessions == nil {
		s.clientSessions = map[string]string{}
	}
	s.clientSessions[cid] = sid
	s.mu.Unlock()
}

// DropMCPClient removes the default session binding for a disconnected MCP client.
func (s *Service) DropMCPClient(clientID string) {
	cid := strings.TrimSpace(clientID)
	if cid == "" {
		return
	}
	s.mu.Lock()
	delete(s.clientSessions, cid)
	s.mu.Unlock()
}

// clientDefaultSessionID returns the calling MCP client's bound running session,
// or "" if the client has no bound session or that session is no longer active.
func (s *Service) clientDefaultSessionID(ctx context.Context) string {
	cid := MCPClientID(ctx)
	if cid == "" {
		return ""
	}
	s.mu.Lock()
	sid := s.clientSessions[cid]
	s.mu.Unlock()
	if sid == "" {
		return ""
	}
	for _, row := range s.Sessions() {
		if str(row, "session_id") == sid {
			state := str(row, "state")
			if state != "closed" && state != "error" {
				return sid
			}
			return ""
		}
	}
	return ""
}
