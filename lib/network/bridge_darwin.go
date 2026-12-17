//go:build darwin

package network

import (
	"context"
	"time"

	"github.com/kernel/hypeman/lib/logger"
)

// checkSubnetConflicts is a no-op on macOS as we use NAT networking.
func (m *manager) checkSubnetConflicts(ctx context.Context, subnet string) error {
	// NAT networking doesn't conflict with host routes
	return nil
}

// createBridge is a no-op on macOS as we use NAT networking.
// Virtualization.framework provides built-in NAT with NATNetworkDeviceAttachment.
func (m *manager) createBridge(ctx context.Context, name, gateway, subnet string) error {
	log := logger.FromContext(ctx)
	log.InfoContext(ctx, "macOS: skipping bridge creation (using NAT networking)")
	return nil
}

// setupIPTablesRules is a no-op on macOS as we use NAT networking.
func (m *manager) setupIPTablesRules(ctx context.Context, subnet, bridgeName string) error {
	return nil
}

// setupBridgeHTB is a no-op on macOS as we use NAT networking.
// macOS doesn't use traffic control qdiscs.
func (m *manager) setupBridgeHTB(ctx context.Context, bridgeName string, capacityBps int64) error {
	return nil
}

// createTAPDevice is a no-op on macOS as we use NAT networking.
// Virtualization.framework creates virtual network interfaces internally.
func (m *manager) createTAPDevice(ctx context.Context, tapName, bridgeName, guestMAC, guestIP string, isolated bool) error {
	// On macOS with vz, network devices are created by the VMM itself
	return nil
}

func (m *manager) applyDownloadRateLimit(ctx context.Context, tapName string, rateLimitBps int64) error {
	return nil
}

func (m *manager) addVMClass(ctx context.Context, bridgeName, tapName string, rateBps, ceilBps int64) (string, error) {
	return "", nil
}

func (m *manager) setUploadRateLimit(ctx context.Context, bridgeName, tapName string, rateBps, ceilBps int64) (string, error) {
	return "", nil
}

func (m *manager) removeRateLimit(tapName string) {}

// deleteTAPDevice is a no-op on macOS as we use NAT networking.
func (m *manager) deleteTAPDevice(ctx context.Context, tapName string) error {
	return nil
}

func (m *manager) tapDeviceExists(tapName string) bool {
	return true
}

// forgetNeighbor is a no-op on macOS: vmnet owns the host side of the network.
func (m *manager) forgetNeighbor(bridgeName, ip string) error {
	return nil
}

// queryNetworkState returns the default vmnet shared-NAT network targeted by
// Hypeman. Host-level Shared_Net_Address overrides are not currently supported.
func (m *manager) queryNetworkState(bridgeName string) (*Network, error) {
	return newDefaultNetwork(vzNATBridge, vzNATSubnet, vzNATGateway), nil
}

// CleanupOrphanedTAPs is a no-op on macOS as we don't create TAP devices.
func (m *manager) CleanupOrphanedTAPs(ctx context.Context, preserveInstanceIDs []string, minAge time.Duration) int {
	return 0
}

// CleanupOrphanedClasses is a no-op on macOS as we don't use traffic control.
func (m *manager) CleanupOrphanedClasses(ctx context.Context) int {
	return 0
}

func (m *manager) bridgeHTBClassCount(ctx context.Context) (int64, error) {
	return 0, nil
}
