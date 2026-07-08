package browserctl

// Tests for W4-C sidecar wedge detection (browser-architecture plan (b) fix-
// direction 3): a call that returns a non-error but suspiciously
// empty/malformed result increments a per-session wedge counter, and forces
// closeClientLocked + respawn once browserWedgeThreshold consecutive hits
// land within browserWedgeWindow. These use the same hermetic
// "fake server, real protocol" harness as remote_reroute_test.go (no live
// browser, no live network, no Postgres) so wedge-respawn logic is exercised
// without ever touching a real Playwright/Chrome process.

import (
	"context"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// newTestClient dials and initializes a real *client.Client against a
// hermetic in-process fake MCP server, returning it ready for CallTool.
func newTestClient(t *testing.T, endpoint string) *client.Client {
	t.Helper()
	c, err := client.NewStreamableHttpClient(endpoint, transport.WithHTTPTimeout(5*time.Second))
	if err != nil {
		t.Fatalf("NewStreamableHttpClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Start(context.Background()); err != nil {
		t.Fatalf("client.Start: %v", err)
	}
	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{Name: "test", Version: "0.0.1"}
	if _, err := c.Initialize(context.Background(), initReq); err != nil {
		t.Fatalf("client.Initialize: %v", err)
	}
	return c
}

func TestIsWedgedToolResult(t *testing.T) {
	cases := []struct {
		name   string
		result *mcp.CallToolResult
		want   bool
	}{
		{"nil result", nil, true},
		{"empty content, no structured", &mcp.CallToolResult{}, true},
		{"error result is not a wedge", &mcp.CallToolResult{IsError: true, Content: []mcp.Content{}}, false},
		{"populated text content", mcp.NewToolResultText("ok"), false},
		{"whitespace-only text content", mcp.NewToolResultText("   \n\t "), true},
		{"structured content present", &mcp.CallToolResult{StructuredContent: map[string]any{"ok": true}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isWedgedToolResult(tc.result); got != tc.want {
				t.Errorf("isWedgedToolResult(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestSession_RecordWedgeHit_PrunesOutsideWindow(t *testing.T) {
	s := &Session{}
	base := time.Now()

	if got := s.recordWedgeHit(base); got != 1 {
		t.Fatalf("first hit count = %d, want 1", got)
	}
	if got := s.recordWedgeHit(base.Add(10 * time.Second)); got != 2 {
		t.Fatalf("second hit (within window) count = %d, want 2", got)
	}
	// A hit far outside the window should prune the earlier two.
	if got := s.recordWedgeHit(base.Add(browserWedgeWindow + time.Minute)); got != 1 {
		t.Fatalf("hit after window expiry count = %d, want 1 (prior hits pruned)", got)
	}
}

func TestSession_ResetWedgeHits(t *testing.T) {
	s := &Session{}
	s.recordWedgeHit(time.Now())
	s.recordWedgeHit(time.Now())
	if s.wedgeHitCount() != 2 {
		t.Fatalf("expected 2 hits before reset, got %d", s.wedgeHitCount())
	}
	s.resetWedgeHits()
	if s.wedgeHitCount() != 0 {
		t.Fatalf("expected 0 hits after reset, got %d", s.wedgeHitCount())
	}
}

// TestCallTool_WedgeCounterFiresRespawnAfterThreshold covers the respawn
// trigger: N-1 consecutive empty results must NOT force a respawn, and the
// Nth (== browserWedgeThreshold) must close the client so the next
// EnsureStarted call respawns it -- the same mechanism EnsureStarted already
// uses for CDP-fingerprint drift, not a second respawn path.
func TestCallTool_WedgeCounterFiresRespawnAfterThreshold(t *testing.T) {
	srv := newHermeticRemoteMCPServer(t, "browser_snapshot", func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// Always return a well-formed, non-error, but empty result -- the
		// "wedged" failure mode: alive transport, empty payload.
		return &mcp.CallToolResult{}, nil
	})

	c := newTestClient(t, srv.URL+"/mcp")
	s := &Session{client: c, started: true, toolNames: map[string]bool{"browser_snapshot": true}}

	for i := 1; i < browserWedgeThreshold; i++ {
		if _, err := s.CallTool(context.Background(), "browser_snapshot", nil); err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
		s.mu.Lock()
		stillAlive := s.client != nil
		s.mu.Unlock()
		if !stillAlive {
			t.Fatalf("client was closed after only %d/%d wedge hits -- respawn fired too early", i, browserWedgeThreshold)
		}
	}

	// The Nth hit reaches the threshold and must force a respawn.
	if _, err := s.CallTool(context.Background(), "browser_snapshot", nil); err != nil {
		t.Fatalf("threshold call: unexpected error: %v", err)
	}
	s.mu.Lock()
	closedAfterThreshold := s.client == nil
	s.mu.Unlock()
	if !closedAfterThreshold {
		t.Fatalf("expected the client to be closed once %d consecutive wedge hits landed", browserWedgeThreshold)
	}
	if got := s.wedgeHitCount(); got != 0 {
		t.Fatalf("expected wedge counter to reset after forcing a respawn, got %d", got)
	}
}

// TestCallTool_SuccessfulCallResetsWedgeCounter verifies a normal, populated
// response in between wedge hits resets the counter, so a respawn never
// fires purely from sporadic empty results spread across otherwise-healthy
// calls.
func TestCallTool_SuccessfulCallResetsWedgeCounter(t *testing.T) {
	call := 0
	srv := newHermeticRemoteMCPServer(t, "browser_snapshot", func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		call++
		if call == 2 {
			// One healthy call in the middle of the sequence.
			return mcp.NewToolResultText("ok"), nil
		}
		return &mcp.CallToolResult{}, nil
	})

	c := newTestClient(t, srv.URL+"/mcp")
	s := &Session{client: c, started: true, toolNames: map[string]bool{"browser_snapshot": true}}

	// One wedge hit, then a healthy call (call==2) that must reset the counter.
	for i := 0; i < 2; i++ {
		if _, err := s.CallTool(context.Background(), "browser_snapshot", nil); err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
	}
	if got := s.wedgeHitCount(); got != 0 {
		t.Fatalf("expected wedge counter reset by the healthy call, got %d", got)
	}

	// Two more wedge hits (below threshold) must not force a respawn.
	for i := 0; i < browserWedgeThreshold-1; i++ {
		if _, err := s.CallTool(context.Background(), "browser_snapshot", nil); err != nil {
			t.Fatalf("post-reset call %d: unexpected error: %v", i, err)
		}
	}
	s.mu.Lock()
	stillAlive := s.client != nil
	s.mu.Unlock()
	if !stillAlive {
		t.Fatal("client should not have been closed -- wedge count reset by the earlier healthy call")
	}
}
