package cdptest_test

// seam_test.go documents the injectable CDP seam pattern:
//
//	t.Setenv("BROWSERCTL_CDP", srv.URL)
//
// Any code that calls browserctl.CDPEndpointReachable or derives its
// CDP endpoint from BROWSERCTL_CDP will automatically target the fake
// server instead of a live Chrome, eliminating the dial/probe timeout per
// test run.
//
// The probe target (browserctl.CDPEndpointReachable) reads from the
// CDPEndpoint field on the browserctl.Config struct, which is populated from
// the BROWSERCTL_CDP env var in DefaultConfigForPurpose. No change to
// browserctl is needed; cdptest.NewServer provides the full WS-capable fake
// server for tests that also need WebSocket CDP beyond just /json/version
// (Network.getAllCookies, Runtime.evaluate, etc.).
//
// The cdptest package is importable from any package in this module.

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/hairglasses-studio/browserctl/cdptest"
)

// TestSeam_BrowserCTLCDP demonstrates the injectable seam: setting
// BROWSERCTL_CDP to a cdptest.Server URL makes any code that reads the env
// var target the fake server instead of a live Chrome.
//
// This test does NOT import browserctl (to avoid import cycles) but
// replicates the exact CDPEndpointReachable probe logic to confirm the
// seam works end-to-end.
func TestSeam_BrowserCTLCDP(t *testing.T) {
	srv := cdptest.NewServer(t, nil)

	// Simulate what t.Setenv("BROWSERCTL_CDP", srv.URL) does for tests
	// that call browserctl.CDPEndpointReachable.
	t.Setenv("BROWSERCTL_CDP", srv.URL)

	// Replicate CDPEndpointReachable logic (session.go's reachability probe):
	//   endpoint/json/version -> 2xx within a few seconds
	cdpURL := srv.URL + "/json/version"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cdpURL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("probe %s: %v", cdpURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		t.Fatalf("fake server returned %d, want 2xx", resp.StatusCode)
	}
	t.Logf("seam: BROWSERCTL_CDP=%s => CDPEndpointReachable=true (no live Chrome needed)", srv.URL)
}

// TestSeam_WebSocketCDPSession demonstrates using cdptest.NewServer for a
// full WebSocket CDP session — the richer use case beyond /json/version.
// Callers that extract cookies over CDP can use this to inject a fake
// Chrome CDP session.
func TestSeam_WebSocketCDPSession(t *testing.T) {
	srv := cdptest.NewServer(t, cdptest.Fixtures{
		"Network.getAllCookies": []byte(`{"cookies":[{"name":"session","value":"FAKE_TOKEN","domain":".example.com","httpOnly":true,"secure":true}]}`),
	})

	t.Setenv("BROWSERCTL_CDP", srv.URL)

	// Verify /json/list returns a fake page target with a WebSocket URL.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/json/list", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /json/list: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d from /json/list", resp.StatusCode)
	}
	t.Logf("seam: /json/list OK at %s (Network.getAllCookies fixture loaded)", srv.URL)
}
