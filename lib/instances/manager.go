package instances

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/kernel/hypeman/lib/devices"
	"github.com/kernel/hypeman/lib/egressproxy"
	"github.com/kernel/hypeman/lib/guest"
	"github.com/kernel/hypeman/lib/guestmemory"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/images"
	"github.com/kernel/hypeman/lib/logger"
	"github.com/kernel/hypeman/lib/network"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/kernel/hypeman/lib/resources"
	"github.com/kernel/hypeman/lib/system"
	"github.com/kernel/hypeman/lib/volumes"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

type Manager interface {
	ListInstances(ctx context.Context, filter *ListInstancesFilter) ([]Instance, error)
	ListSnapshots(ctx context.Context, filter *ListSnapshotsFilter) ([]Snapshot, error)
	GetSnapshot(ctx context.Context, snapshotID string) (*Snapshot, error)
	CreateInstance(ctx context.Context, req CreateInstanceRequest) (*Instance, error)
	CreateSnapshot(ctx context.Context, id string, req CreateSnapshotRequest) (*Snapshot, error)
	// GetInstance returns an instance by ID, name, or ID prefix.
	// Lookup order: exact ID match -> exact name match -> ID prefix match.
	// Returns ErrAmbiguousName if prefix matches multiple instances.
	GetInstance(ctx context.Context, idOrName string) (*Instance, error)
	DeleteInstance(ctx context.Context, id string) error
	DeleteInstanceWithOptions(ctx context.Context, id string, options DeleteInstanceOptions) error
	DeleteSnapshot(ctx context.Context, snapshotID string) error
	ForkInstance(ctx context.Context, id string, req ForkInstanceRequest) (*Instance, error)
	ForkSnapshot(ctx context.Context, snapshotID string, req ForkSnapshotRequest) (*Instance, error)
	StandbyInstance(ctx context.Context, id string, req StandbyInstanceRequest) (*Instance, error)
	RestoreInstance(ctx context.Context, id string) (*Instance, error)
	RestoreSnapshot(ctx context.Context, id string, snapshotID string, req RestoreSnapshotRequest) (*Instance, error)
	// ExportStandby streams a Firecracker standby snapshot without deleting the source.
	ExportStandby(ctx context.Context, id string, stream func(context.Context, StandbyStream) error) error
	// ResolveInstanceIdentity looks up an instance without taking its lock.
	ResolveInstanceIdentity(ctx context.Context, lookup string) (*Instance, error)
	StopInstance(ctx context.Context, id string, req StopInstanceRequest) (*Instance, error)
	StartInstance(ctx context.Context, id string, req StartInstanceRequest) (*Instance, error)
	UpdateInstance(ctx context.Context, id string, req UpdateInstanceRequest) (*Instance, error)
	StreamInstanceLogs(ctx context.Context, id string, tail int, follow bool, source LogSource) (<-chan string, error)
	RotateLogs(ctx context.Context, maxBytes int64, maxFiles int) error
	AttachVolume(ctx context.Context, id string, volumeId string, req AttachVolumeRequest) (*Instance, error)
	DetachVolume(ctx context.Context, id string, volumeId string) (*Instance, error)
	// ListInstanceAllocations returns resource allocations for all instances.
	// Used by the resource manager for capacity tracking.
	ListInstanceAllocations(ctx context.Context) ([]resources.InstanceAllocation, error)
	// ListRunningInstancesInfo returns info needed for utilization metrics collection.
	// Used by the resource manager for VM utilization tracking.
	ListRunningInstancesInfo(ctx context.Context) ([]resources.InstanceUtilizationInfo, error)
	// SetResourceValidator sets the validator for aggregate resource limit checking.
	// Called after initialization to avoid circular dependencies.
	SetResourceValidator(v ResourceValidator)
	// GetVsockDialer returns a VsockDialer for the specified instance.
	GetVsockDialer(ctx context.Context, instanceID string) (hypervisor.VsockDialer, error)
	// SubscribeLifecycleEvents returns the shared internal lifecycle event stream.
	SubscribeLifecycleEvents(consumer LifecycleEventConsumer) (<-chan LifecycleEvent, func())
}

// ImageUsageRecorder records newly used images before instance metadata is persisted.
type ImageUsageRecorder interface {
	MarkUsed(ctx context.Context, imageName, digest string) error
}

// ImageUsageRecorderSetter configures an optional image usage recorder on the manager.
type ImageUsageRecorderSetter interface {
	SetImageUsageRecorder(recorder ImageUsageRecorder)
}

// ResourceLimits contains configurable resource limits for instances
type ResourceLimits struct {
	MaxOverlaySize       int64 // Maximum overlay disk size in bytes per instance
	MaxVcpusPerInstance  int   // Maximum vCPUs per instance (0 = unlimited)
	MaxMemoryPerInstance int64 // Maximum memory in bytes per instance (0 = unlimited)
}

// ManagerConfig holds non-resource manager behavior settings.
type ManagerConfig struct {
	StandbyImportPeers                []string // peering.peers patterns; a source hostname must match one
	StandbyImportAllowCPUMismatch     bool
	StandbyPullTLS                    *tls.Config // client certificate and trusted peer CA for imports
	MacOSOnly                         bool
	MacOSGuestSubnet                  netip.Prefix // pool for macOS guest networks; zero uses DefaultMacOSGuestSubnet
	LifecycleEventBufferSize          int
	MaxConcurrentRestoresByHypervisor map[hypervisor.Type]int
}

const defaultManagerMaxConcurrentRestores = 4

type restoreSlotPoolKey struct {
	hypervisorType hypervisor.Type
	limit          int
}

var restoreSlotPools sync.Map // map[restoreSlotPoolKey]chan struct{}

// Normalize applies defaults to manager config values.
func (c ManagerConfig) Normalize() ManagerConfig {
	if c.LifecycleEventBufferSize <= 0 {
		c.LifecycleEventBufferSize = defaultLifecycleEventBufferSize
	}
	if c.MaxConcurrentRestoresByHypervisor == nil {
		c.MaxConcurrentRestoresByHypervisor = map[hypervisor.Type]int{
			hypervisor.TypeFirecracker: defaultManagerMaxConcurrentRestores,
		}
	} else {
		limits := make(map[hypervisor.Type]int, len(c.MaxConcurrentRestoresByHypervisor))
		for hvType, limit := range c.MaxConcurrentRestoresByHypervisor {
			if limit <= 0 {
				limit = defaultManagerMaxConcurrentRestores
			}
			limits[hvType] = limit
		}
		c.MaxConcurrentRestoresByHypervisor = limits
	}
	return c
}

func sharedRestoreSlots(hvType hypervisor.Type, limit int) chan struct{} {
	if limit <= 0 {
		limit = defaultManagerMaxConcurrentRestores
	}
	key := restoreSlotPoolKey{hypervisorType: hvType, limit: limit}
	slots, _ := restoreSlotPools.LoadOrStore(key, make(chan struct{}, limit))
	return slots.(chan struct{})
}

func sharedRestoreSlotsByHypervisor(limits map[hypervisor.Type]int) map[hypervisor.Type]chan struct{} {
	if len(limits) == 0 {
		return nil
	}
	slots := make(map[hypervisor.Type]chan struct{}, len(limits))
	for hvType, limit := range limits {
		slots[hvType] = sharedRestoreSlots(hvType, limit)
	}
	return slots
}

// ResourceValidator validates if resources can be allocated
type ResourceValidator interface {
	// ValidateAllocation checks if the requested resources are available.
	// Returns nil if allocation is allowed, or a detailed error describing
	// which resource is insufficient and the current capacity/usage.
	ValidateAllocation(ctx context.Context, vcpus int, memoryBytes int64, networkDownloadBps int64, networkUploadBps int64, diskIOBps int64, diskBytes int64, needsGPU bool) error
	// ReserveAllocation tentatively reserves resources for an in-flight operation.
	// Call FinishAllocation once the operation fails or becomes visible to resource accounting.
	ReserveAllocation(ctx context.Context, instanceID string, vcpus int, memoryBytes int64, networkDownloadBps int64, networkUploadBps int64, diskIOBps int64, diskBytes int64, needsGPU bool) error
	// FinishAllocation removes any pending reservation for the given instance ID.
	FinishAllocation(instanceID string)
}

type manager struct {
	paths                     *paths.Paths
	imageManager              images.Manager
	systemManager             system.Manager
	networkManager            network.Manager
	deviceManager             devices.Manager
	volumeManager             volumes.Manager
	limits                    ResourceLimits
	resourceValidator         ResourceValidator // Optional validator for aggregate resource limits
	instanceLocks             sync.Map          // map[string]*sync.RWMutex - per-instance locks
	snapshotLocks             sync.Map          // map[string]*sync.RWMutex - held shared by forks and restores reading a snapshot
	exportMu                  sync.Mutex
	activeExports             map[string]context.CancelFunc
	instanceMutations         map[string]int
	forkMetadataMu            sync.Mutex
	macOSBootMu               sync.Mutex // Serialize admission for preserved Mac identities.
	macOSGuestSubnet          netip.Prefix
	macOSAddressMu            sync.Mutex
	macOSPendingAddresses     map[string]netip.Addr // assigned to creates not yet saved
	macOSOnly                 bool
	bootMarkerScans           sync.Map      // map[string]time.Time next allowed boot-marker rescan
	hypervisorStateCache      sync.Map      // map[string]hypervisorStateCacheEntry - last observed hypervisor state per instance
	hostTopology              *HostTopology // Cached host CPU topology
	metrics                   *Metrics
	meter                     metric.Meter
	tracer                    trace.Tracer
	now                       func() time.Time
	writeFile                 func(string, []byte, os.FileMode) error
	deleteInstanceFn          func(context.Context, string) error
	discoverVGPU              func() (devices.VGPUFramework, []devices.VirtualFunction, error)
	createVGPU                func(context.Context, string, string) (*devices.VGPUDevice, error)
	configureVGPU             func(context.Context, string, string) error
	vendorVFIOProfiles        func([]devices.VirtualFunction) (map[string][]devices.VGPUProfileType, error)
	quarantinedVFs            func() (map[string]struct{}, error)
	pickVFIndex               func(n int) int
	destroyVGPU               func(context.Context, devices.VGPUAssignment) error
	reconcileVGPUDevices      func(context.Context, map[string]struct{}) error
	refreshVGPUCapacity       func()
	vgpuAllocationMu          sync.Mutex
	deleteSnapshotFn          func(context.Context, string) error
	ttlReaperDeleteTimeout    time.Duration
	egressProxy               *egressproxy.Service
	egressProxyServiceOptions egressproxy.ServiceOptions
	egressProxyMu             sync.Mutex
	snapshotDefaults          SnapshotPolicy
	compressionMu             sync.Mutex
	compressionJobs           map[string]*compressionJob
	snapshotPrepareLocks      sync.Map // map[string]*sync.Mutex - per-snapshot memory prepare locks
	compressionTimerFactory   func(time.Duration) compressionTimer
	nativeCodecMu             sync.Mutex
	nativeCodecPaths          map[string]string
	imageUsageRecorder        ImageUsageRecorder
	guestAgentReadyProbe      func(context.Context, *StoredMetadata) bool
	guestAgentInfoProbe       func(context.Context, *StoredMetadata) (*guest.GetAgentInfoResponse, error)
	shutdownGuestFn           func(context.Context, hypervisor.VsockDialer, int32) error

	// macOSAgentNotReady holds, per instance id, why a macOS agent probe last failed.
	macOSAgentNotReady sync.Map

	// Shared lifecycle event subscriptions for internal consumers.
	lifecycleEvents *lifecycleSubscribers

	// Cached conservative allocation view for fast admission control.
	admissionAllocationsMu     sync.RWMutex
	admissionAllocations       map[string]resources.InstanceAllocation
	admissionAllocationsLoaded bool
	admissionReconcileOnce     sync.Once

	// Periodic TAP garbage collection reconciler.
	tapGCOnce sync.Once

	// Periodic vGPU reconciler.
	vgpuReconcileOnce     sync.Once
	vgpuReconcileInterval time.Duration

	vfioTermGrace time.Duration

	standbyImportPeers            []string
	standbyImportAllowCPUMismatch bool
	standbyPullClient             *http.Client
	imports                       standbyImports

	// Hypervisor support
	vmStarters               map[hypervisor.Type]hypervisor.VMStarter
	defaultHypervisor        hypervisor.Type // Default hypervisor type when not specified in request
	guestMemoryPolicy        guestmemory.Policy
	restoreSlotsByHypervisor map[hypervisor.Type]chan struct{}
}

// platformStarters is populated by platform-specific init functions.
var platformStarters = make(map[hypervisor.Type]hypervisor.VMStarter)

// NewManager creates a new instances manager.
// If meter is nil, metrics are disabled.
// defaultHypervisor specifies which hypervisor to use when not specified in requests.
func NewManager(p *paths.Paths, imageManager images.Manager, systemManager system.Manager, networkManager network.Manager, deviceManager devices.Manager, volumeManager volumes.Manager, limits ResourceLimits, defaultHypervisor hypervisor.Type, snapshotDefaults SnapshotPolicy, meter metric.Meter, tracer trace.Tracer, memoryPolicy ...guestmemory.Policy) Manager {
	return NewManagerWithConfig(p, imageManager, systemManager, networkManager, deviceManager, volumeManager, limits, defaultHypervisor, snapshotDefaults, ManagerConfig{}, meter, tracer, memoryPolicy...)
}

// NewManagerWithConfig creates a new instances manager with additional manager settings.
func NewManagerWithConfig(p *paths.Paths, imageManager images.Manager, systemManager system.Manager, networkManager network.Manager, deviceManager devices.Manager, volumeManager volumes.Manager, limits ResourceLimits, defaultHypervisor hypervisor.Type, snapshotDefaults SnapshotPolicy, managerConfig ManagerConfig, meter metric.Meter, tracer trace.Tracer, memoryPolicy ...guestmemory.Policy) Manager {
	// Validate and default the hypervisor type
	if defaultHypervisor == "" {
		defaultHypervisor = hypervisor.TypeCloudHypervisor
	}

	policy := guestmemory.DefaultPolicy()
	if len(memoryPolicy) > 0 {
		policy = memoryPolicy[0]
	}
	policy = policy.Normalize()
	managerConfig = managerConfig.Normalize()

	// Initialize VM starters from platform-specific init functions
	vmStarters := make(map[hypervisor.Type]hypervisor.VMStarter, len(platformStarters))
	for hvType, starter := range platformStarters {
		vmStarters[hvType] = hypervisor.WrapVMStarter(hvType, starter)
	}

	m := &manager{
		paths:                    p,
		macOSOnly:                managerConfig.MacOSOnly,
		macOSGuestSubnet:         managerConfig.MacOSGuestSubnet,
		imageManager:             imageManager,
		systemManager:            systemManager,
		networkManager:           networkManager,
		deviceManager:            deviceManager,
		volumeManager:            volumeManager,
		limits:                   limits,
		instanceLocks:            sync.Map{},
		bootMarkerScans:          sync.Map{},
		hostTopology:             detectHostTopology(), // Detect and cache host topology
		vmStarters:               vmStarters,
		defaultHypervisor:        defaultHypervisor,
		now:                      time.Now,
		writeFile:                os.WriteFile,
		meter:                    meter,
		tracer:                   tracer,
		guestMemoryPolicy:        policy,
		restoreSlotsByHypervisor: sharedRestoreSlotsByHypervisor(managerConfig.MaxConcurrentRestoresByHypervisor),
		snapshotDefaults:         snapshotDefaults,
		compressionJobs:          make(map[string]*compressionJob),
		nativeCodecPaths:         make(map[string]string),
		lifecycleEvents:          newLifecycleSubscribersWithBufferSize(managerConfig.LifecycleEventBufferSize),
		guestAgentReadyProbe:     probeGuestAgentReady,

		standbyImportPeers:            managerConfig.StandbyImportPeers,
		standbyImportAllowCPUMismatch: managerConfig.StandbyImportAllowCPUMismatch,
		standbyPullClient:             newStandbyPullClient(managerConfig.StandbyPullTLS),
		imports:                       standbyImports{jobs: make(map[string]*standbyImportJob)},
	}
	m.deleteSnapshotFn = m.deleteSnapshot

	// Initialize metrics if meter is provided
	if meter != nil {
		metrics, err := newInstanceMetrics(meter, tracer, m)
		if err == nil {
			m.metrics = metrics
		}
	}
	m.lifecycleEvents.onDrop = func(ctx context.Context, consumer LifecycleEventConsumer) {
		m.recordLifecycleEventDropped(ctx, consumer, lifecycleEventDropReasonBufferFull)
	}
	if err := m.recoverPendingStandbyCompressionJobs(context.Background()); err != nil {
		logger.FromContext(context.Background()).WarnContext(context.Background(), "failed to recover pending standby compression jobs", "error", err)
	}
	// An interrupted macOS restore can leave the previous disk parked in staging. Failure
	// is logged here; each restore retries recovery for its own instance before swapping.
	if err := m.recoverMacOSRestoreStaging(""); err != nil {
		logger.FromContext(context.Background()).ErrorContext(context.Background(), "macOS restore staging recovery failed", "error", err)
	}

	return m
}

// SetResourceValidator sets the resource validator for aggregate limit checking.
// This is called after initialization to avoid circular dependencies.
func (m *manager) SetResourceValidator(v ResourceValidator) {
	m.resourceValidator = v
}

// SetImageUsageRecorder configures an optional recorder for pre-persistence image usage.
func (m *manager) SetImageUsageRecorder(recorder ImageUsageRecorder) {
	m.imageUsageRecorder = recorder
}

func (m *manager) SubscribeLifecycleEvents(consumer LifecycleEventConsumer) (<-chan LifecycleEvent, func()) {
	return m.lifecycleEvents.Subscribe(consumer)
}

func (m *manager) notifyLifecycleEvent(ctx context.Context, action LifecycleEventAction, inst *Instance) {
	if inst == nil {
		return
	}
	m.updateCachedHypervisorStateFromInstance(inst)
	m.lifecycleEvents.Notify(ctx, LifecycleEvent{
		Action:     action,
		InstanceID: inst.Id,
		Instance:   inst,
	})
}

func (m *manager) notifyLifecycleDelete(ctx context.Context, instanceID string) {
	m.invalidateCachedHypervisorState(instanceID)
	m.lifecycleEvents.Notify(ctx, LifecycleEvent{
		Action:     LifecycleEventDelete,
		InstanceID: instanceID,
	})
}

// getHypervisor creates a hypervisor client for the given socket and type.
// Used for connecting to already-running VMs (e.g., for state queries).
func (m *manager) getHypervisor(socketPath string, hvType hypervisor.Type) (hypervisor.Hypervisor, error) {
	return hypervisor.NewClient(hvType, socketPath)
}

// getVMStarter returns the VM starter for the given hypervisor type.
func (m *manager) getVMStarter(hvType hypervisor.Type) (hypervisor.VMStarter, error) {
	starter, ok := m.vmStarters[hvType]
	if !ok {
		return nil, fmt.Errorf("no VM starter for hypervisor type: %s", hvType)
	}
	return starter, nil
}

func (m *manager) supportsSnapshotBaseReuse(hvType hypervisor.Type) bool {
	caps, ok := hypervisor.CapabilitiesForType(hvType)
	if !ok {
		return false
	}
	return caps.SupportsSnapshotBaseReuse
}

func (m *manager) supportsConcurrentForkPrepare(hvType hypervisor.Type) bool {
	caps, ok := hypervisor.CapabilitiesForType(hvType)
	if !ok {
		return false
	}
	return caps.SupportsConcurrentForkPrepare
}

// getInstanceLock returns the per-instance mutex. Writers must use the export
// gate before taking it; see lockUnlessExporting and lockPreemptingExports.
func (m *manager) getInstanceLock(id string) *sync.RWMutex {
	lock, _ := m.loadOrStoreInstanceLock(id)
	return lock
}

// getSnapshotLock returns the lock forks and restores hold shared while they
// read a snapshot, so the TTL reaper never deletes one out from under them.
func (m *manager) getSnapshotLock(snapshotID string) *sync.RWMutex {
	lock, _ := m.snapshotLocks.LoadOrStore(snapshotID, &sync.RWMutex{})
	return lock.(*sync.RWMutex)
}

// withSnapshotReadLock runs fn holding the snapshot's lock shared and drops the
// lock entry when the snapshot doesn't exist, so unknown IDs don't accumulate.
func (m *manager) withSnapshotReadLock(snapshotID string, fn func() (*Instance, error)) (*Instance, error) {
	lock := m.getSnapshotLock(snapshotID)
	lock.RLock()
	inst, err := fn()
	lock.RUnlock()
	if errors.Is(err, ErrSnapshotNotFound) {
		m.snapshotLocks.Delete(snapshotID)
	}
	return inst, err
}

func (m *manager) loadOrStoreInstanceLock(id string) (*sync.RWMutex, bool) {
	lock, loaded := m.instanceLocks.LoadOrStore(id, &sync.RWMutex{})
	return lock.(*sync.RWMutex), !loaded
}

// maybePersistExitInfo persists exit info to metadata under the instance write lock.
// Called from read paths when in-memory exit info was parsed but not yet persisted.
func (m *manager) maybePersistExitInfo(ctx context.Context, id string) {
	unlock, err := m.lockUnlessExporting(id)
	if err != nil {
		return
	}
	defer unlock()
	m.persistExitInfo(ctx, id)
}

// maybePersistBootMarkers persists boot markers to metadata under lock.
func (m *manager) maybePersistBootMarkers(ctx context.Context, id string) {
	ctx, span := m.tracerOrDefault().Start(ctx, "instances.persist_boot_markers",
		traceWithInstanceID(id),
	)
	defer span.End()
	unlock, err := m.lockUnlessExporting(id)
	if err != nil {
		return
	}
	defer unlock()
	m.persistBootMarkers(ctx, id)
}

func (m *manager) finalizeResolvedInstance(ctx context.Context, inst *Instance) {
	if inst.State == StateStopped && inst.ExitCode != nil {
		m.maybePersistExitInfo(ctx, inst.Id)
	}
	if (inst.State == StateRunning || inst.State == StateInitializing) && inst.BootMarkersHydrated {
		m.maybePersistBootMarkers(ctx, inst.Id)
	}
}

func (m *manager) recordImageUsage(ctx context.Context, imageInfo *images.Image) {
	if m.imageUsageRecorder == nil || imageInfo == nil {
		return
	}
	if err := m.imageUsageRecorder.MarkUsed(ctx, imageInfo.Name, imageInfo.Digest); err != nil {
		log := logger.FromContext(ctx)
		log.WarnContext(ctx, "failed to record image usage", "image", imageInfo.Name, "digest", imageInfo.Digest, "error", err)
	}
}

// CreateInstance creates and starts a new instance
func (m *manager) CreateInstance(ctx context.Context, req CreateInstanceRequest) (*Instance, error) {
	// Note: ID is generated inside createInstance, so we can't lock before calling it.
	// This is safe because:
	// 1. ULID generation is unique
	// 2. Filesystem mkdir is atomic per instance directory
	// 3. Concurrent creates of different instances don't conflict
	inst, err := m.createInstance(ctx, req)
	if err == nil {
		m.notifyLifecycleEvent(ctx, LifecycleEventCreate, inst)
	}
	return inst, err
}

// DeleteInstance stops and deletes an instance.
func (m *manager) DeleteInstance(ctx context.Context, id string) error {
	return m.DeleteInstanceWithOptions(ctx, id, DeleteInstanceOptions{})
}

// DeleteInstanceWithOptions stops and deletes an instance with the supplied options.
func (m *manager) DeleteInstanceWithOptions(ctx context.Context, id string, options DeleteInstanceOptions) error {
	unlock := m.lockPreemptingExports(id)
	defer unlock()

	return m.deleteInstanceLockedWithOptions(ctx, id, options)
}

func (m *manager) deleteInstanceLocked(ctx context.Context, id string) error {
	return m.deleteInstanceLockedWithOptions(ctx, id, DeleteInstanceOptions{})
}

func (m *manager) deleteInstanceLockedWithOptions(ctx context.Context, id string, options DeleteInstanceOptions) error {
	deleteInstance := func(ctx context.Context, id string) error {
		return m.deleteInstanceWithOptions(ctx, id, options)
	}
	if m.deleteInstanceFn != nil {
		deleteInstance = m.deleteInstanceFn
	}
	err := deleteInstance(ctx, id)
	if err == nil {
		m.notifyLifecycleDelete(ctx, id)
		m.instanceLocks.Delete(id)
	}
	return err
}

func (m *manager) ListSnapshots(ctx context.Context, filter *ListSnapshotsFilter) ([]Snapshot, error) {
	return m.listSnapshots(ctx, filter)
}

func (m *manager) GetSnapshot(ctx context.Context, snapshotID string) (*Snapshot, error) {
	return m.getSnapshot(ctx, snapshotID)
}

func (m *manager) CreateSnapshot(ctx context.Context, id string, req CreateSnapshotRequest) (*Snapshot, error) {
	unlock, err := m.lockUnlessExporting(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return m.createSnapshot(ctx, id, req)
}

func (m *manager) DeleteSnapshot(ctx context.Context, snapshotID string) error {
	return m.deleteSnapshot(ctx, snapshotID)
}

// ForkInstance creates a forked copy of an instance.
func (m *manager) ForkInstance(ctx context.Context, id string, req ForkInstanceRequest) (*Instance, error) {
	finish, err := m.admitInstanceMutation(id, false)
	if err != nil {
		return nil, err
	}
	defer finish()
	lock := m.getInstanceLock(id)
	useReadLock := false
	var sourceState State
	// Some hypervisors can safely prepare stopped/standby forks concurrently
	// from the same source. Probe under a short read lock first; running sources
	// and unsupported hypervisors fall back to the normal exclusive fork path.
	lock.RLock()
	if meta, err := m.loadMetadata(id); err == nil {
		source := m.toInstance(ctx, meta)
		sourceState = source.State
		useReadLock = m.supportsConcurrentForkPrepare(meta.HypervisorType) && (source.State == StateStopped || source.State == StateStandby)
	}
	lock.RUnlock()

	var forked *Instance
	var targetState State
	var targetRestoreNeedsSourceLock bool
	if useReadLock {
		// State may have changed after the first probe. Re-load while holding
		// the lock used by forkInstance, and only proceed under RLock if the
		// source is still in a concurrency-safe state.
		lock.RLock()
		if meta, loadErr := m.loadMetadata(id); loadErr == nil {
			source := m.toInstance(ctx, meta)
			sourceState = source.State
			useReadLock = m.supportsConcurrentForkPrepare(meta.HypervisorType) && (source.State == StateStopped || source.State == StateStandby)
		} else {
			useReadLock = false
		}
		if useReadLock {
			forked, targetState, targetRestoreNeedsSourceLock, err = m.forkInstance(ctx, id, req)
		}
		lock.RUnlock()
	}
	if !useReadLock {
		lock.Lock()
		forked, targetState, targetRestoreNeedsSourceLock, err = m.forkInstance(ctx, id, req)
		lock.Unlock()
	}
	if err != nil {
		return nil, err
	}

	inst := forked
	if !forkTargetStateAlreadyApplied(inst, targetState) {
		// Standby -> running forks prepared under RLock can still require the
		// source write lock if Firecracker snapshot paths could not be rewritten
		// and restore must temporarily alias the source data dir.
		if useReadLock && sourceState == StateStandby && targetState == StateRunning && targetRestoreNeedsSourceLock {
			inst, err = m.applyForkTargetStateWithSourceLock(ctx, id, forked.Id, targetState)
		} else {
			inst, err = m.applyForkTargetState(ctx, forked.Id, targetState)
		}
		if err != nil {
			if cleanupErr := m.cleanupForkInstanceOnError(ctx, forked.Id); cleanupErr != nil {
				return nil, fmt.Errorf("apply fork target state: %w; additionally failed to cleanup forked instance %s: %v", err, forked.Id, cleanupErr)
			}
			return nil, fmt.Errorf("apply fork target state: %w", err)
		}
	}
	m.notifyLifecycleEvent(ctx, LifecycleEventFork, inst)
	return inst, nil
}

func (m *manager) applyForkTargetStateWithSourceLock(ctx context.Context, sourceID, forkID string, target State) (*Instance, error) {
	unlock, err := m.lockUnlessExporting(sourceID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	sourceMeta, err := m.loadMetadata(sourceID)
	if err != nil {
		return nil, fmt.Errorf("reload source metadata before aliased fork restore: %w", err)
	}
	source := m.toInstance(ctx, sourceMeta)
	if source.State != StateStandby {
		return nil, fmt.Errorf("%w: cannot restore fork %s with snapshot source alias because source %s is now %s", ErrInvalidState, forkID, sourceID, source.State)
	}
	return m.applyForkTargetState(ctx, forkID, target)
}

func (m *manager) ForkSnapshot(ctx context.Context, snapshotID string, req ForkSnapshotRequest) (*Instance, error) {
	inst, err := m.withSnapshotReadLock(snapshotID, func() (*Instance, error) {
		return m.forkSnapshot(ctx, snapshotID, req)
	})
	if err == nil {
		m.notifyLifecycleEvent(ctx, LifecycleEventFork, inst)
	}
	return inst, err
}

// StandbyInstance puts an instance in standby (pause, snapshot, delete VMM)
func (m *manager) StandbyInstance(ctx context.Context, id string, req StandbyInstanceRequest) (*Instance, error) {
	unlock, err := m.lockUnlessExporting(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if !standbyRequestHasOptions(req) {
		current, err := m.currentInstanceWithoutHydration(ctx, id)
		if err != nil {
			return nil, err
		}
		if current.State == StateStandby {
			return current, nil
		}
	}
	inst, err := m.standbyInstance(ctx, id, req, false)
	if err != nil {
		return nil, m.recoverSourceAfterFailedStandby(ctx, inst, err)
	}
	m.notifyLifecycleEvent(ctx, LifecycleEventStandby, inst)
	return inst, nil
}

// RestoreInstance restores an instance from standby
func (m *manager) RestoreInstance(ctx context.Context, id string) (*Instance, error) {
	unlock := m.lockPreemptingExports(id)
	defer unlock()
	current, err := m.currentInstanceWithoutHydration(ctx, id)
	if err != nil {
		return nil, err
	}
	if current.State == StateRunning || current.State == StateInitializing {
		// A running macOS guest has consumed its checkpoint. One still on disk means an
		// earlier resume failed before removing it, so finish that resume now.
		if current.MacOS != nil && current.HasSnapshot {
			// Initializing without a control socket is a shim still loading the VM. It has
			// not resumed, so the checkpoint it will consume must stay.
			if current.State == StateInitializing && !m.macOSSocketAnswers(ctx, current) {
				return nil, fmt.Errorf("%w: macOS restore is still loading the VM; retry shortly", ErrInvalidState)
			}
			if err := m.finishMacOSResume(id); err != nil {
				return nil, fmt.Errorf("finish resumed restore: %w", err)
			}
			return m.currentInstanceWithoutHydration(ctx, id)
		}
		return current, nil
	}
	if current.State == StatePaused {
		hv, err := m.getHypervisor(current.SocketPath, current.HypervisorType)
		if err != nil {
			return nil, fmt.Errorf("create hypervisor client: %w", err)
		}
		if current.MacOS != nil {
			if err := m.invalidateMacOSCheckpoint(id); err != nil {
				return nil, err
			}
		}
		if err := hv.Resume(ctx); err != nil {
			m.invalidateCachedHypervisorState(id)
			return nil, fmt.Errorf("resume paused vm: %w", err)
		}
		m.storeCachedHypervisorState(id, hypervisor.StateRunning)
		if current.MacOS != nil {
			if err := m.finishMacOSResume(id); err != nil {
				return nil, fmt.Errorf("finish resumed restore: %w", err)
			}
		}
		current, err = m.currentInstanceWithoutHydration(ctx, id)
		if err != nil {
			return nil, err
		}
		m.notifyLifecycleEvent(ctx, LifecycleEventRestore, current)
		return current, nil
	}
	inst, err := m.restoreInstance(ctx, id)
	if err == nil {
		m.notifyLifecycleEvent(ctx, LifecycleEventRestore, inst)
	}
	return inst, err
}

func (m *manager) RestoreSnapshot(ctx context.Context, id string, snapshotID string, req RestoreSnapshotRequest) (*Instance, error) {
	unlock := m.lockPreemptingExports(id)
	defer unlock()
	inst, err := m.withSnapshotReadLock(snapshotID, func() (*Instance, error) {
		return m.restoreSnapshot(ctx, id, snapshotID, req)
	})
	if err == nil {
		m.notifyLifecycleEvent(ctx, LifecycleEventRestore, inst)
	}
	return inst, err
}

// StopInstance stops a running instance, gracefully unless req.Force is set
func (m *manager) StopInstance(ctx context.Context, id string, req StopInstanceRequest) (*Instance, error) {
	unlock, err := m.lockUnlessExporting(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	current, err := m.currentInstanceWithoutHydration(ctx, id)
	if err != nil {
		return nil, err
	}
	if current.State == StateStopped {
		if err := m.markRestartManualStopLocked(ctx, id); err != nil {
			return nil, err
		}
		updated, err := m.currentInstanceWithoutHydration(ctx, id)
		if err != nil {
			return nil, err
		}
		return updated, nil
	}
	if err := m.markRestartManualStopLocked(ctx, id); err != nil {
		return nil, err
	}
	inst, err := m.stopInstance(ctx, id, req)
	if err == nil {
		m.notifyLifecycleEvent(ctx, LifecycleEventStop, inst)
	}
	return inst, err
}

// StartInstance starts a stopped instance with optional command overrides
func (m *manager) StartInstance(ctx context.Context, id string, req StartInstanceRequest) (*Instance, error) {
	unlock, err := m.lockUnlessExporting(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := m.clearRestartStatusLocked(ctx, id); err != nil {
		return nil, err
	}
	if !startRequestHasOverrides(req) {
		current, err := m.currentInstanceWithoutHydration(ctx, id)
		if err != nil {
			return nil, err
		}
		if current.State == StateRunning || current.State == StateInitializing {
			// The API can exit after a clone boots and before its rekey finishes. Finish it
			// here, or the clone keeps its source's SSH host keys.
			if current.IdentityRekeyPending {
				if err := m.rekeyMacOSCloneOnStart(ctx, &current.StoredMetadata); err != nil {
					return nil, err
				}
				return m.currentInstanceWithoutHydration(ctx, id)
			}
			return current, nil
		}
	}
	inst, err := m.startInstance(ctx, id, req)
	if err == nil {
		m.notifyLifecycleEvent(ctx, LifecycleEventStart, inst)
	}
	return inst, err
}

func (m *manager) currentInstanceWithoutHydration(ctx context.Context, id string) (*Instance, error) {
	meta, err := m.loadMetadata(id)
	if err != nil {
		return nil, err
	}
	inst := m.toInstanceWithoutHydration(ctx, meta)
	return &inst, nil
}

func startRequestHasOverrides(req StartInstanceRequest) bool {
	return len(req.Entrypoint) > 0 || len(req.Cmd) > 0
}

func standbyRequestHasOptions(req StandbyInstanceRequest) bool {
	return req.Compression != nil || req.CompressionDelay != nil
}

// UpdateInstance updates mutable properties of a running instance
func (m *manager) UpdateInstance(ctx context.Context, id string, req UpdateInstanceRequest) (*Instance, error) {
	unlock, err := m.lockUnlessExporting(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	inst, err := m.updateInstance(ctx, id, req)
	if err == nil {
		m.notifyLifecycleEvent(ctx, LifecycleEventUpdate, inst)
	}
	return inst, err
}

// DefaultHypervisor returns the effective default hypervisor type used for
// launches that do not specify one. It is deliberately not part of the
// Manager interface — widening that interface would break alternate
// implementations (mocks, wrappers) compiled against this public module — so
// callers that need it type-assert for this method instead.
func (m *manager) DefaultHypervisor() hypervisor.Type {
	return m.defaultHypervisor
}

func (m *manager) listMetadataForReconcile() ([]StoredMetadata, error) {
	files, err := m.listMetadataFilesStrict()
	if err != nil {
		return nil, err
	}
	result := make([]StoredMetadata, 0, len(files))
	for _, file := range files {
		id := filepath.Base(filepath.Dir(file))
		meta, err := m.loadMetadata(id)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			return nil, fmt.Errorf("load metadata for instance %s: %w", id, err)
		}
		result = append(result, meta.StoredMetadata)
	}
	return result, nil
}

// ListInstances returns instances, optionally filtered by the given criteria.
// Pass nil to return all instances.
func (m *manager) ListInstances(ctx context.Context, filter *ListInstancesFilter) ([]Instance, error) {
	ctx, span := m.tracerOrDefault().Start(ctx, "instances.list")
	defer span.End()
	// No lock - eventual consistency is acceptable for list operations.
	// State is derived dynamically, so list is always reasonably current.
	all, err := m.listInstances(ctx)
	if err != nil {
		return nil, err
	}
	result := all
	if filter != nil {
		filtered := make([]Instance, 0, len(all))
		for i := range all {
			if filter.Matches(&all[i]) {
				filtered = append(filtered, all[i])
			}
		}
		result = filtered
	}
	span.SetAttributes(attribute.Int("instances", len(result)))

	persistCtx, persistSpan := m.tracerOrDefault().Start(ctx, "instances.list.persist_boot_markers")
	persisted := 0
	for i := range result {
		inst := result[i]
		if (inst.State == StateRunning || inst.State == StateInitializing) && inst.BootMarkersHydrated {
			m.maybePersistBootMarkers(persistCtx, inst.Id)
			persisted++
		}
	}
	persistSpan.SetAttributes(attribute.Int("persisted", persisted))
	persistSpan.End()

	return result, nil
}

// GetInstance returns an instance by ID, name, or ID prefix.
// Lookup order: exact ID match -> exact name match -> ID prefix match.
// Returns ErrAmbiguousName if prefix matches multiple instances.
func (m *manager) GetInstance(ctx context.Context, idOrName string) (*Instance, error) {
	return m.getInstanceWithMinIDPrefix(ctx, idOrName, 1)
}

func (m *manager) getInstanceWithMinIDPrefix(ctx context.Context, idOrName string, minPrefixLength int) (*Instance, error) {
	// 1. Try exact ID match first (most common case)
	lock := m.getInstanceLock(idOrName)
	lock.RLock()
	inst, err := m.getInstance(ctx, idOrName)
	lock.RUnlock()
	if err == nil {
		m.finalizeResolvedInstance(ctx, inst)
		return inst, nil
	}

	// 2. Resolve exact name or ID prefix from metadata only, then hydrate the
	// single matched instance.
	meta, err := m.findInstanceMetadataByNameOrIDPrefix(ctx, idOrName, minPrefixLength)
	if err != nil {
		return nil, err
	}

	resolvedLock := m.getInstanceLock(meta.Id)
	resolvedLock.RLock()
	inst, err = m.getInstance(ctx, meta.Id)
	resolvedLock.RUnlock()
	if err != nil {
		return nil, err
	}
	m.finalizeResolvedInstance(ctx, inst)
	return inst, nil
}

// StreamInstanceLogs streams instance logs from the specified source
// Returns last N lines, then continues following if follow=true
func (m *manager) StreamInstanceLogs(ctx context.Context, id string, tail int, follow bool, source LogSource) (<-chan string, error) {
	// Note: No lock held during streaming - we read from the file continuously
	// and the file is append-only, so this is safe
	return m.streamInstanceLogs(ctx, id, tail, follow, source)
}

// RotateLogs rotates all instance logs that exceed maxBytes
func (m *manager) RotateLogs(ctx context.Context, maxBytes int64, maxFiles int) error {
	instances, err := m.listInstances(ctx)
	if err != nil {
		return fmt.Errorf("list instances for rotation: %w", err)
	}

	var lastErr error
	for _, inst := range instances {
		logPaths := []string{
			m.paths.InstanceAppLog(inst.Id),
			m.paths.InstanceVMMLog(inst.Id),
			m.paths.InstanceHypemanLog(inst.Id),
			m.paths.InstanceSWTPMLog(inst.Id),
		}
		for _, logPath := range logPaths {
			if err := rotateLogIfNeeded(logPath, maxBytes, maxFiles); err != nil {
				lastErr = err // Continue with other logs, but track error
			}
		}
	}
	return lastErr
}

// AttachVolume attaches a volume to an instance (not yet implemented)
func (m *manager) AttachVolume(ctx context.Context, id string, volumeId string, req AttachVolumeRequest) (*Instance, error) {
	return nil, fmt.Errorf("attach volume not yet implemented")
}

// DetachVolume detaches a volume from an instance (not yet implemented)
func (m *manager) DetachVolume(ctx context.Context, id string, volumeId string) (*Instance, error) {
	return nil, fmt.Errorf("detach volume not yet implemented")
}

// ListRunningInstancesInfo returns info needed for utilization metrics collection.
// Used by the resource manager for VM utilization tracking.
// Includes active VMs in Running or Initializing state.
func (m *manager) ListRunningInstancesInfo(ctx context.Context) ([]resources.InstanceUtilizationInfo, error) {
	instances, err := m.listInstances(ctx)
	if err != nil {
		return nil, err
	}

	infos := make([]resources.InstanceUtilizationInfo, 0, len(instances))
	for _, inst := range instances {
		// Only include active instances (they have a hypervisor process)
		if inst.State != StateRunning && inst.State != StateInitializing {
			continue
		}

		info := resources.InstanceUtilizationInfo{
			ID:            inst.Id,
			Name:          inst.Name,
			HypervisorPID: inst.HypervisorPID,
			// Include allocated resources for utilization ratio calculations
			AllocatedVcpus:       inst.Vcpus,
			AllocatedMemoryBytes: inst.Size + inst.HotplugSize,
		}

		// Derive TAP device name if networking is enabled
		if inst.usesLinuxNetwork() {
			info.TAPDevice = network.GenerateTAPName(inst.Id)
		}
		info.StoragePath = inst.VMStoragePath()

		infos = append(infos, info)
	}

	return infos, nil
}
