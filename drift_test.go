package browserctl

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckSurfaceDriftOK(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := writeDriftFixture(t, "http://127.0.0.1:9222", "8931")
	report := CheckSurfaceDrift(driftFixtureConfig(root))
	if len(report.Checks) == 0 {
		t.Fatal("expected drift checks")
	}
	// The fixture uses the same CDP endpoint for both the primary and
	// secondary server entries (mirroring a dual MCP-server registration).
	// CheckSurfaceDrift correctly reports this as a dual_session warn.
	// All other checks must be ok; only that one known warn is permitted.
	for _, check := range report.Checks {
		if check.Name == "dual_session" {
			if check.Status != "warn" {
				t.Errorf("expected dual_session=warn, got %q: %s", check.Status, check.Detail)
			}
			continue
		}
		if check.Status != "ok" {
			t.Errorf("unexpected drift in %s (%s): %s", check.Name, check.Status, check.Detail)
		}
	}
}

// TestCheckSurfaceDriftDualServerDistinctPorts verifies that when the
// secondary MCP server entry uses a different CDP endpoint than the primary,
// the dual_session check is ok.
func TestCheckSurfaceDriftDualServerDistinctPorts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := writeDriftFixtureWithSeparateSecondary(t, "http://127.0.0.1:9222", "http://127.0.0.1:9232", "8931")
	report := CheckSurfaceDrift(driftFixtureConfig(root))
	for _, check := range report.Checks {
		if check.Name == "dual_session" {
			if check.Status != "ok" {
				t.Errorf("expected dual_session=ok when endpoints differ, got %q: %s", check.Status, check.Detail)
			}
			return
		}
	}
	t.Fatal("dual_session check not found in report")
}

func TestCheckSurfaceDriftDetectsCDPMismatch(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := writeDriftFixture(t, "http://localhost:9333", "8931")
	report := CheckSurfaceDrift(driftFixtureConfig(root))
	if report.Status != "drift" {
		t.Fatalf("status = %q, want drift: %+v", report.Status, report.Checks)
	}
	found := false
	for _, check := range report.Checks {
		if check.Name == "cdp_defaults" && check.Status == "warn" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("missing cdp_defaults drift check: %+v", report.Checks)
	}
}

func driftFixtureConfig(root string) DriftConfig {
	return DriftConfig{
		RepoRoot:            root,
		PrimaryServerName:   "browserctl",
		SecondaryServerName: "playwright",
		ScriptDefaults: []ScriptDefault{
			{Name: "start-mcp-server.sh", Path: "scripts/start-mcp-server.sh", CDPVarName: "BROWSER_CDP", PortVarName: "PORT"},
			{Name: "install-mcp-service.sh", Path: "scripts/install-mcp-service.sh", CDPVarName: "BROWSER_CDP", PortVarName: "PORT"},
			{Name: "repair-connectors.sh", Path: "scripts/repair-connectors.sh", CDPVarName: "BROWSER_CDP", PortVarName: "BROWSER_MCP_PORT"},
		},
	}
}

func writeDriftFixture(t *testing.T, cdp, port string) string {
	t.Helper()
	// secondary server uses the same endpoint as the primary — reflects a
	// project that also registers a standalone "playwright" MCP entry.
	return writeDriftFixtureWithSeparateSecondary(t, cdp, cdp, port)
}

func writeDriftFixtureWithSeparateSecondary(t *testing.T, primaryCDP, secondaryCDP, port string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	mcp := `{"mcpServers":{"browserctl":{"env":{"BROWSERCTL_CDP":"` + primaryCDP + `","BROWSERCTL_MCP_URL":"http://localhost:` + port + `/mcp"}},"playwright":{"args":["--cdp-endpoint","` + secondaryCDP + `"]}}}`
	if err := os.WriteFile(filepath.Join(root, ".mcp.json"), []byte(mcp), 0o600); err != nil {
		t.Fatal(err)
	}
	start := "BROWSER_CDP=\"${BROWSERCTL_CDP:-http://127.0.0.1:9222}\"\nPORT=\"${BROWSERCTL_MCP_PORT:-" + port + "}\"\n"
	install := "BROWSER_CDP=\"${BROWSERCTL_CDP:-http://127.0.0.1:9222}\"\nPORT=\"${BROWSERCTL_MCP_PORT:-" + port + "}\"\nEnvironment=BROWSERCTL_CDP=${BROWSER_CDP}\nExecStart=start --cdp-endpoint ${BROWSER_CDP}\n"
	repair := "BROWSER_CDP=\"${BROWSERCTL_CDP:-http://127.0.0.1:9222}\"\nBROWSER_MCP_PORT=\"${BROWSERCTL_MCP_PORT:-" + port + "}\"\n"
	for name, body := range map[string]string{
		"start-mcp-server.sh":    start,
		"install-mcp-service.sh": install,
		"repair-connectors.sh":   repair,
	} {
		if err := os.WriteFile(filepath.Join(root, "scripts", name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return root
}
