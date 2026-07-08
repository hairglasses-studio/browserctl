// Package cdptest provides a lightweight fake Chrome DevTools Protocol server
// for hermetic unit tests. It speaks enough CDP over HTTP and WebSocket to let
// callers test code that probes /json/version, /json/list, and sends CDP
// commands like Target.attachToTarget, Runtime.evaluate, Network.getAllCookies,
// and Page.navigate without a live Chrome process.
//
// Usage:
//
//	srv := cdptest.NewServer(t, cdptest.Fixtures{
//	    "Runtime.evaluate": json.RawMessage(`{"result":{"type":"boolean","value":true}}`),
//	    "Network.getAllCookies": json.RawMessage(`{"cookies":[{"name":"session","value":"TOKEN","domain":".example.com","httpOnly":true}]}`),
//	})
//	defer srv.Close()
//	// srv.URL is an http:// base URL suitable for BROWSERCTL_CDP.
//
// Fixture handlers take precedence over built-in replies; unmatched methods
// return an empty-result CDP response so tests do not panic on unexpected calls.
//
// The WS session emitted by /json/list accepts CDP messages, routes them through
// fixtures, and sends back properly-formatted CDP result envelopes on the same
// connection. Page.navigate also synthesises Page.frameNavigated and
// Page.lifecycleEvent events.
package cdptest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"golang.org/x/net/websocket"
)

// Fixtures maps CDP method names to canned result payloads (the "result" field
// in the CDP response envelope). Use json.RawMessage so tests supply structured
// JSON literals directly.
type Fixtures map[string]json.RawMessage

// HandlerFunc is an escape hatch for tests that need dynamic behaviour. It
// receives the full CDP request params and returns the result payload. If
// HandlerFunc is nil for a method the static Fixtures map is consulted instead.
type HandlerFunc func(params json.RawMessage) json.RawMessage

// Server is a fake CDP server built on httptest. It is goroutine-safe.
type Server struct {
	// URL is the http:// base URL (e.g. "http://127.0.0.1:PORT").
	// Pass as BROWSERCTL_CDP or the endpoint argument.
	URL string

	mu       sync.RWMutex
	fixtures Fixtures
	handlers map[string]HandlerFunc

	ts *httptest.Server
}

// cdpRequest is the structure of a CDP command message over WebSocket.
type cdpRequest struct {
	ID        int             `json:"id"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
}

// cdpResponse is the structure of a CDP result message over WebSocket.
type cdpResponse struct {
	ID        int             `json:"id"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *cdpError       `json:"error,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
}

// cdpEvent is an unsolicited CDP event pushed to the client.
type cdpEvent struct {
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params"`
	SessionID string          `json:"sessionId,omitempty"`
}

type cdpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// NewServer starts a fake CDP server. The server is automatically closed when
// t.Cleanup runs. Pass a nil Fixtures map if you only use SetHandler.
func NewServer(t *testing.T, fixtures Fixtures) *Server {
	t.Helper()
	s := &Server{
		fixtures: fixtures,
		handlers: make(map[string]HandlerFunc),
	}
	if s.fixtures == nil {
		s.fixtures = Fixtures{}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", s.handleVersion)
	mux.HandleFunc("/json/list", s.handleList)
	mux.HandleFunc("/json", s.handleList) // alias

	// WebSocket handlers via golang.org/x/net/websocket.Handler.
	mux.Handle("/devtools/page/", websocket.Handler(s.handleWS))
	mux.Handle("/devtools/browser/", websocket.Handler(s.handleWS))

	s.ts = httptest.NewServer(mux)
	s.URL = s.ts.URL
	t.Cleanup(s.ts.Close)
	return s
}

// SetFixture adds or overwrites a canned result for the given CDP method.
// Safe to call concurrently with server requests.
func (s *Server) SetFixture(method string, result json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fixtures[method] = result
}

// SetHandler registers a dynamic handler for a CDP method. Handlers take
// priority over static fixtures. Pass nil to remove a handler.
func (s *Server) SetHandler(method string, fn HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fn == nil {
		delete(s.handlers, method)
	} else {
		s.handlers[method] = fn
	}
}

// Close shuts down the underlying httptest server.
func (s *Server) Close() { s.ts.Close() }

// ─── HTTP handlers ────────────────────────────────────────────────────────────

// versionPayload is the JSON body returned by /json/version.
type versionPayload struct {
	Browser              string `json:"Browser"`
	ProtocolVersion      string `json:"Protocol-Version"`
	UserAgent            string `json:"User-Agent"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	// Real Chrome always reports a ws:// (or wss://) webSocketDebuggerUrl,
	// never http(s)://. Callers that go through the real dial path (e.g.
	// browserctl.NewCDPConn's fetchBrowserWSURL) construct a websocket.Config
	// straight from this value, which rejects any other scheme.
	wsURL := "ws" + strings.TrimPrefix(s.URL, "http") + "/devtools/browser/fake-browser-id"
	payload := versionPayload{
		Browser:              "Chrome/120.0.0.0",
		ProtocolVersion:      "1.3",
		UserAgent:            "Mozilla/5.0 (cdptest fake)",
		WebSocketDebuggerURL: wsURL,
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

// targetPayload is one entry in /json/list.
type targetPayload struct {
	Description          string `json:"description"`
	DevtoolsFrontendURL  string `json:"devtoolsFrontendUrl"`
	ID                   string `json:"id"`
	Title                string `json:"title"`
	Type                 string `json:"type"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	targets := []targetPayload{
		{
			Description:          "fake page tab",
			ID:                   "fake-page-id",
			Title:                "Example",
			Type:                 "page",
			URL:                  "https://www.example.com/",
			WebSocketDebuggerURL: s.URL + "/devtools/page/fake-page-id",
		},
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(targets)
}

// ─── WebSocket handler ────────────────────────────────────────────────────────

// handleWS handles an incoming WebSocket CDP session. It reads CDP requests,
// dispatches them through fixtures/handlers, and writes CDP responses back.
func (s *Server) handleWS(ws *websocket.Conn) {
	for {
		var data []byte
		if err := websocket.Message.Receive(ws, &data); err != nil {
			return
		}

		var req cdpRequest
		if err := json.Unmarshal(data, &req); err != nil {
			continue
		}

		result := s.dispatch(req.Method, req.Params)

		resp := cdpResponse{
			ID:        req.ID,
			Result:    result,
			SessionID: req.SessionID,
		}
		b, _ := json.Marshal(resp)
		if err := websocket.Message.Send(ws, string(b)); err != nil {
			return
		}

		// Synthesise lifecycle events for navigation so callers can test
		// WaitForNavigation patterns.
		if req.Method == "Page.navigate" {
			s.emitNavigationEvents(ws, req.SessionID)
		}
		// For Target.attachToTarget, emit a targetAttached event so flatten-mode
		// tests can observe the session attachment.
		if req.Method == "Target.attachToTarget" {
			s.emitTargetAttached(ws, req.SessionID, req.Params)
		}
	}
}

// ─── dispatch ────────────────────────────────────────────────────────────────

// dispatch resolves a CDP method to its result payload.
func (s *Server) dispatch(method string, params json.RawMessage) json.RawMessage {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Dynamic handler wins over static fixture.
	if fn, ok := s.handlers[method]; ok {
		return fn(params)
	}
	if result, ok := s.fixtures[method]; ok {
		return result
	}
	return builtinResult(method)
}

// builtinResult provides minimal built-in responses for common CDP methods so
// tests that don't explicitly fixture them still get sensible behaviour.
func builtinResult(method string) json.RawMessage {
	switch method {
	case "Target.getTargets":
		return json.RawMessage(`{"targetInfos":[{"targetId":"fake-page-id","type":"page","title":"Example","url":"https://www.example.com/","attached":false}]}`)
	case "Target.attachToTarget":
		return json.RawMessage(`{"sessionId":"fake-session-id"}`)
	case "Runtime.evaluate":
		return json.RawMessage(`{"result":{"type":"undefined"}}`)
	case "Network.getAllCookies":
		return json.RawMessage(`{"cookies":[]}`)
	case "Page.navigate":
		return json.RawMessage(`{"frameId":"fake-frame-id"}`)
	case "Page.enable", "Network.enable", "Runtime.enable", "Page.setLifecycleEventsEnabled":
		return json.RawMessage(`{}`)
	default:
		return json.RawMessage(`{}`)
	}
}

// ─── event emitters ──────────────────────────────────────────────────────────

// emitNavigationEvents sends the Page.frameNavigated and Page.lifecycleEvent
// events that a CDPConn implementation would listen for after navigation.
func (s *Server) emitNavigationEvents(ws *websocket.Conn, sessionID string) {
	events := []cdpEvent{
		{
			Method:    "Page.frameNavigated",
			Params:    json.RawMessage(`{"frame":{"id":"fake-frame-id","url":"https://www.example.com/","mimeType":"text/html"},"type":"Navigation"}`),
			SessionID: sessionID,
		},
		{
			Method:    "Page.lifecycleEvent",
			Params:    json.RawMessage(`{"frameId":"fake-frame-id","name":"load","timestamp":1234567890}`),
			SessionID: sessionID,
		},
	}
	for _, ev := range events {
		b, _ := json.Marshal(ev)
		_ = websocket.Message.Send(ws, string(b))
	}
}

// emitTargetAttached notifies the client of a new session attachment.
func (s *Server) emitTargetAttached(ws *websocket.Conn, sessionID string, _ json.RawMessage) {
	ev := cdpEvent{
		Method: "Target.attachedToTarget",
		Params: json.RawMessage(fmt.Sprintf(
			`{"sessionId":%q,"targetInfo":{"targetId":"fake-page-id","type":"page","url":"https://www.example.com/","title":"Example"}}`,
			sessionID,
		)),
	}
	b, _ := json.Marshal(ev)
	_ = websocket.Message.Send(ws, string(b))
}
