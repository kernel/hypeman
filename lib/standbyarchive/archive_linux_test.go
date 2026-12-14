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
	"strconv"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

// The memory file is hardlinked, and after Open the directory is swapped for a
// symlink to another tree, as fork restore can do. The archive must still hold the
// original bytes. The lowered USTAR limit sends sparse members through the PAX
// size record.
func TestArchiveRoundTrip(t *testing.T) {
	for _, limit := range []int64{maxUSTARSize, 1024} {
		t.Run(strconv.FormatInt(limit, 10), func(t *testing.T) {
			saved := maxUSTARSize
			maxUSTARSize = limit
			t.Cleanup(func() { maxUSTARSize = saved })

			root := t.TempDir()
			dir, other := filepath.Join(root, "instance"), filepath.Join(root, "fork")
			for _, tree := range []string{dir, other} {
				for _, path := range filePaths {
					name := filepath.Join(tree, path)
					require.NoError(t, os.MkdirAll(filepath.Dir(name), 0700))
					require.NoError(t, os.WriteFile(name, []byte(tree+path), 0600))
				}
				require.NoError(t, os.Truncate(filepath.Join(tree, OverlayPath), 1<<20))
				require.NoError(t, os.Truncate(filepath.Join(tree, MemoryPath), 1<<20))
			}
			require.NoError(t, os.Link(filepath.Join(dir, MemoryPath), filepath.Join(root, "shared-memory")))
			want := map[string][]byte{}
			for _, path := range filePaths {
				data, err := os.ReadFile(filepath.Join(dir, path))
				require.NoError(t, err)
				want[path] = data
			}

			src, err := Open(dir)
			require.NoError(t, err)
			defer src.Close()
			require.NoError(t, os.Rename(dir, dir+".bak"))
			require.NoError(t, os.Symlink(other, dir))
			var out bytes.Buffer
			require.NoError(t, Write(context.Background(), &out, src, Manifest{SchemaVersion: 1}, func() error { return nil }))

			z, err := zstd.NewReader(&out)
			require.NoError(t, err)
			defer z.Close()
			var manifest Manifest
			var sums map[string]string
			var names []string
			tr := tar.NewReader(z)
			for {
				h, err := tr.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(t, err)
				names = append(names, h.Name)
				data, err := io.ReadAll(tr)
				require.NoError(t, err)
				switch h.Name {
				case ManifestPath:
					require.NoError(t, json.Unmarshal(data, &manifest))
				case ChecksumsPath:
					require.NoError(t, json.Unmarshal(data, &sums))
				default:
					require.Equal(t, want[h.Name], data, h.Name)
				}
				if h.Name == OverlayPath || h.Name == MemoryPath {
					require.Equal(t, tar.FormatPAX, h.Format, h.Name)
				}
			}
			require.Equal(t, append(append([]string{ManifestPath}, filePaths[:]...), ChecksumsPath), names)
			require.Len(t, manifest.Files, len(filePaths))
			for _, file := range manifest.Files {
				sum := sha256.Sum256(want[file.Path])
				require.Equal(t, hex.EncodeToString(sum[:]), sums[file.Path], file.Path)
				require.Equal(t, int64(len(want[file.Path])), file.Size, file.Path)
				require.Equal(t, file.Path == OverlayPath || file.Path == MemoryPath, file.Sparse, file.Path)
			}
		})
	}
}
