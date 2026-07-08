package browserctl_test

// This is a runnable, end-to-end example of the browserctl CDP transport
// against the cdptest fake server — no real Chrome required. Run it with:
//
//	go test -run TestExample_CDPRoundTrip -v .
//
// It demonstrates the core flow any caller drives against a real browser:
// point browserctl at a CDP endpoint, dial it, find (or create) a page, and
// evaluate JS in that page's context.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/hairglasses-studio/browserctl"
	"github.com/hairglasses-studio/browserctl/cdptest"
)

func TestExample_CDPRoundTrip(t *testing.T) {
	// cdptest.NewServer speaks enough of the CDP wire protocol (HTTP
	// /json/version + /json/list, plus a WebSocket CDP session) to stand in
	// for a real Chrome instance in tests and examples alike.
	srv := cdptest.NewServer(t, cdptest.Fixtures{
		"Runtime.evaluate": json.RawMessage(`{"result":{"type":"string","value":"hello from the fake page"}}`),
	})

	// A real caller would point BROWSERCTL_CDP at Chrome's remote-debugging
	// port (e.g. "http://127.0.0.1:9222"); here it points at the fake server.
	t.Setenv("BROWSERCTL_CDP", srv.URL)

	cfg := browserctl.DefaultConfig()
	if cfg.CDPEndpoint != srv.URL {
		t.Fatalf("CDPEndpoint = %q, want %q (BROWSERCTL_CDP should have been picked up)", cfg.CDPEndpoint, srv.URL)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// CDPEndpointReachable is the same probe browserctl uses internally
	// before attempting a real CDP attach.
	if !browserctl.CDPEndpointReachable(ctx, cfg.CDPEndpoint) {
		t.Fatal("expected the fake CDP server to be reachable")
	}

	conn, err := browserctl.NewCDPConn(ctx, cfg.CDPEndpoint)
	if err != nil {
		t.Fatalf("NewCDPConn: %v", err)
	}
	defer conn.Close()

	targetID, err := conn.FindAnyPage(ctx)
	if err != nil {
		t.Fatalf("FindAnyPage: %v", err)
	}

	page, err := conn.AttachToPage(ctx, targetID)
	if err != nil {
		t.Fatalf("AttachToPage: %v", err)
	}

	var result string
	if err := page.Eval(ctx, "document.title", &result); err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if result != "hello from the fake page" {
		t.Fatalf("Eval result = %q, want %q", result, "hello from the fake page")
	}

	t.Logf("round trip OK: %s", result)
}
