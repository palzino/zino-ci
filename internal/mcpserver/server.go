// Package mcpserver exposes zino-ci job history to agents over the Model
// Context Protocol (streamable HTTP at /mcp). Tools are read-only and
// unauthenticated, matching the trust model of GET /api/jobs.
package mcpserver

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"zino-ci/internal/jobs"
)

// New creates the zino-ci MCP server.
func New(jobStore jobs.Store, version string, logger *slog.Logger) *mcp.Server {
	srv := mcp.NewServer(
		&mcp.Implementation{Name: "zino-ci", Version: version},
		&mcp.ServerOptions{
			Instructions: "zino-ci is scoped continuous delivery: webhook pushes are planned against " +
				"config-approved targets on approved hosts and executed over SSH. These tools are read-only. " +
				"Use list_jobs (newest first, optional status/repo filters) to find deployment jobs, then " +
				"get_job for full detail including per-step output. Job statuses: planned (queued), running, " +
				"succeeded, failed, no-op (changed paths matched no target; nothing was executed), rejected " +
				"(planner refusal). A job's trace_id can be drilled into Tempo traces or Loki logs.",
			Logger: logger,
		},
	)

	for _, t := range NewRegistry(jobStore).All() {
		tool := t
		srv.AddTool(&mcp.Tool{
			Name:        tool.Name,
			Description: tool.Description,
			InputSchema: tool.InputSchema,
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return tool.Handle(ctx, req.Params.Arguments)
		})
	}
	return srv
}

// Handler serves the MCP streamable HTTP protocol. Stateless: tools hold no
// session state, so each request is independent and GET/DELETE are unused.
func Handler(srv *mcp.Server) http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, &mcp.StreamableHTTPOptions{Stateless: true})
}
