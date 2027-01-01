package instances

import (
	"context"
	"fmt"
	"net"
	"strconv"

	"github.com/kernel/hypeman/lib/hypervisor/firecracker"
)

// DialGuestTCP connects to this instance, including when its IP is not routable
// from the host. Resolve the instance again after a restore or restart.
func (inst *Instance) DialGuestTCP(ctx context.Context, port uint16) (net.Conn, error) {
	if !inst.NetworkEnabled || inst.IP == "" {
		return nil, fmt.Errorf("instance has no network address")
	}
	if usesUserspaceNetwork(inst.HypervisorType) {
		return firecracker.DialGuestTCP(ctx, inst.DataDir, port)
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", net.JoinHostPort(inst.IP, strconv.Itoa(int(port))))
}
