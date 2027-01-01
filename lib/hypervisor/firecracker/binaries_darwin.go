package firecracker

import "embed"

const binaryRoot = "darwin"

// Include the port revision in the cache key and snapshot metadata even
// though --version reports only the upstream version.
const defaultVersion Version = "v1.19.0-2"

var supportedVersions = []Version{defaultVersion}

//go:embed darwin/firecracker/v1.19.0-2/aarch64/firecracker
var binaryFS embed.FS
