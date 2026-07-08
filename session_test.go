package browserctl

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
)

func TestResolvePlaywrightToolCallUsesModernEvaluateAlias(t *testing.T) {
	toolName, args := resolvePlaywrightToolCall("browser_console_execute", map[string]any{
		"expression": "return 1",
	}, map[string]bool{
		"browser_evaluate": true,
	})

	if toolName != "browser_evaluate" {
		t.Fatalf("toolName = %q, want browser_evaluate", toolName)
	}
	if _, ok := args["expression"]; ok {
		t.Fatal("expression arg should be rewritten away")
	}
	if got := args["function"]; got != "() => eval(\"return 1\")" {
		t.Fatalf("function arg = %#v, want wrapped evaluate function", got)
	}
}

func TestResolvePlaywrightToolCallKeepsLegacyToolWhenAvailable(t *testing.T) {
	toolName, args := resolvePlaywrightToolCall("browser_console_execute", map[string]any{
		"expression": "return 1",
	}, map[string]bool{
		"browser_console_execute": true,
		"browser_evaluate":        true,
	})

	if toolName != "browser_console_execute" {
		t.Fatalf("toolName = %q, want browser_console_execute", toolName)
	}
	if got := args["expression"]; got != "return 1" {
		t.Fatalf("expression arg = %#v, want %q", got, "return 1")
	}
}

func TestFallbackPlaywrightToolCallUsesEvaluateAlias(t *testing.T) {
	toolName, args := fallbackPlaywrightToolCall("browser_console_execute", map[string]any{
		"expression": "return 1",
	}, nil, "browser_console_execute")

	if toolName != "browser_evaluate" {
		t.Fatalf("toolName = %q, want browser_evaluate", toolName)
	}
	if got := args["function"]; got != "() => eval(\"return 1\")" {
		t.Fatalf("function arg = %#v, want wrapped evaluate function", got)
	}
}

// TestIsPlaywrightPageFunctionBody covers defect #9: evaluate/run_code's CDP-
// native fallback (browser_run_code -> browser_evaluate) executes code inside
// the browser's JS context, where the Playwright `page` object referenced by
// a genuine page function does not exist. IsPlaywrightPageFunctionBody is the
// detector used to catch this mismatch before it silently returns undefined.
func TestIsPlaywrightPageFunctionBody(t *testing.T) {
	cases := []struct {
		name string
		code string
		want bool
	}{
		{"async page arrow", "async (page) => { return await page.title(); }", true},
		{"sync page arrow no parens", "page => page.url()", true},
		{"async page arrow no parens", "async page => await page.click('button')", true},
		{"destructured page arrow", "async ({ page }) => { return await page.title(); }", true},
		{"bare page dot reference mid-body", "const t = await page.title(); return t;", true},
		{"plain document JS", "return document.title;", false},
		{"plain window JS", "() => { return window.location.href; }", false},
		{"empty", "", false},
		{"whitespace only", "   \n\t  ", false},
		{"unrelated identifier containing page substring", "return homepage.length;", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsPlaywrightPageFunctionBody(tc.code); got != tc.want {
				t.Fatalf("IsPlaywrightPageFunctionBody(%q) = %v, want %v", tc.code, got, tc.want)
			}
		})
	}
}

func TestIsNativeRunCodeAvailable(t *testing.T) {
	if !isNativeRunCodeAvailable(nil) {
		t.Fatal("nil toolNames (unknown) should be treated as available")
	}
	if !isNativeRunCodeAvailable(map[string]bool{"browser_run_code": true}) {
		t.Fatal("browser_run_code advertised should be available")
	}
	if isNativeRunCodeAvailable(map[string]bool{"browser_evaluate": true}) {
		t.Fatal("browser_run_code not advertised (CDP-attach mode) should not be available")
	}
}

// TestCallTool_RunCodePageFunctionInCDPNativeMode_ReturnsActionableError
// verifies the CallTool-level guard added for defect #9: when the session is
// attached in CDP mode (browser_run_code not advertised, only
// browser_evaluate is) and the caller passes a genuine Playwright page
// function, CallTool fails fast with actionable guidance instead of silently
// executing the code in the wrong (browser-side) JS context and returning
// undefined.
func TestCallTool_RunCodePageFunctionInCDPNativeMode_ReturnsActionableError(t *testing.T) {
	// A non-nil *client.Client is required to pass CallTool's "session not
	// started" nil check. The guard under test returns before ever invoking a
	// method on the client, so an unconnected zero-value client is sufficient
	// and keeps this test free of any live browser/subprocess dependency.
	s := &Session{
		client:    &client.Client{},
		toolNames: map[string]bool{"browser_evaluate": true},
	}

	_, err := s.CallTool(context.Background(), "browser_run_code", map[string]any{
		"code": "async (page) => { return await page.title(); }",
	})
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"run_js", "page", "remote", "BROWSERCTL_MCP_URL"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error message %q does not contain %q", msg, want)
		}
	}
}

func TestWrapBrowserExpressionAsFunctionSupportsElementScope(t *testing.T) {
	got := wrapBrowserExpressionAsFunction("element?.innerText", true)
	if got != "(element) => eval(\"element?.innerText\")" {
		t.Fatalf("wrapped function = %q", got)
	}
}

func TestResolvePlaywrightToolCallUsesTabsCompatibilityAlias(t *testing.T) {
	toolName, args := resolvePlaywrightToolCall("browser_tab_new", map[string]any{
		"url": "https://example.com",
	}, map[string]bool{
		"browser_tabs": true,
	})

	if toolName != "browser_tabs" {
		t.Fatalf("toolName = %q, want browser_tabs", toolName)
	}
	if got := args["action"]; got != "new" {
		t.Fatalf("action arg = %#v, want new", got)
	}
	if got := args["url"]; got != "https://example.com" {
		t.Fatalf("url arg = %#v", got)
	}
}

// TestResolvePlaywrightToolCall_TabCloseSubtractsOneFromIndex verifies that
// when browser_tab_close is aliased to browser_tabs(action=close), the index
// is decremented by 1 to convert from the 1-based numbering shown by
// browser_tab_list to the 0-based index expected by browser_tabs.
func TestResolvePlaywrightToolCall_TabCloseSubtractsOneFromIndex(t *testing.T) {
	cases := []struct {
		name      string
		inIndex   any
		wantIndex float64
	}{
		{"float64 index=1", float64(1), 0},
		{"float64 index=2", float64(2), 1},
		{"float64 index=3", float64(3), 2},
		{"int index=1", int(1), 0},
		{"int64 index=2", int64(2), 1},
		// index=0 must not underflow (stays at 0).
		{"float64 index=0 no-op", float64(0), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			toolName, args := resolvePlaywrightToolCall("browser_tab_close", map[string]any{
				"index": tc.inIndex,
			}, map[string]bool{
				"browser_tabs": true,
			})
			if toolName != "browser_tabs" {
				t.Fatalf("toolName = %q, want browser_tabs", toolName)
			}
			if got := args["action"]; got != "close" {
				t.Fatalf("action = %#v, want close", got)
			}
			gotIdx, ok := args["index"].(float64)
			if !ok {
				t.Fatalf("index = %#v, want float64", args["index"])
			}
			if gotIdx != tc.wantIndex {
				t.Fatalf("index = %v, want %v (input %v)", gotIdx, tc.wantIndex, tc.inIndex)
			}
		})
	}
}

func TestDetectWaylandDisplayFindsNonZeroSocket(t *testing.T) {
	runtimeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runtimeDir, "wayland-1"), []byte{}, 0o644); err != nil {
		t.Fatalf("write wayland socket placeholder: %v", err)
	}
	if got := detectWaylandDisplay(runtimeDir); got != "wayland-1" {
		t.Fatalf("detectWaylandDisplay() = %q, want wayland-1", got)
	}
}

func TestDetectSessionBusAddressFindsSocketPlaceholder(t *testing.T) {
	runtimeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runtimeDir, "bus"), []byte{}, 0o644); err != nil {
		t.Fatalf("write bus placeholder: %v", err)
	}
	want := "unix:path=" + filepath.Join(runtimeDir, "bus")
	if got := detectSessionBusAddress(runtimeDir); got != want {
		t.Fatalf("detectSessionBusAddress() = %q, want %q", got, want)
	}
}

func TestInferSessionTypePrefersWayland(t *testing.T) {
	if got := inferSessionType("wayland-1", ":0"); got != "wayland" {
		t.Fatalf("inferSessionType() = %q, want wayland", got)
	}
}

func TestInferSessionTypeFallsBackToX11(t *testing.T) {
	if got := inferSessionType("", ":0"); got != "x11" {
		t.Fatalf("inferSessionType() = %q, want x11", got)
	}
}

func TestRemoteMCPReachableReturnsTrueForLiveServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if !remoteMCPReachable(srv.URL + "/mcp") {
		t.Fatal("remoteMCPReachable() = false, want true")
	}
}

func TestCDPEndpointReachableReturnsTrueForJSONVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/json/version" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"Browser":"Chrome"}`))
	}))
	defer srv.Close()

	if !CDPEndpointReachable(context.Background(), srv.URL) {
		t.Fatal("CDPEndpointReachable() = false, want true")
	}
}

func TestIsPlaywrightRuntimeMissingError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "missing executable",
			err:  errors.New("browserType.launchPersistentContext: Executable doesn't exist at /home/user/.cache/ms-playwright/firefox-1522/firefox/firefox"),
			want: true,
		},
		{
			name: "playwright install hint",
			err:  errors.New("Please run the following command to download new browsers: npx playwright install"),
			want: true,
		},
		{
			name: "unrelated error",
			err:  errors.New("dial tcp 127.0.0.1:9222: connect: connection refused"),
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isPlaywrightRuntimeMissingError(tc.err); got != tc.want {
				t.Fatalf("isPlaywrightRuntimeMissingError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestIsBrowserProfileInUseError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "firefox lock text",
			err:  errors.New("Firefox is already running, but is not responding. To use Firefox, you must first close the existing Firefox process"),
			want: true,
		},
		{
			name: "singleton lock",
			err:  errors.New("SingletonLock exists in user data dir"),
			want: true,
		},
		{
			name: "other error",
			err:  errors.New("timeout waiting for selector"),
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isBrowserProfileInUseError(tc.err); got != tc.want {
				t.Fatalf("isBrowserProfileInUseError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestPrepareFirefoxShadowProfileDirCopiesAndSkipsLockArtifacts(t *testing.T) {
	source := t.TempDir()
	if err := os.MkdirAll(filepath.Join(source, "storage", "default"), 0o700); err != nil {
		t.Fatalf("create nested source dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(source, "cookies.sqlite"), []byte("cookie-db"), 0o600); err != nil {
		t.Fatalf("write cookies: %v", err)
	}
	if err := os.WriteFile(filepath.Join(source, "storage", "default", "state.json"), []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatalf("write nested state: %v", err)
	}
	for _, name := range []string{".parentlock", "parent.lock", "lock", "SingletonLock"} {
		if err := os.WriteFile(filepath.Join(source, name), []byte("locked"), 0o600); err != nil {
			t.Fatalf("write lock artifact %s: %v", name, err)
		}
	}

	dest, err := prepareFirefoxShadowProfileDir(source, "Test User")
	if err != nil {
		t.Fatalf("prepareFirefoxShadowProfileDir: %v", err)
	}
	if dest == source {
		t.Fatalf("shadow profile path should differ from source: %s", dest)
	}

	if _, err := os.Stat(filepath.Join(dest, "cookies.sqlite")); err != nil {
		t.Fatalf("expected copied cookies.sqlite: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "storage", "default", "state.json")); err != nil {
		t.Fatalf("expected copied nested state.json: %v", err)
	}
	for _, name := range []string{".parentlock", "parent.lock", "lock", "SingletonLock"} {
		if _, err := os.Stat(filepath.Join(dest, name)); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be omitted from shadow profile, stat err=%v", name, err)
		}
	}
}

func TestPrepareFirefoxShadowProfileDirUsesUniquePathsPerCall(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "cookies.sqlite"), []byte("cookie-db"), 0o600); err != nil {
		t.Fatalf("write cookies: %v", err)
	}

	destOne, err := prepareFirefoxShadowProfileDir(source, "Test User")
	if err != nil {
		t.Fatalf("first prepareFirefoxShadowProfileDir: %v", err)
	}
	destTwo, err := prepareFirefoxShadowProfileDir(source, "Test User")
	if err != nil {
		t.Fatalf("second prepareFirefoxShadowProfileDir: %v", err)
	}

	if destOne == destTwo {
		t.Fatalf("expected unique shadow profile paths, got %s", destOne)
	}
	if _, err := os.Stat(filepath.Join(destOne, "cookies.sqlite")); err != nil {
		t.Fatalf("expected first shadow profile to persist after second call: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destTwo, "cookies.sqlite")); err != nil {
		t.Fatalf("expected second shadow profile copy: %v", err)
	}
}

func TestStartManagedLockedRetriesAfterPlaywrightRuntimeInstall(t *testing.T) {
	originalStartHook := managedStartWithArgsHook
	originalInstallHook := installPlaywrightRuntimeHook
	originalShadowHook := prepareFirefoxShadowProfileDirHook
	t.Cleanup(func() {
		managedStartWithArgsHook = originalStartHook
		installPlaywrightRuntimeHook = originalInstallHook
		prepareFirefoxShadowProfileDirHook = originalShadowHook
	})

	attempts := make([][]string, 0, 2)
	managedStartWithArgsHook = func(_ *Session, _ context.Context, mode string, args []string) error {
		if mode != "managed" {
			t.Fatalf("mode = %q, want managed", mode)
		}
		attempts = append(attempts, append([]string(nil), args...))
		if len(attempts) == 1 {
			return errors.New("Executable doesn't exist at /home/user/.cache/ms-playwright/firefox-1522/firefox/firefox")
		}
		return nil
	}

	installedProduct := ""
	installPlaywrightRuntimeHook = func(_ *Session, _ context.Context, product string) error {
		installedProduct = product
		return nil
	}
	prepareFirefoxShadowProfileDirHook = func(string, string) (string, error) {
		t.Fatal("unexpected shadow profile fallback in install-retry test")
		return "", nil
	}

	session := &Session{
		config: Config{
			BrowserProduct: "firefox",
			BrowserDataDir: t.TempDir(),
			LaunchTimeout:  10 * time.Millisecond,
		},
		user:    "testuser",
		purpose: "inbox",
	}
	if err := session.startManagedLocked(context.Background()); err != nil {
		t.Fatalf("startManagedLocked: %v", err)
	}
	if installedProduct != "firefox" {
		t.Fatalf("installed product = %q, want firefox", installedProduct)
	}
	if len(attempts) != 2 {
		t.Fatalf("managed start attempts = %d, want 2", len(attempts))
	}
	if got := managedArgValue(attempts[0], "--browser"); got != "firefox" {
		t.Fatalf("managed --browser arg = %q, want firefox", got)
	}
}

func TestStartManagedLockedRetriesWithShadowProfile(t *testing.T) {
	originalStartHook := managedStartWithArgsHook
	originalInstallHook := installPlaywrightRuntimeHook
	originalShadowHook := prepareFirefoxShadowProfileDirHook
	t.Cleanup(func() {
		managedStartWithArgsHook = originalStartHook
		installPlaywrightRuntimeHook = originalInstallHook
		prepareFirefoxShadowProfileDirHook = originalShadowHook
	})

	attempts := make([][]string, 0, 2)
	managedStartWithArgsHook = func(_ *Session, _ context.Context, mode string, args []string) error {
		if mode != "managed" {
			t.Fatalf("mode = %q, want managed", mode)
		}
		attempts = append(attempts, append([]string(nil), args...))
		if len(attempts) == 1 {
			return errors.New("Firefox is already running, but is not responding")
		}
		return nil
	}

	installPlaywrightRuntimeHook = func(_ *Session, _ context.Context, product string) error {
		t.Fatalf("unexpected install hook call for profile lock path (product=%s)", product)
		return nil
	}

	sourceDir := t.TempDir()
	shadowDir := filepath.Join(t.TempDir(), "shadow")
	shadowCalls := 0
	prepareFirefoxShadowProfileDirHook = func(source, userName string) (string, error) {
		shadowCalls++
		if source != sourceDir {
			t.Fatalf("shadow source = %q, want %q", source, sourceDir)
		}
		if userName != "testuser" {
			t.Fatalf("shadow user = %q, want testuser", userName)
		}
		return shadowDir, nil
	}

	session := &Session{
		config: Config{
			BrowserProduct: "firefox",
			BrowserDataDir: sourceDir,
			LaunchTimeout:  10 * time.Millisecond,
		},
		user:    "testuser",
		purpose: "inbox",
	}
	if err := session.startManagedLocked(context.Background()); err != nil {
		t.Fatalf("startManagedLocked: %v", err)
	}
	if shadowCalls != 1 {
		t.Fatalf("shadow profile preparations = %d, want 1", shadowCalls)
	}
	if len(attempts) != 2 {
		t.Fatalf("managed start attempts = %d, want 2", len(attempts))
	}
	if got := managedArgValue(attempts[1], "--user-data-dir"); got != shadowDir {
		t.Fatalf("managed --user-data-dir arg = %q, want %q", got, shadowDir)
	}
	if session.config.BrowserDataDir != shadowDir {
		t.Fatalf("BrowserDataDir = %q, want %q", session.config.BrowserDataDir, shadowDir)
	}
}

// TestStartManagedLockedChromeDefaultRetriesAfterRuntimeInstall verifies that
// the Playwright runtime auto-install path also fires for chrome (the new
// default product), not only for the explicit firefox opt-in.
func TestStartManagedLockedChromeDefaultRetriesAfterRuntimeInstall(t *testing.T) {
	originalStartHook := managedStartWithArgsHook
	originalInstallHook := installPlaywrightRuntimeHook
	originalShadowHook := prepareFirefoxShadowProfileDirHook
	t.Cleanup(func() {
		managedStartWithArgsHook = originalStartHook
		installPlaywrightRuntimeHook = originalInstallHook
		prepareFirefoxShadowProfileDirHook = originalShadowHook
	})

	attempts := make([][]string, 0, 2)
	managedStartWithArgsHook = func(_ *Session, _ context.Context, mode string, args []string) error {
		if mode != "managed" {
			t.Fatalf("mode = %q, want managed", mode)
		}
		attempts = append(attempts, append([]string(nil), args...))
		if len(attempts) == 1 {
			return errors.New("Executable doesn't exist at /home/user/.cache/ms-playwright/chromium-1234/chrome/chrome")
		}
		return nil
	}

	installedProduct := ""
	installPlaywrightRuntimeHook = func(_ *Session, _ context.Context, product string) error {
		installedProduct = product
		return nil
	}
	prepareFirefoxShadowProfileDirHook = func(string, string) (string, error) {
		t.Fatal("unexpected shadow profile fallback in chrome install-retry test")
		return "", nil
	}

	session := &Session{
		config: Config{
			BrowserProduct: "chrome",
			BrowserDataDir: t.TempDir(),
			LaunchTimeout:  10 * time.Millisecond,
		},
		user:    "testuser",
		purpose: "inbox",
	}
	if err := session.startManagedLocked(context.Background()); err != nil {
		t.Fatalf("startManagedLocked: %v", err)
	}
	if installedProduct != "chrome" {
		t.Fatalf("installed product = %q, want chrome", installedProduct)
	}
	if len(attempts) != 2 {
		t.Fatalf("managed start attempts = %d, want 2", len(attempts))
	}
	if got := managedArgValue(attempts[0], "--browser"); got != "chrome" {
		t.Fatalf("managed --browser arg = %q, want chrome", got)
	}
}

// TestShouldAttemptFirefoxShadowProfileLockedRequiresExplicitFirefox verifies
// that the Firefox shadow-profile fallback is NOT triggered for the chrome
// default — it is an explicit firefox opt-in only.
func TestShouldAttemptFirefoxShadowProfileLockedRequiresExplicitFirefox(t *testing.T) {
	session := &Session{
		config: Config{
			BrowserProduct: "chrome",
			BrowserDataDir: t.TempDir(),
		},
		user:    "testuser",
		purpose: "inbox",
	}
	err := errors.New("profile appears to be in use")
	if session.shouldAttemptFirefoxShadowProfileLocked(err) {
		t.Fatal("shadow profile fallback should not trigger for chrome; only for explicit firefox opt-in")
	}
}

// TestShouldAttemptFirefoxShadowProfileLockedAllowsExplicitFirefox verifies
// that the Firefox shadow-profile fallback still fires when the product is
// explicitly set to firefox (opt-in).
func TestShouldAttemptFirefoxShadowProfileLockedAllowsExplicitFirefox(t *testing.T) {
	session := &Session{
		config: Config{
			BrowserProduct: "firefox",
			BrowserDataDir: t.TempDir(),
		},
		user:    "testuser",
		purpose: "inbox",
	}
	err := errors.New("Firefox is already running, but is not responding")
	if !session.shouldAttemptFirefoxShadowProfileLocked(err) {
		t.Fatal("shadow profile fallback should trigger for explicit firefox opt-in")
	}
}

func managedArgValue(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func TestGetSessionForPurposeReturnsDistinctSessions(t *testing.T) {
	defaultSession := GetSessionForPurpose("alex", "default")
	inboxSession := GetSessionForPurpose("alex", "inbox")
	if defaultSession == inboxSession {
		t.Fatal("expected distinct sessions for different browser purposes")
	}
}

func TestMissingDesktopEnvAllowsDisplayOnly(t *testing.T) {
	t.Setenv("DISPLAY", ":99")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("XDG_RUNTIME_DIR", "")

	if missing := MissingDesktopEnv(Config{}); len(missing) != 0 {
		t.Fatalf("MissingDesktopEnv() = %v, want no missing vars when DISPLAY is present", missing)
	}
}

func TestEffectiveDesktopEnvRecoversSessionBusFromRuntimeDir(t *testing.T) {
	runtimeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runtimeDir, "bus"), []byte{}, 0o644); err != nil {
		t.Fatalf("write bus placeholder: %v", err)
	}

	t.Setenv("HOME", "/tmp/tester")
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	t.Setenv("XDG_SESSION_TYPE", "")

	env := EffectiveDesktopEnv(Config{})
	want := "unix:path=" + filepath.Join(runtimeDir, "bus")
	if env.DBUSSessionBusAddress != want {
		t.Fatalf("DBUSSessionBusAddress = %q, want %q", env.DBUSSessionBusAddress, want)
	}
}

func TestEffectiveDesktopEnvDoesNotInventDisplayWhenWaylandIsPresent(t *testing.T) {
	t.Setenv("HOME", "/tmp/tester")
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	t.Setenv("XDG_SESSION_TYPE", "")

	env := EffectiveDesktopEnv(Config{})
	if env.Display != "" {
		t.Fatalf("Display = %q, want empty when Wayland is available", env.Display)
	}
	if env.XDGSessionType != "wayland" {
		t.Fatalf("XDGSessionType = %q, want wayland", env.XDGSessionType)
	}
	if missing := MissingDesktopEnv(Config{}); len(missing) != 0 {
		t.Fatalf("MissingDesktopEnv() = %v, want no missing vars", missing)
	}
}

func TestBrowserCommandEnvPrefersWaylandOverAmbientDisplay(t *testing.T) {
	t.Setenv("HOME", "/tmp/tester")
	t.Setenv("DISPLAY", ":99")
	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/tmp/bus")
	t.Setenv("XDG_SESSION_TYPE", "wayland")

	env := browserCommandEnv(Config{})
	envMap := map[string]string{}
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		envMap[key] = value
	}
	if _, ok := envMap["DISPLAY"]; ok {
		t.Fatalf("DISPLAY should be omitted for Wayland browser launches, got %q", envMap["DISPLAY"])
	}
	if got := envMap["WAYLAND_DISPLAY"]; got != "wayland-1" {
		t.Fatalf("WAYLAND_DISPLAY = %q, want wayland-1", got)
	}
}

func TestBrowserCommandEnvRecoversDesktopRuntimeForRootCrossUserLaunch(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("root-only behavior")
	}
	desktopUser, runtimeDir := findCrossUserDesktopUser(t)

	t.Setenv("HOME", "/root")
	t.Setenv("DISPLAY", ":99")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	t.Setenv("XDG_SESSION_TYPE", "")

	env := browserCommandEnv(Config{
		ConfigDir:      filepath.Join("/home", desktopUser, ".config/browserctl"),
		DesktopOSUser:  desktopUser,
		BrowserDataDir: filepath.Join("/home", desktopUser, ".config/browserctl/profiles/inbox"),
	})

	envMap := map[string]string{}
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		envMap[key] = value
	}

	if got := envMap["HOME"]; got != "/root" {
		t.Fatalf("HOME = %q, want /root for root cross-user browser launches", got)
	}
	if got := envMap["XDG_RUNTIME_DIR"]; got != runtimeDir {
		t.Fatalf("XDG_RUNTIME_DIR = %q, want %q for recovered cross-user runtime", got, runtimeDir)
	}
	wantWayland := detectWaylandDisplay(runtimeDir)
	if got := envMap["WAYLAND_DISPLAY"]; got != wantWayland {
		t.Fatalf("WAYLAND_DISPLAY = %q, want %q for recovered cross-user runtime", got, wantWayland)
	}
	wantBus := detectSessionBusAddress(runtimeDir)
	if got := envMap["DBUS_SESSION_BUS_ADDRESS"]; got != wantBus {
		t.Fatalf("DBUS_SESSION_BUS_ADDRESS = %q, want %q", got, wantBus)
	}
	wantSessionType := inferSessionType(wantWayland, ":99")
	if got := envMap["XDG_SESSION_TYPE"]; got != wantSessionType {
		t.Fatalf("XDG_SESSION_TYPE = %q, want %q", got, wantSessionType)
	}
	if got := envMap["BROWSERCTL_DATA_DIR"]; got != filepath.Join("/home", desktopUser, ".config/browserctl/profiles/inbox") {
		t.Fatalf("BROWSERCTL_DATA_DIR = %q", got)
	}
}

func findCrossUserDesktopUser(t *testing.T) (string, string) {
	t.Helper()

	entries, err := os.ReadDir("/run/user")
	if err != nil {
		t.Skipf("read /run/user: %v", err)
	}
	for _, entry := range entries {
		uid := strings.TrimSpace(entry.Name())
		if uid == "" || uid == "0" {
			continue
		}
		runtimeDir := filepath.Join("/run/user", uid)
		info, err := os.Stat(runtimeDir)
		if err != nil || !info.IsDir() {
			continue
		}
		u, err := user.LookupId(uid)
		if err != nil {
			continue
		}
		if strings.TrimSpace(u.HomeDir) == "" || strings.TrimSpace(u.HomeDir) == "/root" {
			continue
		}
		return u.Username, runtimeDir
	}
	t.Skip("no non-root desktop runtime found")
	return "", ""
}
