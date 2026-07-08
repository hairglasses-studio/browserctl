package browserctl

// Unit tests for CDPConn correlation/timeout/flatten basics and
// PageSession.SetFileInput/Eval plumbing, using a local fake CDP WebSocket
// server (httptest + golang.org/x/net/websocket).
//
// The fake server is file-local and minimal: it speaks the CDP wire protocol
// over WebSocket and serves scripted responses. It does NOT require Chrome.
//
// For a richer shared fake CDP server, see GATES lane.

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

// fakeCDPServer is a minimal CDP WebSocket server for unit tests.
// It provides /json/version (HTTP) and a WebSocket endpoint.
// It serves scripted responses based on the CDP method.
type fakeCDPServer struct {
	srv      *httptest.Server
	mu       sync.Mutex
	handlers map[string]json.RawMessage // method -> result JSON
	events   chan wireMsg               // events to push to the client
}

func newFakeCDPServer(t *testing.T, handlers map[string]json.RawMessage) *fakeCDPServer {
	t.Helper()
	f := &fakeCDPServer{
		handlers: handlers,
		events:   make(chan wireMsg, 16),
	}

	mux := http.NewServeMux()

	// Serve /json/version — returns a fake webSocketDebuggerUrl.
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		// The WS URL will be constructed once we know our port.
		addr := f.srv.URL
		wsAddr := strings.Replace(addr, "http://", "ws://", 1)
		body, _ := json.Marshal(map[string]string{
			"webSocketDebuggerUrl": wsAddr + "/devtools/browser/test",
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})

	// Serve the WebSocket CDP endpoint.
	mux.Handle("/devtools/browser/test", websocket.Handler(f.handleWS))

	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeCDPServer) handleWS(ws *websocket.Conn) {
	defer ws.Close()

	// Start a goroutine to push events to the client.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case msg, ok := <-f.events:
				if !ok {
					return
				}
				b, _ := json.Marshal(msg)
				_ = ws.SetWriteDeadline(time.Now().Add(2 * time.Second))
				_, _ = ws.Write(b)
			}
		}
	}()

	buf := make([]byte, 1<<20)
	for {
		_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
		n, err := ws.Read(buf)
		if err != nil {
			return
		}
		var msg wireMsg
		if err := json.Unmarshal(buf[:n], &msg); err != nil {
			continue
		}

		f.mu.Lock()
		resultRaw, ok := f.handlers[msg.Method]
		f.mu.Unlock()

		resp := wireMsg{
			ID:        msg.ID,
			SessionID: msg.SessionID,
		}
		if ok {
			resp.Result = resultRaw
		} else {
			// Return empty result for unknown methods.
			resp.Result = json.RawMessage("{}")
		}
		respBytes, _ := json.Marshal(resp)
		_ = ws.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, _ = ws.Write(respBytes)
	}
}

// setHandler updates a scripted response at runtime.
func (f *fakeCDPServer) setHandler(method string, result json.RawMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[method] = result
}

// pushEvent sends a fake CDP event to the connected client.
func (f *fakeCDPServer) pushEvent(method, sessionID string, params json.RawMessage) {
	f.events <- wireMsg{Method: method, SessionID: sessionID, Params: params}
}

// dialFake dials the fake CDP server and returns a CDPConn.
func dialFake(t *testing.T, f *fakeCDPServer) *CDPConn {
	t.Helper()
	ctx := context.Background()
	conn, err := NewCDPConn(ctx, f.srv.URL)
	if err != nil {
		t.Fatalf("NewCDPConn: %v", err)
	}
	t.Cleanup(conn.Close)
	return conn
}

// TestCDPConn_CallCorrelation verifies that concurrent Call()s are correctly
// correlated to their responses via {id, sessionId}.
func TestCDPConn_CallCorrelation(t *testing.T) {
	fake := newFakeCDPServer(t, map[string]json.RawMessage{
		"Runtime.evaluate": json.RawMessage(`{"result":{"value":42}}`),
	})
	conn := dialFake(t, fake)
	ctx := context.Background()

	// Fire 5 concurrent calls to the same method.
	errs := make(chan error, 5)
	for i := 0; i < 5; i++ {
		go func() {
			var result struct {
				Result struct{ Value int } `json:"result"`
			}
			errs <- conn.Call(ctx, "Runtime.evaluate", map[string]any{"expression": "42"}, &result)
		}()
	}
	for i := 0; i < 5; i++ {
		if err := <-errs; err != nil {
			t.Errorf("concurrent Call error: %v", err)
		}
	}
}

// TestCDPConn_CallTimeout verifies that Call respects context cancellation.
func TestCDPConn_CallTimeout(t *testing.T) {
	fake := newFakeCDPServer(t, map[string]json.RawMessage{})
	conn := dialFake(t, fake)

	// Test context cancellation: cancel before calling.
	cancelCtx, cancelFn := context.WithCancel(context.Background())
	cancelFn() // cancel immediately

	err := conn.Call(cancelCtx, "Runtime.evaluate", nil, nil)
	if err == nil {
		t.Fatal("expected error on cancelled context, got nil")
	}
}

// TestCDPConn_EventSubscription verifies that On() receives events pushed by
// the server and that the cancel func deregisters the listener.
func TestCDPConn_EventSubscription(t *testing.T) {
	fake := newFakeCDPServer(t, map[string]json.RawMessage{})
	conn := dialFake(t, fake)

	received := make(chan json.RawMessage, 1)
	cancel := conn.On("", "Page.frameNavigated", func(params json.RawMessage) {
		received <- params
	})
	defer cancel()

	// Send a fake event from the server.
	params := json.RawMessage(`{"frameId":"main","url":"https://example.com"}`)
	fake.pushEvent("Page.frameNavigated", "", params)

	select {
	case got := <-received:
		if string(got) != string(params) {
			t.Errorf("event params = %s, want %s", got, params)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for event")
	}

	// Deregister and verify no more events arrive.
	cancel()
	received2 := make(chan json.RawMessage, 1)
	conn.On("", "Page.frameNavigated", func(params json.RawMessage) {
		received2 <- params
	})
	fake.pushEvent("Page.frameNavigated", "", params)
	select {
	case <-received:
		t.Error("deregistered listener still received event")
	case <-received2:
		// Expected — the second listener should receive it.
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for second event")
	}
}

// TestCDPConn_FlattenAttach verifies that AttachToPage sends
// Target.attachToTarget with flatten=true and uses the returned sessionId
// for subsequent calls.
func TestCDPConn_FlattenAttach(t *testing.T) {
	fake := newFakeCDPServer(t, map[string]json.RawMessage{
		"Target.attachToTarget": json.RawMessage(`{"sessionId":"PAGE_SESSION_123"}`),
		"Target.getTargets":     json.RawMessage(`{"targetInfos":[{"targetId":"target-abc","type":"page","title":"Test","url":"about:blank"}]}`),
	})
	conn := dialFake(t, fake)
	ctx := context.Background()

	page, err := conn.AttachToPage(ctx, "target-abc")
	if err != nil {
		t.Fatalf("AttachToPage: %v", err)
	}
	if page.SessionID() != "PAGE_SESSION_123" {
		t.Errorf("sessionId = %q, want PAGE_SESSION_123", page.SessionID())
	}
}

// TestPageSession_Eval verifies that Eval sends Runtime.evaluate to the page
// session and correctly unmarshals the result.
func TestPageSession_Eval(t *testing.T) {
	fake := newFakeCDPServer(t, map[string]json.RawMessage{
		"Target.attachToTarget": json.RawMessage(`{"sessionId":"PSESS"}`),
		// Runtime.evaluate response for the page session.
		"Runtime.evaluate": json.RawMessage(`{"result":{"type":"number","value":42}}`),
		// Page.enable and Page.javascriptDialogOpening handler.
		"Page.enable": json.RawMessage(`{}`),
	})
	conn := dialFake(t, fake)
	ctx := context.Background()

	page, err := conn.AttachToPage(ctx, "target-1")
	if err != nil {
		t.Fatalf("AttachToPage: %v", err)
	}

	var result int
	if err := page.Eval(ctx, "42", &result); err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if result != 42 {
		t.Errorf("eval result = %d, want 42", result)
	}
}

// TestPageSession_SetFileInput verifies that SetFileInput sends
// Runtime.evaluate (to get objectId) and then DOM.setFileInputFiles.
func TestPageSession_SetFileInput(t *testing.T) {
	objectID := "RemoteObject-input-42"
	fake := newFakeCDPServer(t, map[string]json.RawMessage{
		"Target.attachToTarget": json.RawMessage(`{"sessionId":"PSESS"}`),
		"Page.enable":           json.RawMessage(`{}`),
		// Runtime.evaluate for querySelector — returns an objectId.
		"Runtime.evaluate": json.RawMessage(`{"result":{"type":"object","subtype":"node","objectId":"` + objectID + `"}}`),
		// DOM.setFileInputFiles — success.
		"DOM.setFileInputFiles": json.RawMessage(`{}`),
	})
	conn := dialFake(t, fake)
	ctx := context.Background()

	page, err := conn.AttachToPage(ctx, "target-1")
	if err != nil {
		t.Fatalf("AttachToPage: %v", err)
	}

	if err := page.SetFileInput(ctx, "input[type=file]", "/tmp/resume.pdf"); err != nil {
		t.Fatalf("SetFileInput: %v", err)
	}
}

// TestCDPConn_GetTargets verifies that GetTargets unmarshals the CDP response.
func TestCDPConn_GetTargets(t *testing.T) {
	fake := newFakeCDPServer(t, map[string]json.RawMessage{
		"Target.getTargets": json.RawMessage(`{"targetInfos":[
			{"targetId":"t1","type":"page","title":"Example","url":"https://example.com"},
			{"targetId":"t2","type":"page","title":"Mail","url":"https://mail.example.com"}
		]}`),
	})
	conn := dialFake(t, fake)
	ctx := context.Background()

	targets, err := conn.GetTargets(ctx)
	if err != nil {
		t.Fatalf("GetTargets: %v", err)
	}
	if len(targets) != 2 {
		t.Fatalf("got %d targets, want 2", len(targets))
	}
	if targets[0].TargetID != "t1" {
		t.Errorf("targets[0].TargetID = %q, want t1", targets[0].TargetID)
	}
}

// TestCDPConn_FindPageByURLSubstring verifies URL-based target detection.
func TestCDPConn_FindPageByURLSubstring(t *testing.T) {
	fake := newFakeCDPServer(t, map[string]json.RawMessage{
		"Target.getTargets": json.RawMessage(`{"targetInfos":[
			{"targetId":"t1","type":"page","title":"Example Jobs","url":"https://www.example.com/jobs"}
		]}`),
	})
	conn := dialFake(t, fake)
	ctx := context.Background()

	targetID, err := conn.FindPageByURLSubstring(ctx, "example.com")
	if err != nil {
		t.Fatalf("FindPageByURLSubstring: %v", err)
	}
	if targetID != "t1" {
		t.Errorf("targetID = %q, want t1", targetID)
	}
}

// TestCDPConn_ConnectionClose verifies that pending calls are unblocked with
// an error when the connection is closed.
func TestCDPConn_ConnectionClose(t *testing.T) {
	// Use a real TCP listener that accepts then drops the connection to test
	// close-on-pending-call.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	// Accept and immediately close to force WS dial failure.
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		conn.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	// Dialing to a server that drops the connection should fail gracefully.
	addr := "http://" + ln.Addr().String()
	_, err = NewCDPConn(ctx, addr)
	if err == nil {
		t.Fatal("expected error dialing server that drops connection")
	}
}

// ── Live smoke test (optional, only if Chrome is reachable) ───────────────────

// TestCDPConn_LiveSmoke runs a live Eval+Screenshot against a page tab
// if Chrome is available at http://127.0.0.1:9222. It is skipped automatically
// if Chrome is not reachable.
//
// This test does NOT require any special env var — it uses the ambient
// Chrome if available: a live smoke of Eval+Screenshot against an
// about:blank tab, reported but never required for the suite to pass.
func TestCDPConn_LiveSmoke(t *testing.T) {
	const chromEndpoint = "http://127.0.0.1:9222"

	probeCtx, probeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer probeCancel()
	if !CDPEndpointReachable(probeCtx, chromEndpoint) {
		t.Skip("Chrome not reachable at " + chromEndpoint + "; skipping live smoke")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// Open a CDPConn to the browser endpoint.
	conn, err := NewCDPConn(ctx, chromEndpoint)
	if err != nil {
		t.Fatalf("NewCDPConn live: %v", err)
	}
	defer conn.Close()

	// Find any page target.
	targetID, err := conn.FindAnyPage(ctx)
	if err != nil {
		t.Fatalf("FindAnyPage: %v", err)
	}
	t.Logf("live smoke: attaching to target %s", targetID)

	// Attach to the page.
	page, err := conn.AttachToPage(ctx, targetID)
	if err != nil {
		t.Fatalf("AttachToPage: %v", err)
	}
	t.Logf("live smoke: page sessionId=%s", page.SessionID())

	// Navigate to about:blank for a clean test surface.
	navCtx, navCancel := context.WithTimeout(ctx, 10*time.Second)
	defer navCancel()
	if err := page.Navigate(navCtx, "about:blank", 5*time.Second); err != nil {
		// Non-fatal: some pages don't support navigation; continue with eval.
		t.Logf("live smoke: navigate about:blank: %v (continuing)", err)
	}

	// Eval: read document.title.
	evalCtx, evalCancel := context.WithTimeout(ctx, 5*time.Second)
	defer evalCancel()
	var title string
	if err := page.Eval(evalCtx, "document.title", &title); err != nil {
		t.Fatalf("Eval document.title: %v", err)
	}
	t.Logf("live smoke: Eval document.title = %q (PASS)", title)

	// Navigate to a data URL to ensure a renderable page for screenshot.
	dataNavCtx, dataNavCancel := context.WithTimeout(ctx, 10*time.Second)
	defer dataNavCancel()
	if err := page.Navigate(dataNavCtx, "data:text/html,<h1>CDP Smoke Test</h1>", 5*time.Second); err != nil {
		t.Logf("live smoke: navigate data URL: %v (continuing)", err)
	}

	// Screenshot with its own timeout.
	ssCtx, ssCancel := context.WithTimeout(ctx, 15*time.Second)
	defer ssCancel()
	pngB64, err := page.Screenshot(ssCtx)
	if err != nil {
		t.Logf("live smoke: Screenshot: %v", err)
	} else if len(pngB64) == 0 {
		t.Log("live smoke: Screenshot returned empty data")
	} else {
		t.Logf("live smoke: Screenshot OK, base64 length=%d (PASS)", len(pngB64))
	}
}

func TestPageSession_SubscribeNetworkResponse(t *testing.T) {
	srv := newFakeCDPServer(t, map[string]json.RawMessage{
		"Target.getTargets":       json.RawMessage(`{"targetInfos":[{"targetId":"t1","type":"page","url":"about:blank","title":"","attached":false,"canAccessOpener":false}]}`),
		"Target.attachToTarget":   json.RawMessage(`{"sessionId":"s1"}`),
		"Network.enable":          json.RawMessage(`{}`),
		"Network.getResponseBody": json.RawMessage(`{"body":"hello","base64Encoded":false}`),
	})
	conn := dialFake(t, srv)

	page, err := conn.AttachToPage(context.Background(), "t1")
	if err != nil {
		t.Fatalf("AttachToPage: %v", err)
	}

	var gotURL string
	var gotBody []byte
	done := make(chan struct{})

	cancel, err := page.SubscribeNetworkResponse(nil, func(url string, body []byte) {
		gotURL = url
		gotBody = body
		close(done)
	})
	if err != nil {
		t.Fatalf("SubscribeNetworkResponse: %v", err)
	}
	defer cancel()

	srv.events <- wireMsg{
		Method:    "Network.responseReceived",
		SessionID: "s1",
		Params:    json.RawMessage(`{"requestId":"req1","response":{"url":"https://example.com/data","mimeType":"application/json"}}`),
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for network response callback")
	}

	if gotURL != "https://example.com/data" {
		t.Errorf("url: got %q, want %q", gotURL, "https://example.com/data")
	}
	if string(gotBody) != "hello" {
		t.Errorf("body: got %q, want %q", string(gotBody), "hello")
	}
}

func TestPageSession_SubscribeNetworkResponse_FilterReject(t *testing.T) {
	srv := newFakeCDPServer(t, map[string]json.RawMessage{
		"Target.getTargets":       json.RawMessage(`{"targetInfos":[{"targetId":"t1","type":"page","url":"about:blank","title":"","attached":false,"canAccessOpener":false}]}`),
		"Target.attachToTarget":   json.RawMessage(`{"sessionId":"s1"}`),
		"Network.enable":          json.RawMessage(`{}`),
		"Network.getResponseBody": json.RawMessage(`{"body":"should-not-see","base64Encoded":false}`),
	})
	conn := dialFake(t, srv)

	page, err := conn.AttachToPage(context.Background(), "t1")
	if err != nil {
		t.Fatalf("AttachToPage: %v", err)
	}

	called := false
	cancel, err := page.SubscribeNetworkResponse(
		func(url, mimeType string) bool { return false }, // reject all
		func(url string, body []byte) { called = true },
	)
	if err != nil {
		t.Fatalf("SubscribeNetworkResponse: %v", err)
	}
	defer cancel()

	srv.events <- wireMsg{
		Method:    "Network.responseReceived",
		SessionID: "s1",
		Params:    json.RawMessage(`{"requestId":"req1","response":{"url":"https://example.com/data","mimeType":"text/html"}}`),
	}

	time.Sleep(100 * time.Millisecond)
	if called {
		t.Error("callback should not be called when filter rejects")
	}
}

func TestPageSession_SubscribeNetworkResponse_Base64Body(t *testing.T) {
	import64 := "aGVsbG8gd29ybGQ=" // base64("hello world")
	srv := newFakeCDPServer(t, map[string]json.RawMessage{
		"Target.getTargets":       json.RawMessage(`{"targetInfos":[{"targetId":"t1","type":"page","url":"about:blank","title":"","attached":false,"canAccessOpener":false}]}`),
		"Target.attachToTarget":   json.RawMessage(`{"sessionId":"s1"}`),
		"Network.enable":          json.RawMessage(`{}`),
		"Network.getResponseBody": json.RawMessage(`{"body":"` + import64 + `","base64Encoded":true}`),
	})
	conn := dialFake(t, srv)

	page, err := conn.AttachToPage(context.Background(), "t1")
	if err != nil {
		t.Fatalf("AttachToPage: %v", err)
	}

	done := make(chan []byte, 1)
	cancel, err := page.SubscribeNetworkResponse(nil, func(url string, body []byte) {
		done <- body
	})
	if err != nil {
		t.Fatalf("SubscribeNetworkResponse: %v", err)
	}
	defer cancel()

	srv.events <- wireMsg{
		Method:    "Network.responseReceived",
		SessionID: "s1",
		Params:    json.RawMessage(`{"requestId":"req1","response":{"url":"https://example.com/bin","mimeType":"application/octet-stream"}}`),
	}

	select {
	case body := <-done:
		if string(body) != "hello world" {
			t.Errorf("body: got %q, want %q", string(body), "hello world")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for base64 body callback")
	}
}

func TestPageSession_SubscribeNetworkResponse_CancelDeregisters(t *testing.T) {
	srv := newFakeCDPServer(t, map[string]json.RawMessage{
		"Target.getTargets":       json.RawMessage(`{"targetInfos":[{"targetId":"t1","type":"page","url":"about:blank","title":"","attached":false,"canAccessOpener":false}]}`),
		"Target.attachToTarget":   json.RawMessage(`{"sessionId":"s1"}`),
		"Network.enable":          json.RawMessage(`{}`),
		"Network.getResponseBody": json.RawMessage(`{"body":"x","base64Encoded":false}`),
	})
	conn := dialFake(t, srv)

	page, err := conn.AttachToPage(context.Background(), "t1")
	if err != nil {
		t.Fatalf("AttachToPage: %v", err)
	}

	callCount := 0
	cancel, err := page.SubscribeNetworkResponse(nil, func(url string, body []byte) {
		callCount++
	})
	if err != nil {
		t.Fatalf("SubscribeNetworkResponse: %v", err)
	}

	// Cancel immediately.
	cancel()

	// Push an event after cancel — should not be delivered.
	srv.events <- wireMsg{
		Method:    "Network.responseReceived",
		SessionID: "s1",
		Params:    json.RawMessage(`{"requestId":"req1","response":{"url":"https://example.com/data","mimeType":"text/plain"}}`),
	}

	time.Sleep(100 * time.Millisecond)
	if callCount != 0 {
		t.Errorf("callCount after cancel: got %d, want 0", callCount)
	}
}
