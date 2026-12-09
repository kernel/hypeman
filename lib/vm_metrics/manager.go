package vm_metrics

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/kernel/hypeman/lib/logger"
	"github.com/kernel/hypeman/lib/network"
	"go.opentelemetry.io/otel/metric"
)

// Manager collects and exposes VM resource utilization metrics.
// It reads from /proc and TAP interfaces to gather real-time statistics.
type Manager struct {
	mu                    sync.RWMutex
	source                InstanceSource
	otel                  *otelMetrics
	log                   *slog.Logger
	vmLabelBudget         int
	vmLabelBudgetExceeded bool
	vmLabelBudgetEvents   int64
	peakMemoryRSSObserver func(context.Context, string, int64)
}

// NewManager creates a new VM metrics manager.
func NewManager() *Manager {
	return &Manager{
		log:           slog.Default(),
		vmLabelBudget: 200,
	}
}

// SetPeakMemoryRSSObserver registers a callback for each collected instance RSS.
func (m *Manager) SetPeakMemoryRSSObserver(observer func(context.Context, string, int64)) {
	m.mu.Lock()
	m.peakMemoryRSSObserver = observer
	m.mu.Unlock()
}

// SetInstanceSource sets the source for instance information.
// Must be called before collecting metrics.
func (m *Manager) SetInstanceSource(source InstanceSource) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.source = source
}

// SetLogger sets the logger used for guardrail transition logs.
func (m *Manager) SetLogger(log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.log = log
}

// SetVMLabelBudget sets the max expected number of per-VM labeled series.
func (m *Manager) SetVMLabelBudget(budget int) {
	if budget <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.vmLabelBudget = budget
}

// InitializeOTel sets up OpenTelemetry metrics.
// If meter is nil, OTel metrics are disabled.
func (m *Manager) InitializeOTel(meter metric.Meter) error {
	if meter == nil {
		return nil
	}

	otel, err := newOTelMetrics(meter, m)
	if err != nil {
		return err
	}

	m.mu.Lock()
	m.otel = otel
	m.mu.Unlock()

	return nil
}

// observeVMLabelBudget checks current per-VM metric cardinality against budget.
// Returns true when transitioning into over-budget state.
func (m *Manager) observeVMLabelBudget(ctx context.Context, observedInstances int) bool {
	m.mu.Lock()
	budget := m.vmLabelBudget
	if budget <= 0 {
		budget = 1
	}
	log := m.log
	wasOverBudget := m.vmLabelBudgetExceeded
	isOverBudget := observedInstances > budget
	if isOverBudget && !wasOverBudget {
		m.vmLabelBudgetEvents++
	}
	m.vmLabelBudgetExceeded = isOverBudget
	m.mu.Unlock()

	if log == nil {
		log = slog.Default()
	}
	if isOverBudget && !wasOverBudget {
		log.WarnContext(ctx, "vm metrics label budget exceeded", "observed_instances", observedInstances, "budget", budget)
		return true
	}
	if !isOverBudget && wasOverBudget {
		log.InfoContext(ctx, "vm metrics label budget recovered", "observed_instances", observedInstances, "budget", budget)
	}
	return false
}

func (m *Manager) vmLabelBudgetEventCount() int64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.vmLabelBudgetEvents
}

// GetInstanceStats collects metrics for a single instance.
// Returns nil if the instance is not running or stats cannot be collected.
func (m *Manager) GetInstanceStats(ctx context.Context, info InstanceInfo) *VMStats {
	log := logger.FromContext(ctx)

	stats := &VMStats{
		InstanceID:           info.ID,
		InstanceName:         info.Name,
		AllocatedVcpus:       info.AllocatedVcpus,
		AllocatedMemoryBytes: info.AllocatedMemoryBytes,
	}

	// Read /proc stats if we have a hypervisor PID
	if info.HypervisorPID != nil {
		pid := *info.HypervisorPID

		// Read CPU from /proc/<pid>/stat
		cpuUsec, err := ReadProcStat(pid)
		if err != nil {
			log.DebugContext(ctx, "failed to read proc stat", "instance_id", info.ID, "pid", pid, "error", err)
		} else {
			stats.CPUUsec = cpuUsec
		}

		// Read memory from /proc/<pid>/statm
		rssBytes, vmsBytes, err := ReadProcStatm(pid)
		if err != nil {
			log.DebugContext(ctx, "failed to read proc statm", "instance_id", info.ID, "pid", pid, "error", err)
		} else {
			stats.MemoryRSSBytes = rssBytes
			stats.MemoryVMSBytes = vmsBytes
		}
	}

	// Virtualization.framework runs guest CPU and memory in a separate XPC process,
	// not the shim. Add those processes so the totals describe the whole guest.
	for _, pid := range relatedVMPIDs(info.StoragePath) {
		if cpuUsec, err := ReadProcStat(pid); err == nil {
			stats.CPUUsec += cpuUsec
		}
		if rssBytes, vmsBytes, err := ReadProcStatm(pid); err == nil {
			stats.MemoryRSSBytes += rssBytes
			stats.MemoryVMSBytes += vmsBytes
		}
	}

	// Read TAP stats if we have a TAP device
	if info.TAPDevice != "" {
		rxBytes, txBytes, err := ReadTAPStats(info.TAPDevice)
		if err != nil {
			log.DebugContext(ctx, "failed to read TAP stats", "instance_id", info.ID, "tap", info.TAPDevice, "error", err)
		} else {
			// TAP stats are from host perspective, swap for VM perspective:
			// - TAP rx_bytes = host receives = VM transmits
			// - TAP tx_bytes = host transmits = VM receives
			stats.NetRxBytes = txBytes
			stats.NetTxBytes = rxBytes
		}
	}

	return stats
}

// ReadInstanceMemoryRSSBytes returns the combined resident set size (in bytes)
// for the hypervisor process and any related platform VM processes.
func ReadInstanceMemoryRSSBytes(pid *int, storagePath string) (int64, error) {
	var total uint64
	var measured bool
	var firstErr error

	if pid != nil {
		rssBytes, _, err := ReadProcStatm(*pid)
		if err != nil {
			firstErr = err
		} else {
			total += rssBytes
			measured = true
		}
	}

	for _, relatedPID := range relatedVMPIDs(storagePath) {
		if pid != nil && relatedPID == *pid {
			continue
		}
		rssBytes, _, err := ReadProcStatm(relatedPID)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		total += rssBytes
		measured = true
	}

	if !measured {
		if firstErr != nil {
			return 0, firstErr
		}
		return 0, fmt.Errorf("hypervisor PID is unavailable")
	}
	return int64(total), nil
}

// CollectAll gathers metrics for all running VMs.
// Used by OTel metrics callback.
func (m *Manager) CollectAll(ctx context.Context) ([]VMStats, error) {
	m.mu.RLock()
	source := m.source
	peakObserver := m.peakMemoryRSSObserver
	m.mu.RUnlock()

	if source == nil {
		return nil, nil
	}

	instances, err := source.ListRunningInstancesForMetrics()
	if err != nil {
		return nil, err
	}

	var stats []VMStats
	for _, info := range instances {
		s := m.GetInstanceStats(ctx, info)
		if s != nil {
			if peakObserver != nil {
				peakObserver(ctx, s.InstanceID, int64(s.MemoryRSSBytes))
			}
			stats = append(stats, *s)
		}
	}

	return stats, nil
}

// BuildInstanceInfo creates an InstanceInfo from instance metadata.
// This is a helper for the API layer to avoid duplicating TAP name logic.
func BuildInstanceInfo(id, name string, pid *int, networkEnabled bool, vcpus int, memoryBytes int64) InstanceInfo {
	info := InstanceInfo{
		ID:                   id,
		Name:                 name,
		HypervisorPID:        pid,
		AllocatedVcpus:       vcpus,
		AllocatedMemoryBytes: memoryBytes,
	}

	if networkEnabled {
		info.TAPDevice = network.GenerateTAPName(id)
	}

	return info
}
