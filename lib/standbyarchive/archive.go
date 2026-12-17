// Package standbyarchive defines the Firecracker standby transfer format.
package standbyarchive

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/klauspost/compress/zstd"
)

const (
	MediaType      = "application/zstd"
	StatusTrailer  = "X-Hypeman-Export-Status"
	ManifestPath   = "manifest.json"
	ChecksumsPath  = "checksums.json"
	MetadataPath   = "metadata.json"
	ConfigPath     = "firecracker-config.json"
	OverlayPath    = "overlay.raw"
	ConfigDiskPath = "config.ext4"
	StatePath      = "snapshots/snapshot-latest/state"
	MemoryPath     = "snapshots/snapshot-latest/memory"
)

// Order is part of the protocol: metadata streams first, right after the manifest,
// so a reader can validate the instance before disks or RAM arrive.
var filePaths = [...]string{MetadataPath, ConfigPath, StatePath, ConfigDiskPath, OverlayPath, MemoryPath}

type Manifest struct {
	SchemaVersion      int    `json:"schema_version"`
	InstanceID         string `json:"instance_id"`
	FirecrackerVersion string `json:"firecracker_version"`
	KernelVersion      string `json:"kernel_version"`
	ResolvedImage      string `json:"resolved_image"`
	Platform           string `json:"platform"`
	Jailed             bool   `json:"jailed"`
	SourceDataDir      string `json:"source_data_dir"`
	CPUVendor          string `json:"cpu_vendor"`
	CPUModel           string `json:"cpu_model"`
	VCPUs              int    `json:"vcpus"`
	MemoryBytes        int64  `json:"memory_bytes"`
	OverlayBytes       int64  `json:"overlay_bytes"`
	Files              []File `json:"files"`
}

type File struct {
	Path           string `json:"path"`
	Size           int64  `json:"size"`
	AllocatedBytes int64  `json:"allocated_bytes"`
	Sparse         bool   `json:"sparse"`
}

type sourceFile struct {
	File
	extents []extent
	f       *os.File
}

// Sources holds open descriptors for the archived files. Streaming reads these
// descriptors rather than reopening paths, so a directory rename or symlink swap
// after Open cannot change what is archived.
type Sources []sourceFile

// Open inspects and opens each archived file in dir. The caller must Close the
// result. Open must run where the source directory cannot be swapped, such as
// under the snapshot source alias reader lock.
func Open(dir string) (Sources, error) {
	return OpenWithMemory(dir, nil)
}

// OpenWithMemory is Open, but archives memory as the snapshot's memory file when
// it is non-nil. OpenWithMemory takes ownership of memory: Sources closes it, or
// OpenWithMemory does when it fails.
func OpenWithMemory(dir string, memory *os.File) (s Sources, err error) {
	if memory != nil {
		defer func() {
			if err != nil {
				memory.Close()
			}
		}()
	}
	s = make(Sources, 0, len(filePaths))
	for _, name := range filePaths {
		var file sourceFile
		if name == MemoryPath && memory != nil {
			file, err = inspectOpenFile(memory, name)
		} else {
			file, err = inspectFile(dir, name)
		}
		if err != nil {
			s.Close()
			return nil, fmt.Errorf("inspect %s: %w", name, err)
		}
		s = append(s, file)
	}
	return s, nil
}

// Close releases the descriptors held by s.
func (s Sources) Close() {
	for _, file := range s {
		file.f.Close()
	}
}

// Write sends a zstd frame containing a GNU sparse tar archive: manifest.json,
// the instance files, then checksums.json. The manifest holds sizes and host
// details, so a reader can check the transfer before disks or RAM arrive. The
// checksums cover each file's logical contents, holes included, and are computed
// while streaming, so begin runs before any file is read. The source files must
// not change during Write.
func Write(ctx context.Context, w io.Writer, files Sources, manifest Manifest, begin func() error) error {
	manifest.Files = make([]File, 0, len(files))
	for _, file := range files {
		manifest.Files = append(manifest.Files, file.File)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := begin(); err != nil {
		return err
	}
	zw, err := zstd.NewWriter(w, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedFastest))
	if err != nil {
		return err
	}
	tw := tar.NewWriter(zw)
	if err := writeJSON(tw, ManifestPath, manifest); err != nil {
		return err
	}
	sums := make(map[string]string, len(files))
	for _, file := range files {
		sum, err := writeFile(ctx, tw, zw, file)
		if err != nil {
			return fmt.Errorf("stream %s: %w", file.Path, err)
		}
		sums[file.Path] = sum
		// Send the manifest and metadata now, so the reader can start its checks.
		if file.Path == MetadataPath {
			if err := tw.Flush(); err != nil {
				return err
			}
			if err := zw.Flush(); err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := writeJSON(tw, ChecksumsPath, sums); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return zw.Close()
}

func writeJSON(tw *tar.Writer, name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(data))}); err != nil {
		return err
	}
	_, err = tw.Write(data)
	return err
}

func inspectFile(dir, name string) (sourceFile, error) {
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return sourceFile{}, err
	}
	return inspectOpenFile(f, name)
}

func inspectOpenFile(f *os.File, name string) (sourceFile, error) {
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return sourceFile{}, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return sourceFile{}, fmt.Errorf("not a regular file")
	}
	e := sourceFile{File: File{Path: name, Size: info.Size(), AllocatedBytes: info.Size()}, f: f}
	if name != MemoryPath && name != OverlayPath {
		return e, nil
	}
	extents, err := sparseExtents(f, info.Size())
	if err != nil {
		f.Close()
		return sourceFile{}, err
	}
	extents = alignExtents(extents, info.Size())
	if len(extents) > maxSparseExtents {
		extents = []extent{{0, info.Size()}}
	}
	e.extents = extents
	var allocated int64
	for _, x := range e.extents {
		allocated += x.size
	}
	if allocated < info.Size() {
		e.Sparse, e.AllocatedBytes = true, allocated
	}
	return e, nil
}

// writeFile streams one file and returns the SHA-256 of its logical contents.
func writeFile(ctx context.Context, tw *tar.Writer, raw io.Writer, file sourceFile) (string, error) {
	h := sha256.New()
	var err error
	if file.Sparse {
		// The sparse member bypasses tw, so tw's pending padding goes out first.
		if err = tw.Flush(); err == nil {
			err = writeSparseEntry(ctx, raw, h, file)
		}
	} else if err = tw.WriteHeader(&tar.Header{Name: file.Path, Mode: 0600, Size: file.Size}); err == nil {
		// The descriptor's offset is not zero after extent inspection, so read by offset.
		_, err = io.CopyN(io.MultiWriter(tw, h), contextReader{ctx, io.NewSectionReader(file.f, 0, file.Size)}, file.Size)
	}
	return hex.EncodeToString(h.Sum(nil)), err
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
