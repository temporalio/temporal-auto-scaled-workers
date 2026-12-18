package workflow

import (
	"context"
	"fmt"
	"slices"

	deploymentpb "go.temporal.io/api/deployment/v1"
	enumspb "go.temporal.io/api/enums/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workflowservice "go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	scalingalgorithm "go.temporal.io/auto-scaled-workers/wci/workflow/scaling_algorithm"
	"go.temporal.io/sdk/activity"
)

func (a *Activities) pullScalingMetricsSnapshot(ctx context.Context, namespaceName string, deploymentName string, deploymentBuildID string) (*scalingalgorithm.ScalingMetricsSnapshot, error) {
	logger := activity.GetLogger(ctx)

	deploymentVersionDetails, err := a.workflowserviceClient.DescribeWorkerDeploymentVersion(ctx, &workflowservice.DescribeWorkerDeploymentVersionRequest{
		Namespace: namespaceName,
		DeploymentVersion: &deploymentpb.WorkerDeploymentVersion{
			DeploymentName: deploymentName,
			BuildId:        deploymentBuildID,
		},
		ReportTaskQueueStats: true,
	})
	if err != nil {
		return nil, err
	}
	if deploymentVersionDetails == nil {
		return nil, fmt.Errorf("did not receive details in the describe response")
	}

	metricsSnapshot := newScalingMetricsSnapshot()
	taskQueueCount := 0
	const taskQueueSampleMax = 3
	taskQueueSample := []string{}
	for _, versionedTaskQueue := range deploymentVersionDetails.VersionTaskQueues {
		if versionedTaskQueue == nil || versionedTaskQueue.Stats == nil {
			continue
		}

		if versionedTaskQueue.Type == enumspb.TASK_QUEUE_TYPE_UNSPECIFIED {
			logger.Warn("Unspecified task queue type for scaling metrics snapshot", "namespace", namespaceName, "task_queue", versionedTaskQueue.Name)
		}
		addTaskQueueStats(&metricsSnapshot, versionedTaskQueue.Type, versionedTaskQueue.Stats)

		taskQueueCount++
		// Unclear what we should rank task queues by here, so just use array order
		if len(taskQueueSample) < taskQueueSampleMax {
			// Task queue names are user-specified identifiers, but are validated by the server to be valid UTF-8
			// and limited to a reasonable length (default 1000 bytes), so are safe to log verbatim.
			taskQueueSample = append(taskQueueSample, "["+versionedTaskQueue.Type.String()+"]"+versionedTaskQueue.Name)
		}
	}

	logger.Info("Pulled scaling metrics snapshot",
		"workflow_count", metricsSnapshot.Workflow.LastBacklogCount,
		"activity_count", metricsSnapshot.Activity.LastBacklogCount,
		"nexus_count", metricsSnapshot.Nexus.LastBacklogCount,
		"task_queue_count", taskQueueCount,
		"task_queue_sample", taskQueueSample,
	)

	return &metricsSnapshot, nil
}

// pullSessionScalingMetricsSnapshot builds the snapshot for a session WCI from the session's
// sticky queue: one legacy DescribeTaskQueue (ReportStats, Kind=STICKY) call per task type.
// The server only reports stats for a sticky queue bound to a single-session worker and
// answers InvalidArgument otherwise.
func (a *Activities) pullSessionScalingMetricsSnapshot(ctx context.Context, namespaceName, sessionQueue, normalQueue string, taskTypes []enumspb.TaskQueueType) (*scalingalgorithm.ScalingMetricsSnapshot, error) {
	logger := activity.GetLogger(ctx)

	metricsSnapshot := newScalingMetricsSnapshot()
	for _, taskType := range taskTypes {
		resp, err := a.workflowserviceClient.DescribeTaskQueue(ctx, &workflowservice.DescribeTaskQueueRequest{
			Namespace: namespaceName,
			TaskQueue: &taskqueuepb.TaskQueue{
				Name:       sessionQueue,
				Kind:       enumspb.TASK_QUEUE_KIND_STICKY,
				NormalName: normalQueue,
			},
			TaskQueueType: taskType,
			ReportStats:   true,
		})
		if err != nil {
			return nil, err
		}
		addTaskQueueStats(&metricsSnapshot, taskType, resp.GetStats())
	}

	logger.Info("Pulled session scaling metrics snapshot",
		"workflow_count", metricsSnapshot.Workflow.LastBacklogCount,
		"activity_count", metricsSnapshot.Activity.LastBacklogCount,
		"session_queue", sessionQueue,
		"task_types", taskTypes,
	)

	return &metricsSnapshot, nil
}

// sessionPollTaskTypes returns the sticky queue types a session WCI describes: workflow and
// activity, limited to the task types its scaling groups serve in this region.
func sessionPollTaskTypes(spec *iface.WorkerControllerInstanceSpec, regionID string) []enumspb.TaskQueueType {
	var types []enumspb.TaskQueueType
	for _, taskType := range []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_WORKFLOW, enumspb.TASK_QUEUE_TYPE_ACTIVITY} {
		for key := range spec.ScalingGroupSpecs {
			if slices.Contains(spec.EffectiveTaskTypesForGroup(key, regionID), taskType) {
				types = append(types, taskType)
				break
			}
		}
	}
	return types
}

func newScalingMetricsSnapshot() scalingalgorithm.ScalingMetricsSnapshot {
	return scalingalgorithm.ScalingMetricsSnapshot{
		Workflow: &iface.QueueTypeScalingMetrics{},
		Activity: &iface.QueueTypeScalingMetrics{},
		Nexus:    &iface.QueueTypeScalingMetrics{},
	}
}

// addTaskQueueStats adds one task queue's stats to the snapshot entry for its type.
func addTaskQueueStats(metricsSnapshot *scalingalgorithm.ScalingMetricsSnapshot, taskType enumspb.TaskQueueType, stats *taskqueuepb.TaskQueueStats) {
	if stats == nil {
		return
	}
	var dst *iface.QueueTypeScalingMetrics
	switch taskType {
	case enumspb.TASK_QUEUE_TYPE_WORKFLOW:
		dst = metricsSnapshot.Workflow
	case enumspb.TASK_QUEUE_TYPE_ACTIVITY:
		dst = metricsSnapshot.Activity
	case enumspb.TASK_QUEUE_TYPE_NEXUS:
		dst = metricsSnapshot.Nexus
	case enumspb.TASK_QUEUE_TYPE_UNSPECIFIED:
		// using unspecified instead of default to ensure (future) unhandled values are caught by linter.
		return
	}
	dst.LastBacklogCount += stats.ApproximateBacklogCount
	dst.LastArrivalRate += stats.TasksAddRate
	dst.LastProcessingRate += stats.TasksDispatchRate
	dst.LastBacklogAge = max(dst.LastBacklogAge, stats.GetApproximateBacklogAge().AsDuration())
}

func filterScalingMetricsSnapshotByTaskTypes(metricsSnapshot *scalingalgorithm.ScalingMetricsSnapshot, taskTypes []enumspb.TaskQueueType) *scalingalgorithm.ScalingMetricsSnapshot {
	if metricsSnapshot == nil {
		return nil
	}

	cloneStats := func(src *iface.QueueTypeScalingMetrics) *iface.QueueTypeScalingMetrics {
		if src == nil {
			return nil
		}
		clone := *src
		return &clone
	}

	filtered := scalingalgorithm.ScalingMetricsSnapshot{}
	if slices.Contains(taskTypes, enumspb.TASK_QUEUE_TYPE_WORKFLOW) {
		filtered.Workflow = cloneStats(metricsSnapshot.Workflow)
	}
	if slices.Contains(taskTypes, enumspb.TASK_QUEUE_TYPE_ACTIVITY) {
		filtered.Activity = cloneStats(metricsSnapshot.Activity)
	}
	if slices.Contains(taskTypes, enumspb.TASK_QUEUE_TYPE_NEXUS) {
		filtered.Nexus = cloneStats(metricsSnapshot.Nexus)
	}
	return &filtered
}
