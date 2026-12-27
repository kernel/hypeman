package instances

import (
	"os"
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
