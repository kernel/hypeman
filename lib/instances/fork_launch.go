package instances

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/network"
)

func (m *manager) forkNetworkReservation(meta *metadata) func(*network.NetworkConfig) error {
	if !meta.ForkPending {
		return nil
	}
	return func(net *network.NetworkConfig) error {
		meta.IP, meta.MAC = net.IP, net.MAC
		meta.ForkTAPUnallocated = false
		return m.writeMetadataFile(meta, false)
	}
}

// Both the child and the source can be mid-launch when recovery starts.
func (s *StoredMetadata) forkLaunchTracked() bool {
	return s.ForkPending || s.ForkSourceRestorePending
}

func (m *manager) forkLaunchContext(ctx context.Context, stored *StoredMetadata) context.Context {
	if !stored.forkLaunchTracked() || (runtime.GOOS != "linux" && !stored.NetworkEnabled) {
		return ctx
	}
	return hypervisor.WithVMMProcessStart(ctx, func(cmd *exec.Cmd) error {
		return m.startForkProcess(stored, cmd)
	})
}

// Save intent before spawning, then identify the unreaped child. If the API
// dies between the writes, absence of a listener cannot prove this child is
// gone on the same host boot. Neither write has to survive a host reboot.
func (m *manager) startForkProcess(stored *StoredMetadata, cmd *exec.Cmd) error {
	meta, err := m.loadMetadata(stored.Id)
	if err != nil {
		return err
	}
	// The in-memory network reservation is lost on API restart. Keep the
	// guest's addresses reserved on disk before any process can use them.
	meta.IP, meta.MAC = stored.IP, stored.MAC
	if runtime.GOOS != "linux" {
		if err := m.writeMetadataFile(meta, false); err != nil {
			return fmt.Errorf("record fork network before launch: %w", err)
		}
		return cmd.Start()
	}
	boot := hostBootID()
	if boot == "" {
		return errors.New("cannot identify host boot before fork launch")
	}
	record := func(identity HypervisorProcessIdentity) error {
		stored.HypervisorProcessIdentity = identity
		meta.HypervisorProcessIdentity = identity
		// Admission already holds a reservation until start or restore returns.
		return m.writeMetadataFile(meta, false)
	}
	if err := record(HypervisorProcessIdentity{HypervisorBootID: boot}); err != nil {
		return fmt.Errorf("record fork launch intent: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return errors.Join(err, record(HypervisorProcessIdentity{}))
	}
	var identity HypervisorProcessIdentity
	identity.Set(cmd.Process.Pid)
	if identity.HypervisorStartTime == 0 {
		err = fmt.Errorf("cannot identify fork process %d", cmd.Process.Pid)
	} else {
		err = record(identity)
	}
	if err == nil {
		return nil
	}
	// No backend reaper has taken ownership yet. Keep the intent on disk if
	// we cannot confirm that this child is gone.
	if killErr := cmd.Process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
		return errors.Join(err, killErr)
	}
	_ = cmd.Wait()
	if cmd.ProcessState == nil {
		return err
	}
	return errors.Join(err, record(HypervisorProcessIdentity{}))
}

// Record a socket owner's boot-scoped identity before teardown removes the
// listener. A retry can then confirm exit even if the API died during delete.
func (m *manager) recordInterruptedForkOwner(meta *metadata) error {
	if err := identifyInterruptedForkOwner(meta); err != nil {
		return err
	}
	return m.saveMetadata(meta)
}

func identifyInterruptedForkOwner(meta *metadata) error {
	pid, err := resolveLiveHypervisorPID(meta.HypervisorProcessIdentity, meta.SocketPath)
	if err != nil {
		return err
	}
	if pid <= 0 {
		return fmt.Errorf("no live hypervisor for %s", meta.SocketPath)
	}
	var identity HypervisorProcessIdentity
	identity.Set(pid)
	if runtime.GOOS != "linux" {
		// resolveLiveHypervisorPID already verified the unique shim on Darwin.
		meta.HypervisorProcessIdentity = identity
		return nil
	}
	owner, err := hypervisor.ResolveProcessPIDForOwner(meta.SocketPath, pid)
	if err != nil {
		return fmt.Errorf("verify interrupted fork socket owner: %w", err)
	}
	if identity.HypervisorStartTime == 0 || owner != pid {
		return fmt.Errorf("cannot confirm interrupted fork owner for %s", meta.SocketPath)
	}
	meta.HypervisorProcessIdentity = identity
	return nil
}
