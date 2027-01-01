package firecracker

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"

	"github.com/kernel/hypeman/lib/paths"
)

type Version string

const (
	V1_14_2 Version = "v1.14.2"
	V1_16_1 Version = "v1.16.1"
	V1_17_0 Version = "v1.17.0"
)

var (
	customBinaryPathMu sync.RWMutex
	customBinaryPath   string
	extractBinaryMu    sync.Mutex
)

var versionRegex = regexp.MustCompile(`v?\d+\.\d+\.\d+`)

// SetCustomBinaryPath configures a runtime override for the firecracker binary.
// When set, this path always takes precedence over embedded binaries.
func SetCustomBinaryPath(path string) {
	customBinaryPathMu.Lock()
	defer customBinaryPathMu.Unlock()
	customBinaryPath = strings.TrimSpace(path)
}

func getCustomBinaryPath() string {
	customBinaryPathMu.RLock()
	defer customBinaryPathMu.RUnlock()
	return customBinaryPath
}

// Use the same preflight for the registry and launch.
func checkLaunchPrerequisites() error {
	return validateBinaryOverride(getCustomBinaryPath())
}

func validateBinaryOverride(path string) error {
	if runtime.GOOS == "darwin" {
		if runtime.GOARCH != "arm64" {
			return fmt.Errorf("firecracker on macOS requires Apple Silicon")
		}
		if getJailerConfig().Enabled {
			return fmt.Errorf("firecracker jailer is not supported on macOS")
		}
	}
	if path != "" {
		if err := validateExecutable(path); err != nil {
			return fmt.Errorf("invalid firecracker custom binary path %q: %w", path, err)
		}
	}
	return nil
}

func resolveBinaryPath(p *paths.Paths, version string) (string, error) {
	path := getCustomBinaryPath()
	if err := validateBinaryOverride(path); err != nil {
		return "", err
	}
	if path != "" {
		if runtime.GOOS == "darwin" {
			return filepath.Abs(path)
		}
		return path, nil
	}

	if p == nil {
		return "", fmt.Errorf("paths are required when using embedded firecracker binaries")
	}

	parsedVersion, err := parseVersion(version)
	if err != nil {
		return "", err
	}
	return extractBinary(p, parsedVersion, "firecracker")
}

// resolveJailerPath returns the jailer for a firecracker version: the configured
// override if set, otherwise the jailer embedded alongside that version.
func resolveJailerPath(p *paths.Paths, version string, jc JailerConfig) (string, error) {
	if jc.BinaryPath != "" {
		if err := validateExecutable(jc.BinaryPath); err != nil {
			return "", fmt.Errorf("invalid jailer binary path %q: %w", jc.BinaryPath, err)
		}
		return jc.BinaryPath, nil
	}
	if getCustomBinaryPath() != "" {
		return "", errors.New("a custom firecracker binary needs a jailer binary path")
	}
	if p == nil {
		return "", fmt.Errorf("paths are required when using embedded jailer binaries")
	}
	parsedVersion, err := parseVersion(version)
	if err != nil {
		return "", err
	}
	return extractBinary(p, parsedVersion, "jailer")
}

func parseVersion(version string) (Version, error) {
	if version == "" {
		return defaultVersion, nil
	}
	for _, supported := range supportedVersions {
		if version == string(supported) {
			return supported, nil
		}
	}
	return "", fmt.Errorf("unsupported firecracker version %q", version)
}

func embeddedBinaryPath(version Version, arch, name string) string {
	return filepath.ToSlash(filepath.Join(binaryRoot, "firecracker", string(version), arch, name))
}

// The macOS port omits its revision from --version. Only pin that revision
// when the override is the same build, not an arbitrary fork with the same version.
func matchesEmbeddedFirecracker(path string) bool {
	arch, err := normalizeArch()
	if err != nil {
		return false
	}
	embedded, err := binaryFS.ReadFile(embeddedBinaryPath(defaultVersion, arch, "firecracker"))
	if err != nil {
		return false
	}
	custom, err := os.ReadFile(path)
	return err == nil && bytes.Equal(custom, embedded)
}

// extractBinary extracts the embedded binary name ("firecracker" or "jailer")
// shipped with version.
func extractBinary(p *paths.Paths, version Version, name string) (string, error) {
	arch, err := normalizeArch()
	if err != nil {
		return "", err
	}

	embeddedPath := embeddedBinaryPath(version, arch, name)
	extractPath := filepath.Join(filepath.Dir(p.FirecrackerBinary(string(version), arch)), name)

	if err := validateExecutable(extractPath); err == nil {
		return extractPath, nil
	}

	extractBinaryMu.Lock()
	defer extractBinaryMu.Unlock()

	// Another goroutine may have already extracted the binary while we waited.
	if err := validateExecutable(extractPath); err == nil {
		return extractPath, nil
	}

	data, err := binaryFS.ReadFile(embeddedPath)
	if err != nil {
		return "", fmt.Errorf("embedded %s binary not found at %s (run `make download-firecracker-binaries` or set hypervisor.firecracker_binary_path): %w", name, embeddedPath, err)
	}

	if err := os.MkdirAll(filepath.Dir(extractPath), 0755); err != nil {
		return "", fmt.Errorf("create firecracker binary directory: %w", err)
	}

	tmpFile, err := os.CreateTemp(filepath.Dir(extractPath), name+"-*")
	if err != nil {
		return "", fmt.Errorf("create firecracker temp binary: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return "", fmt.Errorf("write firecracker temp binary: %w", err)
	}
	if err := tmpFile.Chmod(0755); err != nil {
		_ = tmpFile.Close()
		return "", fmt.Errorf("chmod firecracker temp binary: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return "", fmt.Errorf("close firecracker temp binary: %w", err)
	}

	if err := os.Rename(tmpPath, extractPath); err != nil {
		return "", fmt.Errorf("install firecracker binary: %w", err)
	}
	cleanupTmp = false

	return extractPath, nil
}

func detectVersion(binaryPath string) (string, error) {
	cmd := exec.Command(binaryPath, "--version")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("run firecracker --version: %w", err)
	}

	match := versionRegex.FindString(string(out))
	if match == "" {
		return "", fmt.Errorf("could not parse firecracker version from output: %s", strings.TrimSpace(string(out)))
	}
	if !strings.HasPrefix(match, "v") {
		match = "v" + match
	}
	return match, nil
}

func normalizeArch() (string, error) {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64", nil
	case "arm64":
		return "aarch64", nil
	default:
		return "", fmt.Errorf("unsupported architecture: %s", runtime.GOARCH)
	}
}

func validateExecutable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("path is a directory")
	}
	if info.Mode()&0111 == 0 {
		return fmt.Errorf("file is not executable")
	}
	return nil
}
