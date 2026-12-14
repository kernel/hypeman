package standbyarchive

import (
	"fmt"
	"net/url"
	"strings"
)

// CanonicalOrigin returns the canonical HTTPS origin for a trusted standby
// import source. The host is lowercased, the default port 443 is dropped, and a
// lone trailing slash is accepted. Paths, queries, fragments and userinfo are rejected.
func CanonicalOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.Opaque != "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("%q must be a bare https origin such as https://peer.example.com:4973", raw)
	}
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" && port != "443" {
		return "https://" + host + ":" + port, nil
	}
	return "https://" + host, nil
}
