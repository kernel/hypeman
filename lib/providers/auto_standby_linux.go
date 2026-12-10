//go:build linux

package providers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/kernel/hypeman/cmd/api/config"
	"github.com/kernel/hypeman/lib/autostandby"
	"github.com/kernel/hypeman/lib/guest"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/instances"
	"go.opentelemetry.io/otel"
)

type autoStandbyRuntimeManager interface {
	GetAutoStandbyRuntime(ctx context.Context, id string) (*autostandby.Runtime, error)
	SetAutoStandbyRuntime(ctx context.Context, id string, runtime *autostandby.Runtime) error
	SubscribeLifecycleEvents(consumer instances.LifecycleEventConsumer) (<-chan instances.LifecycleEvent, func())
}

type autoStandbyInstanceStore struct {
	manager        instances.Manager
	runtimeManager autoStandbyRuntimeManager
}

func (s autoStandbyInstanceStore) ListInstances(ctx context.Context) ([]autostandby.Instance, error) {
	insts, err := s.manager.ListInstances(ctx, nil)
	if err != nil {
		return nil, err
	}

	out := make([]autostandby.Instance, 0, len(insts))
	for _, inst := range insts {
		runtime, err := s.runtimeManager.GetAutoStandbyRuntime(ctx, inst.Id)
		if errors.Is(err, instances.ErrNotFound) {
			// Deleted between the list above and this read. It no longer
			// exists, so leave it out rather than failing the whole list.
			continue
		}
		if err != nil {
			// The runtime lives in metadata.json. An instance listed as Unknown
			// because that file is unreadable fails here too; the controller
			// never acts on a non-running instance, so carry it without a
			// runtime rather than failing the whole list.
			if inst.State != instances.StateUnknown {
				return nil, err
			}
			runtime = nil
		}

		out = append(out, autostandby.Instance{
			ID:             inst.Id,
			Name:           inst.Name,
			State:          string(inst.State),
			NetworkEnabled: inst.NetworkEnabled,
			IP:             inst.IP,
			HasVGPU:        inst.GPUProfile != "" || inst.GPUMdevUUID != "",
			AutoStandby:    inst.AutoStandby,
			Runtime:        runtime,
		})
	}
	return out, nil
}

func (s autoStandbyInstanceStore) StandbyInstance(ctx context.Context, id string) error {
	_, err := s.manager.StandbyInstance(ctx, id, instances.StandbyInstanceRequest{})
	if errors.Is(err, instances.ErrNotFound) {
		return fmt.Errorf("%w: %v", autostandby.ErrInstanceNotFound, err)
	}
	return err
}

func (s autoStandbyInstanceStore) SetRuntime(ctx context.Context, id string, runtime *autostandby.Runtime) error {
	return s.runtimeManager.SetAutoStandbyRuntime(ctx, id, runtime)
}

func (s autoStandbyInstanceStore) SubscribeInstanceEvents() (<-chan autostandby.InstanceEvent, func(), error) {
	src, unsub := s.runtimeManager.SubscribeLifecycleEvents(instances.LifecycleEventConsumerAutoStandby)
	dst := make(chan autostandby.InstanceEvent, 32)
	go func() {
		defer close(dst)
		for event := range src {
			inst := toAutoStandbyInstance(event.Instance)
			if inst != nil {
				runtime, err := s.runtimeManager.GetAutoStandbyRuntime(context.Background(), inst.ID)
				if err == nil {
					inst.Runtime = runtime
				}
			}
			dst <- autostandby.InstanceEvent{
				Action:     autostandby.InstanceEventAction(event.Action),
				InstanceID: event.InstanceID,
				Instance:   inst,
			}
		}
	}()
	return dst, unsub, nil
}

// autoStandbyGuestHold asks an instance's guest agent whether it holds the VM
// out of auto-standby.
type autoStandbyGuestHold struct {
	manager instances.Manager
}

func (g autoStandbyGuestHold) GuestHoldsStandby(ctx context.Context, id string) (bool, error) {
	inst, err := g.manager.GetInstance(ctx, id)
	if err != nil {
		return false, err
	}
	// An instance without the guest agent can never hold; asking would only
	// count misses and delay its standby.
	if !inst.GuestAgentEnabled() {
		return false, nil
	}
	// Built from the instance already fetched: each lookup also queries the
	// hypervisor, and the check has only a few seconds.
	dialer, err := hypervisor.NewVsockDialer(inst.HypervisorType, inst.VsockSocket, inst.VsockCID)
	if err != nil {
		return false, err
	}
	return guest.GetStandbyHold(ctx, dialer)
}

func toAutoStandbyInstance(inst *instances.Instance) *autostandby.Instance {
	if inst == nil {
		return nil
	}
	return &autostandby.Instance{
		ID:             inst.Id,
		Name:           inst.Name,
		State:          string(inst.State),
		NetworkEnabled: inst.NetworkEnabled,
		IP:             inst.IP,
		HasVGPU:        inst.GPUProfile != "" || inst.GPUMdevUUID != "",
		AutoStandby:    inst.AutoStandby,
	}
}

// ProvideAutoStandbyController provides the Linux auto-standby controller.
func ProvideAutoStandbyController(instanceManager instances.Manager, cfg *config.Config, log *slog.Logger) *autostandby.Controller {
	if instanceManager == nil || log == nil {
		return nil
	}

	runtimeManager, ok := instanceManager.(autoStandbyRuntimeManager)
	if !ok {
		return nil
	}

	return autostandby.NewController(
		autoStandbyInstanceStore{manager: instanceManager, runtimeManager: runtimeManager},
		autostandby.NewConntrackSource(),
		autostandby.ControllerOptions{
			Log:                   log.With("controller", "auto_standby"),
			Meter:                 otel.GetMeterProvider().Meter("hypeman/autostandby"),
			Tracer:                otel.GetTracerProvider().Tracer("hypeman/autostandby"),
			MaxConcurrentStandbys: cfg.AutoStandby.MaxConcurrent,
			MaxHold:               cfg.AutoStandby.MaxHoldDuration,
			GuestHold:             autoStandbyGuestHold{manager: instanceManager},
		},
	)
}
