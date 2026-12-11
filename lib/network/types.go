package network

import "time"

// DefaultUploadBurstMultiplier is the default multiplier applied to guaranteed upload rate
// to calculate the burst ceiling. This allows VMs to burst above their guaranteed rate
// when other VMs are not using their full bandwidth allocation.
// Configurable via UPLOAD_BURST_MULTIPLIER environment variable.
const DefaultUploadBurstMultiplier = 4

// DefaultDownloadBurstMultiplier is the default multiplier for the TBF burst bucket size.
// A larger bucket allows faster initial burst before settling to sustained rate.
// Configurable via DOWNLOAD_BURST_MULTIPLIER environment variable.
const DefaultDownloadBurstMultiplier = 4

// Network represents a virtual network for instances
type Network struct {
	Name      string // "default", "internal"
	Subnet    string // "192.168.0.0/16"
	Gateway   string // "192.168.0.1"
	Bridge    string // "vmbr0" (derived from kernel)
	Isolated  bool   // Bridge_slave isolation mode
	Default   bool   // True for default network
	CreatedAt time.Time
}

// Allocation represents a network allocation for an instance
type Allocation struct {
	InstanceID   string
	InstanceName string
	Network      string
	IP           string
	MAC          string
	TAPDevice    string
	Gateway      string // Gateway IP for this network
	Netmask      string // Netmask in dotted decimal notation
	DNS          string // DNS server for guest configuration
	State        string // "running", "standby" (derived from CH or snapshot)
	ClassID      string // HTB class ID actually assigned (may differ from deriveClassID if collision occurred)
}

// NetworkConfig is the configuration returned after allocation
type NetworkConfig struct {
	IP        string
	MAC       string
	Gateway   string
	Netmask   string
	DNS       string
	TAPDevice string
}

// AllocateRequest is the request to allocate network for an instance
// Always allocates from the default network
type AllocateRequest struct {
	// BeforeCreateTAP persists a reservation after collision checks, before any host link change.
	BeforeCreateTAP func(*NetworkConfig) error `json:"-"`
	InstanceID      string
	InstanceName    string
	DownloadBps     int64 // Download rate limit in bytes/sec (external→VM, TAP egress TBF)
	UploadBps       int64 // Upload rate limit in bytes/sec (VM→external, HTB class rate)
	UploadCeilBps   int64 // Upload ceiling in bytes/sec (HTB burst when bandwidth available, 0 = same as UploadBps)
}
