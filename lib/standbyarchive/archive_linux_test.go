package standbyarchive

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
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
		name := filepath.Join(dir, path)
		require.NoError(t, os.Truncate(name, 1<<20))
	}
	require.NoError(t, os.Link(filepath.Join(dir, MemoryPath), filepath.Join(dir, "shared-memory")))
	var out bytes.Buffer
	require.NoError(t, Write(context.Background(), &out, dir, Manifest{SchemaVersion: 1}, func() error { return nil }))
	z, err := zstd.NewReader(&out)
	require.NoError(t, err)
	defer z.Close()
	tr := tar.NewReader(z)
	h, err := tr.Next()
	require.NoError(t, err)
	require.Equal(t, ManifestPath, h.Name)
	var m Manifest
	require.NoError(t, json.NewDecoder(tr).Decode(&m))
	for _, file := range m.Files {
		h, err := tr.Next()
		require.NoError(t, err)
		require.Equal(t, file.Path, h.Name)
		require.Equal(t, file.Size, h.Size)
		switch file.Path {
		case OverlayPath:
			require.True(t, file.Sparse)
			require.Less(t, file.AllocatedBytes, file.Size)
		case MemoryPath:
			require.False(t, file.Sparse)
			require.Equal(t, file.Size, file.AllocatedBytes)
		}
		data, err := io.ReadAll(tr)
		require.NoError(t, err)
		want, err := os.ReadFile(filepath.Join(dir, file.Path))
		require.NoError(t, err)
		require.True(t, bytes.Equal(want, data), "archive changed %s", file.Path)
	}
	_, err = tr.Next()
	require.ErrorIs(t, err, io.EOF)
}
