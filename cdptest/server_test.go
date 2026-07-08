package cdptest_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/hairglasses-studio/browserctl/cdptest"
)

// ─── /json/version ───────────────────────────────────────────────────────────

func TestServer_JsonVersion(t *testing.T) {
	srv := cdptest.NewServer(t, nil)

	resp, err := http.Get(srv.URL + "/json/version")
	if err != nil {
		t.Fatalf("GET /json/version: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	var payload struct {
		Browser              string `json:"Browser"`
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if payload.Browser == "" {
		t.Fatal("Browser field is empty")
	}
	// Real Chrome always reports a ws:// scheme here, never http(s)://; the
	// fake server mirrors that so callers exercising the real dial path (via
	// NewCDPConn's fetchBrowserWSURL) see realistic behavior.
	wantPrefix := "ws" + strings.TrimPrefix(srv.URL, "http")
	if !strings.HasPrefix(payload.WebSocketDebuggerURL, wantPrefix) {
		t.Fatalf("webSocketDebuggerUrl %q does not start with %q", payload.WebSocketDebuggerURL, wantPrefix)
	}
}

// ─── /json/list ──────────────────────────────────────────────────────────────

func TestServer_JsonList(t *testing.T) {
	srv := cdptest.NewServer(t, nil)

	resp, err := http.Get(srv.URL + "/json/list")
	if err != nil {
		t.Fatalf("GET /json/list: %v", err)
	}
	defer resp.Body.Close()

	var targets []struct {
		Type                 string `json:"type"`
		URL                  string `json:"url"`
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&targets); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(targets) == 0 {
		t.Fatal("expected at least one target")
	}
	if targets[0].Type != "page" {
		t.Fatalf("target type = %q, want page", targets[0].Type)
	}
	if targets[0].WebSocketDebuggerURL == "" {
		t.Fatal("target WebSocketDebuggerUrl is empty")
	}
}

// ─── WebSocket: built-in Runtime.evaluate ────────────────────────────────────

func TestServer_WS_BuiltinRuntimeEvaluate(t *testing.T) {
	srv := cdptest.NewServer(t, nil)
	wsURL := "ws" + srv.URL[len("http"):] + "/devtools/page/test"

	ws, err := dialWS(t, wsURL)
	if err != nil {
		t.Fatalf("websocket dial: %v", err)
	}
	defer ws.Close()

	req := map[string]any{
		"id":     1,
		"method": "Runtime.evaluate",
		"params": map[string]any{"expression": "1+1"},
	}
	b, _ := json.Marshal(req)
	if err := websocket.Message.Send(ws, string(b)); err != nil {
		t.Fatalf("write: %v", err)
	}

	ws.SetDeadline(time.Now().Add(2 * time.Second))
	var data string
	if err := websocket.Message.Receive(ws, &data); err != nil {
		t.Fatalf("read: %v", err)
	}
	var resp struct {
		ID     int             `json:"id"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal([]byte(data), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.ID != 1 {
		t.Fatalf("id = %d, want 1", resp.ID)
	}
	if resp.Result == nil {
		t.Fatal("result is nil")
	}
}

// ─── WebSocket: fixture override ─────────────────────────────────────────────

func TestServer_WS_FixtureOverride(t *testing.T) {
	srv := cdptest.NewServer(t, cdptest.Fixtures{
		"Runtime.evaluate": json.RawMessage(`{"result":{"type":"boolean","value":true}}`),
	})
	wsURL := "ws" + srv.URL[len("http"):] + "/devtools/page/test"

	ws, err := dialWS(t, wsURL)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer ws.Close()

	req := map[string]any{"id": 2, "method": "Runtime.evaluate", "params": map[string]any{"expression": "true"}}
	b, _ := json.Marshal(req)
	_ = websocket.Message.Send(ws, string(b))

	ws.SetDeadline(time.Now().Add(2 * time.Second))
	var data string
	_ = websocket.Message.Receive(ws, &data)

	var resp struct {
		Result struct {
			Result struct {
				Value bool `json:"value"`
			} `json:"result"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(data), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.Result.Result.Value {
		t.Fatalf("expected value=true from fixture, got false; raw=%s", data)
	}
}

// ─── WebSocket: cookie fixture ────────────────────────────────────────────────

func TestServer_WS_CookieFixture(t *testing.T) {
	cookieJSON := json.RawMessage(`{"cookies":[{"name":"session","value":"TOKEN123","domain":".example.com","httpOnly":true}]}`)
	srv := cdptest.NewServer(t, cdptest.Fixtures{
		"Network.getAllCookies": cookieJSON,
	})

	wsURL := "ws" + srv.URL[len("http"):] + "/devtools/page/test"
	ws, err := dialWS(t, wsURL)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer ws.Close()

	req := map[string]any{"id": 3, "method": "Network.getAllCookies"}
	b, _ := json.Marshal(req)
	_ = websocket.Message.Send(ws, string(b))

	ws.SetDeadline(time.Now().Add(2 * time.Second))
	var data string
	_ = websocket.Message.Receive(ws, &data)

	var resp struct {
		Result struct {
			Cookies []struct {
				Name     string `json:"name"`
				Value    string `json:"value"`
				HTTPOnly bool   `json:"httpOnly"`
			} `json:"cookies"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(data), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Result.Cookies) != 1 {
		t.Fatalf("cookies len = %d, want 1", len(resp.Result.Cookies))
	}
	if resp.Result.Cookies[0].Name != "session" {
		t.Fatalf("cookie name = %q, want session", resp.Result.Cookies[0].Name)
	}
	if resp.Result.Cookies[0].Value != "TOKEN123" {
		t.Fatalf("cookie value = %q, want TOKEN123", resp.Result.Cookies[0].Value)
	}
	if !resp.Result.Cookies[0].HTTPOnly {
		t.Fatal("expected httpOnly=true")
	}
}

// ─── WebSocket: Page.navigate lifecycle events ────────────────────────────────

func TestServer_WS_NavigateEmitsLifecycleEvents(t *testing.T) {
	srv := cdptest.NewServer(t, nil)
	wsURL := "ws" + srv.URL[len("http"):] + "/devtools/page/test"

	ws, err := dialWS(t, wsURL)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer ws.Close()

	req := map[string]any{"id": 10, "method": "Page.navigate", "params": map[string]any{"url": "https://www.example.com/"}}
	b, _ := json.Marshal(req)
	_ = websocket.Message.Send(ws, string(b))

	// Expect 3 messages: the command result + Page.frameNavigated + Page.lifecycleEvent.
	var methods []string
	ws.SetDeadline(time.Now().Add(2 * time.Second))
	for i := 0; i < 3; i++ {
		var data string
		if err := websocket.Message.Receive(ws, &data); err != nil {
			t.Fatalf("read msg %d: %v", i, err)
		}
		var msg struct {
			ID     *int   `json:"id"`
			Method string `json:"method"`
		}
		_ = json.Unmarshal([]byte(data), &msg)
		if msg.ID != nil {
			methods = append(methods, "result")
		} else {
			methods = append(methods, msg.Method)
		}
	}

	if !sliceContains(methods, "Page.frameNavigated") {
		t.Fatalf("did not receive Page.frameNavigated; got %v", methods)
	}
	if !sliceContains(methods, "Page.lifecycleEvent") {
		t.Fatalf("did not receive Page.lifecycleEvent; got %v", methods)
	}
}

// ─── WebSocket: Target.attachToTarget ────────────────────────────────────────

func TestServer_WS_AttachToTarget(t *testing.T) {
	srv := cdptest.NewServer(t, nil)
	wsURL := "ws" + srv.URL[len("http"):] + "/devtools/browser/fake-browser-id"

	ws, err := dialWS(t, wsURL)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer ws.Close()

	req := map[string]any{
		"id":     5,
		"method": "Target.attachToTarget",
		"params": map[string]any{"targetId": "fake-page-id", "flatten": true},
	}
	b, _ := json.Marshal(req)
	_ = websocket.Message.Send(ws, string(b))

	// Read the command response.
	ws.SetDeadline(time.Now().Add(2 * time.Second))
	var data string
	if err := websocket.Message.Receive(ws, &data); err != nil {
		t.Fatalf("read: %v", err)
	}
	var resp struct {
		ID     int `json:"id"`
		Result struct {
			SessionID string `json:"sessionId"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(data), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.ID != 5 {
		t.Fatalf("response id = %d, want 5", resp.ID)
	}
	if resp.Result.SessionID == "" {
		t.Fatal("sessionId is empty")
	}
}

// ─── Dynamic handler ─────────────────────────────────────────────────────────

func TestServer_WS_DynamicHandler(t *testing.T) {
	srv := cdptest.NewServer(t, nil)

	callCount := 0
	srv.SetHandler("Runtime.evaluate", func(params json.RawMessage) json.RawMessage {
		callCount++
		return json.RawMessage(fmt.Sprintf(`{"result":{"type":"number","value":%d}}`, callCount))
	})

	wsURL := "ws" + srv.URL[len("http"):] + "/devtools/page/test"
	ws, err := dialWS(t, wsURL)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer ws.Close()

	for i := 1; i <= 3; i++ {
		req := map[string]any{"id": i, "method": "Runtime.evaluate", "params": map[string]any{"expression": "1"}}
		b, _ := json.Marshal(req)
		_ = websocket.Message.Send(ws, string(b))

		ws.SetDeadline(time.Now().Add(2 * time.Second))
		var data string
		_ = websocket.Message.Receive(ws, &data)

		var resp struct {
			Result struct {
				Result struct {
					Value int `json:"value"`
				} `json:"result"`
			} `json:"result"`
		}
		_ = json.Unmarshal([]byte(data), &resp)
		if resp.Result.Result.Value != i {
			t.Fatalf("call %d: value = %d, want %d", i, resp.Result.Result.Value, i)
		}
	}
}

// ─── CDPEndpointReachable integration ────────────────────────────────────────

// TestServer_CDPEndpointReachable verifies that the fake server satisfies the
// same /json/version probe that browserctl.CDPEndpointReachable performs. This
// confirms that injecting fakeServer.URL as BROWSERCTL_CDP will make
// CDPEndpointReachable return true without hitting a real Chrome.
func TestServer_CDPEndpointReachable(t *testing.T) {
	srv := cdptest.NewServer(t, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Replicate CDPEndpointReachable logic directly to avoid import cycle.
	// (browserctl imports nothing from cdptest; cdptest is test-only.)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/json/version", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /json/version: %v", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body) //nolint:errcheck

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		t.Fatalf("status = %d, want 2xx", resp.StatusCode)
	}
	t.Logf("CDPEndpointReachable probe => %d OK (fake server at %s)", resp.StatusCode, srv.URL)
}

// ─── SetFixture at runtime ────────────────────────────────────────────────────

func TestServer_SetFixtureAtRuntime(t *testing.T) {
	srv := cdptest.NewServer(t, nil)
	wsURL := "ws" + srv.URL[len("http"):] + "/devtools/page/test"

	// First connection: default empty cookie list.
	ws1, _ := dialWS(t, wsURL)
	req := map[string]any{"id": 1, "method": "Network.getAllCookies"}
	b, _ := json.Marshal(req)
	_ = websocket.Message.Send(ws1, string(b))
	ws1.SetDeadline(time.Now().Add(2 * time.Second))
	var data1 string
	_ = websocket.Message.Receive(ws1, &data1)
	ws1.Close()

	var resp1 struct {
		Result struct {
			Cookies []any `json:"cookies"`
		} `json:"result"`
	}
	json.Unmarshal([]byte(data1), &resp1) //nolint:errcheck

	if len(resp1.Result.Cookies) != 0 {
		t.Fatalf("expected 0 cookies before fixture, got %d", len(resp1.Result.Cookies))
	}

	// Inject fixture at runtime and re-query on a new connection.
	srv.SetFixture("Network.getAllCookies", json.RawMessage(`{"cookies":[{"name":"x","value":"y","domain":"example.com"}]}`))

	ws2, _ := dialWS(t, wsURL)
	defer ws2.Close()
	req2 := map[string]any{"id": 2, "method": "Network.getAllCookies"}
	b2, _ := json.Marshal(req2)
	_ = websocket.Message.Send(ws2, string(b2))
	ws2.SetDeadline(time.Now().Add(2 * time.Second))
	var data2 string
	_ = websocket.Message.Receive(ws2, &data2)

	var resp2 struct {
		Result struct {
			Cookies []struct{ Name string } `json:"cookies"`
		} `json:"result"`
	}
	json.Unmarshal([]byte(data2), &resp2) //nolint:errcheck

	if len(resp2.Result.Cookies) != 1 || resp2.Result.Cookies[0].Name != "x" {
		t.Fatalf("expected 1 cookie 'x' after SetFixture, got %v", resp2.Result.Cookies)
	}
}

// ─── helpers ─────────────────────────────────────────────────────────────────

// dialWS opens a WebSocket connection to wsURL using golang.org/x/net/websocket.
func dialWS(t *testing.T, wsURL string) (*websocket.Conn, error) {
	t.Helper()
	cfg, err := websocket.NewConfig(wsURL, "http://localhost")
	if err != nil {
		return nil, fmt.Errorf("ws config: %w", err)
	}
	ws, err := websocket.DialConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("ws dial: %w", err)
	}
	return ws, nil
}

func sliceContains(slice []string, s string) bool {
	for _, v := range slice {
		if v == s {
			return true
		}
	}
	return false
}
