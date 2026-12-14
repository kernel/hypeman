//go:build darwin

package network

import (
	"testing"

	"github.com/kernel/hypeman/cmd/api/config"
	"github.com/stretchr/testify/assert"
)

func TestGuestSubnetsDarwin(t *testing.T) {
	cfg := &config.Config{Network: config.NetworkConfig{SubnetCIDR: "10.100.0.0/16", MacOSSubnetCIDR: "192.168.128.0/20"}}
	assert.Equal(t, []string{"192.168.128.0/20", vzNATSubnet}, GuestSubnets(cfg), "native macOS guests and shared NAT Linux guests")
	cfg.MacOSOnly = true
	assert.Equal(t, []string{"192.168.128.0/20"}, GuestSubnets(cfg))
}
