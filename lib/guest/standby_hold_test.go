package guest

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// keyedBufconnDialer gives each test its own pooled connection.
type keyedBufconnDialer struct {
	key      string
	listener *bufconn.Listener
}

func (d keyedBufconnDialer) Key() string { return d.key }
func (d keyedBufconnDialer) DialVsock(ctx context.Context, _ int) (net.Conn, error) {
	return d.listener.DialContext(ctx)
}

type holdAgent struct {
	UnimplementedGuestServiceServer
	holding bool
}

func (a holdAgent) GetStandbyHold(context.Context, *GetStandbyHoldRequest) (*GetStandbyHoldResponse, error) {
	return &GetStandbyHoldResponse{Holding: a.holding, Count: 1}, nil
}

func serveKeyedAgent(t *testing.T, agent GuestServiceServer) keyedBufconnDialer {
	t.Helper()
	listener := bufconn.Listen(1 << 16)
	server := grpc.NewServer()
	RegisterGuestServiceServer(server, agent)
	go server.Serve(listener)
	dialer := keyedBufconnDialer{key: "standby-hold-" + t.Name(), listener: listener}
	t.Cleanup(func() {
		CloseConn(dialer.Key())
		server.Stop()
	})
	return dialer
}

func TestGetStandbyHold(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	holding, err := GetStandbyHold(ctx, serveKeyedAgent(t, holdAgent{holding: true}))
	require.NoError(t, err)
	require.True(t, holding)
}

func TestGetStandbyHoldOldAgentIsUnimplemented(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := GetStandbyHold(ctx, serveKeyedAgent(t, &UnimplementedGuestServiceServer{}))
	require.Error(t, err)
	require.Equal(t, codes.Unimplemented, status.Code(err), "the code survives wrapping so callers can treat it as no hold")
}
