package instances

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/devices"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/stretchr/testify/require"
)

func TestCanceledForkDoesNotCommitAfterCopy(t *testing.T) {
	for _, kind := range []string{"instance", "snapshot"} {
		t.Run(kind, func(t *testing.T) {
			m, _ := setupTestManager(t)
			const source = "source"
			createStoppedSnapshotSourceFixture(t, m, source, source, m.defaultHypervisor)
			snap, err := m.CreateSnapshot(t.Context(), source, CreateSnapshotRequest{Kind: SnapshotKindStopped})
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var forkDir string
			m.renameMetadataFn = func(tmp, dst string) error {
				if err := os.Rename(tmp, dst); err != nil {
					return err
				}
				if forkDir == "" {
					forkDir = filepath.Dir(dst)
					cancel()
				}
				return nil
			}
			var child *Instance
			if kind == "instance" {
				child, err = m.ForkInstance(ctx, source, ForkInstanceRequest{Name: "child", TargetState: StateStopped})
			} else {
				child, err = m.ForkSnapshot(ctx, snap.Id, ForkSnapshotRequest{Name: "child", TargetState: StateStopped})
			}
			require.ErrorIs(t, err, context.Canceled)
			require.Nil(t, child)
			require.NotEmpty(t, forkDir)
			require.NoDirExists(t, forkDir)
			require.FileExists(t, m.paths.InstanceMetadata(source))
		})
	}
}

type forkCommitTestStarter struct {
	concurrentForkPrepareTestStarter
	t *testing.T
}

func (s forkCommitTestStarter) StartVM(ctx context.Context, p *paths.Paths, version, socket string, _ hypervisor.VMConfig) (int, hypervisor.Hypervisor, error) {
	return s.RestoreVM(ctx, p, version, socket, "")
}

func (s forkCommitTestStarter) RestoreVM(_ context.Context, _ *paths.Paths, _, socket, _ string) (int, hypervisor.Hypervisor, error) {
	writeLifecycleNoopSocket(s.t, socket, hypervisor.StateRunning)
	s.t.Cleanup(func() { lifecycleNoopHypervisorStates.Delete(socket) })
	// The fixture has no process; never put a signalable PID in its metadata.
	return math.MaxInt32, lifecycleNoopHypervisor{state: hypervisor.StateRunning}, nil
}

func TestRunningForkRequiresRuntimeMetadata(t *testing.T) {
	for _, state := range []State{StateStopped, StateStandby} {
		t.Run(string(state), func(t *testing.T) {
			m, _ := setupTestManager(t)
			m.vmStarters[lifecycleNoopHypervisorType] = forkCommitTestStarter{t: t}
			const source = "source"
			createStoppedSnapshotSourceFixture(t, m, source, source, lifecycleNoopHypervisorType)
			if state == StateStandby {
				writeLifecycleNoopSnapshot(t, m.paths, source)
			}
			meta, err := m.loadMetadata(source)
			require.NoError(t, err)
			meta.SkipGuestAgent = true
			require.NoError(t, m.saveMetadata(meta))
			writeErr := errors.New("runtime metadata write failed")
			var forkDir string
			m.renameMetadataFn = func(tmp, dst string) error {
				data, err := os.ReadFile(tmp)
				require.NoError(t, err)
				var record StoredMetadata
				require.NoError(t, json.Unmarshal(data, &record))
				if forkDir == "" && record.ForkPending && record.HypervisorPID != nil {
					forkDir = filepath.Dir(dst)
					return writeErr
				}
				return os.Rename(tmp, dst)
			}
			child, err := m.ForkInstance(t.Context(), source, ForkInstanceRequest{Name: "child", TargetState: StateRunning})
			require.ErrorIs(t, err, writeErr)
			require.Nil(t, child)
			require.NotEmpty(t, forkDir)
			require.NoDirExists(t, forkDir)
			require.FileExists(t, m.paths.InstanceMetadata(source))
		})
	}
}

type inUseForkDevice struct{ devices.Manager }

func (inUseForkDevice) ReleaseInstanceDevice(context.Context, string, string) error {
	return devices.ErrInUse
}

func TestFailedForkCommitAndDeleteCanBeRecovered(t *testing.T) {
	m, _ := setupTestManager(t)
	const source = "source"
	createStoppedSnapshotSourceFixture(t, m, source, source, m.defaultHypervisor)
	meta, err := m.loadMetadata(source)
	require.NoError(t, err)
	meta.Devices = []string{"fixture-device"}
	require.NoError(t, m.saveMetadata(meta))
	realDevices := m.deviceManager
	m.deviceManager = inUseForkDevice{realDevices}
	failSync := errors.New("directory sync failed")
	var forkID string
	m.syncMetadataDirFn = func(dir string) error {
		if forkID != "" {
			return syncPath(dir)
		}
		forkID = filepath.Base(dir)
		data, err := os.ReadFile(m.paths.InstanceMetadata(forkID))
		require.NoError(t, err)
		var record StoredMetadata
		require.NoError(t, json.Unmarshal(data, &record))
		require.False(t, record.ForkPending, "rename has already installed the completed record")
		return failSync
	}
	child, err := m.ForkInstance(t.Context(), source, ForkInstanceRequest{Name: "child", TargetState: StateStopped})
	require.ErrorIs(t, err, failSync)
	require.Nil(t, child)
	require.ErrorContains(t, err, devices.ErrInUse.Error())
	retained, err := m.loadMetadata(forkID)
	require.NoError(t, err)
	require.True(t, retained.ForkPending)
	m.deviceManager = realDevices
	m.RecoverInterruptedForks(t.Context())
	require.NoDirExists(t, m.paths.InstanceDir(forkID))
	require.FileExists(t, m.paths.InstanceMetadata(source))
}

func TestForkCommitRejectsChangedTarget(t *testing.T) {
	m, id := newLifecycleNoopManagerWithInstance(t, StateRunning, time.Now().UTC())
	meta, err := m.loadMetadata(id)
	require.NoError(t, err)
	meta.ForkPending = true
	require.NoError(t, m.saveMetadata(meta))
	previous, err := m.getInstance(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, StateRunning, previous.State)
	// The control socket still exists, but the cached Running response is stale.
	lifecycleNoopHypervisorStates.Store(meta.SocketPath, hypervisor.StatePaused)
	inst, err := m.completeFork(t.Context(), id, StateRunning)
	require.ErrorIs(t, err, ErrInvalidState)
	require.Nil(t, inst)
	meta, err = m.loadMetadata(id)
	require.NoError(t, err)
	require.True(t, meta.ForkPending)
}
