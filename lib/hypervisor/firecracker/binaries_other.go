//go:build !darwin

package firecracker

import "embed"

const binaryRoot = "binaries"
const defaultVersion = V1_17_0

var supportedVersions = []Version{
	V1_14_2,
	V1_16_1,
	V1_17_0,
}

//go:embed binaries
var binaryFS embed.FS

func checkPlatform(string) error { return nil }
