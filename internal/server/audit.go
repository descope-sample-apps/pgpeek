package server

import (
	"context"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/descope-sample-apps/pgpeek/internal/guard"
)

// mcpIdentity prefers the verified Cloudflare Access identity, then the
// Descope MCP token subject, then the unverified Cloudflare email header.
func mcpIdentity(ctx context.Context, req *mcp.CallToolRequest) string {
	if u, ok := currentUserFromContext(ctx); ok {
		return u.Email
	}
	if req == nil || req.Extra == nil {
		return "anonymous"
	}
	if req.Extra.TokenInfo != nil && req.Extra.TokenInfo.UserID != "" {
		return req.Extra.TokenInfo.UserID
	}
	if email := strings.TrimSpace(req.Extra.Header.Get(cloudflareAccessEmailHeader)); email != "" {
		return email
	}
	return "anonymous"
}

func identityOrAnonymous(u currentUser) string {
	if u.Email == "" {
		return "anonymous"
	}
	return u.Email
}

// audit logs one line per data access. SQL is logged with literals masked.
func (s *Server) audit(ctx context.Context, msg, identity, tool, databaseID, sql string, rows int, started time.Time, err error) {
	s.log.InfoContext(ctx, msg,
		"identity", identity,
		"tool", tool,
		"databaseID", databaseID,
		"sql", guard.MaskLiterals(sql),
		"rows", rows,
		"ms", time.Since(started).Milliseconds(),
		"error", err != nil,
	)
}

// audited logs one "mcp tool" line per call; fields extracts databaseID, SQL
// and row count from the call's input and output.
func audited[In, Out any](s *Server, tool string, h mcp.ToolHandlerFor[In, Out], fields func(In, Out) (string, string, int)) mcp.ToolHandlerFor[In, Out] {
	return func(ctx context.Context, req *mcp.CallToolRequest, input In) (*mcp.CallToolResult, Out, error) {
		started := time.Now()
		result, output, err := h(ctx, req, input)
		databaseID, sql, rows := fields(input, output)
		s.audit(ctx, "mcp tool", mcpIdentity(ctx, req), tool, databaseID, sql, rows, started, err)
		return result, output, err
	}
}
