package vmconfig

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSetHostsEntry(t *testing.T) {
	hosts := "127.0.0.1 localhost\n192.168.136.1 hypeman-egress\n10.0.0.5 db hypeman-egress\n"
	assert.Equal(t, "127.0.0.1 localhost\n10.0.0.5 db hypeman-egress\n192.168.136.9 hypeman-egress\n",
		SetHostsEntry(hosts, "hypeman-egress", "192.168.136.9"))
	assert.Equal(t, "192.168.136.1 hypeman-egress\n", SetHostsEntry("", "hypeman-egress", "192.168.136.1"))
}
