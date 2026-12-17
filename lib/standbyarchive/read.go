package standbyarchive

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
)

var ErrInvalidArchive = errors.New("invalid standby archive")

const maxSmallFile, maxConfigDisk = 4 << 20, 64 << 20

type Reader struct {
	Manifest Manifest
	decoder  *zstd.Decoder
	tar      *tar.Reader
	sums     map[string]string // SHA-256 of each file read, checked against checksums.json
}

// NewReader reads the manifest from r. The caller reads Metadata, then Extract.
func NewReader(r io.Reader) (*Reader, error) {
	z, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(64<<20))
	if err != nil {
		return nil, err
	}
	a := &Reader{decoder: z, tar: tar.NewReader(z), sums: make(map[string]string, len(filePaths))}
	if err := a.readManifest(); err != nil {
		a.Close()
		return nil, err
	}
	return a, nil
}

func (a *Reader) readManifest() error {
	h, err := a.tar.Next()
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	if h.Name != ManifestPath || h.Typeflag != tar.TypeReg || h.Size > maxSmallFile || h.Size <= 0 {
		return fmt.Errorf("%w: expected bounded manifest.json first", ErrInvalidArchive)
	}
	data, err := io.ReadAll(a.tar)
	if err != nil {
		return err
	}
	m := &a.Manifest
	if err := json.Unmarshal(data, m); err != nil || m.SchemaVersion != 1 || len(m.Files) != len(filePaths) {
		return fmt.Errorf("%w: unexpected manifest", ErrInvalidArchive)
	}
	for i, f := range m.Files {
		large := f.Path == OverlayPath || f.Path == MemoryPath
		limit := int64(maxSmallFile)
		if f.Path == ConfigDiskPath {
			limit = maxConfigDisk
		}
		if f.Path != filePaths[i] || f.Size <= 0 || (!large && f.Size > limit) ||
			f.AllocatedBytes < 0 || f.AllocatedBytes > f.Size || f.Sparse != (f.AllocatedBytes < f.Size) ||
			(f.Sparse && !large) {
			return fmt.Errorf("%w: invalid file record for %s", ErrInvalidArchive, filePaths[i])
		}
	}
	return nil
}

func (a *Reader) Metadata() ([]byte, error) {
	var b bytes.Buffer
	f := a.Manifest.Files[0]
	if err := a.copyFile(context.Background(), &b, f); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// Extract writes the remaining files under dir and verifies every file, metadata
// included, against checksums.json. It never accepts archive names outside the
// manifest's fixed allowlist, links, or caller-supplied file modes.
func (a *Reader) Extract(ctx context.Context, dir string) error {
	for _, f := range a.Manifest.Files[1:] {
		name := filepath.Join(dir, f.Path)
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			return err
		}
		if err := a.extractFile(ctx, name, f); err != nil {
			return fmt.Errorf("extract %s: %w", f.Path, err)
		}
	}
	if err := a.verifyChecksums(); err != nil {
		return err
	}
	if _, err := a.tar.Next(); err != io.EOF {
		if err != nil {
			return err
		}
		return fmt.Errorf("%w: extra tar entry", ErrInvalidArchive)
	}
	// A valid tar may appear complete before the zstd frame checksum arrives.
	var extra [1]byte
	if _, err := io.ReadFull(a.decoder, extra[:]); err != io.EOF {
		if err != nil {
			return err
		}
		return fmt.Errorf("%w: data after end of tar", ErrInvalidArchive)
	}
	return nil
}

func (a *Reader) extractFile(ctx context.Context, name string, f File) error {
	out, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	var w io.Writer = out
	if f.Sparse {
		w = &sparseOutput{file: out, remaining: f.AllocatedBytes}
	}
	if err := a.copyFile(ctx, w, f); err != nil {
		out.Close()
		return err
	}
	err = ctx.Err()
	if err == nil && f.Sparse {
		err = out.Truncate(f.Size)
	}
	return errors.Join(err, out.Close())
}

func (a *Reader) copyFile(ctx context.Context, w io.Writer, f File) error {
	h, err := a.tar.Next()
	if err != nil {
		if err == io.EOF {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	if h.Name != f.Path || h.Size != f.Size || h.Typeflag != tar.TypeReg || f.Sparse != (h.PAXRecords["GNU.sparse.major"] == "1") {
		return fmt.Errorf("%w: unexpected entry for %s", ErrInvalidArchive, f.Path)
	}
	digest := sha256.New()
	if _, err := io.CopyN(io.MultiWriter(w, digest), contextReader{ctx, a.tar}, f.Size); err != nil {
		return err
	}
	a.sums[f.Path] = hex.EncodeToString(digest.Sum(nil))
	return nil
}

func (a *Reader) verifyChecksums() error {
	h, err := a.tar.Next()
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	if err != nil {
		return err
	}
	if h.Name != ChecksumsPath || h.Typeflag != tar.TypeReg || h.Size > maxSmallFile || h.Size <= 0 {
		return fmt.Errorf("%w: expected bounded checksums.json last", ErrInvalidArchive)
	}
	var want map[string]string
	if err := json.NewDecoder(a.tar).Decode(&want); err != nil || len(want) != len(filePaths) {
		return fmt.Errorf("%w: unexpected checksums", ErrInvalidArchive)
	}
	for path, got := range a.sums {
		if !strings.EqualFold(want[path], got) {
			return fmt.Errorf("%w: SHA-256 mismatch for %s", ErrInvalidArchive, path)
		}
	}
	return nil
}

func (a *Reader) Close() { a.decoder.Close() }

type sparseOutput struct {
	file      *os.File
	pos       int64
	remaining int64
}

// Write skips all-zero BlockSize blocks, aligned to the file, to keep holes. The
// writer widened every extent to whole blocks, so a block holding any data lies
// inside an extent and the stored bytes never exceed AllocatedBytes.
func (w *sparseOutput) Write(data []byte) (int, error) {
	var zeros [BlockSize]byte
	for offset := 0; offset < len(data); {
		n := min(len(data)-offset, int(BlockSize-w.pos%BlockSize))
		block := data[offset : offset+n]
		if bytes.Equal(block, zeros[:n]) {
			if _, err := w.file.Seek(int64(n), io.SeekCurrent); err != nil {
				return offset, err
			}
		} else {
			w.remaining -= int64(n)
			if w.remaining < 0 {
				return offset, fmt.Errorf("%w: sparse file exceeds allocated bytes", ErrInvalidArchive)
			}
			if written, err := w.file.Write(block); err != nil {
				return offset + written, err
			}
		}
		w.pos += int64(n)
		offset += n
	}
	return len(data), nil
}
