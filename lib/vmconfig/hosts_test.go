package vmconfig

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSetEgressProxyHost(t *testing.T) {
	hosts := SetEgressProxyHost("127.0.0.1 localhost\n", "192.168.136.1")
	assert.Equal(t, "192.168.136.1 hypeman-egress\n127.0.0.1 localhost\n", hosts)
	assert.Equal(t, "192.168.136.9 hypeman-egress\n127.0.0.1 localhost\n", SetEgressProxyHost(hosts, "192.168.136.9"))
}
