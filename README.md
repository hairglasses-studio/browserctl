# browserctl

[![ci](https://github.com/hairglasses-studio/browserctl/actions/workflows/ci.yml/badge.svg)](https://github.com/hairglasses-studio/browserctl/actions/workflows/ci.yml) [![Go Reference](https://pkg.go.dev/badge/github.com/hairglasses-studio/browserctl.svg)](https://pkg.go.dev/github.com/hairglasses-studio/browserctl) [![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

> **Retired.** `browserctl` is no longer developed and gets no fixes. Its successor is not public yet, so there is nothing to migrate to today. The code stays here for reference and for existing importers.

A native CDP-endpoint browser-reliability facade for Go: CDP endpoint
canonicalization, drift/wedge detection, and browser-session re-routing —
the plumbing agent/computer-use tooling needs to talk to a real browser
without falling over every time Chrome hiccups.

`browserctl` sits between your automation code and a Chrome DevTools
Protocol (CDP) endpoint. It handles the operational rough edges that show up
once you run browser automation for real: `localhost` vs `127.0.0.1` vs
`::1` footguns, a long-lived Playwright MCP sidecar that needs supervising,
config that silently drifts across scripts and service units, and sessions
that go quietly "wedged" (alive, but no longer doing anything useful).

## What it does

- **CDP endpoint canonicalization** (`CanonicalizeCDPEndpoint`) — rewrites
  `localhost`/`::1` Chrome debug endpoints to the IPv4 loopback address so
  probes don't accidentally resolve to the wrong interface.
- **A native CDP transport** (`CDPConn` / `PageSession`) — a goroutine-safe
  CDP session multiplexer over a single WebSocket in flatten mode, with
  `Eval`, `Navigate`, `GetAllCookies`, `Screenshot`, `SetFileInput`, and
  network-response subscription, without shelling out to Playwright.
- **Playwright MCP sidecar management** (`Session`, `server.go`) — launches
  and supervises a long-lived Playwright MCP subprocess or HTTP server,
  falling back between CDP-attach, remote, extension, and managed modes.
- **Wedge detection** — a session that returns well-formed but suspiciously
  empty results N times in a row is treated as wedged and respawned, even
  though the transport itself looks healthy.
- **Config-drift detection** (`CheckSurfaceDrift`) — compares the CDP
  endpoint/port baked into an MCP registration file against launcher
  scripts, systemd units, and repair scripts, so a changed port doesn't
  silently go stale in half of them.
- **Transparent remote re-routing** (`CallToolViaRemoteReroute`) — when a
  CDP-attached session doesn't advertise a capability a remote Playwright
  MCP endpoint does, re-route that one call transparently instead of
  failing outright.

## Non-goals

`browserctl` does not know anything about *what* you're automating — no
site-specific logic, no scraping helpers, no ATS/job-board/LinkedIn-shaped
anything. It resolves an endpoint, keeps a session alive, and gives you a
typed CDP transport. What you do with the page is up to you.

## Install

```sh
go get github.com/hairglasses-studio/browserctl
```

## Quick start

```go
cfg := browserctl.DefaultConfig() // reads BROWSERCTL_* env vars
ctx := context.Background()

if !browserctl.CDPEndpointReachable(ctx, cfg.CDPEndpoint) {
    log.Fatal("no CDP endpoint reachable; start Chrome with --remote-debugging-port=9222")
}

conn, err := browserctl.NewCDPConn(ctx, cfg.CDPEndpoint)
if err != nil {
    log.Fatal(err)
}
defer conn.Close()

targetID, err := conn.FindAnyPage(ctx)
if err != nil {
    log.Fatal(err)
}
page, err := conn.AttachToPage(ctx, targetID)
if err != nil {
    log.Fatal(err)
}

var title string
if err := page.Eval(ctx, "document.title", &title); err != nil {
    log.Fatal(err)
}
fmt.Println(title)
```

See [`example_test.go`](example_test.go) for a complete, runnable example
against the `cdptest` fake CDP server (no real Chrome required):

```sh
go test -run TestExample_CDPRoundTrip -v .
```

## Configuration

All configuration is environment-driven; `DefaultConfig()` /
`DefaultConfigForUser(user)` / `DefaultConfigForPurpose(user, purpose)`
resolve a `Config` from env vars plus a `PathResolver`.

| Env var | Purpose |
|---|---|
| `BROWSERCTL_CDP` | CDP endpoint, e.g. `http://127.0.0.1:9222` |
| `BROWSERCTL_MODE` | `auto` (default) \| `cdp` \| `remote` \| `managed` \| `extension` \| `native-cdp` |
| `BROWSERCTL_PRODUCT` | `chrome` (default) \| `firefox` \| `webkit` \| `msedge` |
| `BROWSERCTL_MCP_URL` | Remote Playwright MCP endpoint for `remote` mode |
| `BROWSERCTL_DATA_DIR` | Browser profile directory |
| `BROWSERCTL_HEADLESS` | `true` to launch headless |
| `BROWSERCTL_CHROME_PROFILE` | Chrome `--profile-directory` name |
| `BROWSERCTL_NPX_PATH` | Path to `npx`, for the managed Playwright MCP subprocess |
| `BROWSERCTL_CDP_TIMEOUT_SECONDS` / `BROWSERCTL_LAUNCH_TIMEOUT_SECONDS` | Timeouts |
| `BROWSERCTL_CONFIG_DIR` | Overrides the default XDG-based config directory |
| `BROWSERCTL_DESKTOP_OS_USER` | Desktop OS user that owns the real (headed) browser session |

### Purposes

Every `*ForPurpose` call takes a caller-defined `purpose` string (e.g.
`"inbox"`, `"dashboard"`) so a single process can run more than one
logically distinct browser session, each with its own profile directory and
its own env var overrides using the pattern
`BROWSERCTL_PURPOSE_<PURPOSE>_<SUFFIX>` (e.g.
`BROWSERCTL_PURPOSE_INBOX_MODE`). The empty/default purpose uses the plain
`BROWSERCTL_<SUFFIX>` names above.

### Path resolution

By default, `browserctl` resolves config and profile directories per the XDG
base directory spec (`BROWSERCTL_CONFIG_DIR` / `XDG_CONFIG_HOME` /
`~/.config/browserctl`). To plug `browserctl` into your own application's
directory layout (multi-tenant, a different root, etc.), implement
`PathResolver` and assign it to `browserctl.Resolver`:

```go
type myResolver struct{}

func (myResolver) ConfigDir(user string) string       { return "/srv/myapp/" + user }
func (myResolver) ProfileDir(user, purpose string) string {
    return "/srv/myapp/" + user + "/profiles/" + purpose
}
func (myResolver) DesktopOSUser() string { return os.Getenv("MYAPP_DESKTOP_USER") }

func init() { browserctl.Resolver = myResolver{} }
```

## Testing without a real browser

The `cdptest` sub-package provides a lightweight fake CDP server (HTTP +
WebSocket) for hermetic unit tests:

```go
srv := cdptest.NewServer(t, cdptest.Fixtures{
    "Runtime.evaluate": json.RawMessage(`{"result":{"type":"boolean","value":true}}`),
})
t.Setenv("BROWSERCTL_CDP", srv.URL)
```

Any code that dials `BROWSERCTL_CDP` (directly or via
`CDPEndpointReachable`/`NewCDPConn`) will transparently target the fake
server instead of a live Chrome.

## Status

No tagged releases yet. The API may change before v1.0.

## Related

Part of a set of small Go packages for running fleets of coding agents:

- [mcp-gateway](https://github.com/hairglasses-studio/mcp-gateway): JSON-RPC reverse proxy for MCP servers
- [hook-runner](https://github.com/hairglasses-studio/hook-runner): governed hook execution for agent tool use
- [agent-patterns](https://github.com/hairglasses-studio/agent-patterns): multi-agent coordination primitives
- [durable-recovery](https://github.com/hairglasses-studio/durable-recovery): crash recovery and resume for agent sessions
- [leasequeue](https://github.com/hairglasses-studio/leasequeue): crash-safe work leases with fencing tokens
- [worktree-isolate](https://github.com/hairglasses-studio/worktree-isolate): git worktrees for parallel agents
- [agentloop](https://github.com/hairglasses-studio/agentloop): guarded control loop with budget enforcement
- [agent-consensus](https://github.com/hairglasses-studio/agent-consensus): quorum before an agent acts
- [provider-quota](https://github.com/hairglasses-studio/provider-quota): LLM rate-limit headroom signal
- [provider-shim](https://github.com/hairglasses-studio/provider-shim): one interface over the Claude, Codex and Gemini CLIs
- [syspressure](https://github.com/hairglasses-studio/syspressure): system pressure classifier

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Report security issues as described in [SECURITY.md](SECURITY.md).

## License

MIT — see [LICENSE](LICENSE).
