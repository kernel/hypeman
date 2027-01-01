package firecracker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// On Darwin host_dev_name is a file relative to the VMM's working directory.
// Keeping it constant lets forks load the same NIC in different directories.
const networkDevice = "net/tap0"

// The userspace stack implements a subset of nft syntax. Allow replies to
// host-initiated connections, but no new guest connections to the host or private networks.
const networkRules = `add table inet t
add chain inet t input { type filter hook input priority filter; policy accept; }
add chain inet t forward { type filter hook forward priority filter; policy accept; }
add rule inet t input iifname v ct state established,related counter accept
add rule inet t input iifname v counter drop
add rule inet t forward iifname v ip saddr != %s/32 counter drop
add rule inet t forward iifname v ip daddr { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16, 224.0.0.0/4 } counter reject
add rule inet t forward iifname v counter accept
add rule inet t forward oifname v ct state established,related counter accept
add rule inet t forward oifname v counter drop
`

func writeNetwork(dir, ip string) error {
	guest, err := netip.ParseAddr(ip)
	if err != nil || !guest.Is4() {
		return fmt.Errorf("invalid firecracker guest IP %q", ip)
	}
	data, err := json.Marshal(map[string]string{
		"gateway":   guest.Prev().String(),
		"guest":     ip,
		"host":      "192.0.2.1", // Synthetic source of host-initiated TCP connections.
		"interface": "v",
		"rules":     fmt.Sprintf(networkRules, ip),
	})
	if err != nil {
		return err
	}
	path := filepath.Join(dir, networkDevice)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}

// DialGuestTCP opens a TCP stream through firecracker-macos. The socket also
// accepts firewall updates, so never pass arbitrary commands from callers.
func DialGuestTCP(ctx context.Context, dir string, port uint16) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", filepath.Join(dir, networkDevice+".sock"))
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	err = connectGuest(conn, port)
	if !stop() {
		return nil, ctx.Err()
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func connectGuest(conn net.Conn, port uint16) error {
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(conn, "connect %d\n", port); err != nil {
		return err
	}
	var reply [3]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil {
		return err
	}
	if string(reply[:]) != "ok\n" {
		return fmt.Errorf("guest port %d: %w", port, syscall.ECONNREFUSED)
	}
	return conn.SetDeadline(time.Time{})
}
