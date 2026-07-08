package browserctl

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"
)

// cdpsessionHandlers returns standard fake CDP handlers for cdpsession tests.
func cdpsessionHandlers() map[string]json.RawMessage {
	return map[string]json.RawMessage{
		"Target.getTargets":     json.RawMessage(`{"targetInfos":[{"targetId":"t1","type":"page","url":"about:blank","title":"","attached":false,"canAccessOpener":false}]}`),
		"Target.attachToTarget": json.RawMessage(`{"sessionId":"s1"}`),
		"Runtime.evaluate":      json.RawMessage(`{"result":{"type":"number","value":1}}`),
	}
}

func TestGetCDPPageSessionForUser_Success(t *testing.T) {
	srv := newFakeCDPServer(t, cdpsessionHandlers())
	t.Setenv("BROWSERCTL_CDP", srv.srv.URL)

	// Clear any cached session for test isolation.
	cdpUserSessionsMu.Lock()
	delete(cdpUserSessions, "")
	cdpUserSessionsMu.Unlock()

	ctx := context.Background()
	page, err := GetCDPPageSessionForUser(ctx, "")
	if err != nil {
		t.Fatalf("GetCDPPageSessionForUser: %v", err)
	}
	if page == nil {
		t.Fatal("expected non-nil page")
	}
}

func TestGetCDPPageSessionForUser_CachesSession(t *testing.T) {
	srv := newFakeCDPServer(t, cdpsessionHandlers())
	t.Setenv("BROWSERCTL_CDP", srv.srv.URL)

	user := "cache-test-" + t.Name()
	cdpUserSessionsMu.Lock()
	delete(cdpUserSessions, user)
	cdpUserSessionsMu.Unlock()

	ctx := context.Background()
	page1, err := GetCDPPageSessionForUser(ctx, user)
	if err != nil {
		t.Fatalf("first call: %v", err)
	}
	page2, err := GetCDPPageSessionForUser(ctx, user)
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if page1 != page2 {
		t.Error("expected same *PageSession on second call (cached)")
	}
}

func TestGetCDPPageSessionForUser_FallbackWithNoEndpoint(t *testing.T) {
	t.Setenv("BROWSERCTL_CDP", "")

	user := "fallback-test-" + t.Name()
	cdpUserSessionsMu.Lock()
	delete(cdpUserSessions, user)
	cdpUserSessionsMu.Unlock()

	_, err := GetCDPPageSessionForUser(context.Background(), user)
	if err == nil {
		t.Fatal("expected error when no CDP endpoint configured")
	}
}

func TestHeartbeatTick_HealthyDoesNothing(t *testing.T) {
	srv := newFakeCDPServer(t, cdpsessionHandlers())
	t.Setenv("BROWSERCTL_CDP", srv.srv.URL)

	user := "hb-healthy-" + t.Name()
	cdpUserSessionsMu.Lock()
	delete(cdpUserSessions, user)
	cdpUserSessionsMu.Unlock()

	ctx := context.Background()
	_, err := GetCDPPageSessionForUser(ctx, user)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}

	cdpUserSessionsMu.Lock()
	entry := cdpUserSessions[user]
	cdpUserSessionsMu.Unlock()

	entry.mu.Lock()
	connBefore := entry.conn
	entry.mu.Unlock()

	entry.heartbeatTick(ctx)

	entry.mu.Lock()
	connAfter := entry.conn
	entry.mu.Unlock()

	if connBefore != connAfter {
		t.Error("healthy heartbeat should not replace the connection")
	}
}

func TestHeartbeatTick_FailClearsSession(t *testing.T) {
	srv := newFakeCDPServer(t, cdpsessionHandlers())
	t.Setenv("BROWSERCTL_CDP", srv.srv.URL)

	user := "hb-fail-" + t.Name()
	cdpUserSessionsMu.Lock()
	delete(cdpUserSessions, user)
	cdpUserSessionsMu.Unlock()

	ctx := context.Background()
	_, err := GetCDPPageSessionForUser(ctx, user)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}

	cdpUserSessionsMu.Lock()
	entry := cdpUserSessions[user]
	cdpUserSessionsMu.Unlock()

	// Break the connection so probe fails, and clear the endpoint so reconnect also fails.
	entry.mu.Lock()
	entry.conn.Close()
	entry.mu.Unlock()

	os.Setenv("BROWSERCTL_CDP", "") //nolint:gosec // test-only env mutation

	entry.heartbeatTick(ctx)

	entry.mu.Lock()
	conn := entry.conn
	page := entry.page
	entry.mu.Unlock()

	if conn != nil || page != nil {
		t.Error("after full recover failure, conn and page should be cleared")
	}
}

func TestReopenAnyTab_UsesExistingTab(t *testing.T) {
	handlers := map[string]json.RawMessage{
		"Target.getTargets":     json.RawMessage(`{"targetInfos":[{"targetId":"p1","type":"page","url":"https://www.example.com/inbox","title":"","attached":false,"canAccessOpener":false}]}`),
		"Target.attachToTarget": json.RawMessage(`{"sessionId":"s-existing"}`),
	}
	srv := newFakeCDPServer(t, handlers)
	conn := dialFake(t, srv)

	entry := &cdpUserSession{user: "test"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	page := entry.reopenAnyTab(ctx, conn)
	if page == nil {
		t.Fatal("expected non-nil page when an existing tab exists")
	}
}

func TestReopenAnyTab_CreatesNewTabWhenNoneExist(t *testing.T) {
	handlers := map[string]json.RawMessage{
		// No page targets at all.
		"Target.getTargets":     json.RawMessage(`{"targetInfos":[]}`),
		"Target.createTarget":   json.RawMessage(`{"targetId":"new-tab"}`),
		"Target.attachToTarget": json.RawMessage(`{"sessionId":"s-new"}`),
	}
	srv := newFakeCDPServer(t, handlers)
	conn := dialFake(t, srv)

	entry := &cdpUserSession{user: "test"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	page := entry.reopenAnyTab(ctx, conn)
	if page == nil {
		t.Fatal("expected non-nil page after creating new tab")
	}
}

func TestTryReconnect_Success(t *testing.T) {
	srv := newFakeCDPServer(t, cdpsessionHandlers())
	t.Setenv("BROWSERCTL_CDP", srv.srv.URL)

	user := "reconnect-" + t.Name()
	cdpUserSessionsMu.Lock()
	delete(cdpUserSessions, user)
	cdpUserSessionsMu.Unlock()

	ctx := context.Background()
	_, err := GetCDPPageSessionForUser(ctx, user)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}

	cdpUserSessionsMu.Lock()
	entry := cdpUserSessions[user]
	cdpUserSessionsMu.Unlock()

	entry.mu.Lock()
	oldConn := entry.conn
	entry.mu.Unlock()

	ok := entry.tryReconnect(ctx, oldConn, nil)
	if !ok {
		t.Fatal("tryReconnect should succeed when endpoint is available")
	}
}

func TestHeartbeatStopStart(t *testing.T) {
	entry := &cdpUserSession{user: "test"}

	entry.mu.Lock()
	// Initially no heartbeat.
	if entry.hbCancel != nil {
		t.Error("expected no heartbeat initially")
	}
	// Start heartbeat.
	entry.startHeartbeatLocked()
	if entry.hbCancel == nil {
		t.Error("expected non-nil hbCancel after start")
	}
	// Start again: idempotent.
	entry.startHeartbeatLocked()
	if entry.hbCancel == nil {
		t.Error("expected non-nil hbCancel after idempotent start")
	}
	// Stop heartbeat.
	entry.stopHeartbeatLocked()
	if entry.hbCancel != nil {
		t.Error("expected nil hbCancel after stop")
	}
	// Stop again: idempotent.
	entry.stopHeartbeatLocked()
	if entry.hbCancel != nil {
		t.Error("expected nil hbCancel after idempotent stop")
	}
	entry.mu.Unlock()
}
