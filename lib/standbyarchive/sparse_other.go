//go:build !linux

package standbyarchive

import "os"

func sparseExtents(_ *os.File, size int64) ([]extent, error) {
	return []extent{{0, size}}, nil
}
