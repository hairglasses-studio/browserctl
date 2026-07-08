// Package browserctl — CDPConn: a goroutine-safe CDP session over a single
// WebSocket connection using flatten mode. One CDPConn multiplexes multiple
// page sessions via Target.attachToTarget with flatten=true, routing responses
// by {id, sessionId} and events by {method, sessionId}.
//
// # Transport
//
// golang.org/x/net/websocket is already in go.mod; no new dependencies are
// added. The browser WebSocket URL is fetched from /json/version at dial time.
//
// # Flatten mode
//
// With flatten=true, every CDP message on the wire includes an optional
// "sessionId" field. Commands to a page session set sessionId; the response
// carries the same sessionId. Events from page sessions also carry sessionId.
// A single WebSocket connection therefore handles the browser target and all
// attached page sessions simultaneously.
//
// # Lifecycle
//
// NewCDPConn opens the connection and starts a read-pump goroutine. The caller
// is responsible for cancelling the context to close the connection and stop
// the pump. All pending Call()s are unblocked with an error on close.

package browserctl

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/websocket"
)

// Timeout constants for CDP operations.
const (
	cdpDialTimeout       = 5 * time.Second
	cdpCallTimeout       = 10 * time.Second
	cdpNavTimeout        = 30 * time.Second
	cdpFileInputTimeout  = 10 * time.Second
	cdpVersionFetchLimit = 4096
)

// CDPConn is a goroutine-safe CDP session multiplexer over a single WebSocket
// connection using flatten mode. The zero value is not usable; construct with
// NewCDPConn.
type CDPConn struct {
	ws        *websocket.Conn
	nextID    atomic.Int64
	pending   sync.Map // map[corrKey]*cdpPending
	subs      sync.Map // map[string][]cdpSubscription  (key = "sessionId:method" or ":method" for browser)
	subsMu    sync.Mutex
	closeCh   chan struct{}
	closeOnce sync.Once
}

type corrKey struct {
	id        int64
	sessionID string
}

type cdpPending struct {
	ch chan cdpResponse
}

type cdpResponse struct {
	result json.RawMessage
	err    error
}

type cdpSubscription struct {
	id int64
	fn func(json.RawMessage)
}

// wireMsg is the minimal CDP wire message structure.
type wireMsg struct {
	ID        int64           `json:"id,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *wireError      `json:"error,omitempty"`
}

type wireError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// NewCDPConn connects to Chrome at endpoint (e.g. "http://127.0.0.1:9222"),
// fetches /json/version to get the browser WebSocket URL, and opens the WS in
// flatten mode. The context controls the lifetime of the connection; cancelling
// ctx closes the WS and terminates all pending calls.
func NewCDPConn(ctx context.Context, endpoint string) (*CDPConn, error) {
	endpoint = CanonicalizeCDPEndpoint(endpoint)
	if endpoint == "" {
		endpoint = DefaultChromeCDPEndpoint
	}

	// Fetch /json/version to get the browser-level WebSocket URL.
	wsURL, err := fetchBrowserWSURL(ctx, endpoint)
	if err != nil {
		return nil, fmt.Errorf("cdpconn: fetch browser ws url: %w", err)
	}

	cfg, err := websocket.NewConfig(wsURL, "http://localhost")
	if err != nil {
		return nil, fmt.Errorf("cdpconn: ws config: %w", err)
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, cdpDialTimeout)
	defer dialCancel()

	var ws *websocket.Conn
	dialDone := make(chan error, 1)
	go func() {
		cfg.Dialer = &net.Dialer{Timeout: cdpDialTimeout}
		conn, dialErr := websocket.DialConfig(cfg)
		ws = conn
		dialDone <- dialErr
	}()
	select {
	case err = <-dialDone:
	case <-dialCtx.Done():
		err = dialCtx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("cdpconn: ws dial %s: %w", wsURL, err)
	}

	c := &CDPConn{
		ws:      ws,
		closeCh: make(chan struct{}),
	}

	go c.readPump()

	// Stop the pump when the caller's context is cancelled.
	go func() {
		select {
		case <-ctx.Done():
			c.closeOnce.Do(func() {
				close(c.closeCh)
				_ = ws.Close()
			})
		case <-c.closeCh:
		}
	}()

	return c, nil
}

// fetchBrowserWSURL calls /json/version and returns the webSocketDebuggerUrl.
func fetchBrowserWSURL(ctx context.Context, endpoint string) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet,
		strings.TrimRight(endpoint, "/")+"/json/version", nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("GET /json/version: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, cdpVersionFetchLimit))
	if err != nil {
		return "", err
	}
	var v struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return "", fmt.Errorf("parse /json/version: %w", err)
	}
	if v.WebSocketDebuggerURL == "" {
		return "", fmt.Errorf("no webSocketDebuggerUrl in /json/version response")
	}
	return v.WebSocketDebuggerURL, nil
}

// readPump reads all incoming WebSocket frames and dispatches them.
// It handles fragmented large responses (e.g. Page.captureScreenshot returns
// multi-frame JSON) by accumulating frames until valid JSON is obtained.
func (c *CDPConn) readPump() {
	// accumulator holds partial frames until a complete JSON message is assembled.
	var accumulator []byte
	buf := make([]byte, 4<<20) // 4MB per read

	for {
		select {
		case <-c.closeCh:
			c.drainPending(fmt.Errorf("cdpconn: connection closed"))
			return
		default:
		}
		_ = c.ws.SetReadDeadline(time.Now().Add(30 * time.Second))
		n, err := c.ws.Read(buf)
		if err != nil {
			select {
			case <-c.closeCh:
				c.drainPending(fmt.Errorf("cdpconn: connection closed"))
			default:
				c.drainPending(fmt.Errorf("cdpconn: read error: %w", err))
				c.closeOnce.Do(func() {
					close(c.closeCh)
					_ = c.ws.Close()
				})
			}
			return
		}

		// Append this frame to the accumulator.
		accumulator = append(accumulator, buf[:n]...)

		// Try to parse the accumulator as JSON. Chrome may fragment large
		// responses (e.g. screenshots) across multiple WebSocket frames.
		// Keep accumulating until we have valid JSON.
		var msg wireMsg
		if err := json.Unmarshal(accumulator, &msg); err != nil {
			// Not yet complete JSON — wait for more frames.
			// Guard against runaway accumulation (64MB max).
			if len(accumulator) > 64<<20 {
				accumulator = nil
			}
			continue
		}
		// Successfully parsed — reset accumulator for the next message.
		accumulator = nil

		if msg.ID != 0 {
			// Response to a Call.
			key := corrKey{id: msg.ID, sessionID: msg.SessionID}
			if v, ok := c.pending.LoadAndDelete(key); ok {
				p := v.(*cdpPending)
				if msg.Error != nil {
					p.ch <- cdpResponse{err: fmt.Errorf("CDP error %d: %s", msg.Error.Code, msg.Error.Message)}
				} else {
					p.ch <- cdpResponse{result: msg.Result}
				}
			}
		} else if msg.Method != "" {
			// Event.
			subKey := msg.SessionID + ":" + msg.Method
			c.dispatchEvent(subKey, msg.Params)
			// Also dispatch to wildcard session listeners (session="" prefix).
			if msg.SessionID != "" {
				c.dispatchEvent(":"+msg.Method, msg.Params)
			}
		}
	}
}

func (c *CDPConn) drainPending(err error) {
	c.pending.Range(func(k, v any) bool {
		p := v.(*cdpPending)
		select {
		case p.ch <- cdpResponse{err: err}:
		default:
		}
		c.pending.Delete(k)
		return true
	})
}

func (c *CDPConn) dispatchEvent(subKey string, params json.RawMessage) {
	c.subsMu.Lock()
	v, ok := c.subs.Load(subKey)
	c.subsMu.Unlock()
	if !ok {
		return
	}
	for _, sub := range v.([]cdpSubscription) {
		go sub.fn(params)
	}
}

// Call sends a CDP command and waits for its response. Thread-safe.
// method is the CDP domain.method (e.g. "Runtime.evaluate").
// params is marshalled to JSON; result is unmarshalled from the response.
// An empty sessionID targets the browser session.
// Returns error on CDP-level errors, network errors, or context cancellation.
func (c *CDPConn) Call(ctx context.Context, method string, params any, result any) error {
	return c.callWithSession(ctx, "", method, params, result)
}

// callWithSession sends a command scoped to a particular page sessionId.
func (c *CDPConn) callWithSession(ctx context.Context, sessionID, method string, params any, result any) error {
	id := c.nextID.Add(1)

	var paramsRaw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return fmt.Errorf("marshal params: %w", err)
		}
		paramsRaw = b
	} else {
		paramsRaw = json.RawMessage("{}")
	}

	msg := struct {
		ID        int64           `json:"id"`
		SessionID string          `json:"sessionId,omitempty"`
		Method    string          `json:"method"`
		Params    json.RawMessage `json:"params"`
	}{
		ID:        id,
		SessionID: sessionID,
		Method:    method,
		Params:    paramsRaw,
	}
	msgBytes, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal message: %w", err)
	}

	key := corrKey{id: id, sessionID: sessionID}
	pending := &cdpPending{ch: make(chan cdpResponse, 1)}
	c.pending.Store(key, pending)

	select {
	case <-c.closeCh:
		c.pending.Delete(key)
		return fmt.Errorf("cdpconn: connection closed before send")
	default:
	}

	_ = c.ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.ws.Write(msgBytes); err != nil {
		c.pending.Delete(key)
		return fmt.Errorf("cdpconn: write: %w", err)
	}

	select {
	case resp := <-pending.ch:
		if resp.err != nil {
			return resp.err
		}
		if result != nil && len(resp.result) > 0 {
			if err := json.Unmarshal(resp.result, result); err != nil {
				return fmt.Errorf("unmarshal result: %w", err)
			}
		}
		return nil
	case <-ctx.Done():
		c.pending.Delete(key)
		return ctx.Err()
	case <-c.closeCh:
		c.pending.Delete(key)
		return fmt.Errorf("cdpconn: connection closed while waiting for response")
	}
}

// On registers a listener for CDP events with the given method name.
// Returns a cancel func; call it to deregister the listener.
// Multiple listeners for the same method are all called (each in its own goroutine).
// sessionID="" listens on the browser session; supply a sessionID to scope to a page.
func (c *CDPConn) On(sessionID, method string, fn func(params json.RawMessage)) (cancel func()) {
	subKey := sessionID + ":" + method
	subID := c.nextID.Add(1)
	sub := cdpSubscription{id: subID, fn: fn}

	c.subsMu.Lock()
	defer c.subsMu.Unlock()
	existing, _ := c.subs.Load(subKey)
	var subs []cdpSubscription
	if existing != nil {
		subs = append([]cdpSubscription{}, existing.([]cdpSubscription)...)
	}
	subs = append(subs, sub)
	c.subs.Store(subKey, subs)

	return func() {
		c.subsMu.Lock()
		defer c.subsMu.Unlock()
		v, ok := c.subs.Load(subKey)
		if !ok {
			return
		}
		old := v.([]cdpSubscription)
		next := make([]cdpSubscription, 0, len(old))
		for _, s := range old {
			if s.id != subID {
				next = append(next, s)
			}
		}
		if len(next) == 0 {
			c.subs.Delete(subKey)
		} else {
			c.subs.Store(subKey, next)
		}
	}
}

// AttachToPage attaches to a page target (tab) in flatten mode and returns a
// PageSession whose Call/On methods scope to that page's sessionId.
func (c *CDPConn) AttachToPage(ctx context.Context, targetID string) (*PageSession, error) {
	var resp struct {
		SessionID string `json:"sessionId"`
	}
	if err := c.Call(ctx, "Target.attachToTarget", map[string]any{
		"targetId": targetID,
		"flatten":  true,
	}, &resp); err != nil {
		return nil, fmt.Errorf("attachToPage %s: %w", targetID, err)
	}
	if resp.SessionID == "" {
		return nil, fmt.Errorf("attachToPage: empty sessionId returned")
	}
	ps := &PageSession{conn: c, sessionID: resp.SessionID, targetID: targetID}
	// Auto-accept dialogs by default.
	ps.OnDialog(nil)
	return ps, nil
}

// GetTargets returns all CDP targets (tabs) from the browser.
func (c *CDPConn) GetTargets(ctx context.Context) ([]CDPTarget, error) {
	var resp struct {
		TargetInfos []CDPTarget `json:"targetInfos"`
	}
	if err := c.Call(ctx, "Target.getTargets", map[string]any{}, &resp); err != nil {
		return nil, fmt.Errorf("Target.getTargets: %w", err)
	}
	return resp.TargetInfos, nil
}

// CDPTarget is a CDP target descriptor.
type CDPTarget struct {
	TargetID string `json:"targetId"`
	Type     string `json:"type"`
	Title    string `json:"title"`
	URL      string `json:"url"`
}

// FindPageByURLSubstring returns the targetID of the first page target whose
// URL contains substr, or ("", ErrNoTarget) if not found. Useful for
// re-attaching to a known site's tab (e.g. an inbox or dashboard) instead of
// whatever tab happens to be active.
func (c *CDPConn) FindPageByURLSubstring(ctx context.Context, substr string) (string, error) {
	targets, err := c.GetTargets(ctx)
	if err != nil {
		return "", err
	}
	for _, t := range targets {
		if t.Type == "page" && strings.Contains(t.URL, substr) {
			return t.TargetID, nil
		}
	}
	return "", ErrNoTarget
}

// FindAnyPage returns the targetID of the first page target.
func (c *CDPConn) FindAnyPage(ctx context.Context) (string, error) {
	targets, err := c.GetTargets(ctx)
	if err != nil {
		return "", err
	}
	for _, t := range targets {
		if t.Type == "page" {
			return t.TargetID, nil
		}
	}
	return "", ErrNoTarget
}

// CreateTarget opens a new browser tab at url and returns the target ID.
func (c *CDPConn) CreateTarget(ctx context.Context, url string) (string, error) {
	var resp struct {
		TargetID string `json:"targetId"`
	}
	if err := c.Call(ctx, "Target.createTarget", map[string]any{"url": url}, &resp); err != nil {
		return "", fmt.Errorf("Target.createTarget: %w", err)
	}
	if resp.TargetID == "" {
		return "", fmt.Errorf("Target.createTarget: empty targetId in response")
	}
	return resp.TargetID, nil
}

// ErrNoTarget is returned when no matching CDP target is found.
var ErrNoTarget = fmt.Errorf("cdpconn: no matching target found")

// Close closes the connection.
func (c *CDPConn) Close() {
	c.closeOnce.Do(func() {
		close(c.closeCh)
		_ = c.ws.Close()
	})
}
