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

// readArchive decodes a Write output into manifest and member contents, and records
// each member's tar format.
func readArchive(t *testing.T, out []byte) (Manifest, map[string][]byte, map[string]tar.Format) {
	t.Helper()
	z, err := zstd.NewReader(bytes.NewReader(out))
	require.NoError(t, err)
	defer z.Close()
	var manifest Manifest
	contents := map[string][]byte{}
	formats := map[string]tar.Format{}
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
		formats[h.Name] = h.Format
	}
	return manifest, contents, formats
}

// writeDir archives dir into w, as the export does, with the sources opened first.
func writeDir(t *testing.T, w io.Writer, dir string, manifest Manifest) {
	t.Helper()
	src, err := Open(dir)
	require.NoError(t, err)
	defer src.Close()
	require.NoError(t, Write(context.Background(), w, src, manifest, func() error { return nil }))
}

func writeSourceTree(t *testing.T, dir string) {
	t.Helper()
	for _, path := range filePaths {
		name := filepath.Join(dir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0700))
		require.NoError(t, os.WriteFile(name, []byte(path), 0600))
	}
}

func TestSparseArchive(t *testing.T) {
	dir := t.TempDir()
	writeSourceTree(t, dir)
	for _, path := range []string{OverlayPath, MemoryPath} {
		require.NoError(t, os.Truncate(filepath.Join(dir, path), 1<<20))
	}
	// A hardlinked memory file is archived the same way as any other sparse file.
	require.NoError(t, os.Link(filepath.Join(dir, MemoryPath), filepath.Join(dir, "shared-memory")))
	var out bytes.Buffer
	writeDir(t, &out, dir, Manifest{SchemaVersion: 1})
	manifest, contents, formats := readArchive(t, out.Bytes())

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
			require.Equal(t, tar.FormatPAX, formats[file.Path], "sparse member must use the PAX layout")
		}
	}
}

// A sparse member whose stored size exceeds the USTAR limit carries the size in a
// PAX record and must still read back with its full contents.
func TestSparseMemberAboveUSTARLimit(t *testing.T) {
	saved := maxUSTARSize
	maxUSTARSize = 1024
	t.Cleanup(func() { maxUSTARSize = saved })

	dir := t.TempDir()
	writeSourceTree(t, dir)
	memory := filepath.Join(dir, MemoryPath)
	f, err := os.OpenFile(memory, os.O_RDWR|os.O_TRUNC, 0600)
	require.NoError(t, err)
	data := bytes.Repeat([]byte("m"), 8192)
	_, err = f.WriteAt(data, 4096)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(1<<20))
	require.NoError(t, f.Close())

	var out bytes.Buffer
	writeDir(t, &out, dir, Manifest{SchemaVersion: 1})
	manifest, contents, formats := readArchive(t, out.Bytes())

	want := make([]byte, 1<<20)
	copy(want[4096:], data)
	require.Equal(t, want, contents[MemoryPath])
	require.Equal(t, tar.FormatPAX, formats[MemoryPath])
	for _, file := range manifest.Files {
		if file.Path == MemoryPath {
			require.True(t, file.Sparse)
		}
	}
}

// Every data byte of the input must stay covered after the extent cap, and the
// encoded map must fit the reader's limit even when the input does not.
func TestLimitExtentsKeepsCoverageUnderMapLimit(t *testing.T) {
	const n = 70000
	extents := make([]extent, n)
	for i := range extents {
		extents[i] = extent{offset: int64(i) << 40, size: 1024}
	}
	size := int64(n-1)<<40 + 1024
	require.Greater(t, len(encodeSparseMap(extents, size)), 1<<20, "fixture must exceed the reader's map limit")

	limited := limitExtents(extents, maxSparseExtents)
	require.LessOrEqual(t, len(limited), maxSparseExtents)
	require.Less(t, len(encodeSparseMap(limited, size)), 1<<20)
	j := 0
	for _, e := range extents {
		for j < len(limited)-1 && limited[j].offset+limited[j].size < e.offset+e.size {
			j++
		}
		l := limited[j]
		require.True(t, l.offset <= e.offset && e.offset+e.size <= l.offset+l.size, "data at %d not covered", e.offset)
	}
}

func TestHashZerosStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, hashZeros(ctx, sha256.New(), 1<<30), context.Canceled)
}

// Fork restore can rename a source directory and symlink it to another tree. An
// archive opened before the swap must still hold the original bytes.
func TestOpenedSourcesSurviveDirectorySwap(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "instance")
	writeSourceTree(t, src)
	require.NoError(t, os.Truncate(filepath.Join(src, MemoryPath), 1<<20))
	original, err := os.ReadFile(filepath.Join(src, MemoryPath))
	require.NoError(t, err)

	sources, err := Open(src)
	require.NoError(t, err)
	defer sources.Close()

	other := filepath.Join(root, "fork")
	writeSourceTree(t, other)
	require.NoError(t, os.Truncate(filepath.Join(other, MemoryPath), 1<<20))
	require.NoError(t, os.Rename(src, src+".fork-bak"))
	require.NoError(t, os.Symlink(other, src))

	var out bytes.Buffer
	require.NoError(t, Write(context.Background(), &out, sources, Manifest{SchemaVersion: 1}, func() error { return nil }))
	_, contents, _ := readArchive(t, out.Bytes())
	require.Equal(t, original, contents[MemoryPath])
}
