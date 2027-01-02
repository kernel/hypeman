package instances

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/kernel/hypeman/cmd/api/config"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/network"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/stretchr/testify/require"
)

// Pause after both requests have checked the name, before either publishes it.
type forkAdmissionBarrier struct {
	concurrentForkPrepareTestStarter
	ready chan struct{}
}

func (b forkAdmissionBarrier) PrepareFork(ctx context.Context, _ hypervisor.ForkPrepareRequest) (hypervisor.ForkPrepareResult, error) {
	select {
	case b.ready <- struct{}{}:
	case <-b.ready:
	case <-ctx.Done():
		return hypervisor.ForkPrepareResult{}, ctx.Err()
	}
	return hypervisor.ForkPrepareResult{}, nil
}

func TestSnapshotForkAdmitsNameOnce(t *testing.T) {
	m, _ := setupTestManager(t)
	const id = "source"
	hv := hypervisor.Type("fork-admission")
	m.vmStarters[hv] = forkAdmissionBarrier{ready: make(chan struct{})}
	createStandbySnapshotSourceFixture(t, m, id, id, hv)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	snap, err := m.CreateSnapshot(ctx, id, CreateSnapshotRequest{Kind: SnapshotKindStandby})
	require.NoError(t, err)
	req := ForkSnapshotRequest{Name: "child", TargetState: StateStandby}
	var wg sync.WaitGroup
	var errs [2]error
	for i := range errs {
		wg.Go(func() { _, errs[i] = m.ForkSnapshot(ctx, snap.Id, req) })
	}
	wg.Wait()
	if errs[0] != nil {
		errs[0], errs[1] = errs[1], errs[0]
	}
	require.NoError(t, errs[0])
	require.ErrorIs(t, errs[1], ErrAlreadyExists)
	child, err := m.GetInstance(ctx, req.Name)
	require.NoError(t, err)
	require.Equal(t, StateStandby, child.State)
	all, err := m.ListInstances(ctx, nil)
	require.NoError(t, err)
	require.Len(t, all, 2)
}

func newForkAdmissionManager(p *paths.Paths) *manager {
	cfg := &config.Config{Network: config.NetworkConfig{SubnetCIDR: "10.64.0.0/16"}}
	return NewManager(p, nil, nil, network.NewManager(p, cfg, nil), nil, nil, ResourceLimits{}, "", SnapshotPolicy{}, nil, nil).(*manager)
}

// Exercise the name precheck and the address reservation used by a networked
// fork, without timing snapshot I/O, TAP creation or a hypervisor.
func BenchmarkSnapshotForkAdmission(b *testing.B) {
	for _, tc := range []struct{ count, damaged int }{{25, 0}, {250, 0}, {250, 3}} {
		count := tc.count
		b.Run(fmt.Sprintf("guests-%d-damaged-%d", count, tc.damaged), func(b *testing.B) {
			p := paths.New(b.TempDir())
			for i := range tc.damaged {
				id := fmt.Sprintf("damaged-%d", i)
				require.NoError(b, os.MkdirAll(p.InstanceDir(id), 0755))
				require.NoError(b, os.WriteFile(p.InstanceMetadata(id), []byte("{"), 0644))
			}
			m := newForkAdmissionManager(p)
			for i := range count {
				id := fmt.Sprintf("instance-%d", i)
				require.NoError(b, m.ensureDirectories(id))
				require.NoError(b, m.saveMetadata(&metadata{StoredMetadata: StoredMetadata{
					Id: id, Name: fmt.Sprintf("guest-%d", i), DataDir: m.paths.InstanceDir(id), NetworkEnabled: true,
					IP: fmt.Sprintf("10.64.1.%d", i+1), MAC: fmt.Sprintf("02:00:00:00:00:%02x", i),
				}}))
			}
			ctx := b.Context()
			req := network.AllocateRequest{InstanceID: "new-id", InstanceName: "new-name"}
			b.ReportAllocs()
			for b.Loop() {
				if err := m.checkForkName(ctx, req.InstanceName, "snapshot_create", true); err != nil {
					b.Fatal(err)
				}
				_, release, err := m.networkManager.ReserveIdentity(ctx, req)
				if err != nil {
					b.Fatal(err)
				}
				release()
			}
		})
	}
}
