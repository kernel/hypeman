package firecracker

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/paths"
)

// ValidateStandbyImport verifies that the target can run the exact snapshot version.
func ValidateStandbyImport(p *paths.Paths, starter hypervisor.VMStarter, version string, jailed bool) error {
	if version == "" || version == "custom" {
		return fmt.Errorf("snapshot lacks a verifiable Firecracker version")
	}
	binary, err := starter.GetBinaryPath(p, version)
	if err != nil {
		return err
	}
	if getCustomBinaryPath() != "" {
		actual, err := detectVersion(binary)
		if err != nil || actual != version {
			return fmt.Errorf("custom Firecracker binary does not match %s", version)
		}
	}
	cfg := getJailerConfig()
	switch {
	case jailed && !cfg.Enabled:
		return fmt.Errorf("target jailer is disabled")
	case !jailed && cfg.Enabled:
		return fmt.Errorf("target requires jailed snapshots")
	case jailed:
		_, err = resolveJailerPath(p, version, cfg)
	}
	return err
}

// RebaseStandbyImport writes target-local restore metadata in staging, while
// all paths recorded in it refer to the final instance directory.
func RebaseStandbyImport(stage, from, to string, jailed bool, cfg hypervisor.VMConfig) error {
	meta, err := loadRestoreMetadata(stage)
	if err != nil {
		return err
	}
	if (meta.Jail != nil) != jailed {
		return fmt.Errorf("archive jailer metadata does not match manifest")
	}
	if jailed {
		if len(meta.Jail.Disks) != len(cfg.Disks) {
			return fmt.Errorf("archive jailer disk count does not match metadata")
		}
		inputs := jailInputsFromConfig(cfg)
		meta.Jail = &inputs
	} else {
		if len(from) != len(to) {
			return fmt.Errorf("unjailed data directory paths must have equal lengths")
		}
		rewrites := []snapshotStatePathRewrite{{Source: from, Target: to}}
		if alias := filepath.Clean(meta.SnapshotSourceDataDir); alias != "." {
			instanceDir := filepath.Dir(cfg.VsockSocket)
			if !filepath.IsAbs(alias) || filepath.Dir(alias) != paths.New(from).GuestsDir() || len(alias) != len(instanceDir) {
				return fmt.Errorf("unjailed source alias cannot be rebased")
			}
			// Rewrite the more specific alias before rewriting the data-dir prefix.
			rewrites = append([]snapshotStatePathRewrite{{Source: alias, Target: instanceDir}}, rewrites...)
		}
		state := snapshotStatePath(filepath.Join(stage, "snapshots", "snapshot-latest"))
		if _, err := rewriteSnapshotStatePathsForFork(state, rewrites); err != nil {
			return err
		}
		// An unjailed restore opens the disk paths recorded in the state. Images can
		// be laid out differently on each host, so a prefix rewrite alone does not
		// prove the state names this host's files.
		data, err := os.ReadFile(state)
		if err != nil {
			return err
		}
		for _, disk := range cfg.Disks {
			if !bytes.Contains(data, []byte(disk.Path)) {
				return fmt.Errorf("snapshot state does not reference target disk %s", disk.Path)
			}
		}
	}
	clearSnapshotSourceAlias(meta)
	return saveRestoreMetadataState(stage, meta)
}
