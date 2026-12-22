package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/go-viper/mapstructure/v2"
	"github.com/kernel/hypeman/lib/accesstoken"
	"github.com/kernel/hypeman/lib/jwtauth"
	"github.com/kernel/hypeman/lib/peertls"
	"github.com/kernel/hypeman/lib/snapshot"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/env"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/providers/structs"
	"github.com/knadh/koanf/v2"
)

func getHostname() string {
	if h, err := os.Hostname(); err == nil {
		return h
	}
	return "unknown"
}

// getBuildVersion extracts version info from Go's embedded build info.
// Returns git short hash + "-dirty" suffix if uncommitted changes, or "unknown" if unavailable.
func getBuildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}

	var revision string
	var dirty bool
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			revision = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}

	if revision == "" {
		return "unknown"
	}

	// Use short hash (8 chars)
	if len(revision) > 8 {
		revision = revision[:8]
	}
	if dirty {
		revision += "-dirty"
	}
	return revision
}

// NetworkConfig holds network bridge and interface settings.
type NetworkConfig struct {
	BridgeName              string `koanf:"bridge_name"`
	SubnetCIDR              string `koanf:"subnet_cidr"`
	SubnetGateway           string `koanf:"subnet_gateway"`
	UplinkInterface         string `koanf:"uplink_interface"`
	DNSServer               string `koanf:"dns_server"`
	UploadBurstMultiplier   int    `koanf:"upload_burst_multiplier"`
	DownloadBurstMultiplier int    `koanf:"download_burst_multiplier"`
	// MacOSSubnetCIDR is the pool macOS guest networks come from: one /29 per guest.
	MacOSSubnetCIDR string `koanf:"macos_subnet_cidr"`
}

// CaddyConfig holds Caddy reverse-proxy / ingress settings.
type CaddyConfig struct {
	ListenAddress   string `koanf:"listen_address"`
	AdminAddress    string `koanf:"admin_address"`
	AdminPort       int    `koanf:"admin_port"`
	InternalDNSPort int    `koanf:"internal_dns_port"`
	StopOnShutdown  bool   `koanf:"stop_on_shutdown"`
}

// ACMEConfig holds ACME / TLS certificate settings.
type ACMEConfig struct {
	Email                 string `koanf:"email"`
	DNSProvider           string `koanf:"dns_provider"`
	CA                    string `koanf:"ca"`
	FallbackCA            string `koanf:"fallback_ca"`
	FallbackEABKeyID      string `koanf:"fallback_eab_key_id"`
	FallbackEABMACKey     string `koanf:"fallback_eab_mac_key"`
	DNSPropagationTimeout string `koanf:"dns_propagation_timeout"`
	DNSResolvers          string `koanf:"dns_resolvers"`
	AllowedDomains        string `koanf:"allowed_domains"`
	CloudflareAPIToken    string `koanf:"cloudflare_api_token"`
}

// APIConfig holds API ingress settings (exposes Hypeman API via Caddy).
type APIConfig struct {
	Hostname     string `koanf:"hostname"`
	TLS          bool   `koanf:"tls"`
	ListenPorts  []int  `koanf:"listen_ports"`
	RedirectHTTP bool   `koanf:"redirect_http"`
}

// MetricsConfig holds metrics endpoint settings.
type MetricsConfig struct {
	ListenAddress               string `koanf:"listen_address"`
	Port                        int    `koanf:"port"`
	VMLabelBudget               int    `koanf:"vm_label_budget"`
	ResourceRefreshInterval     string `koanf:"resource_refresh_interval"`
	AllocationReconcileInterval string `koanf:"allocation_reconcile_interval"`
}

// OtelConfig holds OpenTelemetry settings.
type OtelConfig struct {
	Enabled                  bool    `koanf:"enabled"`
	Endpoint                 string  `koanf:"endpoint"`
	ServiceName              string  `koanf:"service_name"`
	ServiceInstanceID        string  `koanf:"service_instance_id"`
	Insecure                 bool    `koanf:"insecure"`
	MetricExportInterval     string  `koanf:"metric_export_interval"`
	SuccessfulGetSampleRatio float64 `koanf:"successful_get_sample_ratio"`
}

// LoggingConfig holds log rotation and level settings.
type LoggingConfig struct {
	Level          string `koanf:"level"`
	MaxSize        string `koanf:"max_size"`
	MaxFiles       int    `koanf:"max_files"`
	RotateInterval string `koanf:"rotate_interval"`
}

// ImagesAutoDeleteConfig holds server-wide image retention settings.
type ImagesAutoDeleteConfig struct {
	Enabled   bool     `koanf:"enabled"`
	UnusedFor string   `koanf:"unused_for"`
	Allowed   []string `koanf:"allowed"`
}

// OCICacheGCConfig holds settings for the OCI blob cache garbage collector.
type OCICacheGCConfig struct {
	Enabled    bool   `koanf:"enabled"`
	Interval   string `koanf:"interval"`
	MinBlobAge string `koanf:"min_blob_age"`
}

// ImagesConfig holds image-management settings.
type ImagesConfig struct {
	AutoDelete ImagesAutoDeleteConfig `koanf:"auto_delete"`
	OCICacheGC OCICacheGCConfig       `koanf:"oci_cache_gc"`
}

// BuildConfig holds source-to-image build system settings.
type BuildConfig struct {
	MaxConcurrentSourceBuilds int           `koanf:"max_concurrent_source_builds"`
	BuilderImage              string        `koanf:"builder_image"`
	Timeout                   int           `koanf:"timeout"`
	SecretsDir                string        `koanf:"secrets_dir"`
	DockerSocket              string        `koanf:"docker_socket"`
	Retention                 string        `koanf:"retention"` // how long finished builds are kept
	RetentionDuration         time.Duration `koanf:"-"`         // parsed by Validate
}

// BuildersConfig holds builder resource settings.
type BuildersConfig struct {
	MaxCount          int           `koanf:"max_count"`
	DefaultDiskSizeGb int           `koanf:"default_disk_size_gb"`
	MaxDiskSizeGb     int           `koanf:"max_disk_size_gb"`
	IdleTTL           string        `koanf:"idle_ttl"` // duration; empty or "0" disables the destructive idle reaper
	IdleTTLDuration   time.Duration `koanf:"-"`        // parsed by Validate
}

// PeeringConfig configures the host-to-host channel used by features such as
// standby transfer. Hypeman serves peer routes only on ListenAddress, a private
// address, with TLS terminated in hypeman. Peers authenticate with certificates
// issued by CAFile, and a peer's certificate name must match one of Peers, in
// both directions. Without ListenAddress no peer route is served.
type PeeringConfig struct {
	ListenAddress string   `koanf:"listen_address"`
	CertFile      string   `koanf:"cert_file"`
	KeyFile       string   `koanf:"key_file"`
	CAFile        string   `koanf:"ca_file"`
	Peers         []string `koanf:"peers"`
}

// InstancesConfig holds instance-manager internal settings.
type InstancesConfig struct {
	StandbyImportAllowCPUMismatch bool `koanf:"standby_import_allow_cpu_mismatch"`
	LifecycleEventBufferSize      int  `koanf:"lifecycle_event_buffer_size"`
}

// AutoStandbyConfig holds auto-standby controller settings.
type AutoStandbyConfig struct {
	// MaxConcurrent caps how many auto-standby operations (VM pause + memory
	// snapshot write) run at once per host.
	MaxConcurrent int `koanf:"max_concurrent"`
	// MaxHold caps how long an auto-standby hold lasts. A hold only needs to
	// cover connection setup, not the instance's whole idle timeout.
	MaxHold         string        `koanf:"max_hold"`
	MaxHoldDuration time.Duration `koanf:"-"` // parsed by Validate
}

// RegistryConfig holds OCI registry settings.
type RegistryConfig struct {
	URL        string `koanf:"url"`
	Insecure   bool   `koanf:"insecure"`
	CACertFile string `koanf:"ca_cert_file"`
}

// LimitsConfig holds per-instance and aggregate resource limits.
type LimitsConfig struct {
	MaxVcpusPerInstance   int     `koanf:"max_vcpus_per_instance"`
	MaxMemoryPerInstance  string  `koanf:"max_memory_per_instance"`
	MaxTotalVolumeStorage string  `koanf:"max_total_volume_storage"`
	MaxConcurrentBuilds   int     `koanf:"max_concurrent_builds"`
	MaxConcurrentPushes   int     `koanf:"max_concurrent_pushes"`
	PushTimeout           string  `koanf:"push_timeout"`
	MaxOverlaySize        string  `koanf:"max_overlay_size"`
	MaxImageStorage       float64 `koanf:"max_image_storage"`
}

// OversubscriptionConfig holds oversubscription ratios (1.0 = no oversubscription).
type OversubscriptionConfig struct {
	CPU     float64 `koanf:"cpu"`
	Memory  float64 `koanf:"memory"`
	Disk    float64 `koanf:"disk"`
	Network float64 `koanf:"network"`
	DiskIO  float64 `koanf:"disk_io"`
}

// CapacityConfig holds hard resource capacity limits (empty = auto-detect from host).
type CapacityConfig struct {
	Disk    string `koanf:"disk"`
	Network string `koanf:"network"`
	DiskIO  string `koanf:"disk_io"`
}

// HypervisorConfig holds hypervisor settings.
type HypervisorConfig struct {
	Default                          string                  `koanf:"default"`
	CloudHypervisorDefaultVersion    string                  `koanf:"cloud_hypervisor_default_version"`
	FirecrackerBinaryPath            string                  `koanf:"firecracker_binary_path"`
	FirecrackerMaxConcurrentRestores int                     `koanf:"firecracker_max_concurrent_restores"`
	FirecrackerJailer                FirecrackerJailerConfig `koanf:"firecracker_jailer"`
	Memory                           HypervisorMemoryConfig  `koanf:"memory"`
}

// FirecrackerJailerConfig runs firecracker VMs under the firecracker jailer as a
// dedicated uid/gid. Off by default.
type FirecrackerJailerConfig struct {
	Enabled bool `koanf:"enabled"`
	// BinaryPath overrides the jailer embedded with each firecracker version.
	// Required when firecracker_binary_path is set.
	BinaryPath string `koanf:"binary_path"`
	UID        int    `koanf:"uid"`
	GID        int    `koanf:"gid"`
}

// HypervisorMemoryConfig holds guest memory management settings.
type HypervisorMemoryConfig struct {
	Enabled            bool                             `koanf:"enabled"`
	KernelPageInitMode string                           `koanf:"kernel_page_init_mode"`
	ReclaimEnabled     bool                             `koanf:"reclaim_enabled"`
	VZBalloonRequired  bool                             `koanf:"vz_balloon_required"`
	ActiveBallooning   HypervisorActiveBallooningConfig `koanf:"active_ballooning"`
}

// HypervisorActiveBallooningConfig holds runtime host-driven reclaim settings.
type HypervisorActiveBallooningConfig struct {
	Enabled                               bool   `koanf:"enabled"`
	PollInterval                          string `koanf:"poll_interval"`
	PressureHighWatermarkAvailablePercent int    `koanf:"pressure_high_watermark_available_percent"`
	PressureLowWatermarkAvailablePercent  int    `koanf:"pressure_low_watermark_available_percent"`
	ProtectedFloorPercent                 int    `koanf:"protected_floor_percent"`
	ProtectedFloorMinBytes                string `koanf:"protected_floor_min_bytes"`
	MinAdjustmentBytes                    string `koanf:"min_adjustment_bytes"`
	PerVmMaxStepBytes                     string `koanf:"per_vm_max_step_bytes"`
	PerVmCooldown                         string `koanf:"per_vm_cooldown"`
}

// SnapshotCompressionDefaultConfig holds default snapshot compression settings.
type SnapshotCompressionDefaultConfig struct {
	Enabled   bool   `koanf:"enabled"`
	Algorithm string `koanf:"algorithm"`
	Level     *int   `koanf:"level"`
}

// SnapshotConfig holds snapshot defaults.
type SnapshotConfig struct {
	CompressionDefault SnapshotCompressionDefaultConfig `koanf:"compression_default"`
}

// GPUConfig holds GPU-related settings.
type GPUConfig struct {
	ProfileCacheTTL       string `koanf:"profile_cache_ttl"`
	VFQuarantineThreshold int    `koanf:"vf_quarantine_threshold"`
}

// Config is the top-level Hypeman server configuration.
type Config struct {
	Port          string `koanf:"port"`
	ListenAddress string `koanf:"listen_address"` // Empty preserves listening on all interfaces.
	DataDir       string `koanf:"data_dir"`
	JwtSecret     string `koanf:"jwt_secret"`
	Env           string `koanf:"env"`
	Version       string `koanf:"version"`
	MacOSOnly     bool   `koanf:"macos_only"` // Experimental: omit Linux boot downloads and reject Linux creates.

	// JwtVerificationSecrets accepts additional keys without using them to sign tokens.
	JwtVerificationSecrets []string `koanf:"jwt_verification_secrets"`

	// RevokedTokenHashes lists hex SHA-256 digests of API tokens to reject
	// even though they are signed with JwtSecret and not yet expired.
	RevokedTokenHashes []string `koanf:"revoked_token_hashes"`

	// JwtCallerDetails records the subject of secret-signed tokens and logs
	// each caller's subject and address. See docs/jwt-rotation.md.
	JwtCallerDetails bool `koanf:"jwt_caller_details"`

	// OAuth names the authorization servers whose access tokens are accepted
	// as API tokens, and the audiences those tokens must be issued for.
	OAuth accesstoken.Config `koanf:"oauth"`

	Network          NetworkConfig          `koanf:"network"`
	Caddy            CaddyConfig            `koanf:"caddy"`
	ACME             ACMEConfig             `koanf:"acme"`
	API              APIConfig              `koanf:"api"`
	Metrics          MetricsConfig          `koanf:"metrics"`
	Otel             OtelConfig             `koanf:"otel"`
	Logging          LoggingConfig          `koanf:"logging"`
	Images           ImagesConfig           `koanf:"images"`
	Build            BuildConfig            `koanf:"build"`
	Builders         BuildersConfig         `koanf:"builders"`
	Instances        InstancesConfig        `koanf:"instances"`
	Peering          PeeringConfig          `koanf:"peering"`
	AutoStandby      AutoStandbyConfig      `koanf:"auto_standby"`
	Registry         RegistryConfig         `koanf:"registry"`
	Limits           LimitsConfig           `koanf:"limits"`
	Oversubscription OversubscriptionConfig `koanf:"oversubscription"`
	Capacity         CapacityConfig         `koanf:"capacity"`
	Hypervisor       HypervisorConfig       `koanf:"hypervisor"`
	Snapshot         SnapshotConfig         `koanf:"snapshot"`
	GPU              GPUConfig              `koanf:"gpu"`
}

// GetDefaultConfigPaths returns the default config file paths to search.
// Returns paths in order of precedence (first found wins).
func GetDefaultConfigPaths() []string {
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "darwin" {
		// /etc/hypeman is where a system install keeps the config. Tools run
		// without HOME (metro-api starts hypeman-token with an empty
		// environment) only find it there.
		return []string{
			filepath.Join(home, ".config", "hypeman", "config.yaml"),
			"/etc/hypeman/config.yaml",
		}
	}
	// Linux: check /etc first, then user config
	return []string{
		"/etc/hypeman/config.yaml",
		filepath.Join(home, ".config", "hypeman", "config.yaml"),
	}
}

// defaultConfig returns a Config struct with all default values set.
func defaultConfig() *Config {
	return &Config{
		Port:      "4973",
		DataDir:   "/var/lib/hypeman",
		JwtSecret: "",
		Env:       "unset",
		Version:   getBuildVersion(),

		Network: NetworkConfig{
			BridgeName:              "vmbr0",
			SubnetCIDR:              "10.100.0.0/16",
			SubnetGateway:           "",
			UplinkInterface:         "",
			DNSServer:               "1.1.1.1",
			UploadBurstMultiplier:   4,
			DownloadBurstMultiplier: 4,
			MacOSSubnetCIDR:         "192.168.128.0/20",
		},

		Caddy: CaddyConfig{
			ListenAddress:   "0.0.0.0",
			AdminAddress:    "127.0.0.1",
			AdminPort:       0,
			InternalDNSPort: 0,
			StopOnShutdown:  true,
		},

		ACME: ACMEConfig{
			Email:                 "",
			DNSProvider:           "",
			CA:                    "",
			FallbackCA:            "",
			FallbackEABKeyID:      "",
			FallbackEABMACKey:     "",
			DNSPropagationTimeout: "",
			DNSResolvers:          "",
			AllowedDomains:        "",
			CloudflareAPIToken:    "",
		},

		API: APIConfig{
			Hostname:     "",
			TLS:          true,
			RedirectHTTP: true,
		},

		Metrics: MetricsConfig{
			ListenAddress:               "127.0.0.1",
			Port:                        9464,
			VMLabelBudget:               200,
			ResourceRefreshInterval:     "120s",
			AllocationReconcileInterval: "120s",
		},

		Otel: OtelConfig{
			Enabled:                  false,
			Endpoint:                 "127.0.0.1:4317",
			ServiceName:              "hypeman",
			ServiceInstanceID:        getHostname(),
			Insecure:                 true,
			MetricExportInterval:     "60s",
			SuccessfulGetSampleRatio: 0.1,
		},

		Logging: LoggingConfig{
			Level:          "info",
			MaxSize:        "50MB",
			MaxFiles:       1,
			RotateInterval: "5m",
		},

		Images: ImagesConfig{
			AutoDelete: ImagesAutoDeleteConfig{
				Enabled:   false,
				UnusedFor: "720h",
				Allowed:   []string{},
			},
			OCICacheGC: OCICacheGCConfig{
				Enabled:    false,
				Interval:   "1h",
				MinBlobAge: "1h",
			},
		},

		Build: BuildConfig{
			MaxConcurrentSourceBuilds: 2,
			BuilderImage:              "", // empty = build from embedded Dockerfile on first run
			Timeout:                   600,
			SecretsDir:                "",
			DockerSocket:              "/var/run/docker.sock",
			Retention:                 "2h",
		},

		Builders: BuildersConfig{
			MaxCount:          0, // unlimited
			DefaultDiskSizeGb: 50,
			MaxDiskSizeGb:     0,  // unlimited
			IdleTTL:           "", // disabled
		},

		Instances: InstancesConfig{
			LifecycleEventBufferSize: 256,
		},

		AutoStandby: AutoStandbyConfig{
			MaxConcurrent: 16,
			MaxHold:       "10s",
		},

		Registry: RegistryConfig{
			URL:        "localhost:4973",
			Insecure:   false,
			CACertFile: "",
		},

		Limits: LimitsConfig{
			MaxVcpusPerInstance:   16,
			MaxMemoryPerInstance:  "32GB",
			MaxTotalVolumeStorage: "",
			MaxConcurrentBuilds:   1,
			MaxConcurrentPushes:   2,
			PushTimeout:           "30m",
			MaxOverlaySize:        "100GB",
			MaxImageStorage:       0.2,
		},

		Oversubscription: OversubscriptionConfig{
			CPU:     4.0,
			Memory:  1.0,
			Disk:    1.0,
			Network: 2.0,
			DiskIO:  2.0,
		},

		Capacity: CapacityConfig{
			Disk:    "",
			Network: "",
			DiskIO:  "",
		},

		Hypervisor: HypervisorConfig{
			Default:                          "firecracker",
			CloudHypervisorDefaultVersion:    "",
			FirecrackerBinaryPath:            "",
			FirecrackerMaxConcurrentRestores: 32,
			Memory: HypervisorMemoryConfig{
				Enabled:            false,
				KernelPageInitMode: "hardened",
				ReclaimEnabled:     true,
				VZBalloonRequired:  true,
				ActiveBallooning: HypervisorActiveBallooningConfig{
					Enabled:                               false,
					PollInterval:                          "2s",
					PressureHighWatermarkAvailablePercent: 10,
					PressureLowWatermarkAvailablePercent:  15,
					ProtectedFloorPercent:                 50,
					ProtectedFloorMinBytes:                "536870912",
					MinAdjustmentBytes:                    "67108864",
					PerVmMaxStepBytes:                     "268435456",
					PerVmCooldown:                         "5s",
				},
			},
		},

		Snapshot: SnapshotConfig{
			CompressionDefault: SnapshotCompressionDefaultConfig{
				Enabled:   false,
				Algorithm: "zstd",
				Level:     intPtr(snapshot.DefaultSnapshotCompressionZstdLevel),
			},
		},

		GPU: GPUConfig{
			ProfileCacheTTL:       "30m",
			VFQuarantineThreshold: 2,
		},
	}
}

// Load loads configuration with the following precedence (highest to lowest):
//
//  1. Environment variables — uses double-underscore (__) as the nesting
//     separator: PORT, DATA_DIR, JWT_SECRET for top-level keys and
//     CADDY__LISTEN_ADDRESS, NETWORK__BRIDGE_NAME, etc. for nested keys.
//  2. YAML config file (if found)
//  3. Default values
//
// The configPath parameter specifies an explicit config file path.
// If empty, searches default locations based on OS.
// Returns an error if an explicitly provided configPath cannot be loaded.
func Load(configPath string) (*Config, error) {
	k := koanf.New(".")

	// 1. Load defaults first
	defaults := defaultConfig()
	if err := k.Load(structs.Provider(defaults, "koanf"), nil); err != nil {
		return nil, fmt.Errorf("failed to load default config: %w", err)
	}
	// registry.insecure has no static default: when left unset it is derived
	// from the registry URL after the file and env layers are loaded.
	k.Delete("registry.url")
	k.Delete("registry.insecure")

	// 2. Load from YAML config file
	explicitPath := configPath != ""
	if !explicitPath {
		// Search default paths (best-effort, file may not exist)
		for _, path := range GetDefaultConfigPaths() {
			if _, err := os.Stat(path); err == nil {
				configPath = path
				break
			}
		}
	}
	if configPath != "" {
		if err := k.Load(file.Provider(configPath), yaml.Parser()); err != nil {
			if explicitPath {
				// Explicit path must be loadable
				return nil, fmt.Errorf("failed to load config from %s: %w", configPath, err)
			}
			// Auto-discovered path failed — continue with defaults + env
		}
	}

	// 3. Overlay environment variables (highest precedence)
	// The "__" delimiter maps double-underscore in env var names to nested
	// koanf key separators: CADDY__LISTEN_ADDRESS → caddy.listen_address.
	// Single underscores are preserved: JWT_SECRET → jwt_secret (top-level).
	var verificationSecrets []string
	if value := os.Getenv("JWT_VERIFICATION_SECRETS"); value != "" {
		if err := json.Unmarshal([]byte(value), &verificationSecrets); err != nil || verificationSecrets == nil {
			return nil, fmt.Errorf("JWT_VERIFICATION_SECRETS must be a JSON array of strings")
		}
	}
	envProvider := env.ProviderWithValue("", "__", func(key string, value string) (string, interface{}) {
		if value == "" {
			return "", nil
		}
		if key == "JWT_VERIFICATION_SECRETS" {
			return "jwt_verification_secrets", verificationSecrets
		}
		return strings.ToLower(key), value
	})
	_ = k.Load(envProvider, nil)

	// 4. Unmarshal to Config struct
	var cfg Config
	if err := k.Unmarshal("", &cfg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}
	// Decode the oauth block again, rejecting unknown keys: a misspelled key
	// would otherwise be dropped and leave the block meaning something else.
	cfg.OAuth = accesstoken.Config{}
	if err := k.UnmarshalWithConf("oauth", &cfg.OAuth, koanf.UnmarshalConf{DecoderConfig: &mapstructure.DecoderConfig{
		TagName:          "koanf",
		WeaklyTypedInput: true,
		ErrorUnused:      true,
		Result:           &cfg.OAuth,
	}}); err != nil {
		return nil, fmt.Errorf("invalid oauth config: %w", err)
	}
	cfg.Registry.URL = CanonicalRegistryURL(cfg.Registry.URL, cfg.ListenAddress, cfg.Port)
	if !hasKeyFold(k, "registry.insecure") {
		cfg.Registry.Insecure = cfg.defaultRegistryInsecure()
	}
	cfg.expandPathFields()

	// Empty is allowed here (the server fails later); a shipped placeholder is
	// never acceptable, so refuse to start with a key anyone can read.
	if cfg.JwtSecret != "" && jwtauth.IsWeakSecret(cfg.JwtSecret) {
		return nil, errors.New("jwt_secret is a published placeholder, not a secret; set a unique random value (openssl rand -hex 32)")
	}

	return &cfg, nil
}

// hasKeyFold reports whether k contains any key matching target ignoring ASCII
// case, matching mapstructure's case-insensitive field unmarshaling.
func hasKeyFold(k *koanf.Koanf, target string) bool {
	for _, key := range k.Keys() {
		if strings.EqualFold(key, target) {
			return true
		}
	}
	return false
}

// CanonicalRegistryURL resolves registry.url for both the registry.insecure
// default and the builder VMs, so the two cannot disagree. An empty URL means
// the built-in registry on the API listener. A scheme is lowercased, because
// later code matches it case-sensitively.
func CanonicalRegistryURL(registryURL, listenAddress, port string) string {
	if registryURL == "" {
		if port == "" {
			port = "4973"
		}
		return net.JoinHostPort(defaultRegistryHost(listenAddress), port)
	}
	if scheme, rest, ok := strings.Cut(registryURL, "://"); ok {
		return strings.ToLower(scheme) + "://" + rest
	}
	return registryURL
}

// defaultRegistryHost returns the host used for the built-in registry URL when
// registry.url is empty: localhost when the API binds all interfaces, or the
// specific ListenAddress otherwise.
func defaultRegistryHost(listenAddress string) string {
	addr := strings.Trim(listenAddress, "[]")
	switch addr {
	case "", "0.0.0.0", "::":
		return "localhost"
	default:
		return addr
	}
}

// defaultRegistryInsecure reports whether builders should default to plain HTTP
// when registry.insecure is omitted. A CA bundle or https:// URL keeps TLS; an
// explicit http:// URL uses plain HTTP; otherwise bare host:port targets are
// plain HTTP only when they match the API listener serving the built-in /v2
// registry.
func (c *Config) defaultRegistryInsecure() bool {
	if c.Registry.CACertFile != "" {
		return false
	}
	registryURL := CanonicalRegistryURL(c.Registry.URL, c.ListenAddress, c.Port)
	if strings.HasPrefix(registryURL, "http://") {
		return true
	}
	if strings.HasPrefix(registryURL, "https://") {
		return false
	}
	host, port, err := net.SplitHostPort(registryURL)
	if err != nil || port != c.Port {
		return false
	}
	listenAddr := strings.Trim(c.ListenAddress, "[]")
	switch listenAddr {
	case "", "0.0.0.0", "::":
		switch host {
		case "localhost", "127.0.0.1", "::1":
			return true
		default:
			gw := c.defaultNetworkGateway()
			return gw != "" && host == gw
		}
	case "127.0.0.1", "::1", "localhost":
		return host == listenAddr || host == "localhost"
	default:
		return host == listenAddr
	}
}

// defaultNetworkGateway returns the host address guests see on the default
// network. It mirrors lib/network's EffectiveDefaultNetwork, which imports this
// package.
func (c *Config) defaultNetworkGateway() string {
	if runtime.GOOS == "darwin" {
		return "192.168.64.1" // VZ shared NAT; the Linux bridge settings do not apply
	}
	if c.Network.SubnetGateway != "" {
		return c.Network.SubnetGateway
	}
	subnet, err := netip.ParsePrefix(c.Network.SubnetCIDR)
	if err != nil {
		return ""
	}
	return subnet.Masked().Addr().Next().String()
}

func (c *Config) expandPathFields() {
	if c.DataDir != "" {
		// Direct lookups of data_dir must agree with filepath.Join's handling of "..".
		c.DataDir = filepath.Clean(expandHomePath(c.DataDir))
	}
	c.Build.SecretsDir = expandHomePath(c.Build.SecretsDir)
	c.Build.DockerSocket = expandHomePath(c.Build.DockerSocket)
	c.Registry.CACertFile = expandHomePath(c.Registry.CACertFile)
	c.Hypervisor.FirecrackerBinaryPath = expandHomePath(c.Hypervisor.FirecrackerBinaryPath)
	c.Hypervisor.FirecrackerJailer.BinaryPath = expandHomePath(c.Hypervisor.FirecrackerJailer.BinaryPath)
}

func expandHomePath(path string) string {
	// Only "~/"-prefixed paths expand; "", "~", and absolute/relative paths
	// (none of which start with "~/") are returned unchanged.
	if !strings.HasPrefix(path, "~/") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	return filepath.Join(home, path[2:])
}

// sharedAddressSpace is RFC 6598 carrier-grade NAT space, which some providers
// use for private networks.
var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

func (t PeeringConfig) validate() error {
	for i, pattern := range t.Peers {
		if err := peertls.ValidatePattern(pattern); err != nil {
			return fmt.Errorf("peering.peers[%d]: %w", i, err)
		}
	}
	if t.ListenAddress == "" && len(t.Peers) == 0 {
		return nil
	}
	if t.CertFile == "" || t.KeyFile == "" || t.CAFile == "" || len(t.Peers) == 0 {
		return fmt.Errorf("peering.cert_file, key_file, ca_file and peers are all required to enable peering")
	}
	if t.ListenAddress == "" {
		return nil
	}
	host, _, err := net.SplitHostPort(t.ListenAddress)
	if err != nil {
		return fmt.Errorf("peering.listen_address: %w", err)
	}
	// Exports carry guest memory and disks, so the listener must never be reachable
	// from a public network, even through a wildcard bind.
	addr, err := netip.ParseAddr(host)
	if err != nil || !(addr.IsPrivate() || addr.IsLoopback() || sharedAddressSpace.Contains(addr.Unmap())) {
		return fmt.Errorf("peering.listen_address must be a private or loopback IP address, got %q", host)
	}
	return nil
}

// Validate checks configuration values for correctness.
// Returns an error if any configuration value is invalid.
func (c *Config) Validate() error {
	if c.DataDir == "" {
		return fmt.Errorf("data_dir must not be empty")
	}
	// Validate OAuth first so partial or invalid OAuth configuration fails with
	// an OAuth error rather than a missing-secret error.
	if _, err := accesstoken.New(c.OAuth, nil, nil); err != nil {
		return err
	}
	if err := c.validateSecretSettings(); err != nil {
		return err
	}
	if c.MacOSOnly && (runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" || c.Hypervisor.Default != "vz") {
		return fmt.Errorf("macos_only requires vz on Apple silicon")
	}
	if pool, err := netip.ParsePrefix(c.Network.MacOSSubnetCIDR); err != nil || !pool.Addr().Is4() || pool.Bits() < 8 || pool.Bits() > 29 {
		return fmt.Errorf("network.macos_subnet_cidr must be an IPv4 prefix from /8 to /29, got %q", c.Network.MacOSSubnetCIDR)
	} else if linux, err := netip.ParsePrefix(c.Network.SubnetCIDR); err == nil && linux.Overlaps(pool) {
		return fmt.Errorf("network.macos_subnet_cidr %s overlaps network.subnet_cidr %s", pool, linux)
	}
	if err := c.validateAPIListenPorts(); err != nil {
		return err
	}
	if strings.TrimSpace(c.Metrics.ListenAddress) == "" {
		return fmt.Errorf("metrics.listen_address must not be empty")
	}
	if (c.ACME.FallbackEABKeyID == "") != (c.ACME.FallbackEABMACKey == "") {
		return fmt.Errorf("acme.fallback_eab_key_id and acme.fallback_eab_mac_key must be set together")
	}
	if c.ACME.FallbackEABKeyID != "" && c.ACME.FallbackCA == "" {
		return fmt.Errorf("acme.fallback_eab_key_id requires acme.fallback_ca")
	}
	if c.Metrics.Port < 1 || c.Metrics.Port > 65535 {
		return fmt.Errorf("metrics.port must be between 1 and 65535, got %d", c.Metrics.Port)
	}
	if c.Metrics.VMLabelBudget <= 0 {
		return fmt.Errorf("metrics.vm_label_budget must be positive, got %d", c.Metrics.VMLabelBudget)
	}
	if strings.TrimSpace(c.Metrics.ResourceRefreshInterval) == "" {
		return fmt.Errorf("metrics.resource_refresh_interval must not be empty")
	}
	interval, err := time.ParseDuration(c.Metrics.ResourceRefreshInterval)
	if err != nil {
		return fmt.Errorf("metrics.resource_refresh_interval must be a valid duration, got %q: %w", c.Metrics.ResourceRefreshInterval, err)
	}
	if interval <= 0 {
		return fmt.Errorf("metrics.resource_refresh_interval must be positive, got %q", c.Metrics.ResourceRefreshInterval)
	}
	if strings.TrimSpace(c.Metrics.AllocationReconcileInterval) == "" {
		return fmt.Errorf("metrics.allocation_reconcile_interval must not be empty")
	}
	reconcileInterval, err := time.ParseDuration(c.Metrics.AllocationReconcileInterval)
	if err != nil {
		return fmt.Errorf("metrics.allocation_reconcile_interval must be a valid duration, got %q: %w", c.Metrics.AllocationReconcileInterval, err)
	}
	if reconcileInterval <= 0 {
		return fmt.Errorf("metrics.allocation_reconcile_interval must be positive, got %q", c.Metrics.AllocationReconcileInterval)
	}
	if c.Otel.MetricExportInterval != "" {
		if _, err := time.ParseDuration(c.Otel.MetricExportInterval); err != nil {
			return fmt.Errorf("otel.metric_export_interval must be a valid duration, got %q: %w", c.Otel.MetricExportInterval, err)
		}
	}
	if c.Otel.SuccessfulGetSampleRatio < 0 || c.Otel.SuccessfulGetSampleRatio > 1 {
		return fmt.Errorf("otel.successful_get_sample_ratio must be between 0 and 1, got %v", c.Otel.SuccessfulGetSampleRatio)
	}
	if c.Oversubscription.CPU <= 0 {
		return fmt.Errorf("oversubscription.cpu must be positive, got %v", c.Oversubscription.CPU)
	}
	if c.Oversubscription.Memory <= 0 {
		return fmt.Errorf("oversubscription.memory must be positive, got %v", c.Oversubscription.Memory)
	}
	if c.Oversubscription.Disk <= 0 {
		return fmt.Errorf("oversubscription.disk must be positive, got %v", c.Oversubscription.Disk)
	}
	if c.Oversubscription.Network <= 0 {
		return fmt.Errorf("oversubscription.network must be positive, got %v", c.Oversubscription.Network)
	}
	if c.Oversubscription.DiskIO <= 0 {
		return fmt.Errorf("oversubscription.disk_io must be positive, got %v", c.Oversubscription.DiskIO)
	}
	if c.Network.UploadBurstMultiplier < 1 {
		return fmt.Errorf("network.upload_burst_multiplier must be >= 1, got %v", c.Network.UploadBurstMultiplier)
	}
	if c.Network.DownloadBurstMultiplier < 1 {
		return fmt.Errorf("network.download_burst_multiplier must be >= 1, got %v", c.Network.DownloadBurstMultiplier)
	}
	if c.Build.MaxConcurrentSourceBuilds <= 0 {
		return fmt.Errorf("build.max_concurrent_source_builds must be positive, got %d", c.Build.MaxConcurrentSourceBuilds)
	}
	if c.GPU.VFQuarantineThreshold < 1 {
		return fmt.Errorf("gpu.vf_quarantine_threshold must be >= 1, got %d", c.GPU.VFQuarantineThreshold)
	}
	if c.Limits.MaxConcurrentPushes <= 0 {
		return fmt.Errorf("limits.max_concurrent_pushes must be positive, got %d", c.Limits.MaxConcurrentPushes)
	}
	pushTimeout, err := time.ParseDuration(c.Limits.PushTimeout)
	if err != nil {
		return fmt.Errorf("limits.push_timeout must be a valid duration, got %q: %w", c.Limits.PushTimeout, err)
	}
	if pushTimeout <= 0 {
		return fmt.Errorf("limits.push_timeout must be positive, got %q", c.Limits.PushTimeout)
	}
	if c.Build.Timeout <= 0 {
		return fmt.Errorf("build.timeout must be positive, got %d", c.Build.Timeout)
	}
	retention, err := time.ParseDuration(c.Build.Retention)
	if err != nil {
		return fmt.Errorf("build.retention must be a valid duration, got %q: %w", c.Build.Retention, err)
	}
	if retention <= 0 {
		return fmt.Errorf("build.retention must be positive, got %q", c.Build.Retention)
	}
	c.Build.RetentionDuration = retention
	if c.Builders.MaxCount < 0 {
		return fmt.Errorf("builders.max_count must be >= 0, got %d", c.Builders.MaxCount)
	}
	if c.Builders.DefaultDiskSizeGb <= 0 {
		return fmt.Errorf("builders.default_disk_size_gb must be positive, got %d", c.Builders.DefaultDiskSizeGb)
	}
	if c.Builders.MaxDiskSizeGb < 0 {
		return fmt.Errorf("builders.max_disk_size_gb must be >= 0, got %d", c.Builders.MaxDiskSizeGb)
	}
	if c.Builders.MaxDiskSizeGb > 0 && c.Builders.DefaultDiskSizeGb > c.Builders.MaxDiskSizeGb {
		return fmt.Errorf("builders.default_disk_size_gb %d exceeds builders.max_disk_size_gb %d", c.Builders.DefaultDiskSizeGb, c.Builders.MaxDiskSizeGb)
	}
	c.Builders.IdleTTLDuration = 0
	if c.Builders.IdleTTL != "" {
		ttl, err := time.ParseDuration(c.Builders.IdleTTL)
		if err != nil {
			return fmt.Errorf("builders.idle_ttl must be a valid duration: %w", err)
		}
		if ttl < 0 {
			return fmt.Errorf("builders.idle_ttl must be >= 0, got %s", c.Builders.IdleTTL)
		}
		c.Builders.IdleTTLDuration = ttl
	}
	if c.Hypervisor.FirecrackerMaxConcurrentRestores < 0 {
		return fmt.Errorf("hypervisor.firecracker_max_concurrent_restores must be >= 0, got %d", c.Hypervisor.FirecrackerMaxConcurrentRestores)
	}
	if jc := c.Hypervisor.FirecrackerJailer; jc.Enabled {
		if jc.BinaryPath == "" && c.Hypervisor.FirecrackerBinaryPath != "" {
			return fmt.Errorf("hypervisor.firecracker_jailer.binary_path is required when hypervisor.firecracker_binary_path is set")
		}
		if jc.UID <= 0 || jc.GID <= 0 {
			return fmt.Errorf("hypervisor.firecracker_jailer.uid and gid must be > 0 when the jailer is enabled, got uid=%d gid=%d", jc.UID, jc.GID)
		}
	}
	if err := c.Peering.validate(); err != nil {
		return err
	}
	if c.Instances.LifecycleEventBufferSize <= 0 {
		return fmt.Errorf("instances.lifecycle_event_buffer_size must be positive, got %d", c.Instances.LifecycleEventBufferSize)
	}
	if c.AutoStandby.MaxConcurrent <= 0 {
		return fmt.Errorf("auto_standby.max_concurrent must be positive, got %d", c.AutoStandby.MaxConcurrent)
	}
	maxHold, err := time.ParseDuration(c.AutoStandby.MaxHold)
	if err != nil {
		return fmt.Errorf("auto_standby.max_hold must be a valid duration, got %q: %w", c.AutoStandby.MaxHold, err)
	}
	if maxHold <= 0 {
		return fmt.Errorf("auto_standby.max_hold must be positive, got %q", c.AutoStandby.MaxHold)
	}
	c.AutoStandby.MaxHoldDuration = maxHold
	if err := validateDuration("images.auto_delete.unused_for", c.Images.AutoDelete.UnusedFor); err != nil {
		return err
	}
	for i, pattern := range c.Images.AutoDelete.Allowed {
		c.Images.AutoDelete.Allowed[i] = strings.TrimSpace(pattern)
	}
	ociCacheGCInterval, err := time.ParseDuration(c.Images.OCICacheGC.Interval)
	if err != nil {
		return fmt.Errorf("images.oci_cache_gc.interval must be a valid duration, got %q: %w", c.Images.OCICacheGC.Interval, err)
	}
	if ociCacheGCInterval <= 0 {
		return fmt.Errorf("images.oci_cache_gc.interval must be positive, got %q", c.Images.OCICacheGC.Interval)
	}
	ociCacheGCMinBlobAge, err := time.ParseDuration(c.Images.OCICacheGC.MinBlobAge)
	if err != nil {
		return fmt.Errorf("images.oci_cache_gc.min_blob_age must be a valid duration, got %q: %w", c.Images.OCICacheGC.MinBlobAge, err)
	}
	if ociCacheGCMinBlobAge < 0 {
		return fmt.Errorf("images.oci_cache_gc.min_blob_age cannot be negative, got %q", c.Images.OCICacheGC.MinBlobAge)
	}
	algorithm := strings.ToLower(c.Snapshot.CompressionDefault.Algorithm)
	c.Snapshot.CompressionDefault.Algorithm = algorithm
	if c.Snapshot.CompressionDefault.Enabled {
		switch algorithm {
		case "", "zstd", "lz4":
		default:
			return fmt.Errorf("snapshot.compression_default.algorithm must be one of zstd or lz4, got %q", algorithm)
		}
		if c.Snapshot.CompressionDefault.Level != nil {
			level := *c.Snapshot.CompressionDefault.Level
			switch algorithm {
			case "", "zstd":
				if level < snapshot.MinSnapshotCompressionZstdLevel || level > snapshot.MaxSnapshotCompressionZstdLevel {
					return fmt.Errorf("snapshot.compression_default.level must be between %d and %d for zstd, got %d", snapshot.MinSnapshotCompressionZstdLevel, snapshot.MaxSnapshotCompressionZstdLevel, level)
				}
			case "lz4":
				if level < snapshot.MinSnapshotCompressionLz4Level || level > snapshot.MaxSnapshotCompressionLz4Level {
					return fmt.Errorf("snapshot.compression_default.level must be between %d and %d for lz4, got %d", snapshot.MinSnapshotCompressionLz4Level, snapshot.MaxSnapshotCompressionLz4Level, level)
				}
			}
		}
		c.Snapshot.CompressionDefault.Algorithm = algorithm
	}
	if c.Hypervisor.Memory.KernelPageInitMode != "performance" && c.Hypervisor.Memory.KernelPageInitMode != "hardened" {
		return fmt.Errorf("hypervisor.memory.kernel_page_init_mode must be one of {performance,hardened}, got %q", c.Hypervisor.Memory.KernelPageInitMode)
	}
	if err := validateDuration("hypervisor.memory.active_ballooning.poll_interval", c.Hypervisor.Memory.ActiveBallooning.PollInterval); err != nil {
		return err
	}
	if err := validateDuration("hypervisor.memory.active_ballooning.per_vm_cooldown", c.Hypervisor.Memory.ActiveBallooning.PerVmCooldown); err != nil {
		return err
	}
	if err := validateByteSize("hypervisor.memory.active_ballooning.protected_floor_min_bytes", c.Hypervisor.Memory.ActiveBallooning.ProtectedFloorMinBytes); err != nil {
		return err
	}
	if err := validateByteSize("hypervisor.memory.active_ballooning.min_adjustment_bytes", c.Hypervisor.Memory.ActiveBallooning.MinAdjustmentBytes); err != nil {
		return err
	}
	if err := validateByteSize("hypervisor.memory.active_ballooning.per_vm_max_step_bytes", c.Hypervisor.Memory.ActiveBallooning.PerVmMaxStepBytes); err != nil {
		return err
	}
	ab := c.Hypervisor.Memory.ActiveBallooning
	if ab.PressureHighWatermarkAvailablePercent <= 0 || ab.PressureHighWatermarkAvailablePercent >= 100 {
		return fmt.Errorf("hypervisor.memory.active_ballooning.pressure_high_watermark_available_percent must be between 1 and 99, got %d", ab.PressureHighWatermarkAvailablePercent)
	}
	if ab.PressureLowWatermarkAvailablePercent <= 0 || ab.PressureLowWatermarkAvailablePercent >= 100 {
		return fmt.Errorf("hypervisor.memory.active_ballooning.pressure_low_watermark_available_percent must be between 1 and 99, got %d", ab.PressureLowWatermarkAvailablePercent)
	}
	if ab.PressureLowWatermarkAvailablePercent <= ab.PressureHighWatermarkAvailablePercent {
		return fmt.Errorf("hypervisor.memory.active_ballooning.pressure_low_watermark_available_percent must be greater than pressure_high_watermark_available_percent")
	}
	if ab.ProtectedFloorPercent <= 0 || ab.ProtectedFloorPercent >= 100 {
		return fmt.Errorf("hypervisor.memory.active_ballooning.protected_floor_percent must be between 1 and 99, got %d", ab.ProtectedFloorPercent)
	}
	return nil
}

func (c *Config) validateSecretSettings() error {
	if c.JwtSecret != "" && jwtauth.IsWeakSecret(c.JwtSecret) {
		return errors.New("jwt_secret is a published placeholder, not a secret; set a unique random value (openssl rand -hex 32)")
	}
	for i, secret := range c.JwtVerificationSecrets {
		if jwtauth.IsWeakSecret(secret) {
			return fmt.Errorf("jwt_verification_secrets entry %d must not be empty or a value published in the examples; set a unique random value or drop it", i)
		}
	}
	if c.JwtSecret == "" && len(c.JwtVerificationSecrets) > 0 {
		return errors.New("jwt_verification_secrets requires jwt_secret to be set")
	}
	return nil
}

// ValidateAuth checks that API authentication is completely configured: either
// a valid OAuth configuration, a strong jwt_secret, or both. OAuth is validated
// first so partial or invalid OAuth configuration is always fatal.
func (c *Config) ValidateAuth() error {
	_, err := c.AuthMode()
	return err
}

// AuthMode validates the authentication configuration and returns the effective
// API authentication mode.
func (c *Config) AuthMode() (jwtauth.AuthMode, error) {
	accessTokens, err := accesstoken.New(c.OAuth, nil, nil)
	if err != nil {
		return "", err
	}
	if err := c.validateSecretSettings(); err != nil {
		return "", err
	}
	oauthEnabled := accessTokens.Enabled()
	if c.JwtSecret == "" {
		if !oauthEnabled {
			return "", errors.New("JWT_SECRET must be a unique random value; the configured secret is empty or published in the examples")
		}
		return jwtauth.AuthModeOAuthOnly, nil
	}
	if oauthEnabled {
		return jwtauth.AuthModeOAuthAndSecret, nil
	}
	return jwtauth.AuthModeSecretOnly, nil
}

func validateByteSize(field string, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s must not be empty", field)
	}
	var size datasize.ByteSize
	if err := size.UnmarshalText([]byte(value)); err != nil {
		return fmt.Errorf("%s must be a valid byte size, got %q: %w", field, value, err)
	}
	return nil
}

func validateDuration(field string, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s must not be empty", field)
	}
	if _, err := time.ParseDuration(value); err != nil {
		return fmt.Errorf("%s must be a valid duration, got %q: %w", field, value, err)
	}
	return nil
}

func intPtr(v int) *int {
	return &v
}
