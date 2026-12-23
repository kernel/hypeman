package api

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/instances"
	mw "github.com/kernel/hypeman/lib/middleware"
	"github.com/kernel/hypeman/lib/oapi"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnapshotScheduleToOAPIPreservesZeroMaxCount(t *testing.T) {
	t.Parallel()

	schedule := instances.SnapshotSchedule{
		InstanceID: "inst-1",
		Interval:   time.Hour,
		Retention: instances.SnapshotScheduleRetention{
			MaxCount: 0,
			MaxAge:   24 * time.Hour,
		},
		NextRunAt: time.Now().UTC().Add(time.Hour),
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}

	out := snapshotScheduleToOAPI(schedule)
	require.NotNil(t, out.Retention.MaxCount)
	assert.Equal(t, 0, *out.Retention.MaxCount)
	require.NotNil(t, out.Retention.MaxAge)
	assert.Equal(t, "24h0m0s", *out.Retention.MaxAge)
}

type captureSnapshotCreateManager struct {
	instances.Manager
	lastReq *instances.CreateSnapshotRequest
	err     error
}

func (m *captureSnapshotCreateManager) CreateSnapshot(_ context.Context, id string, req instances.CreateSnapshotRequest) (*instances.Snapshot, error) {
	m.lastReq = &req
	if m.err != nil {
		return nil, m.err
	}
	createdAt := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	out := &instances.Snapshot{Id: "snap-1", Kind: req.Kind, SourceInstanceID: id, CreatedAt: createdAt}
	if req.TTL != nil && *req.TTL > 0 {
		expiresAt := createdAt.Add(*req.TTL)
		out.ExpiresAt = &expiresAt
	}
	return out, nil
}

func TestCreateInstanceSnapshotExpiration(t *testing.T) {
	t.Parallel()

	resolved := mw.WithResolvedInstance(context.Background(), "inst-1", &instances.Instance{StoredMetadata: instances.StoredMetadata{Id: "inst-1"}})
	expiresAt := time.Now().Add(time.Hour).UTC()

	t.Run("ttl", func(t *testing.T) {
		mgr := &captureSnapshotCreateManager{}
		svc := &ApiService{InstanceManager: mgr}
		ttl := "72h"
		resp, err := svc.CreateInstanceSnapshot(resolved, oapi.CreateInstanceSnapshotRequestObject{Body: &oapi.CreateSnapshotRequest{Kind: oapi.SnapshotKindStandby, Ttl: &ttl}})
		require.NoError(t, err)
		created, ok := resp.(oapi.CreateInstanceSnapshot201JSONResponse)
		require.True(t, ok)
		require.NotNil(t, mgr.lastReq.TTL)
		assert.Equal(t, 72*time.Hour, *mgr.lastReq.TTL)
		require.NotNil(t, created.ExpiresAt)
		assert.Equal(t, created.CreatedAt.Add(72*time.Hour), *created.ExpiresAt)
	})

	t.Run("expires_at", func(t *testing.T) {
		mgr := &captureSnapshotCreateManager{}
		svc := &ApiService{InstanceManager: mgr}
		resp, err := svc.CreateInstanceSnapshot(resolved, oapi.CreateInstanceSnapshotRequestObject{Body: &oapi.CreateSnapshotRequest{Kind: oapi.SnapshotKindStandby, ExpiresAt: &expiresAt}})
		require.NoError(t, err)
		_, ok := resp.(oapi.CreateInstanceSnapshot201JSONResponse)
		require.True(t, ok)
		require.NotNil(t, mgr.lastReq.ExpiresAt)
		assert.Equal(t, expiresAt, *mgr.lastReq.ExpiresAt)
		assert.Nil(t, mgr.lastReq.TTL)
	})

	for name, tc := range map[string]struct {
		body    oapi.CreateSnapshotRequest
		mgrErr  error
		code    string
		managed bool
	}{
		"both fields":        {body: oapi.CreateSnapshotRequest{Kind: oapi.SnapshotKindStandby, Ttl: lo.ToPtr("1h"), ExpiresAt: &expiresAt}, code: "invalid_request"},
		"invalid ttl":        {body: oapi.CreateSnapshotRequest{Kind: oapi.SnapshotKindStandby, Ttl: lo.ToPtr("tomorrow")}, code: "invalid_ttl"},
		"negative ttl":       {body: oapi.CreateSnapshotRequest{Kind: oapi.SnapshotKindStandby, Ttl: lo.ToPtr("-1h")}, code: "invalid_ttl"},
		"expires_at in past": {body: oapi.CreateSnapshotRequest{Kind: oapi.SnapshotKindStandby, ExpiresAt: &expiresAt}, mgrErr: fmt.Errorf("%w: must be in the future", instances.ErrInvalidExpiresAt), code: "invalid_expires_at", managed: true},
	} {
		t.Run(name, func(t *testing.T) {
			mgr := &captureSnapshotCreateManager{err: tc.mgrErr}
			svc := &ApiService{InstanceManager: mgr}
			body := tc.body
			resp, err := svc.CreateInstanceSnapshot(resolved, oapi.CreateInstanceSnapshotRequestObject{Body: &body})
			require.NoError(t, err)
			badReq, ok := resp.(oapi.CreateInstanceSnapshot400JSONResponse)
			require.True(t, ok)
			assert.Equal(t, tc.code, badReq.Code)
			assert.Equal(t, tc.managed, mgr.lastReq != nil)
		})
	}
}
