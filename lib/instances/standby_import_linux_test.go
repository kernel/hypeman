package instances

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc64"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kernel/hypeman/cmd/api/config"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/images"
	"github.com/kernel/hypeman/lib/network"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/kernel/hypeman/lib/standbyarchive"
	"github.com/kernel/hypeman/lib/system"
	"github.com/stretchr/testify/require"
)

func standbyTestPeer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	peer := httptest.NewTLSServer(handler)
	t.Cleanup(peer.Close)
	return peer
}

// trustTestPeer makes m treat peer as source.example.com, a name its test
// certificate carries, and returns the export URL for id on that peer.
func trustTestPeer(m *manager, peer *httptest.Server, id string) string {
	m.standbyImportPeers = []string{"*.example.com"}
	addr := peer.Listener.Addr().String()
	client := peer.Client()
	client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	m.standbyPullClient = client
	_, port, _ := net.SplitHostPort(addr)
	return "https://source.example.com:" + port + "/instances/" + id + "/export"
}

func writeStandbyTestFile(t *testing.T, name string, data []byte) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(name), 0700))
	require.NoError(t, os.WriteFile(name, data, 0600))
}

type importReadyImage struct {
	images.Manager
	img *images.Image
}

func (s importReadyImage) GetImage(context.Context, string) (*images.Image, error) { return s.img, nil }

// firecrackerStateNaming returns a Firecracker snapshot state body that names
// paths, followed by the CRC64 that makes the whole state check to zero.
func firecrackerStateNaming(paths ...string) []byte {
	body := []byte(strings.Join(paths, "\x00"))
	sum := ^crc64.Update(^uint64(0), crc64.MakeTable(0x95ac9329ac4bc9b5), body)
	return binary.LittleEndian.AppendUint64(body, sum)
}

// importAndWait runs an import through the job API and returns its final status.
func importAndWait(t *testing.T, m *manager, req StandbyImportRequest) *StandbyImportStatus {
	t.Helper()
	_, started, err := m.StartStandbyImport(context.Background(), req)
	require.NoError(t, err)
	require.True(t, started)
	status, err := m.GetStandbyImport(context.Background(), req.ID, 5*time.Minute)
	require.NoError(t, err)
	require.NotEqual(t, StandbyImportRunning, status.State)
	return status
}

func TestRecoverStandbyImports(t *testing.T) {
	p := paths.New(t.TempDir())
	require.NoError(t, RecoverStandbyImports(p), "no imports directory is not an error")
	writeStandbyTestFile(t, filepath.Join(importsDir(p), "abc-1", standbyarchive.MetadataPath), []byte(`{"Id":"abc"}`))
	started := time.Now().UTC()
	for _, status := range []StandbyImportStatus{
		{ID: "abc", ImportID: "lost", State: StandbyImportRunning, StartedAt: started},
		{ID: "def", ImportID: "published", State: StandbyImportRunning, StartedAt: started},
		{ID: "ghi", ImportID: "failed", State: StandbyImportFailed, StartedAt: started, Error: &StandbyImportError{Code: "conflict"}},
	} {
		require.NoError(t, writeImportRecord(p, &status))
	}
	writeStandbyTestFile(t, filepath.Join(p.InstanceDir("def"), standbyarchive.MetadataPath), []byte(`{"id":"def","import_id":"published"}`))

	require.NoError(t, RecoverStandbyImports(p))
	require.NoDirExists(t, filepath.Join(importsDir(p), "abc-1"))
	want := map[string]string{"abc": "interrupted", "def": "", "ghi": "conflict"}
	for id, code := range want {
		status, err := readImportRecord(importRecordPath(p, id))
		require.NoError(t, err)
		if code == "" {
			require.Equal(t, StandbyImportSucceeded, status.State, "an import published before the restart succeeded")
			continue
		}
		require.Equal(t, StandbyImportFailed, status.State)
		require.Equal(t, code, status.Error.Code)
	}
}

func TestStandbyImportAtomicPublish(t *testing.T) {
	ctx := context.Background()
	const id = "imported-instance"
	src, dst := paths.New(filepath.Join(t.TempDir(), "src")), paths.New(filepath.Join(t.TempDir(), "dst"))
	kernel, platform, digest := string(system.DefaultKernelVersion), images.HostPlatformString(), strings.Repeat("a", 64)
	image := "registry.example.com/example@sha256:" + digest
	cfg := &config.Config{Network: config.NetworkConfig{BridgeName: "testbr", SubnetCIDR: "172.31.254.0/24", SubnetGateway: "172.31.254.1"}}
	m := NewManager(dst, importReadyImage{img: &images.Image{Name: image, Digest: "sha256:" + digest, Status: images.StatusReady, Platform: platform}},
		system.NewManager(dst), network.NewManager(dst, cfg, nil), nil, nil, ResourceLimits{}, hypervisor.TypeFirecracker, SnapshotPolicy{}, nil, nil).(*manager)
	writeStandbyTestFile(t, dst.ImageContentPath(digest), []byte("rootfs"))
	writeStandbyTestFile(t, dst.SystemKernel(kernel, system.GetArch()), []byte("kernel"))
	writeStandbyTestFile(t, dst.SystemInitrdTimestamp("1", system.GetArch()), []byte("initrd"))
	require.NoError(t, os.Symlink("1", dst.SystemInitrdLatest(system.GetArch())))
	stopped := time.Now()
	meta := StoredMetadata{Id: id, Name: "imported", HypervisorType: hypervisor.TypeFirecracker, HypervisorVersion: "v1.17.0",
		KernelVersion: kernel, Platform: platform, ResolvedImage: image, DataDir: src.InstanceDir(id), StoppedAt: &stopped,
		Vcpus: 1, Size: 1 << 20, OverlaySize: 1 << 20, NetworkEnabled: true, VsockCID: 3}
	data, err := json.Marshal(meta)
	require.NoError(t, err)
	// Match the target: a jailer-enabled target accepts only jailed snapshots.
	jailed := testFirecrackerJailer.Enabled
	restoreConfig := `{}`
	if jailed {
		restoreConfig = `{"jail":{"kernel_path":"/vmlinux","disks":[{"path":"a"},{"path":"b"},{"path":"c"}]}}`
	}
	for name, data := range map[string][]byte{
		standbyarchive.MetadataPath: data, standbyarchive.ConfigPath: []byte(restoreConfig),
		standbyarchive.StatePath:      firecrackerStateNaming(src.ImageContentPath(digest), src.InstanceOverlay(id), src.InstanceConfigDisk(id)),
		standbyarchive.ConfigDiskPath: []byte("config"),
		standbyarchive.OverlayPath:    make([]byte, 1<<20), standbyarchive.MemoryPath: make([]byte, 1<<20),
	} {
		writeStandbyTestFile(t, filepath.Join(src.InstanceDir(id), name), data)
	}
	manifest := standbyarchive.Manifest{SchemaVersion: 1, InstanceID: id, SourceDataDir: src.DataDir(), Jailed: jailed,
		FirecrackerVersion: meta.HypervisorVersion, KernelVersion: kernel, Platform: platform, ResolvedImage: image,
		VCPUs: 1, MemoryBytes: meta.Size, OverlayBytes: meta.OverlaySize}
	var interrupt atomic.Bool
	interrupt.Store(true)
	peer := standbyTestPeer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing source authentication")
		}
		w.Header().Set("Content-Type", standbyarchive.MediaType)
		w.Header().Set("Trailer", standbyarchive.StatusTrailer)
		sources, err := standbyarchive.Open(src.InstanceDir(id))
		if err != nil {
			t.Errorf("open archive sources: %v", err)
			return
		}
		defer sources.Close()
		if err := standbyarchive.Write(r.Context(), w, sources, manifest, func() error { return nil }); err != nil {
			t.Errorf("write archive: %v", err)
			return
		}
		// An interrupted export sends the whole body but no completion trailer.
		if !interrupt.Load() {
			w.Header().Set(standbyarchive.StatusTrailer, "complete")
		}
	})
	req := StandbyImportRequest{ID: id, ImportID: "move-1", SourceURL: trustTestPeer(m, peer, id), SourceBearerToken: "test-token"}
	err = m.importStandby(ctx, req, new(atomic.Int64))
	require.ErrorIs(t, err, ErrNotSupported, "missing source CPU model must fail closed")
	require.NoDirExists(t, importsDir(dst))
	m.standbyImportAllowCPUMismatch = true
	interrupted := req
	interrupted.ImportID = "move-0"
	status := importAndWait(t, m, interrupted)
	require.Equal(t, StandbyImportFailed, status.State)
	require.Equal(t, &StandbyImportError{Code: "source_interrupted", Message: ErrImportSourceCanceled.Error(), Retryable: true}, status.Error)
	require.Positive(t, status.TransferBytes)
	require.NoDirExists(t, dst.InstanceDir(id))
	staged, err := os.ReadDir(importsDir(dst))
	require.NoError(t, err)
	require.Len(t, staged, 1, "only the status record is left")

	interrupt.Store(false)
	withVolume := meta
	withVolume.Volumes = []VolumeAttachment{{VolumeID: "vol", MountPath: "/data", Readonly: true}}
	volumeData, err := json.Marshal(withVolume)
	require.NoError(t, err)
	writeStandbyTestFile(t, filepath.Join(src.InstanceDir(id), standbyarchive.MetadataPath), volumeData)
	err = m.importStandby(ctx, req, new(atomic.Int64))
	require.ErrorIs(t, err, ErrNotSupported, "volumes cannot be shown to match on the target")
	writeStandbyTestFile(t, filepath.Join(src.InstanceDir(id), standbyarchive.MetadataPath), data)

	status = importAndWait(t, m, req)
	require.Equal(t, StandbyImportSucceeded, status.State, "a failed import is retried with a new import_id")
	inst, err := m.GetInstance(ctx, id)
	require.NoError(t, err)
	require.Equal(t, StateStandby, inst.State)
	require.NotEmpty(t, inst.IP)
	require.True(t, inst.PendingNetworkReconfigure)
	allocations, err := m.networkManager.ListAllocations(ctx)
	require.NoError(t, err)
	require.Len(t, allocations, 1)
	require.Equal(t, inst.IP, allocations[0].IP)
	require.ErrorIs(t, m.ensureImportNameAvailable(ctx, inst.Name), ErrAlreadyExists)
	indexed := m.identities.NetworkIdentities()
	require.Len(t, indexed, 1)
	require.Equal(t, inst.IP, indexed[0].IP)

	again, started, err := m.StartStandbyImport(ctx, req)
	require.NoError(t, err)
	require.False(t, started, "the same import_id returns the existing import")
	require.Equal(t, status, again)
	req.ImportID = "move-2"
	_, _, err = m.StartStandbyImport(ctx, req)
	require.ErrorIs(t, err, ErrAlreadyExists)

	require.NoError(t, m.DeleteInstance(ctx, id))
	_, err = m.GetStandbyImport(ctx, id, 0)
	require.ErrorIs(t, err, ErrNotFound, "deleting the instance drops its import status")
}

// Exports a running Firecracker guest put in standby, imports it into a second
// manager with its own data directory and subnet, and resumes it there. It runs
// wherever /dev/kvm is available, including the CI KVM runner.
func TestCrossHostStandbyMove(t *testing.T) {
	requireFirecrackerIntegrationPrereqs(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	src, _ := setupTestManagerForFirecracker(t)
	lease, err := allocateTestNetworkLease(t.Name()+"-target", testNetworkSeq.Add(1))
	require.NoError(t, err)
	t.Cleanup(lease.release)
	dst, _ := setupTestManagerForFirecrackerWithNetworkConfig(t, lease.cfg)
	for _, m := range []*manager{src, dst} {
		require.NoError(t, m.systemManager.EnsureSystemFiles(ctx))
		createNginxImageAndWait(t, ctx, m.paths, m.imageManager)
		require.NoError(t, m.networkManager.Initialize(ctx, nil))
	}
	inst, err := src.CreateInstance(ctx, CreateInstanceRequest{
		Name: "cross-host-move", Image: integrationTestImageRef(t, "docker.io/library/nginx:alpine"),
		Size: 512 << 20, OverlaySize: 256 << 20, Vcpus: 2, NetworkEnabled: true,
		Hypervisor: hypervisor.TypeFirecracker, SkipKernelHeaders: true,
		Entrypoint: []string{"/bin/sh", "-c"}, Cmd: []string{
			"echo persisted >/tmp/marker; n=0; while :; do n=$((n+1)); echo $n >/tmp/counter.next; mv /tmp/counter.next /tmp/counter; sleep 1; done",
		},
	})
	require.NoError(t, err)
	id := inst.Id
	t.Cleanup(func() {
		_ = deleteTestInstanceNow(context.Background(), dst, id)
		_ = deleteTestInstanceNow(context.Background(), src, id)
	})
	inst, err = waitForInstanceState(ctx, src, id, StateRunning, 30*time.Second)
	require.NoError(t, err)
	require.NoError(t, waitForExecAgent(ctx, src, id, 30*time.Second))
	exec := func(inst *Instance, args ...string) string {
		t.Helper()
		out, code, err := execCommand(ctx, inst, args...)
		require.NoError(t, err)
		require.Zero(t, code, "%s", out)
		return strings.TrimSpace(out)
	}
	counter, err := strconv.Atoi(exec(inst, "cat", "/tmp/counter"))
	require.NoError(t, err)
	bootID := exec(inst, "cat", "/proc/sys/kernel/random/boot_id")
	oldIP := inst.IP
	inst, err = src.StandbyInstance(ctx, id, StandbyInstanceRequest{})
	require.NoError(t, err)
	require.Equal(t, StateStandby, inst.State)

	peer := standbyTestPeer(t, func(w http.ResponseWriter, r *http.Request) {
		err := src.ExportStandby(r.Context(), id, func(_ context.Context, stream StandbyStream) error {
			err := stream(w, func() error {
				w.Header().Set("Content-Type", standbyarchive.MediaType)
				w.Header().Set("Trailer", standbyarchive.StatusTrailer)
				return nil
			})
			if err == nil {
				w.Header().Set(standbyarchive.StatusTrailer, "complete")
			}
			return err
		})
		if err != nil {
			t.Errorf("export failed: %v", err)
		}
	})
	sourceURL := trustTestPeer(dst, peer, id)
	status := importAndWait(t, dst, StandbyImportRequest{
		ID: id, ImportID: "move-1", SourceURL: sourceURL,
		SourceBearerToken: "test-token",
	})
	require.Equal(t, StandbyImportSucceeded, status.State, "%+v", status.Error)
	imported, err := dst.GetInstance(ctx, id)
	require.NoError(t, err)
	require.Equal(t, StateStandby, imported.State)
	require.NotEqual(t, oldIP, imported.IP)
	require.NoFileExists(t, imported.SocketPath)
	inst, err = src.GetInstance(ctx, id)
	require.NoError(t, err)
	require.Equal(t, StateStandby, inst.State)
	inst, err = dst.RestoreInstance(ctx, id)
	require.NoError(t, err)
	require.False(t, inst.PendingNetworkReconfigure)
	require.Equal(t, "persisted", exec(inst, "cat", "/tmp/marker"))
	require.Equal(t, bootID, exec(inst, "cat", "/proc/sys/kernel/random/boot_id"))
	require.Contains(t, exec(inst, "ip", "-4", "addr", "show", "eth0"), imported.IP)
	require.Eventually(t, func() bool {
		out, code, err := execCommand(ctx, inst, "cat", "/tmp/counter")
		n, _ := strconv.Atoi(strings.TrimSpace(out))
		return err == nil && code == 0 && n > counter
	}, 5*time.Second, 100*time.Millisecond, fmt.Sprintf("counter did not continue past %d", counter))
}

func TestStandbyImportStreamErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		handler http.HandlerFunc
		want    error
	}{
		"source not in standby":  {func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusConflict) }, ErrImportSource},
		"source at export limit": {func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }, ErrImportSource},
		"corrupt archive": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", standbyarchive.MediaType)
			_, _ = w.Write([]byte(strings.Repeat("not a zstd standby archive\n", 16)))
		}, standbyarchive.ErrInvalidArchive},
	} {
		t.Run(name, func(t *testing.T) {
			const id = "stream-error"
			peer := standbyTestPeer(t, tc.handler)
			cfg := &config.Config{Network: config.NetworkConfig{BridgeName: "testbr", SubnetCIDR: "172.31.254.0/24", SubnetGateway: "172.31.254.1"}}
			dst := paths.New(filepath.Join(t.TempDir(), "dst"))
			m := NewManager(dst, importReadyImage{}, system.NewManager(dst), network.NewManager(dst, cfg, nil), nil, nil, ResourceLimits{}, hypervisor.TypeFirecracker, SnapshotPolicy{}, nil, nil).(*manager)
			err := m.importStandby(context.Background(), StandbyImportRequest{ID: id, ImportID: "import-1", SourceURL: trustTestPeer(m, peer, id), SourceBearerToken: "test-token"}, new(atomic.Int64))
			require.ErrorIs(t, err, tc.want)
			require.False(t, errors.Is(err, ErrImportSourceCanceled), "a refusal or corrupt archive is not a canceled transfer")
		})
	}
}

type shutdownRecorder struct {
	lifecycleNoopHypervisor
	called *bool
}

func (h shutdownRecorder) Shutdown(context.Context) error {
	*h.called = true
	return nil
}

// A failed Firecracker restore is killed and its runtime sockets dropped; other
// hypervisors keep the graceful shutdown request.
func TestStopFailedRestore(t *testing.T) {
	m := &manager{paths: paths.New(t.TempDir())}
	for _, hv := range []hypervisor.Type{hypervisor.TypeFirecracker, hypervisor.TypeCloudHypervisor} {
		t.Run(string(hv), func(t *testing.T) {
			dir := t.TempDir()
			stored := &StoredMetadata{Id: "abc", HypervisorType: hv,
				SocketPath: filepath.Join(dir, "api.sock"), VsockSocket: filepath.Join(dir, "vsock.sock")}
			writeStandbyTestFile(t, stored.VsockSocket, nil)
			called := false
			require.NoError(t, m.stopFailedRestore(context.Background(), shutdownRecorder{called: &called}, stored))
			firecracker := hv == hypervisor.TypeFirecracker
			require.Equal(t, !firecracker, called)
			_, err := os.Stat(stored.VsockSocket)
			require.Equal(t, firecracker, os.IsNotExist(err))
		})
	}
}

// A source host outside peering.peers is refused before an import starts.
func TestStandbyImportRefusesHostOutsidePeers(t *testing.T) {
	const id = "untrusted-source"
	var hits atomic.Int32
	peer := standbyTestPeer(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	dst := paths.New(filepath.Join(t.TempDir(), "dst"))
	cfg := &config.Config{Network: config.NetworkConfig{BridgeName: "testbr", SubnetCIDR: "172.31.254.0/24", SubnetGateway: "172.31.254.1"}}
	m := NewManager(dst, importReadyImage{}, system.NewManager(dst), network.NewManager(dst, cfg, nil), nil, nil, ResourceLimits{}, hypervisor.TypeFirecracker, SnapshotPolicy{}, nil, nil).(*manager)
	trusted := trustTestPeer(m, peer, id)
	untrusted := strings.Replace(trusted, "source.example.com", "source.example.org", 1)
	_, _, err := m.StartStandbyImport(context.Background(), StandbyImportRequest{ID: id, ImportID: "import-1", SourceURL: untrusted, SourceBearerToken: "test-token"})
	require.ErrorIs(t, err, ErrInvalidRequest)
	require.NoDirExists(t, importsDir(dst), "a refused request starts no import")
	require.Zero(t, hits.Load())
}

// A source that stops sending ends the import as stalled rather than holding it
// until a fixed deadline.
func TestStandbyImportEndsStalledTransfer(t *testing.T) {
	saved := transferIdleTimeout
	transferIdleTimeout = 300 * time.Millisecond
	t.Cleanup(func() { transferIdleTimeout = saved })

	const id = "stalled-source"
	peer := standbyTestPeer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", standbyarchive.MediaType)
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	dst := paths.New(filepath.Join(t.TempDir(), "dst"))
	cfg := &config.Config{Network: config.NetworkConfig{BridgeName: "testbr", SubnetCIDR: "172.31.254.0/24", SubnetGateway: "172.31.254.1"}}
	m := NewManager(dst, importReadyImage{}, system.NewManager(dst), network.NewManager(dst, cfg, nil), nil, nil, ResourceLimits{}, hypervisor.TypeFirecracker, SnapshotPolicy{}, nil, nil).(*manager)
	start := time.Now()
	status := importAndWait(t, m, StandbyImportRequest{ID: id, ImportID: "import-1", SourceURL: trustTestPeer(m, peer, id), SourceBearerToken: "test-token"})
	require.Equal(t, "transfer_stalled", status.Error.Code)
	require.True(t, status.Error.Retryable)
	require.Less(t, time.Since(start), 5*time.Second)
}

// A running import can be watched, canceled, and is stopped by shutdown; both end
// as retryable failures.
func TestStandbyImportCancelAndShutdown(t *testing.T) {
	const id = "slow-source"
	peer := standbyTestPeer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", standbyarchive.MediaType)
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	dst := paths.New(filepath.Join(t.TempDir(), "dst"))
	cfg := &config.Config{Network: config.NetworkConfig{BridgeName: "testbr", SubnetCIDR: "172.31.254.0/24", SubnetGateway: "172.31.254.1"}}
	m := NewManager(dst, importReadyImage{}, system.NewManager(dst), network.NewManager(dst, cfg, nil), nil, nil, ResourceLimits{}, hypervisor.TypeFirecracker, SnapshotPolicy{}, nil, nil).(*manager)
	req := StandbyImportRequest{ID: id, ImportID: "import-1", SourceURL: trustTestPeer(m, peer, id), SourceBearerToken: "test-token"}
	ctx := context.Background()

	_, started, err := m.StartStandbyImport(ctx, req)
	require.NoError(t, err)
	require.True(t, started)
	status, err := m.GetStandbyImport(ctx, id, 100*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, StandbyImportRunning, status.State, "wait returns the running import when it times out")
	other := req
	other.ImportID = "import-2"
	_, _, err = m.StartStandbyImport(ctx, other)
	require.ErrorIs(t, err, ErrAlreadyExists, "one import per ID at a time")

	status, err = m.CancelStandbyImport(ctx, id)
	require.NoError(t, err)
	require.Equal(t, StandbyImportFailed, status.State)
	require.Equal(t, "canceled", status.Error.Code)

	_, started, err = m.StartStandbyImport(ctx, other)
	require.NoError(t, err)
	require.True(t, started)
	require.NoError(t, m.ShutdownStandbyImports(ctx))
	status, err = m.GetStandbyImport(ctx, id, 0)
	require.NoError(t, err)
	require.Equal(t, "interrupted", status.Error.Code)
	require.True(t, status.Error.Retryable)
	other.ImportID = "import-3"
	_, _, err = m.StartStandbyImport(ctx, other)
	require.Error(t, err, "no imports start after shutdown")
}

// A still-pulling image is retryable, a panic fails only its import, and a
// running record without a live job reads as interrupted.
func TestStandbyImportFailureContainment(t *testing.T) {
	pulling := standbyImportFailure(fmt.Errorf("%w: resolve source image: %w", ErrImportDependency, ErrImageNotReady))
	require.Equal(t, "image_pulling", pulling.Code)
	require.True(t, pulling.Retryable)

	const id = "contained"
	peer := standbyTestPeer(t, func(http.ResponseWriter, *http.Request) {})
	dst := paths.New(filepath.Join(t.TempDir(), "dst"))
	cfg := &config.Config{Network: config.NetworkConfig{BridgeName: "testbr", SubnetCIDR: "172.31.254.0/24", SubnetGateway: "172.31.254.1"}}
	m := NewManager(dst, importReadyImage{}, system.NewManager(dst), network.NewManager(dst, cfg, nil), nil, nil, ResourceLimits{}, hypervisor.TypeFirecracker, SnapshotPolicy{}, nil, nil).(*manager)
	req := StandbyImportRequest{ID: id, ImportID: "import-1", SourceURL: trustTestPeer(m, peer, id), SourceBearerToken: "test-token"}
	m.standbyPullClient = nil // Do on a nil client panics
	status := importAndWait(t, m, req)
	require.Equal(t, "internal_error", status.Error.Code)

	require.NoError(t, writeImportRecord(dst, &StandbyImportStatus{ID: id, ImportID: "import-2", State: StandbyImportRunning}))
	status, err := m.GetStandbyImport(context.Background(), id, 0)
	require.NoError(t, err)
	require.Equal(t, StandbyImportFailed, status.State)
	require.Equal(t, "interrupted", status.Error.Code)
	again, started, err := m.StartStandbyImport(context.Background(), StandbyImportRequest{ID: id, ImportID: "import-2", SourceURL: req.SourceURL, SourceBearerToken: "test-token"})
	require.NoError(t, err)
	require.False(t, started)
	require.Equal(t, status, again)
}

// Finished records are removed after importRecordTTL unless their import is running;
// a succeeded import is then reported from the instance's import ID.
func TestStandbyImportRecordGC(t *testing.T) {
	dst := paths.New(t.TempDir())
	cfg := &config.Config{Network: config.NetworkConfig{BridgeName: "testbr", SubnetCIDR: "172.31.254.0/24", SubnetGateway: "172.31.254.1"}}
	m := NewManager(dst, importReadyImage{}, system.NewManager(dst), network.NewManager(dst, cfg, nil), nil, nil, ResourceLimits{}, hypervisor.TypeFirecracker, SnapshotPolicy{}, nil, nil).(*manager)
	m.gcStandbyImportRecords(time.Now()) // no imports directory
	old := time.Now().Add(-25 * time.Hour)
	for _, status := range []StandbyImportStatus{
		{ID: "old-failed", ImportID: "a", State: StandbyImportFailed},
		{ID: "new-failed", ImportID: "b", State: StandbyImportFailed},
		{ID: "old-succeeded", ImportID: "c", State: StandbyImportSucceeded},
		{ID: "old-running", ImportID: "d", State: StandbyImportRunning},
	} {
		require.NoError(t, writeImportRecord(dst, &status))
		if status.ID != "new-failed" {
			require.NoError(t, os.Chtimes(importRecordPath(dst, status.ID), old, old))
		}
	}
	writeStandbyTestFile(t, filepath.Join(dst.InstanceDir("old-succeeded"), standbyarchive.MetadataPath), []byte(`{"id":"old-succeeded","import_id":"c"}`))
	m.imports.jobs["old-running"] = &standbyImportJob{done: make(chan struct{})}

	m.gcStandbyImportRecords(time.Now())
	for id, kept := range map[string]bool{"old-failed": false, "new-failed": true, "old-succeeded": false, "old-running": true} {
		_, err := os.Stat(importRecordPath(dst, id))
		require.Equal(t, kept, err == nil, id)
	}
	delete(m.imports.jobs, "old-running")
	_, err := m.GetStandbyImport(context.Background(), "old-failed", 0)
	require.ErrorIs(t, err, ErrNotFound)
	status, err := m.GetStandbyImport(context.Background(), "old-succeeded", 0)
	require.NoError(t, err)
	require.Equal(t, &StandbyImportStatus{ID: "old-succeeded", ImportID: "c", State: StandbyImportSucceeded}, status)
	m.standbyImportPeers = []string{"*.example.com"}
	again, started, err := m.StartStandbyImport(context.Background(), StandbyImportRequest{
		ID: "old-succeeded", ImportID: "c", SourceURL: "https://source.example.com/instances/old-succeeded/export", SourceBearerToken: "t",
	})
	require.NoError(t, err)
	require.False(t, started, "the same import_id still returns the succeeded import")
	require.Equal(t, status, again)
}
