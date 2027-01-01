package main

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"sync"

	pb "github.com/kernel/hypeman/lib/guest"
)

// standbyHoldPath is the append-only file init creates for guest programs. Each
// "+" appended raises the hold count and each "-" lowers it; the VM is held out
// of auto-standby while the count is positive.
const standbyHoldPath = "/opt/hypeman/stz/hold"

// standbyHold tracks the hold file incrementally. The file only grows, so each
// read starts where the previous one stopped and folds the new bytes into a
// running count. A restarted agent starts again from offset zero, as does a
// read that finds the file replaced or shorter than what was already counted.
type standbyHold struct {
	path string

	mu     sync.Mutex
	file   os.FileInfo
	offset int64
	count  int64
}

func newStandbyHold(path string) *standbyHold {
	return &standbyHold{path: path}
}

// read folds any bytes appended since the last call into the count. A missing
// file reports no hold.
func (h *standbyHold) read() (int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	f, err := os.Open(h.path)
	if errors.Is(err, fs.ErrNotExist) {
		h.reset(nil)
		return 0, nil
	}
	if err != nil {
		return h.count, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return h.count, err
	}
	if h.file == nil || !os.SameFile(h.file, info) || info.Size() < h.offset {
		h.reset(info)
	}

	if _, err := f.Seek(h.offset, io.SeekStart); err != nil {
		return h.count, err
	}
	buf := make([]byte, 32*1024)
	for {
		n, err := f.Read(buf)
		for _, b := range buf[:n] {
			switch b {
			case '+':
				h.count++
			case '-':
				// A release with no hold outstanding is ignored, so a
				// stray "-" cannot cancel a later "+".
				if h.count > 0 {
					h.count--
				}
			}
		}
		h.offset += int64(n)
		if errors.Is(err, io.EOF) {
			return h.count, nil
		}
		if err != nil {
			return h.count, err
		}
	}
}

func (h *standbyHold) reset(file os.FileInfo) {
	h.file = file
	h.offset = 0
	h.count = 0
}

func (s *guestServer) GetStandbyHold(context.Context, *pb.GetStandbyHoldRequest) (*pb.GetStandbyHoldResponse, error) {
	if s.standbyHold == nil {
		return &pb.GetStandbyHoldResponse{}, nil
	}
	count, err := s.standbyHold.read()
	if err != nil {
		return nil, err
	}
	return &pb.GetStandbyHoldResponse{Holding: count > 0, Count: count}, nil
}
