package instances

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/hypervisor/firecracker"
	"github.com/kernel/hypeman/lib/images"
	"github.com/kernel/hypeman/lib/logger"
	"github.com/kernel/hypeman/lib/network"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/kernel/hypeman/lib/standbyarchive"
	"github.com/kernel/hypeman/lib/system"
	"github.com/kernel/hypeman/lib/volumes"
	"golang.org/x/sys/unix"
)

var (
	ErrImportSourceCanceled = errors.New("standby export canceled or interrupted")
	ErrImportSource         = errors.New("standby export unavailable")
	ErrImportDependency     = errors.New("missing standby import dependency")
	ErrImportDisk           = errors.New("insufficient disk for standby import")
)

type StandbyImportRequest struct {
	ID, ImportID, SourceURL, SourceBearerToken string
	AllocateNetwork                            bool
}

type StandbyImportResult struct {
	Instance      *Instance
	Created       bool
	TransferBytes int64
	Duration      time.Duration
}

type StandbyImporter interface {
	ImportStandby(context.Context, StandbyImportRequest) (*StandbyImportResult, error)
}

func importStagingDir(p *paths.Paths) string { return filepath.Join(p.DataDir(), "import-staging") }

// CleanStandbyImportStaging runs at daemon startup before accepting imports.
func CleanStandbyImportStaging(ctx context.Context, p *paths.Paths, vm volumes.Manager) error {
	dir := importStagingDir(p)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		// The metadata is written before making the first durable volume attachment.
		stage := filepath.Join(dir, entry.Name())
		if entry.IsDir() {
			data, err := os.ReadFile(filepath.Join(stage, standbyarchive.MetadataPath))
			if err == nil {
				var meta StoredMetadata
				if json.Unmarshal(data, &meta) == nil && paths.ValidatePathComponent(meta.Id) == nil {
					if _, err := os.Stat(p.InstanceDir(meta.Id)); errors.Is(err, os.ErrNotExist) {
						if err := releaseImportVolumes(ctx, vm, meta.Id, meta.Volumes); err != nil {
							return err
						}
					}
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if err := os.RemoveAll(stage); err != nil {
			return err
		}
	}
	return nil
}

func (m *manager) ImportStandby(ctx context.Context, req StandbyImportRequest) (*StandbyImportResult, error) {
	if validateInstanceName(req.ID) != nil || req.ImportID == "" || len(req.ImportID) > 128 {
		return nil, fmt.Errorf("%w: valid id and import_id are required", ErrInvalidRequest)
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	lock := m.getInstanceLock(req.ID)
	if !lock.TryLock() {
		return nil, fmt.Errorf("%w: instance has an operation in progress", ErrAlreadyExists)
	}
	defer lock.Unlock()
	if inst, err := m.currentInstanceWithoutHydration(ctx, req.ID); err == nil {
		if inst.State == StateStandby && inst.ImportID == req.ImportID {
			return &StandbyImportResult{Instance: inst, Duration: time.Since(start)}, nil
		}
		return nil, ErrAlreadyExists
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if _, err := os.Lstat(m.paths.InstanceDir(req.ID)); err == nil {
		return nil, ErrAlreadyExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	resp, err := m.pullStandbyExport(ctx, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	wire := &byteCounter{Reader: resp.Body}
	archive, err := standbyarchive.Open(wire)
	if err != nil {
		return nil, importStreamError(resp, err)
	}
	defer archive.Close()
	data, err := archive.Metadata()
	if err != nil {
		return nil, importStreamError(resp, err)
	}
	var meta metadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, fmt.Errorf("%w: invalid source metadata", ErrNotSupported)
	}
	cfg, err := m.preflightStandbyImport(ctx, req, archive.Manifest, &meta.StoredMetadata)
	if err != nil {
		return nil, err
	}

	staging := importStagingDir(m.paths)
	if err := os.MkdirAll(staging, 0700); err != nil {
		return nil, err
	}
	stage, err := os.MkdirTemp(staging, req.ID+"-")
	if err != nil {
		return nil, err
	}
	keepStage := false
	defer func() {
		if !keepStage {
			_ = os.RemoveAll(stage)
		}
	}()
	if err := archive.Extract(ctx, stage); err != nil {
		return nil, importStreamError(resp, err)
	}
	if resp.Trailer.Get(standbyarchive.StatusTrailer) != "complete" {
		return nil, importStreamError(resp, io.ErrUnexpectedEOF)
	}

	stored := &meta.StoredMetadata
	stored.DataDir = m.paths.InstanceDir(req.ID)
	stored.SocketPath = m.paths.InstanceSocket(req.ID, hypervisor.SocketNameForType(hypervisor.TypeFirecracker))
	stored.VsockSocket = cfg.VsockSocket
	stored.HypervisorProcessIdentity.Clear()
	stored.PendingStandbyCompression = nil
	stored.ImportID = req.ImportID
	stored.IP, stored.MAC = "", ""
	stored.PendingNetworkReconfigure = stored.NetworkEnabled
	if err := firecracker.RebaseStandbyImport(stage, archive.Manifest.SourceDataDir, filepath.Clean(m.paths.DataDir()), archive.Manifest.Jailed, cfg); err != nil {
		return nil, fmt.Errorf("%w: rebase Firecracker state: %v", ErrNotSupported, err)
	}
	if archive.Manifest.Jailed {
		// The jailer hard-links read-only inputs without changing their ownership.
		if err := os.Chmod(filepath.Join(stage, standbyarchive.ConfigDiskPath), 0644); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(filepath.Join(stage, "logs"), 0755); err != nil {
		return nil, err
	}

	m.forkMetadataMu.Lock()
	defer m.forkMetadataMu.Unlock()
	if err := m.ensureInstanceNameAvailableForSnapshotFork(ctx, stored.Name, stored.NetworkEnabled); err != nil {
		return nil, err
	}
	if stored.NetworkEnabled {
		identity, release, err := m.networkManager.ReserveIdentity(ctx, network.AllocateRequest{InstanceID: req.ID, InstanceName: stored.Name})
		if errors.Is(err, network.ErrNameExists) {
			return nil, ErrAlreadyExists
		}
		if err != nil {
			return nil, fmt.Errorf("reserve target network identity: %w", err)
		}
		defer release()
		stored.IP, stored.MAC = identity.IP, identity.MAC
	}
	if err := os.MkdirAll(m.paths.GuestsDir(), 0755); err != nil {
		return nil, err
	}
	data, err = json.Marshal(&meta)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(stage, standbyarchive.MetadataPath), data, 0600); err != nil {
		return nil, err
	}
	var attached []VolumeAttachment
	published := false
	defer func() {
		if !published {
			if err := releaseImportVolumes(context.WithoutCancel(ctx), m.volumeManager, req.ID, attached); err != nil {
				keepStage = true
				logger.FromContext(ctx).ErrorContext(ctx, "release standby import volumes", "instance_id", req.ID, "error", err)
			}
		}
	}()
	for _, vol := range stored.Volumes {
		if err := m.volumeManager.AttachVolume(ctx, vol.VolumeID, volumes.AttachVolumeRequest{InstanceID: req.ID, MountPath: vol.MountPath, Readonly: true}); err != nil {
			return nil, fmt.Errorf("%w: attach target volume %s: %v", ErrImportDependency, vol.VolumeID, err)
		}
		attached = append(attached, vol)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.Rename(stage, stored.DataDir); err != nil {
		return nil, fmt.Errorf("publish standby instance: %w", err)
	}
	published = true
	m.syncAdmissionAllocation(&meta)
	inst := m.toInstanceWithoutHydration(ctx, &meta)
	m.notifyLifecycleEvent(ctx, LifecycleEventStandby, &inst)
	return &StandbyImportResult{Instance: &inst, Created: true, TransferBytes: wire.bytes, Duration: time.Since(start)}, nil
}

var standbyPullClient = func() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}()

func (m *manager) pullStandbyExport(ctx context.Context, req StandbyImportRequest) (*http.Response, error) {
	u, err := url.Parse(req.SourceURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.EscapedPath() != "/instances/"+req.ID+"/export" || req.SourceBearerToken == "" {
		return nil, fmt.Errorf("%w: source_url must be an HTTPS export URL for id, with a bearer token", ErrInvalidRequest)
	}
	if !slices.Contains(m.standbyImportSources, "https://"+u.Host) {
		return nil, fmt.Errorf("%w: source origin is not a trusted standby peer", ErrInvalidRequest)
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, ErrInvalidRequest
	}
	r.Header.Set("Accept", standbyarchive.MediaType)
	r.Header.Set("Authorization", "Bearer "+req.SourceBearerToken)
	resp, err := standbyPullClient.Do(r)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, ErrImportSourceCanceled
		}
		return nil, ErrImportSource
	}
	if resp.StatusCode == http.StatusOK && resp.Header.Get("Content-Type") == standbyarchive.MediaType {
		return resp, nil
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusConflict || resp.StatusCode == 499 {
		return nil, ErrImportSourceCanceled
	}
	return nil, fmt.Errorf("%w: unexpected source response (%d)", ErrImportSource, resp.StatusCode)
}

func importStreamError(resp *http.Response, err error) error {
	switch resp.Trailer.Get(standbyarchive.StatusTrailer) {
	case "failed":
		return ErrImportSource
	case "canceled":
		return ErrImportSourceCanceled
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return ErrImportSourceCanceled
	}
	if errors.Is(err, standbyarchive.ErrInvalidArchive) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, unix.ENOSPC) {
		return err
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return err
	}
	// The HTTP stream can end with a reset instead of EOF (e.g. an HTTP/2
	// stream whose blocked writer was interrupted by the wake).
	return fmt.Errorf("%w: %v", ErrImportSourceCanceled, err)
}

type byteCounter struct {
	io.Reader
	bytes int64
}

func (r *byteCounter) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	r.bytes += int64(n)
	return n, err
}

func releaseImportVolumes(ctx context.Context, m volumes.Manager, id string, vols []VolumeAttachment) error {
	var err error
	for _, v := range vols {
		vol, e := m.GetVolume(ctx, v.VolumeID)
		if errors.Is(e, volumes.ErrNotFound) {
			continue
		}
		if e == nil && slices.ContainsFunc(vol.Attachments, func(a volumes.Attachment) bool { return a.InstanceID == id }) {
			e = m.DetachVolume(ctx, v.VolumeID, id)
		}
		err = errors.Join(err, e)
	}
	return err
}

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
		stored.MacOS != nil || stored.StoppedAt == nil || len(stored.Devices) != 0 || stored.GPUProfile != "" {
		return cfg, fmt.Errorf("%w: inconsistent Firecracker standby metadata", ErrNotSupported)
	}
	if err := m.ensureInstanceNameAvailableForSnapshotFork(ctx, stored.Name, stored.NetworkEnabled); err != nil {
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
	if err := validateForkVolumeSafety(stored.Volumes); err != nil {
		return cfg, err
	}
	for _, vol := range stored.Volumes {
		if vol.Overlay {
			return cfg, fmt.Errorf("%w: standby import does not transfer writable volume overlays", ErrNotSupported)
		}
		v, err := m.volumeManager.GetVolume(ctx, vol.VolumeID)
		if err != nil {
			return cfg, fmt.Errorf("%w: target volume %s not available", ErrImportDependency, vol.VolumeID)
		}
		for _, att := range v.Attachments {
			if !att.Readonly || att.InstanceID == req.ID {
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
	if errors.Is(err, images.ErrNotFound) {
		img, err = m.imageManager.CreateImage(ctx, images.CreateImageRequest{Name: a.ResolvedImage, Platform: a.Platform})
	}
	if err == nil {
		if img.Status != images.StatusReady {
			err = m.imageManager.WaitForReady(ctx, a.ResolvedImage)
			if err == nil {
				img, err = m.imageManager.GetImage(ctx, a.ResolvedImage)
			}
		}
		if err == nil {
			err = validateResolvedImagePlatform(img, a.Platform)
		}
	}
	if err != nil {
		return cfg, fmt.Errorf("%w: resolve source image: %w", ErrImportDependency, err)
	}
	inst := &Instance{StoredMetadata: *stored}
	inst.VsockSocket = m.paths.InstanceSocket(req.ID, hypervisor.VsockSocketNameForType(hypervisor.TypeFirecracker))
	cfg, err = m.buildHypervisorConfig(ctx, inst, img, nil)
	if err != nil {
		return cfg, fmt.Errorf("%w: %v", ErrImportDependency, err)
	}
	for _, path := range []string{cfg.KernelPath, cfg.InitrdPath, cfg.Disks[0].Path} {
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			return cfg, fmt.Errorf("%w: target kernel, initrd or root disk unavailable", ErrImportDependency)
		}
	}
	for _, disk := range cfg.Disks[3:] {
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
