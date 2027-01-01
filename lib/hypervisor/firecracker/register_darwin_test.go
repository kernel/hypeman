//go:build darwin && arm64

package firecracker

import (
	"os"
	"testing"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/stretchr/testify/require"
)

func TestDarwinLaunchPrerequisites(t *testing.T) {
	t.Cleanup(func() { SetCustomBinaryPath(""); SetJailerConfig(JailerConfig{}) })
	require.NoError(t, checkLaunchPrerequisites())
	require.Equal(t, hypervisor.AttachmentUserspace, capabilities().NetworkAttachment)
	SetCustomBinaryPath("/missing/firecracker")
	require.ErrorContains(t, checkLaunchPrerequisites(), "invalid firecracker custom binary path")
	binary, err := os.Executable()
	require.NoError(t, err)
	SetCustomBinaryPath(binary)
	require.NoError(t, checkLaunchPrerequisites())
	SetJailerConfig(JailerConfig{Enabled: true})
	require.ErrorContains(t, checkLaunchPrerequisites(), "jailer")
}
