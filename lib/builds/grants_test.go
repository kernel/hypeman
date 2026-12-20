package builds

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	gcr "github.com/google/go-containerregistry/pkg/registry"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/images"
	"github.com/kernel/hypeman/lib/instances"
	"github.com/kernel/hypeman/lib/jwtauth"
	"github.com/kernel/hypeman/lib/middleware"
	"github.com/kernel/hypeman/lib/registry"
	"github.com/kernel/hypeman/lib/registrytoken"
	"github.com/kernel/hypeman/lib/volumes"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
)

func TestQueuedBuildHasNoRegistryToken(t *testing.T) {
	m, dir := setupQueuedTestManager(t)
	defer os.RemoveAll(dir)
	b, err := m.CreateBuild(t.Context(), CreateBuildRequest{Dockerfile: "FROM scratch"}, []byte("source"))
	require.NoError(t, err)
	config, err := readBuildConfig(m.paths, b.ID)
	require.NoError(t, err)
	require.True(t, config.RegistryToken == "", "queued config already has a registry credential")
}

func TestRecoveryCleansUpBeforeQueueing(t *testing.T) {
	testRecoveryCleanup(t, 0, nil)
}

func TestRecoveryFinishesCleanupAfterLateDelete(t *testing.T) {
	for _, result := range []error{nil, instances.ErrNotFound} {
		synctest.Test(t, func(t *testing.T) {
			testRecoveryCleanup(t, recoveryCleanupTimeout+time.Second, result)
		})
	}
}

func testRecoveryCleanup(t *testing.T, delay time.Duration, result error) {
	t.Helper()
	m, vm, vols, dir := setupTestManager(t)
	defer os.RemoveAll(dir)
	m.queue = NewBuildQueue(1)
	m.queue.active["occupied"] = true
	prepareBuildOnDisk(t, m, "job", CreateBuildRequest{Dockerfile: "FROM scratch"})
	meta, err := readMetadata(m.paths, "job")
	require.NoError(t, err)
	old := "previous"
	meta.Status, meta.BuilderInstance = StatusBuilding, &old
	require.NoError(t, writeMetadata(m.paths, meta))
	for _, id := range []string{"build-source-job", "build-config-job"} {
		vols.volumes[id] = &volumes.Volume{Id: id}
	}
	vm.deleteFunc = func(_ context.Context, id string) error {
		require.Equal(t, old, id)
		require.Len(t, vols.volumes, 2)
		time.Sleep(delay)
		return result
	}
	m.RecoverPendingBuilds()
	require.Equal(t, 1, vm.deleteCallCount)
	require.Empty(t, vols.volumes)
	require.Equal(t, 1, m.queue.PendingCount())
	b, err := m.GetBuild(t.Context(), "job")
	require.NoError(t, err)
	require.Nil(t, b.BuilderInstanceID)
	require.Equal(t, StatusQueued, b.Status)
	require.NoError(t, m.CancelBuild(context.Background(), "job"))
}

func TestRecoveryAllowsSubmissionAndCancellationDuringDelete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, vm, vols, dir := setupTestManager(t)
		defer os.RemoveAll(dir)
		m.queue = NewBuildQueue(1)
		m.queue.active["occupied"] = true
		old := "previous"
		require.NoError(t, writeMetadata(m.paths, &buildMetadata{
			ID: "job", Status: StatusBuilding, BuilderInstance: &old, Request: &CreateBuildRequest{},
		}))
		require.NoError(t, writeMetadata(m.paths, &buildMetadata{
			ID: "waiting", Status: StatusQueued, Request: &CreateBuildRequest{}, CreatedAt: time.Now(),
		}))
		for _, id := range []string{"build-source-job", "build-config-job"} {
			vols.volumes[id] = &volumes.Volume{Id: id}
		}
		deleting := make(chan struct{})
		resume := make(chan struct{})
		vm.deleteFunc = func(ctx context.Context, id string) error {
			close(deleting)
			select {
			case <-resume:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		go m.RecoverPendingBuilds()
		<-deleting
		b, err := m.CreateBuild(t.Context(), CreateBuildRequest{Dockerfile: "FROM scratch"}, []byte("source"))
		require.NoError(t, err)
		require.NoError(t, m.CancelBuild(t.Context(), b.ID))
		require.NoError(t, m.CancelBuild(t.Context(), "job"))
		require.NoError(t, m.CancelBuild(t.Context(), "waiting"))
		close(resume)
		synctest.Wait()
		require.Equal(t, 1, vm.deleteCallCount)
		require.Empty(t, vols.volumes)
		require.Zero(t, m.queue.PendingCount())
		for _, id := range []string{"job", "waiting", b.ID} {
			got, err := m.GetBuild(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, StatusCancelled, got.Status)
		}
	})
}

func TestRecoveryDeleteTimeoutContinuesWithNextBuild(t *testing.T) {
	for _, stalled := range []string{"builder", "build-source-job", "build-config-job"} {
		t.Run(stalled, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, vm, vols, dir := setupTestManager(t)
				defer os.RemoveAll(dir)
				m.queue = NewBuildQueue(1)
				m.queue.active["occupied"] = true
				old := "builder"
				require.NoError(t, writeMetadata(m.paths, &buildMetadata{
					ID: "job", Status: StatusPushing, BuilderInstance: &old, Request: &CreateBuildRequest{},
				}))
				prepareBuildOnDisk(t, m, "next", CreateBuildRequest{})
				remove := func(ctx context.Context, id string) error {
					deadline, ok := ctx.Deadline()
					require.True(t, ok)
					require.Equal(t, 2*time.Minute, time.Until(deadline))
					if id == stalled {
						<-ctx.Done()
						return ctx.Err()
					}
					time.Sleep(time.Second)
					return nil
				}
				vm.deleteFunc, vols.deleteFunc = remove, remove
				m.RecoverPendingBuilds()
				b, err := m.GetBuild(t.Context(), "job")
				require.NoError(t, err)
				require.Equal(t, StatusFailed, b.Status)
				require.NotNil(t, b.Error)
				require.Contains(t, *b.Error, context.DeadlineExceeded.Error())
				require.NotNil(t, m.queue.GetPosition("next"))
				require.Equal(t, 1, m.queue.PendingCount())
			})
		})
	}
}

func TestRecoveryBeforeBuilderIDWasSaved(t *testing.T) {
	for _, name := range []string{"builder-job", "other"} {
		t.Run(name, func(t *testing.T) {
			m, vm, vols, dir := setupTestManager(t)
			defer os.RemoveAll(dir)
			vm.instances["holder"] = &instances.Instance{StoredMetadata: instances.StoredMetadata{Id: "holder", Name: name}}
			vols.volumes["build-source-job"] = &volumes.Volume{Attachments: []volumes.Attachment{{InstanceID: "holder", MountPath: "/src"}}}
			err := m.prepareRecovery(&buildMetadata{ID: "job", Status: StatusBuilding, Request: &CreateBuildRequest{}})
			if name == "other" {
				require.ErrorContains(t, err, "another instance")
				require.Zero(t, vm.deleteCallCount)
				require.Zero(t, vols.deleteCallCount)
				return
			}
			require.NoError(t, err)
			require.Empty(t, vm.instances)
			require.Empty(t, vols.volumes)
		})
	}
}

func TestBuilderGrantLifetime(t *testing.T) {
	for _, outcome := range []string{StatusReady, StatusCancelled, StatusFailed} {
		t.Run(outcome, func(t *testing.T) {
			m, vm, _, imgs, dir := setupTestManagerWithImageMgr(t)
			defer os.RemoveAll(dir)
			host, guest := net.Pipe()
			defer host.Close()
			defer guest.Close()
			vm.vsockDialerFunc = func(context.Context, string) (hypervisor.VsockDialer, error) { return credentialTestDialer{host}, nil }
			launched := make(chan struct{})
			resume := make(chan struct{})
			resumeLaunch := sync.OnceFunc(func() { close(resume) })
			defer resumeLaunch()
			vm.createFunc = func(ctx context.Context, req instances.CreateInstanceRequest) (*instances.Instance, error) {
				close(launched)
				<-resume
				if outcome == StatusFailed {
					return nil, errors.New("launch failed")
				}
				return &instances.Instance{StoredMetadata: instances.StoredMetadata{Id: "new-instance", Name: req.Name}}, nil
			}
			req := CreateBuildRequest{Dockerfile: "FROM scratch", CacheScope: "tenant", GlobalCacheKey: "runtime"}
			var id string
			if outcome == StatusReady {
				// The previous builder has already disappeared.
				id = "interrupted"
				prepareBuildOnDisk(t, m, id, req)
				meta, err := readMetadata(m.paths, id)
				require.NoError(t, err)
				old := "old-instance"
				meta.BuilderInstance = &old
				meta.Status = StatusBuilding
				require.NoError(t, writeMetadata(m.paths, meta))
				vm.deleteFunc = func(_ context.Context, instance string) error {
					if instance == old {
						return instances.ErrNotFound
					}
					return nil
				}
				m.RecoverPendingBuilds()
			} else {
				b, err := m.CreateBuild(t.Context(), req, []byte("source"))
				require.NoError(t, err)
				id = b.ID
			}
			select {
			case <-launched:
			case <-time.After(10 * time.Second):
				t.Fatal("builder not launched")
			}
			// Read the actual guest config, not the retained host copy.
			disk := m.paths.VolumeData("build-config-" + id)
			info, err := os.Stat(m.paths.VolumeDir("build-config-" + id))
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0700), info.Mode().Perm())
			data, err := exec.Command("debugfs", "-R", "cat /build.json", disk).Output()
			require.NoError(t, err)
			var config BuildConfig
			require.NoError(t, json.Unmarshal(data, &config))
			require.Equal(t, m.config.RegistryURL, config.RegistryURL)
			token := config.RegistryToken
			require.True(t, registrytoken.IsGrant(token) && !strings.Contains(token, "."))
			grant, ok := m.config.RegistryGrants.Lookup(token)
			require.True(t, ok)
			require.Equal(t, id, grant.BuildID)
			require.Equal(t, []RepoPermission{
				{Repo: "builds/" + id, Scope: "push"},
				{Repo: "cache/global/runtime", Scope: "pull"},
				{Repo: "cache/tenant", Scope: "push"},
			}, grant.RepoAccess)
			require.WithinDuration(t, time.Now().Add(30*time.Minute), grant.ExpiresAt, 10*time.Second)
			m.RecoverPendingBuilds() // A live job is not an interrupted job.
			_, ok = m.config.RegistryGrants.Lookup(token)
			require.True(t, ok)
			if outcome == StatusCancelled {
				require.NoError(t, m.CancelBuild(t.Context(), id))
				_, ok = m.config.RegistryGrants.Lookup(token)
				require.False(t, ok, "cancel must revoke even during launch")
			}
			resumeLaunch()
			if outcome == StatusReady {
				imgs.SetImageReady("builds/" + id)
				require.NoError(t, guest.SetDeadline(time.Now().Add(10*time.Second)))
				var ready VsockMessage
				require.NoError(t, json.NewDecoder(guest).Decode(&ready))
				require.Equal(t, "host_ready", ready.Type)
				require.NoError(t, json.NewEncoder(guest).Encode(VsockMessage{Type: "build_result", Result: &BuildResult{Success: true}}))
			}
			require.Eventually(t, func() bool { return !m.queue.IsActive(id) }, 5*time.Second, 10*time.Millisecond)
			b, err := m.GetBuild(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, outcome, b.Status)
			_, ok = m.config.RegistryGrants.Lookup(token)
			require.False(t, ok)
		})
	}
}

func TestBuildRepoAccess(t *testing.T) {
	m, _, _, dir := setupTestManager(t)
	defer os.RemoveAll(dir)
	req := CreateBuildRequest{
		Dockerfile: "FROM localhost:5000/team/base:1 AS base\nFROM alpine:3",
		CacheScope: "tenant", GlobalCacheKey: "runtime", IsAdminBuild: true, ImageName: "custom",
	}
	require.Equal(t, []RepoPermission{
		{Repo: "builds/job", Scope: "push"}, {Repo: "team/base", Scope: "pull"}, {Repo: "cache/global/runtime", Scope: "push"},
		{Repo: "localhost:5000/team/base", Scope: "pull"}, {Repo: "library/alpine", Scope: "pull"},
	}, m.buildRepoAccess("job", &req))
}

func TestRecoveryFailsClosed(t *testing.T) {
	for _, failure := range []string{"builder", "build-source-job", "build-config-job"} {
		t.Run(failure, func(t *testing.T) {
			m, vm, vols, dir := setupTestManager(t)
			defer os.RemoveAll(dir)
			prepareBuildOnDisk(t, m, "job", CreateBuildRequest{Dockerfile: "FROM scratch"})
			meta, err := readMetadata(m.paths, "job")
			require.NoError(t, err)
			old := "builder"
			meta.BuilderInstance = &old
			meta.Status = StatusPushing
			require.NoError(t, writeMetadata(m.paths, meta))
			fail := func(_ context.Context, id string) error {
				if id == failure {
					return errors.New("cleanup denied")
				}
				return nil
			}
			vm.deleteFunc = fail
			vols.deleteFunc = fail
			m.RecoverPendingBuilds()
			b, err := m.GetBuild(t.Context(), "job")
			require.NoError(t, err)
			require.Equal(t, StatusFailed, b.Status)
			require.NotNil(t, b.Error)
			require.Contains(t, *b.Error, "cleanup denied")
			require.Contains(t, *b.Error, failure)
			require.Zero(t, m.queue.QueueLength())
			require.Zero(t, vm.createCallCount)
		})
	}
}

func TestMirrorGrant(t *testing.T) {
	m, _, _, dir := setupTestManager(t)
	defer os.RemoveAll(dir)
	req := CreateBuildRequest{Dockerfile: "FROM alpine:3"}
	prepareBuildOnDisk(t, m, "job", req)
	verifier, err := jwtauth.NewVerifier("synthetic-signing-key", nil, noop.NewMeterProvider().Meter("test"))
	require.NoError(t, err)
	verifier = verifier.WithRegistryGrants(m.config.RegistryGrants)
	handler := middleware.JwtAuth(verifier, nil)(gcr.New())
	var token string
	m.mirrorImage = func(ctx context.Context, url string, req images.MirrorRequest, auth *authn.AuthConfig) (*images.MirrorResult, error) {
		require.Equal(t, "library/alpine:3", req.SourceImage)
		require.True(t, auth.Password != "")
		exchange := httptest.NewRequest("GET", "/v2/token?scope=repository:library/alpine:push", nil)
		exchange.SetBasicAuth(auth.Username, auth.Password)
		rr := httptest.NewRecorder()
		registry.NewTokenHandler(verifier, nil).ServeHTTP(rr, exchange)
		require.Equal(t, http.StatusOK, rr.Code)
		var response registry.TokenResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &response))
		token = response.Token
		push := httptest.NewRequest("PUT", "/v2/library/alpine/manifests/3", strings.NewReader(`{"schemaVersion":2}`))
		push.Header.Set("Authorization", "Bearer "+token)
		rr = httptest.NewRecorder()
		handler.ServeHTTP(rr, push)
		require.Equal(t, http.StatusCreated, rr.Code)
		return &images.MirrorResult{}, nil
	}
	require.NoError(t, m.mirrorBaseImagesForBuild(t.Context(), "job", req))
	require.True(t, registrytoken.IsGrant(token))
	_, ok := m.config.RegistryGrants.Lookup(token)
	require.False(t, ok)
}
