//go:build !linux

package standbyarchive

import "os"

func sparseExtents(_ *os.File, info os.FileInfo) ([]extent, error) {
	return []extent{{0, info.Size()}}, nil
}
