package computeprovider

import "go.temporal.io/auto-scaled-workers/wci/workflow/iface"

// sessionCapableProviders lists the compute provider types that understand sessions, so a
// session WCI can keep a parent scaling group that uses them. Other providers, including
// other invoke-strategy providers such as Lambda, are dropped from a session WCI's spec.
//
// test-invoke is listed so tests can run session WCIs. It is registered in every build, and
// real deployments gate it (like any provider) with workercontroller.compute_providers.enabled.
var sessionCapableProviders = map[iface.ComputeProviderType]struct{}{
	iface.ComputeProviderTypeAWSAgentCore: {},
	iface.ComputeProviderTypeTestInvoke:   {},
}

// SupportsSessions reports whether a session WCI can use the given compute provider type.
func SupportsSessions(providerType iface.ComputeProviderType) bool {
	_, ok := sessionCapableProviders[providerType]
	return ok
}
