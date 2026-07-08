// Package browserctl manages a native CDP-endpoint browser-automation
// transport: per-user/per-purpose config resolution, CDP endpoint
// canonicalization, browser profile selection, and the fallback rules that
// decide whether a session attaches to an existing browser over CDP or
// launches a managed Playwright MCP subprocess.
package browserctl

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"time"
)

// Config holds configuration for a browser-automation session (whether it
// attaches over CDP or launches a managed Playwright MCP subprocess).
type Config struct {
	NpxPath                  string
	Headless                 bool
	BrowserDataDir           string
	BrowserProduct           string
	CDPEndpoint              string
	CDPEndpointCanonicalized bool
	RemoteMCPURL             string
	BrowserMode              string
	ConfigDir                string
	DesktopOSUser            string
	CDPTimeout               time.Duration
	LaunchTimeout            time.Duration
	Purpose                  string
	ChromeProfileName        string
}

// PathResolver resolves the on-disk locations browserctl needs: a per-user
// config directory, a per-user/per-purpose browser profile directory, and
// the desktop OS user that owns the real (headed) browser session. Supply a
// custom implementation (and assign it to Resolver) to plug browserctl into
// an application's own multi-user or multi-tenant directory layout; the
// zero-configuration default follows the XDG base directory spec.
type PathResolver interface {
	// ConfigDir returns the config directory for user. user may be empty,
	// meaning "the default/unnamed user".
	ConfigDir(user string) string
	// ProfileDir returns the persistent browser profile directory for the
	// given user and purpose. purpose is already normalized (never empty;
	// see normalizeBrowserPurpose).
	ProfileDir(user, purpose string) string
	// DesktopOSUser returns the desktop OS user that owns the real (headed)
	// browser session, or "" if unset/unknown — callers fall back to the
	// current process user in that case.
	DesktopOSUser() string
}

// Resolver is the active PathResolver used by DefaultConfig,
// DefaultConfigForUser, and DefaultConfigForPurpose. Override it at program
// startup to plug in a different directory layout; the default follows the
// XDG base directory spec (BROWSERCTL_CONFIG_DIR / XDG_CONFIG_HOME /
// ~/.config, with cross-user desktop-home resolution via
// BROWSERCTL_DESKTOP_OS_USER).
var Resolver PathResolver = defaultXDGResolver{}

// defaultXDGResolver is the zero-configuration PathResolver.
type defaultXDGResolver struct{}

func (defaultXDGResolver) ConfigDir(user string) string {
	root := xdgConfigRoot()
	user = strings.TrimSpace(strings.ToLower(user))
	if user == "" {
		return root
	}
	return filepath.Join(root, "users", user)
}

func (r defaultXDGResolver) ProfileDir(user, purpose string) string {
	base := r.ConfigDir(user)
	if purpose == "" || purpose == defaultBrowserPurpose {
		return filepath.Join(base, "browser-data")
	}
	return filepath.Join(base, "profiles", purpose)
}

func (defaultXDGResolver) DesktopOSUser() string {
	return strings.TrimSpace(os.Getenv("BROWSERCTL_DESKTOP_OS_USER"))
}

// xdgConfigRoot returns the base config directory: BROWSERCTL_CONFIG_DIR if
// set, else XDG_CONFIG_HOME/browserctl, else ~/.config/browserctl. When a
// desktop OS user is configured (BROWSERCTL_DESKTOP_OS_USER) and the process
// is running under a different home directory (e.g. root or a service
// account), the desktop user's home is used instead so a headed browser
// launch lands in the right place.
func xdgConfigRoot() string {
	if root := strings.TrimSpace(os.Getenv("BROWSERCTL_CONFIG_DIR")); root != "" {
		root = expandHomePath(root)
		if filepath.IsAbs(root) {
			return filepath.Clean(root)
		}
		if abs, err := filepath.Abs(root); err == nil {
			return abs
		}
		return filepath.Clean(root)
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "browserctl")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".", ".config", "browserctl")
	}
	if desktopUser := strings.TrimSpace(os.Getenv("BROWSERCTL_DESKTOP_OS_USER")); desktopUser != "" {
		if actualHome := currentProcessHomeDir(); actualHome != "" && filepath.Clean(home) == filepath.Clean(actualHome) {
			if desktopHome := lookupHomeDir(desktopUser); desktopHome != "" {
				return filepath.Join(desktopHome, ".config", "browserctl")
			}
		}
	}
	return filepath.Join(home, ".config", "browserctl")
}

func expandHomePath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	switch {
	case path == "~":
		return home
	case strings.HasPrefix(path, "~/"):
		return filepath.Join(home, path[2:])
	default:
		return path
	}
}

func currentProcessHomeDir() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(u.HomeDir)
}

func lookupHomeDir(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if u, err := user.Lookup(name); err == nil && strings.TrimSpace(u.HomeDir) != "" {
		return u.HomeDir
	}
	if name == "root" {
		return "/root"
	}
	return filepath.Join("/home", name)
}

// resolveUserName normalizes an explicit user name, or returns "" (the
// unnamed/default user) when name is blank. Unlike a tenant-aware
// application, browserctl has no concept of an "active user" to fall back
// to — callers that need one should resolve it themselves before calling
// DefaultConfigForUser/DefaultConfigForPurpose.
func resolveUserName(name string) string {
	return strings.TrimSpace(strings.ToLower(name))
}

// defaultCDPPort derives the fallback CDP debug port when BROWSERCTL_CDP is
// unset: the well-known Chrome default (9222) for the unnamed/empty user, or
// a deterministic-but-distinct port in [9222, 9722) for a named user. This
// keeps multiple named browserctl instances (e.g. parallel test runs, or
// several profiles on one host) from silently colliding on the same default
// port and attaching to the wrong Chrome.
func defaultCDPPort(user string) int {
	user = strings.TrimSpace(user)
	if user == "" {
		return 9222
	}
	hash := 0
	for _, r := range user {
		hash += int(r)
	}
	return 9222 + (hash % 500)
}

// DefaultConfig returns a Config with environment overrides applied, for the
// unnamed default user and default purpose.
func DefaultConfig() Config {
	return DefaultConfigForPurpose("", "")
}

// DefaultConfigForUser returns a Config scoped to the resolved user.
func DefaultConfigForUser(user string) Config {
	return DefaultConfigForPurpose(user, "")
}

// DefaultConfigForPurpose returns a Config scoped to the resolved user and
// browser purpose. purpose is an arbitrary caller-defined label (e.g.
// "inbox", "dashboard") used to give a session its own profile directory and
// its own set of BROWSERCTL_PURPOSE_<PURPOSE>_* env var overrides; the empty
// string (or "default") means the shared default profile.
func DefaultConfigForPurpose(user, purpose string) Config {
	resolvedUser := resolveUserName(user)
	resolvedPurpose := normalizeBrowserPurpose(purpose)
	resolver := Resolver
	if resolver == nil {
		resolver = defaultXDGResolver{}
	}
	cfg := Config{
		NpxPath:        "npx",
		Headless:       false,
		BrowserMode:    "auto",
		BrowserProduct: "chrome",
		ConfigDir:      resolver.ConfigDir(resolvedUser),
		DesktopOSUser:  resolver.DesktopOSUser(),
		CDPTimeout:     30 * time.Second,
		LaunchTimeout:  30 * time.Second,
		Purpose:        resolvedPurpose,
	}

	if v := os.Getenv("BROWSERCTL_NPX_PATH"); v != "" {
		if _, err := os.Stat(v); err == nil { //nolint:gosec // G703: path is an operator-configured env var (BROWSERCTL_NPX_PATH), not user-controlled input
			cfg.NpxPath = v
		}
	}
	if cfg.NpxPath == "npx" {
		if resolved, err := exec.LookPath("npx"); err == nil {
			cfg.NpxPath = resolved
		} else {
			for _, candidate := range []string{
				"/opt/homebrew/bin/npx",
				"/usr/local/bin/npx",
				filepath.Join(os.Getenv("HOME"), ".nvm/current/bin/npx"),
			} {
				if _, err := os.Stat(candidate); err == nil { //nolint:gosec // G703: path is from a hardcoded candidate list, not user-controlled input
					cfg.NpxPath = candidate
					break
				}
			}
		}
	}
	if v := os.Getenv("BROWSERCTL_HEADLESS"); v != "" {
		cfg.Headless = v == "true"
	}
	if v := browserModeEnv(resolvedPurpose); v != "" {
		cfg.BrowserMode = normalizeBrowserMode(v)
	}
	productEnvOverride := false
	if v := browserProductEnv(resolvedPurpose); v != "" {
		cfg.BrowserProduct = normalizeBrowserProduct(v)
		productEnvOverride = true
	}
	if v := os.Getenv("BROWSERCTL_CDP_TIMEOUT_SECONDS"); v != "" {
		if parsed, err := time.ParseDuration(strings.TrimSpace(v) + "s"); err == nil && parsed > 0 {
			cfg.CDPTimeout = parsed
		}
	}
	if v := os.Getenv("BROWSERCTL_LAUNCH_TIMEOUT_SECONDS"); v != "" {
		if parsed, err := time.ParseDuration(strings.TrimSpace(v) + "s"); err == nil && parsed > 0 {
			cfg.LaunchTimeout = parsed
			if cfg.CDPTimeout < parsed {
				cfg.CDPTimeout = parsed
			}
		}
	}
	if v := os.Getenv("BROWSERCTL_CDP"); v != "" {
		cfg.CDPEndpoint = v
	}
	if v := browserRemoteEnv(resolvedPurpose); v != "" {
		cfg.RemoteMCPURL = strings.TrimSpace(v)
	}
	if v := os.Getenv("BROWSERCTL_CHROME_PROFILE"); v != "" {
		cfg.ChromeProfileName = v
	}
	if cfg.CDPEndpoint == "" && cfg.BrowserMode != "managed" {
		cfg.CDPEndpoint = fmt.Sprintf("http://127.0.0.1:%d", defaultCDPPort(resolvedUser))
	}
	if canonical := CanonicalizeCDPEndpoint(cfg.CDPEndpoint); canonical != cfg.CDPEndpoint {
		cfg.CDPEndpoint = canonical
		cfg.CDPEndpointCanonicalized = true
	}
	if cfg.BrowserMode == "cdp" && !productEnvOverride {
		cfg.BrowserProduct = "chrome"
	}
	if v := browserDataDirEnv(resolvedPurpose); v != "" {
		cfg.BrowserDataDir = v
	} else {
		cfg.BrowserDataDir = resolver.ProfileDir(resolvedUser, resolvedPurpose)
	}
	if cfg.BrowserProduct == "" {
		cfg.BrowserProduct = "chrome"
	}

	return cfg
}

const defaultBrowserPurpose = "default"

// normalizeBrowserPurpose lowercases and trims purpose, mapping "" to
// defaultBrowserPurpose. Any non-empty purpose is accepted as-is — the
// caller defines what purposes mean; browserctl only uses the value to
// scope profile directories and BROWSERCTL_PURPOSE_<PURPOSE>_* env vars.
func normalizeBrowserPurpose(purpose string) string {
	p := strings.TrimSpace(strings.ToLower(purpose))
	if p == "" {
		return defaultBrowserPurpose
	}
	return p
}

func normalizeBrowserProduct(product string) string {
	switch strings.TrimSpace(strings.ToLower(product)) {
	case "", "chrome":
		return "chrome"
	case "firefox":
		return "firefox"
	case "webkit":
		return "webkit"
	case "msedge":
		return "msedge"
	default:
		return "chrome"
	}
}

// purposeEnvName returns the env var name for the given base suffix (e.g.
// "MODE", "PRODUCT"), scoped to purpose. The default purpose uses the plain
// BROWSERCTL_<SUFFIX> name; any other purpose uses the purpose-scoped
// BROWSERCTL_PURPOSE_<PURPOSE>_<SUFFIX> pattern.
func purposeEnvName(purpose, suffix string) string {
	if purpose == "" || purpose == defaultBrowserPurpose {
		return "BROWSERCTL_" + suffix
	}
	return "BROWSERCTL_PURPOSE_" + strings.ToUpper(purpose) + "_" + suffix
}

func browserModeEnv(purpose string) string {
	return os.Getenv(purposeEnvName(purpose, "MODE"))
}

func browserDataDirEnv(purpose string) string {
	return os.Getenv(purposeEnvName(purpose, "PROFILE_DIR"))
}

func browserRemoteEnv(purpose string) string {
	return os.Getenv(purposeEnvName(purpose, "MCP_URL"))
}

func browserProductEnv(purpose string) string {
	return os.Getenv(purposeEnvName(purpose, "PRODUCT"))
}

// BrowserModeNativeCDP bypasses the Node.js Playwright subprocess entirely and
// uses the Go CDPConn transport directly.
const BrowserModeNativeCDP = "native-cdp"

func normalizeBrowserMode(mode string) string {
	switch strings.TrimSpace(strings.ToLower(mode)) {
	case "remote":
		return "remote"
	case "cdp":
		return "cdp"
	case "extension":
		return "extension"
	case "managed":
		return "managed"
	case BrowserModeNativeCDP:
		return BrowserModeNativeCDP
	default:
		return "auto"
	}
}
