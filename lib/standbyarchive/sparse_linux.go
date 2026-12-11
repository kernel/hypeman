package standbyarchive

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func sparseExtents(f *os.File, info os.FileInfo) ([]extent, error) {
	size := info.Size()
	dense := []extent{{0, size}}
	stat := info.Sys().(*syscall.Stat_t)
	// Forked memory may share an inode with a standby template. Send it as an
	// ordinary file, never as a link or a delta against the template.
	if stat.Nlink > 1 || stat.Blocks*512 >= size {
		return dense, nil
	}
	var extents []extent
	for offset := int64(0); offset < size; {
		data, err := unix.Seek(int(f.Fd()), offset, unix.SEEK_DATA)
		switch {
		case errors.Is(err, unix.ENXIO):
			return extents, nil
		case errors.Is(err, unix.EINVAL), errors.Is(err, unix.EOPNOTSUPP):
			return dense, nil
		case err != nil:
			return nil, err
		}
		hole, err := unix.Seek(int(f.Fd()), data, unix.SEEK_HOLE)
		if err != nil {
			return nil, err
		}
		hole = min(hole, size)
		extents = append(extents, extent{data, hole - data})
		offset = hole
	}
	return extents, nil
}
