package browserctl

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// DriftReport summarizes CDP-endpoint / MCP-URL configuration consistency
// across a project's script and MCP-registration surfaces — the kind of
// drift that creeps in when a CDP port or endpoint is hardcoded in more than
// one place (an MCP registration file, a launcher script, a systemd unit
// template, a repair script, ...) and only some of them get updated.
type DriftReport struct {
	Status string       `json:"status"`
	Checks []DriftCheck `json:"checks"`
}

// DriftCheck is a single named comparison within a DriftReport.
type DriftCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Detail  string `json:"detail"`
	Surface string `json:"surface,omitempty"`
}

// ScriptDefault names a shell script and the shell variable(s) inside it
// whose hardcoded "${VAR:-default}" default should agree with the CDP
// endpoint/port advertised by the MCP registration file.
type ScriptDefault struct {
	// Name is a human-readable label for this surface, used in DriftCheck details.
	Name string
	// Path is the script path, relative to DriftConfig.RepoRoot.
	Path string
	// CDPVarName is the shell variable whose "${VAR:-default}" default should
	// match the primary server's CDP endpoint. Empty skips the comparison.
	CDPVarName string
	// PortVarName is the shell variable whose "${VAR:-default}" default
	// should match the primary server's MCP port. Empty skips the comparison.
	PortVarName string
}

// DriftConfig describes the project-specific surfaces CheckSurfaceDrift
// should compare. Only RepoRoot is required; everything else defaults to
// sane values for a project that registers browserctl's MCP server as
// "browserctl" in a ".mcp.json" file.
type DriftConfig struct {
	// RepoRoot is the root directory containing MCPConfigPath and any
	// ScriptDefaults paths. Defaults to ".".
	RepoRoot string
	// MCPConfigPath is the path (relative to RepoRoot) to the JSON file
	// registering MCP servers, in the shape
	// {"mcpServers": {name: {"env": {...}, "args": [...]}}}. Defaults to
	// ".mcp.json".
	MCPConfigPath string
	// PrimaryServerName is the mcpServers entry that owns the canonical
	// BROWSERCTL_CDP / BROWSERCTL_MCP_URL env vars. Defaults to "browserctl".
	PrimaryServerName string
	// SecondaryServerName, if set, is compared against PrimaryServerName for
	// the dual-session hazard: two MCP server registrations both pointed at
	// the same CDP endpoint share one Chrome session with no coordination
	// between concurrent tool calls.
	SecondaryServerName string
	// ScriptDefaults lists additional shell-script surfaces to compare
	// against the primary server's CDP endpoint / port.
	ScriptDefaults []ScriptDefault
}

func (c DriftConfig) withDefaults() DriftConfig {
	if strings.TrimSpace(c.RepoRoot) == "" {
		c.RepoRoot = "."
	}
	if strings.TrimSpace(c.MCPConfigPath) == "" {
		c.MCPConfigPath = ".mcp.json"
	}
	if strings.TrimSpace(c.PrimaryServerName) == "" {
		c.PrimaryServerName = "browserctl"
	}
	return c
}

// CheckSurfaceDrift compares the BROWSERCTL_CDP / BROWSERCTL_MCP_URL values
// baked into an MCP registration file against any additional shell-script
// surfaces the caller lists (ScriptDefaults), and — if SecondaryServerName is
// set — flags the dual-session hazard where two MCP server registrations
// point at the same CDP endpoint.
func CheckSurfaceDrift(cfg DriftConfig) DriftReport {
	cfg = cfg.withDefaults()
	report := DriftReport{Status: "ok"}
	add := func(check DriftCheck) {
		report.Checks = append(report.Checks, check)
		if check.Status != "ok" && report.Status == "ok" {
			report.Status = "drift"
		}
	}

	mcpPath := filepath.Join(cfg.RepoRoot, cfg.MCPConfigPath)
	defaults, mcpErr := parseMCPBrowserDefaults(mcpPath, cfg.PrimaryServerName, cfg.SecondaryServerName)
	if mcpErr != nil {
		add(DriftCheck{Name: "mcp_json", Status: "warn", Detail: mcpErr.Error(), Surface: cfg.MCPConfigPath})
	} else {
		add(DriftCheck{Name: "mcp_json", Status: "ok", Detail: fmt.Sprintf("cdp=%s mcp=%s", defaults.CDP, defaults.MCPURL), Surface: cfg.MCPConfigPath})
	}

	if len(cfg.ScriptDefaults) > 0 {
		cdpValues := map[string]string{cfg.MCPConfigPath: defaults.CDP}
		portValues := map[string]string{cfg.MCPConfigPath: portFromMCPURL(defaults.MCPURL)}
		for _, script := range cfg.ScriptDefaults {
			path := filepath.Join(cfg.RepoRoot, script.Path)
			if script.CDPVarName != "" {
				cdpValues[script.Name] = shellDefault(path, script.CDPVarName)
			}
			if script.PortVarName != "" {
				portValues[script.Name] = shellDefault(path, script.PortVarName)
			}
		}
		if len(cdpValues) > 1 {
			add(compareValues("cdp_defaults", cdpValues))
		}
		if len(portValues) > 1 {
			add(compareValues("mcp_port_defaults", portValues))
		}
	}

	if cfg.SecondaryServerName != "" {
		add(checkDualServerDrift(defaults, cfg.PrimaryServerName, cfg.SecondaryServerName))
	}

	return report
}

// mcpBrowserDefaults holds the parsed CDP and MCP URL from the primary
// server's registration, plus the secondary server's raw --cdp-endpoint
// value (if any) for dual-session drift detection.
type mcpBrowserDefaults struct {
	CDP             string
	MCPURL          string
	SecondaryCDP    string // secondary server's --cdp-endpoint value, if present
	hasSecondaryCDP bool
}

func parseMCPBrowserDefaults(path, primaryName, secondaryName string) (mcpBrowserDefaults, error) {
	var out mcpBrowserDefaults
	data, err := os.ReadFile(path)
	if err != nil {
		return out, err
	}
	var parsed struct {
		MCPServers map[string]struct {
			Env  map[string]string `json:"env"`
			Args []string          `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return out, err
	}
	if primary, ok := parsed.MCPServers[primaryName]; ok {
		out.CDP = primary.Env["BROWSERCTL_CDP"]
		out.MCPURL = primary.Env["BROWSERCTL_MCP_URL"]
	}
	if secondaryName != "" {
		if secondary, ok := parsed.MCPServers[secondaryName]; ok {
			for i, arg := range secondary.Args {
				if arg == "--cdp-endpoint" && i+1 < len(secondary.Args) {
					out.SecondaryCDP = secondary.Args[i+1]
					out.hasSecondaryCDP = true
					break
				}
			}
			// If the primary server has no explicit CDP env var, fall back to
			// the secondary's value so the caller still gets a non-empty value.
			if out.CDP == "" {
				out.CDP = out.SecondaryCDP
			}
		}
	}
	if out.CDP == "" || out.MCPURL == "" {
		return out, fmt.Errorf("missing BROWSERCTL_CDP or BROWSERCTL_MCP_URL for server %q", primaryName)
	}
	return out, nil
}

// checkDualServerDrift warns when both the primary and secondary MCP server
// entries point at the same CDP endpoint. Concurrent tool calls across two
// registrations that both attach to the same Chrome instance share one
// session with no coordination, leading to interleaved navigation.
func checkDualServerDrift(d mcpBrowserDefaults, primaryName, secondaryName string) DriftCheck {
	if !d.hasSecondaryCDP {
		return DriftCheck{Name: "dual_session", Status: "ok", Detail: fmt.Sprintf("no %q server entry with a --cdp-endpoint", secondaryName)}
	}
	if normalizeLocalhost(d.SecondaryCDP) == normalizeLocalhost(d.CDP) {
		return DriftCheck{
			Name:   "dual_session",
			Status: "warn",
			Detail: fmt.Sprintf("%q and %q MCP servers both target %s — concurrent tool calls share one Chrome session with no coordination; consider removing the standalone %q entry or routing it to a separate port", primaryName, secondaryName, d.CDP, secondaryName),
		}
	}
	return DriftCheck{
		Name:   "dual_session",
		Status: "ok",
		Detail: fmt.Sprintf("%q server uses a separate endpoint %s (%q uses %s)", secondaryName, d.SecondaryCDP, primaryName, d.CDP),
	}
}

func shellDefault(path, name string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + `="\$\{[^:}]+:-([^}"]+)\}"`)
	match := re.FindStringSubmatch(string(data))
	if len(match) != 2 {
		return ""
	}
	return match[1]
}

func compareValues(name string, values map[string]string) DriftCheck {
	normalized := map[string]string{}
	want := ""
	for surface, value := range values {
		value = normalizeLocalhost(strings.TrimSpace(value))
		normalized[surface] = value
		if want == "" && value != "" {
			want = value
		}
	}
	parts := make([]string, 0, len(normalized))
	for surface, value := range normalized {
		parts = append(parts, surface+"="+value)
		if value == "" || (want != "" && value != want) {
			return DriftCheck{Name: name, Status: "warn", Detail: strings.Join(parts, "; ")}
		}
	}
	return DriftCheck{Name: name, Status: "ok", Detail: strings.Join(parts, "; ")}
}

func normalizeLocalhost(value string) string {
	value = strings.ReplaceAll(value, "127.0.0.1", "localhost")
	return strings.TrimRight(value, "/")
}

func portFromMCPURL(value string) string {
	value = normalizeLocalhost(value)
	re := regexp.MustCompile(`:(\d+)(?:/|$)`)
	match := re.FindStringSubmatch(value)
	if len(match) == 2 {
		return match[1]
	}
	return ""
}
