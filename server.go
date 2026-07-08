package browserctl

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hairglasses-studio/browserctl/toolrun"
)

// MCPServerOptions configures the long-lived Playwright MCP HTTP server used
// by connector workflows.
type MCPServerOptions struct {
	DesktopUser     string
	ConfigDir       string
	CDPEndpoint     string
	Mode            string
	Port            int
	LogFile         string
	OutputDir       string
	BrowserDataDir  string
	NPMCacheDir     string
	BrowserProduct  string
	LauncherPath    string
	PreferExtension bool
}

// MCPServerPlan is a typed, testable launch plan for a Playwright MCP server.
type MCPServerPlan struct {
	URL              string   `json:"url"`
	EffectiveMode    string   `json:"effective_mode"`
	Command          string   `json:"command"`
	Args             []string `json:"args"`
	Env              []string `json:"env"`
	WorkingDir       string   `json:"working_dir"`
	LogFile          string   `json:"log_file,omitempty"`
	AlreadyReachable bool     `json:"already_reachable"`
}

// DefaultMCPServerOptions resolves the same defaults the shell launcher used,
// but through browserctl's typed desktop/config environment path.
func DefaultMCPServerOptions() MCPServerOptions {
	cfg := DefaultConfig()
	desktop := EffectiveDesktopEnv(cfg)
	configDir := strings.TrimSpace(cfg.ConfigDir)
	if configDir == "" {
		configDir = filepath.Join(desktop.Home, ".config", "browserctl")
	}
	desktopUser := strings.TrimSpace(cfg.DesktopOSUser)
	if desktopUser == "" {
		desktopUser = currentUsername()
	}
	port := 8931
	if v := strings.TrimSpace(os.Getenv("BROWSERCTL_MCP_PORT")); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			port = parsed
		}
	}
	mode := strings.TrimSpace(os.Getenv("BROWSERCTL_MCP_SERVER_MODE"))
	if mode == "" {
		mode = "auto"
	}
	logFile := strings.TrimSpace(os.Getenv("BROWSERCTL_MCP_LOG"))
	if logFile == "" {
		logFile = filepath.Join(os.TempDir(), "browserctl-mcp-"+desktopUser+".log")
	}
	npmCache := strings.TrimSpace(os.Getenv("BROWSERCTL_NPM_CACHE_DIR"))
	if npmCache == "" {
		npmCache = filepath.Join(desktop.Home, ".npm")
	}
	return MCPServerOptions{
		DesktopUser:     desktopUser,
		ConfigDir:       configDir,
		CDPEndpoint:     cfg.CDPEndpoint,
		Mode:            mode,
		Port:            port,
		LogFile:         logFile,
		OutputDir:       filepath.Join(configDir, "playwright-mcp"),
		BrowserDataDir:  filepath.Join(configDir, "browser-data"),
		NPMCacheDir:     npmCache,
		BrowserProduct:  cfg.BrowserProduct,
		LauncherPath:    "browser-mcp-server",
		PreferExtension: strings.EqualFold(os.Getenv("BROWSERCTL_PREFER_EXTENSION"), "true"),
	}
}

// BuildMCPServerPlan returns the exact command/env that RunMCPServer will use.
func BuildMCPServerPlan(ctx context.Context, opts MCPServerOptions) (MCPServerPlan, error) {
	opts = normalizeMCPServerOptions(opts)
	cfg := Config{
		NpxPath:        DefaultConfig().NpxPath,
		Headless:       false,
		BrowserDataDir: opts.BrowserDataDir,
		BrowserProduct: opts.BrowserProduct,
		CDPEndpoint:    opts.CDPEndpoint,
		BrowserMode:    normalizeBrowserMode(opts.Mode),
		ConfigDir:      opts.ConfigDir,
		DesktopOSUser:  opts.DesktopUser,
		CDPTimeout:     30 * time.Second,
		LaunchTimeout:  30 * time.Second,
		Purpose:        defaultBrowserPurpose,
	}
	mode := cfg.BrowserMode
	if mode == "auto" {
		switch {
		case CDPEndpointReachable(ctx, cfg.CDPEndpoint):
			mode = "cdp"
		case opts.PreferExtension:
			mode = "extension"
		default:
			mode = "managed"
		}
	}
	if mode == "cdp" && !CDPEndpointReachable(ctx, cfg.CDPEndpoint) {
		return MCPServerPlan{}, fmt.Errorf("CDP endpoint is not reachable: %s", cfg.CDPEndpoint)
	}
	serverURL := fmt.Sprintf("http://localhost:%d/mcp", opts.Port)
	args := []string{"-y", "@playwright/mcp@latest", "--port", strconv.Itoa(opts.Port), "--shared-browser-context", "--save-session", "--output-dir", opts.OutputDir}
	switch mode {
	case "cdp":
		args = append(args, "--cdp-endpoint", cfg.CDPEndpoint)
	case "extension":
		args = append(args, "--extension")
	case "managed":
		args = append(args, "--browser", cfg.BrowserProduct, "--user-data-dir", opts.BrowserDataDir)
	default:
		return MCPServerPlan{}, fmt.Errorf("unsupported browser MCP server mode %q", mode)
	}
	env := browserCommandEnv(cfg)
	env = upsertEnv(env, "BROWSERCTL_MCP_PORT", strconv.Itoa(opts.Port))
	env = upsertEnv(env, "BROWSERCTL_MCP_LOG", opts.LogFile)
	env = upsertEnv(env, "NPM_CONFIG_CACHE", opts.NPMCacheDir)
	env = upsertEnv(env, "npm_config_cache", opts.NPMCacheDir)
	return MCPServerPlan{
		URL:              serverURL,
		EffectiveMode:    mode,
		Command:          cfg.NpxPath,
		Args:             args,
		Env:              env,
		WorkingDir:       EffectiveDesktopEnv(cfg).Home,
		LogFile:          opts.LogFile,
		AlreadyReachable: RemoteEndpointReachable(serverURL, 1500*time.Millisecond),
	}, nil
}

// RunMCPServer starts the Playwright MCP server in the foreground.
func RunMCPServer(ctx context.Context, opts MCPServerOptions) error {
	return RunMCPServerWithRunner(ctx, opts, toolrun.ExecRunner{})
}

// RunMCPServerWithRunner starts the Playwright MCP server with an injected
// command runner. This keeps the foreground launcher unit-testable without
// spawning npx or a browser.
func RunMCPServerWithRunner(ctx context.Context, opts MCPServerOptions, runner toolrun.Runner) error {
	plan, err := BuildMCPServerPlan(ctx, opts)
	if err != nil {
		return err
	}
	if plan.AlreadyReachable {
		fmt.Println(plan.URL)
		return nil
	}
	if runner == nil {
		runner = toolrun.ExecRunner{}
	}
	if err := os.MkdirAll(filepath.Dir(plan.LogFile), 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(envValue(plan.Env, "NPM_CONFIG_CACHE"), 0o700); err != nil {
		return err
	}
	return runner.Run(ctx, toolrun.Command{
		Name:   plan.Command,
		Args:   plan.Args,
		Env:    plan.Env,
		Dir:    plan.WorkingDir,
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	})
}

// RenderMCPServerServiceUnit renders a systemd user unit that starts the
// native browser-mcp-server binary instead of the legacy shell launcher.
func RenderMCPServerServiceUnit(opts MCPServerOptions) (string, string, error) {
	opts = normalizeMCPServerOptions(opts)
	cfg := Config{ConfigDir: opts.ConfigDir, DesktopOSUser: opts.DesktopUser, BrowserMode: opts.Mode, BrowserProduct: opts.BrowserProduct, CDPEndpoint: opts.CDPEndpoint}
	desktop := EffectiveDesktopEnv(cfg)
	servicePath := filepath.Join(desktop.Home, ".config", "systemd", "user", "browserctl-mcp.service")
	launcherPath := strings.TrimSpace(opts.LauncherPath)
	if launcherPath == "" {
		launcherPath = "browser-mcp-server"
	}
	execStart := launcherPath
	if !strings.Contains(launcherPath, "/") {
		execStart = "/usr/bin/env " + launcherPath
	}

	var b strings.Builder
	fmt.Fprintln(&b, "[Unit]")
	fmt.Fprintln(&b, "Description=browserctl Playwright MCP server")
	fmt.Fprintln(&b, "After=default.target")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "[Service]")
	fmt.Fprintln(&b, "Type=simple")
	fmt.Fprintf(&b, "WorkingDirectory=%s\n", desktop.Home)
	fmt.Fprintf(&b, "Environment=HOME=%s\n", desktop.Home)
	fmt.Fprintf(&b, "Environment=USER=%s\n", opts.DesktopUser)
	fmt.Fprintf(&b, "Environment=LOGNAME=%s\n", opts.DesktopUser)
	fmt.Fprintf(&b, "Environment=BROWSERCTL_DESKTOP_OS_USER=%s\n", opts.DesktopUser)
	fmt.Fprintf(&b, "Environment=BROWSERCTL_CONFIG_DIR=%s\n", opts.ConfigDir)
	fmt.Fprintf(&b, "Environment=BROWSERCTL_CDP=%s\n", opts.CDPEndpoint)
	fmt.Fprintf(&b, "Environment=BROWSERCTL_MCP_PORT=%d\n", opts.Port)
	fmt.Fprintf(&b, "Environment=BROWSERCTL_MCP_LOG=%s\n", opts.LogFile)
	if desktop.XDGRuntimeDir != "" {
		fmt.Fprintf(&b, "Environment=XDG_RUNTIME_DIR=%s\n", desktop.XDGRuntimeDir)
	}
	if desktop.XDGSessionType != "" {
		fmt.Fprintf(&b, "Environment=XDG_SESSION_TYPE=%s\n", desktop.XDGSessionType)
	}
	if desktop.WaylandDisplay != "" {
		fmt.Fprintf(&b, "Environment=WAYLAND_DISPLAY=%s\n", desktop.WaylandDisplay)
	}
	if desktop.DBUSSessionBusAddress != "" {
		fmt.Fprintf(&b, "Environment=DBUS_SESSION_BUS_ADDRESS=%s\n", desktop.DBUSSessionBusAddress)
	}
	if desktop.Display != "" && desktop.WaylandDisplay == "" {
		fmt.Fprintf(&b, "Environment=DISPLAY=%s\n", desktop.Display)
	}
	fmt.Fprintf(&b, "ExecStart=%s --foreground --desktop-user %s --config-dir %s --cdp-endpoint %s --mode %s --port %d --log-file %s\n", execStart, opts.DesktopUser, opts.ConfigDir, opts.CDPEndpoint, opts.Mode, opts.Port, opts.LogFile)
	fmt.Fprintln(&b, "Restart=always")
	fmt.Fprintln(&b, "RestartSec=5")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "[Install]")
	fmt.Fprintln(&b, "WantedBy=default.target")
	return b.String(), servicePath, nil
}

func normalizeMCPServerOptions(opts MCPServerOptions) MCPServerOptions {
	defaults := DefaultMCPServerOptions()
	if strings.TrimSpace(opts.DesktopUser) == "" {
		opts.DesktopUser = defaults.DesktopUser
	}
	if strings.TrimSpace(opts.ConfigDir) == "" {
		opts.ConfigDir = defaults.ConfigDir
	}
	if strings.TrimSpace(opts.CDPEndpoint) == "" {
		opts.CDPEndpoint = defaults.CDPEndpoint
	}
	if strings.TrimSpace(opts.Mode) == "" {
		opts.Mode = defaults.Mode
	}
	opts.Mode = normalizeBrowserMode(opts.Mode)
	if opts.Port <= 0 {
		opts.Port = defaults.Port
	}
	if strings.TrimSpace(opts.LogFile) == "" {
		opts.LogFile = filepath.Join(os.TempDir(), "browserctl-mcp-"+opts.DesktopUser+".log")
	}
	if strings.TrimSpace(opts.OutputDir) == "" {
		opts.OutputDir = filepath.Join(opts.ConfigDir, "playwright-mcp")
	}
	if strings.TrimSpace(opts.BrowserDataDir) == "" {
		opts.BrowserDataDir = filepath.Join(opts.ConfigDir, "browser-data")
	}
	if strings.TrimSpace(opts.NPMCacheDir) == "" {
		desktop := EffectiveDesktopEnv(Config{DesktopOSUser: opts.DesktopUser})
		if desktop.Home != "" {
			opts.NPMCacheDir = filepath.Join(desktop.Home, ".npm")
		} else {
			opts.NPMCacheDir = defaults.NPMCacheDir
		}
	}
	if strings.TrimSpace(opts.BrowserProduct) == "" {
		opts.BrowserProduct = "chrome"
	}
	if strings.TrimSpace(opts.LauncherPath) == "" {
		opts.LauncherPath = defaults.LauncherPath
	}
	return opts
}

func upsertEnv(env []string, key, value string) []string {
	prefix := key + "="
	for i, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

func envValue(env []string, key string) string {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix)
		}
	}
	return ""
}
