package main

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// standbyHoldDir is where guest programs find the standby hold file. The guest
// agent reads it when the host asks whether the VM may auto-standby.
const standbyHoldDir = "/opt/hypeman/stz"

// fsAppendFL is FS_APPEND_FL from linux/fs.h, which x/sys/unix does not export.
const fsAppendFL = 0x00000020

// setupStandbyHold mounts a tmpfs at standbyHoldDir under newroot and
// creates an append-only hold file any user can append to. Append-only keeps
// one program from erasing another's "+" by truncating, rewriting, or deleting
// the file.
func setupStandbyHold(log *Logger, newroot string) {
	if err := createStandbyHold(filepath.Join(newroot, standbyHoldDir)); err != nil {
		log.Error("hypeman-init:standby-hold", "failed to set up standby hold file", err)
		return
	}
	log.Info("hypeman-init:standby-hold", "standby hold file ready")
}

func createStandbyHold(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	// The hold file grows a byte per hold and release and is never compacted.
	// tmpfs only uses memory for bytes written, so the cap costs nothing until
	// it is reached; a quarter of guest memory makes that take months even for
	// a busy guest, and keeps the file from running the guest out of memory.
	if err := unix.Mount("tmpfs", dir, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "size=25%,mode=0755"); err != nil {
		return fmt.Errorf("mount tmpfs at %s: %w", dir, err)
	}
	// A hold file that is not append-only would let one program erase
	// another's hold, so a failure past this point leaves no file at all.
	if err := createAppendOnlyHold(filepath.Join(dir, "hold")); err != nil {
		_ = unix.Unmount(dir, unix.MNT_DETACH)
		return err
	}
	return nil
}

func createAppendOnlyHold(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	defer f.Close()
	// OpenFile's mode is filtered by the umask.
	if err := f.Chmod(0o666); err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	if err := unix.IoctlSetPointerInt(int(f.Fd()), unix.FS_IOC_SETFLAGS, fsAppendFL); err != nil {
		return fmt.Errorf("set append-only on %s: %w", path, err)
	}
	return nil
}
