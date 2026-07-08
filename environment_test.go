package browserctl

import (
	"strings"
	"testing"
)

func TestDetectEnvironmentPrefersWaylandBoundary(t *testing.T) {
	runtimeDir := t.TempDir()
	t.Setenv("HOME", "/tmp/tester")
	t.Setenv("DISPLAY", ":99")
	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+runtimeDir+"/bus")
	t.Setenv("XDG_SESSION_TYPE", "wayland")

	report := DetectEnvironment(Config{BrowserMode: "managed", BrowserProduct: "chrome"})
	if !report.Wayland || !report.X11 {
		t.Fatalf("DetectEnvironment Wayland/X11 = %v/%v, want both true", report.Wayland, report.X11)
	}
	if report.Headless {
		t.Fatalf("Headless = true, want false")
	}
	if len(report.Missing) != 0 {
		t.Fatalf("Missing = %v, want none", report.Missing)
	}
	if !containsSubstring(report.Suggestions, "WAYLAND_DISPLAY") {
		t.Fatalf("expected Wayland preservation suggestion, got %#v", report.Suggestions)
	}
}

func TestDetectEnvironmentReportsHeadlessMissingDesktop(t *testing.T) {
	t.Setenv("HOME", "/tmp/tester")
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	t.Setenv("XDG_SESSION_TYPE", "")

	report := DetectEnvironment(Config{BrowserMode: "managed", BrowserProduct: "firefox", DesktopOSUser: ""})
	if report.Headless {
		t.Fatalf("Headless = true after default local DISPLAY recovery; want false")
	}
	if report.Display != ":0" {
		t.Fatalf("Display = %q, want fallback :0", report.Display)
	}
}

func TestDetectEnvironmentWarnsForCDPWithoutEndpoint(t *testing.T) {
	t.Setenv("DISPLAY", ":99")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("XDG_RUNTIME_DIR", "")

	report := DetectEnvironment(Config{BrowserMode: "cdp", BrowserProduct: "chrome"})
	if !containsSubstring(report.Warnings, "CDP") {
		t.Fatalf("expected CDP warning, got %#v", report.Warnings)
	}
	if !containsSubstring(report.Suggestions, "BROWSERCTL_CDP") {
		t.Fatalf("expected CDP suggestion, got %#v", report.Suggestions)
	}
}

func containsSubstring(values []string, needle string) bool {
	for _, value := range values {
		if strings.Contains(value, needle) {
			return true
		}
	}
	return false
}
