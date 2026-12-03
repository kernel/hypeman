package instances

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/stretchr/testify/require"
)

// The helper exits after standby has shut down the source but before any fork
// directory exists. The second manager has only the original guest's files.
func TestRecoverRunningForkBeforeChildExists(t *testing.T) {
	const env = "HYPEMAN_TEST_CRASH_FORK_SOURCE"
	const id = "source"
	if dir := os.Getenv(env); dir != "" {
		p := paths.New(dir)
		m := &manager{paths: p, vmStarters: map[hypervisor.Type]hypervisor.VMStarter{lifecycleNoopHypervisorType: concurrentForkPrepareTestStarter{}}}
		now := time.Now().UTC()
		savePendingForkFixture(t, m, id, false, func(s *StoredMetadata) {
			s.HypervisorType, s.SkipGuestAgent, s.ProgramStartedAt = lifecycleNoopHypervisorType, true, &now
		})
		meta, err := m.loadMetadata(id)
		require.NoError(t, err)
		writeLifecycleNoopSocket(t, meta.SocketPath, hypervisor.StateRunning)
		hypervisor.RegisterClientFactory(lifecycleNoopHypervisorType, func(string) (hypervisor.Hypervisor, error) {
			return checkpointForkSource{lifecycleNoopHypervisor{state: hypervisor.StateRunning}}, nil
		})
		m.renameMetadataFn = func(tmp, dst string) error {
			if err := os.Rename(tmp, dst); err != nil {
				return err
			}
			if _, err := os.Stat(meta.SocketPath); os.IsNotExist(err) {
				os.Exit(73)
			}
			return nil
		}
		_, err = m.ForkInstance(t.Context(), id, ForkInstanceRequest{Name: "child", FromRunning: true})
		t.Fatalf("did not reach standby: %v", err)
	}

	p := paths.New(t.TempDir())
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRecoverRunningForkBeforeChildExists$")
	cmd.Env = append(os.Environ(), env+"="+p.DataDir())
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", out)
	require.Equal(t, 73, exit.ExitCode(), "%s", out)
	entries, err := os.ReadDir(p.GuestsDir())
	require.NoError(t, err)
	require.Len(t, entries, 1)
	m := &manager{paths: p, imageManager: readyFixtureImageManager{}, vmStarters: map[hypervisor.Type]hypervisor.VMStarter{lifecycleNoopHypervisorType: forkCommitTestStarter{t: t}}}
	source, err := m.currentInstanceWithoutHydration(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, StateStandby, source.State)
	require.True(t, source.ForkSourceRestorePending)
	m.RecoverInterruptedForks(t.Context())
	source, err = m.currentInstanceWithoutHydration(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, StateRunning, source.State)
	require.False(t, source.ForkSourceRestorePending)
}

type checkpointForkSource struct{ lifecycleNoopHypervisor }

func (checkpointForkSource) Capabilities() hypervisor.Capabilities {
	return hypervisor.Capabilities{SupportsSnapshot: true}
}
func (checkpointForkSource) Snapshot(_ context.Context, dir string) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "memory"), []byte("checkpoint"), 0600)
}

type inactiveSourceStarter struct {
	concurrentForkPrepareTestStarter
	t     *testing.T
	state State
}

func (s inactiveSourceStarter) RestoreVM(_ context.Context, _ *paths.Paths, _, socket, _ string) (int, hypervisor.Hypervisor, error) {
	// Resume succeeds but the source either exits immediately or stays paused.
	if s.state == StatePaused {
		writeLifecycleNoopSocket(s.t, socket, hypervisor.StatePaused)
	}
	return math.MaxInt32, lifecycleNoopHypervisor{}, nil
}

func TestRunningForkRejectsInactiveRestoredSource(t *testing.T) {
	for _, state := range []State{StatePaused, StateStopped} {
		t.Run(string(state), func(t *testing.T) {
			m, id := newLifecycleNoopManagerWithInstance(t, StateStandby, time.Now().UTC())
			meta, err := m.loadMetadata(id)
			require.NoError(t, err)
			meta.ForkSourceRestorePending, meta.SkipGuestAgent = true, true
			require.NoError(t, m.saveMetadata(meta))
			m.imageManager = readyFixtureImageManager{name: meta.Image}
			m.vmStarters = map[hypervisor.Type]hypervisor.VMStarter{lifecycleNoopHypervisorType: inactiveSourceStarter{t: t, state: state}}
			child, _, err := m.forkInstanceFromStoppedOrStandby(t.Context(), id, ForkInstanceRequest{Name: "child"}, false)
			require.NoError(t, err)
			err = m.restoreSourceAfterRunningFork(t.Context(), id, child, nil)
			require.ErrorIs(t, err, ErrInvalidState)
			require.NoDirExists(t, child.DataDir)
			meta, err = m.loadMetadata(id)
			require.NoError(t, err)
			require.True(t, meta.ForkSourceRestorePending)
			require.DirExists(t, m.paths.InstanceSnapshotLatest(id), "keep the checkpoint when Resume did not bring back the source")
		})
	}
}

func TestRecoverForkSourceAlreadyLiveOrPaused(t *testing.T) {
	for _, initial := range []hypervisor.VMState{hypervisor.StateRunning, hypervisor.StatePaused} {
		t.Run(string(initial), func(t *testing.T) {
			m, id := newLifecycleNoopManagerWithInstance(t, StateRunning, time.Now().UTC())
			hv := &cancelForkSnapshot{lifecycleNoopHypervisor: lifecycleNoopHypervisor{state: initial}}
			const typ hypervisor.Type = "fork-source-resume-test"
			hypervisor.RegisterClientFactory(typ, func(string) (hypervisor.Hypervisor, error) { return hv, nil })
			meta, err := m.loadMetadata(id)
			require.NoError(t, err)
			meta.ForkSourceRestorePending, meta.SkipGuestAgent, meta.HypervisorType = true, true, typ
			require.NoError(t, m.saveMetadata(meta))
			writeLifecycleNoopSnapshot(t, m.paths, id)
			m.RecoverInterruptedForks(t.Context())
			meta, err = m.loadMetadata(id)
			require.NoError(t, err)
			require.False(t, meta.ForkSourceRestorePending)
			require.Equal(t, hypervisor.StateRunning, hv.state)
			require.Equal(t, initial == hypervisor.StatePaused, hv.resumeBounded)
			require.NoDirExists(t, m.paths.InstanceSnapshotLatest(id))
		})
	}
}

func TestForkSourceRecoveryRespectsLaterStandby(t *testing.T) {
	m, id := newLifecycleNoopManagerWithInstance(t, StateStandby, time.Now().UTC())
	meta, err := m.loadMetadata(id)
	require.NoError(t, err)
	meta.ForkSourceRestorePending = true
	require.NoError(t, m.saveMetadata(meta))
	m.imageManager = readyFixtureImageManager{name: meta.Image}
	// No starter is registered. Failed recovery must leave the obligation in place.
	require.Error(t, m.recoverForkSource(t.Context(), id))
	meta, err = m.loadMetadata(id)
	require.NoError(t, err)
	require.True(t, meta.ForkSourceRestorePending)
	inst, err := m.StandbyInstance(t.Context(), id, StandbyInstanceRequest{})
	require.NoError(t, err)
	require.False(t, inst.ForkSourceRestorePending)
	m.RecoverInterruptedForks(t.Context())
	inst, err = m.currentInstanceWithoutHydration(t.Context(), id)
	require.NoError(t, err)
	require.False(t, inst.ForkSourceRestorePending)
	require.Equal(t, StateStandby, inst.State)
}

func TestRunningForkCommitsRequestedChildState(t *testing.T) {
	const typ hypervisor.Type = "running-fork-commit-test"
	hypervisor.RegisterClientFactory(typ, func(socket string) (hypervisor.Hypervisor, error) {
		state, ok := lifecycleNoopHypervisorStates.Load(socket)
		if !ok {
			return nil, os.ErrNotExist
		}
		return checkpointForkSource{lifecycleNoopHypervisor{state: state.(hypervisor.VMState)}}, nil
	})
	for _, target := range []State{StateStandby, StateStopped, StateRunning} {
		t.Run(string(target), func(t *testing.T) {
			m, id := newLifecycleNoopManagerWithInstance(t, StateRunning, time.Now().UTC())
			meta, err := m.loadMetadata(id)
			require.NoError(t, err)
			meta.HypervisorType, meta.SkipGuestAgent = typ, true
			require.NoError(t, m.saveMetadata(meta))
			m.imageManager = readyFixtureImageManager{name: meta.Image}
			m.vmStarters = map[hypervisor.Type]hypervisor.VMStarter{typ: forkCommitTestStarter{t: t}}
			child, err := m.ForkInstance(t.Context(), id, ForkInstanceRequest{Name: "child", FromRunning: true, TargetState: target})
			require.NoError(t, err)
			require.Equal(t, target, child.State)
			require.False(t, child.ForkPending)
			require.False(t, child.ForkSourceRestorePending)
			source, err := m.currentInstanceWithoutHydration(t.Context(), id)
			require.NoError(t, err)
			require.False(t, source.ForkSourceRestorePending)
			require.Equal(t, StateRunning, source.State)
		})
	}
}
