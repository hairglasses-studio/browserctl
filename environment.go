package browserctl

import (
	"os"
	"os/user"
	"strings"
)

// EnvironmentReport is a normalized host/browser environment diagnosis for
// browser automation surfaces. It intentionally summarizes the resolved desktop
// boundary instead of only echoing ambient shell variables.
type EnvironmentReport struct {
	CurrentUser      string   `json:"current_user,omitempty"`
	DesktopOSUser    string   `json:"desktop_os_user,omitempty"`
	Home             string   `json:"home,omitempty"`
	Display          string   `json:"display,omitempty"`
	WaylandDisplay   string   `json:"wayland_display,omitempty"`
	XDGRuntimeDir    string   `json:"xdg_runtime_dir,omitempty"`
	XDGSessionType   string   `json:"xdg_session_type,omitempty"`
	DBUSSessionBus   string   `json:"dbus_session_bus_address,omitempty"`
	Root             bool     `json:"root"`
	CrossUserDesktop bool     `json:"cross_user_desktop"`
	Wayland          bool     `json:"wayland"`
	X11              bool     `json:"x11"`
	Headless         bool     `json:"headless"`
	BrowserMode      string   `json:"browser_mode,omitempty"`
	BrowserProduct   string   `json:"browser_product,omitempty"`
	Missing          []string `json:"missing,omitempty"`
	Warnings         []string `json:"warnings,omitempty"`
	Suggestions      []string `json:"suggestions,omitempty"`
}

// DetectEnvironment returns a machine-readable browser environment report for a
// resolved browser config.
func DetectEnvironment(cfg Config) EnvironmentReport {
	desktop := EffectiveDesktopEnv(cfg)
	currentUser := currentUsername()
	desktopUser := strings.TrimSpace(cfg.DesktopOSUser)
	if desktopUser == "" {
		desktopUser = currentUser
	}
	report := EnvironmentReport{
		CurrentUser:      currentUser,
		DesktopOSUser:    desktopUser,
		Home:             desktop.Home,
		Display:          desktop.Display,
		WaylandDisplay:   desktop.WaylandDisplay,
		XDGRuntimeDir:    desktop.XDGRuntimeDir,
		XDGSessionType:   desktop.XDGSessionType,
		DBUSSessionBus:   desktop.DBUSSessionBusAddress,
		Root:             os.Geteuid() == 0,
		CrossUserDesktop: desktopUser != "" && currentUser != "" && desktopUser != currentUser,
		Wayland:          strings.TrimSpace(desktop.WaylandDisplay) != "" || strings.EqualFold(desktop.XDGSessionType, "wayland"),
		X11:              strings.TrimSpace(desktop.Display) != "",
		BrowserMode:      cfg.BrowserMode,
		BrowserProduct:   cfg.BrowserProduct,
		Missing:          MissingDesktopEnv(cfg),
	}
	report.Headless = !report.Wayland && !report.X11
	report.Warnings, report.Suggestions = environmentGuidance(report, cfg)
	return report
}

func environmentGuidance(report EnvironmentReport, cfg Config) ([]string, []string) {
	warnings := make([]string, 0, 3)
	suggestions := make([]string, 0, 3)
	if report.Headless && !cfg.Headless {
		warnings = append(warnings, "No Wayland or X11 desktop display was detected for a headed browser launch")
		suggestions = append(suggestions, "Run from the real desktop session or set BROWSERCTL_DESKTOP_OS_USER so browserctl can recover XDG_RUNTIME_DIR and WAYLAND_DISPLAY")
	}
	if len(report.Missing) > 0 {
		warnings = append(warnings, "Desktop environment is incomplete for managed browser fallback")
		suggestions = append(suggestions, "Repair the desktop environment before managed browser launch, or use a reachable Chrome/CDP endpoint")
	}
	if report.Root && report.CrossUserDesktop {
		warnings = append(warnings, "Browser automation is running as root while targeting another desktop user")
		suggestions = append(suggestions, "Prefer launching Chrome/CDP from the desktop user session and attach from browserctl")
	}
	if report.Wayland && report.X11 {
		warnings = append(warnings, "Both Wayland and DISPLAY are present; browser launches should prefer Wayland on this host")
		suggestions = append(suggestions, "Keep WAYLAND_DISPLAY, XDG_RUNTIME_DIR, XDG_SESSION_TYPE, and DBUS_SESSION_BUS_ADDRESS together when launching browser automation")
	}
	if report.X11 && !report.Wayland {
		warnings = append(warnings, "Only X11 DISPLAY was detected; this can fail on Wayland-first desktops")
		suggestions = append(suggestions, "Use the Wayland desktop boundary when available instead of relying on DISPLAY alone")
	}
	if strings.EqualFold(cfg.BrowserMode, "cdp") && strings.TrimSpace(cfg.CDPEndpoint) == "" {
		warnings = append(warnings, "Browser mode is CDP but no CDP endpoint is configured")
		suggestions = append(suggestions, "Set BROWSERCTL_CDP to a reachable Chrome DevTools Protocol endpoint")
	}
	return dedupeNonEmpty(warnings), dedupeNonEmpty(suggestions)
}

func currentUsername() string {
	if u, err := user.Current(); err == nil && strings.TrimSpace(u.Username) != "" {
		name := strings.TrimSpace(u.Username)
		if idx := strings.LastIndex(name, "\\"); idx >= 0 && idx+1 < len(name) {
			return name[idx+1:]
		}
		return name
	}
	return strings.TrimSpace(os.Getenv("USER"))
}

func dedupeNonEmpty(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}
