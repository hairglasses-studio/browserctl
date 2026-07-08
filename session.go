package browserctl

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// Session manages the Playwright MCP subprocess lifecycle.
type Session struct {
	mu             sync.Mutex
	client         *client.Client
	toolNames      map[string]bool
	config         Config
	activeMode     string
	started        bool
	user           string
	purpose        string
	cdpFingerprint string // webSocketDebuggerUrl from /json/version, changes on Chrome restart

	// Remote-reroute transport (see remote_reroute.go): a lazily-created,
	// separately-mutex-guarded MCP client used ONLY for TRANSPARENT RE-ROUTE
	// of genuine Playwright page functions when the primary session (above)
	// is CDP-attached and does not advertise browser_run_code. This is
	// deliberately kept apart from the primary client/toolNames/activeMode
	// fields: it is a side-channel to the remote Playwright MCP endpoint
	// (BROWSERCTL_MCP_URL) and must never replace, or be replaced by, the
	// primary session's own transport lifecycle (EnsureStarted/startLocked
	// never touch it; Close tears it down as a courtesy, documented below).
	remoteRerouteMu        sync.Mutex
	remoteRerouteClient    *client.Client
	remoteRerouteToolNames map[string]bool

	// wedgeMu guards wedgeHits, tracked independently of mu so recording a
	// wedge hit never contends with the primary client-mutation lock used by
	// EnsureStarted/CallTool's error path.
	wedgeMu   sync.Mutex
	wedgeHits []time.Time
}

// Wedge detection (W4-C, browser-architecture plan (b) fix-direction 3): the
// remote/managed Playwright MCP subprocess path has no background heartbeat,
// unlike the native-cdp path's cdpUserSession (cdpsession.go). A "wedge"
// (process alive, socket open, every RPC times out or returns empty) is not
// caught by client.Ping or OnConnectionLost, since the transport itself is
// fine -- only the payload is suspiciously empty. CallTool below counts
// consecutive non-error, empty/malformed results per Session and forces a
// respawn once the threshold fires within the window, reusing the same
// closeClientLocked + next-EnsureStarted respawn path EnsureStarted already
// uses for CDP-fingerprint drift (see the cdpBrowserFingerprint check above)
// rather than inventing a second respawn code path.
const (
	// browserWedgeThreshold is the number of consecutive suspiciously
	// empty/malformed CallTool results within browserWedgeWindow that force
	// a session respawn.
	browserWedgeThreshold = 3
	// browserWedgeWindow is the sliding window consecutive wedge hits must
	// fall within to count toward browserWedgeThreshold. A successful call,
	// or a hit outside the window, resets the count.
	browserWedgeWindow = 60 * time.Second
)

// recordWedgeHit appends a wedge timestamp, prunes hits older than
// browserWedgeWindow relative to now, and returns the resulting count of
// hits still within the window (including the one just recorded).
func (s *Session) recordWedgeHit(now time.Time) int {
	s.wedgeMu.Lock()
	defer s.wedgeMu.Unlock()
	cutoff := now.Add(-browserWedgeWindow)
	kept := s.wedgeHits[:0]
	for _, t := range s.wedgeHits {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	kept = append(kept, now)
	s.wedgeHits = kept
	return len(kept)
}

// resetWedgeHits clears the wedge counter, e.g. after a successful call or a
// forced respawn.
func (s *Session) resetWedgeHits() {
	s.wedgeMu.Lock()
	defer s.wedgeMu.Unlock()
	s.wedgeHits = nil
}

// wedgeHitCount reports the current number of in-window wedge hits. Exposed
// for tests; not part of the public API.
func (s *Session) wedgeHitCount() int {
	s.wedgeMu.Lock()
	defer s.wedgeMu.Unlock()
	return len(s.wedgeHits)
}

// isWedgedToolResult reports whether a non-error CallTool response looks
// suspiciously empty/malformed -- the literal "wedged" failure mode where the
// Playwright/CDP transport is alive and returns a well-formed, non-error
// response envelope, but the payload itself is empty, indicating the
// subprocess is not actually processing the call.
//
// TODO: replace with common.IsTransportNil once W4-B lands (see
// internal/mcp/tools/common/errors_classify.go or errors.go); this is a
// local nil-response predicate written independently so this lane does not
// block on that parallel lane's merge.
func isWedgedToolResult(result *mcp.CallToolResult) bool {
	if result == nil {
		return true
	}
	if result.IsError {
		// CallTool's err==nil branch means the transport call itself
		// succeeded; an explicit IsError result still carries real error
		// content from the far end and is a normal failure, not a wedge.
		return false
	}
	if result.StructuredContent != nil {
		return false
	}
	if len(result.Content) == 0 {
		return true
	}
	for _, item := range result.Content {
		text, ok := item.(mcp.TextContent)
		if !ok {
			// Non-text content (image, resource, etc.) counts as populated.
			return false
		}
		if strings.TrimSpace(text.Text) != "" {
			return false
		}
	}
	// Every content item was TextContent with empty/whitespace text.
	return true
}

var (
	globalSessions   = make(map[string]*Session)
	globalSessionsMu sync.Mutex
	// Test seams for startManagedLocked path tests.
	managedStartWithArgsHook           func(*Session, context.Context, string, []string) error
	installPlaywrightRuntimeHook       func(*Session, context.Context, string) error
	prepareFirefoxShadowProfileDirHook func(string, string) (string, error)
	// Test seam for native-cdp path: if non-nil, replaces GetCDPPageSessionForUser.
	nativeCDPGetPageSessionHook func(ctx context.Context, user string) (*PageSession, error)
)

// GetSession returns the default browser session singleton.
func GetSession() *Session {
	return GetSessionForPurpose("", "")
}

// GetSessionForUser returns the browser session singleton scoped to the resolved user.
func GetSessionForUser(user string) *Session {
	return GetSessionForPurpose(user, "")
}

// GetSessionForPurpose returns the browser session singleton scoped to the resolved user and purpose.
func GetSessionForPurpose(user, purpose string) *Session {
	resolvedUser := resolveUserName(user)
	resolvedPurpose := normalizeBrowserPurpose(purpose)
	key := resolvedUser + ":" + resolvedPurpose
	globalSessionsMu.Lock()
	defer globalSessionsMu.Unlock()

	if session, ok := globalSessions[key]; ok {
		return session
	}
	session := &Session{
		config:  DefaultConfigForPurpose(resolvedUser, resolvedPurpose),
		user:    resolvedUser,
		purpose: resolvedPurpose,
	}
	globalSessions[key] = session
	return session
}

// GetCDPPageSession returns a native CDPConn-backed PageSession for this
// session's user and CDP endpoint. It is used by CDP-first autopilot helpers.
// Returns ErrCDPFallback if the CDP endpoint is unreachable or not configured.
func (s *Session) GetCDPPageSession(ctx context.Context) (*PageSession, error) {
	return GetCDPPageSessionForUser(ctx, s.user)
}

// nativeCDPGetPageSession calls through the test hook or GetCDPPageSessionForUser.
func (s *Session) nativeCDPGetPageSession(ctx context.Context) (*PageSession, error) {
	if nativeCDPGetPageSessionHook != nil {
		return nativeCDPGetPageSessionHook(ctx, s.user)
	}
	return GetCDPPageSessionForUser(ctx, s.user)
}

// EnsureStarted lazily starts the Playwright subprocess if not already running.
func (s *Session) EnsureStarted(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.config.BrowserMode == BrowserModeNativeCDP || s.activeMode == BrowserModeNativeCDP {
		if _, err := s.nativeCDPGetPageSession(ctx); err == nil {
			s.activeMode = BrowserModeNativeCDP
			s.started = true
			return nil
		}
	}

	if s.started && s.client != nil {
		if err := s.client.Ping(ctx); err == nil {
			if s.cdpFingerprint != "" && s.activeMode == "cdp" {
				if fp := cdpBrowserFingerprint(ctx, s.config.CDPEndpoint); fp != "" && fp != s.cdpFingerprint {
					slog.Info("browser: Chrome restarted, respawning Playwright session", "cdp_endpoint", s.config.CDPEndpoint)
					_ = s.closeClientLocked()
				} else {
					return nil
				}
			} else {
				return nil
			}
		} else {
			slog.Warn("browser: Playwright subprocess lost, respawning")
			_ = s.closeClientLocked()
		}
	}
	if !s.started && s.client != nil {
		_ = s.closeClientLocked()
	}

	s.config = DefaultConfigForPurpose(s.user, s.purpose)
	return s.startLocked(ctx)
}

// cdpBrowserFingerprint fetches the webSocketDebuggerUrl from Chrome's /json/version
// endpoint. This changes every time Chrome restarts, so it serves as a reliable
// identity check for whether the Playwright subprocess is still talking to the
// same Chrome instance.
func cdpBrowserFingerprint(ctx context.Context, endpoint string) string {
	endpoint = CanonicalizeCDPEndpoint(endpoint)
	if endpoint == "" {
		return ""
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, strings.TrimRight(endpoint, "/")+"/json/version", nil)
	if err != nil {
		return ""
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ""
	}
	var version struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&version); err != nil {
		return ""
	}
	return version.WebSocketDebuggerURL
}

func (s *Session) startLocked(ctx context.Context) error {
	switch s.config.BrowserMode {
	case BrowserModeNativeCDP:
		return s.startNativeCDPLocked(ctx)
	case "remote":
		return s.startRemoteLocked(ctx)
	case "cdp":
		return s.startCDPLocked(ctx)
	case "extension":
		return s.startExtensionLocked(ctx)
	case "managed":
		return s.startManagedLocked(ctx)
	default:
		if s.config.RemoteMCPURL != "" {
			if remoteMCPReachable(s.config.RemoteMCPURL) {
				if err := s.startRemoteLocked(ctx); err == nil {
					return nil
				} else {
					slog.Warn("browser: Remote MCP attach failed, falling back to local transports", "err", err)
				}
			} else {
				slog.Warn("browser: Remote MCP endpoint not reachable, skipping remote attach", "remote_mcp_url", s.config.RemoteMCPURL)
			}
		}
		if s.config.CDPEndpoint != "" {
			if CDPEndpointReachable(ctx, s.config.CDPEndpoint) {
				if err := s.startCDPLocked(ctx); err == nil {
					return nil
				} else {
					slog.Warn("browser: CDP attach failed, falling back to managed browser", "cdp_endpoint", s.config.CDPEndpoint, "err", err)
				}
			} else {
				slog.Warn("browser: CDP endpoint not reachable, skipping CDP attach", "cdp_endpoint", s.config.CDPEndpoint)
			}
		}
		return s.startManagedLocked(ctx)
	}
}

func (s *Session) startCDPLocked(ctx context.Context) error {
	if s.config.CDPEndpoint == "" {
		return fmt.Errorf("browser mode cdp requires BROWSERCTL_CDP or a configured CDP endpoint")
	}
	args := []string{"@playwright/mcp@latest", "--cdp-endpoint", s.config.CDPEndpoint}
	if s.config.CDPTimeout > 0 {
		args = append(args, "--cdp-timeout", fmt.Sprintf("%d", s.config.CDPTimeout.Milliseconds()))
	}
	if err := s.startWithArgs(ctx, "cdp", args); err != nil {
		return err
	}
	s.cdpFingerprint = cdpBrowserFingerprint(ctx, s.config.CDPEndpoint)
	return nil
}

func (s *Session) startExtensionLocked(ctx context.Context) error {
	return s.startWithArgs(ctx, "extension", []string{"@playwright/mcp@latest", "--extension"})
}

func (s *Session) startManagedLocked(ctx context.Context) error {
	args := s.managedStartArgsLocked()
	err := s.startManagedWithArgs(ctx, "managed", args)
	if err == nil {
		return nil
	}

	if s.shouldAttemptPlaywrightRuntimeInstallLocked(err) {
		if installErr := s.installPlaywrightRuntimeLocked(ctx); installErr != nil {
			err = fmt.Errorf("%w; automatic Playwright %s install failed: %v", err, s.config.BrowserProduct, installErr)
		} else {
			slog.Info("browser: Playwright runtime installed; retrying managed startup", "profile", s.config.BrowserProduct)
			if retryErr := s.startManagedWithArgs(ctx, "managed", s.managedStartArgsLocked()); retryErr == nil {
				return nil
			} else {
				err = retryErr
			}
		}
	}

	if s.shouldAttemptFirefoxShadowProfileLocked(err) {
		shadowDir, shadowErr := prepareFirefoxShadowProfileDirForStart(s.config.BrowserDataDir, s.user)
		if shadowErr != nil {
			return fmt.Errorf("%w; failed to prepare shadow Firefox profile: %v", err, shadowErr)
		}
		slog.Info("browser: Managed Firefox profile appears in use; retrying with shadow profile", "profile", shadowDir)
		s.config.BrowserDataDir = shadowDir
		if retryErr := s.startManagedWithArgs(ctx, "managed", s.managedStartArgsLocked()); retryErr == nil {
			return nil
		} else {
			err = fmt.Errorf("%w; retry with shadow Firefox profile failed: %v", err, retryErr)
		}
	}

	return err
}

func (s *Session) managedStartArgsLocked() []string {
	args := []string{"@playwright/mcp@latest"}
	if s.config.Headless {
		args = append(args, "--headless")
	}
	if s.config.BrowserProduct != "" {
		args = append(args, "--browser", s.config.BrowserProduct)
	}
	if s.config.BrowserDataDir != "" {
		args = append(args, "--user-data-dir", s.config.BrowserDataDir)
	}
	return args
}

func (s *Session) startManagedWithArgs(ctx context.Context, mode string, args []string) error {
	if managedStartWithArgsHook != nil {
		return managedStartWithArgsHook(s, ctx, mode, args)
	}
	return s.startWithArgs(ctx, mode, args)
}

func (s *Session) shouldAttemptPlaywrightRuntimeInstallLocked(err error) bool {
	if err == nil {
		return false
	}
	product := normalizeBrowserProduct(s.config.BrowserProduct)
	if product == "" {
		return false
	}
	return isPlaywrightRuntimeMissingError(err)
}

func (s *Session) shouldAttemptFirefoxShadowProfileLocked(err error) bool {
	if err == nil {
		return false
	}
	if normalizeBrowserProduct(s.config.BrowserProduct) != "firefox" {
		return false
	}
	return isBrowserProfileInUseError(err)
}

func (s *Session) installPlaywrightRuntimeLocked(ctx context.Context) error {
	product := normalizeBrowserProduct(s.config.BrowserProduct)
	if product == "" {
		return fmt.Errorf("browser product is required for Playwright runtime install")
	}
	if installPlaywrightRuntimeHook != nil {
		return installPlaywrightRuntimeHook(s, ctx, product)
	}

	installTimeout := s.config.LaunchTimeout * 4
	if installTimeout < 2*time.Minute {
		installTimeout = 2 * time.Minute
	}
	installCtx, cancel := context.WithTimeout(ctx, installTimeout)
	defer cancel()

	cmd := exec.CommandContext(installCtx, s.config.NpxPath, "-y", "playwright@latest", "install", product)
	cmd.Env = browserCommandEnv(s.config)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w (%s)", err, truncateRecoveryOutput(string(output), 260))
	}
	return nil
}

func truncateRecoveryOutput(text string, max int) string {
	text = strings.TrimSpace(text)
	if len(text) <= max || max <= 0 {
		return text
	}
	return strings.TrimSpace(text[:max]) + "..."
}

func isPlaywrightRuntimeMissingError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	patterns := []string{
		"executable doesn't exist",
		"download new browsers",
		"playwright install",
		"browser was not found",
		"failed to launch browser process",
	}
	for _, pattern := range patterns {
		if strings.Contains(message, pattern) {
			return true
		}
	}
	return false
}

func isBrowserProfileInUseError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	patterns := []string{
		"profile appears to be in use",
		"user data directory is already in use",
		"already running, but is not responding",
		"another browser is using your profile",
		"singletonlock",
		"profile is in use",
	}
	for _, pattern := range patterns {
		if strings.Contains(message, pattern) {
			return true
		}
	}
	return false
}

func prepareFirefoxShadowProfileDir(sourceDir, userName string) (string, error) {
	sourceDir = strings.TrimSpace(sourceDir)
	if sourceDir == "" {
		return "", fmt.Errorf("source profile directory is empty")
	}
	if info, err := os.Stat(sourceDir); err != nil {
		return "", fmt.Errorf("stat source profile: %w", err)
	} else if !info.IsDir() {
		return "", fmt.Errorf("source profile is not a directory: %s", sourceDir)
	}

	userName = strings.TrimSpace(userName)
	if userName == "" {
		userName = "default"
	}
	baseDir := filepath.Join(os.TempDir(), "browserctl-firefox-shadow")
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return "", fmt.Errorf("create shadow profile base dir: %w", err)
	}
	destDir, err := os.MkdirTemp(baseDir, sanitizeShadowProfileName(userName)+"-")
	if err != nil {
		return "", fmt.Errorf("create shadow profile dir: %w", err)
	}

	if err := filepath.WalkDir(sourceDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relPath, err := filepath.Rel(sourceDir, path)
		if err != nil {
			return err
		}
		if relPath == "." {
			return nil
		}
		if isFirefoxProfileLockArtifact(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		targetPath := filepath.Join(destDir, relPath)
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		switch {
		case d.IsDir():
			return os.MkdirAll(targetPath, mode.Perm())
		case mode.Type()&os.ModeSymlink != 0:
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(linkTarget, targetPath)
		case mode.IsRegular():
			return copyRegularFile(path, targetPath, mode.Perm())
		default:
			return nil
		}
	}); err != nil {
		_ = os.RemoveAll(destDir)
		return "", fmt.Errorf("copy source profile: %w", err)
	}

	return destDir, nil
}

func prepareFirefoxShadowProfileDirForStart(sourceDir, userName string) (string, error) {
	if prepareFirefoxShadowProfileDirHook != nil {
		return prepareFirefoxShadowProfileDirHook(sourceDir, userName)
	}
	return prepareFirefoxShadowProfileDir(sourceDir, userName)
}

func copyRegularFile(sourcePath, destPath string, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o700); err != nil {
		return err
	}
	source, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()

	dest, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	defer func() { _ = dest.Close() }()

	if _, err := io.Copy(dest, source); err != nil {
		return err
	}
	return nil
}

func sanitizeShadowProfileName(raw string) string {
	replacer := strings.NewReplacer("/", "_", "\\", "_", " ", "_")
	normalized := replacer.Replace(strings.ToLower(strings.TrimSpace(raw)))
	if normalized == "" {
		return "default"
	}
	return normalized
}

func isFirefoxProfileLockArtifact(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case ".parentlock", "parent.lock", "lock", "singletonlock", "singletoncookie", "singletonsocket":
		return true
	default:
		return false
	}
}

func (s *Session) startNativeCDPLocked(ctx context.Context) error {
	if _, err := s.nativeCDPGetPageSession(ctx); err != nil {
		return fmt.Errorf("native-cdp: %w", err)
	}
	s.activeMode = BrowserModeNativeCDP
	s.started = true
	slog.Info("browser: native-CDP session started (no Playwright subprocess)", "user", s.user)
	return nil
}

func (s *Session) startRemoteLocked(ctx context.Context) error {
	if s.config.RemoteMCPURL == "" {
		return fmt.Errorf("browser mode remote requires BROWSERCTL_MCP_URL")
	}
	c, err := client.NewStreamableHttpClient(
		s.config.RemoteMCPURL,
		transport.WithHTTPTimeout(s.config.LaunchTimeout),
	)
	if err != nil {
		return fmt.Errorf("failed to create remote Playwright MCP client: %w", err)
	}
	if err := c.Start(ctx); err != nil {
		_ = c.Close()
		return fmt.Errorf("failed to connect to remote Playwright MCP: %w", err)
	}
	return s.initializeClientLocked(ctx, "remote", c)
}

func (s *Session) startWithArgs(ctx context.Context, mode string, args []string) error {
	c, err := client.NewStdioMCPClient(s.config.NpxPath, browserCommandEnv(s.config), args...)
	if err != nil {
		return fmt.Errorf("failed to start Playwright MCP: %w\n\nBrowser not available. Install: npm install -g @playwright/mcp", err)
	}

	return s.initializeClientLocked(ctx, mode, c)
}

func (s *Session) initializeClientLocked(ctx context.Context, mode string, c *client.Client) error {
	if c == nil {
		return fmt.Errorf("browser client is nil")
	}

	c.OnConnectionLost(func(err error) {
		slog.Warn("browser: connection lost", "err", err)
		s.mu.Lock()
		s.toolNames = nil
		s.activeMode = ""
		s.started = false
		s.mu.Unlock()
	})

	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{
		Name:    "browserctl",
		Version: "0.1.0",
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, s.config.LaunchTimeout)
	defer cancel()

	if _, err := c.Initialize(timeoutCtx, initReq); err != nil {
		_ = c.Close()
		return fmt.Errorf("failed to initialize Playwright MCP: %w", err)
	}

	toolNames := map[string]bool{}
	if toolsResult, err := c.ListTools(timeoutCtx, mcp.ListToolsRequest{}); err != nil {
		slog.Warn("browser: failed to list Playwright MCP tools", "err", err)
	} else {
		for _, tool := range toolsResult.Tools {
			toolNames[tool.Name] = true
		}
	}

	s.client = c
	s.toolNames = toolNames
	s.activeMode = mode
	s.started = true
	slog.Info("browser: Playwright MCP session started", "mode", mode)
	return nil
}

// CallTool proxies a tool call to the Playwright MCP subprocess.
func (s *Session) CallTool(ctx context.Context, toolName string, args map[string]any) (*mcp.CallToolResult, error) {
	s.mu.Lock()
	c := s.client
	toolNames := cloneToolNames(s.toolNames)
	s.mu.Unlock()

	if c == nil {
		return nil, fmt.Errorf("browser session not started")
	}

	// browser_run_code (evaluate/run_code) executes a real Playwright page
	// function (async (page) => ...) with access to the Playwright `page`
	// object. When the session is attached via --cdp-endpoint, Playwright MCP
	// does not expose browser_run_code, and the CDP-native fallback below
	// aliases it to browser_evaluate — which runs the wrapped code inside the
	// *browser's* JS context, where no `page` object exists. Wrapping a full
	// page-function literal as "() => { " + code + " }" additionally turns the
	// function literal into an unused expression statement, so the outer
	// function returns undefined without ever throwing. Detect that context
	// mismatch here and fail loudly instead of silently mis-executing.
	if toolName == "browser_run_code" && !isNativeRunCodeAvailable(toolNames) {
		if codeStr, ok := args["code"].(string); ok && IsPlaywrightPageFunctionBody(codeStr) {
			return nil, fmt.Errorf("browser_run_code is not available in the current CDP-attach session " +
				"(Playwright MCP does not expose it when attached via --cdp-endpoint), and the supplied code " +
				"references the Playwright `page` API, which does not exist in the browser-side JS context that " +
				"the CDP-native fallback (browser_evaluate) executes in. Use evaluate/run_js with a plain JS " +
				"expression (no `page` parameter, e.g. document/window APIs only), or attach via the remote " +
				"Playwright MCP transport (BROWSERCTL_MCP_URL) which supports the full page API")
		}
	}

	resolvedToolName, resolvedArgs := resolvePlaywrightToolCall(toolName, args, toolNames)

	req := mcp.CallToolRequest{}
	req.Params.Name = resolvedToolName
	req.Params.Arguments = resolvedArgs

	result, err := c.CallTool(ctx, req)
	if err != nil {
		if fallbackToolName, fallbackArgs := fallbackPlaywrightToolCall(toolName, args, toolNames, resolvedToolName); fallbackToolName != "" {
			req.Params.Name = fallbackToolName
			req.Params.Arguments = fallbackArgs
			result, err = c.CallTool(ctx, req)
		}
	}
	if err != nil {
		var stale *client.Client
		s.mu.Lock()
		if s.client == c {
			stale = s.client
			s.client = nil
			s.toolNames = nil
			s.activeMode = ""
			s.started = false
		} else {
			s.started = false
		}
		s.mu.Unlock()
		if stale != nil {
			_ = stale.Close()
		}
		return nil, fmt.Errorf("browser tool call failed: %w", err)
	}

	if isWedgedToolResult(result) {
		hitCount := s.recordWedgeHit(time.Now())
		slog.Warn("browser: suspicious empty/malformed tool result",
			"tool", toolName, "wedge_hits", hitCount, "threshold", browserWedgeThreshold)
		if hitCount >= browserWedgeThreshold {
			slog.Warn("browser: wedge threshold reached, forcing respawn",
				"tool", toolName, "threshold", browserWedgeThreshold, "window", browserWedgeWindow)
			s.mu.Lock()
			_ = s.closeClientLocked()
			s.mu.Unlock()
			s.resetWedgeHits()
		}
	} else {
		s.resetWedgeHits()
	}

	return result, nil
}

// Close kills the Playwright subprocess (or clears native-cdp state), and
// also tears down the cached remote-reroute client (see remote_reroute.go)
// as a courtesy so the whole Session leaves no lingering transports behind.
// The remote-reroute client is otherwise independent of the primary
// transport's lifecycle: it is not created, restarted, or invalidated by
// EnsureStarted/startLocked, only by explicit reroute calls and this Close.
func (s *Session) Close() error {
	err := s.closePrimaryLocked()
	if rerouteErr := s.CloseRemoteReroute(); rerouteErr != nil && err == nil {
		err = rerouteErr
	}
	return err
}

func (s *Session) closePrimaryLocked() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.activeMode == BrowserModeNativeCDP {
		s.activeMode = ""
		s.started = false
		return nil
	}

	if s.client != nil {
		err := s.closeClientLocked()
		slog.Info("browser: Playwright MCP subprocess stopped")
		// Remove from globalSessions so the next GetSessionForPurpose creates
		// a fresh session with up-to-date config (e.g. after a Chrome profile switch).
		globalSessionsMu.Lock()
		key := s.user + ":" + s.purpose
		if existing, ok := globalSessions[key]; ok && existing == s {
			delete(globalSessions, key)
		}
		globalSessionsMu.Unlock()
		return err
	}
	return nil
}

func (s *Session) closeClientLocked() error {
	var err error
	if s.client != nil {
		err = s.client.Close()
	}
	s.client = nil
	s.toolNames = nil
	s.activeMode = ""
	s.started = false
	return err
}

// IsAvailable returns whether the session is currently running.
func (s *Session) IsAvailable() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeMode == BrowserModeNativeCDP {
		return s.started
	}
	return s.started && s.client != nil
}

// HasTool reports whether the Playwright MCP subprocess has advertised the
// given tool name. Returns true when the session has not yet populated its
// tool list (e.g. before the first ListTools call), so callers should treat
// true-from-an-unstarted-session as "unknown / optimistically available".
func (s *Session) HasTool(name string) bool {
	s.mu.Lock()
	names := s.toolNames
	s.mu.Unlock()
	if len(names) == 0 {
		// Tool list not yet populated — assume available.
		return true
	}
	return names[name]
}

// Status returns a snapshot of current browser session state and config.
func (s *Session) Status(ctx context.Context) (started bool, healthy bool, cfg Config, activeMode string) {
	s.mu.Lock()
	cfg = s.config
	activeMode = s.activeMode
	client := s.client
	isNative := activeMode == BrowserModeNativeCDP
	started = s.started && (isNative || client != nil)
	s.mu.Unlock()

	if !started {
		return false, false, cfg, activeMode
	}
	if isNative {
		_, err := s.nativeCDPGetPageSession(ctx)
		healthy = err == nil
		return started, healthy, cfg, activeMode
	}
	if client == nil {
		return started, false, cfg, activeMode
	}
	healthy = client.Ping(ctx) == nil
	return started, healthy, cfg, activeMode
}

func browserCommandEnv(cfg Config) []string {
	envMap := make(map[string]string)
	resolvedDesktopEnv := EffectiveDesktopEnv(cfg)
	currentHome := strings.TrimSpace(os.Getenv("HOME"))
	rootCrossUserLaunch := launchAsRootWithCrossUserDesktopHome(cfg, currentHome)
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			envMap[key] = value
		}
	}
	if cfg.ConfigDir != "" {
		envMap["BROWSERCTL_CONFIG_DIR"] = cfg.ConfigDir
	}
	if cfg.DesktopOSUser != "" {
		envMap["BROWSERCTL_DESKTOP_OS_USER"] = cfg.DesktopOSUser
	}
	if rootCrossUserLaunch {
		// Firefox refuses to launch as root when HOME points at another user's
		// directory. Keep root HOME for the Playwright process while still
		// routing desktop session sockets and explicit profile paths to the
		// desktop user.
		envMap["HOME"] = currentHome
	} else if resolvedDesktopEnv.Home != "" {
		envMap["HOME"] = resolvedDesktopEnv.Home
	}
	if resolvedDesktopEnv.XDGRuntimeDir != "" && (rootCrossUserLaunch || envMap["XDG_RUNTIME_DIR"] == "") {
		envMap["XDG_RUNTIME_DIR"] = resolvedDesktopEnv.XDGRuntimeDir
	}
	if resolvedDesktopEnv.WaylandDisplay != "" && (rootCrossUserLaunch || envMap["WAYLAND_DISPLAY"] == "") {
		envMap["WAYLAND_DISPLAY"] = resolvedDesktopEnv.WaylandDisplay
	} else if rootCrossUserLaunch && resolvedDesktopEnv.XDGRuntimeDir != "" {
		delete(envMap, "WAYLAND_DISPLAY")
	}
	if resolvedDesktopEnv.DBUSSessionBusAddress != "" && (rootCrossUserLaunch || envMap["DBUS_SESSION_BUS_ADDRESS"] == "") {
		envMap["DBUS_SESSION_BUS_ADDRESS"] = resolvedDesktopEnv.DBUSSessionBusAddress
	} else if rootCrossUserLaunch && resolvedDesktopEnv.XDGRuntimeDir != "" {
		delete(envMap, "DBUS_SESSION_BUS_ADDRESS")
	}
	if resolvedDesktopEnv.XDGSessionType != "" && (rootCrossUserLaunch || envMap["XDG_SESSION_TYPE"] == "") {
		envMap["XDG_SESSION_TYPE"] = resolvedDesktopEnv.XDGSessionType
	}
	if resolvedDesktopEnv.WaylandDisplay != "" && resolvedDesktopEnv.XDGSessionType == "wayland" {
		delete(envMap, "DISPLAY")
	} else if resolvedDesktopEnv.Display != "" && envMap["DISPLAY"] == "" {
		envMap["DISPLAY"] = resolvedDesktopEnv.Display
	}
	if cfg.BrowserMode != "" {
		envMap["BROWSERCTL_MODE"] = cfg.BrowserMode
	}
	if cfg.CDPEndpoint != "" {
		envMap["BROWSERCTL_CDP"] = cfg.CDPEndpoint
	}
	if cfg.CDPTimeout > 0 {
		envMap["PLAYWRIGHT_MCP_CDP_TIMEOUT"] = fmt.Sprintf("%d", cfg.CDPTimeout.Milliseconds())
	}
	if cfg.BrowserDataDir != "" {
		envMap["BROWSERCTL_DATA_DIR"] = cfg.BrowserDataDir
	}

	env := make([]string, 0, len(envMap))
	for key, value := range envMap {
		env = append(env, key+"="+value)
	}
	return env
}

func launchAsRootWithCrossUserDesktopHome(cfg Config, currentHome string) bool {
	if os.Geteuid() != 0 {
		return false
	}
	desktopUser := strings.TrimSpace(cfg.DesktopOSUser)
	if desktopUser == "" || desktopUser == "root" {
		return false
	}
	currentHome = strings.TrimSpace(currentHome)
	if currentHome == "" {
		return false
	}
	return currentHome != desktopHomeDir(desktopUser)
}

// DesktopEnv describes the effective desktop-bound environment jobb can use for browser launches.
type DesktopEnv struct {
	Home                  string
	Display               string
	WaylandDisplay        string
	XDGRuntimeDir         string
	DBUSSessionBusAddress string
	XDGSessionType        string
}

// EffectiveDesktopEnv resolves the effective desktop environment for the provided browser config.
func EffectiveDesktopEnv(cfg Config) DesktopEnv {
	env := DesktopEnv{
		Home:                  strings.TrimSpace(os.Getenv("HOME")),
		Display:               strings.TrimSpace(os.Getenv("DISPLAY")),
		WaylandDisplay:        strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")),
		XDGRuntimeDir:         strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")),
		DBUSSessionBusAddress: strings.TrimSpace(os.Getenv("DBUS_SESSION_BUS_ADDRESS")),
		XDGSessionType:        strings.TrimSpace(os.Getenv("XDG_SESSION_TYPE")),
	}
	preferDesktopRuntime := launchAsRootWithCrossUserDesktopHome(cfg, env.Home)
	if strings.TrimSpace(cfg.DesktopOSUser) == "" {
		if env.DBUSSessionBusAddress == "" && env.XDGRuntimeDir != "" {
			env.DBUSSessionBusAddress = detectSessionBusAddress(env.XDGRuntimeDir)
		}
		if env.Display == "" && env.WaylandDisplay == "" {
			env.Display = ":0"
		}
		if preferDesktopRuntime || env.XDGSessionType == "" {
			env.XDGSessionType = inferSessionType(env.WaylandDisplay, env.Display)
		}
		return env
	}
	if home := desktopHomeDir(cfg.DesktopOSUser); home != "" {
		env.Home = home
	}
	if runtimeDir := desktopRuntimeDir(cfg.DesktopOSUser); runtimeDir != "" {
		if preferDesktopRuntime || env.XDGRuntimeDir == "" {
			env.XDGRuntimeDir = runtimeDir
		}
		if preferDesktopRuntime || env.WaylandDisplay == "" {
			env.WaylandDisplay = detectWaylandDisplay(runtimeDir)
		}
		if preferDesktopRuntime || env.DBUSSessionBusAddress == "" {
			env.DBUSSessionBusAddress = detectSessionBusAddress(runtimeDir)
		}
	}
	if env.DBUSSessionBusAddress == "" && env.XDGRuntimeDir != "" {
		env.DBUSSessionBusAddress = detectSessionBusAddress(env.XDGRuntimeDir)
	}
	if env.Display == "" && env.WaylandDisplay == "" {
		env.Display = ":0"
	}
	if preferDesktopRuntime || env.XDGSessionType == "" {
		env.XDGSessionType = inferSessionType(env.WaylandDisplay, env.Display)
	}
	return env
}

// MissingDesktopEnv returns the required desktop env vars that are still unavailable after resolution.
func MissingDesktopEnv(cfg Config) []string {
	env := EffectiveDesktopEnv(cfg)
	var missing []string
	if strings.TrimSpace(env.Display) != "" {
		return nil
	}
	if strings.TrimSpace(env.WaylandDisplay) != "" && strings.TrimSpace(env.XDGRuntimeDir) != "" {
		return nil
	}
	if strings.TrimSpace(env.WaylandDisplay) == "" {
		missing = append(missing, "WAYLAND_DISPLAY")
	}
	if strings.TrimSpace(env.XDGRuntimeDir) == "" {
		missing = append(missing, "XDG_RUNTIME_DIR")
	}
	return missing
}

func desktopHomeDir(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if u, err := user.Lookup(name); err == nil {
		return u.HomeDir
	}
	if name == "root" {
		return "/root"
	}
	return filepath.Join("/home", name)
}

func desktopRuntimeDir(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if u, err := user.Lookup(name); err == nil && u.Uid != "" {
		dir := filepath.Join("/run/user", u.Uid)
		if _, statErr := os.Stat(dir); statErr == nil {
			return dir
		}
	}
	return ""
}

func detectWaylandDisplay(runtimeDir string) string {
	if strings.TrimSpace(runtimeDir) == "" {
		return ""
	}
	entries, err := os.ReadDir(runtimeDir)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, "wayland-") && !strings.HasSuffix(name, ".lock") {
			return name
		}
	}
	return ""
}

func detectSessionBusAddress(runtimeDir string) string {
	if strings.TrimSpace(runtimeDir) == "" {
		return ""
	}
	busPath := filepath.Join(runtimeDir, "bus")
	if info, err := os.Stat(busPath); err == nil && !info.IsDir() { //nolint:gosec // G703: path is internally constructed from system runtime dir, not user-controlled input
		return "unix:path=" + busPath
	}
	return ""
}

func inferSessionType(waylandDisplay, display string) string {
	if strings.TrimSpace(waylandDisplay) != "" {
		return "wayland"
	}
	if strings.TrimSpace(display) != "" {
		return "x11"
	}
	return ""
}

type toolAlias struct {
	name    string
	rewrite func(map[string]any) map[string]any
}

// isNativeRunCodeAvailable reports whether the current Playwright MCP session
// advertises browser_run_code. When toolNames is empty (not yet populated),
// availability is unknown, so treat it optimistically as available — the
// alias rewrite only kicks in once we know the tool truly isn't offered.
func isNativeRunCodeAvailable(toolNames map[string]bool) bool {
	return len(toolNames) == 0 || toolNames["browser_run_code"]
}

// playwrightPageFunctionHeaderPattern matches a Playwright page-function
// literal's parameter header, e.g. "async (page) =>", "(page) =>",
// "page =>", or the destructured "async ({ page }) =>" form documented for
// evaluate/run_code's `code` parameter.
var playwrightPageFunctionHeaderPattern = regexp.MustCompile(`(?i)^\s*(?:async\s+)?\(?\s*\{?\s*page\s*\}?\s*\)?\s*=>`)

// playwrightPageAPIReferencePattern matches a `page.<member>` reference
// anywhere in the code body — a strong signal that the code expects the
// Playwright `page` object even when it isn't wrapped in a full arrow-function
// header (e.g. a body-only snippet using page.locator(...)).
var playwrightPageAPIReferencePattern = regexp.MustCompile(`\bpage\s*\.\s*[a-zA-Z_]`)

// IsPlaywrightPageFunctionBody reports whether code looks like it targets the
// Playwright page API (as opposed to plain browser-context JS using
// document/window). See the CallTool comment above for why this distinction
// matters for the browser_run_code -> browser_evaluate CDP-native fallback.
func IsPlaywrightPageFunctionBody(code string) bool {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return false
	}
	return playwrightPageFunctionHeaderPattern.MatchString(trimmed) || playwrightPageAPIReferencePattern.MatchString(trimmed)
}

func resolvePlaywrightToolCall(toolName string, args map[string]any, toolNames map[string]bool) (string, map[string]any) {
	if len(toolNames) == 0 || toolNames[toolName] {
		return toolName, cloneToolArgs(args)
	}
	if alias, ok := playwrightToolAliases[toolName]; ok && toolNames[alias.name] {
		return alias.name, alias.rewrite(args)
	}
	return toolName, cloneToolArgs(args)
}

func fallbackPlaywrightToolCall(toolName string, args map[string]any, toolNames map[string]bool, attemptedTool string) (string, map[string]any) {
	if alias, ok := playwrightToolAliases[toolName]; ok && alias.name != attemptedTool {
		return alias.name, alias.rewrite(args)
	}
	for legacyName, alias := range playwrightToolAliases {
		if alias.name == toolName && legacyName != attemptedTool {
			if len(toolNames) == 0 || toolNames[legacyName] {
				return legacyName, cloneToolArgs(args)
			}
		}
	}
	return "", nil
}

var playwrightToolAliases = map[string]toolAlias{
	"browser_console_execute": {
		name: "browser_evaluate",
		rewrite: func(args map[string]any) map[string]any {
			cloned := cloneToolArgs(args)
			if value, ok := cloned["expression"]; ok {
				delete(cloned, "expression")
				if _, exists := cloned["function"]; !exists {
					expression, _ := value.(string)
					cloned["function"] = wrapBrowserExpressionAsFunction(expression, cloned["element"] != nil || cloned["ref"] != nil)
				}
			}
			return cloned
		},
	},
	// browser_run_code executes an async Playwright page function and is only
	// available in Playwright MCP's managed/remote modes. When Playwright is
	// attached to Chrome via --cdp-endpoint it does not expose browser_run_code.
	// Fall back to browser_evaluate with the code body wrapped as a synchronous
	// JS function — sufficient for read-only evaluate flows. Write-heavy
	// page-API flows (form fill, clicks) should use a dedicated interact-style
	// caller instead.
	"browser_run_code": {
		name: "browser_evaluate",
		rewrite: func(args map[string]any) map[string]any {
			cloned := cloneToolArgs(args)
			if code, ok := cloned["code"]; ok {
				delete(cloned, "code")
				if _, exists := cloned["function"]; !exists {
					codeStr, _ := code.(string)
					// Wrap the async page-function body as a synchronous IIFE so
					// browser_evaluate can execute it. The return value is best-effort;
					// callers that rely on page.locator or await expressions should
					// prefer the CDP-first path or a dedicated interact-style caller.
					cloned["function"] = "() => { " + codeStr + " }"
				}
			}
			return cloned
		},
	},
	"browser_screenshot": {
		name: "browser_take_screenshot",
		rewrite: func(args map[string]any) map[string]any {
			return cloneToolArgs(args)
		},
	},
	"browser_tab_list": {
		name: "browser_tabs",
		rewrite: func(args map[string]any) map[string]any {
			cloned := cloneToolArgs(args)
			cloned["action"] = "list"
			return cloned
		},
	},
	"browser_tab_new": {
		name: "browser_tabs",
		rewrite: func(args map[string]any) map[string]any {
			cloned := cloneToolArgs(args)
			cloned["action"] = "new"
			return cloned
		},
	},
	"browser_tab_close": {
		name: "browser_tabs",
		rewrite: func(args map[string]any) map[string]any {
			cloned := cloneToolArgs(args)
			cloned["action"] = "close"
			// browser_tab_list (the older per-action tool) displays tab numbers
			// starting at 1, but the unified browser_tabs(action=close) expects
			// 0-based indices.  Subtract 1 when aliasing so the user-visible index
			// from tabs/list maps correctly to the close operation.
			if idx, ok := cloned["index"]; ok {
				switch v := idx.(type) {
				case float64:
					if v >= 1 {
						cloned["index"] = v - 1
					}
				case int:
					if v >= 1 {
						cloned["index"] = float64(v - 1)
					}
				case int64:
					if v >= 1 {
						cloned["index"] = float64(v - 1)
					}
				}
			}
			return cloned
		},
	},
	"browser_scroll_down": {
		name: "browser_evaluate",
		rewrite: func(args map[string]any) map[string]any {
			count := normalizeScrollCount(args)
			return map[string]any{
				"function": fmt.Sprintf("() => { window.scrollBy(0, window.innerHeight * %d); return { ok: true, direction: 'down', count: %d }; }", count, count),
			}
		},
	},
	"browser_scroll_up": {
		name: "browser_evaluate",
		rewrite: func(args map[string]any) map[string]any {
			count := normalizeScrollCount(args)
			return map[string]any{
				"function": fmt.Sprintf("() => { window.scrollBy(0, -window.innerHeight * %d); return { ok: true, direction: 'up', count: %d }; }", count, count),
			}
		},
	},
}

func cloneToolNames(toolNames map[string]bool) map[string]bool {
	if len(toolNames) == 0 {
		return nil
	}
	cloned := make(map[string]bool, len(toolNames))
	for name, ok := range toolNames {
		cloned[name] = ok
	}
	return cloned
}

func cloneToolArgs(args map[string]any) map[string]any {
	if len(args) == 0 {
		return map[string]any{}
	}
	cloned := make(map[string]any, len(args))
	for key, value := range args {
		cloned[key] = value
	}
	return cloned
}

// RemoteEndpointReachable reports whether the host portion of endpoint is
// reachable via TCP within timeout. Returns false on empty/malformed URL or
// on dial failure. Used by every "is this remote MCP / browser endpoint up?"
// check across browserctl and its downstream callers.
func RemoteEndpointReachable(endpoint string, timeout time.Duration) bool {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return false
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || strings.TrimSpace(parsed.Host) == "" {
		return false
	}
	conn, err := net.DialTimeout("tcp", parsed.Host, timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func remoteMCPReachable(endpoint string) bool {
	return RemoteEndpointReachable(endpoint, 1500*time.Millisecond)
}

// CDPEndpointReachable returns true if `endpoint`/json/version responds 2xx
// within 2s. Used as a "Chrome DevTools Protocol is up" probe before connecting
// via Playwright/CDP. Tolerates whitespace and a trailing slash; empty endpoint
// returns false. Sibling of RemoteEndpointReachable (different probe target).
func CDPEndpointReachable(ctx context.Context, endpoint string) bool {
	endpoint = CanonicalizeCDPEndpoint(endpoint)
	if endpoint == "" {
		return false
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, strings.TrimRight(endpoint, "/")+"/json/version", nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

func wrapBrowserExpressionAsFunction(expression string, expectsElement bool) string {
	quoted := strconv.Quote(expression)
	if expectsElement {
		return "(element) => eval(" + quoted + ")"
	}
	return "() => eval(" + quoted + ")"
}

func normalizeScrollCount(args map[string]any) int {
	if raw, ok := args["count"]; ok {
		switch value := raw.(type) {
		case int:
			if value > 0 {
				return value
			}
		case int32:
			if value > 0 {
				return int(value)
			}
		case int64:
			if value > 0 {
				return int(value)
			}
		case float64:
			if value > 0 {
				return int(value)
			}
		case string:
			if parsed, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && parsed > 0 {
				return parsed
			}
		}
	}
	return 1
}
