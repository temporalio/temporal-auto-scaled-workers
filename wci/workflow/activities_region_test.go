package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	enumspb "go.temporal.io/api/enums/v1"
	workflowservice "go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/auto-scaled-workers/wci/client"
	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	scalingalgorithm "go.temporal.io/auto-scaled-workers/wci/workflow/scaling_algorithm"
	sdklog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	sdkworkflow "go.temporal.io/sdk/workflow"
	persistencespb "go.temporal.io/server/api/persistence/v1"
	"go.temporal.io/server/common/cluster"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/namespace"
	"go.temporal.io/server/common/sdk"
)

const (
	testRegionEast = "aws-us-east-1"
	testRegionWest = "aws-us-west-2"
	testRegionGCP  = "gcp-us-central1"
)

var (
	east = []string{testRegionEast}
	west = []string{testRegionWest}

	testValidationTime = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
)

func runHandleTaskAddSignal(t *testing.T, regionID string, req HandleTaskAddSignalActivityRequest) (*deferredScalingDecisionTestAlgorithm, HandleTaskAddSignalActivityResponse) {
	t.Helper()
	algo := &deferredScalingDecisionTestAlgorithm{}
	currentDeferredScalingDecisionTestAlgorithm = algo
	t.Cleanup(func() {
		currentDeferredScalingDecisionTestAlgorithm = nil
	})

	activities := NewActivities(nil, nil, nil, &client.StaticConfig{RegionID: regionID}, nil, nil, nil)
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	env.RegisterActivity(activities.HandleTaskAddSignal)
	encodedResp, err := env.ExecuteActivity(activities.HandleTaskAddSignal, req)
	require.NoError(t, err)

	var resp HandleTaskAddSignalActivityResponse
	require.NoError(t, encodedResp.Get(&resp))
	return algo, resp
}

func runInvokeWorkersToRegisterTaskQueuesInRegion(t *testing.T, fake *fakeWorkflowServiceClient, spec iface.WorkerControllerInstanceSpec, scalingStatus map[string]iface.ScalingAlgorithmStatus, regionID string) *InvokeWorkersToRegisterTaskQueuesResponse {
	t.Helper()
	ns := namespace.NewLocalNamespaceForTest(&persistencespb.NamespaceInfo{Name: "test-namespace"}, nil, "active")
	activities := NewActivities(ns, NewTestDynamicConfigCollection(), fake, &client.StaticConfig{RegionID: regionID}, nil, nil, nil)

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	env.RegisterActivity(activities.InvokeWorkersToRegisterTaskQueues)
	encoded, err := env.ExecuteActivity(activities.InvokeWorkersToRegisterTaskQueues, &InvokeWorkersToRegisterTaskQueuesRequest{
		RequestContext: RequestContext{
			NamespaceName:     "test-namespace",
			DeploymentName:    "test-deployment",
			DeploymentBuildID: "test-build",
		},
		WorkerControllerInstanceSpec: spec,
		ScalingStatus:                scalingStatus,
	})
	require.NoError(t, err)
	var resp InvokeWorkersToRegisterTaskQueuesResponse
	require.NoError(t, encoded.Get(&resp))
	return &resp
}

func TestHandleTaskAddSignalSelectsGroupForRegion(t *testing.T) {
	scalingConfigPayload, err := sdk.PreferProtoDataConverter.ToPayload(iface.ScalingAlgorithmConfig{})
	require.NoError(t, err)

	eastGroup := newTestScalingGroupSpec(enumspb.TASK_QUEUE_TYPE_WORKFLOW, scalingConfigPayload, nil)
	eastGroup.RegionIds = east
	spec := &iface.WorkerControllerInstanceSpec{ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{
		"default": newTestScalingGroupSpec(enumspb.TASK_QUEUE_TYPE_WORKFLOW, scalingConfigPayload, nil),
		"east":    eastGroup,
	}}

	tests := []struct {
		region    string
		wantGroup string
	}{
		{testRegionEast, "east"},
		{testRegionWest, "default"},
		{"", "default"},
	}
	for _, tc := range tests {
		t.Run("region="+tc.region, func(t *testing.T) {
			algo, resp := runHandleTaskAddSignal(t, tc.region, HandleTaskAddSignalActivityRequest{
				Request: newTestSignalTaskAddEvent(),
				Spec:    spec,
			})
			assert.Equal(t, 1, algo.processCalls)
			require.Len(t, resp.Actions, 1)
			assert.Equal(t, tc.wantGroup, resp.Actions[0].ScalingGroupKey)
			assert.Contains(t, resp.UpdatedScalingStatus, tc.wantGroup)
		})
	}
}

func TestInvokeWorkersToRegisterTaskQueues_SkipsGroupsOutsideRegion(t *testing.T) {
	fake := &fakeWorkflowServiceClient{describeFn: func(*workflowservice.DescribeWorkerDeploymentVersionRequest) (*workflowservice.DescribeWorkerDeploymentVersionResponse, error) {
		return describeResponseWithTypes(), nil // nothing registered
	}}
	group := func(regionIDs []string, taskType enumspb.TaskQueueType, initialCount int64) iface.ScalingGroupSpec {
		g := rateBasedWorkerSetGroup(t, taskType, initialCount)
		g.RegionIds = regionIDs
		return g
	}
	spec := iface.WorkerControllerInstanceSpec{ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{
		"east-workflows":  group(east, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 2),
		"east-activities": group(east, enumspb.TASK_QUEUE_TYPE_ACTIVITY, 2),
		"west-workflows":  group(west, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 3),
	}}
	scalingStatus := map[string]iface.ScalingAlgorithmStatus{
		"east-workflows": {stateWorkerCountKey: int64(4)},
	}

	t.Run("worker controller in another region", func(t *testing.T) {
		resp := runInvokeWorkersToRegisterTaskQueuesInRegion(t, fake, spec, scalingStatus, testRegionWest)
		assert.Equal(t, int64(3), resp.UpdatedScalingStatus["west-workflows"].GetInt64Field(stateWorkerCountKey, -1))
		assert.NotContains(t, resp.UpdatedScalingStatus, "east-activities", "a group scoped to another region must not be resized")
		assert.Equal(t, int64(4), resp.UpdatedScalingStatus["east-workflows"].GetInt64Field(stateWorkerCountKey, -1), "its status must be carried forward")
	})

	t.Run("worker controller without regionId", func(t *testing.T) {
		resp := runInvokeWorkersToRegisterTaskQueuesInRegion(t, fake, spec, scalingStatus, "")
		assert.NotContains(t, resp.UpdatedScalingStatus, "west-workflows")
		assert.NotContains(t, resp.UpdatedScalingStatus, "east-activities")
		assert.Equal(t, int64(4), resp.UpdatedScalingStatus["east-workflows"].GetInt64Field(stateWorkerCountKey, -1))
	})
}

// Task queues belong to the version and task type, so a group whose task types are all served by region-scoped
// groups here has nothing to register; the region-scoped groups register those queues themselves.
func TestInvokeWorkersToRegisterTaskQueues_SkipsGroupsShadowedByRegionScopedGroups(t *testing.T) {
	fake := &fakeWorkflowServiceClient{describeFn: func(*workflowservice.DescribeWorkerDeploymentVersionRequest) (*workflowservice.DescribeWorkerDeploymentVersionResponse, error) {
		return describeResponseWithTypes(), nil // nothing registered
	}}
	group := func(regionIDs []string, taskTypes ...enumspb.TaskQueueType) iface.ScalingGroupSpec {
		g := rateBasedWorkerSetGroup(t, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 2)
		g.TaskTypes = taskTypes
		g.RegionIds = regionIDs
		return g
	}
	spec := iface.WorkerControllerInstanceSpec{ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{
		"workflows":            group(nil, enumspb.TASK_QUEUE_TYPE_WORKFLOW),
		"activities-and-nexus": group(nil, enumspb.TASK_QUEUE_TYPE_ACTIVITY, enumspb.TASK_QUEUE_TYPE_NEXUS),
		"east-workflows":       group(east, enumspb.TASK_QUEUE_TYPE_WORKFLOW),
		"east-activities":      group(east, enumspb.TASK_QUEUE_TYPE_ACTIVITY),
	}}

	t.Run("worker controller regionId with overrides", func(t *testing.T) {
		resp := runInvokeWorkersToRegisterTaskQueuesInRegion(t, fake, spec, nil, testRegionEast)
		assert.NotContains(t, resp.UpdatedScalingStatus, "workflows", "a group whose task types are all served by region-scoped groups must not be invoked")
		assert.Contains(t, resp.UpdatedScalingStatus, "activities-and-nexus", "a group still serving nexus here must register it")
		assert.Contains(t, resp.UpdatedScalingStatus, "east-workflows")
		assert.Contains(t, resp.UpdatedScalingStatus, "east-activities")
	})

	t.Run("worker controller regionId without overrides", func(t *testing.T) {
		resp := runInvokeWorkersToRegisterTaskQueuesInRegion(t, fake, spec, nil, testRegionWest)
		assert.Contains(t, resp.UpdatedScalingStatus, "workflows")
		assert.Contains(t, resp.UpdatedScalingStatus, "activities-and-nexus")
	})

	t.Run("catch-all shadowed by a region catch-all", func(t *testing.T) {
		catchAllSpec := iface.WorkerControllerInstanceSpec{ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{
			"rest":      group(nil),
			"east-rest": group(east),
		}}
		resp := runInvokeWorkersToRegisterTaskQueuesInRegion(t, fake, catchAllSpec, nil, testRegionEast)
		assert.NotContains(t, resp.UpdatedScalingStatus, "rest")
		assert.Contains(t, resp.UpdatedScalingStatus, "east-rest")
	})
}

// The registered check must use the worker controller's regionId, or a region-scoped group would be re-bootstrapped on every update.
func TestInvokeWorkersToRegisterTaskQueues_SkipsRegisteredGroupInItsRegion(t *testing.T) {
	fake := &fakeWorkflowServiceClient{describeFn: func(*workflowservice.DescribeWorkerDeploymentVersionRequest) (*workflowservice.DescribeWorkerDeploymentVersionResponse, error) {
		return describeResponseWithTypes(enumspb.TASK_QUEUE_TYPE_WORKFLOW), nil
	}}
	eastGroup := rateBasedWorkerSetGroup(t, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 5)
	eastGroup.RegionIds = east
	spec := iface.WorkerControllerInstanceSpec{ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{"east": eastGroup}}

	resp := runInvokeWorkersToRegisterTaskQueuesInRegion(t, fake, spec, nil, testRegionEast)

	assert.Empty(t, resp.UpdatedScalingStatus, "a registered group in its own region must be skipped: no resize, no writeback")
}

func TestHandleTaskAddSignalNoMatchingGroup(t *testing.T) {
	scalingConfigPayload, err := sdk.PreferProtoDataConverter.ToPayload(iface.ScalingAlgorithmConfig{})
	require.NoError(t, err)

	eastGroup := newTestScalingGroupSpec(enumspb.TASK_QUEUE_TYPE_WORKFLOW, scalingConfigPayload, nil)
	eastGroup.RegionIds = east
	priorStatus := map[string]iface.ScalingAlgorithmStatus{"east": {"phase": "prior"}}

	for _, region := range []string{testRegionWest, ""} {
		t.Run("region="+region, func(t *testing.T) {
			algo, resp := runHandleTaskAddSignal(t, region, HandleTaskAddSignalActivityRequest{
				Request:       newTestSignalTaskAddEvent(),
				Spec:          &iface.WorkerControllerInstanceSpec{ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{"east": eastGroup}},
				ScalingStatus: priorStatus,
			})
			assert.Equal(t, 0, algo.processCalls)
			assert.Empty(t, resp.Actions)
			assert.Equal(t, priorStatus, resp.UpdatedScalingStatus)
		})
	}
}

func TestHandleTaskAddSignalCatchAllIgnoresUnspecifiedTaskType(t *testing.T) {
	scalingConfigPayload, err := sdk.PreferProtoDataConverter.ToPayload(iface.ScalingAlgorithmConfig{})
	require.NoError(t, err)

	catchAll := newTestScalingGroupSpec(enumspb.TASK_QUEUE_TYPE_WORKFLOW, scalingConfigPayload, nil)
	catchAll.TaskTypes = nil
	event := newTestSignalTaskAddEvent()
	event.TaskQueueType = enumspb.TASK_QUEUE_TYPE_UNSPECIFIED

	algo, resp := runHandleTaskAddSignal(t, "", HandleTaskAddSignalActivityRequest{
		Request: event,
		Spec:    &iface.WorkerControllerInstanceSpec{ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{"rest": catchAll}},
	})
	assert.Equal(t, 0, algo.processCalls)
	assert.Empty(t, resp.Actions)
}

// The east group claims workflows only in east, so the catch-all's task types depend on the worker controller's regionId.
func newRegionDependentCatchAllSpec(t *testing.T) *iface.WorkerControllerInstanceSpec {
	t.Helper()
	scalingConfigPayload, err := sdk.PreferProtoDataConverter.ToPayload(iface.ScalingAlgorithmConfig{})
	require.NoError(t, err)

	rest := newTestScalingGroupSpec(enumspb.TASK_QUEUE_TYPE_WORKFLOW, scalingConfigPayload, nil)
	rest.TaskTypes = nil
	eastWorkflows := newTestScalingGroupSpec(enumspb.TASK_QUEUE_TYPE_WORKFLOW, scalingConfigPayload, nil)
	eastWorkflows.RegionIds = east
	return &iface.WorkerControllerInstanceSpec{ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{
		"rest":           rest,
		"east-workflows": eastWorkflows,
	}}
}

func TestHandleTaskAddSignalResolvesEffectiveTaskTypesForRegion(t *testing.T) {
	spec := newRegionDependentCatchAllSpec(t)

	tests := []struct {
		region    string
		taskType  enumspb.TaskQueueType
		wantGroup string
		wantTypes []enumspb.TaskQueueType
	}{
		{testRegionEast, enumspb.TASK_QUEUE_TYPE_WORKFLOW, "east-workflows", []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_WORKFLOW}},
		{testRegionEast, enumspb.TASK_QUEUE_TYPE_ACTIVITY, "rest", []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_ACTIVITY, enumspb.TASK_QUEUE_TYPE_NEXUS}},
		{testRegionWest, enumspb.TASK_QUEUE_TYPE_ACTIVITY, "rest", []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_ACTIVITY, enumspb.TASK_QUEUE_TYPE_NEXUS, enumspb.TASK_QUEUE_TYPE_WORKFLOW}},
	}
	for _, tc := range tests {
		t.Run(tc.region+"/"+tc.taskType.String(), func(t *testing.T) {
			event := newTestSignalTaskAddEvent()
			event.TaskQueueType = tc.taskType

			_, resp := runHandleTaskAddSignal(t, tc.region, HandleTaskAddSignalActivityRequest{Request: event, Spec: spec})
			require.Len(t, resp.Actions, 1)
			assert.Equal(t, tc.wantGroup, resp.Actions[0].ScalingGroupKey)
			assert.ElementsMatch(t, tc.wantTypes, resp.Actions[0].EffectiveTaskTypes)
		})
	}
}

func TestHandleNoSyncMatchSignalForwardsEffectiveTaskTypesToDeferredDecision(t *testing.T) {
	algo := &deferredScalingDecisionTestAlgorithm{}
	currentDeferredScalingDecisionTestAlgorithm = algo
	t.Cleanup(func() {
		currentDeferredScalingDecisionTestAlgorithm = nil
	})

	activities := NewActivities(nil, nil, nil, &client.StaticConfig{RegionID: testRegionEast}, nil, nil, nil)
	event := newTestSignalTaskAddEvent()
	event.TaskQueueType = enumspb.TASK_QUEUE_TYPE_ACTIVITY
	args := &iface.WorkerControllerInstanceWorkflowArgs{
		NamespaceName:  "test-namespace",
		DeploymentName: "test-deployment",
		BuildId:        "test-build",
		State: &iface.WorkerControllerInstanceLocalState{
			Spec:          newRegionDependentCatchAllSpec(t),
			ScalingStatus: map[string]iface.ScalingAlgorithmStatus{},
		},
	}
	testWorkflow := func(ctx sdkworkflow.Context, args *iface.WorkerControllerInstanceWorkflowArgs, event iface.SignalTaskAddRequest) error {
		runner := &WorkflowRunner{
			WorkerControllerInstanceWorkflowArgs: args,
			a:                                    activities,
			logger:                               sdkworkflow.GetLogger(ctx),
			metrics:                              sdkworkflow.GetMetricsHandler(ctx),
		}
		runner.handleNoSyncMatchSignal(ctx, &event)
		return nil
	}

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflow)
	env.RegisterActivity(activities.HandleTaskAddSignal)
	var deferredRequests []HandleDeferredScalingDecisionActivityRequest
	env.OnActivity(activities.HandleDeferredScalingDecision, mock.Anything, mock.Anything).
		Return(&HandleDeferredScalingDecisionActivityResponse{}, nil).
		Run(func(args mock.Arguments) {
			deferredRequests = append(deferredRequests, args.Get(1).(HandleDeferredScalingDecisionActivityRequest))
		})

	env.ExecuteWorkflow(testWorkflow, args, event)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.Len(t, deferredRequests, 1)
	assert.Equal(t, "rest", deferredRequests[0].ScalingGroupKey)
	assert.ElementsMatch(t, []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_ACTIVITY, enumspb.TASK_QUEUE_TYPE_NEXUS}, deferredRequests[0].EffectiveTaskTypes)
}

// Task-add results recorded by older builds carry no task types, and after a scale-up the deferred
// decision is scheduled in a later workflow task, which may run on this build.
func TestHandleNoSyncMatchSignalProcessesDeferredDecisionForTaskAddResultWithoutTaskTypes(t *testing.T) {
	algo := &deferredScalingDecisionTestAlgorithm{}
	currentDeferredScalingDecisionTestAlgorithm = algo
	t.Cleanup(func() {
		currentDeferredScalingDecisionTestAlgorithm = nil
	})

	scalingConfigPayload, err := sdk.PreferProtoDataConverter.ToPayload(iface.ScalingAlgorithmConfig{})
	require.NoError(t, err)

	activities := NewActivities(nil, nil, nil, &client.StaticConfig{RegionID: testRegionEast}, nil, nil, nil)
	args := &iface.WorkerControllerInstanceWorkflowArgs{
		NamespaceName:  "test-namespace",
		DeploymentName: "test-deployment",
		BuildId:        "test-build",
		State: &iface.WorkerControllerInstanceLocalState{
			Spec: &iface.WorkerControllerInstanceSpec{ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{
				"workflows": newTestScalingGroupSpec(enumspb.TASK_QUEUE_TYPE_WORKFLOW, scalingConfigPayload, nil),
			}},
			ScalingStatus: map[string]iface.ScalingAlgorithmStatus{},
		},
	}
	testWorkflow := func(ctx sdkworkflow.Context, args *iface.WorkerControllerInstanceWorkflowArgs, event iface.SignalTaskAddRequest) error {
		runner := &WorkflowRunner{
			WorkerControllerInstanceWorkflowArgs: args,
			a:                                    activities,
			logger:                               sdkworkflow.GetLogger(ctx),
			metrics:                              sdkworkflow.GetMetricsHandler(ctx),
		}
		runner.handleNoSyncMatchSignal(ctx, &event)
		return nil
	}

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflow)
	env.RegisterActivity(activities.HandleDeferredScalingDecision)
	count := int32(3)
	env.OnActivity(activities.HandleTaskAddSignal, mock.Anything, mock.Anything).Return(&HandleTaskAddSignalActivityResponse{
		UpdatedScalingStatus: map[string]iface.ScalingAlgorithmStatus{"workflows": {"phase": "process"}},
		Actions: []scalingalgorithm.ScalingAction{
			{ScalingGroupKey: "workflows", Action: scalingalgorithm.ActionTypeUpdateWorkerSetSize, Count: &count},
			{ScalingGroupKey: "workflows", Action: scalingalgorithm.ActionTypeDeferredScalingDecision},
		},
	}, nil)
	env.OnActivity(activities.UpdateWorkerSetSize, mock.Anything, mock.Anything).Return(nil)

	env.ExecuteWorkflow(testWorkflow, args, newTestSignalTaskAddEvent())

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	assert.Equal(t, 1, algo.deferredCalls)
}

const testRecordMetricsPollScalingAlgorithm iface.ScalingAlgorithmType = "test-record-metrics-poll"

// recordMetricsPollAlgorithm records the metrics snapshot each scaling group (named in its config) receives.
type recordMetricsPollAlgorithm struct {
	deferredScalingDecisionTestAlgorithm
	snapshots map[string]scalingalgorithm.ScalingMetricsSnapshot
}

var currentRecordMetricsPollAlgorithm *recordMetricsPollAlgorithm

func init() {
	scalingalgorithm.RegisterScalingAlgorithm(testRecordMetricsPollScalingAlgorithm, func(context.Context) (scalingalgorithm.ScalingAlgorithm, error) {
		return currentRecordMetricsPollAlgorithm, nil
	})
}

func (a *recordMetricsPollAlgorithm) ProcessMetricsPoll(_ context.Context, config iface.ScalingAlgorithmConfig, _ iface.ScalingAlgorithmStatus, snapshot scalingalgorithm.ScalingMetricsSnapshot) (*scalingalgorithm.MetricsPollResponse, error) {
	name, _ := config["name"].(string)
	a.snapshots[name] = snapshot
	return &scalingalgorithm.MetricsPollResponse{Status: iface.ScalingAlgorithmStatus{"polled": true}}, nil
}

func recordMetricsPollGroup(t *testing.T, name string, regionIDs []string, taskTypes ...enumspb.TaskQueueType) iface.ScalingGroupSpec {
	t.Helper()
	config, err := sdk.PreferProtoDataConverter.ToPayload(iface.ScalingAlgorithmConfig{"name": name})
	require.NoError(t, err)
	return iface.ScalingGroupSpec{
		TaskTypes: taskTypes,
		RegionIds: regionIDs,
		Compute:   iface.ComputeProviderSpec{ProviderType: iface.ComputeProviderTypeTestWorkerSet},
		Scaling:   &iface.ScalingAlgorithmSpec{ScalingAlgorithm: testRecordMetricsPollScalingAlgorithm, Config: config},
	}
}

// runPullStatsInRegion runs PullStats against a workflow backlog, recording each group's snapshot in
// currentRecordMetricsPollAlgorithm.
func runPullStatsInRegion(t *testing.T, spec *iface.WorkerControllerInstanceSpec, scalingStatus map[string]iface.ScalingAlgorithmStatus, regionID string) PullStatsActivityResponse {
	t.Helper()
	fake := &fakeWorkflowServiceClient{describeFn: func(*workflowservice.DescribeWorkerDeploymentVersionRequest) (*workflowservice.DescribeWorkerDeploymentVersionResponse, error) {
		return newDescribeResponseWithWorkflowBacklog(7), nil
	}}
	dc := dynamicconfig.NewCollection(dynamicconfig.StaticClient(map[dynamicconfig.Key]any{client.WorkerControllerEnabled.Key(): true}), log.NewNoopLogger())
	ns := namespace.NewLocalNamespaceForTest(&persistencespb.NamespaceInfo{Name: "test-namespace"}, nil, "active")

	currentRecordMetricsPollAlgorithm = &recordMetricsPollAlgorithm{snapshots: map[string]scalingalgorithm.ScalingMetricsSnapshot{}}
	t.Cleanup(func() {
		currentRecordMetricsPollAlgorithm = nil
	})
	activities := NewActivities(ns, dc, fake, &client.StaticConfig{RegionID: regionID}, nil, nil, nil)
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	env.RegisterActivity(activities.PullStats)
	encodedResp, err := env.ExecuteActivity(activities.PullStats, &PullStatsActivityRequest{
		RequestContext: RequestContext{NamespaceName: "test-namespace", DeploymentName: "test-deployment", DeploymentBuildID: "test-build"},
		Spec:           spec,
		ScalingStatus:  scalingStatus,
	})
	require.NoError(t, err)
	var resp PullStatsActivityResponse
	require.NoError(t, encodedResp.Get(&resp))
	return resp
}

func TestPullStatsSkipsGroupsOutsideRegion(t *testing.T) {
	spec := &iface.WorkerControllerInstanceSpec{ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{
		"east": recordMetricsPollGroup(t, "east", east, enumspb.TASK_QUEUE_TYPE_WORKFLOW),
		"any":  recordMetricsPollGroup(t, "any", nil),
	}}
	priorStatus := iface.ScalingAlgorithmStatus{"phase": "prior"}
	scalingStatus := map[string]iface.ScalingAlgorithmStatus{"east": priorStatus}

	t.Run("other region drops status", func(t *testing.T) {
		resp := runPullStatsInRegion(t, spec, scalingStatus, testRegionWest)
		assert.NotContains(t, currentRecordMetricsPollAlgorithm.snapshots, "east")
		assert.NotContains(t, resp.UpdatedScalingStatus, "east")
		assert.NotNil(t, currentRecordMetricsPollAlgorithm.snapshots["any"].Workflow, "region-less catch-all serves workflows here")
	})

	t.Run("own region takes over its task types", func(t *testing.T) {
		resp := runPullStatsInRegion(t, spec, scalingStatus, testRegionEast)
		assert.NotNil(t, currentRecordMetricsPollAlgorithm.snapshots["east"].Workflow)
		assert.Equal(t, iface.ScalingAlgorithmStatus{"polled": true}, resp.UpdatedScalingStatus["east"])
		require.Contains(t, currentRecordMetricsPollAlgorithm.snapshots, "any", "the catch-all still serves activity and nexus here")
		assert.Nil(t, currentRecordMetricsPollAlgorithm.snapshots["any"].Workflow, "east group serves workflows here")
		assert.Equal(t, iface.ScalingAlgorithmStatus{"polled": true}, resp.UpdatedScalingStatus["any"])
	})

	t.Run("worker controller without regionId ignores region-scoped groups", func(t *testing.T) {
		resp := runPullStatsInRegion(t, spec, scalingStatus, "")
		assert.NotContains(t, currentRecordMetricsPollAlgorithm.snapshots, "east")
		assert.NotContains(t, resp.UpdatedScalingStatus, "east")
		assert.NotNil(t, currentRecordMetricsPollAlgorithm.snapshots["any"].Workflow)
	})
}

// A group whose task types region-scoped groups all serve here has nothing to scale on, so it's skipped and its
// status dropped, like a group scoped to another region.
func TestPullStatsSkipsGroupsShadowedByRegionScopedGroups(t *testing.T) {
	spec := &iface.WorkerControllerInstanceSpec{ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{
		"workflows":      recordMetricsPollGroup(t, "workflows", nil, enumspb.TASK_QUEUE_TYPE_WORKFLOW),
		"east-workflows": recordMetricsPollGroup(t, "east-workflows", east, enumspb.TASK_QUEUE_TYPE_WORKFLOW),
	}}
	priorStatus := iface.ScalingAlgorithmStatus{"phase": "prior"}
	scalingStatus := map[string]iface.ScalingAlgorithmStatus{"workflows": priorStatus}

	t.Run("worker controller regionId with an override", func(t *testing.T) {
		resp := runPullStatsInRegion(t, spec, scalingStatus, testRegionEast)
		assert.NotContains(t, currentRecordMetricsPollAlgorithm.snapshots, "workflows")
		assert.NotContains(t, resp.UpdatedScalingStatus, "workflows")
	})

	t.Run("worker controller regionId without an override", func(t *testing.T) {
		resp := runPullStatsInRegion(t, spec, scalingStatus, testRegionWest)
		assert.NotNil(t, currentRecordMetricsPollAlgorithm.snapshots["workflows"].Workflow)
		assert.Equal(t, iface.ScalingAlgorithmStatus{"polled": true}, resp.UpdatedScalingStatus["workflows"])
	})

}

func TestPullStatsScalesDownWorkerSetsOutsideRegion(t *testing.T) {
	east := rateBasedWorkerSetGroup(t, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 1)
	east.RegionIds = []string{testRegionEast}
	spec := &iface.WorkerControllerInstanceSpec{ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{"east": east}}

	t.Run("workers left from serving in another region", func(t *testing.T) {
		resp := runPullStatsInRegion(t, spec, map[string]iface.ScalingAlgorithmStatus{"east": {"worker_count": int64(2)}}, testRegionWest)
		require.Len(t, resp.Actions, 1)
		assert.Equal(t, "east", resp.Actions[0].ScalingGroupKey)
		assert.Equal(t, scalingalgorithm.ActionTypeUpdateWorkerSetSize, resp.Actions[0].Action)
		require.NotNil(t, resp.Actions[0].Count)
		assert.Equal(t, int32(0), *resp.Actions[0].Count)
		assert.Equal(t, int64(0), resp.UpdatedScalingStatus["east"].GetInt64Field("worker_count", -1))
	})

	t.Run("no workers left", func(t *testing.T) {
		resp := runPullStatsInRegion(t, spec, nil, testRegionWest)
		assert.Empty(t, resp.Actions)
		assert.Equal(t, int64(0), resp.UpdatedScalingStatus["east"].GetInt64Field("worker_count", -1), "the zero count is kept for when it serves again")
	})
}

func TestValidateSpecRejectsRegionIdsWithoutRegionID(t *testing.T) {
	tests := []struct {
		name           string
		groupRegionIDs []string
		wciRegionID    string
		wantErr        string
	}{
		{"worker controller without regionId", east, "", "region_ids is not supported because this server has no region configured"},
		{"worker controller with regionId", east, testRegionWest, ""},
		{"group without region", nil, "", ""},
	}
	ns := namespace.NewLocalNamespaceForTest(&persistencespb.NamespaceInfo{Name: "test-namespace"}, nil, "active")

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			group := rateBasedWorkerSetGroup(t, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 1)
			group.RegionIds = tc.groupRegionIDs
			activities := NewActivities(ns, NewTestDynamicConfigCollection(), nil, &client.StaticConfig{RegionID: tc.wciRegionID}, nil, nil, nil)
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestActivityEnvironment()
			env.RegisterActivity(activities.ValidateSpec)

			_, err := env.ExecuteActivity(activities.ValidateSpec, &ValidateSpecRequest{
				Spec:           &iface.WorkerControllerInstanceSpec{ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{"group": group}},
				ValidationTime: testValidationTime,
			})
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

const (
	clusterRegionIDTag = "region-id"
	clusterCloudTag    = "cloud"

	cellEast    = "test-us-east-1"
	cellWest    = "test-us-west-2"
	cellCentral = "test-gcp-us-central1"
)

func newTestNamespace(t *testing.T, clusters ...string) *namespace.Namespace {
	t.Helper()
	if len(clusters) == 1 {
		return namespace.NewLocalNamespaceForTest(
			&persistencespb.NamespaceInfo{Id: "ns-id", Name: "test-namespace"}, nil, clusters[0])
	}
	return namespace.NewGlobalNamespaceForTest(
		&persistencespb.NamespaceInfo{Id: "ns-id", Name: "test-namespace"},
		nil,
		&persistencespb.NamespaceReplicationConfig{ActiveClusterName: clusters[0], Clusters: clusters},
		1,
	)
}

// testLogger drops what specFindings logs; these tests assert on the findings it returns.
type testNopLogger struct{}

func (testNopLogger) Debug(string, ...any) {}
func (testNopLogger) Info(string, ...any)  {}
func (testNopLogger) Warn(string, ...any)  {}
func (testNopLogger) Error(string, ...any) {}

func testLogger() sdklog.Logger { return testNopLogger{} }

// newTestClusterMetadata tags each cell with its regionId, as the cell config does.
// An empty value leaves the cell untagged.
func newTestClusterMetadata(t *testing.T, current string, regionIds map[string]string) cluster.Metadata {
	t.Helper()
	return newTestMetadata(t, current, clusterRegionIDTag, regionIds)
}

// newTestCloudMetadata tags each cell with the cloud it runs in, as the cell config does.
// An empty value leaves the cell untagged.
func newTestCloudMetadata(t *testing.T, current string, clouds map[string]string) cluster.Metadata {
	t.Helper()
	return newTestMetadata(t, current, clusterCloudTag, clouds)
}

func newTestMetadata(t *testing.T, current, tag string, values map[string]string) cluster.Metadata {
	t.Helper()
	if values == nil {
		return nil
	}
	info := make(map[string]cluster.ClusterInformation, len(values))
	for name, value := range values {
		tags := map[string]string{}
		if value != "" {
			tags[tag] = value
		}
		info[name] = cluster.ClusterInformation{Tags: tags}
	}
	m := cluster.NewMockMetadata(gomock.NewController(t))
	m.EXPECT().GetAllClusterInfo().Return(info).AnyTimes()
	m.EXPECT().GetCurrentClusterName().Return(current).AnyTimes()
	return m
}

func scalingGroup(regionIds ...string) iface.ScalingGroupSpec {
	return iface.ScalingGroupSpec{
		TaskTypes: []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_WORKFLOW, enumspb.TASK_QUEUE_TYPE_ACTIVITY, enumspb.TASK_QUEUE_TYPE_NEXUS},
		RegionIds: regionIds,
		Compute:   iface.ComputeProviderSpec{ProviderType: iface.ComputeProviderTypeAWSLambda},
	}
}

func TestComputeConfigFindings(t *testing.T) {
	bothCells := map[string]string{cellEast: testRegionEast, cellWest: testRegionWest}

	type wantFinding struct {
		message string
		typ     iface.ConfigFindingType
		group   string
		region  string
	}
	uncovered := func(regionId, message string) wantFinding {
		return wantFinding{message: "regionId " + regionId + ": " + message, typ: iface.ConfigFindingTypeUncoveredRegion, region: regionId}
	}
	unmatched := func(group, message string) wantFinding {
		return wantFinding{message: group + ": " + message, typ: iface.ConfigFindingTypeUnmatchedScalingGroup, group: group}
	}
	unscoped := func(group string) wantFinding {
		return wantFinding{message: group + ": no region_ids set", typ: iface.ConfigFindingTypeUnscopedScalingGroup, group: group}
	}

	tests := []struct {
		name        string
		clusters    []string
		regionID    string
		cellRegions map[string]string
		groups      map[string]iface.ScalingGroupSpec
		want        []wantFinding
		wantNone    bool
	}{
		{
			name:        "single cluster covered produces no findings",
			clusters:    []string{cellEast},
			regionID:    testRegionEast,
			cellRegions: bothCells,
			groups:      map[string]iface.ScalingGroupSpec{"catch-all": scalingGroup()},
			wantNone:    true,
		},
		{
			name:        "single cluster scoped to it produces no findings",
			clusters:    []string{cellEast},
			regionID:    testRegionEast,
			cellRegions: bothCells,
			groups:      map[string]iface.ScalingGroupSpec{"east": scalingGroup(testRegionEast)},
			wantNone:    true,
		},
		{
			name:        "single cluster left uncovered warns twice",
			clusters:    []string{cellEast},
			regionID:    testRegionEast,
			cellRegions: bothCells,
			groups:      map[string]iface.ScalingGroupSpec{"west": scalingGroup(testRegionWest)},
			want: []wantFinding{
				uncovered(testRegionEast, "the namespace has a replica there but no scaling group serves it"),
				unmatched("west", "region_ids ["+testRegionWest+"] match no regionId"),
			},
		},
		{
			name:        "catch-all group on a replicated namespace warns",
			clusters:    []string{cellEast, cellWest},
			regionID:    testRegionEast,
			cellRegions: bothCells,
			groups:      map[string]iface.ScalingGroupSpec{"catch-all": scalingGroup()},
			want:        []wantFinding{unscoped("catch-all")},
		},
		{
			name:        "every replica region served produces no findings",
			clusters:    []string{cellEast, cellWest},
			regionID:    testRegionEast,
			cellRegions: bothCells,
			groups: map[string]iface.ScalingGroupSpec{
				"east": scalingGroup(testRegionEast),
				"west": scalingGroup(testRegionWest),
			},
			wantNone: true,
		},
		{
			name:        "replica region no group serves warns about a failover",
			clusters:    []string{cellEast, cellWest},
			regionID:    testRegionEast,
			cellRegions: bothCells,
			groups:      map[string]iface.ScalingGroupSpec{"east": scalingGroup(testRegionEast)},
			want: []wantFinding{
				uncovered(testRegionWest, "the namespace has a replica there but no scaling group serves it; a failover leaves this version without workers"),
			},
		},
		{
			name:        "the only region no group serves warns that there are no workers at all",
			clusters:    []string{cellEast},
			regionID:    testRegionEast,
			cellRegions: bothCells,
			groups:      map[string]iface.ScalingGroupSpec{"west": scalingGroup(testRegionWest)},
			want: []wantFinding{
				uncovered(testRegionEast, "the namespace has a replica there but no scaling group serves it, so this version has no workers"),
				unmatched("west", "region_ids ["+testRegionWest+"] match no regionId the namespace runs in, so this scaling group is never selected"),
			},
		},
		{
			name:        "group scoped outside the namespace is unreachable",
			clusters:    []string{cellEast, cellWest},
			regionID:    testRegionEast,
			cellRegions: bothCells,
			groups: map[string]iface.ScalingGroupSpec{
				"east":  scalingGroup(testRegionEast),
				"west":  scalingGroup(testRegionWest),
				"stray": scalingGroup("aws-eu-west-1"),
			},
			want: []wantFinding{unmatched("stray", "region_ids [aws-eu-west-1] match no regionId")},
		},
		{
			name:        "a cell with no region tag skips the region checks",
			clusters:    []string{cellEast, cellWest},
			regionID:    testRegionEast,
			cellRegions: map[string]string{cellEast: testRegionEast, cellWest: ""},
			groups:      map[string]iface.ScalingGroupSpec{"catch-all": scalingGroup()},
			want:        []wantFinding{unscoped("catch-all")},
		},
		{
			// A same-region replica is still one regionId, so it produces one finding.
			name:        "same-region replica warns once",
			clusters:    []string{cellEast, cellWest},
			regionID:    testRegionEast,
			cellRegions: map[string]string{cellEast: testRegionEast, cellWest: testRegionEast},
			groups:      map[string]iface.ScalingGroupSpec{"west": scalingGroup(testRegionWest)},
			want: []wantFinding{
				uncovered(testRegionEast, "the namespace has a replica there but no scaling group serves it"),
				unmatched("west", "region_ids ["+testRegionWest+"] match no regionId"),
			},
		},
		{
			name:        "no cluster metadata skips the region checks",
			clusters:    []string{cellEast, cellWest},
			regionID:    testRegionEast,
			cellRegions: nil,
			groups: map[string]iface.ScalingGroupSpec{
				"east": scalingGroup(testRegionEast),
			},
			wantNone: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := NewActivities(
				newTestNamespace(t, tc.clusters...), nil, nil,
				&client.StaticConfig{RegionID: tc.regionID, ClusterRegionIDTag: clusterRegionIDTag},
				newTestClusterMetadata(t, tc.clusters[0], tc.cellRegions),
				nil, nil,
			)
			got := a.specFindings(testLogger(), &iface.WorkerControllerInstanceSpec{ScalingGroupSpecs: tc.groups}, testValidationTime)

			if tc.wantNone {
				require.Empty(t, got)
				return
			}
			require.Len(t, got, len(tc.want))
			for i, want := range tc.want {
				require.Contains(t, got[i].Message, want.message)
				assert.Equal(t, iface.ConfigFindingSeverityWarning, got[i].Severity)
				assert.Equal(t, want.typ, got[i].Type)
				assert.Equal(t, want.group, got[i].ScalingGroup)
				assert.Equal(t, want.region, got[i].RegionId)
				assert.Equal(t, testValidationTime, got[i].ValidationTime, "the workflow's time for the run, stamped by the activity")
			}
		})
	}
}

// The namespace captured when the worker started does not follow replica changes, so the
// activity must re-read it; a replica added later has to show up without a worker restart.
func TestComputeConfigFindingsRereadsNamespace(t *testing.T) {
	atStartup := newTestNamespace(t, cellEast)
	withReplica := newTestNamespace(t, cellEast, cellWest)

	registry := namespace.NewMockRegistry(gomock.NewController(t))
	registry.EXPECT().GetNamespaceByID(atStartup.ID()).Return(withReplica, nil).AnyTimes()

	spec := &iface.WorkerControllerInstanceSpec{
		ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{"east": scalingGroup(testRegionEast)},
	}
	cells := map[string]string{cellEast: testRegionEast, cellWest: testRegionWest}

	stale := NewActivities(atStartup, nil, nil, &client.StaticConfig{RegionID: testRegionEast, ClusterRegionIDTag: clusterRegionIDTag},
		newTestClusterMetadata(t, cellEast, cells), nil, nil)
	require.Empty(t, stale.specFindings(testLogger(), spec, testValidationTime), "the startup namespace has one cell, so nothing is uncovered")

	fresh := NewActivities(atStartup, nil, nil, &client.StaticConfig{RegionID: testRegionEast, ClusterRegionIDTag: clusterRegionIDTag},
		newTestClusterMetadata(t, cellEast, cells), registry, nil)
	got := fresh.specFindings(testLogger(), spec, testValidationTime)
	require.Len(t, got, 1)
	require.Contains(t, got[0].Message, "regionId "+testRegionWest+": the namespace has a replica there")
}

var testEnabledClouds = map[iface.ComputeProviderType][]string{
	iface.ComputeProviderTypeAWSLambda:     {"aws"},
	iface.ComputeProviderTypeAWSAgentCore:  {"aws"},
	iface.ComputeProviderTypeGCPCloudRun:   {"gcp"},
	iface.ComputeProviderTypeModalFunction: {"aws", "gcp"},
}

func TestIsProviderEnabledAcrossNamespaceClusters(t *testing.T) {
	awsAndGCPCells := map[string]string{cellEast: "aws", cellCentral: "gcp"}
	sameCloudCells := map[string]string{cellEast: "aws", cellWest: "aws"}

	tests := []struct {
		name       string
		provider   iface.ComputeProviderType
		clusters   []string
		cellClouds map[string]string
		want       bool
	}{
		{"single cluster in the provider's cloud", iface.ComputeProviderTypeAWSLambda, []string{cellEast}, awsAndGCPCells, true},
		{"two clusters in the same cloud", iface.ComputeProviderTypeAWSLambda, []string{cellEast, cellWest}, sameCloudCells, true},
		{"aws provider with a gcp replica", iface.ComputeProviderTypeAWSLambda, []string{cellEast, cellCentral}, awsAndGCPCells, false},
		{"gcp provider with an aws replica", iface.ComputeProviderTypeGCPCloudRun, []string{cellEast, cellCentral}, awsAndGCPCells, false},
		{"agentcore with a gcp replica", iface.ComputeProviderTypeAWSAgentCore, []string{cellEast, cellCentral}, awsAndGCPCells, false},
		{"provider with no clouds configured", iface.ComputeProviderTypeTestWorkerSet, []string{cellEast, cellCentral}, awsAndGCPCells, true},
		{"modal spans both clouds", iface.ComputeProviderTypeModalFunction, []string{cellEast, cellCentral}, awsAndGCPCells, true},
		{"an untagged cell skips the check", iface.ComputeProviderTypeAWSLambda, []string{cellEast, cellCentral}, map[string]string{cellEast: "aws", cellCentral: ""}, true},
		{"no cluster metadata skips the check", iface.ComputeProviderTypeAWSLambda, []string{cellEast, cellCentral}, nil, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := NewActivities(
				newTestNamespace(t, tc.clusters...), nil, nil,
				&client.StaticConfig{RegionID: testRegionEast, EnabledCloudsPerComputeProvider: testEnabledClouds, ClusterCloudTag: clusterCloudTag},
				newTestCloudMetadata(t, tc.clusters[0], tc.cellClouds),
				nil, nil,
			)
			assert.Equal(t, tc.want, a.isProviderEnabledAcrossNamespaceClusters(testLogger(), tc.provider))
		})
	}
}

func TestIsProviderEnabledAcrossNamespaceClustersRejectsAnUnreadableNamespace(t *testing.T) {
	a := NewActivities(nil, nil, nil,
		&client.StaticConfig{RegionID: testRegionEast, EnabledCloudsPerComputeProvider: testEnabledClouds, ClusterCloudTag: clusterCloudTag},
		newTestCloudMetadata(t, cellEast, map[string]string{cellEast: "aws"}), nil, nil)
	assert.False(t, a.isProviderEnabledAcrossNamespaceClusters(testLogger(), iface.ComputeProviderTypeAWSLambda))
}

func TestIsProviderEnabledAcrossNamespaceClustersSkipsWithoutConfiguredClouds(t *testing.T) {
	a := NewActivities(
		newTestNamespace(t, cellEast, cellCentral), nil, nil,
		&client.StaticConfig{RegionID: testRegionEast, ClusterCloudTag: clusterCloudTag},
		newTestCloudMetadata(t, cellEast, map[string]string{cellEast: "aws", cellCentral: "gcp"}),
		nil, nil,
	)
	assert.True(t, a.isProviderEnabledAcrossNamespaceClusters(testLogger(), iface.ComputeProviderTypeAWSLambda))
}

func TestIsProviderEnabledAcrossNamespaceClustersSkipsWithoutAClusterCloudTagName(t *testing.T) {
	a := NewActivities(
		newTestNamespace(t, cellEast, cellCentral), nil, nil,
		&client.StaticConfig{RegionID: testRegionEast, EnabledCloudsPerComputeProvider: testEnabledClouds},
		newTestCloudMetadata(t, cellEast, map[string]string{cellEast: "aws", cellCentral: "gcp"}),
		nil, nil,
	)
	assert.True(t, a.isProviderEnabledAcrossNamespaceClusters(testLogger(), iface.ComputeProviderTypeAWSLambda))
}

func TestValidateSpecRejectsProviderNotEnabledAcrossClusters(t *testing.T) {
	runValidate := func(t *testing.T, cellClouds map[string]string, group iface.ScalingGroupSpec) error {
		t.Helper()
		activities := NewActivities(
			newTestNamespace(t, cellEast, cellCentral),
			dynamicconfig.NewCollection(dynamicconfig.StaticClient{
				client.WorkerControllerEnabledComputeProviders.Key(): []string{
					string(iface.ComputeProviderTypeAWSLambda),
					string(iface.ComputeProviderTypeTestWorkerSet),
				},
			}, log.NewNoopLogger()), nil,
			&client.StaticConfig{RegionID: testRegionEast, EnabledCloudsPerComputeProvider: testEnabledClouds, ClusterCloudTag: clusterCloudTag},
			newTestCloudMetadata(t, cellEast, cellClouds),
			nil, nil,
		)
		var suite testsuite.WorkflowTestSuite
		env := suite.NewTestActivityEnvironment()
		env.RegisterActivity(activities.ValidateSpec)
		_, err := env.ExecuteActivity(activities.ValidateSpec, &ValidateSpecRequest{
			Spec:           &iface.WorkerControllerInstanceSpec{ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{"group": group}},
			ValidationTime: testValidationTime,
		})
		return err
	}
	tagged := map[string]string{cellEast: "aws", cellCentral: "gcp"}
	wantErr := "group: compute provider 'aws-lambda' is not enabled across all of the namespace's clusters"

	t.Run("rejects a provider the gcp replica cannot run", func(t *testing.T) {
		err := runValidate(t, tagged, scalingGroup())
		require.Error(t, err)
		assert.Contains(t, err.Error(), wantErr)

		var appErr *temporal.ApplicationError
		require.ErrorAs(t, err, &appErr)
		got := findingsFromError(appErr)
		require.Len(t, got, 2)
		assert.Equal(t, iface.ConfigFindingSeverityWarning, got[0].Severity)
		assert.Equal(t, iface.ConfigFindingTypeUnscopedScalingGroup, got[0].Type)
		assert.Equal(t, iface.ConfigFindingSeverityError, got[1].Severity)
		assert.Equal(t, iface.ConfigFindingTypeProviderNotSupported, got[1].Type)
		assert.Equal(t, "group", got[1].ScalingGroup)
		assert.Contains(t, got[1].Message, wantErr)
	})

	// Every cluster has to be able to run it, so scoping the group to its own cloud does not help.
	t.Run("rejects it even when scoped to its own cloud", func(t *testing.T) {
		err := runValidate(t, tagged, scalingGroup(testRegionEast))
		require.Error(t, err)
		assert.Contains(t, err.Error(), wantErr)
	})

	t.Run("accepts a provider with no clouds configured", func(t *testing.T) {
		group := scalingGroup(testRegionEast)
		group.Compute.ProviderType = iface.ComputeProviderTypeTestWorkerSet

		err := runValidate(t, tagged, group)
		assert.NoError(t, err)
	})

	// An untagged cell leaves the replica clouds unknown, so validation falls through to the
	// provider's own config check, which only speaks for this cell.
	t.Run("an untagged cell skips the check", func(t *testing.T) {
		err := runValidate(t, map[string]string{cellEast: "aws", cellCentral: ""}, scalingGroup())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "not enabled across")
	})
}

// Covers that spec findings reach the caller in the response, dated by the run.
func TestValidateSpecReportsSpecFindings(t *testing.T) {
	okConfig, err := sdk.PreferProtoDataConverter.ToPayload(map[string]any{})
	require.NoError(t, err)

	a := NewActivities(
		newTestNamespace(t, cellEast, cellWest), NewTestDynamicConfigCollection(), nil,
		&client.StaticConfig{RegionID: testRegionEast, ClusterRegionIDTag: clusterRegionIDTag},
		newTestClusterMetadata(t, cellEast, map[string]string{cellEast: testRegionEast, cellWest: testRegionWest}),
		nil, nil,
	)

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	env.RegisterActivity(a.ValidateSpec)

	val, err := env.ExecuteActivity(a.ValidateSpec, &ValidateSpecRequest{
		Spec: &iface.WorkerControllerInstanceSpec{ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{
			"unscoped": {Compute: iface.ComputeProviderSpec{ProviderType: iface.ComputeProviderTypeTestWorkerSet, Config: okConfig}},
		}},
		ValidationTime: testValidationTime,
	})
	require.NoError(t, err)

	var resp ValidateSpecActivityResponse
	require.NoError(t, val.Get(&resp))
	require.Len(t, resp.Findings, 1)
	assert.Equal(t, iface.ConfigFindingTypeUnscopedScalingGroup, resp.Findings[0].Type)
	assert.Equal(t, testValidationTime, resp.Findings[0].ValidationTime)
}
