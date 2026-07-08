package browserctl

import (
	"net"
	"net/url"
	"strings"
)

const DefaultChromeCDPEndpoint = "http://127.0.0.1:9222"

// CanonicalizeCDPEndpoint rewrites localhost Chrome/CDP endpoints to the IPv4
// loopback address so probes do not accidentally resolve to ::1 on hosts where
// Chrome is only listening on 127.0.0.1.
func CanonicalizeCDPEndpoint(endpoint string) string {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return ""
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" {
		return endpoint
	}
	host := strings.ToLower(parsed.Hostname())
	port := parsed.Port()
	if port == "" && (parsed.Scheme == "http" || parsed.Scheme == "ws") {
		port = "80"
	}
	if (host == "localhost" || host == "::1") && port == "9222" {
		parsed.Host = net.JoinHostPort("127.0.0.1", "9222")
	}
	return parsed.String()
}
