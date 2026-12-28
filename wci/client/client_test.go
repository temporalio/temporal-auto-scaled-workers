package client

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	deploymentpb "go.temporal.io/api/deployment/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	wcimetrics "go.temporal.io/auto-scaled-workers/wci/metrics"
	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	"go.temporal.io/server/api/historyservice/v1"
	"go.temporal.io/server/api/historyservicemock/v1"
	persistencespb "go.temporal.io/server/api/persistence/v1"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/metrics"
	"go.temporal.io/server/common/metrics/metricstest"
	"go.temporal.io/server/common/namespace"
	"go.temporal.io/server/common/persistence/visibility/manager"
)

const testNamespaceName = "test-namespace"

func newTestNamespace() *namespace.Namespace {
	return namespace.NewLocalNamespaceForTest(
		&persistencespb.NamespaceInfo{Id: "test-namespace-id", Name: testNamespaceName},
		nil,
		"test-cluster",
	)
}

func newTestClient(t *testing.T, enabled bool) *workflowClient {
	t.Helper()

	return &workflowClient{
		logger:                  log.NewNoopLogger(),
		controllerTaskQueueName: WorkerControllerPerNSWorkerTaskQueue,
		historyClient:           historyservicemock.NewMockHistoryServiceClient(gomock.NewController(t)),
		maxIDLengthLimit:        func() int { return 1000 },
		workerControllerEnabled: func(string) bool { return enabled },
		metricsHandler:          metrics.NoopMetricsHandler,
	}
}

func newTestVersion() *deploymentpb.WorkerDeploymentVersion {
	return &deploymentpb.WorkerDeploymentVersion{
		DeploymentName: "test-deployment",
		BuildId:        "test-build",
	}
}

// Test the outcomes of checkWorkerControllerEnabled in both the enabled/disabled cases
func TestCheckWorkerControllerEnabled(t *testing.T) {
	ns := newTestNamespace()
	d := newTestClient(t, true)

	var gotNamespace string
	d.workerControllerEnabled = func(n string) bool {
		gotNamespace = n
		return true
	}
	require.NoError(t, d.checkWorkerControllerEnabled(t.Context(), ns))
	require.Equal(t, testNamespaceName, gotNamespace, "the flag must be read for the caller's namespace")

	d.workerControllerEnabled = func(string) bool { return false }
	err := d.checkWorkerControllerEnabled(t.Context(), ns)
	var failedPrecondition *serviceerror.FailedPrecondition
	require.ErrorAs(t, err, &failedPrecondition)
	require.Contains(t, err.Error(), "worker controller is disabled")
}

// Test that a client can't issue an UpdateWorkerControllerInstance if WCI is disabled
func TestUpdateWorkerControllerInstance_DisabledNamespace(t *testing.T) {
	d := newTestClient(t, false)

	_, err := d.UpdateWorkerControllerInstance(
		t.Context(),
		newTestNamespace(),
		newTestVersion(),
		nil,
		"test-identity",
		nil,
		nil,
	)

	var failedPrecondition *serviceerror.FailedPrecondition
	require.ErrorAs(t, err, &failedPrecondition)
	require.Contains(t, err.Error(), "worker controller is disabled")
}

// The router's update for a probed run must not start one: plain update, NotFound passes through.
func TestUpdateRunningWorkerControllerInstance_NeverStarts(t *testing.T) {
	d := newTestClient(t, true)
	history := d.historyClient.(*historyservicemock.MockHistoryServiceClient)
	history.EXPECT().
		UpdateWorkflowExecution(gomock.Any(), gomock.Any()).
		Return(nil, serviceerror.NewNotFound("workflow execution already completed"))

	_, err := d.updateRunningWorkerControllerInstance(t.Context(), newTestNamespace(), newTestVersion(), nil, "test-identity", nil, nil)

	var notFound *serviceerror.NotFound
	require.ErrorAs(t, err, &notFound)
}

// Test that a client can't issue a ValidateWorkerControllerInstanceSpec if WCI is disabled
func TestValidateWorkerControllerInstanceSpec_DisabledNamespace(t *testing.T) {
	d := newTestClient(t, false)

	err := d.ValidateWorkerControllerInstanceSpec(
		t.Context(),
		newTestNamespace(),
		nil,
		"test-identity",
		map[string]iface.ScalingGroupSpecUpdate{"workflow": {}},
		nil,
	)

	var failedPrecondition *serviceerror.FailedPrecondition
	require.ErrorAs(t, err, &failedPrecondition)
	require.Contains(t, err.Error(), "worker controller is disabled")
}

// Test that the limit check records the namespace's WCI count and limit
func TestCheckInstanceCount_RecordsCountAndLimit(t *testing.T) {
	ctrl := gomock.NewController(t)
	historyClient := historyservicemock.NewMockHistoryServiceClient(ctrl)
	visibilityManager := manager.NewMockVisibilityManager(ctrl)
	capture := metricstest.NewCaptureHandler()
	c := capture.StartCapture()
	defer capture.StopCapture(c)

	d := newTestClient(t, true)
	d.historyClient = historyClient
	d.visibilityManager = visibilityManager
	d.metricsHandler = capture
	d.maxWorkerControllerInstances = func(string) int { return 100 }

	// No instance exists yet for this version, and the namespace already has 85
	historyClient.EXPECT().DescribeWorkflowExecution(gomock.Any(), gomock.Any()).Return(nil, serviceerror.NewNotFound("not found"))
	visibilityManager.EXPECT().CountWorkflowExecutions(gomock.Any(), gomock.Any()).Return(
		&manager.CountWorkflowExecutionsResponse{Count: 85}, nil)

	require.NoError(t, d.checkInstanceCount(t.Context(), newTestNamespace(), newTestVersion()))

	snapshot := c.Snapshot()
	countRecs := snapshot[wcimetrics.NamespaceInstanceCount.Name()]
	limitRecs := snapshot[wcimetrics.NamespaceInstanceLimit.Name()]
	require.Len(t, countRecs, 1)
	require.Len(t, limitRecs, 1)
	require.InDelta(t, float64(85), countRecs[0].Value, 1e-9)
	require.InDelta(t, float64(100), limitRecs[0].Value, 1e-9)
	require.Equal(t, testNamespaceName, countRecs[0].Tags["namespace"])
	require.Equal(t, testNamespaceName, limitRecs[0].Tags["namespace"])
}

// Test that the limit check still records the count and limit when it rejects a new instance
func TestCheckInstanceCount_AtLimit(t *testing.T) {
	ctrl := gomock.NewController(t)
	historyClient := historyservicemock.NewMockHistoryServiceClient(ctrl)
	visibilityManager := manager.NewMockVisibilityManager(ctrl)
	capture := metricstest.NewCaptureHandler()
	c := capture.StartCapture()
	defer capture.StopCapture(c)

	d := newTestClient(t, true)
	d.historyClient = historyClient
	d.visibilityManager = visibilityManager
	d.metricsHandler = capture
	d.maxWorkerControllerInstances = func(string) int { return 100 }

	historyClient.EXPECT().DescribeWorkflowExecution(gomock.Any(), gomock.Any()).Return(nil, serviceerror.NewNotFound("not found"))
	visibilityManager.EXPECT().CountWorkflowExecutions(gomock.Any(), gomock.Any()).Return(
		&manager.CountWorkflowExecutionsResponse{Count: 100}, nil)

	err := d.checkInstanceCount(t.Context(), newTestNamespace(), newTestVersion())
	var resourceExhausted *serviceerror.ResourceExhausted
	require.ErrorAs(t, err, &resourceExhausted)
	require.Contains(t, err.Error(), "reached maximum worker controller instances")

	snapshot := c.Snapshot()
	countRecs := snapshot[wcimetrics.NamespaceInstanceCount.Name()]
	limitRecs := snapshot[wcimetrics.NamespaceInstanceLimit.Name()]
	require.Len(t, countRecs, 1)
	require.Len(t, limitRecs, 1)
	require.InDelta(t, float64(100), countRecs[0].Value, 1e-9)
	require.InDelta(t, float64(100), limitRecs[0].Value, 1e-9)
}

// CHASM WCIs count towards the same limit.
func TestCheckInstanceLimit_CountsBothBackends(t *testing.T) {
	visibilityManager := manager.NewMockVisibilityManager(gomock.NewController(t))
	d := newTestClient(t, true)
	d.visibilityManager = visibilityManager
	d.maxWorkerControllerInstances = func(string) int { return 100 }
	chasm := &fakeBackend{count: 40}
	d.chasm = chasm

	visibilityManager.EXPECT().CountWorkflowExecutions(gomock.Any(), gomock.Any()).Return(&manager.CountWorkflowExecutionsResponse{Count: 59}, nil)
	require.NoError(t, d.checkInstanceLimit(t.Context(), newTestNamespace()))

	visibilityManager.EXPECT().CountWorkflowExecutions(gomock.Any(), gomock.Any()).Return(&manager.CountWorkflowExecutionsResponse{Count: 60}, nil)
	var resourceExhausted *serviceerror.ResourceExhausted
	require.ErrorAs(t, d.checkInstanceLimit(t.Context(), newTestNamespace()), &resourceExhausted)

	chasm.countErr = serviceerror.NewUnavailable("visibility down")
	visibilityManager.EXPECT().CountWorkflowExecutions(gomock.Any(), gomock.Any()).Return(&manager.CountWorkflowExecutionsResponse{Count: 0}, nil)
	require.ErrorIs(t, d.checkInstanceLimit(t.Context(), newTestNamespace()), chasm.countErr, "an unknown count doesn't admit a create")
}

func TestSignalTaskAddEvent_ProbesWorkflowFirst(t *testing.T) {
	busy := serviceerror.NewResourceExhausted(enumspb.RESOURCE_EXHAUSTED_CAUSE_BUSY_WORKFLOW, "Workflow is busy.")
	tests := []struct {
		name        string
		describeRes *historyservice.DescribeWorkflowExecutionResponse
		describeErr error
		wantSignal  bool
		wantErr     func(error) bool
	}{
		{
			name:        "missing",
			describeErr: serviceerror.NewNotFound("missing"),
			wantErr:     func(err error) bool { var nf *serviceerror.NotFound; return errors.As(err, &nf) },
		},
		{
			name:        "completed",
			describeRes: describeWithStatus(enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED),
			wantErr:     func(err error) bool { var nf *serviceerror.NotFound; return errors.As(err, &nf) },
		},
		{
			name:        "probe_error_propagates",
			describeErr: busy,
			wantErr:     func(err error) bool { return errors.Is(err, busy) },
		},
		{
			name:        "running",
			describeRes: describeWithStatus(enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING),
			wantSignal:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestClient(t, true)
			history := d.historyClient.(*historyservicemock.MockHistoryServiceClient)
			history.EXPECT().DescribeWorkflowExecution(gomock.Any(), gomock.Any()).Return(tc.describeRes, tc.describeErr)
			if tc.wantSignal {
				history.EXPECT().SignalWorkflowExecution(gomock.Any(), gomock.Any()).Return(&historyservice.SignalWorkflowExecutionResponse{}, nil)
			}

			err := d.SignalTaskAddEvent(t.Context(), newTestNamespace(), newTestVersion(), &iface.SignalTaskAddRequest{})
			if tc.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.True(t, tc.wantErr(err), "unexpected error: %v", err)
			}
		})
	}
}

func describeWithStatus(status enumspb.WorkflowExecutionStatus) *historyservice.DescribeWorkflowExecutionResponse {
	return &historyservice.DescribeWorkflowExecutionResponse{
		WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{Status: status},
	}
}
