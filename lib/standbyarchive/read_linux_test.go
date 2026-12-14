package standbyarchive

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

// The reader must restore sparse files exactly and reject an archive whose
// contents do not match checksums.json.
func TestReaderVerifiesChecksums(t *testing.T) {
	dir := t.TempDir()
	for _, path := range filePaths {
		name := filepath.Join(dir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0700))
		require.NoError(t, os.WriteFile(name, []byte("contents of "+path), 0600))
	}
	require.NoError(t, os.Truncate(filepath.Join(dir, MemoryPath), 1<<20))
	src, err := Open(dir)
	require.NoError(t, err)
	defer src.Close()
	var out bytes.Buffer
	require.NoError(t, Write(context.Background(), &out, src, Manifest{SchemaVersion: 1}, func() error { return nil }))

	extract := func(archive []byte) (string, error) {
		r, err := NewReader(bytes.NewReader(archive))
		if err != nil {
			return "", err
		}
		defer r.Close()
		if _, err := r.Metadata(); err != nil {
			return "", err
		}
		target := t.TempDir()
		return target, r.Extract(context.Background(), target)
	}

	target, err := extract(out.Bytes())
	require.NoError(t, err)
	for _, path := range filePaths[1:] {
		want, err := os.ReadFile(filepath.Join(dir, path))
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(target, path))
		require.NoError(t, err)
		require.Equal(t, want, got, path)
	}

	z, err := zstd.NewReader(&out)
	require.NoError(t, err)
	plain, err := io.ReadAll(z)
	z.Close()
	require.NoError(t, err)
	plain = bytes.Replace(plain, []byte("contents of "+StatePath), []byte("CONTENTS OF "+StatePath), 1)
	var tampered bytes.Buffer
	zw, err := zstd.NewWriter(&tampered)
	require.NoError(t, err)
	_, err = zw.Write(plain)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	_, err = extract(tampered.Bytes())
	require.ErrorIs(t, err, ErrInvalidArchive)
}
