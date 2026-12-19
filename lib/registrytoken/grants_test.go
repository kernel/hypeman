package registrytoken

import (
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGrantsIsolateConcurrentBuilds(t *testing.T) {
	store := NewGrantStore()
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			id := fmt.Sprintf("job-%d", i)
			repo := "builds/" + id
			access := []RepoPermission{{Repo: repo, Scope: "push"}}
			token := store.Issue(id, access, time.Hour)
			access[0].Repo = "other"
			grant, ok := store.Lookup(token)
			assert.True(t, ok)
			assert.Equal(t, id, grant.BuildID)
			assert.Equal(t, []RepoPermission{{Repo: repo, Scope: "push"}}, grant.RepoAccess)
			store.RevokeBuild(id)
			_, ok = store.Lookup(token)
			assert.False(t, ok)
		})
	}
	wg.Wait()
	require.Empty(t, store.grants)
}

func TestOpaqueGrant(t *testing.T) {
	store := NewGrantStore()
	token := store.Issue("job", []RepoPermission{{Repo: "builds/job", Scope: "push"}}, time.Hour)
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, grantPrefix))
	require.NoError(t, err)
	require.Len(t, raw, 32)
	_, err = NewGenerator("synthetic-key").ValidateToken(token)
	require.ErrorContains(t, err, "not a JWT")
}
