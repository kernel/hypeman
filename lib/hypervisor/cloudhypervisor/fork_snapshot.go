package cloudhypervisor

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/kernel/hypeman/lib/hypervisor"
)

// rewriteSnapshotConfigForFork rewrites Cloud Hypervisor snapshot config.json for a forked instance.
func rewriteSnapshotConfigForFork(configPath string, req hypervisor.ForkPrepareRequest) error {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("read snapshot config: %w", err)
	}

	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		return fmt.Errorf("unmarshal snapshot config: %w", err)
	}

	if req.SourceDataDir != "" && req.TargetDataDir != "" && req.SourceDataDir != req.TargetDataDir {
		sourceRoot := hypervisor.SnapshotDataRootDir(req.SourceDataDir)
		targetRoot := hypervisor.SnapshotDataRootDir(req.TargetDataDir)
		configAny := rewriteStringValues(config, func(s string) string {
			if s == req.SourceDataDir || strings.HasPrefix(s, req.SourceDataDir+"/") {
				return req.TargetDataDir + strings.TrimPrefix(s, req.SourceDataDir)
			}
			if sourceRoot != "" && targetRoot != "" && (s == sourceRoot || strings.HasPrefix(s, sourceRoot+"/")) {
				return targetRoot + strings.TrimPrefix(s, sourceRoot)
			}
			return s
		})
		config = configAny.(map[string]any)
	}

	if req.TargetInitrdPath != "" {
		if payload, ok := config["payload"].(map[string]any); ok && payload["initramfs"] != nil {
			payload["initramfs"] = req.TargetInitrdPath
		}
	}
	updateVsockConfig(config, req.VsockCID, req.VsockSocket)
	if req.SerialLogPath != "" {
		updateSerialConfig(config, req.SerialLogPath)
	}
	if req.Network != nil {
		updateNetworkConfig(config, req.Network)
	}

	updated, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal snapshot config: %w", err)
	}

	if err := os.WriteFile(configPath, updated, 0644); err != nil {
		return fmt.Errorf("write snapshot config: %w", err)
	}

	return nil
}

func rewriteStringValues(value any, mapper func(string) string) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, child := range v {
			out[k] = rewriteStringValues(child, mapper)
		}
		return out
	case []any:
		out := make([]any, 0, len(v))
		for _, child := range v {
			out = append(out, rewriteStringValues(child, mapper))
		}
		return out
	case string:
		return mapper(v)
	default:
		return value
	}
}

func updateVsockConfig(config map[string]any, cid int64, socketPath string) {
	_ = cid // Keep snapshot CID stable for CH restores; only rewrite socket path.
	vsock, ok := config["vsock"].(map[string]any)
	if !ok || vsock == nil {
		return
	}
	if socketPath != "" {
		vsock["socket"] = socketPath
	}
}

func updateSerialConfig(config map[string]any, logPath string) {
	serial, ok := config["serial"].(map[string]any)
	if !ok || serial == nil {
		return
	}
	// Forks always use the socket-based serial reader (see config.go), so
	// rewrite to the new shape regardless of the source snapshot's mode.
	// This also migrates legacy File-mode snapshots to Socket on fork.
	delete(serial, "file")
	serial["mode"] = "Socket"
	serial["socket"] = serialSocketPath(logPath)
}

// rewriteSerialConfigForRestore migrates the on-disk snapshot config so
// CH binds the socket-mode reader on restore. Pre-fix snapshots embed
// serial.mode=File, which keeps the original copytruncate sparse-hole
// bug alive after restore. New snapshots are already mode=Socket, so
// this is a cheap no-op for them.
func rewriteSerialConfigForRestore(configPath, logPath string) error {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("read snapshot config: %w", err)
	}
	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		return fmt.Errorf("unmarshal snapshot config: %w", err)
	}
	updateSerialConfig(config, logPath)
	updated, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal snapshot config: %w", err)
	}
	if err := os.WriteFile(configPath, updated, 0644); err != nil {
		return fmt.Errorf("write snapshot config: %w", err)
	}
	return nil
}

func updateNetworkConfig(config map[string]any, netCfg *hypervisor.ForkNetworkConfig) {
	nets, ok := config["net"].([]any)
	if !ok {
		return
	}
	for _, netAny := range nets {
		netMap, ok := netAny.(map[string]any)
		if !ok || netMap == nil {
			continue
		}
		if netCfg.TAPDevice != "" {
			netMap["tap"] = netCfg.TAPDevice
		}
		if netCfg.IP != "" {
			netMap["ip"] = netCfg.IP
		}
		if netCfg.MAC != "" {
			netMap["mac"] = netCfg.MAC
		}
		if netCfg.Netmask != "" {
			netMap["mask"] = netCfg.Netmask
		}
	}
}
