package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/auto-scaled-workers/wci/client"
	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	"go.temporal.io/sdk/testsuite"
	sdkworkflow "go.temporal.io/sdk/workflow"
	persistencespb "go.temporal.io/server/api/persistence/v1"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/namespace"
	"go.temporal.io/server/common/sdk"
)

// newRunDC turns CHASM routing on with the migration gate closed.
func newRunDC() *dynamicconfig.MemoryClient {
	dc := dynamicconfig.NewMemoryClient()
	dc.OverrideValue(client.WorkerControllerCHASMRoutingEnabled.Key(), true)
	return dc
}

func testRunArgs(t *testing.T) *iface.WorkerControllerInstanceWorkflowArgs {
	t.Helper()
	scalingConfig, err := sdk.PreferProtoDataConverter.ToPayload(iface.ScalingAlgorithmConfig{})
	require.NoError(t, err)
	computeConfig, err := sdk.PreferProtoDataConverter.ToPayload(map[string]any{})
	require.NoError(t, err)
	spec := newTestScalingGroupSpec(enumspb.TASK_QUEUE_TYPE_WORKFLOW, scalingConfig, computeConfig)
	spec.Scaling.ScalingAlgorithm = iface.ScalingAlgorithmNoSync
	return &iface.WorkerControllerInstanceWorkflowArgs{
		NamespaceName:  "test-namespace",
		DeploymentName: "test-deployment",
		BuildId:        "test-build",
		State: &iface.WorkerControllerInstanceLocalState{
			Spec: &iface.WorkerControllerInstanceSpec{ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{"workflow": spec}},
		},
	}
}

// newRunEnv wires a test environment around one WCI run; taskAddResp answers the n-th task-add, nil for an empty response.
func newRunEnv(t *testing.T, version WorkerControllerInstanceWorkflowVersion, dc *dynamicconfig.MemoryClient, mc MigrationClient, taskAddResp func(n int) *HandleTaskAddSignalActivityResponse) (*testsuite.TestWorkflowEnvironment, *Activities, any, *int) {
	t.Helper()
	ns := namespace.NewLocalNamespaceForTest(&persistencespb.NamespaceInfo{Name: "test-namespace"}, nil, "active")
	activities := NewActivities(ns, dynamicconfig.NewCollection(dc, log.NewNoopLogger()), nil, nil, nil, nil, mc)

	testWorkflow := func(ctx sdkworkflow.Context, args *iface.WorkerControllerInstanceWorkflowArgs) error {
		return Workflow(ctx,
			func() WorkerControllerInstanceWorkflowVersion { return version },
			func() bool { return true },
			func() int { return 100 },
			func() time.Duration { return periodicValidationInterval },
			args, activities)
	}

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetWorkflowRunTimeout(enabledTestRunTimeout)
	env.RegisterWorkflow(testWorkflow)
	env.OnGetVersion(timerSelectorPatch, sdkworkflow.DefaultVersion, 1).Return(sdkworkflow.DefaultVersion)
	env.OnActivity(activities.PullStats, mock.Anything, mock.Anything).
		Return(&PullStatsActivityResponse{NextPollSeconds: uint32(maxPollInterval.Seconds())}, nil)
	handled := 0
	env.OnActivity(activities.HandleTaskAddSignal, mock.Anything, mock.Anything).
		Return(func(context.Context, HandleTaskAddSignalActivityRequest) (*HandleTaskAddSignalActivityResponse, error) {
			handled++
			if taskAddResp != nil {
				if resp := taskAddResp(handled); resp != nil {
					return resp, nil
				}
			}
			return &HandleTaskAddSignalActivityResponse{}, nil
		})
	env.OnActivity(activities.ValidateSpec, mock.Anything, mock.Anything).Return(&ValidateSpecActivityResponse{}, nil)
	env.OnActivity(activities.InvokeWorkersToRegisterTaskQueues, mock.Anything, mock.Anything).
		Return(&InvokeWorkersToRegisterTaskQueuesResponse{}, nil)
	env.OnSignalExternalWorkflow(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	return env, activities, testWorkflow, &handled
}
