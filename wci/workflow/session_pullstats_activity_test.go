package workflow

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/durationpb"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workflowservice "go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/auto-scaled-workers/wci/client"
	wcimetrics "go.temporal.io/auto-scaled-workers/wci/metrics"
	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	"go.temporal.io/sdk/testsuite"
	persistencespb "go.temporal.io/server/api/persistence/v1"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/namespace"
)

// fakeTaskQueueServiceClient intercepts DescribeTaskQueue. Other methods panic.
type fakeTaskQueueServiceClient struct {
	workflowservice.WorkflowServiceClient
	reqs       []*workflowservice.DescribeTaskQueueRequest
	describeFn func(*workflowservice.DescribeTaskQueueRequest) (*workflowservice.DescribeTaskQueueResponse, error)
}

func (f *fakeTaskQueueServiceClient) DescribeTaskQueue(_ context.Context, in *workflowservice.DescribeTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.DescribeTaskQueueResponse, error) {
	f.reqs = append(f.reqs, in)
	return f.describeFn(in)
}

func runSessionPullStats(t *testing.T, fake *fakeTaskQueueServiceClient, spec *iface.WorkerControllerInstanceSpec, normalQueue string) (*PullStatsActivityResponse, error) {
	t.Helper()
	ns := namespace.NewLocalNamespaceForTest(&persistencespb.NamespaceInfo{Name: "test-namespace"}, nil, "active")
	dc := dynamicconfig.NewCollection(dynamicconfig.StaticClient(map[dynamicconfig.Key]any{
		client.WorkerControllerEnabled.Key(): true,
	}), log.NewNoopLogger())
	activities := NewActivities(ns, dc, fake, nil, nil, nil, nil)

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	env.RegisterActivity(activities.PullStats)
	encoded, err := env.ExecuteActivity(activities.PullStats, &PullStatsActivityRequest{
		RequestContext: RequestContext{
			NamespaceName:     "test-namespace",
			DeploymentName:    "test-deployment",
			DeploymentBuildID: "test-build",
			SessionID:         testSessionID,
		},
		Spec:               spec,
		SessionQueue:       testSessionQueue,
		SessionNormalQueue: normalQueue,
	})
	if err != nil {
		return nil, err
	}
	var resp PullStatsActivityResponse
	require.NoError(t, encoded.Get(&resp))
	return &resp, nil
}

func newTestSessionSpecForTypes(types ...enumspb.TaskQueueType) *iface.WorkerControllerInstanceSpec {
	return &iface.WorkerControllerInstanceSpec{
		ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{
			"group": {
				TaskTypes: types,
				Compute:   iface.ComputeProviderSpec{ProviderType: iface.ComputeProviderTypeTestInvoke},
			},
		},
	}
}

func TestSessionPullStats_DescribesStickyQueuePerTaskType(t *testing.T) {
	fake := &fakeTaskQueueServiceClient{describeFn: func(req *workflowservice.DescribeTaskQueueRequest) (*workflowservice.DescribeTaskQueueResponse, error) {
		if req.TaskQueueType == enumspb.TASK_QUEUE_TYPE_ACTIVITY {
			return &workflowservice.DescribeTaskQueueResponse{Stats: &taskqueuepb.TaskQueueStats{
				ApproximateBacklogCount: 3,
				ApproximateBacklogAge:   durationpb.New(7 * time.Second),
				TasksAddRate:            1.5,
				TasksDispatchRate:       0.5,
			}}, nil
		}
		return &workflowservice.DescribeTaskQueueResponse{Stats: &taskqueuepb.TaskQueueStats{}}, nil
	}}

	resp, err := runSessionPullStats(t, fake, newTestSessionSpecForTypes(enumspb.TASK_QUEUE_TYPE_WORKFLOW, enumspb.TASK_QUEUE_TYPE_ACTIVITY, enumspb.TASK_QUEUE_TYPE_NEXUS), testSessionNormalQueue)
	require.NoError(t, err)

	require.Len(t, fake.reqs, 2, "one describe per sticky queue type; nexus isn't described")
	for i, taskType := range []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_WORKFLOW, enumspb.TASK_QUEUE_TYPE_ACTIVITY} {
		req := fake.reqs[i]
		assert.Equal(t, "test-namespace", req.Namespace)
		assert.Equal(t, testSessionQueue, req.TaskQueue.GetName())
		assert.Equal(t, enumspb.TASK_QUEUE_KIND_STICKY, req.TaskQueue.GetKind())
		assert.Equal(t, testSessionNormalQueue, req.TaskQueue.GetNormalName())
		assert.Equal(t, taskType, req.TaskQueueType)
		assert.True(t, req.ReportStats)
	}
	assert.True(t, resp.BacklogObserved)
	assert.Empty(t, resp.SkipReason)
	assert.Contains(t, resp.UpdatedScalingStatus, "group", "the group's algorithm processed the poll")
}

func TestSessionPullStats_FiltersTaskTypesByGroup(t *testing.T) {
	fake := &fakeTaskQueueServiceClient{describeFn: func(*workflowservice.DescribeTaskQueueRequest) (*workflowservice.DescribeTaskQueueResponse, error) {
		return &workflowservice.DescribeTaskQueueResponse{}, nil
	}}

	resp, err := runSessionPullStats(t, fake, newTestSessionSpecForTypes(enumspb.TASK_QUEUE_TYPE_WORKFLOW), testSessionNormalQueue)
	require.NoError(t, err)
	require.Len(t, fake.reqs, 1)
	assert.Equal(t, enumspb.TASK_QUEUE_TYPE_WORKFLOW, fake.reqs[0].TaskQueueType)
	assert.False(t, resp.BacklogObserved)
	assert.Empty(t, resp.Actions)
}

func TestSessionPullStats_NotBoundIsSkipped(t *testing.T) {
	fake := &fakeTaskQueueServiceClient{describeFn: func(*workflowservice.DescribeTaskQueueRequest) (*workflowservice.DescribeTaskQueueResponse, error) {
		return nil, serviceerror.NewInvalidArgument("sticky queue is not bound to a single-session worker")
	}}

	resp, err := runSessionPullStats(t, fake, newTestInvokeSpec(), testSessionNormalQueue)
	require.NoError(t, err)
	assert.Equal(t, wcimetrics.SkippedReasonSessionQueueNotBound, resp.SkipReason)
	assert.Empty(t, resp.Actions)
	assert.False(t, resp.BacklogObserved)
	assert.Equal(t, uint32(maxPollInterval.Seconds()), resp.NextPollSeconds)
}

func TestSessionPullStats_MissingNormalQueueNeverDescribes(t *testing.T) {
	fake := &fakeTaskQueueServiceClient{}

	resp, err := runSessionPullStats(t, fake, newTestInvokeSpec(), "")
	require.NoError(t, err)
	assert.Empty(t, fake.reqs)
	assert.Equal(t, wcimetrics.SkippedReasonSessionNormalQueueMissing, resp.SkipReason)
}

func TestSessionPullStats_OtherErrorsFail(t *testing.T) {
	fake := &fakeTaskQueueServiceClient{describeFn: func(*workflowservice.DescribeTaskQueueRequest) (*workflowservice.DescribeTaskQueueResponse, error) {
		return nil, errors.New("unavailable")
	}}

	_, err := runSessionPullStats(t, fake, newTestInvokeSpec(), testSessionNormalQueue)
	require.ErrorContains(t, err, "unavailable")
}
