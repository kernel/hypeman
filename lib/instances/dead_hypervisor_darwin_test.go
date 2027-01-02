package instances

import (
	"bufio"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/stretchr/testify/require"
)

// TestFirecrackerListenerHelper is a process that listens like Firecracker but
// never accepts, as when the hypervisor is frozen.
func TestFirecrackerListenerHelper(t *testing.T) {
	if os.Getenv("FIRECRACKER_LISTENER_HELPER") == "" {
		t.Skip("helper process")
	}
	listener, err := net.Listen("unix", os.Args[len(os.Args)-1])
	require.NoError(t, err)
	defer listener.Close()
	_, _ = os.Stdout.WriteString("ready\n")
	_, _ = os.Stdin.Read(make([]byte, 1))
}

func TestFrozenFirecrackerIsNotStopped(t *testing.T) {
	// macOS limits socket paths to 104 bytes, more than its TMPDIR leaves room for.
	dir, err := os.MkdirTemp("/tmp", "hm fc-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	m := &manager{paths: paths.New(dir)}
	socket := filepath.Join(dir, hypervisor.SocketNameForType(hypervisor.TypeFirecracker))

	vmm := exec.Command(os.Args[0], "-test.run=^TestFirecrackerListenerHelper$", "--", "--api-sock", socket)
	vmm.Env = append(os.Environ(), "FIRECRACKER_LISTENER_HELPER=1")
	stdin, err := vmm.StdinPipe()
	require.NoError(t, err)
	defer stdin.Close()
	stdout, err := vmm.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, vmm.Start())
	t.Cleanup(func() { _ = vmm.Process.Kill() })
	_, err = bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)

	// Fill the backlog, as repeated state queries do.
	for range 1000 {
		var conn net.Conn
		if conn, err = net.Dial("unix", socket); err != nil {
			break
		}
		defer conn.Close()
	}
	require.ErrorIs(t, err, syscall.ECONNREFUSED)

	unrelated := os.Getpid()
	for name, pid := range map[string]*int{"recorded": &vmm.Process.Pid, "not recorded yet": nil} {
		stored := &StoredMetadata{
			Id: "frozen", DataDir: dir, SocketPath: socket, HypervisorType: hypervisor.TypeFirecracker,
			HypervisorProcessIdentity: HypervisorProcessIdentity{HypervisorPID: pid},
		}
		require.Equal(t, StateUnknown, m.deriveStateWithoutHydration(context.Background(), stored).State, name)
		require.True(t, admissionSocketActive(stored), name)
	}

	// Leave the process unreaped, as the API does with its Firecracker children.
	require.NoError(t, vmm.Process.Kill())
	for name, pid := range map[string]*int{"recorded": &vmm.Process.Pid, "recycled": &unrelated} {
		stored := &StoredMetadata{
			Id: "dead", DataDir: dir, SocketPath: socket, HypervisorType: hypervisor.TypeFirecracker,
			HypervisorProcessIdentity: HypervisorProcessIdentity{HypervisorPID: pid},
		}
		require.Eventually(t, func() bool {
			return m.deriveStateWithoutHydration(context.Background(), stored).State == StateStopped
		}, 5*time.Second, 50*time.Millisecond, name)
		require.False(t, admissionSocketActive(stored), name)
	}
}
