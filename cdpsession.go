// cdpsession.go — per-user CDPConn + PageSession singleton management.
//
// GetCDPPageSessionForUser returns a lazily-initialized, per-user CDPConn
// attached to the first page target found in Chrome. The session is cached
// per-user and re-created if the underlying connection is closed.
//
// This is the entry point for autopilot_live.go's CDP-first helper functions.
// It does NOT replace or touch the Playwright Session pool (globalSessions).

package browserctl

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

const (
	cdpHeartbeatInterval = 30 * time.Second
	cdpHeartbeatProbeTO  = 3 * time.Second
	cdpHeartbeatReloadTO = 10 * time.Second
	cdpHeartbeatReopenTO = 15 * time.Second
	cdpHeartbeatReconnTO = 10 * time.Second
)

var (
	cdpUserSessions   = make(map[string]*cdpUserSession)
	cdpUserSessionsMu sync.Mutex
)

type cdpUserSession struct {
	mu       sync.Mutex
	conn     *CDPConn
	page     *PageSession
	user     string
	hbCancel context.CancelFunc
}

// GetCDPPageSessionForUser returns the cached *PageSession for the given user,
// creating a new CDPConn and attaching to the first available page if needed.
//
// Returns ErrCDPFallback if Chrome is unreachable, so callers can fall back
// to Playwright.
func GetCDPPageSessionForUser(ctx context.Context, user string) (*PageSession, error) {
	cdpUserSessionsMu.Lock()
	entry, ok := cdpUserSessions[user]
	if !ok {
		entry = &cdpUserSession{user: user}
		cdpUserSessions[user] = entry
	}
	cdpUserSessionsMu.Unlock()

	return entry.getOrCreate(ctx)
}

func (s *cdpUserSession) getOrCreate(ctx context.Context) (*PageSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.conn != nil && s.page != nil {
		checkCtx, cancel := context.WithTimeout(ctx, 1*time.Second)
		defer cancel()
		if err := s.page.Eval(checkCtx, "1", nil); err == nil {
			return s.page, nil
		}
		s.stopHeartbeatLocked()
		s.conn.Close()
		s.conn = nil
		s.page = nil
	}

	cfg := DefaultConfigForUser(s.user)
	endpoint := cfg.CDPEndpoint
	if endpoint == "" {
		return nil, ErrCDPFallback
	}

	conn, err := NewCDPConn(ctx, endpoint)
	if err != nil {
		return nil, fmt.Errorf("%w: dial %s: %v", ErrCDPFallback, endpoint, err)
	}

	targetID, err := conn.FindAnyPage(ctx)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("%w: find page: %v", ErrCDPFallback, err)
	}

	page, err := conn.AttachToPage(ctx, targetID)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("%w: attach to page: %v", ErrCDPFallback, err)
	}

	s.conn = conn
	s.page = page
	s.startHeartbeatLocked()
	return page, nil
}

func (s *cdpUserSession) startHeartbeatLocked() {
	if s.hbCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.hbCancel = cancel
	go s.runHeartbeat(ctx)
}

func (s *cdpUserSession) stopHeartbeatLocked() {
	if s.hbCancel != nil {
		s.hbCancel()
		s.hbCancel = nil
	}
}

func (s *cdpUserSession) runHeartbeat(ctx context.Context) {
	ticker := time.NewTicker(cdpHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.heartbeatTick(ctx)
		}
	}
}

func (s *cdpUserSession) heartbeatTick(ctx context.Context) {
	s.mu.Lock()
	conn := s.conn
	page := s.page
	s.mu.Unlock()

	if conn == nil || page == nil {
		return
	}

	probeCtx, cancel := context.WithTimeout(ctx, cdpHeartbeatProbeTO)
	defer cancel()
	if err := page.Eval(probeCtx, "1", nil); err == nil {
		return
	}

	slog.Warn("cdpsession: heartbeat probe failed, starting recover ladder", "user", s.user)
	s.recoverLadder(ctx, conn, page)
}

// recoverLadder attempts to restore a healthy session through four escalating steps:
// (a) Page.reload + re-probe; (b) close/reopen a tab; (c) reconnect; (d) clear.
func (s *cdpUserSession) recoverLadder(ctx context.Context, probeConn *CDPConn, probePage *PageSession) {
	reloadCtx, reloadCancel := context.WithTimeout(ctx, cdpHeartbeatReloadTO)
	defer reloadCancel()
	if err := probePage.Reload(reloadCtx, false); err == nil {
		probeCtx, probeCancel := context.WithTimeout(ctx, cdpHeartbeatProbeTO)
		defer probeCancel()
		if evalErr := probePage.Eval(probeCtx, "1", nil); evalErr == nil {
			slog.Info("cdpsession: recover (a) reload succeeded", "user", s.user)
			return
		}
	}
	slog.Warn("cdpsession: recover (a) reload failed, trying (b) reopen tab", "user", s.user)

	reopenCtx, reopenCancel := context.WithTimeout(ctx, cdpHeartbeatReopenTO)
	defer reopenCancel()
	if newPage := s.reopenAnyTab(reopenCtx, probeConn); newPage != nil {
		s.mu.Lock()
		s.page = newPage
		s.mu.Unlock()
		slog.Info("cdpsession: recover (b) reopen tab succeeded", "user", s.user)
		return
	}
	slog.Warn("cdpsession: recover (b) reopen tab failed, trying (c) reconnect", "user", s.user)

	if s.tryReconnect(ctx, probeConn, probePage) {
		slog.Info("cdpsession: recover (c) reconnect succeeded", "user", s.user)
		return
	}
	slog.Warn("cdpsession: recover (c) reconnect failed, clearing session (d)", "user", s.user)

	s.mu.Lock()
	if s.conn == probeConn {
		s.stopHeartbeatLocked()
		s.conn.Close()
		s.conn = nil
		s.page = nil
	}
	s.mu.Unlock()
}

// reopenAnyTab finds an existing page tab to re-attach to, or creates a new
// blank tab if none exists. Used by the heartbeat recovery ladder's (b) step
// after a Page.reload probe fails: rather than assuming any particular site
// or URL, it re-attaches to whatever tab is already open, falling back to a
// fresh about:blank tab so the session has something to attach to.
func (s *cdpUserSession) reopenAnyTab(ctx context.Context, conn *CDPConn) *PageSession {
	if targetID, err := conn.FindAnyPage(ctx); err == nil {
		if page, err := conn.AttachToPage(ctx, targetID); err == nil {
			return page
		}
	}
	targetID, err := conn.CreateTarget(ctx, "about:blank")
	if err != nil {
		slog.Debug("cdpsession: CreateTarget for new tab failed", "err", err)
		return nil
	}
	page, err := conn.AttachToPage(ctx, targetID)
	if err != nil {
		slog.Debug("cdpsession: AttachToPage for new tab failed", "err", err)
		return nil
	}
	return page
}

// tryReconnect dials a fresh CDPConn and updates the session. Returns true on success.
func (s *cdpUserSession) tryReconnect(ctx context.Context, oldConn *CDPConn, _ *PageSession) bool {
	cfg := DefaultConfigForUser(s.user)
	endpoint := cfg.CDPEndpoint
	if endpoint == "" {
		return false
	}

	reconnCtx, cancel := context.WithTimeout(ctx, cdpHeartbeatReconnTO)
	defer cancel()

	conn, err := NewCDPConn(reconnCtx, endpoint)
	if err != nil {
		slog.Debug("cdpsession: reconnect dial failed", "endpoint", endpoint, "err", err)
		return false
	}

	targetID, err := conn.FindAnyPage(reconnCtx)
	if err != nil {
		conn.Close()
		slog.Debug("cdpsession: reconnect FindAnyPage failed", "err", err)
		return false
	}

	page, err := conn.AttachToPage(reconnCtx, targetID)
	if err != nil {
		conn.Close()
		slog.Debug("cdpsession: reconnect AttachToPage failed", "err", err)
		return false
	}

	s.mu.Lock()
	if s.conn == oldConn {
		oldConn.Close()
		s.conn = conn
		s.page = page
	} else {
		conn.Close()
	}
	s.mu.Unlock()
	return true
}

// ErrCDPFallback is the sentinel error that autopilot_live.go and other callers
// use to decide "native CDP path unavailable, fall back to Playwright".
var ErrCDPFallback = fmt.Errorf("cdp-fallback: CDP endpoint not available")
