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
	return m.finishForkSourceRestore(ctx, id, true)
}

// Called under the source lock. Do not use the Running cache entry that Resume
// publishes: the source can exit before the fork is committed.
func (m *manager) finishForkSourceRestore(ctx context.Context, id string, restoredFromDisk bool) error {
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
		if restoredFromDisk && m.supportsSnapshotBaseReuse(meta.HypervisorType) {
			if err := restoreRetainedSnapshotBase(m.paths.InstanceSnapshotLatest(id), m.paths.InstanceSnapshotBase(id)); err != nil {
				return fmt.Errorf("retain fork source snapshot base: %w", err)
			}
		} else if err := os.RemoveAll(m.paths.InstanceSnapshotLatest(id)); err != nil {
			return err
		}
		return nil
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
	switch inst.State {
	case StateStandby:
		if err := m.prepareForkSourceCheckpointRestore(meta, m.paths.InstanceSnapshotLatest(meta.Id)); err != nil {
			return nil, err
		}
	case StateStopped:
		// Display state alone doesn't distinguish a missing snapshot from an unreadable one.
		err := withSnapshotSourceAliasReadLock(func() error {
			_, err := os.Lstat(m.paths.InstanceSnapshotLatest(meta.Id))
			return err
		})
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: cannot confirm removal of fork source checkpoint for %s", ErrInvalidState, meta.Id)
		}
	default:
		return nil, fmt.Errorf("%w: fork source %s is %s", ErrInvalidState, meta.Id, inst.State)
	}
	meta.HypervisorProcessIdentity.Clear()
	if err := m.clearForkSourceRestore(meta); err != nil {
		return nil, err
	}
	inst.StoredMetadata = meta.StoredMetadata
	return inst, nil
}

func (m *manager) clearForkSourceRestore(meta *metadata) error {
	// Once unmarked, ordinary restore trusts snapshot-latest. Persist any removal or rename first.
	if err := withSnapshotSourceAliasReadLock(func() error { return syncPath(m.paths.InstanceSnapshots(meta.Id)) }); err != nil && !os.IsNotExist(err) {
		return err
	}
	meta.ForkSourceRestorePending = false
	meta.ForkSourceCheckpointReady = false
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
	restore, err := m.prepareForkSourceRecovery(ctx, meta)
	if err != nil {
		return err
	}
	if restore {
		m.setAdmissionAllocationActive(&meta.StoredMetadata, false)
		return m.restoreRunningForkSource(ctx, id)
	}
	return m.finishForkSourceRestore(ctx, id, false)
}

// A paused source still owns its disk and can resume in place. Restore from
// disk only after ruling out even a launch that has not opened its socket.
func (m *manager) prepareForkSourceRecovery(ctx context.Context, meta *metadata) (restore bool, err error) {
	stored := &meta.StoredMetadata
	unlock := hypervisor.LockSnapshotSourceAliasReaders()
	state := m.deriveStateWithOptions(ctx, stored, stateFresh).State
	unlock()
	switch state {
	case StateRunning, StateInitializing:
		if stored.ForkSourceCheckpointReady {
			return false, m.invalidateForkSourceCheckpoint(meta)
		}
		return false, nil
	case StatePaused:
		if err := m.invalidateForkSourceCheckpoint(meta); err != nil {
			return false, err
		}
		return false, withSnapshotSourceAliasReadLock(func() error {
			hv, err := m.getHypervisor(stored.SocketPath, stored.HypervisorType)
			if err != nil {
				return err
			}
			return hv.Resume(ctx)
		})
	case StateCreated:
		if stored.HypervisorType != hypervisor.TypeFirecracker {
			break
		}
		if err := m.stopEmptyFirecracker(ctx, meta); err != nil {
			return false, err
		}
		fallthrough
	case StateStandby, StateUnknown:
		defer hypervisor.LockSnapshotSourceAliasReaders()()
		if err := requireForkSourceDown(stored); err != nil {
			return false, err
		}
		if err := requireForkSourceCheckpoint(stored); err != nil {
			return false, err
		}
		if !m.hasSnapshot(stored.DataDir) {
			break
		}
		// VMM exit can precede removal of the control socket.
		if err := os.Remove(stored.SocketPath); err != nil && !os.IsNotExist(err) {
			return false, err
		}
		clearStandbyVsock(stored)
		return true, nil
	}
	return false, fmt.Errorf("%w: cannot safely recover fork source %s from %s", ErrInvalidState, stored.Id, state)
}

// RestoreVM can leave a Firecracker process listening before loading any guest.
// Only stop it when both the launch identity and the live listener agree.
func (m *manager) stopEmptyFirecracker(ctx context.Context, meta *metadata) error {
	if err := requireForkSourceCheckpoint(&meta.StoredMetadata); err != nil {
		return err
	}
	if meta.HypervisorBootID == "" || meta.HypervisorBootID != hostBootID() {
		return fmt.Errorf("%w: no same-boot restore launch for %s", ErrInvalidState, meta.Id)
	}
	if meta.HypervisorPID == nil {
		// Save the owner before stopping it. After a second interruption the
		// socket alone would no longer distinguish this launch from a live one.
		if err := withSnapshotSourceAliasReadLock(func() error { return identifyInterruptedForkOwner(meta) }); err != nil {
			return err
		}
		if err := m.saveMetadata(meta); err != nil {
			return err
		}
	}
	defer hypervisor.LockSnapshotSourceAliasReaders()()
	if !m.hasSnapshot(meta.DataDir) || m.deriveStateWithOptions(ctx, &meta.StoredMetadata, stateFresh).State != StateCreated {
		return fmt.Errorf("%w: source %s is not an unloaded Firecracker with a checkpoint", ErrInvalidState, meta.Id)
	}
	pid := *meta.HypervisorPID
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer proc.Release()
	// Require a pidfd: the PID could be reused between verification and Kill.
	if err := proc.WithHandle(func(uintptr) {}); err != nil {
		return fmt.Errorf("pin Firecracker process %d: %w", pid, err)
	}
	owner, err := hypervisor.ResolveProcessPIDForOwner(meta.SocketPath, pid)
	if err != nil {
		return err
	}
	if owner != pid || meta.HypervisorStartTime == 0 || processStartTime(pid) != meta.HypervisorStartTime {
		return fmt.Errorf("%w: source %s socket does not match its recorded restore process", ErrInvalidState, meta.Id)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := proc.Kill(); err != nil {
		return err
	}
	if !WaitForProcessExit(pid, hypervisorSIGKILLWaitTimeout) {
		return fmt.Errorf("unloaded Firecracker process %d did not exit", pid)
	}
	return nil
}
