package instances

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/logger"
	"github.com/kernel/hypeman/lib/network"
	"github.com/kernel/hypeman/lib/paths"
)

type instanceIdentity struct {
	name string
	ip   string
	mac  string
}

func newInstanceIdentity(name string, networkEnabled bool, ip, mac string) instanceIdentity {
	if !networkEnabled || ip == "" || mac == "" {
		return instanceIdentity{name: name}
	}
	return instanceIdentity{name: name, ip: ip, mac: mac}
}

// identityIndex contains only committed metadata. Network reservations that
// have not reached disk yet are still owned by the network manager.
type identityIndex struct {
	paths *paths.Paths
	mu    sync.RWMutex
	byID  map[string]instanceIdentity // Keyed by guest directory.
	names map[string]int              // Older hosts can already have duplicates.
	// Directories whose record was damaged or named another guest at startup,
	// with the ID it named. Every check rereads them until they are repaired.
	unsettled map[string]string
}

var errNoGuestDirectory = errors.New("guest directory does not exist")

// Build before background writers start.
func (m *manager) initIdentityIndex() error {
	entries, err := os.ReadDir(m.paths.GuestsDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read guests directory: %w", err)
	}
	index := &identityIndex{
		paths:     m.paths,
		byID:      make(map[string]instanceIdentity, len(entries)),
		names:     make(map[string]int, len(entries)),
		unsettled: make(map[string]string),
	}
	for _, entry := range entries {
		dir := entry.Name()
		identity, recordID, err := index.read(dir)
		switch {
		case errors.Is(err, errNoGuestDirectory), errors.Is(err, os.ErrNotExist):
			continue
		case err != nil:
			index.unsettled[dir] = ""
		default:
			index.putLocked(dir, identity, recordID)
		}
		if _, ok := index.unsettled[dir]; ok {
			logger.FromContext(context.Background()).WarnContext(context.Background(),
				"guest metadata is damaged or names another guest; rereading it on every name and address check",
				"instance_id", dir, "record_id", recordID, "error", err)
		}
	}
	m.identities = index
	if m.networkManager != nil {
		m.networkManager.SetIdentitySource(index)
	}
	return nil
}

// read returns what the record in a guest directory claims and the ID it names.
// The ID is empty if the rest of the record is damaged.
func (i *identityIndex) read(dir string) (instanceIdentity, string, error) {
	if err := paths.ValidatePathComponent(dir); err != nil {
		return instanceIdentity{}, "", errNoGuestDirectory
	}
	unlockAliasReaders := hypervisor.LockSnapshotSourceAliasReaders()
	defer unlockAliasReaders()

	info, err := os.Lstat(i.paths.InstanceDir(dir))
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()) {
		return instanceIdentity{}, "", errNoGuestDirectory
	}
	if err != nil {
		return instanceIdentity{}, "", err
	}
	data, err := os.ReadFile(i.paths.InstanceMetadata(dir))
	if err != nil {
		return instanceIdentity{}, "", err
	}
	var meta metadata
	if json.Unmarshal(data, &meta) == nil {
		return newInstanceIdentity(meta.Name, meta.NetworkEnabled, meta.IP, meta.MAC), meta.Id, nil
	}
	// The damage may be in a field that does not matter here.
	var partial struct {
		Name           string
		NetworkEnabled bool
		IP, MAC        string
	}
	if err := json.Unmarshal(data, &partial); err != nil {
		return instanceIdentity{}, "", err
	}
	return newInstanceIdentity(partial.Name, partial.NetworkEnabled, partial.IP, partial.MAC), "", nil
}

// recheck picks up repairs made to unsettled records since the last check.
func (i *identityIndex) recheck() {
	var checked []string
	for {
		dir, ok := i.nextUnsettled(checked)
		if !ok {
			return
		}
		checked = append(checked, dir)
		identity, recordID, err := i.read(dir)

		i.mu.Lock()
		if _, ok := i.unsettled[dir]; ok { // Not written or deleted since.
			switch {
			case err == nil:
				i.putLocked(dir, identity, recordID)
			case errors.Is(err, errNoGuestDirectory):
				i.removeLocked(dir)
			case errors.Is(err, os.ErrNotExist):
				i.dropLocked(dir) // Keep watching for a replacement.
			}
		}
		i.mu.Unlock()
	}
}

func (i *identityIndex) nextUnsettled(checked []string) (string, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	for dir := range i.unsettled {
		if !slices.Contains(checked, dir) {
			return dir, true
		}
	}
	return "", false
}

func (i *identityIndex) store(stored *StoredMetadata) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.putLocked(stored.Id, newInstanceIdentity(stored.Name, stored.NetworkEnabled, stored.IP, stored.MAC), stored.Id)
}

func (i *identityIndex) putLocked(dir string, next instanceIdentity, recordID string) {
	if recordID == dir {
		delete(i.unsettled, dir)
	} else {
		i.unsettled[dir] = recordID
	}
	if old, ok := i.byID[dir]; ok && old == next {
		return
	}
	i.dropLocked(dir)
	i.byID[dir] = next
	i.names[next.name]++
}

func (i *identityIndex) remove(id string) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.removeLocked(id)
}

func (i *identityIndex) removeLocked(dir string) {
	recordID := i.unsettled[dir]
	delete(i.unsettled, dir)
	i.dropLocked(dir)
	// The record may have been moved to the directory it names.
	if _, known := i.byID[recordID]; recordID != "" && !known {
		i.unsettled[recordID] = ""
	}
}

func (i *identityIndex) dropLocked(dir string) {
	if old, ok := i.byID[dir]; ok {
		delete(i.byID, dir)
		i.names[old.name]--
		if i.names[old.name] == 0 {
			delete(i.names, old.name)
		}
	}
}

func (i *identityIndex) hasName(name string) bool {
	i.recheck()
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.names[name] > 0
}

func (i *identityIndex) NetworkNameExists(name, excludeID string) bool {
	i.recheck()
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.names[name] == 0 {
		return false
	}
	for id, identity := range i.byID {
		if id != excludeID && identity.name == name && identity.ip != "" {
			return true
		}
	}
	return false
}

func (i *identityIndex) NetworkIdentities() []network.Allocation {
	i.recheck()
	i.mu.RLock()
	defer i.mu.RUnlock()
	result := make([]network.Allocation, 0, len(i.byID))
	for id, identity := range i.byID {
		if identity.ip != "" {
			result = append(result, network.Allocation{InstanceID: id, InstanceName: identity.name, IP: identity.ip, MAC: identity.mac})
		}
	}
	return result
}

// Reserve before replacing any files. In particular, a concurrent import
// must not be assigned the checkpoint's address while the index still lists
// this instance at its previous address.
func (m *manager) reserveSnapshotIdentity(ctx context.Context, target *StoredMetadata) (func(), error) {
	release, err := m.networkManager.ReserveSnapshotIdentity(ctx, network.Allocation{
		InstanceID: target.Id, InstanceName: target.Name, IP: target.IP, MAC: target.MAC,
	})
	if errors.Is(err, network.ErrIdentityInUse) {
		return nil, fmt.Errorf("%w: %w", ErrInvalidState, err)
	}
	if err != nil {
		return nil, fmt.Errorf("reserve snapshot identity: %w", err)
	}
	return release, nil
}

// A failed restore can already have replaced the guest. Reconcile with the
// on-disk identity before freeing either address. If the result is unknown,
// retain the reservation rather than hand out a possibly occupied address.
func (m *manager) finishSnapshotIdentity(id string, release func(), restoreErr error) error {
	if restoreErr != nil {
		meta, err := m.loadMetadata(id)
		switch {
		case errors.Is(err, ErrNotFound):
			m.identities.remove(id)
		case err != nil:
			return errors.Join(restoreErr, fmt.Errorf("retaining snapshot address: %w", err))
		case meta.Id != id:
			return fmt.Errorf("%w; retaining snapshot address after metadata ID mismatch", restoreErr)
		default:
			m.identities.store(&meta.StoredMetadata)
		}
	}
	release()
	return restoreErr
}
