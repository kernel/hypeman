package standbyarchive

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAlignExtents(t *testing.T) {
	require.Equal(t, []extent{{0, 8192}, {16384, 4096}, {24576, 1000}},
		alignExtents([]extent{{1024, 1024}, {4096, 100}, {17000, 10}, {24577, 999}}, 25576))
	require.Equal(t, []extent{{0, 12288}}, alignExtents([]extent{{0, 4097}, {8191, 4097}}, 1<<20),
		"extents that meet after widening are merged")
}

// OpenWithMemory owns the memory descriptor, including when another file fails.
func TestOpenWithMemoryClosesMemoryOnFailure(t *testing.T) {
	memory, err := os.Create(filepath.Join(t.TempDir(), "memory"))
	require.NoError(t, err)
	_, err = OpenWithMemory(t.TempDir(), memory)
	require.Error(t, err)
	require.ErrorIs(t, memory.Close(), os.ErrClosed)
}
