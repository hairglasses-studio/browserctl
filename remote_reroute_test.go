package browserctl

// Tests for TRANSPARENT RE-ROUTE (wave-2 Lane I, remote_reroute.go). These
// spin up a real (hermetic, in-process) MCP server via mark3labs/mcp-go's
// server package + httptest, following the same "fake server, real
// protocol" spirit as internal/browserctl/cdptest for the raw-CDP transport
// — no live browser, no live network, no Postgres.

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// newHermeticRemoteMCPServer starts a real MCP server (over streamable-HTTP)
// exposing exactly one tool, backed by handler. The default endpoint path is
// "/mcp", matching the BROWSERCTL_MCP_URL convention (e.g.
// http://localhost:8931/mcp) used throughout the codebase.
func newHermeticRemoteMCPServer(t *testing.T, toolName string, handler server.ToolHandlerFunc) *httptest.Server {
	t.Helper()
	mcpServer := server.NewMCPServer("fake-playwright-mcp", "0.0.1", server.WithToolCapabilities(false))
	mcpServer.AddTool(mcp.NewTool(toolName, mcp.WithDescription("fake "+toolName)), handler)
	httpServer := server.NewStreamableHTTPServer(mcpServer)
	srv := httptest.NewServer(httpServer)
	t.Cleanup(srv.Close)
	return srv
}

// remoteRerouteResultText extracts the concatenated TextContent from a
// CallToolResult. Local to this test file — internal/mcp/tools/browser has
// its own toolResultText, but browserctl doesn't need to export one.
func remoteRerouteResultText(result *mcp.CallToolResult) string {
	if result == nil {
		return ""
	}
	var parts []string
	for _, content := range result.Content {
		if text, ok := content.(mcp.TextContent); ok {
			parts = append(parts, text.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// TestCallToolViaRemoteReroute_DialsInitializesAndCalls covers the success
// path: a configured, reachable remote MCP endpoint is dialed, initialized,
// and the requested tool is called with the original args.
func TestCallToolViaRemoteReroute_DialsInitializesAndCalls(t *testing.T) {
	srv := newHermeticRemoteMCPServer(t, "browser_run_code", func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, _ := req.Params.Arguments.(map[string]any)
		code, _ := args["code"].(string)
		return mcp.NewToolResultText("ok:" + code), nil
	})

	s := &Session{config: Config{RemoteMCPURL: srv.URL + "/mcp"}}
	result, err := s.CallToolViaRemoteReroute(context.Background(), "browser_run_code", map[string]any{
		"code": "async (page) => { return await page.title(); }",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := remoteRerouteResultText(result), "ok:async (page) => { return await page.title(); }"; got != want {
		t.Fatalf("result text = %q, want %q", got, want)
	}

	s.remoteRerouteMu.Lock()
	cached := s.remoteRerouteClient
	s.remoteRerouteMu.Unlock()
	if cached == nil {
		t.Fatal("expected remote-reroute client to be cached after a successful call")
	}
}

// TestCallToolViaRemoteReroute_ReusesCachedClient verifies that a second
// call against the same Session reuses the cached client (same pointer)
// rather than redialing.
func TestCallToolViaRemoteReroute_ReusesCachedClient(t *testing.T) {
	calls := 0
	srv := newHermeticRemoteMCPServer(t, "browser_run_code", func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		calls++
		return mcp.NewToolResultText("ok"), nil
	})

	s := &Session{config: Config{RemoteMCPURL: srv.URL + "/mcp"}}
	ctx := context.Background()

	if _, err := s.CallToolViaRemoteReroute(ctx, "browser_run_code", map[string]any{"code": "1"}); err != nil {
		t.Fatalf("first call: unexpected error: %v", err)
	}
	s.remoteRerouteMu.Lock()
	first := s.remoteRerouteClient
	s.remoteRerouteMu.Unlock()

	if _, err := s.CallToolViaRemoteReroute(ctx, "browser_run_code", map[string]any{"code": "2"}); err != nil {
		t.Fatalf("second call: unexpected error: %v", err)
	}
	s.remoteRerouteMu.Lock()
	second := s.remoteRerouteClient
	s.remoteRerouteMu.Unlock()

	if first != second {
		t.Fatal("expected the cached remote-reroute client to be reused across calls, got a different client pointer")
	}
	if calls != 2 {
		t.Fatalf("expected the tool handler to be invoked twice, got %d", calls)
	}
}

// TestCallToolViaRemoteReroute_UnsetURLReturnsErrorWithoutDialing covers the
// "remote endpoint not configured" branch of requirement #2: no network
// activity should be attempted, and the returned error must be actionable.
func TestCallToolViaRemoteReroute_UnsetURLReturnsErrorWithoutDialing(t *testing.T) {
	s := &Session{} // config.RemoteMCPURL is the zero value ""

	_, err := s.CallToolViaRemoteReroute(context.Background(), "browser_run_code", map[string]any{"code": "1"})
	if err == nil {
		t.Fatal("expected an error when RemoteMCPURL is unset")
	}
	if !strings.Contains(err.Error(), "BROWSERCTL_MCP_URL") {
		t.Fatalf("error %q does not mention BROWSERCTL_MCP_URL", err.Error())
	}
	s.remoteRerouteMu.Lock()
	cached := s.remoteRerouteClient
	s.remoteRerouteMu.Unlock()
	if cached != nil {
		t.Fatal("expected no client to be cached when RemoteMCPURL is unset (no dial should have been attempted)")
	}
}

// TestCallToolViaRemoteReroute_UnreachableEndpointReturnsDialError covers the
// "remote endpoint configured but unreachable" branch of requirement #2: the
// dial failure reason must be present in the returned error so
// evaluate/run_code can surface it.
func TestCallToolViaRemoteReroute_UnreachableEndpointReturnsDialError(t *testing.T) {
	srv := newHermeticRemoteMCPServer(t, "browser_run_code", func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	deadURL := srv.URL + "/mcp"
	srv.Close() // now guaranteed unreachable: connection refused

	s := &Session{config: Config{RemoteMCPURL: deadURL}}
	_, err := s.CallToolViaRemoteReroute(context.Background(), "browser_run_code", map[string]any{"code": "1"})
	if err == nil {
		t.Fatal("expected an error when the remote MCP endpoint is unreachable")
	}
	if !strings.Contains(err.Error(), "re-route dial failed") {
		t.Fatalf("error %q does not identify the dial-failure stage", err.Error())
	}
}

// TestCloseRemoteReroute_ClearsCachedClient verifies CloseRemoteReroute tears
// down and clears the cache, and is a no-op (no panic, nil error) when
// nothing has been cached yet.
func TestCloseRemoteReroute_ClearsCachedClient(t *testing.T) {
	s := &Session{}
	if err := s.CloseRemoteReroute(); err != nil {
		t.Fatalf("CloseRemoteReroute on an empty Session: %v", err)
	}

	srv := newHermeticRemoteMCPServer(t, "browser_run_code", func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	s.config.RemoteMCPURL = srv.URL + "/mcp"
	if _, err := s.CallToolViaRemoteReroute(context.Background(), "browser_run_code", map[string]any{"code": "1"}); err != nil {
		t.Fatalf("priming call: unexpected error: %v", err)
	}

	if err := s.CloseRemoteReroute(); err != nil {
		t.Fatalf("CloseRemoteReroute: %v", err)
	}
	s.remoteRerouteMu.Lock()
	cached := s.remoteRerouteClient
	s.remoteRerouteMu.Unlock()
	if cached != nil {
		t.Fatal("expected cached remote-reroute client to be cleared after CloseRemoteReroute")
	}
}

// TestSessionClose_AlsoClosesRemoteReroute verifies that Session.Close tears
// down the cached remote-reroute client as a courtesy, per the doc-comment
// on Close in session.go.
func TestSessionClose_AlsoClosesRemoteReroute(t *testing.T) {
	srv := newHermeticRemoteMCPServer(t, "browser_run_code", func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})

	s := &Session{config: Config{RemoteMCPURL: srv.URL + "/mcp"}, user: "close-test-user", purpose: "default"}
	if _, err := s.CallToolViaRemoteReroute(context.Background(), "browser_run_code", map[string]any{"code": "1"}); err != nil {
		t.Fatalf("priming call: unexpected error: %v", err)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	s.remoteRerouteMu.Lock()
	cached := s.remoteRerouteClient
	s.remoteRerouteMu.Unlock()
	if cached != nil {
		t.Fatal("expected Session.Close to also clear the cached remote-reroute client")
	}
}
