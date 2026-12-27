package instances

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/kernel/hypeman/lib/network"
)

type instanceIdentity struct {
	name string
	ip   string
	mac  string
}

// identityIndex contains only committed metadata. Network reservations that
// have not reached disk yet are still owned by the network manager.
type identityIndex struct {
	mu    sync.RWMutex
	byID  map[string]instanceIdentity
	names map[string]int // Older hosts can already have duplicates.
}

// Build before background writers start. Never enable a partial index: a
// missing identity could make an occupied name or address look available.
func (m *manager) initIdentityIndex() error {
	files, err := m.listMetadataFilesStrict()
	if err != nil {
		return err
	}
	index := &identityIndex{
		byID:  make(map[string]instanceIdentity, len(files)),
		names: make(map[string]int, len(files)),
	}
	for _, file := range files {
		id := filepath.Base(filepath.Dir(file))
		meta, err := m.loadMetadata(id)
		if err != nil {
			return fmt.Errorf("load identity for %s: %w", id, err)
		}
		if meta.Id != id {
			return fmt.Errorf("metadata ID mismatch for %s", id)
		}
		index.store(&meta.StoredMetadata)
	}
	m.identities = index
	if n, ok := m.networkManager.(network.IdentityManager); ok {
		n.SetIdentitySource(index)
	}
	return nil
}

func (i *identityIndex) store(stored *StoredMetadata) {
	if i == nil {
		return
	}
	next := instanceIdentity{name: stored.Name}
	if stored.NetworkEnabled && stored.IP != "" && stored.MAC != "" {
		next.ip, next.mac = stored.IP, stored.MAC
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if old, ok := i.byID[stored.Id]; ok && old == next {
		return
	}
	i.removeLocked(stored.Id)
	i.byID[stored.Id] = next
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

func (i *identityIndex) removeLocked(id string) {
	if old, ok := i.byID[id]; ok {
		delete(i.byID, id)
		i.names[old.name]--
		if i.names[old.name] == 0 {
			delete(i.names, old.name)
		}
	}
}

func (i *identityIndex) hasName(name string) bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.names[name] > 0
}

func (i *identityIndex) NetworkNameExists(name, excludeID string) bool {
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
	n, ok := m.networkManager.(network.IdentityManager)
	if !ok {
		return nil, fmt.Errorf("%w: network manager cannot reserve snapshot addresses", ErrNotSupported)
	}
	release, err := n.ReserveSnapshotIdentity(ctx, network.Allocation{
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
