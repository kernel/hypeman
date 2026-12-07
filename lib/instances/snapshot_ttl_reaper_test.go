package instances

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/paths"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnapshotExpiresAt(t *testing.T) {
	t.Parallel()

	createdAt := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	ttl := 72 * time.Hour
	zero := time.Duration(0)
	absolute := createdAt.Add(time.Hour)

	got := snapshotExpiresAt(CreateSnapshotRequest{TTL: &ttl}, createdAt)
	require.NotNil(t, got)
	assert.Equal(t, createdAt.Add(72*time.Hour), *got)
	assert.Nil(t, snapshotExpiresAt(CreateSnapshotRequest{TTL: &zero}, createdAt))
	assert.Nil(t, snapshotExpiresAt(CreateSnapshotRequest{}, createdAt))
	got = snapshotExpiresAt(CreateSnapshotRequest{ExpiresAt: &absolute}, createdAt)
	require.NotNil(t, got)
	assert.Equal(t, absolute, *got)

	negative := -time.Hour
	require.ErrorIs(t, validateCreateSnapshotRequest(CreateSnapshotRequest{Kind: SnapshotKindStandby, TTL: &negative}), ErrInvalidRequest)
	require.ErrorIs(t, validateCreateSnapshotRequest(CreateSnapshotRequest{Kind: SnapshotKindStandby, TTL: &ttl, ExpiresAt: &absolute}), ErrInvalidRequest)
}

func newSnapshotReaperTestManager(t *testing.T, now time.Time) *manager {
	t.Helper()
	m := &manager{paths: paths.New(t.TempDir()), now: func() time.Time { return now }}
	m.deleteSnapshotFn = m.deleteSnapshot
	return m
}

func saveTestSnapshot(t *testing.T, m *manager, id string, expiresAt *time.Time) {
	t.Helper()
	guestDir := m.paths.SnapshotGuestDir(id)
	require.NoError(t, os.MkdirAll(guestDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(guestDir, "overlay.raw"), []byte("payload"), 0644))
	require.NoError(t, m.saveSnapshotRecord(&snapshotRecord{Snapshot: Snapshot{
		Id:        id,
		Kind:      SnapshotKindStandby,
		CreatedAt: m.nowUTC().Add(-time.Hour),
		ExpiresAt: expiresAt,
	}}))
}

func TestSnapshotTTLReaperDeletesOnlyExpiredSnapshots(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	m := newSnapshotReaperTestManager(t, now)
	expiredAt := now.Add(-time.Minute)
	future := now.Add(time.Hour)
	saveTestSnapshot(t, m, "expired", &expiredAt)
	saveTestSnapshot(t, m, "at-deadline", &now)
	saveTestSnapshot(t, m, "not-expired", &future)
	saveTestSnapshot(t, m, "no-expiration", nil)

	m.reapExpired(context.Background())

	for _, id := range []string{"expired", "at-deadline"} {
		_, err := os.Stat(m.paths.SnapshotDir(id))
		require.ErrorIs(t, err, os.ErrNotExist, id)
	}
	for _, id := range []string{"not-expired", "no-expiration"} {
		snapshot, err := m.getSnapshot(context.Background(), id)
		require.NoError(t, err, id)
		assert.Equal(t, id, snapshot.Id)
	}
}

func TestSnapshotTTLReaperSkipsSnapshotInUse(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	m := newSnapshotReaperTestManager(t, now)
	expiredAt := now.Add(-time.Minute)
	saveTestSnapshot(t, m, "being-forked", &expiredAt)

	// ForkSnapshot and RestoreSnapshot hold this lock shared while they read
	// the snapshot payload.
	lock := m.getSnapshotLock("being-forked")
	lock.RLock()
	deleted, err := m.reapExpiredSnapshot(context.Background(), "being-forked")
	lock.RUnlock()
	require.NoError(t, err)
	assert.False(t, deleted)
	_, err = os.Stat(m.paths.SnapshotDir("being-forked"))
	require.NoError(t, err)

	m.reapExpiredSnapshots(context.Background())
	_, err = os.Stat(m.paths.SnapshotDir("being-forked"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestSnapshotTTLReaperDeleteTimeoutDoesNotBlockSweep(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	m := newSnapshotReaperTestManager(t, now)
	m.ttlReaperDeleteTimeout = 2 * time.Second
	expiredAt := now.Add(-time.Minute)
	for _, id := range []string{"a-timeout", "b-deleted"} {
		saveTestSnapshot(t, m, id, &expiredAt)
	}

	release := make(chan struct{})
	stuckDone := make(chan struct{})
	m.deleteSnapshotFn = func(ctx context.Context, id string) error {
		if id == "a-timeout" {
			<-release
			defer close(stuckDone)
		}
		return m.deleteSnapshot(ctx, id)
	}

	m.reapExpiredSnapshots(context.Background())

	_, err := os.Stat(m.paths.SnapshotDir("a-timeout"))
	require.NoError(t, err)
	_, err = os.Stat(m.paths.SnapshotDir("b-deleted"))
	require.ErrorIs(t, err, os.ErrNotExist)

	close(release)
	select {
	case <-stuckDone:
	case <-time.After(time.Second):
		t.Fatal("timed-out snapshot deletion did not finish after release")
	}
}

func TestSnapshotTTLReaperSkipsMissingSnapshot(t *testing.T) {
	t.Parallel()

	m := newSnapshotReaperTestManager(t, time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC))
	deleted, err := m.reapExpiredSnapshot(context.Background(), "gone")
	require.ErrorIs(t, err, ErrSnapshotNotFound)
	assert.False(t, deleted)
}
