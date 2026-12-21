package vmconfig

import (
	"slices"
	"strings"
)

// EgressProxyHost is the name a guest reaches the egress proxy at when guests have
// different gateways. Its /etc/hosts maps the name to its own gateway, which a fork can
// repoint without changing its processes' proxy settings.
const EgressProxyHost = "hypeman-egress"

// SetEgressProxyHost returns /etc/hosts content with EgressProxyHost mapped to ip,
// replacing an earlier mapping. The entry goes first, since resolvers take the first
// match.
func SetEgressProxyHost(hosts, ip string) string {
	lines := slices.DeleteFunc(strings.Split(hosts, "\n"), func(line string) bool {
		fields := strings.Fields(line)
		return len(fields) == 2 && fields[1] == EgressProxyHost
	})
	return ip + " " + EgressProxyHost + "\n" + strings.Join(lines, "\n")
}
