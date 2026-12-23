package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestCreateStandbyHoldIsAppendOnly(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("mounting tmpfs and setting append-only needs root")
	}

	dir := filepath.Join(t.TempDir(), "stz")
	require.NoError(t, createStandbyHold(dir))
	t.Cleanup(func() { _ = unix.Unmount(dir, unix.MNT_DETACH) })

	var fs unix.Statfs_t
	require.NoError(t, unix.Statfs(dir, &fs))
	assert.EqualValues(t, unix.TMPFS_MAGIC, fs.Type)
	var sys unix.Sysinfo_t
	require.NoError(t, unix.Sysinfo(&sys))
	quarter := uint64(sys.Totalram) * uint64(sys.Unit) / 4
	assert.InDelta(t, quarter, fs.Blocks*uint64(fs.Bsize), float64(os.Getpagesize()), "capped at a quarter of memory")

	path := filepath.Join(dir, "hold")
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o666), info.Mode().Perm())

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString("+")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	_, err = os.OpenFile(path, os.O_WRONLY, 0)
	assert.Error(t, err, "opening for overwrite must fail")
	_, err = os.OpenFile(path, os.O_WRONLY|os.O_TRUNC|os.O_APPEND, 0)
	assert.Error(t, err, "truncating on open must fail")
	assert.Error(t, os.Truncate(path, 0), "truncate must fail")
	assert.Error(t, os.Remove(path), "unlink must fail")
	assert.Error(t, os.Rename(path, path+".old"), "rename must fail")
	assert.Error(t, os.Chmod(path, 0o600), "chmod must fail")

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "+", string(data))
}

func TestCreateStandbyHoldFailsWithoutMountPoint(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o644))
	assert.Error(t, createStandbyHold(filepath.Join(file, "stz")))
}
