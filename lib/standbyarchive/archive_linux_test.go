package standbyarchive

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

func TestSparseArchive(t *testing.T) {
	dir := t.TempDir()
	for _, path := range filePaths {
		name := filepath.Join(dir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0700))
		require.NoError(t, os.WriteFile(name, []byte(path), 0600))
	}
	for _, path := range []string{OverlayPath, MemoryPath} {
		require.NoError(t, os.Truncate(filepath.Join(dir, path), 1<<20))
	}
	// A hardlinked memory file is archived the same way as any other sparse file.
	require.NoError(t, os.Link(filepath.Join(dir, MemoryPath), filepath.Join(dir, "shared-memory")))
	var out bytes.Buffer
	require.NoError(t, Write(context.Background(), &out, dir, Manifest{SchemaVersion: 1}, func() error { return nil }))
	z, err := zstd.NewReader(&out)
	require.NoError(t, err)
	defer z.Close()

	contents := map[string][]byte{}
	var manifest Manifest
	tr := tar.NewReader(z)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		data, err := io.ReadAll(tr)
		require.NoError(t, err)
		if h.Name == ManifestPath {
			require.NoError(t, json.Unmarshal(data, &manifest))
			continue
		}
		contents[h.Name] = data
	}
	require.Len(t, manifest.Files, len(filePaths))
	for _, file := range manifest.Files {
		want, err := os.ReadFile(filepath.Join(dir, file.Path))
		require.NoError(t, err)
		require.Equal(t, want, contents[file.Path], "archive changed %s", file.Path)
		sum := sha256.Sum256(want)
		require.Equal(t, hex.EncodeToString(sum[:]), file.SHA256, file.Path)
		switch file.Path {
		case OverlayPath, MemoryPath:
			require.True(t, file.Sparse)
			require.Less(t, file.AllocatedBytes, file.Size)
		}
	}
}

func TestSparseHeaderAboveEightGiB(t *testing.T) {
	const size = 9 << 30
	// The tar entry size is the allocated bytes plus the map, so the allocation
	// itself must cross 8 GiB to reach the PAX size path.
	f := sourceFile{File: File{Path: MemoryPath, Size: size, AllocatedBytes: size}, extents: []extent{{0, size}}}
	var buf bytes.Buffer
	require.NoError(t, writeSparseHeader(tar.NewWriter(&buf), &buf, f))
	hdr, err := tar.NewReader(&buf).Next()
	require.NoError(t, err)
	require.Equal(t, MemoryPath, hdr.Name)
	require.Equal(t, int64(size), hdr.Size)
}
