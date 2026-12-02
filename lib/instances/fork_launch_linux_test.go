package instances

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/stretchr/testify/require"
)

func TestPendingForkLaunchBeforeListener(t *testing.T) {
	m, _ := setupTestManager(t)
	const id = "fork-before-listen"
	savePendingForkFixture(t, m, id, true, nil)
	meta, err := m.loadMetadata(id)
	require.NoError(t, err)
	// The child never creates a control socket. Recovery has only the record
	// a different API process could have read, not the exec.Cmd.
	child := exec.Command("sleep", "60")
	t.Cleanup(func() {
		if child.Process != nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	})
	require.NoError(t, hypervisor.StartVMMProcess(m.forkLaunchContext(t.Context(), &meta.StoredMetadata), child))
	onDisk, err := m.loadMetadata(id)
	require.NoError(t, err)
	require.NotNil(t, onDisk.HypervisorPID)
	require.Equal(t, child.Process.Pid, *onDisk.HypervisorPID)
	require.NotZero(t, onDisk.HypervisorStartTime)
	require.Equal(t, hostBootID(), onDisk.HypervisorBootID)
	m.RecoverInterruptedForks(t.Context())
	require.False(t, ProcessExists(child.Process.Pid))
	require.NoDirExists(t, m.paths.InstanceDir(id))
}

func TestPendingForkUnconfirmedLaunch(t *testing.T) {
	m, _ := setupTestManager(t)
	const id = "fork-spawn-intent"
	savePendingForkFixture(t, m, id, true, func(s *StoredMetadata) { s.HypervisorBootID = hostBootID() })
	m.RecoverInterruptedForks(t.Context())
	meta, err := m.loadMetadata(id)
	require.NoError(t, err)
	require.True(t, meta.ForkPending)
	require.ErrorContains(t, m.DeleteInstance(t.Context(), id), "cannot confirm interrupted launch")
	meta.HypervisorBootID = "prior-boot"
	require.NoError(t, m.saveMetadata(meta))
	m.RecoverInterruptedForks(t.Context())
	require.NoDirExists(t, m.paths.InstanceDir(id))
}

func TestPendingForkLaunchWriteFailure(t *testing.T) {
	for index, name := range []string{"intent", "identity"} {
		failedWrite := index + 1
		t.Run(name, func(t *testing.T) {
			m, _ := setupTestManager(t)
			const id = "fork-launch-write-failure"
			savePendingForkFixture(t, m, id, true, nil)
			meta, err := m.loadMetadata(id)
			require.NoError(t, err)
			writes := 0
			writeErr := errors.New("launch record write failed")
			m.renameMetadataFn = func(tmp, dst string) error {
				writes++
				if writes == failedWrite {
					return writeErr
				}
				return os.Rename(tmp, dst)
			}
			child := exec.Command("sleep", "60")
			t.Cleanup(func() {
				if child.Process != nil && child.ProcessState == nil {
					_ = child.Process.Kill()
					_ = child.Wait()
				}
			})
			require.ErrorIs(t, m.startForkProcess(&meta.StoredMetadata, child), writeErr)
			if failedWrite == 1 {
				require.Nil(t, child.Process)
			} else {
				require.NotNil(t, child.ProcessState)
				require.False(t, ProcessExists(child.Process.Pid))
			}
			m.RecoverInterruptedForks(t.Context())
			require.NoDirExists(t, m.paths.InstanceDir(id))
		})
	}
}

func TestPendingForkExecFailureClearsIntent(t *testing.T) {
	m, _ := setupTestManager(t)
	const id = "fork-exec-failure"
	savePendingForkFixture(t, m, id, true, nil)
	meta, err := m.loadMetadata(id)
	require.NoError(t, err)
	err = m.startForkProcess(&meta.StoredMetadata, exec.Command(filepath.Join(t.TempDir(), "missing")))
	require.ErrorIs(t, err, os.ErrNotExist)
	m.RecoverInterruptedForks(t.Context())
	require.NoDirExists(t, m.paths.InstanceDir(id))
}
