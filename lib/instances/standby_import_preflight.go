package instances

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/hypervisor/firecracker"
	"github.com/kernel/hypeman/lib/images"
	"github.com/kernel/hypeman/lib/logger"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/kernel/hypeman/lib/standbyarchive"
	"github.com/kernel/hypeman/lib/system"
	"golang.org/x/sys/unix"
)

func (m *manager) preflightStandbyImport(ctx context.Context, req StandbyImportRequest, a standbyarchive.Manifest, stored *StoredMetadata) (hypervisor.VMConfig, error) {
	var cfg hypervisor.VMConfig
	if err := validateInstanceName(stored.Name); err != nil {
		return cfg, fmt.Errorf("%w: invalid instance name", ErrNotSupported)
	}
	if !filepath.IsAbs(a.SourceDataDir) || a.SourceDataDir != filepath.Clean(a.SourceDataDir) ||
		stored.DataDir != paths.New(a.SourceDataDir).InstanceDir(req.ID) || a.InstanceID != req.ID || stored.Id != req.ID ||
		stored.HypervisorType != hypervisor.TypeFirecracker || stored.HypervisorVersion != a.FirecrackerVersion ||
		stored.KernelVersion != a.KernelVersion || stored.Platform != a.Platform || stored.ResolvedImage != a.ResolvedImage ||
		stored.Vcpus != a.VCPUs || stored.Size != a.MemoryBytes || stored.OverlaySize != a.OverlayBytes ||
		stored.MacOS != nil || stored.StoppedAt == nil || len(stored.Devices) != 0 || stored.GPUProfile != "" || stored.VsockCID <= 0 {
		return cfg, fmt.Errorf("%w: inconsistent Firecracker standby metadata", ErrNotSupported)
	}
	if err := m.admitGuestOperation(stored); err != nil {
		return cfg, err
	}
	if stored.ExpiresAt != nil && !stored.ExpiresAt.After(time.Now()) {
		return cfg, fmt.Errorf("%w: source instance has expired", ErrNotSupported)
	}
	// The egress proxy CA is per host, and a resumed guest keeps trusting the source's.
	if (stored.NetworkEgress != nil && stored.NetworkEgress.Enabled) || len(stored.Credentials) > 0 {
		return cfg, fmt.Errorf("%w: standby import does not support egress mediation or credential brokering", ErrNotSupported)
	}
	if err := m.ensureImportNameAvailable(ctx, stored.Name); err != nil {
		return cfg, err
	}
	starter, err := m.getVMStarter(hypervisor.TypeFirecracker)
	if err != nil {
		return cfg, fmt.Errorf("%w: Firecracker unavailable", ErrNotSupported)
	}
	if err := firecracker.ValidateStandbyImport(m.paths, starter, a.FirecrackerVersion, a.Jailed); err != nil {
		return cfg, fmt.Errorf("%w: %v", ErrNotSupported, err)
	}
	platform, err := images.ParsePlatform(a.Platform)
	if err != nil || runtime.GOOS != "linux" || platform.OS != "linux" || platform.Architecture != runtime.GOARCH {
		return cfg, fmt.Errorf("%w: incompatible target platform", ErrNotSupported)
	}
	vendor, model := HostCPUIdentity()
	if !m.standbyImportAllowCPUMismatch && (model == "" || model != a.CPUModel || vendor != a.CPUVendor) {
		return cfg, fmt.Errorf("%w: exact CPU model match required", ErrNotSupported)
	}
	if !a.Jailed && len(a.SourceDataDir) != len(filepath.Clean(m.paths.DataDir())) {
		return cfg, fmt.Errorf("%w: unjailed data directory paths must have equal lengths", ErrNotSupported)
	}
	if stored.NetworkEnabled && (!req.AllocateNetwork || stored.SkipGuestAgent) {
		return cfg, fmt.Errorf("%w: networked imports require allocate_network and a guest agent", ErrNotSupported)
	}
	for _, vol := range stored.Volumes {
		if !vol.Readonly || vol.Overlay {
			return cfg, fmt.Errorf("%w: standby import supports only read-only volumes without overlays", ErrNotSupported)
		}
		v, err := m.volumeManager.GetVolume(ctx, vol.VolumeID)
		if err != nil {
			return cfg, fmt.Errorf("%w: target volume %s not available", ErrImportDependency, vol.VolumeID)
		}
		for _, att := range v.Attachments {
			if !att.Readonly && att.InstanceID != req.ID {
				return cfg, fmt.Errorf("%w: target volume %s has a conflicting attachment", ErrNotSupported, vol.VolumeID)
			}
		}
	}
	if err := m.validateStoredVMConfig(starter, SnapshotKindStandby, *stored, hypervisor.TypeFirecracker); err != nil {
		return cfg, fmt.Errorf("%w: %v", ErrNotSupported, err)
	}
	if _, ok := system.ParseKernelVersion(a.KernelVersion); !ok {
		return cfg, fmt.Errorf("%w: unknown kernel version", ErrImportDependency)
	}
	if a.VCPUs <= 0 || a.MemoryBytes <= 0 || a.MemoryBytes > math.MaxInt64-(1<<20) || a.OverlayBytes <= 0 ||
		(m.limits.MaxVcpusPerInstance > 0 && a.VCPUs > m.limits.MaxVcpusPerInstance) ||
		(m.limits.MaxMemoryPerInstance > 0 && a.MemoryBytes > m.limits.MaxMemoryPerInstance) ||
		(m.limits.MaxOverlaySize > 0 && a.OverlayBytes > m.limits.MaxOverlaySize) {
		return cfg, fmt.Errorf("%w: snapshot exceeds target instance limits", ErrNotSupported)
	}
	ref, err := images.ParseNormalizedRef(a.ResolvedImage)
	if err != nil || !ref.IsDigest() {
		return cfg, fmt.Errorf("%w: source image must be digest-pinned", ErrImportDependency)
	}
	img, err := m.imageManager.GetImage(ctx, a.ResolvedImage)
	if errors.Is(err, images.ErrNotFound) || (err == nil && img.Status == images.StatusFailed) {
		// CreateImage purges a failed pull of this digest and starts a new one.
		img, err = m.imageManager.CreateImage(ctx, images.CreateImageRequest{Name: a.ResolvedImage, Platform: a.Platform})
	}
	if err == nil {
		// As with create, a pull still in progress fails fast instead of holding
		// the source's export stream open; the caller retries with the same import_id.
		img, err = awaitResolvedImage(ctx, m.imageManager, img, a.ResolvedImage, a.Platform, logger.FromContext(ctx))
	}
	if err != nil {
		return cfg, fmt.Errorf("%w: resolve source image: %w", ErrImportDependency, err)
	}
	m.recordImageUsage(ctx, img)
	inst := &Instance{StoredMetadata: *stored}
	inst.VsockSocket = m.paths.InstanceSocket(req.ID, hypervisor.VsockSocketNameForType(hypervisor.TypeFirecracker))
	cfg, err = m.buildHypervisorConfig(ctx, inst, img, nil)
	if err != nil {
		return cfg, fmt.Errorf("%w: %v", ErrImportDependency, err)
	}
	if len(cfg.Disks) < baseInstanceDiskCount {
		return cfg, fmt.Errorf("%w: unexpected Firecracker disk layout", ErrNotSupported)
	}
	for _, path := range []string{cfg.KernelPath, cfg.InitrdPath, cfg.Disks[0].Path} {
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			return cfg, fmt.Errorf("%w: target kernel, initrd or root disk unavailable", ErrImportDependency)
		}
	}
	for _, disk := range cfg.Disks[baseInstanceDiskCount:] {
		if info, err := os.Stat(disk.Path); err != nil || !info.Mode().IsRegular() {
			return cfg, fmt.Errorf("%w: target volume disk unavailable", ErrImportDependency)
		}
	}
	return cfg, m.checkStandbyImportDisk(a)
}

func (m *manager) checkStandbyImportDisk(a standbyarchive.Manifest) error {
	needed := int64(2 << 30)
	for _, f := range a.Files {
		if (f.Path == standbyarchive.OverlayPath && f.Size != a.OverlayBytes) ||
			(f.Path == standbyarchive.MemoryPath && f.Size != ((a.MemoryBytes+(1<<20)-1)/(1<<20))*(1<<20)) {
			return fmt.Errorf("%w: file size does not match instance resources", ErrNotSupported)
		}
		if f.AllocatedBytes > math.MaxInt64-needed {
			return ErrImportDisk
		}
		needed += f.AllocatedBytes
	}
	var stat unix.Statfs_t
	if err := unix.Statfs(m.paths.DataDir(), &stat); err != nil {
		return err
	}
	if uint64(needed) > uint64(stat.Bavail)*uint64(stat.Bsize) {
		return ErrImportDisk
	}
	return nil
}
