package instances

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/kernel/hypeman/lib/paths"
	"github.com/stretchr/testify/require"
)

// Cuts power to an XFS filesystem just after metadata was replaced: the journal,
// which holds the renames, survives, and file data that was never synced does not.
func TestMetadataSurvivesHostCrash(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("mounting a scratch filesystem requires root")
	}
	for _, bin := range []string{"mkfs.xfs", "xfs_io", "mount", "umount"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
	run := func(args ...string) {
		t.Helper()
		out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
		require.NoError(t, err, "%v: %s", args, out)
	}

	dir := t.TempDir()
	image, mnt := filepath.Join(dir, "fs.img"), filepath.Join(dir, "mnt")
	require.NoError(t, os.WriteFile(image, nil, 0600))
	require.NoError(t, os.Truncate(image, 320<<20))
	require.NoError(t, os.Mkdir(mnt, 0755))
	run("mkfs.xfs", "-q", image)
	if out, err := exec.Command("mount", "-o", "loop", image, mnt).CombinedOutput(); err != nil {
		t.Skipf("cannot mount a loop device: %s", out)
	}
	t.Cleanup(func() { _ = exec.Command("umount", mnt).Run() })

	m := &manager{paths: paths.New(mnt)}
	save := func(name string) {
		t.Helper()
		for i := range 10 {
			id := fmt.Sprintf("guest-%d", i)
			require.NoError(t, m.ensureDirectories(id))
			require.NoError(t, m.saveMetadata(&metadata{StoredMetadata: StoredMetadata{Id: id, Name: name}}))
		}
	}
	save("before")
	run("sync")
	save("after")
	// A fork is flushed after its save, once it has released the shared fork lock.
	require.NoError(t, m.ensureDirectories("guest-10"))
	require.NoError(t, m.saveMetadata(&metadata{StoredMetadata: StoredMetadata{Id: "guest-10", Name: "after"}, deferSync: true}))
	m.syncMetadata(t.Context(), "guest-10")
	// A macOS snapshot restore stages its metadata with the files it swaps in.
	require.NoError(t, os.MkdirAll(m.paths.SnapshotGuestDir("snap"), 0755))
	require.NoError(t, m.replaceMacOSInstanceWithSnapshotPayload("snap", &metadata{StoredMetadata: StoredMetadata{Id: "guest-0", Name: "after"}}))
	run("xfs_io", "-x", "-c", "shutdown -f", mnt)
	run("umount", mnt)
	run("mount", "-o", "loop", image, mnt)

	for i := range 11 {
		data, err := os.ReadFile(m.paths.InstanceMetadata(fmt.Sprintf("guest-%d", i)))
		require.NoError(t, err)
		var meta metadata
		require.NoError(t, json.Unmarshal(data, &meta), "metadata is %d bytes after the crash", len(data))
		require.Contains(t, []string{"before", "after"}, meta.Name)
	}
}
