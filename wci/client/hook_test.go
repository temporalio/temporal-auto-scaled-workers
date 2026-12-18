package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	deploymentpb "go.temporal.io/api/deployment/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	wcimetrics "go.temporal.io/auto-scaled-workers/wci/metrics"
	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	persistencespb "go.temporal.io/server/api/persistence/v1"
	"go.temporal.io/server/common/cluster"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/metrics/metricstest"
	"go.temporal.io/server/common/namespace"
	"go.temporal.io/server/common/tqid"
	"go.temporal.io/server/service/matching/hooks"
)

// fakeHookClient only implements the methods ProcessTaskAdd calls; the embedded
// interface panics on anything else so an unexpected call is loud.
type fakeHookClient struct {
	Client

	existsErr     error
	exists        bool
	signalCalls   int
	existsCalls   int
	signaledError error

	signalRequests []*iface.SignalTaskAddRequest
}

func (f *fakeHookClient) WorkerControllerInstanceExists(
	_ context.Context,
	_ *namespace.Namespace,
	_ *deploymentpb.WorkerDeploymentVersion,
) (bool, error) {
	f.existsCalls++
	return f.exists, f.existsErr
}

func (f *fakeHookClient) SignalTaskAddEvent(
	_ context.Context,
	_ *namespace.Namespace,
	_ *deploymentpb.WorkerDeploymentVersion,
	request *iface.SignalTaskAddRequest,
) error {
	f.signalCalls++
	f.signalRequests = append(f.signalRequests, request)
	return f.signaledError
}

func newTestHook(t *testing.T, client Client) (*taskHookImpl, *metricstest.CaptureHandler) {
	t.Helper()

	dc := dynamicconfig.NewCollection(
		dynamicconfig.StaticClient{WorkerControllerEnabled.Key(): true},
		log.NewNoopLogger(),
	)
	handler := metricstest.NewCaptureHandler()

	return &taskHookImpl{
		logger:            log.NewNoopLogger(),
		client:            client,
		dc:                dc,
		metricsHandler:    handler,
		namespace:         namespace.NewLocalNamespaceForTest(&persistencespb.NamespaceInfo{Name: "test-namespace"}, nil, "active"),
		taskQueueName:     "test-tq",
		taskQueueType:     enumspb.TASK_QUEUE_TYPE_WORKFLOW,
		lastSignalDetails: map[string]*signalBatchDetails{},
	}, handler
}

func countMetric(snapshot metricstest.CaptureSnapshot, def string) int {
	total := 0
	for _, r := range snapshot[def] {
		if v, ok := r.Value.(int64); ok {
			total += int(v)
		}
	}
	return total
}

func TestProcessTaskAdd_ExistsErrorClassification(t *testing.T) {
	busy := &serviceerror.ResourceExhausted{
		Cause:   enumspb.RESOURCE_EXHAUSTED_CAUSE_BUSY_WORKFLOW,
		Scope:   enumspb.RESOURCE_EXHAUSTED_SCOPE_NAMESPACE,
		Message: "Workflow is busy.",
	}

	tests := []struct {
		name         string
		err          error
		wantBusy     int
		wantCanceled int
		wantError    int
	}{
		{
			name:     "busy_workflow",
			err:      busy,
			wantBusy: 1,
		},
		{
			name:     "busy_workflow_wrapped",
			err:      fmt.Errorf("describe failed: %w", busy),
			wantBusy: 1,
		},
		{
			// The error crosses a gRPC boundary in production; the cause travels
			// in the ResourceExhaustedFailure detail, not the message.
			name:     "busy_workflow_through_grpc_status",
			err:      serviceerror.FromStatus(serviceerror.ToStatus(busy)),
			wantBusy: 1,
		},
		{
			name:         "context_canceled",
			err:          context.Canceled,
			wantCanceled: 1,
		},
		{
			name:         "context_canceled_wrapped",
			err:          fmt.Errorf("describe failed: %w", context.Canceled),
			wantCanceled: 1,
		},
		{
			name:      "deadline_exceeded_is_an_error",
			err:       context.DeadlineExceeded,
			wantError: 1,
		},
		{
			name:      "resource_exhausted_other_cause",
			err:       serviceerror.NewResourceExhausted(enumspb.RESOURCE_EXHAUSTED_CAUSE_RPS_LIMIT, "slow down"),
			wantError: 1,
		},
		{
			name:      "unrelated_error",
			err:       serviceerror.NewUnavailable("history unavailable"),
			wantError: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeHookClient{existsErr: tc.err}
			hook, handler := newTestHook(t, client)

			capture := handler.StartCapture()
			defer handler.StopCapture(capture)

			hook.ProcessTaskAdd(t.Context(), &hooks.TaskAddHookDetails{
				DeploymentVersion: &deploymentpb.WorkerDeploymentVersion{
					DeploymentName: "test-deployment",
					BuildId:        "build-1",
				},
			})

			snapshot := capture.Snapshot()
			require.Equal(t, tc.wantBusy, countMetric(snapshot, wcimetrics.WorkflowBusyCount.Name()),
				"workflow-busy count")
			require.Equal(t, tc.wantCanceled, countMetric(snapshot, wcimetrics.TaskAddContextCanceledCount.Name()),
				"context-canceled count")
			require.Equal(t, tc.wantError, countMetric(snapshot, wcimetrics.TaskMatchErrorCount.Name()),
				"task-match error count")
			require.Zero(t, client.signalCalls, "no signal should be sent when the existence check fails")
		})
	}
}

func TestProcessTaskAdd_ExistingInstanceSignals(t *testing.T) {
	client := &fakeHookClient{exists: true}
	hook, handler := newTestHook(t, client)

	capture := handler.StartCapture()
	defer handler.StopCapture(capture)

	hook.ProcessTaskAdd(t.Context(), &hooks.TaskAddHookDetails{
		DeploymentVersion: &deploymentpb.WorkerDeploymentVersion{
			DeploymentName: "test-deployment",
			BuildId:        "build-1",
		},
	})

	snapshot := capture.Snapshot()
	require.Equal(t, 1, client.signalCalls)
	require.Zero(t, countMetric(snapshot, wcimetrics.WorkflowBusyCount.Name()))
	require.Zero(t, countMetric(snapshot, wcimetrics.TaskMatchErrorCount.Name()))
}

func TestProcessTaskAdd_SignalErrorClassification(t *testing.T) {
	notActive := serviceerror.NewNamespaceNotActive("test-namespace", "cluster-b", "cluster-a")

	tests := []struct {
		name          string
		err           error
		wantNotActive int
		wantError     int
	}{
		{name: "namespace_not_active", err: notActive, wantNotActive: 1},
		{name: "namespace_not_active_wrapped", err: fmt.Errorf("signal failed: %w", notActive), wantNotActive: 1},
		{name: "namespace_not_active_through_grpc_status", err: serviceerror.FromStatus(serviceerror.ToStatus(notActive)), wantNotActive: 1},
		{name: "unrelated_error", err: serviceerror.NewUnavailable("history unavailable"), wantError: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeHookClient{exists: true, signaledError: tc.err}
			hook, handler := newTestHook(t, client)

			capture := handler.StartCapture()
			defer handler.StopCapture(capture)

			hook.ProcessTaskAdd(t.Context(), &hooks.TaskAddHookDetails{
				DeploymentVersion: &deploymentpb.WorkerDeploymentVersion{
					DeploymentName: "test-deployment",
					BuildId:        "build-1",
				},
			})

			snapshot := capture.Snapshot()
			require.Equal(t, 1, client.signalCalls)
			require.Equal(t, tc.wantNotActive, countMetric(snapshot, wcimetrics.TaskAddNamespaceNotActiveCount.Name()),
				"namespace-not-active count")
			require.Equal(t, tc.wantError, countMetric(snapshot, wcimetrics.TaskMatchErrorCount.Name()),
				"task-match error count")
		})
	}
}

const testStickyQueue = "test-sticky-queue"

type sessionSignalCall struct {
	version *deploymentpb.WorkerDeploymentVersion
	session *iface.WorkerControllerInstanceSessionArgs
	request *iface.SignalTaskAddRequest
}

// fakeSessionHookClient records session task-add notifications on top of fakeHookClient.
type fakeSessionHookClient struct {
	fakeHookClient

	sessionCalls []sessionSignalCall
	sessionErr   error
}

func (f *fakeSessionHookClient) NotifySessionTaskAdd(
	_ context.Context,
	_ *namespace.Namespace,
	version *deploymentpb.WorkerDeploymentVersion,
	session *iface.WorkerControllerInstanceSessionArgs,
	request *iface.SignalTaskAddRequest,
) error {
	f.sessionCalls = append(f.sessionCalls, sessionSignalCall{version: version, session: session, request: request})
	return f.sessionErr
}

func newTestStickyHook(t *testing.T, client Client) (*taskHookImpl, *metricstest.CaptureHandler) {
	t.Helper()
	hook, handler := newTestHook(t, client)
	hook.dc = testHookDC(true, true)
	hook.isSticky = true
	hook.stickyQueueName = testStickyQueue
	return hook, handler
}

func testHookDC(enabled, sessionEnabled bool) *dynamicconfig.Collection {
	return dynamicconfig.NewCollection(dynamicconfig.StaticClient{
		WorkerControllerEnabled.Key():        enabled,
		WorkerControllerSessionEnabled.Key(): sessionEnabled,
	}, log.NewNoopLogger())
}

func testVersion() *deploymentpb.WorkerDeploymentVersion {
	return &deploymentpb.WorkerDeploymentVersion{DeploymentName: "test-deployment", BuildId: "build-1"}
}

func sessionTaskAdd(sessionID string, isSyncMatch bool) *hooks.TaskAddHookDetails {
	return &hooks.TaskAddHookDetails{
		DeploymentVersion:    testVersion(),
		IsSyncMatch:          isSyncMatch,
		SingleSessionOptions: hooks.SingleSessionOptions{WorkerStableIdentity: sessionID},
	}
}

func newTestFactory(enabled, sessionEnabled bool) *taskHookFactoryImpl {
	return &taskHookFactoryImpl{
		logger:         log.NewNoopLogger(),
		client:         &fakeSessionHookClient{},
		dc:             testHookDC(enabled, sessionEnabled),
		metricsHandler: metricstest.NewCaptureHandler(),
	}
}

func TestCreate_StickyPartition(t *testing.T) {
	family, err := tqid.NewTaskQueueFamily("ns-id", "test-tq")
	require.NoError(t, err)
	ns := namespace.NewLocalNamespaceForTest(&persistencespb.NamespaceInfo{Name: "test-namespace"}, nil, "active")

	hook := newTestFactory(true, true).Create(&hooks.TaskHookFactoryCreateDetails{
		Namespace: ns,
		Partition: family.TaskQueue(enumspb.TASK_QUEUE_TYPE_WORKFLOW).StickyPartition(testStickyQueue),
	})
	require.NotNil(t, hook)
	impl := hook.(*taskHookImpl)
	require.True(t, impl.isSticky)
	require.Equal(t, testStickyQueue, impl.stickyQueueName)
	require.Equal(t, "test-tq", impl.taskQueueName)
	require.Equal(t, enumspb.TASK_QUEUE_TYPE_WORKFLOW, impl.taskQueueType)

	normal := newTestFactory(true, true).Create(&hooks.TaskHookFactoryCreateDetails{
		Namespace: ns,
		Partition: family.TaskQueue(enumspb.TASK_QUEUE_TYPE_WORKFLOW).RootPartition(),
	})
	require.NotNil(t, normal)
	require.False(t, normal.(*taskHookImpl).isSticky)

	require.Nil(t, newTestFactory(false, true).Create(&hooks.TaskHookFactoryCreateDetails{
		Namespace: ns,
		Partition: family.TaskQueue(enumspb.TASK_QUEUE_TYPE_WORKFLOW).StickyPartition(testStickyQueue),
	}), "disabled namespace gets no hook, even with sessions enabled")
}

// With workercontroller.session.enabled off, sticky partitions get no hook, as before session WCIs.
func TestCreate_StickyPartitionSessionDisabled(t *testing.T) {
	family, err := tqid.NewTaskQueueFamily("ns-id", "test-tq")
	require.NoError(t, err)
	ns := namespace.NewLocalNamespaceForTest(&persistencespb.NamespaceInfo{Name: "test-namespace"}, nil, "active")
	factory := newTestFactory(true, false)

	require.Nil(t, factory.Create(&hooks.TaskHookFactoryCreateDetails{
		Namespace: ns,
		Partition: family.TaskQueue(enumspb.TASK_QUEUE_TYPE_WORKFLOW).StickyPartition(testStickyQueue),
	}))
	normal := factory.Create(&hooks.TaskHookFactoryCreateDetails{
		Namespace: ns,
		Partition: family.TaskQueue(enumspb.TASK_QUEUE_TYPE_WORKFLOW).RootPartition(),
	})
	require.NotNil(t, normal)
	require.False(t, normal.(*taskHookImpl).isSticky)
}

func TestProcessTaskAdd_StickySessionSignalsWithStart(t *testing.T) {
	client := &fakeSessionHookClient{}
	hook, handler := newTestStickyHook(t, client)
	capture := handler.StartCapture()
	defer handler.StopCapture(capture)

	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", false))

	require.Len(t, client.sessionCalls, 1)
	call := client.sessionCalls[0]
	require.Equal(t, "test-deployment", call.version.GetDeploymentName())
	require.Equal(t, "build-1", call.version.GetBuildId())
	require.Equal(t, &iface.WorkerControllerInstanceSessionArgs{
		SessionID:          "session-1",
		SessionQueue:       testStickyQueue,
		SessionNormalQueue: "test-tq",
	}, call.session)
	require.Equal(t, &iface.SignalTaskAddRequest{
		TaskQueueName:               testStickyQueue,
		TaskQueueType:               enumspb.TASK_QUEUE_TYPE_WORKFLOW,
		NoSyncMatchSignalsSinceLast: 1,
	}, call.request)
	require.Zero(t, client.existsCalls, "session path skips the existence check")
	require.Zero(t, client.signalCalls)
	require.Zero(t, countMetric(capture.Snapshot(), wcimetrics.TaskMatchErrorCount.Name()))
}

func TestProcessTaskAdd_StickySessionSyncOnlyBatchIsSent(t *testing.T) {
	client := &fakeSessionHookClient{}
	hook, _ := newTestStickyHook(t, client)

	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", true))

	require.Len(t, client.sessionCalls, 1)
	require.True(t, client.sessionCalls[0].request.IsSyncMatch)
	require.Equal(t, 1, client.sessionCalls[0].request.SyncMatchSignalsSinceLast)
	require.Zero(t, client.sessionCalls[0].request.NoSyncMatchSignalsSinceLast)
}

// Every no-sync session task is sent right away with a count of 1, even inside the no-sync batching interval.
func TestProcessTaskAdd_StickySessionNoSyncNotBatched(t *testing.T) {
	client := &fakeSessionHookClient{}
	hook, _ := newTestStickyHook(t, client)

	const n = 5
	for range n {
		hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", false))
	}

	require.Len(t, client.sessionCalls, n)
	sum := 0
	for _, call := range client.sessionCalls {
		require.Equal(t, 1, call.request.NoSyncMatchSignalsSinceLast)
		require.Zero(t, call.request.SyncMatchSignalsSinceLast)
		require.False(t, call.request.IsSyncMatch)
		sum += call.request.NoSyncMatchSignalsSinceLast
	}
	require.Equal(t, n, sum)
	id := GenerateSessionWorkerControllerInstanceWorkflowID("test-deployment", "build-1", "session-1")
	require.Zero(t, hook.lastSignalDetails[id].noSyncMatchCount, "no no-sync count is held")
}

// Sync-only session tasks are still batched over the sync-match interval.
func TestProcessTaskAdd_StickySessionSyncOnlyBatched(t *testing.T) {
	client := &fakeSessionHookClient{}
	hook, _ := newTestStickyHook(t, client)

	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", true))
	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", true))
	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", true))

	require.Len(t, client.sessionCalls, 1)
	require.Equal(t, 1, client.sessionCalls[0].request.SyncMatchSignalsSinceLast)
	id := GenerateSessionWorkerControllerInstanceWorkflowID("test-deployment", "build-1", "session-1")
	require.Equal(t, 2, hook.lastSignalDetails[id].syncMatchCount, "later sync-only adds are held")
}

// Held sync-match counts ride on the next no-sync signal and are not sent again.
func TestProcessTaskAdd_StickySessionNoSyncCarriesHeldSyncCount(t *testing.T) {
	client := &fakeSessionHookClient{}
	hook, _ := newTestStickyHook(t, client)

	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", true))  // sent
	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", true))  // held
	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", true))  // held
	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", false)) // sent with the held sync count
	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", false)) // sent, nothing held
	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", true))  // held: the no-sync send restarted the sync interval

	require.Len(t, client.sessionCalls, 3)
	require.Equal(t, 1, client.sessionCalls[0].request.SyncMatchSignalsSinceLast)
	require.Equal(t, &iface.SignalTaskAddRequest{
		TaskQueueName:               testStickyQueue,
		TaskQueueType:               enumspb.TASK_QUEUE_TYPE_WORKFLOW,
		NoSyncMatchSignalsSinceLast: 1,
		SyncMatchSignalsSinceLast:   2,
	}, client.sessionCalls[1].request)
	require.Equal(t, 1, client.sessionCalls[2].request.NoSyncMatchSignalsSinceLast)
	require.Zero(t, client.sessionCalls[2].request.SyncMatchSignalsSinceLast, "held sync count is sent once")

	totalSync := 0
	for _, call := range client.sessionCalls {
		totalSync += call.request.SyncMatchSignalsSinceLast
	}
	require.Equal(t, 3, totalSync)
	id := GenerateSessionWorkerControllerInstanceWorkflowID("test-deployment", "build-1", "session-1")
	require.Equal(t, 1, hook.lastSignalDetails[id].syncMatchCount)
}

// Sessions on the same sticky partition have independent batches.
func TestProcessTaskAdd_StickySessionsIndependent(t *testing.T) {
	client := &fakeSessionHookClient{}
	hook, _ := newTestStickyHook(t, client)

	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", true))  // sent
	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", true))  // held for session-1
	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-2", false)) // sent, doesn't take session-1's count
	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-2", false))
	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", false)) // sent with session-1's held count

	require.Len(t, client.sessionCalls, 4)
	require.Equal(t, "session-1", client.sessionCalls[0].session.SessionID)
	for _, call := range client.sessionCalls[1:3] {
		require.Equal(t, "session-2", call.session.SessionID)
		require.Equal(t, 1, call.request.NoSyncMatchSignalsSinceLast)
		require.Zero(t, call.request.SyncMatchSignalsSinceLast)
	}
	require.Equal(t, "session-1", client.sessionCalls[3].session.SessionID)
	require.Equal(t, 1, client.sessionCalls[3].request.NoSyncMatchSignalsSinceLast)
	require.Equal(t, 1, client.sessionCalls[3].request.SyncMatchSignalsSinceLast)
}

// The version path still batches no-sync tasks: a second add inside the no-sync interval is held.
func TestProcessTaskAdd_VersionPathNoSyncStillBatched(t *testing.T) {
	client := &fakeHookClient{exists: true}
	hook, _ := newTestHook(t, client)

	hook.ProcessTaskAdd(t.Context(), &hooks.TaskAddHookDetails{DeploymentVersion: testVersion()})
	hook.ProcessTaskAdd(t.Context(), &hooks.TaskAddHookDetails{DeploymentVersion: testVersion()})

	require.Equal(t, 1, client.signalCalls)
	require.Equal(t, 1, hook.lastSignalDetails[GenerateWorkerControllerInstanceWorkflowID(testVersion())].noSyncMatchCount)
}

func TestProcessTaskAdd_StickyIgnored(t *testing.T) {
	tests := []struct {
		name  string
		event *hooks.TaskAddHookDetails
	}{
		{name: "no_session_options", event: &hooks.TaskAddHookDetails{DeploymentVersion: testVersion()}},
		{name: "empty_stable_identity", event: sessionTaskAdd("", false)},
		{name: "unversioned", event: &hooks.TaskAddHookDetails{
			SingleSessionOptions: hooks.SingleSessionOptions{WorkerStableIdentity: "session-1"},
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeSessionHookClient{}
			hook, _ := newTestStickyHook(t, client)

			hook.ProcessTaskAdd(t.Context(), tc.event)

			require.Empty(t, client.sessionCalls)
			require.Zero(t, client.existsCalls)
			require.Zero(t, client.signalCalls)
			require.Empty(t, hook.lastSignalDetails)
		})
	}
}

func TestProcessTaskAdd_NamespaceActiveCheck(t *testing.T) {
	const thisCluster, otherCluster = "cluster-a", "cluster-b"
	globalNamespace := func(activeCluster string) *namespace.Namespace {
		return namespace.NewGlobalNamespaceForTest(
			&persistencespb.NamespaceInfo{Id: "ns-id", Name: "test-namespace"},
			nil,
			&persistencespb.NamespaceReplicationConfig{ActiveClusterName: activeCluster, Clusters: []string{thisCluster, otherCluster}},
			1,
		)
	}

	tests := []struct {
		name          string
		current       *namespace.Namespace
		lookupErr     error
		wantSignal    int
		wantNotActive int
	}{
		{name: "active_here_signals", current: globalNamespace(thisCluster), wantSignal: 1},
		{name: "passive_here_skips", current: globalNamespace(otherCluster), wantNotActive: 1},
		{name: "lookup_error_signals", lookupErr: errors.New("unavailable"), wantSignal: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			nsRegistry := namespace.NewMockRegistry(ctrl)
			nsRegistry.EXPECT().GetNamespaceByID(namespace.ID("ns-id")).Return(tc.current, tc.lookupErr)
			clusterMetadata := cluster.NewMockMetadata(ctrl)
			clusterMetadata.EXPECT().GetCurrentClusterName().Return(thisCluster).AnyTimes()

			client := &fakeHookClient{exists: true}
			hook, handler := newTestHook(t, client)
			hook.namespace = globalNamespace(thisCluster)
			hook.nsRegistry = nsRegistry
			hook.clusterMetadata = clusterMetadata

			capture := handler.StartCapture()
			defer handler.StopCapture(capture)

			hook.ProcessTaskAdd(t.Context(), &hooks.TaskAddHookDetails{
				DeploymentVersion: &deploymentpb.WorkerDeploymentVersion{
					DeploymentName: "test-deployment",
					BuildId:        "build-1",
				},
			})

			snapshot := capture.Snapshot()
			require.Equal(t, tc.wantSignal, client.signalCalls, "signal calls")
			require.Equal(t, tc.wantSignal, client.existsCalls, "exists checks only run when signaling")
			require.Equal(t, tc.wantNotActive, countMetric(snapshot, wcimetrics.TaskAddNamespaceNotActiveCount.Name()),
				"namespace-not-active count")
			require.Zero(t, countMetric(snapshot, wcimetrics.TaskMatchErrorCount.Name()))
		})
	}
}

func TestProcessTaskAdd_NonStickyIgnoresSessionOptions(t *testing.T) {
	client := &fakeSessionHookClient{fakeHookClient: fakeHookClient{exists: true}}
	hook, _ := newTestHook(t, client)

	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", false))

	require.Equal(t, 1, client.existsCalls)
	require.Equal(t, 1, client.signalCalls)
	require.Empty(t, client.sessionCalls)
}

func TestProcessTaskAdd_StickySessionErrors(t *testing.T) {
	busy := &serviceerror.ResourceExhausted{
		Cause:   enumspb.RESOURCE_EXHAUSTED_CAUSE_BUSY_WORKFLOW,
		Scope:   enumspb.RESOURCE_EXHAUSTED_SCOPE_NAMESPACE,
		Message: "Workflow is busy.",
	}
	tests := []struct {
		name          string
		err           error
		wantBusy      int
		wantCanceled  int
		wantError     int
		wantNotActive int
	}{
		{name: "busy_workflow", err: serviceerror.FromStatus(serviceerror.ToStatus(busy)), wantBusy: 1},
		{name: "context_canceled", err: context.Canceled, wantCanceled: 1},
		{name: "unrelated_error", err: serviceerror.NewUnavailable("history unavailable"), wantError: 1},
		{name: "namespace_not_active", err: serviceerror.NewNamespaceNotActive("test-namespace", "cluster-b", "cluster-a"), wantNotActive: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeSessionHookClient{sessionErr: tc.err}
			hook, handler := newTestStickyHook(t, client)
			capture := handler.StartCapture()
			defer handler.StopCapture(capture)

			hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", false))

			snapshot := capture.Snapshot()
			require.Equal(t, tc.wantBusy, countMetric(snapshot, wcimetrics.WorkflowBusyCount.Name()))
			require.Equal(t, tc.wantCanceled, countMetric(snapshot, wcimetrics.TaskAddContextCanceledCount.Name()))
			require.Equal(t, tc.wantError, countMetric(snapshot, wcimetrics.TaskMatchErrorCount.Name()))
			require.Equal(t, tc.wantNotActive, countMetric(snapshot, wcimetrics.TaskAddNamespaceNotActiveCount.Name()))
			for _, recs := range snapshot {
				for _, r := range recs {
					require.Equal(t, wcimetrics.SessionTagValueTrue, r.Tags[wcimetrics.SessionTagName])
				}
			}
		})
	}
}

func TestProcessTaskAdd_StickySessionDisabledNamespace(t *testing.T) {
	client := &fakeSessionHookClient{}
	hook, _ := newTestStickyHook(t, client)
	// workercontroller.enabled=false wins over workercontroller.session.enabled.
	hook.dc = testHookDC(false, true)

	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", false))

	require.Empty(t, client.sessionCalls)
	require.Zero(t, client.existsCalls)
	require.Zero(t, client.signalCalls)
}

// Turning workercontroller.session.enabled off takes effect on an already created sticky hook.
func TestProcessTaskAdd_StickySessionFlagOff(t *testing.T) {
	client := &fakeSessionHookClient{}
	hook, _ := newTestStickyHook(t, client)
	hook.dc = testHookDC(true, false)

	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", false))
	hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", true))

	require.Empty(t, client.sessionCalls)
	require.Zero(t, client.existsCalls)
	require.Zero(t, client.signalCalls)
	require.Empty(t, hook.lastSignalDetails)
}

// The version path is the same with the session flag on or off, and its metrics carry no session tag.
func TestProcessTaskAdd_VersionPathIndependentOfSessionFlag(t *testing.T) {
	for _, sessionEnabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("session_enabled=%v", sessionEnabled), func(t *testing.T) {
			client := &fakeSessionHookClient{fakeHookClient: fakeHookClient{exists: true, signaledError: serviceerror.NewUnavailable("history unavailable")}}
			hook, handler := newTestHook(t, client)
			hook.dc = testHookDC(true, sessionEnabled)
			capture := handler.StartCapture()
			defer handler.StopCapture(capture)

			hook.ProcessTaskAdd(t.Context(), sessionTaskAdd("session-1", false))

			require.Empty(t, client.sessionCalls)
			require.Equal(t, 1, client.existsCalls)
			require.Equal(t, 1, client.signalCalls)
			snapshot := capture.Snapshot()
			require.Equal(t, 1, countMetric(snapshot, wcimetrics.TaskMatchErrorCount.Name()))
			for _, recs := range snapshot {
				for _, r := range recs {
					require.NotContains(t, r.Tags, wcimetrics.SessionTagName)
				}
			}
		})
	}
}

// LoadedSingleSessionQueues is a gauge: each signal carries the value from the task add that sends it.
func TestProcessTaskAdd_VersionPathLoadedSingleSessionQueues(t *testing.T) {
	client := &fakeHookClient{exists: true}
	hook, _ := newTestHook(t, client)
	id := GenerateWorkerControllerInstanceWorkflowID(testVersion())

	hook.ProcessTaskAdd(t.Context(), &hooks.TaskAddHookDetails{DeploymentVersion: testVersion(), LoadedSingleSessionQueues: 3}) // sent
	hook.ProcessTaskAdd(t.Context(), &hooks.TaskAddHookDetails{DeploymentVersion: testVersion(), LoadedSingleSessionQueues: 5}) // held
	hook.lastSignalDetails[id].timestamp = time.Time{}                                                                          // make the batch due
	hook.ProcessTaskAdd(t.Context(), &hooks.TaskAddHookDetails{DeploymentVersion: testVersion(), LoadedSingleSessionQueues: 7}) // sent

	require.Len(t, client.signalRequests, 2)
	require.Equal(t, int64(3), client.signalRequests[0].LoadedSingleSessionQueues)
	require.Equal(t, 2, client.signalRequests[1].NoSyncMatchSignalsSinceLast)
	require.Equal(t, int64(7), client.signalRequests[1].LoadedSingleSessionQueues, "batched signal carries the latest value, not a sum")
}

func TestProcessTaskAdd_VersionPathLoadedSingleSessionQueuesAbsent(t *testing.T) {
	client := &fakeHookClient{exists: true}
	hook, _ := newTestHook(t, client)

	hook.ProcessTaskAdd(t.Context(), &hooks.TaskAddHookDetails{DeploymentVersion: testVersion()})

	require.Len(t, client.signalRequests, 1)
	require.Zero(t, client.signalRequests[0].LoadedSingleSessionQueues)
}

func TestProcessTaskAdd_StickySessionLoadedSingleSessionQueues(t *testing.T) {
	client := &fakeSessionHookClient{}
	hook, _ := newTestStickyHook(t, client)
	add := func(isSyncMatch bool, loaded int64) {
		event := sessionTaskAdd("session-1", isSyncMatch)
		event.LoadedSingleSessionQueues = loaded
		hook.ProcessTaskAdd(t.Context(), event)
	}

	add(true, 4)  // sync-only: sent (first batch)
	add(true, 6)  // sync-only: held
	add(false, 8) // no-sync: sent right away with the held sync count
	add(false, 2) // no-sync: sent right away
	add(false, 0) // absent value

	require.Len(t, client.sessionCalls, 4)
	require.Equal(t, int64(4), client.sessionCalls[0].request.LoadedSingleSessionQueues)
	require.Equal(t, 1, client.sessionCalls[1].request.SyncMatchSignalsSinceLast)
	require.Equal(t, int64(8), client.sessionCalls[1].request.LoadedSingleSessionQueues, "latest value, not the held task's")
	require.Equal(t, int64(2), client.sessionCalls[2].request.LoadedSingleSessionQueues)
	require.Zero(t, client.sessionCalls[3].request.LoadedSingleSessionQueues)
}

// Signals from hooks that predate the field decode as 0, and 0 is omitted on the wire.
func TestSignalTaskAddRequest_LoadedSingleSessionQueuesJSON(t *testing.T) {
	var old iface.SignalTaskAddRequest
	require.NoError(t, json.Unmarshal([]byte(`{"task_queue_name":"tq","task_queue_type":1,"is_sync_match":false,"no_sync_match_signals_batched":1}`), &old))
	require.Zero(t, old.LoadedSingleSessionQueues)
	require.Equal(t, 1, old.NoSyncMatchSignalsSinceLast)

	encoded, err := json.Marshal(iface.SignalTaskAddRequest{TaskQueueName: "tq"})
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "loaded_single_session_queues")

	encoded, err = json.Marshal(iface.SignalTaskAddRequest{TaskQueueName: "tq", LoadedSingleSessionQueues: 42})
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"loaded_single_session_queues":42`)
	var decoded iface.SignalTaskAddRequest
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Equal(t, int64(42), decoded.LoadedSingleSessionQueues)
}
