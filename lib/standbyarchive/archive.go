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
	MetadataPath   = "metadata.json"
	ConfigPath     = "firecracker-config.json"
	OverlayPath    = "overlay.raw"
	ConfigDiskPath = "config.ext4"
	StatePath      = "snapshots/snapshot-latest/state"
	MemoryPath     = "snapshots/snapshot-latest/memory"
)

// Order is part of the protocol: metadata streams first so a reader can validate
// the instance before disks or RAM arrive. The manifest, which carries the hashes,
// is the final entry.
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
	SHA256         string `json:"sha256"`
}

type sourceFile struct {
	File
	extents []extent
	f       *os.File
}

// Sources holds open descriptors for the archived files. Streaming reads these
// descriptors rather than reopening paths, so a directory rename or symlink swap
// after Open cannot change what is archived.
type Sources struct {
	files []sourceFile
}

// Open inspects and opens each archived file in dir. The caller must Close the
// result. Open must run where the source directory cannot be swapped, such as
// under the snapshot source alias reader lock.
func Open(dir string) (*Sources, error) {
	s := &Sources{files: make([]sourceFile, 0, len(filePaths))}
	for _, name := range filePaths {
		file, err := inspectFile(dir, name)
		if err != nil {
			s.Close()
			return nil, fmt.Errorf("inspect %s: %w", name, err)
		}
		s.files = append(s.files, file)
	}
	return s, nil
}

// Close releases the descriptors held by s.
func (s *Sources) Close() {
	for _, file := range s.files {
		if file.f != nil {
			file.f.Close()
		}
	}
	s.files = nil
}

// Write sends a zstd frame containing a GNU sparse tar archive. Hashes cover the
// logical file contents, holes included, and are computed while each file
// streams, so begin runs before any file is read. The source files must not
// change during Write.
func Write(ctx context.Context, w io.Writer, src *Sources, manifest Manifest, begin func() error) error {
	files := src.files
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
	manifest.Files = make([]File, 0, len(files))
	for _, file := range files {
		sum, err := writeFile(ctx, tw, zw, file)
		if err != nil {
			return fmt.Errorf("stream %s: %w", file.Path, err)
		}
		file.SHA256 = sum
		manifest.Files = append(manifest.Files, file.File)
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
	data, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: ManifestPath, Mode: 0600, Size: int64(len(data))}); err != nil {
		return err
	}
	if _, err := tw.Write(data); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return zw.Close()
}

func inspectFile(dir, name string) (sourceFile, error) {
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return sourceFile{}, err
	}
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
	e.extents = limitExtents(extents, maxSparseExtents)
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
	f := file.f
	h := sha256.New()
	if !file.Sparse {
		if err := tw.WriteHeader(&tar.Header{Name: file.Path, Mode: 0600, Size: file.Size}); err != nil {
			return "", err
		}
		// The descriptor's offset is not zero after extent inspection, so read by offset.
		if _, err := io.CopyN(io.MultiWriter(tw, h), contextReader{ctx, io.NewSectionReader(f, 0, file.Size)}, file.Size); err != nil {
			return "", err
		}
		return hex.EncodeToString(h.Sum(nil)), nil
	}
	if err := tw.Flush(); err != nil {
		return "", err
	}
	if err := writeSparseEntry(ctx, raw, h, f, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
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

// ArchivedPaths returns the source files relative to the instance directory, in
// archive order.
func ArchivedPaths() []string {
	return append([]string(nil), filePaths[:]...)
}
