//go:build linux || darwin

package integration

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kernel/hypeman/cmd/api/config"
	"github.com/kernel/hypeman/lib/builders"
	"github.com/kernel/hypeman/lib/builds"
	"github.com/kernel/hypeman/lib/devices"
	"github.com/kernel/hypeman/lib/images"
	"github.com/kernel/hypeman/lib/instances"
	"github.com/kernel/hypeman/lib/network"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/kernel/hypeman/lib/registry"
	"github.com/kernel/hypeman/lib/registrytoken"
	"github.com/kernel/hypeman/lib/system"
	"github.com/kernel/hypeman/lib/volumes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuilderPersistentCacheReuse(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	requireBuilderIntegrationHost(t)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	repoRoot, err := filepath.Abs("..")
	require.NoError(t, err)
	t.Chdir(builderIntegrationDockerContext(t, repoRoot))

	p := paths.New(builderIntegrationDataDir(t))
	networkConfig, defaultHypervisor := builderIntegrationPlatformConfig(t)
	cfg := &config.Config{
		DataDir: p.DataDir(),
		Network: networkConfig,
	}

	imageManager, err := images.NewManager(p, 1, nil)
	require.NoError(t, err)
	volumeManager := volumes.NewManager(p, 0, nil)
	networkManager := network.NewManager(p, cfg, nil)
	require.NoError(t, networkManager.Initialize(ctx, nil))
	effectiveNetwork, err := networkManager.EffectiveDefaultNetwork()
	require.NoError(t, err)
	prepareBuilderIntegrationRegistryAccess(t, effectiveNetwork.Bridge)
	systemManager := system.NewManager(p)
	require.NoError(t, systemManager.EnsureSystemFiles(ctx))
	instanceManager := instances.NewManager(
		p,
		imageManager,
		systemManager,
		networkManager,
		devices.NewManager(p),
		volumeManager,
		instances.ResourceLimits{MaxOverlaySize: 100 << 30},
		defaultHypervisor,
		instances.SnapshotPolicy{},
		nil,
		nil,
	)
	t.Cleanup(func() {
		all, listErr := instanceManager.ListInstances(context.Background(), nil)
		if listErr != nil {
			t.Logf("list instances during cleanup: %v", listErr)
			return
		}
		for _, instance := range all {
			if deleteErr := instanceManager.DeleteInstance(context.Background(), instance.Id); deleteErr != nil {
				t.Logf("delete instance %s during cleanup: %v", instance.Id, deleteErr)
			}
		}
	})

	registryURL, registryCA := startBuildRegistry(t, effectiveNetwork.Gateway, p, imageManager)

	builderManager, err := builders.NewManager(
		p,
		builders.Config{DefaultDiskSizeGb: 4},
		volumeManager,
		instanceManager,
		nil,
		nil,
	)
	require.NoError(t, err)
	require.NoError(t, builderManager.Start(ctx))

	buildManager, err := builds.NewManager(
		p,
		builds.Config{
			RegistryGrants:      registrytoken.NewGrantStore(),
			MaxConcurrentBuilds: 1,
			DockerSocket:        builderIntegrationDockerSocket(t),
			RegistryURL:         registryURL,
			BuilderSharedNAT:    true, // the registry is on the default network's gateway
			RegistryCACert:      registryCA,
			DefaultTimeout:      600,
		},
		instanceManager,
		volumeManager,
		builderManager,
		imageManager,
		nil,
		nil,
		nil,
	)
	require.NoError(t, err)
	builderManager.SetBuildActivityChecker(buildManager.BuilderHasBuilds)
	require.NoError(t, buildManager.Start(ctx))
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		all, listErr := imageManager.ListImages(ctx)
		require.NoError(collect, listErr)
		ready := false
		for _, image := range all {
			if strings.Contains(image.Name, "/internal/builder") {
				ready = image.Status == images.StatusReady
			}
		}
		require.True(collect, ready)
	}, 5*time.Minute, time.Second)
	// The build manager removes its temporary Docker tag before it flags itself
	// ready, which can trail the image becoming ready by well over 30s on a busy
	// shared Docker daemon.
	require.Eventually(t, buildManager.ReadyForBuilds, 5*time.Minute, 100*time.Millisecond)

	builder, err := builderManager.CreateBuilder(ctx, builders.CreateBuilderRequest{DiskSizeGb: 4})
	require.NoError(t, err)

	dockerfile := `FROM alpine:3.18
ARG CACHE_BUSTER
RUN --mount=type=cache,target=/cache sh -c 'if [ -f /cache/sentinel ]; then echo BUILDER_CACHE_HIT; else echo BUILDER_CACHE_MISS; touch /cache/sentinel; fi; echo "$CACHE_BUSTER" > /cache-buster'
`
	source := sourceArchive(t, dockerfile)
	first := runBuilderBuild(t, ctx, buildManager, builder.ID, dockerfile, source, "first")
	firstLogs, err := buildManager.GetBuildLogs(ctx, first.ID)
	require.NoError(t, err)
	require.Contains(t, string(firstLogs), "BUILDER_CACHE_MISS")

	second := runBuilderBuild(t, ctx, buildManager, builder.ID, dockerfile, source, "second")
	secondLogs, err := buildManager.GetBuildLogs(ctx, second.ID)
	require.NoError(t, err)
	require.Contains(t, string(secondLogs), "BUILDER_CACHE_HIT")
	require.NotNil(t, first.BuilderInstanceID)
	require.NotNil(t, second.BuilderInstanceID)
	require.NotEqual(t, *first.BuilderInstanceID, *second.BuilderInstanceID)
}

func builderIntegrationDockerContext(t *testing.T, repoRoot string) string {
	t.Helper()
	contextDir := t.TempDir()
	for _, path := range []string{"go.mod", "go.sum", "lib/guest/guest.pb.go", "lib/guest/guest_grpc.pb.go"} {
		copyBuilderIntegrationFile(t, repoRoot, contextDir, path)
	}
	for _, dir := range []string{"lib/builds/builder_agent", "lib/builds/registryauth", "lib/system/guest_agent"} {
		err := filepath.WalkDir(filepath.Join(repoRoot, dir), func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(repoRoot, path)
			if err != nil {
				return err
			}
			copyBuilderIntegrationFile(t, repoRoot, contextDir, rel)
			return nil
		})
		require.NoError(t, err)
	}
	return contextDir
}

func copyBuilderIntegrationFile(t *testing.T, sourceRoot, destinationRoot, path string) {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join(sourceRoot, path))
	require.NoError(t, err)
	destination := filepath.Join(destinationRoot, path)
	require.NoError(t, os.MkdirAll(filepath.Dir(destination), 0o755))
	require.NoError(t, os.WriteFile(destination, contents, 0o644))
}

func startBuildRegistry(t *testing.T, gateway string, p *paths.Paths, imageManager images.Manager) (string, string) {
	t.Helper()
	reg, err := registry.New(p, imageManager)
	require.NoError(t, err)
	certPEM, keyPEM := registryCertificate(t, net.ParseIP(gateway))
	certificate, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	require.NoError(t, err)
	tlsListener := tls.NewListener(listener, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
	server := &http.Server{Handler: reg.Handler()}
	go func() {
		if serveErr := server.Serve(tlsListener); serveErr != nil && serveErr != http.ErrServerClosed {
			t.Logf("registry server: %v", serveErr)
		}
	}()
	t.Cleanup(func() { _ = server.Close() })
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	return net.JoinHostPort(gateway, port), string(certPEM)
}

func registryCertificate(t *testing.T, ip net.IP) ([]byte, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: ip.String()},
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{ip},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return certPEM, keyPEM
}

func runBuilderBuild(t *testing.T, ctx context.Context, manager builds.Manager, builderID, dockerfile string, source []byte, cacheBuster string) *builds.Build {
	t.Helper()
	build, err := manager.CreateBuild(ctx, builds.CreateBuildRequest{
		Dockerfile: dockerfile,
		BuilderID:  builderID,
		BuildArgs:  map[string]string{"CACHE_BUSTER": cacheBuster},
	}, source)
	require.NoError(t, err)

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		current, getErr := manager.GetBuild(ctx, build.ID)
		require.NoError(collect, getErr)
		require.Contains(collect, []string{builds.StatusReady, builds.StatusFailed}, current.Status)
	}, 10*time.Minute, time.Second)

	result, err := manager.GetBuild(ctx, build.ID)
	require.NoError(t, err)
	if result.Status != builds.StatusReady {
		logs, _ := manager.GetBuildLogs(ctx, build.ID)
		t.Fatalf("build %s failed: %v\n%s", build.ID, result.Error, logs)
	}
	return result
}

func sourceArchive(t *testing.T, dockerfile string) []byte {
	t.Helper()
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	contents := []byte(dockerfile)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "Dockerfile",
		Mode: 0644,
		Size: int64(len(contents)),
	}))
	_, err := tw.Write(contents)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return out.Bytes()
}
