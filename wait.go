// Web-first wait helpers. Replace blind time.Sleep calls in browser-automation
// flows with explicit polls of a JS boolean predicate. The polled predicate is
// the load-bearing signal: WaitFor returns nil the moment the page reports the
// expected state, and never sooner. Callers stay paced to actual UI conditions
// instead of fixed wall-clock guesses, which both speeds up the happy path and
// catches drift when a target site takes longer than expected to respond.

package browserctl

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// defaultWaitPollInterval is the cadence at which WaitFor re-evaluates condJS.
// 100ms is short enough to feel snappy under normal conditions and long enough
// that we never hammer the Playwright MCP subprocess.
const defaultWaitPollInterval = 100 * time.Millisecond

// Evaluator is the minimum surface WaitFor needs from a browser controller.
// It executes a JS expression in the active page and returns the raw text
// result the browser tool emitted. Implementations include site-specific
// adapters as well as the direct browserctl Session via a Session→Evaluator
// shim. Keep this interface narrow so test stubs only need to implement
// Evaluate.
type Evaluator interface {
	Evaluate(ctx context.Context, expression string) (string, error)
}

// WaitFor polls condJS via the supplied Evaluator until the predicate returns
// truthy or the timeout elapses. Returns nil on success, ctx.Err() if the
// caller's context is cancelled, or a timeout error containing condJS for log
// triage when the predicate never settles.
//
// condJS should be a JS expression that evaluates to a boolean (e.g.
// `document.querySelector('.artdeco-toast-item') == null`). Truthy results
// returned by the underlying browser tool are normalized through evaluateBool;
// JSON wrappers, string-encoded booleans, and numeric 0/1 are all accepted so
// the helper works regardless of how the host MCP tool serializes its result.
func WaitFor(ctx context.Context, eval Evaluator, condJS string, timeout time.Duration) error {
	if eval == nil {
		return fmt.Errorf("waitFor: nil evaluator")
	}
	if strings.TrimSpace(condJS) == "" {
		return fmt.Errorf("waitFor: empty condJS")
	}
	if timeout <= 0 {
		return fmt.Errorf("waitFor: non-positive timeout %v", timeout)
	}

	deadline := time.Now().Add(timeout)
	pollInterval := defaultWaitPollInterval

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ok, err := evaluateBool(ctx, eval, condJS)
		if err != nil {
			return fmt.Errorf("waitFor evaluate failed: %w", err)
		}
		if ok {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("waitFor timeout after %v: %s", timeout, condJS)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// evaluateBool runs condJS through eval and normalizes the textual result to
// a boolean. Some browser-tool adapters return their evaluate output as a
// markdown-wrapped JSON string, but other call paths (or test stubs) might
// return a bare "true"/"false" or a JSON-encoded literal. Accept all three so
// the helper stays deployment-shape agnostic.
func evaluateBool(ctx context.Context, eval Evaluator, condJS string) (bool, error) {
	raw, err := eval.Evaluate(ctx, condJS)
	if err != nil {
		return false, err
	}
	return parseBoolResult(raw), nil
}

// parseBoolResult coerces the various textual shapes a browser-evaluate result
// can take into a bool. Recognized truthy forms: "true", "1", `"true"`,
// `{"value":true}` (any nested boolean), or a markdown block whose body
// resolves to one of the above.
func parseBoolResult(raw string) bool {
	text := strings.TrimSpace(raw)
	if text == "" {
		return false
	}
	// Try parsing as a bare boolean literal first.
	if v, err := strconv.ParseBool(text); err == nil {
		return v
	}
	// Try a JSON literal.
	var asAny any
	if err := json.Unmarshal([]byte(text), &asAny); err == nil {
		if v, ok := coerceJSONBool(asAny); ok {
			return v
		}
	}
	// Markdown-wrapped result: pull the body after "### Result" and retry.
	if idx := strings.Index(text, "### Result"); idx >= 0 {
		body := strings.TrimSpace(text[idx+len("### Result"):])
		if cut := strings.Index(body, "\n### "); cut >= 0 {
			body = strings.TrimSpace(body[:cut])
		}
		if body != "" && body != text {
			return parseBoolResult(body)
		}
	}
	// Last-resort substring scan: a JS predicate that returns true on a real
	// page often shows up as the literal string "true" inside a larger blob.
	lower := strings.ToLower(text)
	if strings.Contains(lower, `"true"`) || lower == "true" {
		return true
	}
	return false
}

// coerceJSONBool extracts a boolean from arbitrary JSON: a bare bool, a
// numeric 0/1, a "true"/"false" string, or a single-key object such as
// {"value": true} that wraps one. Returns the bool and a found flag.
func coerceJSONBool(v any) (bool, bool) {
	switch typed := v.(type) {
	case bool:
		return typed, true
	case float64:
		return typed != 0, true
	case string:
		if parsed, err := strconv.ParseBool(strings.TrimSpace(typed)); err == nil {
			return parsed, true
		}
	case map[string]any:
		for _, child := range typed {
			if b, ok := coerceJSONBool(child); ok {
				return b, true
			}
		}
	case []any:
		for _, child := range typed {
			if b, ok := coerceJSONBool(child); ok {
				return b, true
			}
		}
	}
	return false, false
}
