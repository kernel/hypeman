package snapshottransfer

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kernel/hypeman/lib/instances"
	"github.com/kernel/hypeman/lib/paths"
)

func TestStandbyMoveRetainsSourceWithoutDestinationStandby(t *testing.T) {
	for _, response := range []string{
		`{"id":"instance-1","state":"Running"}`,
		`{"id":"other-instance","state":"Standby"}`,
	} {
		t.Run(response, func(t *testing.T) {
			destination := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, response)
			}))
			defer destination.Close()
			source := &standbyMoveSource{}
			mgr := NewManager(paths.New(t.TempDir()), 1, source).(*manager)
			mgr.httpClient = destination.Client()
			err := mgr.finishTransfer(context.Background(), &TransferRecord{
				MoveInstanceID:       "instance-1",
				DestinationURL:       destination.URL,
				DestinationSessionID: "session-1",
			})
			if err == nil || source.committed {
				t.Fatalf("expected a failed move with source intact: committed=%t, err=%v", source.committed, err)
			}
		})
	}
}

type standbyMoveSource struct {
	instances.StandbyMover
	committed bool
}

func (s *standbyMoveSource) CommitStandbyMove(context.Context, string, string) error {
	s.committed = true
	return nil
}

func (s *standbyMoveSource) DeleteSnapshot(context.Context, string) error {
	return nil
}
