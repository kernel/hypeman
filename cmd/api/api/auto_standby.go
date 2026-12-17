package api

import (
	"fmt"

	"github.com/kernel/hypeman/lib/autostandby"
	"github.com/kernel/hypeman/lib/oapi"
	"github.com/samber/lo"
)

func toDomainAutoStandbyPolicy(policy *oapi.AutoStandbyPolicy) (*autostandby.Policy, error) {
	update, err := toDomainAutoStandbyUpdate(policy)
	if update == nil || err != nil {
		return nil, err
	}
	return update.Apply(nil), nil
}

func toDomainAutoStandbyUpdate(policy *oapi.AutoStandbyPolicy) (*autostandby.PolicyUpdate, error) {
	if policy == nil {
		return nil, nil
	}

	out := &autostandby.PolicyUpdate{
		Enabled:           policy.Enabled,
		IdleTimeout:       policy.IdleTimeout,
		IgnoreSourceCIDRs: policy.IgnoreSourceCidrs,
	}
	if policy.IgnoreDestinationPorts != nil {
		ports := make([]uint16, 0, len(*policy.IgnoreDestinationPorts))
		for _, port := range *policy.IgnoreDestinationPorts {
			if port < 1 || port > 65535 {
				return nil, fmt.Errorf("auto_standby.ignore_destination_ports must be between 1 and 65535")
			}
			ports = append(ports, uint16(port))
		}
		out.IgnoreDestinationPorts = &ports
	}

	return out, nil
}

func toOAPIAutoStandbyPolicy(policy *autostandby.Policy) *oapi.AutoStandbyPolicy {
	if policy == nil {
		return nil
	}

	out := &oapi.AutoStandbyPolicy{
		Enabled: lo.ToPtr(policy.Enabled),
	}
	if policy.IdleTimeout != "" {
		out.IdleTimeout = lo.ToPtr(policy.IdleTimeout)
	}
	if len(policy.IgnoreSourceCIDRs) > 0 {
		out.IgnoreSourceCidrs = lo.ToPtr(append([]string(nil), policy.IgnoreSourceCIDRs...))
	}
	if len(policy.IgnoreDestinationPorts) > 0 {
		ports := make([]int, 0, len(policy.IgnoreDestinationPorts))
		for _, port := range policy.IgnoreDestinationPorts {
			ports = append(ports, int(port))
		}
		out.IgnoreDestinationPorts = &ports
	}

	return out
}
