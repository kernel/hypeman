package instances

import (
	"context"
	"fmt"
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
	m := &manager{now: func() time.Time { return createdAt }}
	ttl := 72 * time.Hour
	zero := time.Duration(0)
	absolute := createdAt.Add(time.Hour)

	got, err := m.snapshotExpiresAt(CreateSnapshotRequest{TTL: &ttl}, createdAt)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, createdAt.Add(72*time.Hour), *got)
	got, err = m.snapshotExpiresAt(CreateSnapshotRequest{TTL: &zero}, createdAt)
	require.NoError(t, err)
	assert.Nil(t, got)
	got, err = m.snapshotExpiresAt(CreateSnapshotRequest{}, createdAt)
	require.NoError(t, err)
	assert.Nil(t, got)
	got, err = m.snapshotExpiresAt(CreateSnapshotRequest{ExpiresAt: &absolute}, createdAt)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, absolute, *got)

	// expires_at was in the future when the request was validated but passed
	// while the payload was being copied.
	m.now = func() time.Time { return absolute }
	_, err = m.snapshotExpiresAt(CreateSnapshotRequest{ExpiresAt: &absolute}, createdAt)
	require.ErrorIs(t, err, ErrInvalidExpiresAt)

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

func TestSnapshotTTLReaperSkipsUnreadableSnapshot(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	m := newSnapshotReaperTestManager(t, now)
	expiredAt := now.Add(-time.Minute)
	saveTestSnapshot(t, m, "a-corrupt", &expiredAt)
	saveTestSnapshot(t, m, "b-expired", &expiredAt)
	require.NoError(t, os.WriteFile(m.paths.SnapshotMetadata("a-corrupt"), []byte("{not json"), 0644))

	m.reapExpiredSnapshots(context.Background())

	_, err := os.Stat(m.paths.SnapshotDir("a-corrupt"))
	require.NoError(t, err)
	_, err = os.Stat(m.paths.SnapshotDir("b-expired"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestSnapshotReadLockDroppedForMissingSnapshot(t *testing.T) {
	t.Parallel()

	m := newSnapshotReaperTestManager(t, time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC))
	_, err := m.withSnapshotReadLock("gone", func() (*Instance, error) {
		return nil, fmt.Errorf("load snapshot: %w", ErrSnapshotNotFound)
	})
	require.ErrorIs(t, err, ErrSnapshotNotFound)
	_, ok := m.snapshotLocks.Load("gone")
	assert.False(t, ok)

	_, err = m.withSnapshotReadLock("exists", func() (*Instance, error) { return nil, nil })
	require.NoError(t, err)
	_, ok = m.snapshotLocks.Load("exists")
	assert.True(t, ok)
}
