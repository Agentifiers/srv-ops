package provider

import (
	"testing"

	commonParams "github.com/cloudbase/garm-provider-common/params"
)

func TestMapStatus(t *testing.T) {
	tests := map[string]commonParams.InstanceStatus{
		"ready":            commonParams.InstanceRunning,
		"stopped":          commonParams.InstanceStopped,
		"stopping":         commonParams.InstanceStopped,
		"failed":           commonParams.InstanceError,
		"provisioning":     commonParams.InstanceStatusUnknown,
		"awaiting-tailnet": commonParams.InstanceStatusUnknown,
		"deleting":         commonParams.InstanceStatusUnknown,
		"something-new":    commonParams.InstanceStatusUnknown,
	}
	for state, want := range tests {
		if got := MapStatus(state); got != want {
			t.Errorf("MapStatus(%q) = %q, want %q", state, got, want)
		}
		// GARM v0.2.1 ValidateResult only accepts these four.
		switch MapStatus(state) {
		case commonParams.InstanceRunning, commonParams.InstanceStopped,
			commonParams.InstanceError, commonParams.InstanceStatusUnknown:
		default:
			t.Errorf("MapStatus(%q) is not a status GARM accepts from providers", state)
		}
	}
}
