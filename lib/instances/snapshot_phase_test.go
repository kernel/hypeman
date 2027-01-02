package instances

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/instances/phasetracking"
	"github.com/stretchr/testify/require"
)

func TestSnapshotForkStartsFreshPhaseHistory(t *testing.T) {
	for _, tc := range []struct {
		kind   SnapshotKind
		target State
		phase  phasetracking.Phase
	}{
		{SnapshotKindStopped, StateStopped, phasetracking.PhaseStopped},
		{SnapshotKindStandby, StateStandby, phasetracking.PhaseStandby},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			m, _ := setupTestManager(t)
			const id = "snapshot-source"
			if tc.kind == SnapshotKindStandby {
				createStandbySnapshotSourceFixture(t, m, id, id, m.defaultHypervisor)
				require.NoError(t, os.WriteFile(m.paths.InstanceSnapshotConfig(id), []byte(`{}`), 0644))
			} else {
				createStoppedSnapshotSourceFixture(t, m, id, id, m.defaultHypervisor)
			}
			src, err := m.loadMetadata(id)
			require.NoError(t, err)
			now := time.Now().UTC()
			src.Phases.Record(phasetracking.PhaseRunning, now.Add(-2*time.Minute))
			src.Phases.Record(tc.phase, now.Add(-time.Minute))
			require.NoError(t, m.saveMetadata(src))
			snap, err := m.CreateSnapshot(t.Context(), id, CreateSnapshotRequest{Kind: tc.kind})
			require.NoError(t, err)
			fork, err := m.ForkSnapshot(t.Context(), snap.Id, ForkSnapshotRequest{Name: "child", TargetState: tc.target})
			require.NoError(t, err)
			require.Equal(t, tc.phase, fork.Phases.Current)
			require.Equal(t, fork.CreatedAt, fork.Phases.Since)
			require.Empty(t, fork.Phases.Cumulative)
			require.Contains(t, fork.Phases.Snapshot(fork.CreatedAt), phasetracking.PhaseRunning)
		})
	}
}

func TestRestoreSnapshotKeepsInstancePhaseHistory(t *testing.T) {
	m, _ := setupTestManager(t)
	const id = "restore-source"
	createStandbySnapshotSourceFixture(t, m, id, id, m.defaultHypervisor)
	src, err := m.loadMetadata(id)
	require.NoError(t, err)
	now := time.Now().UTC()
	src.Phases.Record(phasetracking.PhaseRunning, now.Add(-4*time.Minute))
	src.Phases.Record(phasetracking.PhaseStandby, now.Add(-3*time.Minute))
	require.NoError(t, m.saveMetadata(src))
	snap, err := m.CreateSnapshot(t.Context(), id, CreateSnapshotRequest{Kind: SnapshotKindStandby})
	require.NoError(t, err)
	src.Phases.Record(phasetracking.PhaseRunning, now.Add(-2*time.Minute))
	src.Phases.Record(phasetracking.PhaseStandby, now.Add(-time.Minute))
	require.NoError(t, m.saveMetadata(src))
	restored, err := m.RestoreSnapshot(t.Context(), id, snap.Id, RestoreSnapshotRequest{TargetState: StateStopped})
	require.NoError(t, err)
	require.Equal(t, phasetracking.PhaseStopped, restored.Phases.Current)
	require.Equal(t, (2 * time.Minute).Milliseconds(), restored.Phases.Cumulative[phasetracking.PhaseRunning])
	require.GreaterOrEqual(t, restored.Phases.Cumulative[phasetracking.PhaseStandby], (2 * time.Minute).Milliseconds())
}

func TestRestoreSnapshotExcludesTimeAfterObservedExit(t *testing.T) {
	for _, read := range []string{"get", "list", "stop", "schedule"} {
		t.Run(read, func(t *testing.T) {
			m, _ := setupTestManager(t)
			ctx := t.Context()
			const id = "exited"
			createStoppedSnapshotSourceFixture(t, m, id, id, m.defaultHypervisor)
			snap, err := m.CreateSnapshot(ctx, id, CreateSnapshotRequest{Kind: SnapshotKindStopped})
			require.NoError(t, err)
			meta, err := m.loadMetadata(id)
			require.NoError(t, err)
			start := time.Now().UTC()
			meta.StartedAt = &start
			meta.StoppedAt = nil
			meta.Phases.Record(phasetracking.PhaseRunning, start)
			require.NoError(t, m.saveMetadata(meta))
			now := start.Add(10 * time.Second)
			m.now = func() time.Time { return now }
			var stopped *Instance
			switch read {
			case "get":
				require.NoError(t, os.WriteFile(m.paths.InstanceAppLog(id), []byte("HYPEMAN-EXIT code=0\n"), 0644))
				stopped, err = m.GetInstance(ctx, id)
				require.NoError(t, err)
				require.NotNil(t, stopped.ExitCode)
			case "list":
				listed, err := m.ListInstances(ctx, nil)
				require.NoError(t, err)
				require.Len(t, listed, 1)
				stopped = &listed[0]
			case "stop":
				stopped, err = m.StopInstance(ctx, id, StopInstanceRequest{})
				require.NoError(t, err)
			case "schedule":
				_, err = m.SetSnapshotSchedule(ctx, id, SetSnapshotScheduleRequest{
					Interval:  time.Hour,
					Retention: SnapshotScheduleRetention{MaxCount: 1},
				})
				require.NoError(t, err)
				markSnapshotScheduleDue(t, m, id)
				require.NoError(t, m.RunSnapshotSchedules(ctx))
				stopped, err = m.currentInstanceWithoutHydration(ctx, id)
				require.NoError(t, err)
			}
			require.Equal(t, StateStopped, stopped.State)
			require.Equal(t, phasetracking.PhaseStopped, stopped.Phases.Current)
			require.Equal(t, now, stopped.Phases.Since)
			now = now.Add(5 * time.Minute)
			restored, err := m.RestoreSnapshot(ctx, id, snap.Id, RestoreSnapshotRequest{TargetState: StateStopped})
			require.NoError(t, err)
			require.Equal(t, int64(10000), restored.Phases.Cumulative[phasetracking.PhaseRunning])
			require.Equal(t, int64(300000), restored.Phases.Cumulative[phasetracking.PhaseStopped])
		})
	}
}

func TestExitBeforeFirstReadCountsRunningTime(t *testing.T) {
	const id = "short-run"
	m, _ := newMetadataScanTestManager(t, id)
	meta, err := m.loadMetadata(id)
	require.NoError(t, err)
	start := time.Now().UTC().Add(-time.Minute)
	ready := start.Add(2 * time.Second)
	meta.StartedAt = &start
	meta.Phases.Record(phasetracking.PhaseInitializing, start)
	require.NoError(t, m.saveMetadata(meta))
	logPath := m.paths.InstanceAppLog(id)
	require.NoError(t, os.MkdirAll(filepath.Dir(logPath), 0755))
	require.NoError(t, os.WriteFile(logPath, []byte(
		"HYPEMAN-PROGRAM-START ts="+start.Add(time.Second).Format(time.RFC3339Nano)+" mode=exec\n"+
			"HYPEMAN-AGENT-READY ts="+ready.Format(time.RFC3339Nano)+"\n"+
			"HYPEMAN-EXIT code=0\n"), 0644))
	now := ready.Add(10 * time.Second)
	m.now = func() time.Time { return now }

	inst, err := m.GetInstance(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, StateStopped, inst.State)
	latest, err := m.loadMetadata(id)
	require.NoError(t, err)
	for _, stored := range []*StoredMetadata{&inst.StoredMetadata, &latest.StoredMetadata} {
		require.Equal(t, phasetracking.PhaseStopped, stored.Phases.Current)
		require.Equal(t, now, stored.Phases.Since)
		require.Equal(t, int64(2000), stored.Phases.Cumulative[phasetracking.PhaseInitializing])
		require.Equal(t, int64(10000), stored.Phases.Cumulative[phasetracking.PhaseRunning])
		require.Equal(t, &ready, stored.GuestAgentReadyAt)
	}
}

func TestStaleExitObservationDoesNotCloseNewRun(t *testing.T) {
	const id = "restart"
	m, _ := newMetadataScanTestManager(t, id)
	meta, err := m.loadMetadata(id)
	require.NoError(t, err)
	start := time.Now().UTC()
	meta.Phases.Record(phasetracking.PhaseRunning, start)
	require.NoError(t, m.saveMetadata(meta))
	observed, err := m.getInstance(t.Context(), id)
	require.NoError(t, err)
	meta.Phases.Record(phasetracking.PhaseRunning, start.Add(time.Minute))
	require.NoError(t, m.saveMetadata(meta))
	m.maybePersistExitInfo(t.Context(), observed)
	latest, err := m.loadMetadata(id)
	require.NoError(t, err)
	require.Equal(t, meta.Phases, latest.Phases)
}

func TestMissingSocketDoesNotCloseLivePhase(t *testing.T) {
	const id = "live"
	m, _ := newMetadataScanTestManager(t, id)
	meta, err := m.loadMetadata(id)
	require.NoError(t, err)
	meta.HypervisorProcessIdentity.Set(os.Getpid())
	meta.Phases.Record(phasetracking.PhaseRunning, time.Now().UTC())
	require.NoError(t, m.saveMetadata(meta))
	_, err = m.GetInstance(t.Context(), id)
	require.NoError(t, err)
	latest, err := m.loadMetadata(id)
	require.NoError(t, err)
	require.Equal(t, phasetracking.PhaseRunning, latest.Phases.Current)
	require.NotNil(t, latest.HypervisorPID)
}
