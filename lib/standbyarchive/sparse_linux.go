package standbyarchive

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// sparseExtents returns the data ranges of f. A filesystem without hole reporting
// yields one dense extent. Hardlinked files take the same path: a tar sparse entry
// is always an independent file.
func sparseExtents(f *os.File, size int64) ([]extent, error) {
	fd := int(f.Fd())
	var extents []extent
	for offset := int64(0); offset < size; {
		data, err := unix.Seek(fd, offset, unix.SEEK_DATA)
		switch {
		case errors.Is(err, unix.ENXIO):
			return extents, nil
		case errors.Is(err, unix.EINVAL), errors.Is(err, unix.EOPNOTSUPP):
			return []extent{{0, size}}, nil
		case err != nil:
			return nil, err
		}
		hole, err := unix.Seek(fd, data, unix.SEEK_HOLE)
		if err != nil {
			return nil, err
		}
		hole = min(hole, size)
		extents = append(extents, extent{data, hole - data})
		offset = hole
	}
	return extents, nil
}
