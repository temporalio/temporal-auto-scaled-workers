package workflow

import "slices"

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
