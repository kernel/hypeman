package instances

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kernel/hypeman/lib/egressproxy"
	"github.com/kernel/hypeman/lib/guest"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/logger"
	"github.com/kernel/hypeman/lib/network"
	snapshotstore "github.com/kernel/hypeman/lib/snapshot"
	"github.com/kernel/hypeman/lib/vmconfig"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// RestoreInstance restores an instance from standby.
// Multi-hop orchestration: Standby → Paused → Running.
func (m *manager) restoreInstance(
	ctx context.Context,
	id string,
) (_ *Instance, retErr error) {
	start := time.Now()
	log := logger.FromContext(ctx)
	log.InfoContext(ctx, "restoring instance from standby", "instance_id", id)

	ctx, span := m.startLifecycleSpan(ctx, "instances.restore",
		attribute.String("instance_id", id),
		attribute.String("operation", "restore"),
	)
	defer func() { finishInstancesSpan(span, retErr) }()

	// 1. Load instance
	meta, err := m.loadMetadata(id)
	if err != nil {
		log.ErrorContext(ctx, "failed to load instance metadata", "instance_id", id, "error", err)
		return nil, err
	}
	if err := m.admitGuestOperation(&meta.StoredMetadata); err != nil {
		return nil, err
	}
	release, err := m.admitMacOSBoot(ctx, &meta.StoredMetadata)
	if err != nil {
		return nil, err
	}
	defer release()

	inst := m.toInstance(ctx, meta)
	stored := &meta.StoredMetadata
	ctx = enrichInstancesTrace(ctx, attribute.String("hypervisor", string(stored.HypervisorType)))
	log.DebugContext(ctx, "loaded instance", "instance_id", id, "state", inst.State, "has_snapshot", inst.HasSnapshot)

	// 2. Validate state
	if inst.State != StateStandby {
		log.ErrorContext(ctx, "invalid state for restore", "instance_id", id, "state", inst.State)
		return nil, fmt.Errorf("%w: cannot restore from state %s", ErrInvalidState, inst.State)
	}

	if !inst.HasSnapshot {
		log.ErrorContext(ctx, "no snapshot available", "instance_id", id)
		return nil, fmt.Errorf("no snapshot available for instance %s", id)
	}

	// 2a. Validate the instance's image (rootfs) still exists before reserving
	// resources or invoking the hypervisor shim. A deleted image otherwise fails
	// deep in storage configuration ("disk image not found"), retrying for ~60s
	// and surfacing as an opaque 500; resolving it up front (mirroring start)
	// returns images.ErrNotFound fast so the handler maps it to 404.
	// macOS boots the disk and aux storage cloned at create time, as in start.
	if stored.MacOS == nil {
		imageCtx, imageSpanEnd := m.startLifecycleStep(ctx, "resolve_image",
			attribute.String("instance_id", id),
			attribute.String("hypervisor", string(stored.HypervisorType)),
			attribute.String("operation", "resolve_image"),
		)
		_, err = m.imageManager.GetImage(imageCtx, bootImageRef(stored))
		imageSpanEnd(err)
		if err != nil {
			log.ErrorContext(ctx, "failed to resolve image for restore", "instance_id", id, "image", bootImageRef(stored), "error", err)
			return nil, fmt.Errorf("get image: %w", err)
		}
	}

	// 2b. Validate aggregate resource limits before allocating resources (if configured)
	reservedResources := false
	if m.resourceValidator != nil {
		needsGPU := stored.GPUProfile != ""
		totalMemory := stored.Size + stored.HotplugSize
		diskBytes := storedDiskReservationBytes(stored)
		if err := m.resourceValidator.ReserveAllocation(ctx, id, stored.Vcpus, totalMemory, stored.NetworkBandwidthDownload, stored.NetworkBandwidthUpload, stored.DiskIOBps, diskBytes, needsGPU); err != nil {
			log.ErrorContext(ctx, "resource reservation failed for restore", "instance_id", id, "error", err)
			return nil, fmt.Errorf("%w: %v", ErrInsufficientResources, err)
		}
		reservedResources = true
		defer func() {
			if reservedResources {
				m.resourceValidator.FinishAllocation(id)
			}
		}()
	}

	// 3. Get snapshot directory
	snapshotDir := m.paths.InstanceSnapshotLatest(id)
	restoreCompression := m.restoreCompressionConfigForMetrics(stored, snapshotDir)
	prepareSnapshotCtx, prepareSnapshotSpanEnd := m.startLifecycleStep(ctx, "prepare_snapshot_memory",
		attribute.String("instance_id", id),
		attribute.String("hypervisor", string(stored.HypervisorType)),
		attribute.String("operation", "prepare_snapshot_memory"),
	)
	err = m.ensureSnapshotMemoryReady(prepareSnapshotCtx, snapshotDir, m.snapshotJobKeyForInstance(id), stored.HypervisorType)
	prepareSnapshotSpanEnd(err)
	if err != nil {
		return nil, fmt.Errorf("prepare standby snapshot memory: %w", err)
	}
	stored.PendingStandbyCompression = nil
	starter, err := m.getVMStarter(stored.HypervisorType)
	if err != nil {
		return nil, fmt.Errorf("get vm starter: %w", err)
	}

	var allocatedNet *network.Allocation
	proxyRegistered := false
	releaseNetwork := func() {
		if !stored.NetworkEnabled {
			return
		}
		if proxyRegistered {
			m.unregisterEgressProxyInstance(ctx, id)
			proxyRegistered = false
		}
		if stored.usesVmnetNetwork() {
			m.forgetMacOSAddress(id)
			return
		}
		if allocatedNet != nil {
			if err := m.networkManager.ReleaseAllocation(ctx, allocatedNet); err != nil {
				log.WarnContext(ctx, "failed to release allocated network", "instance_id", id, "error", err)
			}
			return
		}
		netAlloc, _ := m.networkManager.GetAllocation(ctx, id)
		if err := m.networkManager.ReleaseAllocation(ctx, netAlloc); err != nil {
			log.WarnContext(ctx, "failed to release network", "instance_id", id, "error", err)
		}
	}

	// 4. Recreate or allocate network if network enabled. A vmnet guest keeps the MAC
	// in its saved configuration and its own vmnet network, so no TAP is allocated. A
	// Linux vz fork has no address yet, and a Linux vz guest saved on the shared NAT
	// has one outside the pool: either gets a pool address, its snapshot config is
	// pointed at the new network, and its guest is reconfigured after resume. A guest
	// saved on the shared NAT that can't be reconfigured stays there until its next
	// cold start.
	if stored.usesVmnetNetwork() && stored.MacOS == nil && (stored.IP == "" || m.hasLegacyVmnetAddress(stored) && !m.staysOnLegacyNAT(stored)) {
		netConfig, err := m.applyVmnetNetwork(stored)
		if err != nil {
			return nil, fmt.Errorf("assign vmnet guest network: %w", err)
		}
		if _, err := starter.PrepareFork(ctx, hypervisor.ForkPrepareRequest{
			SnapshotConfigPath: m.paths.InstanceSnapshotConfig(id),
			VsockCID:           stored.VsockCID,
			VsockSocket:        stored.VsockSocket,
			Network:            &hypervisor.ForkNetworkConfig{IP: netConfig.IP, MAC: netConfig.MAC, Netmask: netConfig.Netmask, Vmnet: true},
		}); err != nil {
			releaseNetwork()
			return nil, fmt.Errorf("rewrite snapshot config: %w", err)
		}
		allocatedNet = &network.Allocation{
			InstanceID:   id,
			InstanceName: stored.Name,
			IP:           netConfig.IP,
			MAC:          netConfig.MAC,
			Gateway:      netConfig.Gateway,
			Netmask:      netConfig.Netmask,
			DNS:          netConfig.DNS,
		}
	}
	if stored.usesLinuxNetwork() {
		networkCtx, networkSpanEnd := m.startLifecycleStep(ctx, "restore_network",
			attribute.String("instance_id", id),
			attribute.String("hypervisor", string(stored.HypervisorType)),
			attribute.String("operation", "restore_network"),
			attribute.Bool("network_enabled", true),
		)
		// If IP/MAC is empty (forked standby flow), allocate a fresh identity and
		// patch the copied snapshot config before restore.
		if stored.IP == "" || stored.MAC == "" {
			log.InfoContext(ctx, "allocating fresh network identity for standby restore",
				"instance_id", id, "network", "default",
				"download_bps", stored.NetworkBandwidthDownload, "upload_bps", stored.NetworkBandwidthUpload)
			allocateCtx, allocateSpanEnd := m.startLifecycleStep(networkCtx, "restore_network.create_allocation",
				attribute.String("instance_id", id),
				attribute.String("hypervisor", string(stored.HypervisorType)),
				attribute.String("operation", "restore_network_create_allocation"),
			)
			netConfig, err := m.networkManager.CreateAllocation(allocateCtx, network.AllocateRequest{
				InstanceID:    id,
				InstanceName:  stored.Name,
				DownloadBps:   stored.NetworkBandwidthDownload,
				UploadBps:     stored.NetworkBandwidthUpload,
				UploadCeilBps: stored.NetworkBandwidthUpload * int64(m.networkManager.GetUploadBurstMultiplier()),
			})
			allocateSpanEnd(err)
			if err != nil {
				networkSpanEnd(err)
				log.ErrorContext(ctx, "failed to allocate network", "instance_id", id, "error", err)
				return nil, fmt.Errorf("allocate network: %w", err)
			}
			allocatedNet = &network.Allocation{
				InstanceID:   id,
				InstanceName: stored.Name,
				Network:      "default",
				IP:           netConfig.IP,
				MAC:          netConfig.MAC,
				TAPDevice:    netConfig.TAPDevice,
				Gateway:      netConfig.Gateway,
				Netmask:      netConfig.Netmask,
				DNS:          netConfig.DNS,
			}
			stored.IP = netConfig.IP
			stored.MAC = netConfig.MAC
		} else {
			log.InfoContext(ctx, "recreating network for restore", "instance_id", id, "network", "default",
				"download_bps", stored.NetworkBandwidthDownload, "upload_bps", stored.NetworkBandwidthUpload)
			recreateCtx, recreateSpanEnd := m.startLifecycleStep(networkCtx, "restore_network.recreate_allocation",
				attribute.String("instance_id", id),
				attribute.String("hypervisor", string(stored.HypervisorType)),
				attribute.String("operation", "restore_network_recreate_allocation"),
			)
			err := m.networkManager.RecreateAllocation(recreateCtx, id, stored.NetworkBandwidthDownload, stored.NetworkBandwidthUpload)
			recreateSpanEnd(err)
			if err != nil {
				networkSpanEnd(err)
				log.ErrorContext(ctx, "failed to recreate network", "instance_id", id, "error", err)
				return nil, fmt.Errorf("recreate network: %w", err)
			}
		}
		if stored.PendingNetworkReconfigure && allocatedNet == nil {
			allocatedNet, err = m.networkManager.GetAllocation(networkCtx, id)
			if err == nil && allocatedNet == nil {
				err = fmt.Errorf("imported network identity not found")
			}
			if err != nil {
				networkSpanEnd(err)
				releaseNetwork()
				return nil, fmt.Errorf("read imported network allocation: %w", err)
			}
		}
		if allocatedNet != nil {
			prepareForkCtx, prepareForkSpanEnd := m.startLifecycleStep(networkCtx, "restore_network.prepare_fork_network",
				attribute.String("instance_id", id),
				attribute.String("hypervisor", string(stored.HypervisorType)),
				attribute.String("operation", "restore_network_prepare_fork_network"),
			)
			_, err = starter.PrepareFork(prepareForkCtx, hypervisor.ForkPrepareRequest{
				SnapshotConfigPath: m.paths.InstanceSnapshotConfig(id),
				VsockCID:           stored.VsockCID,
				VsockSocket:        stored.VsockSocket,
				Network: &hypervisor.ForkNetworkConfig{
					TAPDevice: allocatedNet.TAPDevice,
					IP:        allocatedNet.IP,
					MAC:       allocatedNet.MAC,
					Netmask:   allocatedNet.Netmask,
				},
			})
			prepareForkSpanEnd(err)
			if err != nil {
				networkSpanEnd(err)
				if errors.Is(err, hypervisor.ErrNotSupported) {
					log.ErrorContext(ctx, "forked standby network rewrite not supported for hypervisor", "instance_id", id, "hypervisor", stored.HypervisorType)
					releaseNetwork()
					return nil, fmt.Errorf("%w: standby fork restore network rewrite is not supported for hypervisor %s", ErrNotSupported, stored.HypervisorType)
				}
				log.ErrorContext(ctx, "failed to patch snapshot network identity", "instance_id", id, "error", err)
				releaseNetwork()
				return nil, fmt.Errorf("rewrite snapshot config: %w", err)
			}
		}

		networkSpanEnd(nil)
	}

	// 4b. Register proxy/enforcement once network identity is active.
	// Restore config disk refresh is only required for instances using network egress mediation.
	if requiresRestoreConfigDiskRefresh(stored) {
		proxyCfg, err := m.restoreProxyNetworkConfig(ctx, stored)
		if err != nil {
			log.ErrorContext(ctx, "failed to get network for proxy setup", "instance_id", id, "error", err)
			releaseNetwork()
			return nil, err
		}
		proxyGuestConfig, err := m.maybeRegisterEgressProxy(ctx, stored, proxyCfg)
		if err != nil {
			log.ErrorContext(ctx, "failed to configure egress proxy", "instance_id", id, "error", err)
			releaseNetwork()
			return nil, fmt.Errorf("configure egress proxy: %w", err)
		}
		imageInfo, err := m.imageManager.GetImage(ctx, bootImageRef(stored))
		if err != nil {
			log.ErrorContext(ctx, "failed to load image for config disk refresh", "instance_id", id, "image", bootImageRef(stored), "error", err)
			releaseNetwork()
			return nil, fmt.Errorf("get image for restore config disk: %w", err)
		}
		instForConfig := &Instance{StoredMetadata: *stored}
		if err := m.createConfigDisk(ctx, instForConfig, imageInfo, proxyCfg, proxyGuestConfig); err != nil {
			log.ErrorContext(ctx, "failed to refresh config disk for restore", "instance_id", id, "error", err)
			releaseNetwork()
			return nil, fmt.Errorf("refresh restore config disk: %w", err)
		}
		proxyRegistered = true
	}

	restoreSlotCtx, restoreSlotSpanEnd := m.startLifecycleStep(ctx, "restore_capacity_wait",
		attribute.String("instance_id", id),
		attribute.String("hypervisor", string(stored.HypervisorType)),
		attribute.String("operation", "restore_capacity_wait"),
	)
	releaseRestoreSlot, err := m.acquireRestoreSlot(restoreSlotCtx, stored.HypervisorType)
	restoreSlotSpanEnd(err)
	if err != nil {
		releaseNetwork()
		return nil, fmt.Errorf("wait for restore capacity: %w", err)
	}
	restoreSlotHeld := true
	releaseRestoreSlotOnce := func() {
		if restoreSlotHeld {
			restoreSlotHeld = false
			releaseRestoreSlot()
		}
	}
	defer releaseRestoreSlotOnce()

	// 5. Transition: Standby → Paused (start hypervisor + restore)
	restoreCtx, restoreSpanEnd := m.startLifecycleStep(ctx, "restore_from_snapshot",
		attribute.String("instance_id", id),
		attribute.String("hypervisor", string(stored.HypervisorType)),
		attribute.String("operation", "restore_from_snapshot"),
	)
	log.InfoContext(ctx, "restoring from snapshot", "instance_id", id, "snapshot_dir", snapshotDir, "hypervisor", stored.HypervisorType)
	// restoreFromSnapshot records the hypervisor process identity on stored.
	_, hv, err := m.restoreFromSnapshot(restoreCtx, stored, snapshotDir)
	restoreSpanEnd(err)
	if err != nil {
		log.ErrorContext(ctx, "failed to restore from snapshot", "instance_id", id, "error", err)
		// Cleanup network on failure
		releaseNetwork()
		return nil, err
	}
	// The snapshot carries the VMM's network limiters from when it was taken;
	// re-apply only when the limits changed since then, or that is unknown.
	limits := NetworkLimits{Download: stored.NetworkBandwidthDownload, Upload: stored.NetworkBandwidthUpload}
	if stored.usesLinuxNetwork() && (stored.SnapshotNetworkLimits == nil || *stored.SnapshotNetworkLimits != limits) {
		if err := updateVMMNetworkRateLimits(ctx, hv, stored.NetworkBandwidthDownload, stored.NetworkBandwidthUpload); err != nil {
			log.ErrorContext(ctx, "failed to apply network rate limits after restore", "instance_id", id, "error", err)
			// Not every VMM supports a graceful Shutdown, so kill the restored process.
			if killErr := m.killHypervisor(context.WithoutCancel(ctx), &Instance{StoredMetadata: *stored}); killErr != nil {
				log.ErrorContext(ctx, "failed to kill hypervisor after restore failure", "instance_id", id, "error", killErr)
				return nil, errors.Join(err, killErr)
			}
			releaseNetwork()
			return nil, err
		}
	}
	// A macOS guest allocates no host network here, so there is none to release.
	if stored.MacOS != nil {
		if err := m.invalidateMacOSCheckpoint(id); err != nil {
			hv.Shutdown(ctx)
			return nil, err
		}
	}

	// 6. Transition: Paused → Running (resume)
	resumeCtx, resumeSpanEnd := m.startLifecycleStep(ctx, "resume_vm",
		attribute.String("instance_id", id),
		attribute.String("hypervisor", string(stored.HypervisorType)),
		attribute.String("operation", "resume_vm"),
	)
	log.InfoContext(ctx, "resuming VM", "instance_id", id)
	if err := hv.Resume(resumeCtx); err != nil {
		resumeSpanEnd(err)
		log.ErrorContext(ctx, "failed to resume VM", "instance_id", id, "error", err)
		// Cleanup on failure
		if killErr := m.stopFailedRestore(ctx, hv, stored); killErr != nil {
			return nil, errors.Join(fmt.Errorf("resume vm failed: %w", err), killErr)
		}
		releaseNetwork()
		return nil, fmt.Errorf("resume vm failed: %w", err)
	}
	resumeSpanEnd(nil)
	// Mark the instance visible before releasing its pending reservation so we
	// never create an undercount window. The tiny overlap is intentionally
	// over-conservative: concurrent admissions may briefly see both visible and
	// pending usage for this instance, but they will not oversubscribe the host.
	m.setAdmissionAllocationActive(stored, true)
	if reservedResources {
		m.resourceValidator.FinishAllocation(id)
		reservedResources = false
	}

	// Forked standby restores may allocate a fresh identity while the guest memory snapshot
	// still has the source VM's old IP configuration. Reconfigure guest networking after
	// resume so host ingress to the new private IP works reliably.
	if allocatedNet != nil && !stored.SkipGuestAgent {
		reconfigureCtx, reconfigureSpanEnd := m.startLifecycleStep(ctx, "reconfigure_guest_network",
			attribute.String("instance_id", id),
			attribute.String("hypervisor", string(stored.HypervisorType)),
			attribute.String("operation", "reconfigure_guest_network"),
		)
		if err := reconfigureGuestNetwork(reconfigureCtx, stored, allocatedNet); err != nil {
			reconfigureSpanEnd(err)
			log.ErrorContext(ctx, "failed to configure guest network after restore", "instance_id", id, "error", err)
			if killErr := m.stopFailedRestore(ctx, hv, stored); killErr != nil {
				return nil, errors.Join(err, killErr)
			}
			m.rollbackAdmissionAllocationActive(stored)
			releaseNetwork()
			return nil, fmt.Errorf("configure guest network after restore: %w", err)
		}
		reconfigureSpanEnd(nil)
		stored.PendingNetworkReconfigure = false
	}
	releaseRestoreSlotOnce()

	// 8. Delete snapshot after successful restore unless the hypervisor is keeping it
	// as the base for the next standby snapshot.
	if m.supportsSnapshotBaseReuse(stored.HypervisorType) {
		retainedBaseDir := m.paths.InstanceSnapshotBase(id)
		if err := restoreRetainedSnapshotBase(snapshotDir, retainedBaseDir); err != nil {
			log.WarnContext(ctx, "failed to retain snapshot base after restore", "instance_id", id, "error", err)
		}
	} else if stored.MacOS == nil {
		log.InfoContext(ctx, "deleting snapshot after successful restore", "instance_id", id)
		os.RemoveAll(snapshotDir) // Best effort, ignore errors
	}

	// 9. Persist runtime metadata updates without resetting StartedAt.
	// Restore resumes an existing boot; preserving StartedAt keeps marker
	// hydration scoped to the original boot timeline. The boot markers from
	// the prior boot are preserved across standby, so in the common case the
	// guest is back in Running immediately; if the instance was standbyed
	// before markers ever hydrated we resume in Initializing.
	resumePhase, _ := runningPhaseFromMarkers(stored)
	stored.Phases.Record(resumePhase, time.Now().UTC())
	stored.SnapshotNetworkLimits = nil
	stored.ImportID = ""
	meta = &metadata{StoredMetadata: *stored}
	if err := m.saveMetadata(meta); err != nil {
		// VM is running but metadata failed
		log.WarnContext(ctx, "failed to update metadata after restore", "instance_id", id, "error", err)
	}

	// A state query during RestoreVM may have cached Created. Resume succeeded,
	// so publish Running before deriving the response and releasing the lock.
	m.storeCachedHypervisorState(id, hypervisor.StateRunning)

	// Return instance state from current metadata without forcing a log scan.
	finalInst := m.toInstanceWithoutHydration(ctx, meta)
	// Record metrics
	if m.metrics != nil {
		m.recordDurationWithCompression(ctx, m.metrics.restoreDuration, start, "success", stored.HypervisorType, restoreCompression)
		m.recordStateTransition(ctx, string(StateStandby), string(finalInst.State), stored.HypervisorType)
	}
	log.InfoContext(ctx, "instance restored successfully", "instance_id", id, "state", finalInst.State)
	return &finalInst, nil
}

func (m *manager) restoreCompressionConfigForMetrics(stored *StoredMetadata, snapshotDir string) *snapshotstore.SnapshotCompressionConfig {
	_, algorithm, ok := findCompressedSnapshotMemoryFile(snapshotDir)
	if !ok {
		return nil
	}

	cfg := snapshotstore.SnapshotCompressionConfig{
		Enabled:   true,
		Algorithm: algorithm,
	}
	if stored == nil {
		return &cfg
	}

	policy, err := m.resolveSnapshotCompressionPolicy(stored, nil)
	if err != nil || !policy.Enabled {
		return &cfg
	}

	resolved := compressionMetadataForExistingArtifact(policy, algorithm)
	return &resolved
}

// restoreFromSnapshot starts the hypervisor and restores from snapshot
func (m *manager) restoreFromSnapshot(
	ctx context.Context,
	stored *StoredMetadata,
	snapshotDir string,
) (int, hypervisor.Hypervisor, error) {
	log := logger.FromContext(ctx)

	// Get VM starter for this hypervisor type
	starter, err := m.getVMStarter(stored.HypervisorType)
	if err != nil {
		return 0, nil, fmt.Errorf("get vm starter: %w", err)
	}

	// Restore VM from snapshot (handles process start + restore)
	log.DebugContext(ctx, "restoring VM from snapshot", "instance_id", stored.Id, "hypervisor", stored.HypervisorType, "version", stored.HypervisorVersion, "snapshot_dir", snapshotDir)
	pid, hv, err := starter.RestoreVM(ctx, m.paths, stored.HypervisorVersion, stored.SocketPath, snapshotDir)
	if err != nil {
		return 0, nil, fmt.Errorf("restore vm: %w", err)
	}
	pid = resolveRuntimeHypervisorPID(log, stored, pid)

	log.DebugContext(ctx, "VM restored from snapshot successfully", "instance_id", stored.Id, "pid", pid)
	return pid, hv, nil
}

func (m *manager) acquireRestoreSlot(ctx context.Context, hvType hypervisor.Type) (func(), error) {
	if m.restoreSlotsByHypervisor == nil {
		return func() {}, nil
	}
	slots := m.restoreSlotsByHypervisor[hvType]
	if slots == nil {
		return func() {}, nil
	}
	select {
	case slots <- struct{}{}:
		return func() { <-slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func reconfigureGuestNetwork(ctx context.Context, stored *StoredMetadata, alloc *network.Allocation) error {
	cfg, err := guestNetworkReconfigureConfig(alloc)
	if err != nil {
		return err
	}

	dialer, err := hypervisor.NewVsockDialer(stored.HypervisorType, stored.VsockSocket, stored.VsockCID)
	if err != nil {
		return fmt.Errorf("create vsock dialer: %w", err)
	}

	err = guest.ReconfigureNetworkInInstance(ctx, dialer, guest.ReconfigureNetworkOptions{
		InterfaceName: "eth0",
		MAC:           cfg.mac,
		IPv4:          cfg.ip,
		Prefix:        uint32(cfg.prefix),
		Gateway:       cfg.gateway,
		WaitForAgent:  120 * time.Second,
	})
	if err != nil {
		if status.Code(err) != codes.Unimplemented {
			return fmt.Errorf("reconfigure guest network: %w", err)
		}
		if err := reconfigureGuestNetworkWithExec(ctx, dialer, alloc); err != nil {
			return err
		}
	}

	// A vmnet guest moves to a network whose DNS and egress proxy are on its own
	// host address; TAP guests keep the source's.
	if !stored.usesVmnetNetwork() {
		return nil
	}
	if alloc.DNS != "" {
		if err := writeGuestResolver(ctx, dialer, alloc.DNS); err != nil {
			return err
		}
	}
	if stored.NetworkEgress != nil && stored.NetworkEgress.Enabled {
		return writeGuestProxyHost(ctx, dialer, alloc.Gateway)
	}
	return nil
}

// writeGuestProxyHost repoints the egress proxy's name in the guest's /etc/hosts at
// gateway. The guest's processes keep the proxy URL with that name from boot.
func writeGuestProxyHost(ctx context.Context, dialer hypervisor.VsockDialer, gateway string) error {
	dir, err := os.MkdirTemp("", "hypeman-hosts-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := guest.CopyFromInstance(ctx, dialer, guest.CopyFromInstanceOptions{SrcPath: "/etc/hosts", DstPath: dir, FollowLinks: true}); err != nil {
		return fmt.Errorf("copy /etc/hosts from guest: %w", err)
	}
	path := filepath.Join(dir, "hosts")
	hosts, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read guest /etc/hosts: %w", err)
	}
	if err := os.WriteFile(path, []byte(vmconfig.SetHostsEntry(string(hosts), egressproxy.ProxyHostName, gateway)), 0o644); err != nil {
		return fmt.Errorf("write guest /etc/hosts: %w", err)
	}
	if err := guest.CopyToInstance(ctx, dialer, guest.CopyToInstanceOptions{SrcPath: path, DstPath: "/etc/hosts", Mode: 0o644}); err != nil {
		return fmt.Errorf("copy /etc/hosts to guest: %w", err)
	}
	return nil
}

// restoreProxyNetworkConfig returns the network a restoring guest reaches the egress
// proxy through.
func (m *manager) restoreProxyNetworkConfig(ctx context.Context, stored *StoredMetadata) (*network.NetworkConfig, error) {
	if stored.usesVmnetNetwork() && !m.staysOnLegacyNAT(stored) {
		return m.applyVmnetNetwork(stored)
	}
	alloc, err := m.networkManager.GetAllocation(ctx, stored.Id)
	if err != nil {
		return nil, fmt.Errorf("get network allocation for proxy setup: %w", err)
	}
	if alloc == nil {
		return nil, fmt.Errorf("get network allocation for proxy setup: allocation not found")
	}
	return networkConfigFromAllocation(alloc), nil
}

// writeGuestResolver points the guest's /etc/resolv.conf at dns, as init does at boot.
// It copies the file through the guest agent, so the guest needs no shell.
func writeGuestResolver(ctx context.Context, dialer hypervisor.VsockDialer, dns string) error {
	ip := net.ParseIP(dns)
	if ip == nil {
		return fmt.Errorf("invalid network allocation DNS %q", dns)
	}
	f, err := os.CreateTemp("", "hypeman-resolv-*.conf")
	if err != nil {
		return fmt.Errorf("create resolv.conf: %w", err)
	}
	defer os.Remove(f.Name())
	_, err = fmt.Fprintf(f, "nameserver %s\n", ip)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write resolv.conf: %w", err)
	}
	if err := guest.CopyToInstance(ctx, dialer, guest.CopyToInstanceOptions{SrcPath: f.Name(), DstPath: "/etc/resolv.conf", Mode: 0o644}); err != nil {
		return fmt.Errorf("copy resolv.conf to guest: %w", err)
	}
	return nil
}

func reconfigureGuestNetworkWithExec(ctx context.Context, dialer hypervisor.VsockDialer, alloc *network.Allocation) error {
	cmd, err := guestNetworkReconfigureCommand(alloc)
	if err != nil {
		return err
	}

	var stdout, stderr bytes.Buffer
	exit, err := guest.ExecIntoInstance(ctx, dialer, guest.ExecOptions{
		Command:      []string{"sh", "-c", cmd},
		Stdout:       &stdout,
		Stderr:       &stderr,
		WaitForAgent: 120 * time.Second,
	})
	if err != nil {
		return fmt.Errorf("exec network reconfiguration command: %w", err)
	}
	if exit.Code != 0 {
		return fmt.Errorf("network reconfiguration command failed (exit=%d, stdout=%q, stderr=%q)", exit.Code, strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()))
	}
	return nil
}

type guestNetworkConfig struct {
	ip      string
	mac     string
	gateway string
	prefix  int
}

func guestNetworkReconfigureConfig(alloc *network.Allocation) (*guestNetworkConfig, error) {
	if alloc == nil {
		return nil, fmt.Errorf("missing network allocation")
	}
	ip := strings.TrimSpace(alloc.IP)
	if ip == "" {
		return nil, fmt.Errorf("missing network allocation IP")
	}
	mac := strings.ToLower(strings.TrimSpace(alloc.MAC))
	if mac == "" {
		return nil, fmt.Errorf("missing network allocation MAC")
	}
	if _, err := net.ParseMAC(mac); err != nil {
		return nil, fmt.Errorf("invalid network allocation MAC %q: %w", alloc.MAC, err)
	}
	gateway := strings.TrimSpace(alloc.Gateway)
	if gateway == "" {
		return nil, fmt.Errorf("missing network allocation gateway")
	}
	prefix, err := netmaskToPrefix(alloc.Netmask)
	if err != nil {
		return nil, err
	}
	return &guestNetworkConfig{ip: ip, mac: mac, gateway: gateway, prefix: prefix}, nil
}

func guestNetworkReconfigureCommand(alloc *network.Allocation) (string, error) {
	cfg, err := guestNetworkReconfigureConfig(alloc)
	if err != nil {
		return "", err
	}

	return fmt.Sprintf(
		// Bring eth0 down so Linux permits changing the interface MAC.
		"ip link set dev eth0 down && "+
			// Replace the snapshotted MAC with the MAC allocated for this fork.
			"ip link set dev eth0 address %s && "+
			// Remove the snapshotted IPv4 address from the source/starter guest.
			"ip -4 addr flush dev eth0 scope global && "+
			// Add the IPv4 address allocated for this fork.
			"ip addr add %s/%d dev eth0 && "+
			// Bring the interface back up after applying the new identity.
			"ip link set dev eth0 up && "+
			// Ensure outbound traffic uses the fork's allocated gateway.
			"ip route replace default via %s dev eth0 && "+
			// Drop snapshotted ARP/neighbor entries so peers are rediscovered.
			"(ip neigh flush dev eth0 || true)",
		cfg.mac, cfg.ip, cfg.prefix, cfg.gateway,
	), nil
}

func networkConfigFromAllocation(alloc *network.Allocation) *network.NetworkConfig {
	if alloc == nil {
		return nil
	}
	return &network.NetworkConfig{
		IP:        alloc.IP,
		MAC:       alloc.MAC,
		Gateway:   alloc.Gateway,
		Netmask:   alloc.Netmask,
		DNS:       alloc.DNS,
		TAPDevice: alloc.TAPDevice,
	}
}

func requiresRestoreConfigDiskRefresh(stored *StoredMetadata) bool {
	return stored != nil && stored.NetworkEnabled && stored.NetworkEgress != nil && stored.NetworkEgress.Enabled
}

func netmaskToPrefix(mask string) (int, error) {
	ip := net.ParseIP(mask).To4()
	if ip == nil {
		return 0, fmt.Errorf("invalid netmask: %q", mask)
	}
	ones, bits := net.IPMask(ip).Size()
	if bits != 32 {
		return 0, fmt.Errorf("invalid netmask bits: %q", mask)
	}
	return ones, nil
}

// stopFailedRestore stops a VMM whose restore failed after it started. Firecracker
// has no shutdown API, so its process is killed and its runtime state dropped as
// stop does. Other hypervisors keep the graceful shutdown request.
func (m *manager) stopFailedRestore(ctx context.Context, hv hypervisor.Hypervisor, stored *StoredMetadata) error {
	if stored.HypervisorType != hypervisor.TypeFirecracker {
		_ = hv.Shutdown(ctx)
		return nil
	}
	if err := m.killHypervisor(context.WithoutCancel(ctx), &Instance{StoredMetadata: *stored}); err != nil {
		return err
	}
	if dialer, err := hypervisor.NewVsockDialer(stored.HypervisorType, stored.VsockSocket, stored.VsockCID); err == nil {
		guest.CloseConn(dialer.Key())
	}
	hypervisor.ReleaseVMMState(stored.HypervisorType, stored.SocketPath)
	_ = os.Remove(stored.VsockSocket)
	if matches, err := filepath.Glob(stored.VsockSocket + "_*"); err == nil {
		for _, match := range matches {
			_ = os.Remove(match)
		}
	}
	return nil
}
