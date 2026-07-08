// cdppage.go — PageSession: per-page CDP commands scoped to a flatten-mode sessionId.
//
// PageSession wraps CDPConn for commands that target a specific page (tab).
// All methods are goroutine-safe (CDPConn.callWithSession is safe).
//
// # Provided primitives
//
//   - Eval          — Runtime.evaluate with awaitPromise=false, returnByValue=true
//   - Navigate      — Page.navigate + frameNavigated event + readyState poll
//   - GetAllCookies — Network.getAllCookies (returns CDPCookie slice)
//   - Screenshot    — Page.captureScreenshot (PNG, base64-encoded)
//   - SetFileInput  — DOM.resolveNode + DOM.setFileInputFiles (no file picker)
//   - OnDialog      — register Page.javascriptDialogOpening handler (default: auto-accept)

package browserctl

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// PageSession scopes CDP calls to a specific page session (flatten mode).
// Obtained via CDPConn.AttachToPage.
type PageSession struct {
	conn      *CDPConn
	sessionID string
	targetID  string

	dialogMu     sync.Mutex
	dialogCancel func()
}

// call is a convenience forwarder scoped to this page's sessionId.
func (p *PageSession) call(ctx context.Context, method string, params, result any) error {
	return p.conn.callWithSession(ctx, p.sessionID, method, params, result)
}

// on registers an event listener scoped to this page's sessionId.
func (p *PageSession) on(method string, fn func(json.RawMessage)) (cancel func()) {
	return p.conn.On(p.sessionID, method, fn)
}

// SessionID returns the CDP session ID for this page.
func (p *PageSession) SessionID() string { return p.sessionID }

// TargetID returns the CDP target ID for this page.
func (p *PageSession) TargetID() string { return p.targetID }

// Eval executes js in the page context and unmarshals the result into dest.
// If dest is nil, the return value is discarded.
// Uses Runtime.evaluate with returnByValue=true. For async JS use EvalAsync.
func (p *PageSession) Eval(ctx context.Context, js string, dest any) error {
	var resp struct {
		Result struct {
			Type        string          `json:"type"`
			Value       json.RawMessage `json:"value"`
			Description string          `json:"description"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := p.call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    js,
		"returnByValue": true,
	}, &resp); err != nil {
		return err
	}
	if resp.ExceptionDetails != nil {
		return fmt.Errorf("JS exception: %s", resp.ExceptionDetails.Text)
	}
	if dest != nil && len(resp.Result.Value) > 0 {
		if err := json.Unmarshal(resp.Result.Value, dest); err != nil {
			return fmt.Errorf("unmarshal eval result: %w", err)
		}
	}
	return nil
}

// EvalRaw executes js and returns the raw CDP result value JSON.
func (p *PageSession) EvalRaw(ctx context.Context, js string) (json.RawMessage, error) {
	var resp struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := p.call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    js,
		"returnByValue": true,
	}, &resp); err != nil {
		return nil, err
	}
	if resp.ExceptionDetails != nil {
		return nil, fmt.Errorf("JS exception: %s", resp.ExceptionDetails.Text)
	}
	return resp.Result.Value, nil
}

// EvalString evaluates js and returns the string result.
func (p *PageSession) EvalString(ctx context.Context, js string) (string, error) {
	var s string
	if err := p.Eval(ctx, js, &s); err != nil {
		return "", err
	}
	return s, nil
}

// Evaluate implements the browserctl.Evaluator interface so PageSession can
// be used with WaitFor.
func (p *PageSession) Evaluate(ctx context.Context, expression string) (string, error) {
	var resp struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := p.call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expression,
		"returnByValue": true,
	}, &resp); err != nil {
		return "", err
	}
	if resp.ExceptionDetails != nil {
		return "", fmt.Errorf("JS exception: %s", resp.ExceptionDetails.Text)
	}
	if len(resp.Result.Value) == 0 {
		return "", nil
	}
	// Return the raw JSON value as a string — parseBoolResult can decode it.
	return string(resp.Result.Value), nil
}

// Navigate navigates to url and waits for Page.frameNavigated + readyState=complete.
// timeout controls how long to wait for readyState; use 30s for ATS pages.
func (p *PageSession) Navigate(ctx context.Context, url string, timeout time.Duration) error {
	// Register frameNavigated listener before sending navigate command.
	navDone := make(chan struct{}, 1)
	cancel := p.on("Page.frameNavigated", func(params json.RawMessage) {
		// Only fire once.
		select {
		case navDone <- struct{}{}:
		default:
		}
	})
	defer cancel()

	// Enable Page events so we receive frameNavigated.
	if err := p.call(ctx, "Page.enable", map[string]any{}, nil); err != nil {
		// Non-fatal: may already be enabled.
		_ = err
	}

	var navResp struct {
		FrameID   string `json:"frameId"`
		ErrorText string `json:"errorText"`
	}
	if err := p.call(ctx, "Page.navigate", map[string]any{"url": url}, &navResp); err != nil {
		return fmt.Errorf("Page.navigate %s: %w", url, err)
	}
	if navResp.ErrorText != "" {
		return fmt.Errorf("navigate to %s: %s", url, navResp.ErrorText)
	}

	// Wait for frameNavigated or timeout.
	navWait := time.After(5 * time.Second) // navigation usually fires quickly
	select {
	case <-navDone:
	case <-navWait:
		// Continue — some pages may not fire frameNavigated if already at URL.
	case <-ctx.Done():
		return ctx.Err()
	}

	// Now wait for readyState=complete.
	return WaitFor(ctx, p, "document.readyState === 'complete'", timeout)
}

// WaitForPredicate polls js (a boolean-returning expression) until truthy.
// Delegates to WaitFor with this PageSession as the Evaluator.
func (p *PageSession) WaitForPredicate(ctx context.Context, js string, timeout time.Duration) error {
	return WaitFor(ctx, p, js, timeout)
}

// CDPCookie is a cookie returned by Network.getAllCookies.
type CDPCookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	Expires  float64 `json:"expires"`
	HTTPOnly bool    `json:"httpOnly"`
	Secure   bool    `json:"secure"`
	SameSite string  `json:"sameSite"`
}

// GetAllCookies returns all cookies visible in this page session via
// Network.getAllCookies.
func (p *PageSession) GetAllCookies(ctx context.Context) ([]CDPCookie, error) {
	// Enable Network domain first (idempotent).
	if err := p.call(ctx, "Network.enable", map[string]any{}, nil); err != nil {
		_ = err // non-fatal
	}
	var resp struct {
		Cookies []CDPCookie `json:"cookies"`
	}
	if err := p.call(ctx, "Network.getAllCookies", map[string]any{}, &resp); err != nil {
		return nil, fmt.Errorf("Network.getAllCookies: %w", err)
	}
	return resp.Cookies, nil
}

// Screenshot captures a PNG screenshot of the page and returns the raw base64
// string from Page.captureScreenshot.
func (p *PageSession) Screenshot(ctx context.Context) (string, error) {
	var resp struct {
		Data string `json:"data"`
	}
	if err := p.call(ctx, "Page.captureScreenshot", map[string]any{
		"format":  "png",
		"quality": 80,
	}, &resp); err != nil {
		return "", fmt.Errorf("Page.captureScreenshot: %w", err)
	}
	return resp.Data, nil
}

// SetFileInput sets the files on the <input type=file> matched by selector
// using DOM.setFileInputFiles. Does not require the element to be visible.
// This is the native CDP replacement for Playwright's browser_file_upload.
//
// # How it works
//
//  1. Runtime.evaluate finds the element by selector and returns a remoteObjectId.
//  2. DOM.resolveNode is NOT needed — DOM.setFileInputFiles accepts objectId
//     from Runtime.evaluate directly when the node is an HTMLInputElement.
//
// Limitation: this only works for standard <input type=file> elements. ATS
// forms that use a JS-triggered file chooser (page.on('filechooser')) still
// require the Playwright path.
func (p *PageSession) SetFileInput(ctx context.Context, selector, filePath string) error {
	timeoutCtx, cancel := context.WithTimeout(ctx, cdpFileInputTimeout)
	defer cancel()

	// Step 1: Evaluate to get remoteObjectId of the input element.
	var evalResp struct {
		Result struct {
			ObjectID string `json:"objectId"`
			Type     string `json:"type"`
			Subtype  string `json:"subtype"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	evalJS := fmt.Sprintf("document.querySelector(%q)", selector)
	if err := p.call(timeoutCtx, "Runtime.evaluate", map[string]any{
		"expression":    evalJS,
		"returnByValue": false,
	}, &evalResp); err != nil {
		return fmt.Errorf("SetFileInput: evaluate selector %q: %w", selector, err)
	}
	if evalResp.ExceptionDetails != nil {
		return fmt.Errorf("SetFileInput: JS exception: %s", evalResp.ExceptionDetails.Text)
	}
	objectID := evalResp.Result.ObjectID
	if objectID == "" {
		return fmt.Errorf("SetFileInput: selector %q not found", selector)
	}

	// Step 2: DOM.setFileInputFiles with objectId.
	var setResp struct{}
	if err := p.call(timeoutCtx, "DOM.setFileInputFiles", map[string]any{
		"objectId": objectID,
		"files":    []string{filePath},
	}, &setResp); err != nil {
		return fmt.Errorf("SetFileInput: DOM.setFileInputFiles %q: %w", filePath, err)
	}
	return nil
}

// Reload reloads the page. If ignoreCache is true, the browser cache is bypassed.
func (p *PageSession) Reload(ctx context.Context, ignoreCache bool) error {
	return p.call(ctx, "Page.reload", map[string]any{"ignoreCache": ignoreCache}, nil)
}

// SubscribeNetworkResponse enables Network events and calls cb for every
// Network.responseReceived event whose url+mimeType pass filter. cb receives
// the response body (decoded from base64 if necessary). Call the returned cancel
// to deregister the listener. Returns an error only if Network.enable fails.
func (p *PageSession) SubscribeNetworkResponse(
	filter func(url, mimeType string) bool,
	cb func(url string, body []byte),
) (cancel func(), err error) {
	enableCtx, enableCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer enableCancel()
	if err := p.call(enableCtx, "Network.enable", map[string]any{}, nil); err != nil {
		return nil, fmt.Errorf("network.enable: %w", err)
	}
	cancel = p.on("Network.responseReceived", func(params json.RawMessage) {
		var ev struct {
			RequestID string `json:"requestId"`
			Response  struct {
				URL      string `json:"url"`
				MimeType string `json:"mimeType"`
			} `json:"response"`
		}
		if err := json.Unmarshal(params, &ev); err != nil {
			return
		}
		if filter != nil && !filter(ev.Response.URL, ev.Response.MimeType) {
			return
		}
		bodyCtx, bodyCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer bodyCancel()
		var bodyResp struct {
			Body          string `json:"body"`
			Base64Encoded bool   `json:"base64Encoded"`
		}
		if err := p.call(bodyCtx, "Network.getResponseBody", map[string]any{"requestId": ev.RequestID}, &bodyResp); err != nil {
			slog.Debug("SubscribeNetworkResponse: getResponseBody failed", "url", ev.Response.URL, "err", err)
			return
		}
		var body []byte
		if bodyResp.Base64Encoded {
			decoded, err := base64.StdEncoding.DecodeString(bodyResp.Body)
			if err != nil {
				slog.Debug("SubscribeNetworkResponse: base64 decode failed", "url", ev.Response.URL, "err", err)
				return
			}
			body = decoded
		} else {
			body = []byte(bodyResp.Body)
		}
		cb(ev.Response.URL, body)
	})
	return cancel, nil
}

// OnDialog registers a handler for Page.javascriptDialogOpening events on
// this page session. Pass nil to use the default auto-accept handler.
// Replaces any previously registered handler.
//
// The handler receives (kind, message) and returns (accept bool, promptText string).
// For alert/confirm/beforeunload dialogs, accept=true dismisses them.
func (p *PageSession) OnDialog(handler func(kind, message string) (accept bool, promptText string)) {
	p.dialogMu.Lock()
	defer p.dialogMu.Unlock()

	if p.dialogCancel != nil {
		p.dialogCancel()
		p.dialogCancel = nil
	}

	if handler == nil {
		// Default: auto-accept all dialogs.
		handler = func(kind, message string) (bool, string) {
			return true, ""
		}
	}

	// Enable Page events so we receive dialog events.
	ctx := context.Background()
	_ = p.call(ctx, "Page.enable", map[string]any{}, nil)

	cancel := p.on("Page.javascriptDialogOpening", func(params json.RawMessage) {
		var ev struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(params, &ev)
		accept, promptText := handler(ev.Type, ev.Message)
		resp := map[string]any{"accept": accept}
		if promptText != "" {
			resp["promptText"] = promptText
		}
		dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dialCancel()
		_ = p.call(dialCtx, "Page.handleJavaScriptDialog", resp, nil)
	})
	p.dialogCancel = cancel
}
