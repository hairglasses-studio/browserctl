package browserctl

import (
	"context"
	"strings"
	"testing"

	"github.com/hairglasses-studio/browserctl/toolrun"
)

func TestBuildMCPServerPlanManagedUsesTypedBrowserEnv(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	t.Setenv("XDG_SESSION_TYPE", "wayland")
	t.Setenv("DISPLAY", ":99")

	plan, err := BuildMCPServerPlan(context.Background(), MCPServerOptions{
		DesktopUser:    "testuser",
		ConfigDir:      "/tmp/browserctl-testuser",
		Mode:           "managed",
		Port:           8944,
		LogFile:        "/tmp/browserctl-testuser.log",
		BrowserDataDir: "/tmp/browserctl-testuser/browser-data",
		OutputDir:      "/tmp/browserctl-testuser/playwright-mcp",
		NPMCacheDir:    "/tmp/browserctl-testuser/npm",
		BrowserProduct: "chrome",
	})
	if err != nil {
		t.Fatalf("BuildMCPServerPlan: %v", err)
	}
	if plan.EffectiveMode != "managed" {
		t.Fatalf("mode = %q, want managed", plan.EffectiveMode)
	}
	joinedArgs := strings.Join(plan.Args, " ")
	for _, want := range []string{"@playwright/mcp@latest", "--port 8944", "--shared-browser-context", "--save-session", "--browser chrome", "--user-data-dir /tmp/browserctl-testuser/browser-data"} {
		if !strings.Contains(joinedArgs, want) {
			t.Fatalf("args missing %q: %q", want, joinedArgs)
		}
	}
	joinedEnv := "\n" + strings.Join(plan.Env, "\n") + "\n"
	for _, want := range []string{"BROWSERCTL_CONFIG_DIR=/tmp/browserctl-testuser", "BROWSERCTL_MCP_PORT=8944", "NPM_CONFIG_CACHE=/tmp/browserctl-testuser/npm", "WAYLAND_DISPLAY=wayland-1"} {
		if !strings.Contains(joinedEnv, "\n"+want+"\n") {
			t.Fatalf("env missing %q:\n%s", want, joinedEnv)
		}
	}
}

func TestRenderMCPServerServiceUnitUsesNativeLauncher(t *testing.T) {
	t.Setenv("HOME", "/home/testuser")
	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	t.Setenv("XDG_SESSION_TYPE", "wayland")

	unit, path, err := RenderMCPServerServiceUnit(MCPServerOptions{
		DesktopUser:  "testuser",
		ConfigDir:    "/home/testuser/.config/browserctl",
		CDPEndpoint:  "http://127.0.0.1:9222",
		Mode:         "cdp",
		Port:         8931,
		LogFile:      "/tmp/browserctl-mcp-testuser.log",
		LauncherPath: "/usr/local/bin/browser-mcp-server",
	})
	if err != nil {
		t.Fatalf("RenderMCPServerServiceUnit: %v", err)
	}
	if path != "/home/testuser/.config/systemd/user/browserctl-mcp.service" {
		t.Fatalf("path = %q", path)
	}
	for _, want := range []string{
		"Environment=WAYLAND_DISPLAY=wayland-1",
		"Environment=BROWSERCTL_CDP=http://127.0.0.1:9222",
		"ExecStart=/usr/local/bin/browser-mcp-server --foreground --desktop-user testuser",
		"--config-dir /home/testuser/.config/browserctl",
		"--mode cdp",
		"--port 8931",
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("unit missing %q:\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "start-browser-mcp-server.sh") {
		t.Fatalf("unit should not reference legacy shell launcher:\n%s", unit)
	}
}

func TestRunMCPServerWithRunnerUsesInjectedCommandRunner(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var seen []toolrun.Command
	runner := toolrun.RunnerFunc(func(ctx context.Context, cmd toolrun.Command) error {
		seen = append(seen, cmd)
		return nil
	})

	err := RunMCPServerWithRunner(context.Background(), MCPServerOptions{
		DesktopUser:    "testuser",
		ConfigDir:      t.TempDir(),
		Mode:           "managed",
		Port:           18831,
		LogFile:        t.TempDir() + "/browser.log",
		NPMCacheDir:    t.TempDir() + "/npm",
		BrowserProduct: "chrome",
	}, runner)
	if err != nil {
		t.Fatalf("RunMCPServerWithRunner: %v", err)
	}
	if len(seen) != 1 {
		t.Fatalf("runner calls = %d, want 1", len(seen))
	}
	if seen[0].Name == "" {
		t.Fatalf("runner command name is empty: %+v", seen[0])
	}
	joinedArgs := strings.Join(seen[0].Args, " ")
	for _, want := range []string{"@playwright/mcp@latest", "--port 18831", "--browser chrome"} {
		if !strings.Contains(joinedArgs, want) {
			t.Fatalf("runner args missing %q: %q", want, joinedArgs)
		}
	}
	joinedEnv := "\n" + strings.Join(seen[0].Env, "\n") + "\n"
	if !strings.Contains(joinedEnv, "\nBROWSERCTL_MCP_PORT=18831\n") {
		t.Fatalf("runner env missing MCP port:\n%s", joinedEnv)
	}
}
