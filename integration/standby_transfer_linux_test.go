//go:build linux

package integration

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
	"github.com/kernel/hypeman/lib/network/testsupport"
	"github.com/kernel/hypeman/lib/oapi"
	"github.com/kernel/hypeman/lib/peertls"
	"github.com/kernel/hypeman/lib/peertls/peertlstest"
	"github.com/stretchr/testify/require"
)

// TestStandbyTransferBetweenDaemons moves a Firecracker standby instance between
// two hypeman daemons through the source's private mutual-TLS transfer listener.
// Run as root with a built hypeman binary and KVM:
//
//	HYPEMAN_TRANSFER_TEST_BINARY=bin/hypeman go test -run TestStandbyTransferBetweenDaemons ./integration/
func TestStandbyTransferBetweenDaemons(t *testing.T) {
	binary := os.Getenv("HYPEMAN_TRANSFER_TEST_BINARY")
	if binary == "" {
		t.Skip("set HYPEMAN_TRANSFER_TEST_BINARY to the built hypeman binary")
	}
	root, err := os.MkdirTemp("/var/tmp", "st-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(root)) })

	// Peers are trusted by certificate name: the source is dialed as localhost,
	// and the target's certificate names it under hypeman.test.
	const srcIP, dstIP, dstName = "127.0.0.2", "127.0.0.3", "target.hypeman.test"
	peers := []string{"localhost", "*.hypeman.test"}
	ca := peertlstest.NewCA(t, root, "peers")
	srcCert, srcKey := ca.Issue(t, root, "localhost", 2)
	dstCert, dstKey := ca.Issue(t, root, dstName, 3)
	transferPort := freePort(t)
	origin := fmt.Sprintf("https://localhost:%d", transferPort)
	src := newTransferDaemon(t, binary, filepath.Join(root, "src"), srcIP, fmt.Sprintf(`peering:
  listen_address: "127.0.0.1:%d"
  cert_file: %q
  key_file: %q
  ca_file: %q
  peers: [%q, %q]
`, transferPort, srcCert, srcKey, ca.File, peers[0], peers[1]))
	dst := newTransferDaemon(t, binary, filepath.Join(root, "dst"), dstIP, fmt.Sprintf(`peering:
  cert_file: %q
  key_file: %q
  ca_file: %q
  peers: [%q, %q]
`, dstCert, dstKey, ca.File, peers[0], peers[1]))

	const image = "docker.io/library/alpine:latest"
	for _, d := range []transferDaemon{src, dst} {
		d.call(t, "POST", "/images", map[string]any{"name": image}, nil, http.StatusAccepted)
		require.Eventually(t, func() bool {
			status, data := d.request(t, "GET", "/images/"+strings.ReplaceAll(image, "/", "%2F"), nil, d.token)
			return status == http.StatusOK && bytes.Contains(data, []byte(`"status":"ready"`))
		}, 3*time.Minute, 500*time.Millisecond, "image not ready in %s", d.root)
	}

	var guest oapi.Instance
	src.call(t, "POST", "/instances", map[string]any{
		"name": "standby-transfer", "image": image, "hypervisor": "firecracker",
		"size": "512MB", "overlay_size": "256MB", "vcpus": 2, "skip_kernel_headers": true,
		"entrypoint": []string{"/bin/sh", "-c"}, "cmd": []string{"sleep 1800"},
	}, &guest, http.StatusCreated)
	id := guest.Id
	instance := "/instances/" + id
	t.Cleanup(func() {
		src.request(t, "DELETE", instance, nil, src.token)
		dst.request(t, "DELETE", instance, nil, dst.token)
	})
	src.waitRunning(t, instance)
	src.exec(t, instance, "sh", "-ec", "mkdir /move-proof; mount -t tmpfs tmpfs /move-proof; echo persisted >/move-proof/marker")
	bootID := src.exec(t, instance, "cat", "/proc/sys/kernel/random/boot_id")
	src.call(t, "POST", instance+"/standby", nil, &guest, http.StatusOK)
	require.Equal(t, oapi.InstanceStateStandby, guest.State)
	srcIPAddr := *guest.Network.Ip

	exportToken := src.mint(t, []string{"instance:export"})
	exportURL := origin + instance + "/export"
	status, body := src.request(t, "GET", instance+"/export", nil, exportToken)
	require.Equal(t, http.StatusNotFound, status, "main API must not serve exports: %s", body)

	pem, err := os.ReadFile(ca.File)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(pem))
	noCert := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}
	req, err := http.NewRequest(http.MethodGet, exportURL, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+exportToken)
	_, err = noCert.Do(req)
	require.Error(t, err, "the peering listener must refuse a client without a peer certificate")

	peer, err := peertls.Load(dstCert, dstKey, ca.File, peers)
	require.NoError(t, err)
	withCert := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: peer.ClientConfig()}}
	req.Header.Set("Authorization", "Bearer "+src.token)
	resp, err := withCert.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusForbidden, resp.StatusCode, "a token without instance:export is refused")

	var started oapi.StandbyImport
	dst.call(t, "POST", "/instances/import", map[string]any{
		"id": id, "import_id": "move-1", "source_url": exportURL, "source_bearer_token": exportToken,
	}, &started, http.StatusAccepted)
	require.Equal(t, id, started.Id)
	var imported oapi.StandbyImport
	require.Eventually(t, func() bool {
		dst.call(t, "GET", instance+"/import?wait=30s", nil, &imported, http.StatusOK)
		return imported.State != oapi.Running
	}, 5*time.Minute, time.Second)
	require.Equal(t, oapi.Succeeded, imported.State, "%+v", imported.Error)
	require.Positive(t, imported.TransferBytes)
	require.NotNil(t, imported.Instance)
	require.Equal(t, oapi.InstanceStateStandby, imported.Instance.State)
	require.NotNil(t, imported.Instance.Network)
	importedIP := *imported.Instance.Network.Ip
	require.NotEqual(t, srcIPAddr, importedIP)
	src.call(t, "GET", instance, nil, &guest, http.StatusOK)
	require.Equal(t, oapi.InstanceStateStandby, guest.State, "the source stays in standby")

	dst.call(t, "POST", instance+"/restore", nil, &guest, http.StatusOK)
	dst.waitRunning(t, instance)
	require.Equal(t, "persisted", dst.exec(t, instance, "cat", "/move-proof/marker"))
	require.Equal(t, bootID, dst.exec(t, instance, "cat", "/proc/sys/kernel/random/boot_id"))
	require.Contains(t, dst.exec(t, instance, "ip", "-4", "addr", "show", "eth0"), importedIP)

	auditLog, err := os.ReadFile(filepath.Join(src.root, "hypeman.log"))
	require.NoError(t, err)
	require.Contains(t, string(auditLog), "standby export audit")
	require.Contains(t, string(auditLog), "CN="+dstName)
}

type transferDaemon struct {
	url, root, secret, token string
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// newTransferDaemon starts hypeman on a test-harness bridge and a free subnet, and
// removes the bridge and its iptables rules when the test ends.
func newTransferDaemon(t *testing.T, binary, root, ingressAddress, extra string) transferDaemon {
	t.Helper()
	testsupport.SweepOrphanedRulesOnce()
	bridge := fmt.Sprintf("hi%04x%03x", testNetworkRunSeed&0xffff, testNetworkSeq.Add(1)%0xfff)
	subnet := allocateTestSubnet(t, testNetworkRunSeed+testNetworkSeq.Load()-1)
	require.NoError(t, os.MkdirAll(root, 0700))
	nonce := make([]byte, 32)
	_, err := rand.Read(nonce)
	require.NoError(t, err)
	d := transferDaemon{root: root, secret: hex.EncodeToString(nonce)}
	d.token = d.mint(t, nil)
	apiPort := freePort(t)
	cfg := fmt.Sprintf(`data_dir: %q
jwt_secret: %q
listen_address: 127.0.0.1
port: "%d"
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
%s`, root, d.secret, apiPort, bridge, subnet, ingressAddress, freePort(t), freePort(t), extra)
	configFile := filepath.Join(root, "config.yaml")
	require.NoError(t, os.WriteFile(configFile, []byte(cfg), 0600))
	logFile := filepath.Join(root, "hypeman.log")
	log, err := os.Create(logFile)
	require.NoError(t, err)
	defer log.Close()
	cmd := exec.Command(binary)
	cmd.Env = append(os.Environ(), "CONFIG_PATH="+configFile)
	cmd.Stdout, cmd.Stderr = log, log
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
		if out, err := exec.Command("ip", "link", "del", bridge).CombinedOutput(); err != nil {
			t.Logf("delete bridge %s: %v: %s", bridge, err, out)
		}
		testsupport.SweepOrphanedRules()
		if t.Failed() {
			buf, _ := os.ReadFile(logFile)
			if len(buf) > 12000 {
				buf = buf[len(buf)-12000:]
			}
			t.Logf("%s log:\n%s", root, buf)
		}
	})
	d.url = fmt.Sprintf("http://127.0.0.1:%d", apiPort)
	require.Eventually(t, func() bool {
		resp, err := transferHTTP.Get(d.url + "/health")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 3*time.Minute, 200*time.Millisecond, "daemon in %s did not become healthy", root)
	return d
}

var transferHTTP = &http.Client{Timeout: 2 * time.Minute}

// mint signs a token for d; nil permissions yield a legacy full-access token.
func (d transferDaemon) mint(t *testing.T, permissions []string) string {
	t.Helper()
	claims := jwt.MapClaims{"sub": "standby-transfer-test", "exp": time.Now().Add(10 * time.Minute).Unix()}
	if permissions != nil {
		claims["permissions"] = permissions
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(d.secret))
	require.NoError(t, err)
	return token
}

func (d transferDaemon) waitRunning(t *testing.T, instance string) {
	t.Helper()
	var guest oapi.Instance
	require.Eventually(t, func() bool {
		status, data := d.request(t, "GET", instance, nil, d.token)
		return status == http.StatusOK && json.Unmarshal(data, &guest) == nil && guest.State == oapi.InstanceStateRunning
	}, time.Minute, 200*time.Millisecond)
}

func (d transferDaemon) request(t *testing.T, method, path string, input any, token string) (int, []byte) {
	t.Helper()
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		require.NoError(t, err)
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, d.url+path, body)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := transferHTTP.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, data
}

func (d transferDaemon) call(t *testing.T, method, path string, input, output any, want int) {
	t.Helper()
	status, data := d.request(t, method, path, input, d.token)
	require.Equal(t, want, status, "%s %s: %s", method, path, data)
	if output != nil {
		require.NoError(t, json.Unmarshal(data, output), "%s", data)
	}
}

func (d transferDaemon) exec(t *testing.T, instance string, command ...string) string {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(d.url, "http")+instance+"/exec", http.Header{"Authorization": {"Bearer " + d.token}})
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(60*time.Second)))
	require.NoError(t, conn.WriteJSON(map[string]any{"command": command, "wait_for_agent": 30, "timeout": 50}))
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
