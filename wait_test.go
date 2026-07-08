package browserctl

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// stubEvaluator is a deterministic Evaluator for table-driven tests. It pops
// the next response off `results` on each Evaluate call and records the JS it
// was asked to evaluate so assertions can confirm WaitFor passed condJS
// through verbatim.
type stubEvaluator struct {
	results []evalResult
	calls   atomic.Int32
	lastJS  atomic.Value // string
}

type evalResult struct {
	text string
	err  error
}

func (s *stubEvaluator) Evaluate(_ context.Context, expression string) (string, error) {
	idx := int(s.calls.Add(1)) - 1
	s.lastJS.Store(expression)
	if idx >= len(s.results) {
		// Repeat the last result indefinitely so timeout-path tests don't
		// panic on out-of-bounds access.
		idx = len(s.results) - 1
	}
	r := s.results[idx]
	return r.text, r.err
}

// TestWaitFor_PollsUntilCond verifies that WaitFor returns nil shortly after
// the predicate transitions to truthy. With a 100ms poll interval, three
// successive false→false→true responses should resolve in ~200ms. Anything
// markedly slower means the helper isn't actually polling — it would either
// be blocking on a single call or sleeping past the truthy transition.
func TestWaitFor_PollsUntilCond(t *testing.T) {
	stub := &stubEvaluator{
		results: []evalResult{
			{text: "false"},
			{text: "false"},
			{text: "true"},
		},
	}

	start := time.Now()
	err := WaitFor(context.Background(), stub, "document.readyState === 'complete'", 2*time.Second)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("WaitFor returned error: %v", err)
	}
	if got := stub.calls.Load(); got != 3 {
		t.Fatalf("Evaluate calls = %d, want 3", got)
	}
	// The third call resolves to true; with 100ms poll between calls the
	// elapsed time should be well over 100ms (two intervals before truthy)
	// but well under 1s. Loose bounds keep the test stable on slow CI runners.
	if elapsed < 150*time.Millisecond {
		t.Fatalf("WaitFor returned in %v; expected >=150ms (poll interval is 100ms)", elapsed)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("WaitFor took %v; expected <1.5s for three polls", elapsed)
	}
	if got := stub.lastJS.Load(); got != "document.readyState === 'complete'" {
		t.Fatalf("lastJS = %q, want condJS passthrough", got)
	}
}

// TestWaitFor_TimesOut verifies the helper enforces its timeout when the
// predicate never settles true. The error must mention "timeout" so callers
// can distinguish a missed condition from an evaluator error or context
// cancellation.
func TestWaitFor_TimesOut(t *testing.T) {
	stub := &stubEvaluator{
		results: []evalResult{
			{text: "false"},
		},
	}

	timeout := 250 * time.Millisecond
	start := time.Now()
	err := WaitFor(context.Background(), stub, "false", timeout)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("WaitFor returned nil; expected timeout error")
	}
	if !contains(err.Error(), "timeout") {
		t.Fatalf("error = %v; expected to mention 'timeout'", err)
	}
	// Should bail out within ~timeout + one poll interval. Anything 5x over
	// indicates we're not respecting the deadline.
	if elapsed > timeout*5 {
		t.Fatalf("WaitFor took %v; timeout was %v", elapsed, timeout)
	}
	// Multiple poll attempts should have been made before timeout fired.
	if got := stub.calls.Load(); got < 2 {
		t.Fatalf("Evaluate calls = %d; expected at least 2 polls before timeout", got)
	}
}

// TestWaitFor_PropagatesEvaluatorError surfaces any underlying browser-tool
// error verbatim instead of swallowing it as a timeout. Tests that the helper
// fails fast: the first error from Evaluate should short-circuit polling
// rather than retrying until timeout.
func TestWaitFor_PropagatesEvaluatorError(t *testing.T) {
	stub := &stubEvaluator{
		results: []evalResult{
			{err: errors.New("playwright disconnected")},
		},
	}

	err := WaitFor(context.Background(), stub, "true", 2*time.Second)
	if err == nil {
		t.Fatal("expected error from evaluator, got nil")
	}
	if !contains(err.Error(), "playwright disconnected") {
		t.Fatalf("error = %v; expected wrapped evaluator error", err)
	}
	if got := stub.calls.Load(); got != 1 {
		t.Fatalf("Evaluate calls = %d; should fail fast on first call", got)
	}
}

// TestWaitFor_RespectsContextCancellation ensures the helper exits promptly
// when the caller's context is cancelled mid-poll, instead of running to
// timeout. This matters because callers are typically wired to the request
// context and cancellation must be honored to avoid leaking goroutines.
func TestWaitFor_RespectsContextCancellation(t *testing.T) {
	stub := &stubEvaluator{
		results: []evalResult{
			{text: "false"},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(120 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	err := WaitFor(ctx, stub, "false", 5*time.Second)
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if elapsed > 1*time.Second {
		t.Fatalf("WaitFor took %v after cancel; should exit in <1s", elapsed)
	}
}

// TestWaitFor_ParsesMarkdownWrappedJSON exercises the path where the browser
// tool returns its evaluate output inside a markdown "### Result" block, the
// shape browserutil.DecodeJSON also has to handle. parseBoolResult must
// recognize the embedded boolean instead of giving up on the wrapper text.
func TestWaitFor_ParsesMarkdownWrappedJSON(t *testing.T) {
	stub := &stubEvaluator{
		results: []evalResult{
			{text: "### Result\n\"true\"\n"},
		},
	}

	if err := WaitFor(context.Background(), stub, "true", 500*time.Millisecond); err != nil {
		t.Fatalf("WaitFor returned error: %v", err)
	}
}

// TestWaitFor_RejectsInvalidArgs hardens the helper's input validation so
// callers get a clear error instead of an opaque infinite-loop or NPE when
// they pass nil/empty/zero arguments.
func TestWaitFor_RejectsInvalidArgs(t *testing.T) {
	cases := []struct {
		name    string
		eval    Evaluator
		condJS  string
		timeout time.Duration
		wantSub string
	}{
		{"nil evaluator", nil, "true", time.Second, "nil evaluator"},
		{"empty condJS", &stubEvaluator{}, "   ", time.Second, "empty condJS"},
		{"zero timeout", &stubEvaluator{}, "true", 0, "non-positive timeout"},
		{"negative timeout", &stubEvaluator{}, "true", -1 * time.Second, "non-positive timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := WaitFor(context.Background(), tc.eval, tc.condJS, tc.timeout)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %v; want substring %q", err, tc.wantSub)
			}
		})
	}
}

// TestParseBoolResult covers the textual shapes the helper must recognize so
// regression in the parser is caught here instead of in the slower WaitFor
// integration paths.
func TestParseBoolResult(t *testing.T) {
	cases := []struct {
		text string
		want bool
	}{
		{"true", true},
		{"false", false},
		{"\"true\"", true},
		{"\"false\"", false},
		{"1", true},
		{"0", false},
		{"### Result\n\"true\"\n", true},
		{"### Result\nfalse\n### Hint\nstuff", false},
		{`{"value": true}`, true},
		{`{"value": false}`, false},
		{`{"ok": 1}`, true},
		{"", false},
		{"   ", false},
		{"not-a-bool", false},
	}
	for _, tc := range cases {
		if got := parseBoolResult(tc.text); got != tc.want {
			t.Errorf("parseBoolResult(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
