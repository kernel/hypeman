// Package standbyarchive defines the Firecracker standby transfer format.
package standbyarchive

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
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
}

// Write sends a zstd frame containing a GNU sparse tar archive. Hashes cover the
// logical file contents, holes included, and are computed while each file
// streams, so begin runs before any file is read. The source files must not
// change during Write.
func Write(ctx context.Context, w io.Writer, dir string, manifest Manifest, begin func() error) error {
	files := make([]sourceFile, 0, len(filePaths))
	for _, name := range filePaths {
		file, err := inspectFile(dir, name)
		if err != nil {
			return fmt.Errorf("inspect %s: %w", name, err)
		}
		files = append(files, file)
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
	manifest.Files = make([]File, 0, len(files))
	for _, file := range files {
		sum, err := writeFile(ctx, tw, zw, dir, file)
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
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return sourceFile{}, err
	}
	if !info.Mode().IsRegular() {
		return sourceFile{}, fmt.Errorf("not a regular file")
	}
	e := sourceFile{File: File{Path: name, Size: info.Size(), AllocatedBytes: info.Size()}}
	if name != MemoryPath && name != OverlayPath {
		return e, nil
	}
	e.extents, err = sparseExtents(f, info.Size())
	if err != nil {
		return sourceFile{}, err
	}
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
func writeFile(ctx context.Context, tw *tar.Writer, raw io.Writer, dir string, file sourceFile) (string, error) {
	f, err := os.Open(filepath.Join(dir, file.Path))
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if !file.Sparse {
		if err := tw.WriteHeader(&tar.Header{Name: file.Path, Mode: 0600, Size: file.Size}); err != nil {
			return "", err
		}
		if _, err := io.CopyN(io.MultiWriter(tw, h), contextReader{ctx, f}, file.Size); err != nil {
			return "", err
		}
		return hex.EncodeToString(h.Sum(nil)), nil
	}
	if err := tw.Flush(); err != nil {
		return "", err
	}
	if err := writeSparseHeader(tw, raw, file); err != nil {
		return "", err
	}
	var pos int64
	for _, x := range file.extents {
		hashZeros(h, x.offset-pos)
		if _, err := io.CopyN(io.MultiWriter(tw, h), contextReader{ctx, io.NewSectionReader(f, x.offset, x.size)}, x.size); err != nil {
			return "", err
		}
		pos = x.offset + x.size
	}
	hashZeros(h, file.Size-pos)
	return hex.EncodeToString(h.Sum(nil)), nil
}

var zeros [64 << 10]byte

// hashZeros feeds n zero bytes to h, covering a sparse hole without reading it.
func hashZeros(h hash.Hash, n int64) {
	for n > 0 {
		k := min(n, int64(len(zeros)))
		h.Write(zeros[:k])
		n -= k
	}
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
