//go:build wireinject

package main

import (
	"context"
	"log/slog"

	"github.com/google/wire"
	"github.com/kernel/hypeman/cmd/api/api"
	"github.com/kernel/hypeman/cmd/api/config"
	"github.com/kernel/hypeman/lib/autostandby"
	"github.com/kernel/hypeman/lib/builders"
	"github.com/kernel/hypeman/lib/builds"
	"github.com/kernel/hypeman/lib/devices"
	"github.com/kernel/hypeman/lib/guestmemory"
	"github.com/kernel/hypeman/lib/imagepush"
	"github.com/kernel/hypeman/lib/images"
	"github.com/kernel/hypeman/lib/ingress"
	"github.com/kernel/hypeman/lib/instances"
	"github.com/kernel/hypeman/lib/network"
	"github.com/kernel/hypeman/lib/providers"
	"github.com/kernel/hypeman/lib/registry"
	"github.com/kernel/hypeman/lib/resources"
	"github.com/kernel/hypeman/lib/snapshottransfer"
	"github.com/kernel/hypeman/lib/system"
	"github.com/kernel/hypeman/lib/vm_metrics"
	"github.com/kernel/hypeman/lib/volumes"
)

// application struct to hold initialized components
type application struct {
	Ctx                    context.Context
	Logger                 *slog.Logger
	Config                 *config.Config
	ImageManager           images.Manager
	SystemManager          system.Manager
	NetworkManager         network.Manager
	DeviceManager          devices.Manager
	InstanceManager        instances.Manager
	VolumeManager          volumes.Manager
	BuilderManager         builders.Manager
	IngressManager         ingress.Manager
	BuildManager           builds.Manager
	SnapshotTransfer       snapshottransfer.Manager
	PushManager            imagepush.Manager
	ResourceManager        *resources.Manager
	GuestMemoryController  guestmemory.Controller
	AutoStandbyController  *autostandby.Controller
	HealthCheckController  *instances.HealthCheckController
	VGPUSentinelController *instances.VGPUSentinelController
	VMMetricsManager       *vm_metrics.Manager
	Registry               *registry.Registry
	ApiService             *api.ApiService
}

// initializeApp is the injector function
func initializeApp(cfg *config.Config) (*application, func(), error) {
	panic(wire.Build(
		providers.ProvideLogger,
		providers.ProvideContext,
		providers.ProvidePaths,
		providers.ProvideImageManager,
		providers.ProvideSystemManager,
		providers.ProvideNetworkManager,
		providers.ProvideDeviceManager,
		providers.ProvideInstanceManager,
		providers.ProvideVolumeManager,
		providers.ProvideBuilderManager,
		providers.ProvideIngressManager,
		providers.ProvideBuildManager,
		providers.ProvidePushManager,
		providers.ProvideSnapshotTransferManager,
		providers.ProvideResourceManager,
		providers.ProvideGuestMemoryController,
		providers.ProvideAutoStandbyController,
		providers.ProvideHealthCheckController,
		providers.ProvideVGPUSentinelController,
		providers.ProvideVMMetricsManager,
		providers.ProvideRegistry,
		api.New,
		wire.Struct(new(application), "*"),
	))
}
