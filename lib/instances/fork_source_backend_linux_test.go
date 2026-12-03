package instances

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/hypervisor/qemu"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/stretchr/testify/require"
)

// An independent process owns the Firecracker control socket. Only a verified,
// unloaded owner may be terminated to retry the interrupted restore.
func startForkTestFirecracker(t *testing.T, socket, state string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestForkSourceFirecrackerHelper$")
	cmd.Env = append(os.Environ(), "HYPEMAN_FC_TEST_SOCKET="+socket, "HYPEMAN_FC_TEST_STATE="+state)
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line, err := bufio.NewReader(out).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "ready\n", line)
	return cmd
}

func TestForkSourceFirecrackerHelper(t *testing.T) {
	socket := os.Getenv("HYPEMAN_FC_TEST_SOCKET")
	if socket == "" {
		return
	}
	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)
	fmt.Println("ready")
	err = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"state": os.Getenv("HYPEMAN_FC_TEST_STATE")})
	}))
	t.Fatal(err)
}

type recoveredFirecrackerStarter struct {
	concurrentForkPrepareTestStarter
	t *testing.T
}

func (s recoveredFirecrackerStarter) RestoreVM(_ context.Context, _ *paths.Paths, _, socket, _ string) (int, hypervisor.Hypervisor, error) {
	cmd := startForkTestFirecracker(s.t, socket, "Running")
	return cmd.Process.Pid, lifecycleNoopHypervisor{state: hypervisor.StateRunning}, nil
}

func TestForkSourceRetriesEmptyFirecracker(t *testing.T) {
	m, id := newLifecycleNoopManagerWithInstance(t, StateStandby, time.Now().UTC())
	meta, err := m.loadMetadata(id)
	require.NoError(t, err)
	meta.HypervisorType, meta.SkipGuestAgent = hypervisor.TypeFirecracker, true
	meta.ForkSourceRestorePending, meta.ForkSourceCheckpointReady = true, true
	meta.SocketPath = filepath.Join(meta.DataDir, "fc.sock")
	cmd := startForkTestFirecracker(t, meta.SocketPath, "Not started")
	meta.HypervisorProcessIdentity.Set(cmd.Process.Pid)
	meta.HypervisorStartTime++ // Same PID, wrong launch identity.
	require.NoError(t, m.saveMetadata(meta))
	_, err = m.RestoreInstance(t.Context(), id)
	require.ErrorIs(t, err, ErrInvalidState)
	require.True(t, ProcessExists(cmd.Process.Pid))
	require.FileExists(t, filepath.Join(m.paths.InstanceSnapshotLatest(id), "memory"))

	// The API died between recording its launch intent and saving the PID.
	meta.HypervisorProcessIdentity = HypervisorProcessIdentity{HypervisorBootID: hostBootID()}
	require.NoError(t, m.saveMetadata(meta))
	m.imageManager = readyFixtureImageManager{name: meta.Image}
	m.vmStarters = map[hypervisor.Type]hypervisor.VMStarter{meta.HypervisorType: recoveredFirecrackerStarter{t: t}}
	got, err := m.RestoreInstance(t.Context(), id)
	require.NoError(t, err)
	require.False(t, ProcessExists(cmd.Process.Pid))
	require.NotEqual(t, cmd.Process.Pid, *got.HypervisorPID)
	require.False(t, got.ForkSourceRestorePending)
	require.True(t, forkTargetStateAlreadyApplied(got, StateRunning))
}

type checkingQEMURestore struct {
	concurrentForkPrepareTestStarter
	check func() error
}

func (s checkingQEMURestore) RestoreVM(context.Context, *paths.Paths, string, string, string) (int, hypervisor.Hypervisor, error) {
	return 0, nil, s.check()
}

func TestForkSourceReconcilesQEMUCheckpointCIDBeforeLaunch(t *testing.T) {
	m, id := newLifecycleNoopManagerWithInstance(t, StateStandby, time.Now().UTC())
	meta, err := m.loadMetadata(id)
	require.NoError(t, err)
	meta.HypervisorType, meta.VsockCID = hypervisor.TypeQEMU, 100
	meta.SkipGuestAgent, meta.ForkSourceRestorePending, meta.ForkSourceCheckpointReady = true, true, true
	require.NoError(t, m.saveMetadata(meta))
	config := filepath.Join(m.paths.InstanceSnapshotLatest(id), "qemu-config.json")
	require.NoError(t, os.WriteFile(config, []byte(`{"VsockCID":100}`), 0644))
	starter := qemu.NewStarter()
	m.vmStarters = map[hypervisor.Type]hypervisor.VMStarter{meta.HypervisorType: starter}
	interrupted := errors.New("interrupted metadata write")
	m.renameMetadataFn = func(string, string) error { return interrupted }
	require.ErrorIs(t, m.rotateSourceVsockForRestore(t.Context(), id, "child"), interrupted)
	data, err := os.ReadFile(config)
	require.NoError(t, err)
	var saved hypervisor.VMConfig
	require.NoError(t, json.Unmarshal(data, &saved))
	require.NotEqual(t, meta.VsockCID, saved.VsockCID)
	stoppedAtLaunch := errors.New("reached launch")
	fresh := &manager{paths: m.paths, imageManager: readyFixtureImageManager{name: meta.Image}}
	fresh.vmStarters = map[hypervisor.Type]hypervisor.VMStarter{meta.HypervisorType: checkingQEMURestore{check: func() error {
		record, err := fresh.loadMetadata(id)
		require.NoError(t, err)
		require.Equal(t, saved.VsockCID, record.VsockCID, "the agent must dial the CID QEMU will use, even after another restart")
		return stoppedAtLaunch
	}}}
	_, err = fresh.RestoreInstance(t.Context(), id)
	require.ErrorIs(t, err, stoppedAtLaunch)
}

func TestForkSourceKeepsCheckpointOnQEMUError(t *testing.T) {
	// Even the status string "running" must agree with the QMP running bit.
	for _, status := range []string{"guest-panicked", "io-error", "internal-error", "watchdog", "running"} {
		t.Run(status, func(t *testing.T) {
			m, id := newLifecycleNoopManagerWithInstance(t, StateStandby, time.Now().UTC())
			meta, err := m.loadMetadata(id)
			require.NoError(t, err)
			meta.NetworkEnabled, meta.ForkSourceRestorePending = true, true
			meta.HypervisorType = hypervisor.TypeQEMU
			meta.SocketPath = filepath.Join(t.TempDir(), "q.sock")
			require.NoError(t, m.saveMetadata(meta))
			ln, err := net.Listen("unix", meta.SocketPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = ln.Close(); qemu.Remove(meta.SocketPath) })
			go func() {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				defer c.Close()
				io.WriteString(c, `{"QMP":{"version":{"qemu":{"major":8,"minor":2,"micro":0}},"capabilities":[]}}`+"\n")
				dec := json.NewDecoder(c)
				for {
					var req struct{ Execute string }
					if dec.Decode(&req) != nil {
						return
					}
					switch req.Execute {
					case "qmp_capabilities":
						io.WriteString(c, `{"return":{}}`+"\n")
					case "query-status":
						fmt.Fprintf(c, "{\"return\":{\"running\":false,\"status\":%q}}\n", status)
					default:
						return
					}
				}
			}()
			// Ordinary queries still show a live QEMU process. That display state
			// must not authorize removing the checkpoint.
			display, err := m.GetInstance(t.Context(), id)
			require.NoError(t, err)
			require.True(t, forkTargetStateAlreadyApplied(display, StateRunning))
			_, err = m.RestoreInstance(t.Context(), id)
			require.ErrorIs(t, err, ErrInvalidState)
			record, err := m.loadMetadata(id)
			require.NoError(t, err)
			require.True(t, record.ForkSourceRestorePending)
			require.FileExists(t, filepath.Join(m.paths.InstanceSnapshotLatest(id), "memory"))
		})
	}
}
