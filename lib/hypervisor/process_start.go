package hypervisor

import (
	"context"
	"os/exec"
)

type vmmProcessStartKey struct{}

// WithVMMProcessStart lets a fork publish its child's identity before the
// backend waits for its control socket or starts reaping the child.
func WithVMMProcessStart(ctx context.Context, start func(*exec.Cmd) error) context.Context {
	return context.WithValue(ctx, vmmProcessStartKey{}, start)
}

// StartVMMProcess starts the hypervisor itself (not a version probe or helper).
func StartVMMProcess(ctx context.Context, cmd *exec.Cmd) error {
	if start, ok := ctx.Value(vmmProcessStartKey{}).(func(*exec.Cmd) error); ok {
		return start(cmd)
	}
	return cmd.Start()
}
