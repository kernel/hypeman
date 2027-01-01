package firecracker

import (
	"bufio"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDialGuestTCP(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "fc-net-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	require.NoError(t, writeNetwork(dir, "192.168.128.2"))
	listener, err := net.Listen("unix", filepath.Join(dir, networkDevice+".sock"))
	require.NoError(t, err)
	defer listener.Close()
	for _, tc := range []struct {
		name, reply string
		want        error
	}{
		{"data alongside handshake", "ok\nhello", nil},
		{"refusal", "connection refused", syscall.ECONNREFUSED},
		{"cancel during handshake", "", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			result := make(chan string, 1)
			go func() {
				c, err := listener.Accept()
				if err != nil {
					result <- err.Error()
					return
				}
				defer c.Close()
				line, _ := bufio.NewReader(c).ReadString('\n')
				result <- line
				if tc.reply == "" {
					cancel()
					io.Copy(io.Discard, c)
					return
				}
				io.WriteString(c, tc.reply)
			}()
			conn, err := DialGuestTCP(ctx, dir, 9222)
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, "connect 9222\n", <-result)
			if tc.want == nil {
				defer conn.Close()
				data, err := io.ReadAll(conn)
				require.NoError(t, err)
				require.Equal(t, "hello", string(data))
			}
		})
	}
}
