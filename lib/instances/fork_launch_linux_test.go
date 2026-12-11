package instances

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/kernel/hypeman/cmd/api/config"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/network"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/kernel/hypeman/lib/resources"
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

func TestPendingForkNetworkReservationSurvivesRestart(t *testing.T) {
	m, _ := setupTestManager(t)
	const id = "fork-with-address"
	savePendingForkFixture(t, m, id, true, func(s *StoredMetadata) { s.NetworkEnabled = true; s.ForkTAPUnallocated = true })
	meta, err := m.loadMetadata(id)
	require.NoError(t, err)
	require.NoError(t, m.forkNetworkReservation(meta)(&network.NetworkConfig{IP: "10.10.10.2", MAC: "02:00:00:00:00:02"}))
	onDisk, err := m.loadMetadata(id)
	require.NoError(t, err)
	require.False(t, onDisk.ForkTAPUnallocated)
	require.Equal(t, meta.IP, onDisk.IP)
	// Keep exactly the disk state produced before exec for a second manager,
	// with no access to the original allocator or process handle.
	p := paths.New(t.TempDir())
	fresh := network.NewManager(p, &config.Config{Network: config.NetworkConfig{SubnetCIDR: "10.10.10.0/30"}}, nil)
	restarted := &manager{paths: p, networkManager: fresh}
	require.NoError(t, restarted.ensureDirectories(id))
	var snapshot bool
	m.renameMetadataFn = func(tmp, dst string) error {
		if !snapshot {
			data, err := os.ReadFile(tmp)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(p.InstanceMetadata(id), data, 0600))
			snapshot = true
		}
		return os.Rename(tmp, dst)
	}
	child := exec.Command("sleep", "60")
	require.NoError(t, hypervisor.StartVMMProcess(m.forkLaunchContext(t.Context(), &meta.StoredMetadata), child))
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	restarted.RecoverInterruptedForks(t.Context())
	allocations, err := fresh.ListAllocations(t.Context())
	require.NoError(t, err)
	require.Len(t, allocations, 1)
	require.Equal(t, id, allocations[0].InstanceID)
	require.Equal(t, meta.IP, allocations[0].IP)
	require.Equal(t, meta.MAC, allocations[0].MAC)
}

func TestForkLaunchCountsCapacityOnce(t *testing.T) {
	m, _ := setupTestManager(t)
	const id = "booting-fork"
	r := m.resourceValidator.(*resources.Manager)
	status, err := r.GetStatus(t.Context(), resources.ResourceMemory)
	require.NoError(t, err)
	size := status.Available / 2
	require.Positive(t, size)
	savePendingForkFixture(t, m, id, true, func(s *StoredMetadata) { s.Size = size })
	meta, err := m.loadMetadata(id)
	require.NoError(t, err)
	reserve := func(id string, bytes int64) error {
		return r.ReserveAllocation(t.Context(), id, 0, bytes, 0, 0, 0, 0, false)
	}
	require.NoError(t, reserve(id, size))
	child := exec.Command("sleep", "60")
	require.NoError(t, m.startForkProcess(&meta.StoredMetadata, child))
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	require.NoError(t, reserve("sibling", size))
	require.Error(t, reserve("too-big", 2))
	// A failure after spawn hands off the charge even without a listening socket.
	m.finishFailedBootReservation(&meta.StoredMetadata)
	require.Error(t, reserve("too-big", 2), "a failed launch still holding its process must remain charged")
	m.reconcileAdmissionAllocations(t.Context())
	require.Error(t, reserve("too-big", 2))
}

func TestInterruptedOwnerCleanupRetriesAfterListenerExits(t *testing.T) {
	m, _ := setupTestManager(t)
	const id = "pending"
	socket := filepath.Join(t.TempDir(), "v.sock")
	savePendingForkFixture(t, m, id, true, func(s *StoredMetadata) {
		s.SocketPath, s.NetworkEnabled, s.HypervisorBootID = socket, true, hostBootID()
		s.HypervisorType = "no-control-client"
	})
	owner := exec.Command(os.Args[0], "-test.run=^TestSocketListenerHelper$")
	owner.Env = append(os.Environ(), "HYPERVISOR_SOCKET_HELPER=1", "HYPERVISOR_SOCKET_PATH="+socket)
	in, err := owner.StdinPipe()
	require.NoError(t, err)
	out, err := owner.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, owner.Start())
	t.Cleanup(func() { _ = in.Close(); _ = owner.Process.Kill(); _ = owner.Wait() })
	_, err = bufio.NewReader(out).ReadString('\n')
	require.NoError(t, err)
	release := &failingTAPRelease{Manager: m.networkManager, err: errors.New("busy")}
	m.networkManager = release
	m.RecoverInterruptedForks(t.Context())
	require.False(t, ProcessExists(owner.Process.Pid))
	require.DirExists(t, m.paths.InstanceDir(id))
	release.err = nil
	m.RecoverInterruptedForks(t.Context())
	require.Equal(t, []string{id, id}, release.ids)
	require.NoDirExists(t, m.paths.InstanceDir(id))
}

func TestInterruptedForkSourceDoesNotBootTwice(t *testing.T) {
	m, id := newLifecycleNoopManagerWithInstance(t, StateStandby, time.Now().UTC())
	meta, err := m.loadMetadata(id)
	require.NoError(t, err)
	meta.ForkSourceRestorePending = true
	require.NoError(t, m.saveMetadata(meta))
	child := exec.Command("sleep", "60")
	require.NoError(t, hypervisor.StartVMMProcess(m.forkLaunchContext(t.Context(), &meta.StoredMetadata), child))
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	m.RecoverInterruptedForks(t.Context())
	_, err = m.RestoreInstance(t.Context(), id)
	require.ErrorIs(t, err, ErrInvalidState)
	_, err = m.StandbyInstance(t.Context(), id, StandbyInstanceRequest{})
	require.ErrorIs(t, err, ErrInvalidState)
	kept, err := m.loadMetadata(id)
	require.NoError(t, err)
	require.True(t, kept.ForkSourceRestorePending)
	require.True(t, ProcessExists(child.Process.Pid))
	require.NoError(t, m.DeleteInstance(t.Context(), id))
	require.False(t, ProcessExists(child.Process.Pid))
	require.NoDirExists(t, m.paths.InstanceDir(id))
}
