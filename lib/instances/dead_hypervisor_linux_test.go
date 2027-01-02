package instances

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/images"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/kernel/hypeman/lib/system"
	"github.com/stretchr/testify/require"
)

func TestDeadHypervisorIsStopped(t *testing.T) {
	for _, hvType := range []hypervisor.Type{hypervisor.TypeCloudHypervisor, hypervisor.TypeFirecracker, hypervisor.TypeQEMU} {
		t.Run(string(hvType), func(t *testing.T) {
			m, _ := setupTestManager(t)
			ctx := context.Background()
			const id = "dead"
			createStoppedSnapshotSourceFixture(t, m, id, id, hvType)
			meta, err := m.loadMetadata(id)
			require.NoError(t, err)
			vmm := exec.Command("sleep", "60")
			require.NoError(t, vmm.Start())
			t.Cleanup(func() { _ = vmm.Process.Kill() })
			meta.HypervisorProcessIdentity.Set(vmm.Process.Pid)
			require.NoError(t, m.saveMetadata(meta))
			staleSocket(t, meta.SocketPath)

			counted := func() bool {
				t.Helper()
				m.setAdmissionAllocationActive(&meta.StoredMetadata, true)
				m.reconcileAdmissionAllocations(ctx)
				allocations, err := m.ListInstanceAllocations(ctx)
				require.NoError(t, err)
				require.Len(t, allocations, 1)
				return isActiveAdmissionAllocationState(allocations[0].State)
			}
			state := func() State {
				t.Helper()
				inst, err := m.GetInstance(ctx, id)
				require.NoError(t, err)
				return inst.State
			}
			_, err = m.ListInstanceAllocations(ctx)
			require.NoError(t, err)

			require.Equal(t, StateUnknown, state(), "a hypervisor that is still running may not be presumed stopped")
			require.True(t, counted())

			require.NoError(t, vmm.Process.Kill())
			_ = vmm.Wait()
			require.Equal(t, StateStopped, state())
			require.False(t, counted(), "a dead hypervisor holds no memory")

			// A standby cut short by the crash must not be offered for restore.
			snapshot := m.paths.InstanceSnapshotLatest(id)
			require.NoError(t, os.MkdirAll(snapshot, 0755))
			require.NoError(t, os.WriteFile(filepath.Join(snapshot, "state"), []byte("partial"), 0644))
			require.Equal(t, StateUnknown, state())
			require.False(t, counted())
		})
	}
}

// The retained snapshot base is guest memory from the boot that died. It is only
// removed when the guest is started again, so copies must not take it along.
func TestDeadHypervisorMemoryIsNotCopied(t *testing.T) {
	m, _ := setupTestManager(t)
	ctx := context.Background()
	const id = "dead"
	createStoppedSnapshotSourceFixture(t, m, id, id, hypervisor.TypeFirecracker)
	meta, err := m.loadMetadata(id)
	require.NoError(t, err)
	staleSocket(t, meta.SocketPath)
	base := m.paths.InstanceSnapshotBase(id)
	require.NoError(t, os.MkdirAll(base, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(base, "memory"), []byte("memory"), 0644))

	fork, err := m.ForkInstance(ctx, id, ForkInstanceRequest{Name: "fork", TargetState: StateStopped})
	require.NoError(t, err)
	require.NoDirExists(t, m.paths.InstanceSnapshotBase(fork.Id))

	snapshot, err := m.CreateSnapshot(ctx, id, CreateSnapshotRequest{Kind: SnapshotKindStopped})
	require.NoError(t, err)
	require.NoDirExists(t, filepath.Join(m.paths.SnapshotGuestDir(snapshot.Id), "snapshots", "snapshot-base"))
}

func TestFirecrackerRestartsAfterHypervisorDies(t *testing.T) {
	t.Parallel()
	requireFirecrackerIntegrationPrereqs(t)
	acquireHeavyIO(t)

	m, tmpDir := setupTestManagerForFirecracker(t)
	ctx := context.Background()
	p := paths.New(tmpDir)
	imageManager, err := images.NewManager(p, 1, nil)
	require.NoError(t, err)
	createNginxImageAndWait(t, ctx, p, imageManager)
	require.NoError(t, system.NewManager(p).EnsureSystemFiles(ctx))
	require.NoError(t, m.networkManager.Initialize(ctx, nil))

	inst, err := m.CreateInstance(ctx, CreateInstanceRequest{
		Name:           "fc-hypervisor-dies",
		Image:          integrationTestImageRef(t, "docker.io/library/nginx:alpine"),
		Size:           lifecycleTestMemorySize,
		OverlaySize:    10 * 1024 * 1024 * 1024,
		Vcpus:          1,
		NetworkEnabled: true,
		Hypervisor:     hypervisor.TypeFirecracker,
	})
	require.NoError(t, err)
	id := inst.Id
	t.Cleanup(func() { _ = deleteTestInstanceNow(context.Background(), m, id) })
	waitFor := func(state State) {
		t.Helper()
		inst, err = waitForInstanceState(ctx, m, id, state, integrationTestTimeout(30*time.Second))
		require.NoError(t, err)
	}
	guest := func(command string) string {
		t.Helper()
		require.NoError(t, waitForExecAgent(ctx, m, id, 30*time.Second))
		output, code, err := execCommand(ctx, inst, "sh", "-c", command)
		require.NoError(t, err)
		require.Zero(t, code, output)
		return strings.TrimSpace(output)
	}
	standbyAndRestore := func() {
		t.Helper()
		_, err := m.StandbyInstance(ctx, id, StandbyInstanceRequest{})
		require.NoError(t, err)
		_, err = m.RestoreInstance(ctx, id)
		require.NoError(t, err)
		waitFor(StateRunning)
	}
	waitFor(StateRunning)

	// Leave a retained snapshot base from the boot that is about to die.
	guest("echo first > /tmp/boot; echo kept > /kept; sync")
	standbyAndRestore()
	require.DirExists(t, p.InstanceSnapshotBase(id))

	require.NoError(t, syscall.Kill(*inst.HypervisorPID, syscall.SIGKILL))
	waitFor(StateStopped)
	require.FileExists(t, inst.SocketPath, "the hypervisor cannot remove its own socket")

	_, err = m.StartInstance(ctx, id, StartInstanceRequest{})
	require.NoError(t, err)
	waitFor(StateRunning)
	require.NoDirExists(t, p.InstanceSnapshotBase(id), "the next diff snapshot must not build on the previous boot")
	require.Equal(t, "kept", guest("cat /kept"))

	guest("echo second > /dev/shm/boot")
	standbyAndRestore()
	require.Equal(t, "second", guest("cat /dev/shm/boot"))
}
