//go:build darwin && arm64

package firecracker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/paths"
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

func TestDarwinOverrideVersionSurvivesRemoval(t *testing.T) {
	t.Cleanup(func() { SetCustomBinaryPath("") })
	starter := NewStarter()
	p := paths.New(t.TempDir())
	embedded, err := starter.GetBinaryPath(p, "")
	require.NoError(t, err)
	custom := filepath.Join(t.TempDir(), "my-firecracker")
	data, err := os.ReadFile(embedded)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(custom, data, 0755))
	SetCustomBinaryPath(custom)
	version, err := starter.GetVersion(p)
	require.NoError(t, err)
	SetCustomBinaryPath("")
	resolved, err := starter.GetBinaryPath(p, version)
	require.NoError(t, err)
	require.Equal(t, embedded, resolved)

	other := filepath.Join(t.TempDir(), "different-build")
	require.NoError(t, os.WriteFile(other, []byte("#!/bin/sh\necho Firecracker v1.19.0\n"), 0755))
	SetCustomBinaryPath(other)
	version, err = starter.GetVersion(p)
	require.NoError(t, err)
	require.Equal(t, "v1.19.0", version)
}
