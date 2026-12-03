package instances

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/kernel/hypeman/lib/autostandby"
	"github.com/kernel/hypeman/lib/healthcheck"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/images"
	"github.com/kernel/hypeman/lib/paths"
)

const (
	deleteInstanceDataMaxRetries     = 5
	deleteInstanceDataInitialBackoff = 10 * time.Millisecond
	deleteInstanceDataMaxBackoff     = 100 * time.Millisecond
)

// Filesystem structure:
// {dataDir}/guests/{instance-id}/
//   metadata.json      # Instance metadata
//   overlay.raw        # Configurable sparse overlay disk (default 10GB)
//   boot.asif          # macOS guests: writable ASIF overlay, instead of overlay.raw
//   disk.{n}.asif      # macOS guests: read-only ASIF layers below boot.asif, base first
//   config.ext4        # Read-only config disk (generated)
//   ch.sock            # Hypervisor API socket (abbreviated name for SUN_LEN limit)
//   logs/
//     app.log          # Guest application log (serial console output)
//     vmm.log          # Hypervisor log (stdout+stderr combined)
//     hypeman.log      # Hypeman operations log (actions taken on this instance)
//   snapshots/
//     snapshot-latest/ # Snapshot directory
//       config.json
//       memory-ranges

// metadata wraps StoredMetadata for JSON serialization
type metadata struct {
	StoredMetadata
	AutoStandbyRuntime *autostandby.Runtime `json:"auto_standby_runtime,omitempty"`
	HealthCheckRuntime *healthcheck.Runtime `json:"health_check_runtime,omitempty"`
}

// ensureDirectories creates the instance directory structure
func (m *manager) ensureDirectories(id string) error {
	dirs := []string{
		m.paths.InstanceDir(id),
		m.paths.InstanceLogs(id),
		m.paths.InstanceSnapshots(id),
	}

	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("create directory %s: %w", dir, err)
		}
	}

	return nil
}

var errMetadataIDMismatch = errors.New("instance metadata ID mismatch")

// loadMetadata loads instance metadata from disk
func (m *manager) loadMetadata(id string) (*metadata, error) {
	return m.loadMetadataTimed(id, nil)
}

// loadMetadataTimed is loadMetadata for scans: it adds the time spent in each
// step to timings.
func (m *manager) loadMetadataTimed(id string, timings *metadataScanTimings) (*metadata, error) {
	start := time.Now()
	defer hypervisor.LockSnapshotSourceAliasReaders()()
	timings.lap(metadataScanStepAliasLockWait, id, start)
	return m.readMetadataWhileCanonical(id, timings)
}

// Caller holds the snapshot source alias read lock.
func (m *manager) readMetadataWhileCanonical(id string, timings *metadataScanTimings) (*metadata, error) {
	if err := paths.ValidatePathComponent(id); err != nil {
		return nil, ErrNotFound
	}
	start := time.Now()
	metaPath := m.paths.InstanceMetadata(id)

	data, err := os.ReadFile(metaPath)
	start = timings.lap(metadataScanStepRead, id, start)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("read metadata: %w", err)
	}

	var meta metadata
	err = json.Unmarshal(data, &meta)
	timings.lap(metadataScanStepDecode, id, start)
	if err != nil {
		return nil, fmt.Errorf("unmarshal metadata: %w", err)
	}

	// A parked fork source, the link left at its path, and a fork copy cut
	// short by an older binary all hold another guest's metadata.
	if meta.Id != id {
		if err := paths.ValidatePathComponent(meta.Id); err != nil {
			return nil, fmt.Errorf("invalid instance ID %q in %s: %w", meta.Id, metaPath, err)
		}
		return nil, fmt.Errorf("%w: directory %q contains metadata for %q", errMetadataIDMismatch, id, meta.Id)
	}
	return &meta, nil
}

// saveMetadata saves instance metadata to disk
func (m *manager) saveMetadata(meta *metadata) error {
	return m.writeMetadata(meta, false)
}

// saveMetadataDurably is saveMetadata for a write that a host crash must not
// undo once it has returned: it syncs the file and its directory.
func (m *manager) saveMetadataDurably(meta *metadata) error {
	return m.writeMetadata(meta, true)
}

func (m *manager) writeMetadata(meta *metadata, durable bool) error {
	if err := m.writeMetadataFile(meta, durable); err != nil {
		return err
	}
	m.syncAdmissionAllocation(meta)
	return nil
}

func (m *manager) writeMetadataFile(meta *metadata, durable bool) error {
	if err := paths.ValidatePathComponent(meta.Id); err != nil {
		return err
	}
	unlockAliasReaders := hypervisor.LockSnapshotSourceAliasReaders()
	defer unlockAliasReaders()

	metaPath := m.paths.InstanceMetadata(meta.Id)

	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal metadata: %w", err)
	}

	tmp, err := os.CreateTemp(filepath.Dir(metaPath), ".metadata-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary metadata: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temporary metadata: %w", err)
	}
	if err := tmp.Chmod(0644); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod temporary metadata: %w", err)
	}
	if durable {
		if err := tmp.Sync(); err != nil {
			tmp.Close()
			return fmt.Errorf("sync temporary metadata: %w", err)
		}
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary metadata: %w", err)
	}

	rename := m.renameMetadataFn
	if rename == nil {
		rename = os.Rename
	}
	if err := rename(tmpPath, metaPath); err != nil {
		return fmt.Errorf("rename metadata: %w", err)
	}

	if durable {
		// The rename lasts only once the directory is synced too.
		sync := m.syncMetadataDirFn
		if sync == nil {
			sync = syncDir
		}
		if err := sync(filepath.Dir(metaPath)); err != nil {
			return fmt.Errorf("sync instance directory: %w", err)
		}
	}

	return nil
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// createOverlayDisk creates a sparse overlay disk for the instance
func (m *manager) createOverlayDisk(id string, sizeBytes int64) error {
	overlayPath := m.paths.InstanceOverlay(id)
	return images.CreateEmptyExt4Disk(overlayPath, sizeBytes)
}

// createVolumeOverlayDisk creates a sparse overlay disk for a volume attachment.
// Cleanup note: If instance creation fails after this point, the overlay disk is
// cleaned up automatically by deleteInstanceData() which removes the entire instance
// directory (including vol-overlays/) via the cleanup stack in createInstance().
func (m *manager) createVolumeOverlayDisk(instanceID, volumeID string, sizeBytes int64) error {
	// Ensure vol-overlays directory exists
	overlaysDir := m.paths.InstanceVolumeOverlaysDir(instanceID)
	if err := os.MkdirAll(overlaysDir, 0755); err != nil {
		return fmt.Errorf("create vol-overlays directory: %w", err)
	}

	overlayPath := m.paths.InstanceVolumeOverlay(instanceID, volumeID)
	return images.CreateEmptyExt4Disk(overlayPath, sizeBytes)
}

// deleteInstanceData removes all instance data from disk
func (m *manager) deleteInstanceData(id string) error {
	if err := paths.ValidatePathComponent(id); err != nil {
		return ErrNotFound
	}
	instDir := m.paths.InstanceDir(id)

	if err := removeAllWithRetry(instDir, os.RemoveAll, time.Sleep); err != nil {
		return fmt.Errorf("remove instance directory: %w", err)
	}

	m.deleteAdmissionAllocation(id)

	return nil
}

func removeAllWithRetry(path string, removeAll func(string) error, sleep func(time.Duration)) error {
	backoff := deleteInstanceDataInitialBackoff

	for attempt := 0; ; attempt++ {
		err := removeAll(path)
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.ENOTEMPTY) || attempt >= deleteInstanceDataMaxRetries {
			return err
		}

		sleep(backoff)
		backoff *= 2
		if backoff > deleteInstanceDataMaxBackoff {
			backoff = deleteInstanceDataMaxBackoff
		}
	}
}

func (m *manager) listMetadataFiles() ([]string, error) {
	files, _, err := m.walkMetadataFiles(nil)
	return files, err
}

// listMetadataFilesStrict fails on any stat error other than absence, so
// fail-closed callers treat an unreadable instance as an error instead of
// silently missing it.
func (m *manager) listMetadataFilesStrict() ([]string, error) {
	files, statErrs, err := m.walkCanonicalMetadataFiles(nil)
	if err != nil {
		return nil, err
	}
	if len(statErrs) > 0 {
		return nil, errors.Join(statErrs...)
	}
	return files, nil
}

// A directory temporarily parked by a restore is still a real instance. A
// resource inventory must not miss it between ReadDir and the metadata reads.
func (m *manager) walkCanonicalMetadataFiles(timings *metadataScanTimings) ([]string, []error, error) {
	start := time.Now()
	defer hypervisor.LockSnapshotSourceAliasReaders()()
	timings.lap(metadataScanStepAliasLockWait, "", start)
	return m.walkMetadataFiles(timings)
}

// walkMetadataFiles omits absent records, but includes uncertain paths so a
// listing can report their guests as Unknown and preserve their TAPs.
// It adds the time spent listing and stat'ing to timings.
func (m *manager) walkMetadataFiles(timings *metadataScanTimings) ([]string, []error, error) {
	guestsDir := m.paths.GuestsDir()

	start := time.Now()
	// Ensure guests directory exists
	if err := os.MkdirAll(guestsDir, 0755); err != nil {
		return nil, nil, fmt.Errorf("create guests directory: %w", err)
	}

	entries, err := os.ReadDir(guestsDir)
	start = timings.lap(metadataScanStepListDir, "", start)
	if err != nil {
		return nil, nil, fmt.Errorf("read guests directory: %w", err)
	}

	var metaFiles []string
	var statErrs []error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		metaPath := filepath.Join(guestsDir, entry.Name(), "metadata.json")
		_, err := os.Stat(metaPath)
		start = timings.lap(metadataScanStepStat, entry.Name(), start)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			statErrs = append(statErrs, fmt.Errorf("stat metadata for instance %s: %w", entry.Name(), err))
		}
		metaFiles = append(metaFiles, metaPath)
	}

	return metaFiles, statErrs, nil
}
