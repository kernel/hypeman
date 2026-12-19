package registrytoken

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"slices"
	"strings"
	"sync"
	"time"
)

const grantPrefix = "hmg_"

// IsGrant identifies the reserved credential format, including invalid grants.
func IsGrant(token string) bool { return strings.HasPrefix(token, grantPrefix) }

type Grant struct {
	BuildID    string
	RepoAccess []RepoPermission
	ExpiresAt  time.Time
}

// GrantStore is shared only by the registry and the builds running in this process.
type GrantStore struct {
	mu     sync.Mutex
	grants map[[sha256.Size]byte]Grant
}

func NewGrantStore() *GrantStore {
	return &GrantStore{grants: make(map[[sha256.Size]byte]Grant)}
}

func (s *GrantStore) Issue(buildID string, access []RepoPermission, ttl time.Duration) string {
	var random [32]byte
	rand.Read(random[:])
	token := grantPrefix + base64.RawURLEncoding.EncodeToString(random[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	s.grants[sha256.Sum256([]byte(token))] = Grant{BuildID: buildID, RepoAccess: slices.Clone(access), ExpiresAt: time.Now().Add(ttl)}
	return token
}

func (s *GrantStore) Lookup(token string) (Grant, bool) {
	if s == nil || !IsGrant(token) {
		return Grant{}, false
	}
	key := sha256.Sum256([]byte(token))
	s.mu.Lock()
	defer s.mu.Unlock()
	grant, ok := s.grants[key]
	if !ok || !time.Now().Before(grant.ExpiresAt) {
		delete(s.grants, key)
		return Grant{}, false
	}
	grant.RepoAccess = slices.Clone(grant.RepoAccess)
	return grant, true
}

// RevokeBuild removes any outstanding mirror or builder grant, including on cancellation.
func (s *GrantStore) RevokeBuild(buildID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, grant := range s.grants {
		if grant.BuildID == buildID {
			delete(s.grants, key)
		}
	}
}
