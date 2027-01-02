package hypervisor

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFirecrackerPIDsFromPS(t *testing.T) {
	out := "  101 /data/system/firecracker --api-sock /my data/guests/a/fc.sock\n" +
		"  202 /data/system/firecracker --api-sock /my data/guests/b/fc.sock\n" +
		"  303 (firecracker)\n" +
		"  404 tail -f /my data/guests/a/fc.sock\n"
	require.Equal(t, []int{101}, firecrackerPIDsFromPS([]byte(out), "/my data/guests/a/fc.sock"))
	require.Empty(t, firecrackerPIDsFromPS([]byte(out), "/my data/guests/c/fc.sock"))
	require.Empty(t, firecrackerPIDsFromPS([]byte(out), "/my data/guests/a/fc"), "a socket path prefix does not match")
}
