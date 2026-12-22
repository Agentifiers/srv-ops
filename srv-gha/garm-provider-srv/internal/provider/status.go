package provider

import (
	commonParams "github.com/cloudbase/garm-provider-common/params"

	"github.com/Agentifiers/srv-ops/pkg/srv"
)

// MapStatus converts an srv state to a GARM provider status. GARM v0.2.1
// rejects (ValidateResult) anything but running, stopped, error and unknown
// from a provider, so transitional states map to unknown.
func MapStatus(state string) commonParams.InstanceStatus {
	switch state {
	case srv.StateReady:
		return commonParams.InstanceRunning
	case srv.StateStopped, srv.StateStopping:
		return commonParams.InstanceStopped
	case srv.StateFailed:
		return commonParams.InstanceError
	default:
		// provisioning, awaiting-tailnet, deleting, or anything newer.
		return commonParams.InstanceStatusUnknown
	}
}
