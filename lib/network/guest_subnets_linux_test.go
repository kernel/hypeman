//go:build linux

package network

import (
	"testing"

	"github.com/kernel/hypeman/cmd/api/config"
	"github.com/stretchr/testify/assert"
)

func TestGuestSubnetsLinux(t *testing.T) {
	cfg := &config.Config{Network: config.NetworkConfig{SubnetCIDR: "10.200.0.0/16", MacOSSubnetCIDR: "192.168.128.0/20"}}
	assert.Equal(t, []string{"10.200.0.0/16"}, GuestSubnets(cfg))
}
