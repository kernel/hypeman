package builds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/images"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// retagImageManager allows the initial build image to be ready while the
// requested tag's import or readiness wait fails independently.
type retagImageManager struct {
	*mockImageManager
	importErr error
	waitErr   error
	waits     []string
	imports   []string
}

func (m *retagImageManager) ImportLocalImage(ctx context.Context, repo, tag, digest string) (*images.Image, error) {
	m.imports = append(m.imports, repo+":"+tag)
	if m.importErr != nil {
		return nil, m.importErr
	}
	return m.mockImageManager.ImportLocalImage(ctx, repo, tag, digest)
}

func (m *retagImageManager) WaitForReady(ctx context.Context, name string) error {
	m.waits = append(m.waits, name)
	if len(m.waits) == 2 && m.waitErr != nil {
		return m.waitErr
	}
	return m.mockImageManager.WaitForReady(ctx, name)
}

func TestRunBuildRetagReadiness(t *testing.T) {
	const id = "job"
	const digest = "sha256:1234"
	const requested = "barista-scenario"
	const tagged = "docker.io/library/barista-scenario:latest"
	waitErr := errors.New("get image: image not found")
	tests := []struct {
		name      string
		imageName string
		importErr error
		waitErr   error
		status    string
		imageRef  string
		waits     []string
		imports   []string
	}{
		{"named ready", requested, nil, nil, StatusReady, requested, []string{"builds/job", tagged}, []string{tagged}},
		{"named wait failed", requested, nil, waitErr, StatusFailed, "", []string{"builds/job", tagged}, []string{tagged}},
		{"unnamed ready", "", nil, nil, StatusReady, "builds/job", []string{"builds/job"}, nil},
		{"import fallback", requested, errors.New("import failed"), nil, StatusReady, "builds/job", []string{"builds/job"}, []string{tagged}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, vm, _, imgs, dir := setupTestManagerWithImageMgr(t)
			defer os.RemoveAll(dir)
			imgs.SetImageReady("builds/" + id)
			imageMgr := &retagImageManager{mockImageManager: imgs, importErr: tt.importErr, waitErr: tt.waitErr}
			m.imageManager = imageMgr

			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			defer provider.Shutdown(t.Context())
			metrics, err := NewMetrics(provider.Meter("test"))
			require.NoError(t, err)
			m.metrics = metrics

			req := CreateBuildRequest{Dockerfile: "FROM scratch", ImageName: tt.imageName}
			prepareBuildOnDisk(t, m, id, req)
			host, guest := net.Pipe()
			defer host.Close()
			defer guest.Close()
			require.NoError(t, guest.SetDeadline(time.Now().Add(15*time.Second)))
			vm.vsockDialerFunc = func(context.Context, string) (hypervisor.VsockDialer, error) {
				return credentialTestDialer{host}, nil
			}
			provenance := BuildProvenance{SourceHash: "source-hash", BuildkitVersion: "test-version"}
			agentErr := make(chan error, 1)
			go func() {
				var ready VsockMessage
				if err := json.NewDecoder(guest).Decode(&ready); err != nil {
					agentErr <- err
					return
				}
				if ready.Type != "host_ready" {
					agentErr <- fmt.Errorf("unexpected host message %s", ready.Type)
					return
				}
				agentErr <- json.NewEncoder(guest).Encode(VsockMessage{Type: "build_result", Result: &BuildResult{
					Success: true, ImageDigest: digest, Logs: "build succeeded", Provenance: provenance,
				}})
			}()

			policy := DefaultBuildPolicy()
			policy.TimeoutSeconds = 10
			m.runBuild(t.Context(), id, req, &policy)
			require.NoError(t, <-agentErr)

			b, err := m.GetBuild(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, tt.waits, imageMgr.waits)
			require.Equal(t, tt.imports, imageMgr.imports)
			require.Equal(t, tt.status, b.Status)
			require.NotNil(t, b.CompletedAt)
			require.NotNil(t, b.DurationMS)
			require.Greater(t, *b.DurationMS, int64(0))
			require.NotNil(t, b.Provenance)
			require.Equal(t, provenance.SourceHash, b.Provenance.SourceHash)
			wantMetric := "success"
			if tt.waitErr != nil {
				require.Nil(t, b.ImageDigest)
				require.Nil(t, b.ImageRef)
				require.NotNil(t, b.Error)
				require.Contains(t, *b.Error, tagged)
				require.Contains(t, *b.Error, tt.waitErr.Error())
				wantMetric = "failed"
			} else {
				require.Nil(t, b.Error)
				require.NotNil(t, b.ImageRef)
				require.Equal(t, tt.imageRef, *b.ImageRef)
				require.NotNil(t, b.ImageDigest)
				require.Equal(t, digest, *b.ImageDigest)
			}

			var rm metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(t.Context(), &rm))
			require.Len(t, rm.ScopeMetrics, 1)
			for _, metric := range rm.ScopeMetrics[0].Metrics {
				if metric.Name == "hypeman_builds_total" {
					points := metric.Data.(metricdata.Sum[int64]).DataPoints
					require.Len(t, points, 1)
					status, ok := points[0].Attributes.Value("status")
					require.True(t, ok)
					require.Equal(t, wantMetric, status.AsString())
					require.Equal(t, int64(1), points[0].Value)
					return
				}
			}
			t.Fatal("missing build counter")
		})
	}
}
