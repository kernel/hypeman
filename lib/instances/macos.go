package instances

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kernel/hypeman/lib/forkvm"
	"github.com/kernel/hypeman/lib/healthcheck"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/hypervisor/vz/shimconfig"
	"github.com/kernel/hypeman/lib/images"
	"github.com/kernel/hypeman/lib/instances/phasetracking"
	"github.com/kernel/hypeman/lib/network"
	"github.com/kernel/hypeman/lib/paths"
	restartpolicy "github.com/kernel/hypeman/lib/restart-policy"
	"github.com/kernel/hypeman/lib/system"
)

const macOSAuxStorageFile = paths.MacOSAuxStorageFile

// requireMacOSImageName checks lookup errors before resolving the reference as
// darwin/arm64. The resolved image is validated by checkMacOSCreate.
func (m *manager) requireMacOSImageName(ctx context.Context, name string) error {
	if !m.macOSOnly {
		return nil
	}
	_, err := m.imageManager.GetImage(ctx, name)
	if errors.Is(err, images.ErrNotFound) {
		return nil
	}
	return err
}

// checkMacOSCreate applies macOS machine defaults to a create from a macOS image.
// Linux images pass through unchanged, except on a macOS-only server.
func (m *manager) checkMacOSCreate(req *CreateInstanceRequest, img *images.Image, hvType hypervisor.Type) error {
	if img.MacOS == nil {
		if m.macOSOnly {
			return fmt.Errorf("%w: server is configured for macOS guests only", ErrInvalidRequest)
		}
		return nil
	}
	caps, _ := hypervisor.CapabilitiesForType(hvType)
	prepared := *req
	if err := prepareMacOSCreate(&prepared, img, caps); err != nil {
		return err
	}
	starter, err := m.getVMStarter(hvType)
	if err != nil {
		return err
	}
	config := hypervisor.VMConfig{
		BootMode: hypervisor.BootModeMacOS, VCPUs: prepared.Vcpus, MemoryBytes: prepared.Size,
		MacOS: &hypervisor.MacOSPlatform{HardwareModelData: img.MacOS.HardwareModel, MachineIdentifierData: img.MacOS.MachineIdentifier, AuxStoragePath: macOSAuxStorageFile},
		Disks: []hypervisor.DiskConfig{{Path: paths.MacOSBootDiskFile, Format: hypervisor.DiskFormatASIF, Parents: []string{images.MacOSDiskLayerFile(0)}}},
	}
	if err := validatePlannedVMConfig(starter, hvType, config); err != nil {
		return err
	}
	*req = prepared
	return nil
}

// prepareMacOSCreate validates explicit options before applying machine defaults.
// Rejected requests are unchanged; effective CPU and memory are resolved once.
func prepareMacOSCreate(req *CreateInstanceRequest, img *images.Image, caps hypervisor.Capabilities) error {
	if img.MacOS == nil {
		return fmt.Errorf("%w: image is not a macOS disk bundle", ErrInvalidRequest)
	}
	if !caps.SupportsMacOSBoot {
		return fmt.Errorf("%w: macOS guests require vz on Apple silicon", ErrInvalidRequest)
	}
	if img.Platform != "darwin/arm64" || img.SizeBytes == nil || *img.SizeBytes <= 0 {
		return fmt.Errorf("%w: incomplete macOS image", ErrImageNotReady)
	}
	if req.HotplugSize != 0 || req.OverlaySize != 0 || len(req.Volumes) != 0 || len(req.Devices) != 0 || req.GPU != nil || len(req.Entrypoint) != 0 || len(req.Cmd) != 0 || req.NetworkEgress != nil || len(req.Credentials) != 0 || req.AutoStandby != nil || req.SnapshotPolicy != nil || req.DiskIOBps != 0 || req.NetworkBandwidthDownload != 0 || req.NetworkBandwidthUpload != 0 {
		return fmt.Errorf("%w: experimental macOS supports local disk clone, CPU/RAM, env, tags, expiration and NAT only; Linux commands/volumes, overlays, auto-standby/snapshot policies and I/O shaping are unsupported", ErrInvalidRequest)
	}
	if len(req.Env) != 0 && (req.SkipGuestAgent || !img.MacOS.GuestAgent) {
		return fmt.Errorf("%w: macOS env is delivered by the guest agent; it needs an image with guest_agent and skip_guest_agent unset", ErrInvalidRequest)
	}
	if err := validateMacOSRestartPolicy(req.RestartPolicy); err != nil {
		return err
	}
	if err := validateMacOSHealthCheck(req.HealthCheck, img.MacOS.GuestAgent && !req.SkipGuestAgent); err != nil {
		return err
	}
	size, vcpus := req.Size, req.Vcpus
	if size == 0 {
		size = int64(img.MacOS.Memory)
	}
	if vcpus == 0 {
		vcpus = int(img.MacOS.CPUs)
	}
	if size < 4<<30 || vcpus < 2 || size%(1<<20) != 0 {
		return fmt.Errorf("%w: macOS requires at least 4 GiB in whole MiB and 2 vCPUs", ErrInvalidRequest)
	}
	req.Size, req.Vcpus = size, vcpus
	req.OverlaySize = macOSBootDiskAllowance // Reserve room for the guest's writes, not the whole disk.
	req.SkipGuestAgent = req.SkipGuestAgent || !img.MacOS.GuestAgent
	req.SkipKernelHeaders = true
	return nil
}

func macOSPlatformForCreate(platform *images.MacOSImage, size int64, vcpus int) *images.MacOSImage {
	if platform == nil {
		return nil
	}
	configured := *platform
	configured.Memory, configured.CPUs = uint64(size), uint(vcpus)
	return &configured
}

func validateMacOSRestartPolicy(policy *restartpolicy.Policy) error {
	if policy != nil && policy.Policy == restartpolicy.PolicyOnFailure {
		return fmt.Errorf("%w: macOS supports restart_policy always or never; workload exit status is unavailable", ErrInvalidRequest)
	}
	return nil
}

func checkMacOSUpdate(stored *StoredMetadata, req UpdateInstanceRequest) error {
	if stored.MacOS == nil {
		return nil
	}
	// Env is fixed at create: the guest reads it at boot, never at standby restore.
	if len(req.Env) != 0 || req.AutoStandby != nil || req.NetworkBandwidthDownload != nil || req.NetworkBandwidthUpload != nil {
		return fmt.Errorf("%w: macOS updates support expiration, exec health checks and VM restart policy only", ErrInvalidRequest)
	}
	if err := validateMacOSHealthCheck(req.HealthCheck, stored.GuestAgentEnabled()); err != nil {
		return err
	}
	return validateMacOSRestartPolicy(req.RestartPolicy)
}

func validateMacOSHealthCheck(policy *healthcheck.Policy, agentEnabled bool) error {
	normalized, err := normalizeHealthCheckPolicy(policy)
	if err != nil {
		return err
	}
	if !healthcheck.Enabled(normalized) {
		return nil
	}
	if normalized.Type != healthcheck.TypeExec || !agentEnabled {
		return fmt.Errorf("%w: macOS supports exec health checks with an enabled guest agent only", ErrInvalidRequest)
	}
	return nil
}

// checkMacOSStart refuses starts a macOS-only server or a macOS guest cannot honor.
func (m *manager) checkMacOSStart(stored *StoredMetadata, req StartInstanceRequest) error {
	if err := m.requireMacOSGuest(stored); err != nil {
		return err
	}
	if stored.MacOS != nil && (len(req.Entrypoint) != 0 || len(req.Cmd) != 0) {
		return fmt.Errorf("%w: macOS start does not support command overrides", ErrInvalidRequest)
	}
	return nil
}

// DefaultPlatform returns the create platform: a macOS-only server defaults an
// unset one to darwin/arm64.
func DefaultPlatform(macOSOnly bool, platform string) string {
	if macOSOnly && strings.TrimSpace(platform) == "" {
		return "darwin/arm64"
	}
	return platform
}

// createBootDisk creates the Linux overlay, or the macOS boot disk: the image's
// ASIF chain and auxiliary storage cloned into the instance, with an empty
// writable overlay on top.
func (m *manager) createBootDisk(ctx context.Context, stored *StoredMetadata, img *images.Image) error {
	if stored.MacOS == nil {
		return m.createOverlayDisk(stored.Id, stored.OverlaySize)
	}
	chain, err := images.MacOSDiskChain(m.paths, img.Name, img.Digest)
	if err != nil {
		return err
	}
	aux := filepath.Join(filepath.Dir(chain[0]), images.MacOSMachineAuxFile)
	if err := createMacOSStorage(chain, aux, stored.DataDir); err != nil {
		return err
	}
	stored.MacOSDiskLayers = len(chain)
	if err := m.installMacOSAgentDisk(ctx, stored); err != nil {
		return err
	}
	return m.installMacOSConfigDisk(ctx, stored)
}

// macOSAgentDiskSource returns the host's current guest agent disk. Tests replace it.
var macOSAgentDiskSource = system.MacOSAgentDisk

// installMacOSAgentDisk gives a macOS guest that runs the guest agent a copy of the
// host's current guest agent disk. Each guest keeps its own copy, so saved state
// restores with the disk it was saved with; a cold start takes the host's current
// agent.
func (m *manager) installMacOSAgentDisk(ctx context.Context, stored *StoredMetadata) error {
	if stored.MacOS == nil || !stored.GuestAgentEnabled() {
		return nil
	}
	source, err := macOSAgentDiskSource(ctx, m.paths)
	if err != nil {
		return err
	}
	disk := m.paths.InstanceMacOSAgentDisk(stored.Id)
	staged := disk + ".tmp"
	_ = os.Remove(staged)
	if err := forkvm.CopyRegularFile(source, staged); err != nil {
		return fmt.Errorf("copy macOS agent disk: %w", err)
	}
	if err := os.Chmod(staged, 0400); err != nil {
		_ = os.Remove(staged)
		return err
	}
	return os.Rename(staged, disk)
}

// macOSConfigDiskBuilder writes a config disk holding env. Tests replace it.
var macOSConfigDiskBuilder = system.BuildMacOSConfigDisk

// installMacOSConfigDisk writes the read-only disk carrying a macOS guest's env from
// its metadata, at create and every cold start, so a fork boots with its own env.
// Standby restore keeps the disk it was saved with; env cannot change after create.
func (m *manager) installMacOSConfigDisk(ctx context.Context, stored *StoredMetadata) error {
	disk := m.paths.InstanceMacOSConfigDisk(stored.Id)
	if stored.MacOS == nil || !macOSConfigDiskAttached(stored) {
		if err := os.Remove(disk); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return macOSConfigDiskBuilder(ctx, stored.Env, disk)
}

// macOSConfigDiskAttached reports whether a guest's env reaches it through its agent.
func macOSConfigDiskAttached(stored *StoredMetadata) bool {
	return stored.GuestAgentEnabled() && len(stored.Env) != 0
}

// macOSDisks returns a macOS guest's disks: its boot disk, then, when it runs the
// guest agent, its read-only guest agent disk, then its read-only config disk if it
// has env. The boot disk must come first; VZ does not boot with it second.
func macOSDisks(p *paths.Paths, stored *StoredMetadata) []hypervisor.DiskConfig {
	disks := []hypervisor.DiskConfig{{Path: p.InstanceMacOSBootDisk(stored.Id), Format: hypervisor.DiskFormatASIF, Parents: macOSDiskParents(stored)}}
	if stored.GuestAgentEnabled() {
		disks = append(disks, hypervisor.DiskConfig{Path: p.InstanceMacOSAgentDisk(stored.Id), Readonly: true})
	}
	if macOSConfigDiskAttached(stored) {
		disks = append(disks, hypervisor.DiskConfig{Path: p.InstanceMacOSConfigDisk(stored.Id), Readonly: true})
	}
	return disks
}

// macOSDiskParents returns the read-only layers below a macOS guest's boot overlay.
func macOSDiskParents(stored *StoredMetadata) []string {
	parents := make([]string, stored.MacOSDiskLayers)
	for i := range parents {
		parents[i] = filepath.Join(stored.DataDir, images.MacOSDiskLayerFile(i))
	}
	return parents
}

// usesLinuxNetwork reports whether the instance's network is a hypeman TAP
// allocation or, on macOS, an address on VZ's shared NAT.
func (s *StoredMetadata) usesLinuxNetwork() bool {
	return s.NetworkEnabled && !s.usesPrivateSubnet()
}

// Both per-guest vmnet and userspace networks reserve addresses from the Mac
// pool. Only vmnet installs a host route to the guest.
func (s *StoredMetadata) usesPrivateSubnet() bool {
	return s.usesVmnetNetwork() || (s.NetworkEnabled && usesUserspaceNetwork(s.HypervisorType))
}

func usesUserspaceNetwork(t hypervisor.Type) bool {
	caps, _ := hypervisor.CapabilitiesForType(t)
	return caps.NetworkAttachment == hypervisor.AttachmentUserspace
}

// Shared-NAT VZ guests also move to a private subnet when forked.
func (s *StoredMetadata) forkNeedsSubnet() bool {
	caps, _ := hypervisor.CapabilitiesForType(s.HypervisorType)
	return s.NetworkEnabled && s.MacOS == nil && caps.NetworkAttachment != hypervisor.AttachmentTAP
}

// usesVmnetNetwork reports whether the instance gets its own vmnet network. A vz
// guest restored from a snapshot keeps the MAC it was saved with, so clones of one
// guest share a MAC and must not share a network.
func (s *StoredMetadata) usesVmnetNetwork() bool {
	return s.NetworkEnabled && (s.MacOS != nil || s.Vmnet)
}

// isNetworkedVZLinux reports a guest that belongs on its own vmnet network, whether or
// not it is on one yet.
func (s *StoredMetadata) isNetworkedVZLinux() bool {
	caps, _ := hypervisor.CapabilitiesForType(s.HypervisorType)
	return s.NetworkEnabled && s.MacOS == nil && caps.NetworkAttachment == hypervisor.AttachmentVMNet
}

// moveToVmnet moves a vz Linux guest on the shared NAT to its own vmnet network, where
// it gets a new address. Other guests are unchanged.
func (s *StoredMetadata) moveToVmnet() {
	if s.isNetworkedVZLinux() && !s.Vmnet {
		s.Vmnet = true
		s.IP = ""
	}
}

// applyGuestSubnet gives a guest on its own subnet its MAC and, if it has none, an
// address, and returns its network config. A macOS guest takes its own MAC; a
// Linux guest keeps its MAC or gets a new unique one. No Linux TAP is allocated.
// Other instances get nil.
func (m *manager) applyGuestSubnet(stored *StoredMetadata) (*network.NetworkConfig, error) {
	if !stored.usesPrivateSubnet() {
		return nil, nil
	}
	if stored.MacOS != nil {
		stored.MAC = stored.MacOS.MAC
	} else if stored.MAC == "" {
		used, err := m.storedMACs(stored.Id)
		if err != nil {
			return nil, err
		}
		mac, err := network.NewUniqueMAC(used)
		if err != nil {
			return nil, fmt.Errorf("generate guest MAC: %w", err)
		}
		stored.MAC = mac
	}
	if err := m.assignMacOSAddress(stored); err != nil {
		return nil, err
	}
	subnet, err := macOSGuestSubnet(stored.IP)
	if err != nil {
		return nil, err
	}
	cfg := &network.NetworkConfig{MAC: stored.MAC, IP: stored.IP, Netmask: macOSGuestNetmask, Gateway: subnet.Addr().Next().String()}
	if usesUserspaceNetwork(stored.HypervisorType) {
		// firecracker-macos uses a /30. Keep the same address pair in our /29 slot.
		cfg.Netmask = "255.255.255.252"
	}
	// Linux guests keep the configured DNS server, as on the shared NAT; macOS guests
	// get theirs from vmnet's DHCP.
	if stored.MacOS == nil {
		cfg.DNS = m.networkManager.GetDNSServer()
	}
	return cfg, nil
}

// admitMacOSBoot holds the macOS boot lock and checks socket paths and identity
// and MAC admission before a macOS guest boots. The returned release ends the hold; for
// other guests it does nothing.
func (m *manager) admitMacOSBoot(ctx context.Context, stored *StoredMetadata) (func(), error) {
	if stored.MacOS == nil {
		return func() {}, nil
	}
	if err := checkMacOSSocketPaths(stored); err != nil {
		return nil, err
	}
	m.macOSBootMu.Lock()
	if err := m.checkMacOSBootAvailable(ctx, stored); err != nil {
		m.macOSBootMu.Unlock()
		return nil, err
	}
	return m.macOSBootMu.Unlock, nil
}

func (m *manager) macOSVMConfig(inst *Instance) hypervisor.VMConfig {
	c := hypervisor.VMConfig{BootMode: hypervisor.BootModeMacOS, VCPUs: inst.Vcpus, MemoryBytes: inst.Size, VsockCID: inst.VsockCID, VsockSocket: inst.VsockSocket,
		MacOS: &hypervisor.MacOSPlatform{HardwareModelData: inst.MacOS.HardwareModel, MachineIdentifierData: inst.MacOS.MachineIdentifier, AuxStoragePath: filepath.Join(inst.DataDir, macOSAuxStorageFile)},
		Disks: macOSDisks(m.paths, &inst.StoredMetadata)}
	if inst.NetworkEnabled {
		c.Networks = []hypervisor.NetworkConfig{{MAC: inst.MAC, IP: inst.IP, Netmask: macOSGuestNetmask, Vmnet: true}}
	}
	return c
}
func initialBootPhase(stored *StoredMetadata) phasetracking.Phase {
	if stored.MacOS != nil {
		phase, _ := macOSRunningPhase(stored)
		return phase
	}
	return phasetracking.PhaseInitializing
}
func (m *manager) checkMacOSIdentityAvailable(ctx context.Context, stored *StoredMetadata) error {
	// A shim left by an interrupted boot or restore may still be loading the VM
	// before it opens its socket. Booting another would run two VMs on one disk.
	pids, err := findVZShimPIDs(stored.SocketPath)
	if err != nil {
		return fmt.Errorf("check for a running vz-shim: %w", err)
	}
	if len(pids) > 0 {
		return fmt.Errorf("%w: a vz-shim (pid %d) is already running for this instance; if an interrupted operation left it, wait for it or delete the instance", ErrInvalidState, pids[0])
	}
	return m.forEachOtherInstance(stored.Id, "check Mac identity admission", func(meta *metadata) error {
		if meta.MacOS == nil || !bytes.Equal(meta.MacOS.MachineIdentifier, stored.MacOS.MachineIdentifier) {
			return nil
		}
		state := m.deriveStateWithoutHydration(ctx, &meta.StoredMetadata).State
		if state.RequiresVMM() || state == StateUnknown {
			return fmt.Errorf("%w: macOS template identity is already in use by instance %s; stop it first", ErrInsufficientResources, meta.Id)
		}
		return nil
	})
}

// maxMacOSSocketPath is the longest Unix socket path macOS accepts: sun_path holds
// 104 bytes including the terminating NUL.
const maxMacOSSocketPath = 103

// checkMacOSSocketPaths refuses a VZ boot whose control or vsock socket path is too
// long to bind. Otherwise the shim starts the VM and only then fails to listen.
func checkMacOSSocketPaths(stored *StoredMetadata) error {
	if stored.HypervisorType != hypervisor.TypeVZ {
		return nil
	}
	for _, path := range []string{stored.SocketPath, stored.VsockSocket} {
		if len(path) > maxMacOSSocketPath {
			return fmt.Errorf("%w: socket path %s is %d bytes, over the %d-byte macOS limit; use a shorter data_dir", ErrInvalidRequest, path, len(path), maxMacOSSocketPath)
		}
	}
	return nil
}

// GuestAgentEnabled reports whether exec, copy, readiness and shutdown may use the
// shared guest agent. A macOS image must declare it; hand-written metadata that
// leaves SkipGuestAgent unset does not enable it.
func (s *StoredMetadata) GuestAgentEnabled() bool {
	return !s.SkipGuestAgent && (s.MacOS == nil || s.MacOS.GuestAgent)
}

// programMarkerSettled reports that no workload-start marker is awaited. macOS
// guests have no Linux workload marker, so only agent readiness is probed.
func programMarkerSettled(stored *StoredMetadata) bool {
	return stored.MacOS != nil || stored.ProgramStartedAt != nil
}

// guestAgentReadyExecutable is the readiness probe command. Darwin provides true
// in /usr/bin, not /bin.
func guestAgentReadyExecutable(stored *StoredMetadata) string {
	if stored.MacOS != nil {
		return "/usr/bin/true"
	}
	return "/bin/true"
}

// macOSMinStopTimeout is the shortest graceful stop window, in seconds, given to a
// macOS guest, so a normal stop can record a graceful receipt and strict export waits.
const macOSMinStopTimeout = 30

// admitGuestOperation applies the server's guest-type restriction. Operation-specific
// admission follows at the caller, under the instance lock.
func (m *manager) admitGuestOperation(stored *StoredMetadata) error {
	return m.requireMacOSGuest(stored)
}

// VMStoragePath is the disk a macOS VM process holds open, used to find that process.
// Linux guests return empty: their hypervisor PID is the whole guest.
func (s *StoredMetadata) VMStoragePath() string {
	if s.MacOS == nil || s.DataDir == "" {
		return ""
	}
	return filepath.Join(s.DataDir, paths.MacOSBootDiskFile)
}

// macOSStopReceiptPath is where the vz-shim records that the guest stopped the VM.
func macOSStopReceiptPath(stored *StoredMetadata) string {
	return filepath.Join(stored.DataDir, shimconfig.StopReceiptFile)
}

// requireMacOSGuest refuses Linux guests on a macOS-only server.
func (m *manager) requireMacOSGuest(stored *StoredMetadata) error {
	if m.macOSOnly && stored.MacOS == nil {
		return fmt.Errorf("%w: server is configured for macOS guests only", ErrInvalidRequest)
	}
	return nil
}

// macOSShimGone reports whether a macOS guest's shim died without removing its
// control socket, as after SIGKILL. Nothing accepts on the socket and the
// recorded shim is gone, so the guest is stopped rather than Unknown.
func macOSShimGone(stored *StoredMetadata, err error) bool {
	if stored.MacOS == nil || !errors.Is(err, syscall.ECONNREFUSED) {
		return false
	}
	return stored.HypervisorPID == nil || !ProcessExists(*stored.HypervisorPID)
}

// macOSStateWithoutShim is the state of a macOS guest whose control socket is
// missing or refuses connections. A shim left by an interrupted boot or restore
// opens its socket only after the VM starts, so a live shim means Initializing:
// stop and delete then kill it instead of skipping termination. If no shim is
// found, no stop ran, so the guest's resources are also released for admission.
func (m *manager) macOSStateWithoutShim(stored *StoredMetadata) stateResult {
	m.invalidateCachedHypervisorState(stored.Id)
	pid, err := vzShimOwner(stored.SocketPath)
	if err != nil {
		errMsg := fmt.Sprintf("look for a vz-shim without a control socket: %v", err)
		return stateResult{State: StateUnknown, Error: &errMsg}
	}
	if pid != 0 {
		return stateResult{State: StateInitializing}
	}
	m.setAdmissionAllocationActive(stored, false)
	if m.hasSnapshot(stored.DataDir) {
		return stateResult{State: StateStandby}
	}
	return stateResult{State: StateStopped}
}

// macOSSocketAnswers reports whether a macOS guest's control socket answers a query.
// A shim still loading the VM has not opened it yet.
func (m *manager) macOSSocketAnswers(ctx context.Context, inst *Instance) bool {
	hv, err := m.getHypervisor(inst.SocketPath, inst.HypervisorType)
	if err != nil {
		return false
	}
	_, err = hv.GetVMInfo(ctx)
	return err == nil
}

// findVZShimPIDs lists vz-shim processes by control socket. Tests replace it.
var findVZShimPIDs = hypervisor.VZShimPIDs

// macOSBootMAC is the MAC a networked macOS guest boots with: the one recorded at
// its last boot, else its image's.
func macOSBootMAC(stored *StoredMetadata) string {
	if stored.MAC != "" {
		return stored.MAC
	}
	return stored.MacOS.MAC
}

// sameMACAddress compares MACs regardless of case and separator.
func sameMACAddress(a, b string) bool {
	x, errA := net.ParseMAC(a)
	y, errB := net.ParseMAC(b)
	if errA != nil || errB != nil {
		return a != "" && strings.EqualFold(a, b)
	}
	return bytes.Equal(x, y)
}

// vzShimOwner finds the vz-shim for socketPath when no live shim PID is recorded,
// as after the API dies mid-boot or mid-restore. More than one is ambiguous.
func vzShimOwner(socketPath string) (int, error) {
	if socketPath == "" {
		return 0, nil
	}
	pids, err := findVZShimPIDs(socketPath)
	if err != nil {
		return 0, err
	}
	switch len(pids) {
	case 0:
		return 0, nil
	case 1:
		return pids[0], nil
	}
	return 0, fmt.Errorf("multiple vz-shim processes for socket %s: %v", socketPath, pids)
}

// macOSShimRefusing reports whether a macOS guest's control socket exists but
// nothing accepts on it, as after the shim is SIGKILLed.
func macOSShimRefusing(stored *StoredMetadata) bool {
	if stored.MacOS == nil {
		return false
	}
	conn, err := net.DialTimeout("unix", stored.SocketPath, time.Second)
	if err != nil {
		return errors.Is(err, syscall.ECONNREFUSED)
	}
	conn.Close()
	return false
}

// macOSRunningPhase matches deriveRunningState: an agent-enabled guest runs once
// the agent is ready; otherwise it runs from boot. A zero time is clamped to the
// phase start by the caller.
func macOSRunningPhase(stored *StoredMetadata) (phasetracking.Phase, time.Time) {
	if !stored.GuestAgentEnabled() {
		return phasetracking.PhaseRunning, time.Time{}
	}
	if stored.GuestAgentReadyAt == nil {
		return phasetracking.PhaseInitializing, time.Time{}
	}
	return phasetracking.PhaseRunning, *stored.GuestAgentReadyAt
}
