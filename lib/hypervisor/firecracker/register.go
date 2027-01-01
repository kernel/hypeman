//go:build linux || (darwin && arm64)

package firecracker

import "github.com/kernel/hypeman/lib/hypervisor"

func init() {
	hypervisor.RegisterRuntime(hypervisor.TypeFirecracker, hypervisor.RuntimeRegistration{
		Capabilities: capabilities,
		LaunchCheck:  checkLaunchPrerequisites,
	})
}
