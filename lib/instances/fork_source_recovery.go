package instances

import (
	"context"
	"fmt"
	"os"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/instances/phasetracking"
)

func (m *manager) restoreRunningForkSource(ctx context.Context, id string) error {
	inst, err := m.restoreInstance(ctx, id)
	if err != nil {
		return fmt.Errorf("restore source instance after fork: %w", err)
	}
	if !forkTargetStateAlreadyApplied(inst, StateRunning) {
		return fmt.Errorf("%w: fork source %s did not return to Running", ErrInvalidState, id)
	}
	return m.finishForkSourceRestore(ctx, id)
}

// Called under the source lock. Do not use the Running cache entry that Resume
// publishes: the source can exit before the fork is committed.
func (m *manager) finishForkSourceRestore(ctx context.Context, id string) error {
	meta, err := m.loadMetadata(id)
	if err != nil {
		return err
	}
	if !meta.NetworkEnabled {
		if err := ensureGuestAgentReadyForForkPhase(ctx, &meta.StoredMetadata, "after restoring running fork source"); err != nil {
			return err
		}
	}
	if err := withSnapshotSourceAliasReadLock(func() error {
		if err := m.requireRunningForkSource(ctx, &meta.StoredMetadata); err != nil {
			return err
		}
		if meta.HypervisorPID == nil && (meta.HypervisorBootID != "" || meta.HypervisorType == hypervisor.TypeVZ) {
			if err := identifyInterruptedForkOwner(meta); err != nil {
				return err
			}
		}
		// Pause or Resume may have been interrupted before snapshot-latest
		// was removed. It must not outlive a guest that is writing its disk.
		return os.RemoveAll(m.paths.InstanceSnapshotLatest(id))
	}); err != nil {
		return err
	}
	meta.SnapshotNetworkLimits = nil
	if meta.Phases.Current == phasetracking.PhaseStandby {
		phase, _ := runningPhaseFromMarkers(&meta.StoredMetadata)
		meta.Phases.Record(phase, m.nowUTC())
	}
	return m.clearForkSourceRestore(meta)
}

func (m *manager) requireRunningForkSource(ctx context.Context, stored *StoredMetadata) error {
	state := m.deriveStateWithOptions(ctx, stored, stateFresh).State
	if state != StateRunning && state != StateInitializing {
		return fmt.Errorf("%w: restored fork source %s is %s", ErrInvalidState, stored.Id, state)
	}
	return ctx.Err()
}

func requireForkSourceDown(stored *StoredMetadata) error {
	pid, err := resolveLiveHypervisorPID(stored.HypervisorProcessIdentity, stored.SocketPath)
	if err != nil {
		return err
	}
	if pid != 0 {
		return fmt.Errorf("%w: fork source %s still has a live hypervisor", ErrInvalidState, stored.Id)
	}
	return nil
}

// An explicit stop or standby supersedes an interrupted fork once the source is down.
func (m *manager) acceptInactiveForkSource(inst *Instance) (*Instance, error) {
	if !inst.ForkSourceRestorePending {
		return inst, nil
	}
	meta, err := m.loadMetadata(inst.Id)
	if err != nil {
		return nil, err
	}
	if err := requireForkSourceDown(&meta.StoredMetadata); err != nil {
		return nil, err
	}
	meta.HypervisorProcessIdentity.Clear()
	if err := m.clearForkSourceRestore(meta); err != nil {
		return nil, err
	}
	inst.StoredMetadata = meta.StoredMetadata
	return inst, nil
}

func (m *manager) clearForkSourceRestore(meta *metadata) error {
	meta.ForkSourceRestorePending = false
	return m.saveMetadataDurably(meta)
}

func (m *manager) recoverForkSource(ctx context.Context, id string) error {
	lock := m.getInstanceLock(id)
	lock.Lock()
	defer lock.Unlock()
	ctx, cancel := context.WithTimeout(ctx, forkSourceRestoreTimeout)
	defer cancel()
	return m.recoverForkSourceLocked(ctx, id)
}

func (m *manager) recoverForkSourceLocked(ctx context.Context, id string) error {
	meta, err := m.loadMetadata(id)
	if err != nil {
		return err
	}
	if !meta.ForkSourceRestorePending || meta.ForkPending {
		return fmt.Errorf("%w: %s is not an interrupted fork source", ErrInvalidState, id)
	}
	if err := m.admitGuestOperation(&meta.StoredMetadata); err != nil {
		return err
	}
	restore, err := m.prepareForkSourceRecovery(ctx, &meta.StoredMetadata)
	if err != nil {
		return err
	}
	if restore {
		m.setAdmissionAllocationActive(&meta.StoredMetadata, false)
		return m.restoreRunningForkSource(ctx, id)
	}
	return m.finishForkSourceRestore(ctx, id)
}

// A paused source still owns its disk and can resume in place. Restore from
// disk only after ruling out even a launch that has not opened its socket.
func (m *manager) prepareForkSourceRecovery(ctx context.Context, stored *StoredMetadata) (restore bool, err error) {
	defer hypervisor.LockSnapshotSourceAliasReaders()()
	state := m.deriveStateWithOptions(ctx, stored, stateFresh).State
	switch state {
	case StateRunning, StateInitializing:
		return false, nil
	case StatePaused:
		hv, err := m.getHypervisor(stored.SocketPath, stored.HypervisorType)
		if err != nil {
			return false, err
		}
		return false, hv.Resume(ctx)
	case StateStandby, StateUnknown:
		if err := requireForkSourceDown(stored); err != nil {
			return false, err
		}
		if !m.hasSnapshot(stored.DataDir) {
			break
		}
		if state == StateUnknown {
			// VMM exit can precede removal of the control socket.
			if err := os.Remove(stored.SocketPath); err != nil && !os.IsNotExist(err) {
				return false, err
			}
		}
		clearStandbyVsock(stored)
		return true, nil
	}
	return false, fmt.Errorf("%w: cannot safely recover fork source %s from %s", ErrInvalidState, stored.Id, state)
}
