// Package policy holds owner-controlled, fail-closed checks that the cloud
// cannot override.
package policy

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

// ValidateBackendURL accepts only http://<loopback-or-private-IP>:<port> with
// no path, query, userinfo or fragment. Hostnames are rejected (other than
// "localhost") so DNS cannot be used to point the agent somewhere else
// (SSRF / LAN pivot defense). Link-local (incl. cloud metadata 169.254.169.254)
// is always rejected.
func ValidateBackendURL(raw string, allowLAN bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("backend url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("backend url: scheme must be http or https")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, fmt.Errorf("backend url: must be scheme://host:port only")
	}
	if u.Port() == "" {
		return nil, fmt.Errorf("backend url: explicit port required")
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		u.Host = net.JoinHostPort("127.0.0.1", u.Port())
		host = "127.0.0.1"
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return nil, fmt.Errorf("backend url: host must be an IP literal or localhost")
	}
	switch {
	case ip.IsLoopback():
	case ip.IsLinkLocalUnicast(), ip.IsLinkLocalMulticast(), ip.IsUnspecified(), ip.IsMulticast():
		return nil, fmt.Errorf("backend url: %s is not allowed", ip)
	case ip.IsPrivate():
		if !allowLAN {
			return nil, fmt.Errorf("backend url: LAN address %s requires --allow-lan", ip)
		}
	default:
		return nil, fmt.Errorf("backend url: public address %s is not allowed", ip)
	}
	u.Path = ""
	return u, nil
}
