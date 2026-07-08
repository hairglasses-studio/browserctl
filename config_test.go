package browserctl

import (
	"strings"
	"testing"
)

func TestDefaultConfigForUserSupportsExtensionModeAndTimeoutOverride(t *testing.T) {
	t.Setenv("BROWSERCTL_MODE", "extension")
	t.Setenv("BROWSERCTL_LAUNCH_TIMEOUT_SECONDS", "90")
	t.Setenv("BROWSERCTL_CDP_TIMEOUT_SECONDS", "45")

	cfg := DefaultConfigForUser("testuser")
	if cfg.BrowserMode != "extension" {
		t.Fatalf("BrowserMode = %q, want extension", cfg.BrowserMode)
	}
	if cfg.LaunchTimeout.Seconds() != 90 {
		t.Fatalf("LaunchTimeout = %s, want 90s", cfg.LaunchTimeout)
	}
	if cfg.CDPTimeout.Seconds() != 90 {
		t.Fatalf("CDPTimeout = %s, want launch timeout to win at 90s", cfg.CDPTimeout)
	}
}

func TestDefaultConfigForUserSupportsRemoteBrowserServer(t *testing.T) {
	t.Setenv("BROWSERCTL_MODE", "remote")
	t.Setenv("BROWSERCTL_MCP_URL", "http://127.0.0.1:8931/mcp")

	cfg := DefaultConfigForUser("testuser")
	if cfg.BrowserMode != "remote" {
		t.Fatalf("BrowserMode = %q, want remote", cfg.BrowserMode)
	}
	if cfg.RemoteMCPURL != "http://127.0.0.1:8931/mcp" {
		t.Fatalf("RemoteMCPURL = %q", cfg.RemoteMCPURL)
	}
}

func TestDefaultConfigForPurposeScopesProfileDirByPurpose(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("BROWSERCTL_CONFIG_DIR", home+"/.config/browserctl")
	t.Setenv("BROWSERCTL_CHROME_PROFILE", "Profile 9")

	cfg := DefaultConfigForPurpose("alex", "inbox")
	if cfg.Purpose != "inbox" {
		t.Fatalf("Purpose = %q, want inbox", cfg.Purpose)
	}
	if !strings.Contains(cfg.BrowserDataDir, "/users/alex/profiles/inbox") {
		t.Fatalf("unexpected purpose-scoped profile data dir: %s", cfg.BrowserDataDir)
	}
	if cfg.CDPEndpoint == "" {
		t.Fatalf("CDPEndpoint is empty, want default endpoint")
	}
	if cfg.ChromeProfileName != "Profile 9" {
		t.Fatalf("ChromeProfileName = %q, want Profile 9", cfg.ChromeProfileName)
	}
}

func TestDefaultConfigForPurposeHonorsPurposeScopedEnvOverrides(t *testing.T) {
	t.Setenv("BROWSERCTL_PURPOSE_INBOX_MODE", "remote")
	t.Setenv("BROWSERCTL_PURPOSE_INBOX_PRODUCT", "webkit")
	t.Setenv("BROWSERCTL_PURPOSE_INBOX_MCP_URL", "http://127.0.0.1:4010/mcp")
	t.Setenv("BROWSERCTL_PURPOSE_INBOX_PROFILE_DIR", "/tmp/inbox-firefox")

	cfg := DefaultConfigForPurpose("testuser", "inbox")
	if cfg.BrowserMode != "remote" {
		t.Fatalf("BrowserMode = %q, want remote", cfg.BrowserMode)
	}
	if cfg.BrowserProduct != "webkit" {
		t.Fatalf("BrowserProduct = %q, want webkit", cfg.BrowserProduct)
	}
	if cfg.RemoteMCPURL != "http://127.0.0.1:4010/mcp" {
		t.Fatalf("RemoteMCPURL = %q", cfg.RemoteMCPURL)
	}
	if cfg.BrowserDataDir != "/tmp/inbox-firefox" {
		t.Fatalf("BrowserDataDir = %q", cfg.BrowserDataDir)
	}
}

func TestDefaultConfigForPurposeIgnoresDefaultBrowserDataDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("BROWSERCTL_CONFIG_DIR", home+"/.config/browserctl")
	t.Setenv("BROWSERCTL_DATA_DIR", "/tmp/default-chrome-profile")

	cfg := DefaultConfigForPurpose("testuser", "inbox")
	if cfg.BrowserDataDir == "/tmp/default-chrome-profile" {
		t.Fatalf("purpose-scoped BrowserDataDir inherited default browser profile: %q", cfg.BrowserDataDir)
	}
	if !strings.Contains(cfg.BrowserDataDir, "/profiles/inbox") {
		t.Fatalf("purpose-scoped BrowserDataDir = %q, want dedicated profile dir", cfg.BrowserDataDir)
	}
}

func TestDefaultConfigForPurposeHonorsCDPOverride(t *testing.T) {
	t.Setenv("BROWSERCTL_PURPOSE_INBOX_MODE", "cdp")
	t.Setenv("BROWSERCTL_CDP", "http://localhost:9222")

	cfg := DefaultConfigForPurpose("testuser", "inbox")
	if cfg.BrowserMode != "cdp" {
		t.Fatalf("BrowserMode = %q, want cdp", cfg.BrowserMode)
	}
	if cfg.BrowserProduct != "chrome" {
		t.Fatalf("BrowserProduct = %q, want chrome for cdp", cfg.BrowserProduct)
	}
	if cfg.CDPEndpoint != "http://127.0.0.1:9222" {
		t.Fatalf("CDPEndpoint = %q", cfg.CDPEndpoint)
	}
	if !cfg.CDPEndpointCanonicalized {
		t.Fatalf("CDPEndpointCanonicalized = false, want true")
	}
}

func TestCanonicalizeCDPEndpointUsesIPv4LoopbackForChromeDebug(t *testing.T) {
	got := CanonicalizeCDPEndpoint("http://localhost:9222")
	if got != "http://127.0.0.1:9222" {
		t.Fatalf("CanonicalizeCDPEndpoint = %q", got)
	}
}

// TestDefaultConfigForPurposeDefaultCDPEndpoint verifies the fallback CDP
// endpoint when nothing else configures one: the well-known Chrome default
// for the unnamed user.
func TestDefaultConfigForPurposeDefaultCDPEndpoint(t *testing.T) {
	cfg := DefaultConfigForUser("")
	if cfg.CDPEndpoint != DefaultChromeCDPEndpoint {
		t.Fatalf("CDPEndpoint = %q, want default %q", cfg.CDPEndpoint, DefaultChromeCDPEndpoint)
	}
}

// TestDefaultConfigForPurposeNamedUserGetsDistinctPort verifies that a named
// user gets a deterministic, distinct-from-9222 default CDP port, so two
// named browserctl instances don't silently collide on the same endpoint.
func TestDefaultConfigForPurposeNamedUserGetsDistinctPort(t *testing.T) {
	cfg := DefaultConfigForUser("some-named-user")
	if cfg.CDPEndpoint == DefaultChromeCDPEndpoint {
		t.Fatalf("CDPEndpoint = %q, want a distinct per-user default", cfg.CDPEndpoint)
	}
	// Deterministic: calling again for the same user yields the same port.
	cfg2 := DefaultConfigForUser("some-named-user")
	if cfg2.CDPEndpoint != cfg.CDPEndpoint {
		t.Fatalf("CDPEndpoint not deterministic: %q vs %q", cfg.CDPEndpoint, cfg2.CDPEndpoint)
	}
}

// TestCustomPathResolver verifies that overriding the package-level Resolver
// var changes where DefaultConfigForPurpose resolves paths from — the
// injection seam that lets callers plug in their own directory layout.
func TestCustomPathResolver(t *testing.T) {
	prev := Resolver
	defer func() { Resolver = prev }()

	Resolver = stubResolver{
		configDir:     "/opt/myapp/testuser",
		profileDir:    "/opt/myapp/testuser/profiles/inbox",
		desktopOSUser: "svc-browser",
	}

	cfg := DefaultConfigForPurpose("testuser", "inbox")
	if cfg.ConfigDir != "/opt/myapp/testuser" {
		t.Fatalf("ConfigDir = %q, want injected resolver value", cfg.ConfigDir)
	}
	if cfg.BrowserDataDir != "/opt/myapp/testuser/profiles/inbox" {
		t.Fatalf("BrowserDataDir = %q, want injected resolver value", cfg.BrowserDataDir)
	}
	if cfg.DesktopOSUser != "svc-browser" {
		t.Fatalf("DesktopOSUser = %q, want injected resolver value", cfg.DesktopOSUser)
	}
}

type stubResolver struct {
	configDir     string
	profileDir    string
	desktopOSUser string
}

func (s stubResolver) ConfigDir(string) string          { return s.configDir }
func (s stubResolver) ProfileDir(string, string) string { return s.profileDir }
func (s stubResolver) DesktopOSUser() string            { return s.desktopOSUser }
