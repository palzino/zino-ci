package mcpserver

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestStreamableEndToEnd drives a real MCP client through the streamable HTTP
// handler: initialize, list tools, and a list_jobs call over the wire.
func TestStreamableEndToEnd(t *testing.T) {
	store, created := seedStore(t)

	srv := New(store, "test", nil)
	httpServer := httptest.NewServer(Handler(srv))
	defer httpServer.Close()

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: httpServer.URL}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer session.Close()

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	names := map[string]bool{}
	for _, tool := range tools.Tools {
		names[tool.Name] = true
	}
	if !names["list_jobs"] || !names["get_job"] {
		t.Fatalf("expected list_jobs and get_job, got %+v", names)
	}

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "list_jobs",
		Arguments: map[string]any{"repo": "zino-ci"},
	})
	if err != nil {
		t.Fatalf("call list_jobs: %v", err)
	}
	if res.IsError {
		t.Fatalf("list_jobs errored")
	}
	var summaries []jobSummary
	if err := json.Unmarshal([]byte(resultText(res)), &summaries); err != nil {
		t.Fatalf("decode list_jobs result: %v", err)
	}
	if len(summaries) != 1 || summaries[0].ID != created[1].ID {
		t.Fatalf("unexpected list_jobs result: %+v", summaries)
	}

	res, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_job",
		Arguments: map[string]any{"id": created[1].ID},
	})
	if err != nil {
		t.Fatalf("call get_job: %v", err)
	}
	if res.IsError {
		t.Fatalf("get_job errored")
	}
	var got jobDetail
	if err := json.Unmarshal([]byte(resultText(res)), &got); err != nil {
		t.Fatalf("decode get_job result: %v", err)
	}
	if got.ID != created[1].ID || got.Status != "failed" {
		t.Fatalf("unexpected get_job result: %+v", got)
	}
}
