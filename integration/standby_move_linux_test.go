//go:build linux

package integration

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
	"github.com/kernel/hypeman/lib/oapi"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/stretchr/testify/require"
)

// Run as root with a built Hypeman binary, KVM, and network administration
// privileges. Use an isolated network namespace on a shared host.
func TestCrossHostStandbyMove(t *testing.T) {
	binary := os.Getenv("HYPEMAN_MOVE_TEST_BINARY")
	if binary == "" {
		t.Skip("set HYPEMAN_MOVE_TEST_BINARY to the built hypeman binary")
	}
	root, err := os.MkdirTemp("/var/tmp", "sm-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(root)) })

	dst := newMoveServer(t, binary, filepath.Join(root, "dst"), "127.0.0.3", "172.29.79.0/24")
	upstream, err := url.Parse(dst.url)
	require.NoError(t, err)
	proxy := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(upstream))
	t.Cleanup(proxy.Close)
	caFile := filepath.Join(root, "ca.pem")
	require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: proxy.Certificate().Raw}), 0600))
	t.Setenv("SSL_CERT_FILE", caFile)
	src := newMoveServer(t, binary, filepath.Join(root, "src"), "127.0.0.2", "172.29.78.0/24")

	const image = "docker.io/library/alpine:latest"
	for _, server := range []moveServer{src, dst} {
		if os.Getenv("HYPEMAN_MOVE_TEST_FIXTURES") == "" {
			server.call(t, "POST", "/images", map[string]any{"name": image}, nil, http.StatusAccepted)
		}
		require.Eventually(t, func() bool {
			status, data := server.request(t, "GET", "/images/"+url.PathEscape(image), nil, nil)
			return status == http.StatusOK && bytes.Contains(data, []byte(`"status":"ready"`))
		}, 90*time.Second, 500*time.Millisecond, "image %s not ready in %s", image, server.root)
	}

	for _, hv := range []string{"firecracker", "cloud-hypervisor"} {
		t.Run(hv, func(t *testing.T) {
			var guest oapi.Instance
			src.call(t, "POST", "/instances", map[string]any{
				"name": "standby-move-" + hv, "image": image, "hypervisor": hv,
				"size": "512MB", "overlay_size": "256MB", "vcpus": 2, "skip_kernel_headers": true,
				"entrypoint": []string{"/bin/sh", "-c"}, "cmd": []string{"sleep 1800"}, "ttl": "15m",
			}, &guest, http.StatusCreated)
			id := guest.Id
			instance := "/instances/" + id
			t.Cleanup(func() {
				src.request(t, "DELETE", instance, nil, nil)
				dst.request(t, "DELETE", instance, nil, nil)
			})
			src.waitRunning(t, instance)
			src.exec(t, instance, "sh", "-ec", "mkdir /move-proof; mount -t tmpfs tmpfs /move-proof; cat /proc/sys/kernel/random/boot_id >/move-proof/marker")
			marker := src.exec(t, instance, "cat", "/move-proof/marker")
			require.NotEmpty(t, marker)
			src.call(t, "POST", instance+"/standby", nil, &guest, http.StatusOK)
			require.Equal(t, oapi.InstanceStateStandby, guest.State)
			require.NotNil(t, guest.ExpiresAt, "source TTL should be set")

			var sourceCopy oapi.StandbyCopy
			src.call(t, "POST", instance+"/standby-copy", nil, &sourceCopy, http.StatusCreated)
			require.NotEmpty(t, sourceCopy.Ip)
			var transfer oapi.SnapshotTransfer
			code, body := src.request(t, "POST", "/snapshots/"+sourceCopy.Generation+"/transfers",
				map[string]any{"destination_url": proxy.URL}, http.Header{"X-Hypeman-Destination-Token": {dst.token}})
			require.Equal(t, http.StatusAccepted, code, "%s", body)
			require.NoError(t, json.Unmarshal(body, &transfer))
			statusPath := "/snapshot-transfers/" + transfer.Id
			require.Eventually(t, func() bool {
				src.call(t, "GET", statusPath, nil, &transfer, http.StatusOK)
				return transfer.Status == "completed" || transfer.Status == "failed"
			}, 90*time.Second, 250*time.Millisecond)
			require.EqualValues(t, "completed", transfer.Status, "%+v", transfer)
			require.NotNil(t, transfer.DestinationSessionId)
			dst.call(t, "GET", instance, nil, nil, http.StatusNotFound)

			sessionPath := "/snapshot-import-sessions/" + *transfer.DestinationSessionId
			var session oapi.SnapshotImportSession
			dst.call(t, "POST", sessionPath+"/prepare-paused", nil, &session, http.StatusAccepted)
			require.Eventually(t, func() bool {
				dst.call(t, "GET", sessionPath, nil, &session, http.StatusOK)
				return session.Status == "prepared" || session.Status == "failed"
			}, 90*time.Second, 250*time.Millisecond)
			if session.Error != nil {
				t.Fatalf("paused import failed: %s", *session.Error)
			}
			require.EqualValues(t, "prepared", session.Status)
			require.NotNil(t, session.PreparedCopy)
			require.Equal(t, id, session.PreparedCopy.InstanceId)
			require.NotEmpty(t, session.PreparedCopy.Ip)
			require.NotEqual(t, sourceCopy.Ip, session.PreparedCopy.Ip)
			dst.call(t, "GET", instance, nil, &guest, http.StatusOK)
			require.Equal(t, id, guest.Id)
			require.Equal(t, oapi.InstanceStatePaused, guest.State)
			require.Nil(t, guest.ExpiresAt)
			dst.call(t, "GET", instance+"/exec", nil, nil, http.StatusConflict)
			src.call(t, "GET", instance, nil, &guest, http.StatusOK)
			require.Equal(t, oapi.InstanceStateStandby, guest.State)

			guard := url.Values{"generation": {sourceCopy.Generation}, "host": {sourceCopy.Host}, "ip": {sourceCopy.Ip}}
			for _, field := range []string{"generation", "host", "ip"} {
				valid := guard.Get(field)
				guard.Set(field, "stale")
				src.call(t, "DELETE", instance+"/standby-copy?"+guard.Encode(), nil, nil, http.StatusConflict)
				guard.Set(field, valid)
			}
			src.call(t, "GET", instance, nil, nil, http.StatusOK)
			t.Logf("%s: validated paused VMM with reserved IP; source retained after stale deletes", hv)

			dst.call(t, "POST", instance+"/restore", nil, &guest, http.StatusOK)
			dst.waitRunning(t, instance)
			require.Equal(t, marker, dst.exec(t, instance, "cat", "/move-proof/marker"))
			require.Equal(t, marker, dst.exec(t, instance, "cat", "/proc/sys/kernel/random/boot_id"))
			src.call(t, "DELETE", instance+"/standby-copy?"+guard.Encode(), nil, nil, http.StatusNoContent)
			src.call(t, "DELETE", instance+"/standby-copy?"+guard.Encode(), nil, nil, http.StatusNoContent)
			src.call(t, "GET", instance, nil, nil, http.StatusNotFound)
			require.NoDirExists(t, paths.New(src.root).InstanceDir(id))
			require.DirExists(t, paths.New(src.root).SnapshotDir(sourceCopy.Generation))
			t.Logf("%s: tmpfs marker and boot ID survived resume; guarded source deletion succeeded", hv)
		})
	}
}

type moveServer struct {
	url, root, token string
}

func newMoveServer(t *testing.T, binary, root, ingressAddress, subnet string) moveServer {
	t.Helper()
	require.NoError(t, os.MkdirAll(root, 0700))
	if fixtures := os.Getenv("HYPEMAN_MOVE_TEST_FIXTURES"); fixtures != "" {
		out, err := exec.Command("cp", "-a", "--reflink=auto", fixtures+"/.", root).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	reserve := func() net.Listener {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		require.NoError(t, err)
		return ln
	}
	api, metrics, admin := reserve(), reserve(), reserve()
	nonce := make([]byte, 32)
	_, err := rand.Read(nonce)
	require.NoError(t, err)
	secret := hex.EncodeToString(nonce)
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "standby-move-test", "exp": time.Now().Add(10 * time.Minute).Unix()}).SignedString([]byte(secret))
	require.NoError(t, err)
	cfg := fmt.Sprintf(`data_dir: %q
jwt_secret: %q
listen_address: 127.0.0.1
port: %q
network:
  bridge_name: %q
  subnet_cidr: %q
caddy:
  listen_address: %q
  admin_port: %d
metrics:
  port: %d
auto_standby:
  enabled: false
`, root, secret, fmt.Sprint(api.Addr().(*net.TCPAddr).Port), "sm"+secret[:10], subnet, ingressAddress, admin.Addr().(*net.TCPAddr).Port, metrics.Addr().(*net.TCPAddr).Port)
	configFile := filepath.Join(root, "config.yaml")
	require.NoError(t, os.WriteFile(configFile, []byte(cfg), 0600))
	logFile := filepath.Join(root, "hypeman.log")
	log, err := os.Create(logFile)
	require.NoError(t, err)
	defer log.Close()
	cmd := exec.Command(binary)
	cmd.Env = append(os.Environ(), "CONFIG_PATH="+configFile)
	cmd.Stdout, cmd.Stderr = log, log
	server := moveServer{url: "http://" + api.Addr().String(), root: root, token: token}
	for _, ln := range []net.Listener{api, metrics, admin} {
		require.NoError(t, ln.Close())
	}
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
		if t.Failed() {
			buf, _ := os.ReadFile(logFile)
			if len(buf) > 12000 {
				buf = buf[len(buf)-12000:]
			}
			t.Logf("%s log:\n%s", root, buf)
		}
	})
	require.Eventually(t, func() bool {
		resp, err := moveHTTP.Get(server.url + "/health")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 90*time.Second, 200*time.Millisecond)
	return server
}

var moveHTTP = &http.Client{Timeout: 60 * time.Second}

func (s moveServer) waitRunning(t *testing.T, instance string) {
	t.Helper()
	var guest oapi.Instance
	require.Eventually(t, func() bool {
		status, data := s.request(t, "GET", instance, nil, nil)
		return status == http.StatusOK && json.Unmarshal(data, &guest) == nil && guest.State == oapi.InstanceStateRunning
	}, 30*time.Second, 200*time.Millisecond)
}

func (s moveServer) request(t *testing.T, method, path string, input any, header http.Header) (int, []byte) {
	t.Helper()
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		require.NoError(t, err)
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, s.url+path, body)
	require.NoError(t, err)
	for key, values := range header {
		req.Header[key] = values
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.token)
	resp, err := moveHTTP.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, data
}

func (s moveServer) call(t *testing.T, method, path string, input, output any, want int) {
	t.Helper()
	status, data := s.request(t, method, path, input, nil)
	require.Equal(t, want, status, "%s %s: %s", method, path, data)
	if output != nil {
		require.NoError(t, json.Unmarshal(data, output), "%s", data)
	}
}

func (s moveServer) exec(t *testing.T, instance string, command ...string) string {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(s.url, "http")+instance+"/exec", http.Header{"Authorization": {"Bearer " + s.token}})
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(30*time.Second)))
	require.NoError(t, conn.WriteJSON(map[string]any{"command": command, "wait_for_agent": 20, "timeout": 25}))
	var output bytes.Buffer
	for {
		kind, data, err := conn.ReadMessage()
		require.NoError(t, err, "output: %s", output.String())
		if kind == websocket.BinaryMessage {
			output.Write(data)
			continue
		}
		var result struct {
			ExitCode *int `json:"exitCode"`
		}
		require.NoError(t, json.Unmarshal(data, &result))
		require.NotNil(t, result.ExitCode, "%s", data)
		require.Zero(t, *result.ExitCode, "%s", output.String())
		return strings.TrimSpace(output.String())
	}
}
