package browserctl

// TRANSPARENT RE-ROUTE (wave-2 Lane I).
//
// Background: evaluate/run_code's CDP-native fallback guard (added in
// wave-1 Lane B, commits 88c18510/27ea2c6d) detects when the current
// session is CDP-attached (browser_run_code not advertised — only
// browser_evaluate is) and the caller's code is a genuine Playwright page
// function (IsPlaywrightPageFunctionBody). Lane B fails fast with an
// actionable error in that case, because the CDP-native fallback
// (browser_run_code -> browser_evaluate) executes the wrapped code in the
// *browser's* JS context, where no Playwright `page` object exists.
//
// This file implements the second half Lane B deferred: instead of only
// erroring, dial the remote Playwright MCP endpoint (BROWSERCTL_MCP_URL,
// Config.RemoteMCPURL) and execute the page function there. Both transports
// drive the *same* underlying Chrome over CDP port 9222 (the remote
// Playwright MCP sidecar is expected to be attached via --cdp-endpoint to
// the same Chrome instance the primary CDP-attach session is using), so the
// page function executes against the same tabs/cookies/session state the
// caller expects — it just runs through a transport that actually advertises
// browser_run_code and the full Playwright `page` API.
//
// Mode-policy note: this reroute never overrides or contends with the
// Session's own BrowserMode. It only fires from the pre-existing Lane B
// guard, which itself only trips when the *primary* transport lacks
// browser_run_code — i.e. in cdp / native-cdp attach modes. Sessions in
// "managed" or "remote" mode already advertise browser_run_code directly
// (Playwright's own subprocess/remote owns page-function execution there),
// so the guard never trips and this file is never consulted. That keeps the
// reroute scoped to exactly the capability gap it exists to fill, and
// deliberately does NOT attempt to reroute "managed" mode calls, where
// Playwright launches its own browser profile that is not the CDP-9222
// Chrome instance the remote MCP endpoint is expected to be attached to
// (rerouting there would silently execute against the wrong browser).

import (
	"context"
	"fmt"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// remoteRerouteDialTimeout bounds how long CallToolViaRemoteReroute waits to
// dial, initialize, and list tools against the remote Playwright MCP
// endpoint before giving up. Kept short (~5s) since this happens inline in
// an evaluate/run_code call and callers deserve a fast, actionable failure
// rather than hanging on an unreachable sidecar.
const remoteRerouteDialTimeout = 5 * time.Second

// remoteReroutePingTimeout bounds the health check used to decide whether a
// cached remote-reroute client can be reused for a new call.
const remoteRerouteVerifyTimeout = 2 * time.Second

// RemoteMCPURL returns the configured remote Playwright MCP endpoint
// (BROWSERCTL_MCP_URL, or the purpose-scoped
// BROWSERCTL_PURPOSE_<PURPOSE>_MCP_URL, resolved into Config.RemoteMCPURL by
// DefaultConfigForPurpose), or "" if unset. Reads
// s.config under the primary session mutex since config is written there
// (EnsureStarted/startLocked), not under remoteRerouteMu.
func (s *Session) RemoteMCPURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.config.RemoteMCPURL
}

// CallToolViaRemoteReroute dials (or reuses) the remote Playwright MCP
// endpoint configured via BROWSERCTL_MCP_URL and calls toolName there with
// args. It is used exclusively for TRANSPARENT RE-ROUTE: see the file
// doc-comment above for when and why this fires.
//
// Lifecycle: the underlying *client.Client is created lazily on first use
// and cached on the Session (guarded by remoteRerouteMu) for reuse across
// calls, avoiding a fresh dial+initialize+list-tools round trip on every
// evaluate/run_code call. The cached client is health-checked (Ping) before
// reuse; a dead client is dropped and redialed transparently. A call
// failure also drops the cached client so the next attempt redials fresh
// rather than repeatedly hitting a broken connection. The cache is
// independent of the primary session's transport (s.client) and is only
// torn down by Session.Close (as a courtesy) or a failed health check /
// call here.
//
// Returns an error without dialing anything if RemoteMCPURL is unset, so
// callers can distinguish "not configured" from "configured but
// unreachable" purely from the error text if needed, though both are
// surfaced the same way to the evaluate/run_code caller (an augmented
// version of Lane B's actionable guard error).
func (s *Session) CallToolViaRemoteReroute(ctx context.Context, toolName string, args map[string]any) (*mcp.CallToolResult, error) {
	remoteURL := s.RemoteMCPURL()
	if remoteURL == "" {
		return nil, fmt.Errorf("remote MCP re-route unavailable: BROWSERCTL_MCP_URL (or the purpose-scoped " +
			"equivalent, e.g. BROWSERCTL_PURPOSE_INBOX_MCP_URL) is not configured")
	}

	s.remoteRerouteMu.Lock()
	defer s.remoteRerouteMu.Unlock()

	c, toolNames, err := s.remoteRerouteClientLocked(ctx, remoteURL)
	if err != nil {
		return nil, fmt.Errorf("remote MCP re-route dial failed (endpoint %s): %w", remoteURL, err)
	}

	resolvedName, resolvedArgs := resolvePlaywrightToolCall(toolName, args, toolNames)
	req := mcp.CallToolRequest{}
	req.Params.Name = resolvedName
	req.Params.Arguments = resolvedArgs

	result, callErr := c.CallTool(ctx, req)
	if callErr != nil {
		// Drop the cached client on failure so the next call redials fresh
		// rather than repeatedly hitting a connection that may be wedged.
		_ = c.Close()
		s.remoteRerouteClient = nil
		s.remoteRerouteToolNames = nil
		return nil, fmt.Errorf("remote MCP re-route call failed (endpoint %s): %w", remoteURL, callErr)
	}
	return result, nil
}

// remoteRerouteClientLocked returns a live, initialized MCP client connected
// to remoteURL, reusing the cached client if it is still healthy. Must be
// called with s.remoteRerouteMu held.
func (s *Session) remoteRerouteClientLocked(ctx context.Context, remoteURL string) (*client.Client, map[string]bool, error) {
	if s.remoteRerouteClient != nil {
		pingCtx, cancel := context.WithTimeout(ctx, remoteRerouteVerifyTimeout)
		pingErr := s.remoteRerouteClient.Ping(pingCtx)
		cancel()
		if pingErr == nil {
			return s.remoteRerouteClient, s.remoteRerouteToolNames, nil
		}
		_ = s.remoteRerouteClient.Close()
		s.remoteRerouteClient = nil
		s.remoteRerouteToolNames = nil
	}

	dialCtx, cancel := context.WithTimeout(ctx, remoteRerouteDialTimeout)
	defer cancel()

	c, err := client.NewStreamableHttpClient(remoteURL, transport.WithHTTPTimeout(remoteRerouteDialTimeout))
	if err != nil {
		return nil, nil, fmt.Errorf("create remote MCP client: %w", err)
	}
	if err := c.Start(dialCtx); err != nil {
		_ = c.Close()
		return nil, nil, fmt.Errorf("connect: %w", err)
	}

	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{
		Name:    "browserctl-reroute",
		Version: "0.1.0",
	}
	if _, err := c.Initialize(dialCtx, initReq); err != nil {
		_ = c.Close()
		return nil, nil, fmt.Errorf("initialize: %w", err)
	}

	toolNames := map[string]bool{}
	if toolsResult, err := c.ListTools(dialCtx, mcp.ListToolsRequest{}); err == nil {
		for _, tool := range toolsResult.Tools {
			toolNames[tool.Name] = true
		}
	}
	// A ListTools failure is non-fatal: resolvePlaywrightToolCall treats an
	// empty/nil tool map as "unknown, assume available" and calls the tool
	// name as given, same as the primary session's initializeClientLocked.

	s.remoteRerouteClient = c
	s.remoteRerouteToolNames = toolNames
	return c, toolNames, nil
}

// CloseRemoteReroute closes and clears the cached remote-reroute client, if
// any. Safe to call even when no reroute has ever happened. Called from
// Session.Close as a courtesy; also usable directly by callers/tests that
// want to force the next CallToolViaRemoteReroute to redial fresh.
func (s *Session) CloseRemoteReroute() error {
	s.remoteRerouteMu.Lock()
	defer s.remoteRerouteMu.Unlock()
	if s.remoteRerouteClient == nil {
		return nil
	}
	err := s.remoteRerouteClient.Close()
	s.remoteRerouteClient = nil
	s.remoteRerouteToolNames = nil
	return err
}
