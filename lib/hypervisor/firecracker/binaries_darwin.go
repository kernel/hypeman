package firecracker

import (
	"embed"
	"fmt"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const binaryRoot = "darwin"

// Include the port revision in the cache key and snapshot metadata even
// though --version reports only the upstream version.
const defaultVersion Version = "v1.19.0-2"

var supportedVersions = []Version{defaultVersion}

//go:embed darwin/firecracker/v1.19.0-2/aarch64/firecracker
var binaryFS embed.FS

var macOSProductVersion = func() string {
	version, _ := unix.Sysctl("kern.osproductversion")
	return version
}

func checkPlatform(override string) error {
	if runtime.GOARCH != "arm64" {
		return fmt.Errorf("firecracker on macOS requires Apple Silicon")
	}
	if getJailerConfig().Enabled {
		return fmt.Errorf("firecracker jailer is not supported on macOS")
	}
	if override == "" {
		major, _, _ := strings.Cut(macOSProductVersion(), ".")
		if n, err := strconv.Atoi(major); err != nil || n < 15 {
			return fmt.Errorf("embedded firecracker requires macOS 15 or later")
		}
	}
	return nil
}
