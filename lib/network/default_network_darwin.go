//go:build darwin

package network

import "github.com/kernel/hypeman/cmd/api/config"

const (
	vzNATBridge  = "nat"
	vzNATSubnet  = "192.168.64.0/24"
	vzNATGateway = "192.168.64.1"
)

// platformDefaultNetwork returns the default vmnet shared-NAT network targeted
// by Hypeman. Linux bridge settings do not change the network attached to VZ
// guests; host-level Shared_Net_Address overrides are not currently supported.
func (m *manager) platformDefaultNetwork() (*Network, error) {
	return newDefaultNetwork(vzNATBridge, vzNATSubnet, vzNATGateway), nil
}

// GuestSubnets returns the subnets guests get addresses from: the guest pool, and
// the shared NAT network, where Linux guests started by an older hypeman may still
// run, unless only macOS guests run.
func GuestSubnets(cfg *config.Config) []string {
	if cfg.MacOSOnly {
		return []string{cfg.Network.MacOSSubnetCIDR}
	}
	return []string{cfg.Network.MacOSSubnetCIDR, vzNATSubnet}
}
