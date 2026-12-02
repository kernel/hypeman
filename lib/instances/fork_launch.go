package instances

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"

	"github.com/kernel/hypeman/lib/hypervisor"
)

func (m *manager) forkLaunchContext(ctx context.Context, stored *StoredMetadata) context.Context {
	if !stored.ForkPending || runtime.GOOS != "linux" {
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
	boot := hostBootID()
	if boot == "" {
		return errors.New("cannot identify host boot before fork launch")
	}
	meta, err := m.loadMetadata(stored.Id)
	if err != nil {
		return err
	}
	record := func(identity HypervisorProcessIdentity) error {
		stored.HypervisorProcessIdentity = identity
		meta.HypervisorProcessIdentity = identity
		return m.saveMetadata(meta)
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
