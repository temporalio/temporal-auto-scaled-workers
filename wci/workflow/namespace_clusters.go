package workflow

import (
	"slices"

	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	sdklog "go.temporal.io/sdk/log"
	"go.temporal.io/server/common/namespace"
)

// clusterTagValues maps the given cells to the distinct values they carry for tag. A partial map
// returns nil: without the full set there is no way to tell a cell the feature should act on from
// a cell that is simply missing the tag. An unset tag name means the deployment does not label its
// cells that way, which disables the feature the same way.
func (a *Activities) clusterTagValues(clusters []string, tag string) []string {
	if a.clusterMetadata == nil || tag == "" {
		return nil
	}
	allInfo := a.clusterMetadata.GetAllClusterInfo()

	values := make([]string, 0, len(clusters))
	for _, c := range clusters {
		value := allInfo[c].Tags[tag]
		if value == "" {
			return nil
		}
		if !slices.Contains(values, value) {
			values = append(values, value)
		}
	}
	return values
}

// clusterRegionIds maps the given cells to the regionIds they run in.
func (a *Activities) clusterRegionIds(clusters []string) []string {
	if a.staticConfig == nil {
		return nil
	}
	return a.clusterTagValues(clusters, a.staticConfig.ClusterRegionIDTag)
}

// clusterClouds maps the given cells to the clouds they run in.
func (a *Activities) clusterClouds(clusters []string) []string {
	if a.staticConfig == nil {
		return nil
	}
	return a.clusterTagValues(clusters, a.staticConfig.ClusterCloudTag)
}

// currentNamespace re-reads the namespace: the one captured when this worker started does not
// follow replica changes, and only gets refetched on a worker restart.
func (a *Activities) currentNamespace() *namespace.Namespace {
	if a.namespace == nil || a.nsRegistry == nil {
		return a.namespace
	}
	ns, err := a.nsRegistry.GetNamespaceByID(a.namespace.ID())
	if err != nil {
		return a.namespace
	}
	return ns
}

// isProviderEnabledAcrossNamespaceClusters reports whether the provider can run on every cloud the namespace replicates to.
// The clouds and the cloud tag name come from StaticConfig, so leaving either unset skips this validation before any
// namespace or cluster lookup. It is also skipped when we do not have the cloud information available for all of the
// clusters (a.clusterClouds returns nil).
func (a *Activities) isProviderEnabledAcrossNamespaceClusters(logger sdklog.Logger, providerType iface.ComputeProviderType) bool {
	if a.staticConfig == nil || a.staticConfig.ClusterCloudTag == "" {
		return true
	}
	enabledClouds, validationEnabled := a.staticConfig.EnabledCloudsPerComputeProvider[providerType]
	if !validationEnabled {
		return true
	}

	ns := a.currentNamespace()
	if ns == nil {
		// Without the namespace there is no way to tell, so reject rather than let an unsupported
		// config through.
		logger.Warn("Rejecting the compute provider, the namespace is not readable", "compute_provider_type", providerType)
		return false
	}
	clusters := ns.ClusterNames(namespace.EmptyBusinessID)
	nsClouds := a.clusterClouds(clusters)
	if len(nsClouds) == 0 {
		logger.Warn("Skipping the cross-cloud compute provider check, not every cluster of the namespace has a cloud tag", "clusters", clusters, "compute_provider_type", providerType)
		return true
	}
	for _, cloud := range nsClouds {
		if !slices.Contains(enabledClouds, cloud) {
			return false
		}
	}
	return true
}
