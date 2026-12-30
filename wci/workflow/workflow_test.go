package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	sdkworkflow "go.temporal.io/sdk/workflow"
	"go.temporal.io/server/common/sdk"
)

func requireApplicationErrorType(t *testing.T, err error, wantType string) {
	t.Helper()

	require.Error(t, err)
	var appErr *temporal.ApplicationError
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, wantType, appErr.Type())
}

func requireWorkerControllerDisabledError(t *testing.T, err error) {
	t.Helper()

	requireApplicationErrorType(t, err, iface.ErrFailedPrecondition)
	require.Contains(t, err.Error(), errWorkerControllerDisabledMessage)
}

// TestDeleteInstanceCancelsPendingTimer covers the race this fix targets: a delete
// arrives (explicitly via DeleteWorkerControllerInstance, or implicitly via an
// UpdateWorkerControllerInstance that removes the last scaling group) while the
// stats-pull timer is still pending. Before CancelTimersOnDeleteVersion, the main
// select loop has no way to notice the delete until that timer fires on its own, so
// PullStats still runs at least once after deletion. At CancelTimersOnDeleteVersion,
// markDeleted cancels the shared timer context, so the pending timer future resolves
// immediately, wakes the loop, and the workflow returns without PullStats ever firing.
func TestDeleteInstanceCancelsPendingTimer(t *testing.T) {
	scalingConfigPayload, err := sdk.PreferProtoDataConverter.ToPayload(iface.ScalingAlgorithmConfig{})
	require.NoError(t, err)
	computeConfigPayload, err := sdk.PreferProtoDataConverter.ToPayload(map[string]any{})
	require.NoError(t, err)

	tests := []struct {
		name              string
		useTimerSelector  bool
		workflowVersion   WorkerControllerInstanceWorkflowVersion
		wantPullStatsCall bool
		// wantPromptCompletion distinguishes the fix from the empty-spec short-circuit
		// in pullStatsAndUpdate: for the implicit-delete path, that short-circuit alone
		// already keeps PullStats from firing regardless of this fix, since the update
		// also empties d.State.Spec.ScalingGroupSpecs. So the fix's effect there is only
		// observable as completion timing, not as a PullStats call/no-call difference.
		wantPromptCompletion bool
		updateName           string
		updateArgs           any
	}{
		{
			name:                 "explicit delete, pre-fix version leaves the timer pending; PullStats still fires once after delete",
			workflowVersion:      SignalVersionWorkflowVersion,
			wantPullStatsCall:    true,
			wantPromptCompletion: false,
			updateName:           iface.DeleteWorkerControllerInstance,
			updateArgs:           &iface.DeleteWorkerControllerInstanceRequest{},
		},
		{
			name:                 "explicit delete, fixed version cancels the pending timer; PullStats never fires after delete",
			workflowVersion:      CancelTimersOnDeleteVersion,
			wantPullStatsCall:    false,
			wantPromptCompletion: true,
			updateName:           iface.DeleteWorkerControllerInstance,
			updateArgs:           &iface.DeleteWorkerControllerInstanceRequest{},
		},
		{
			name:                 "implicit delete (last scaling group removed), pre-fix version waits out the pending timer before completing",
			workflowVersion:      SignalVersionWorkflowVersion,
			wantPullStatsCall:    false,
			wantPromptCompletion: false,
			updateName:           iface.UpdateWorkerControllerInstance,
			updateArgs:           &iface.UpdateWorkerControllerInstanceRequest{RemoveScalingGroups: []string{"workflow"}},
		},
		{
			name:                 "implicit delete (last scaling group removed), fixed version cancels the pending timer and completes promptly",
			workflowVersion:      CancelTimersOnDeleteVersion,
			wantPullStatsCall:    false,
			wantPromptCompletion: true,
			updateName:           iface.UpdateWorkerControllerInstance,
			updateArgs:           &iface.UpdateWorkerControllerInstanceRequest{RemoveScalingGroups: []string{"workflow"}},
		},
		// The timer selector loop wakes on the delete flag directly, without needing the timer cancelled.
		{
			name:                 "timer selector, explicit delete completes promptly; PullStats never fires after delete",
			useTimerSelector:     true,
			workflowVersion:      CancelTimersOnDeleteVersion,
			wantPullStatsCall:    false,
			wantPromptCompletion: true,
			updateName:           iface.DeleteWorkerControllerInstance,
			updateArgs:           &iface.DeleteWorkerControllerInstanceRequest{},
		},
		{
			name:                 "timer selector, implicit delete (last scaling group removed) completes promptly",
			useTimerSelector:     true,
			workflowVersion:      CancelTimersOnDeleteVersion,
			wantPullStatsCall:    false,
			wantPromptCompletion: true,
			updateName:           iface.UpdateWorkerControllerInstance,
			updateArgs:           &iface.UpdateWorkerControllerInstanceRequest{RemoveScalingGroups: []string{"workflow"}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			activities := NewActivities(nil, nil, nil, nil, nil, nil, nil)
			args := &iface.WorkerControllerInstanceWorkflowArgs{
				NamespaceName:  "test-namespace",
				DeploymentName: "test-deployment",
				BuildId:        "test-build",
				State: &iface.WorkerControllerInstanceLocalState{
					Spec: &iface.WorkerControllerInstanceSpec{
						ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{
							"workflow": newTestScalingGroupSpec(enumspb.TASK_QUEUE_TYPE_WORKFLOW, scalingConfigPayload, computeConfigPayload),
						},
					},
				},
			}

			// Mirrors how wci/workercomponent/component.go wires Workflow, but pins
			// the version directly instead of reading it from dynamic config.
			testWorkflow := func(ctx sdkworkflow.Context, args *iface.WorkerControllerInstanceWorkflowArgs) error {
				return Workflow(ctx,
					func() WorkerControllerInstanceWorkflowVersion { return tc.workflowVersion },
					func() bool { return true },
					func() int { return 100 },
					func() time.Duration { return periodicValidationInterval },
					args, activities)
			}

			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			env.RegisterWorkflow(testWorkflow)
			timerSelectorVersion := sdkworkflow.DefaultVersion
			if tc.useTimerSelector {
				timerSelectorVersion = 1
			}
			env.OnGetVersion(timerSelectorPatch, sdkworkflow.DefaultVersion, 1).Return(timerSelectorVersion)

			pullStatsCalled := false
			env.OnActivity(activities.PullStats, mock.Anything, mock.Anything).
				Return(&PullStatsActivityResponse{NextPollSeconds: uint32(maxPollInterval.Seconds())}, nil).
				Run(func(mock.Arguments) { pullStatsCalled = true })

			env.RegisterDelayedCallback(func() {
				env.UpdateWorkflowNoRejection(tc.updateName, "update-1", t, tc.updateArgs)
			}, time.Millisecond)

			startTime := env.Now()
			env.ExecuteWorkflow(testWorkflow, args)
			elapsed := env.Now().Sub(startTime)

			require.True(t, env.IsWorkflowCompleted())
			require.NoError(t, env.GetWorkflowError())
			require.Equal(t, tc.wantPullStatsCall, pullStatsCalled)
			if tc.wantPromptCompletion {
				require.Less(t, elapsed, time.Second, "expected the workflow to complete promptly after delete, without waiting out the pending timer")
			} else {
				require.GreaterOrEqual(t, elapsed, maxPollInterval, "expected the workflow to wait out the pending stats-pull timer before completing")
			}
		})
	}
}

type enabledTestEnv struct {
	env          *testsuite.TestWorkflowEnvironment
	testWorkflow func(sdkworkflow.Context, *iface.WorkerControllerInstanceWorkflowArgs) error
	args         *iface.WorkerControllerInstanceWorkflowArgs

	validateSpec func(*ValidateSpecRequest) (*ValidateSpecActivityResponse, error)

	pullStatsCalled          bool
	validateSpecCalled       bool
	validateSpecRequests     []*ValidateSpecRequest
	handleTaskAddSignalCalls int
}

// enabledTestRunTimeout bounds the simulated run so a regression that keeps the
// workflow alive (e.g. the delete handler failing) fails the test instead of
// spinning forever on the re-armed poll timer. It must exceed the longest span any
// test below simulates.
const enabledTestRunTimeout = 2 * periodicValidationInterval

// Create a new env for testing workercontroller.enabled behavior
func newEnabledTestEnv(t *testing.T, workflowVersion WorkerControllerInstanceWorkflowVersion, enabled bool) *enabledTestEnv {
	t.Helper()

	scalingConfigPayload, err := sdk.PreferProtoDataConverter.ToPayload(iface.ScalingAlgorithmConfig{})
	require.NoError(t, err)
	computeConfigPayload, err := sdk.PreferProtoDataConverter.ToPayload(map[string]any{})
	require.NoError(t, err)

	// A real scaling algorithm type so the spec survives Validate() on the update path.
	spec := newTestScalingGroupSpec(enumspb.TASK_QUEUE_TYPE_WORKFLOW, scalingConfigPayload, computeConfigPayload)
	spec.Scaling.ScalingAlgorithm = iface.ScalingAlgorithmNoSync

	h := &enabledTestEnv{
		args: &iface.WorkerControllerInstanceWorkflowArgs{
			NamespaceName:  "test-namespace",
			DeploymentName: "test-deployment",
			BuildId:        "test-build",
			State: &iface.WorkerControllerInstanceLocalState{
				Spec: &iface.WorkerControllerInstanceSpec{
					ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{"workflow": spec},
				},
			},
		},
	}

	activities := NewActivities(nil, nil, nil, nil, nil, nil, nil)
	h.testWorkflow = func(ctx sdkworkflow.Context, args *iface.WorkerControllerInstanceWorkflowArgs) error {
		return Workflow(ctx,
			func() WorkerControllerInstanceWorkflowVersion { return workflowVersion },
			func() bool { return enabled },
			func() int { return 100 },
			func() time.Duration { return periodicValidationInterval },
			args, activities)
	}

	var suite testsuite.WorkflowTestSuite
	h.env = suite.NewTestWorkflowEnvironment()
	h.env.SetWorkflowRunTimeout(enabledTestRunTimeout)
	h.env.RegisterWorkflow(h.testWorkflow)
	// The timer selector loop CaNs as soon as an update lands, before these tests' follow-up delete.
	h.env.OnGetVersion(timerSelectorPatch, sdkworkflow.DefaultVersion, 1).Return(sdkworkflow.DefaultVersion)

	// Track when each mock activity is called
	h.env.OnActivity(activities.PullStats, mock.Anything, mock.Anything).
		Return(&PullStatsActivityResponse{NextPollSeconds: uint32(maxPollInterval.Seconds())}, nil).
		Run(func(mock.Arguments) { h.pullStatsCalled = true })
	h.env.OnActivity(activities.ValidateSpec, mock.Anything, mock.Anything).
		Return(func(_ context.Context, req *ValidateSpecRequest) (*ValidateSpecActivityResponse, error) {
			h.validateSpecCalled = true
			h.validateSpecRequests = append(h.validateSpecRequests, req)
			if h.validateSpec != nil {
				return h.validateSpec(req)
			}
			return &ValidateSpecActivityResponse{}, nil
		})
	h.env.OnActivity(activities.InvokeWorkersToRegisterTaskQueues, mock.Anything, mock.Anything).
		Return(&InvokeWorkersToRegisterTaskQueuesResponse{}, nil)
	h.env.OnActivity(activities.HandleTaskAddSignal, mock.Anything, mock.Anything).
		Return(&HandleTaskAddSignalActivityResponse{}, nil).
		Run(func(mock.Arguments) { h.handleTaskAddSignalCalls++ })

	// Validation-status signals to the version workflow are a side effect of the
	// paths under test, not the subject of them.
	h.env.OnSignalExternalWorkflow(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(nil)

	return h
}

func (h *enabledTestEnv) sendUpdate(at time.Duration, name, id string, args any, outcome *error) {
	h.env.RegisterDelayedCallback(func() {
		h.env.UpdateWorkflow(name, id, &testsuite.TestUpdateCallback{
			OnReject:   func(err error) { *outcome = err },
			OnAccept:   func() {},
			OnComplete: func(_ any, err error) { *outcome = err },
		}, args)
	}, at)
}

// Test that the version workflow's Update handlers respond to workercontroller.enabled as expected.
// Delete is allowed to proceed even if disabled, the others should no-op.
func TestVersionWorkflow_UpdateHandlersGatedOnEnabled(t *testing.T) {
	updateArgs := &iface.UpdateWorkerControllerInstanceRequest{
		UpsertScalingGroups: map[string]iface.ScalingGroupSpecUpdate{
			"test": {Spec: iface.ScalingGroupSpec{
				TaskTypes: []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_ACTIVITY},
				Compute:   iface.ComputeProviderSpec{ProviderType: iface.ComputeProviderTypeTestWorkerSet},
			}},
		},
	}

	tests := []struct {
		name                   string
		workflowVersion        WorkerControllerInstanceWorkflowVersion
		enabled                bool
		updateName             string
		updateArgs             any
		wantDisabledErr        bool
		wantValidateSpecCalled bool
	}{
		{
			name:            "update instance is rejected when disabled",
			workflowVersion: CheckWorkerControllerEnabledVersion,
			enabled:         false,
			updateName:      iface.UpdateWorkerControllerInstance,
			updateArgs:      updateArgs,
			wantDisabledErr: true,
		},
		{
			name:                   "update instance proceeds when enabled",
			workflowVersion:        CheckWorkerControllerEnabledVersion,
			enabled:                true,
			updateName:             iface.UpdateWorkerControllerInstance,
			updateArgs:             updateArgs,
			wantValidateSpecCalled: true,
		},
		{
			name:                   "update instance ignores the flag before the gated version",
			workflowVersion:        CancelTimersOnDeleteVersion,
			enabled:                false,
			updateName:             iface.UpdateWorkerControllerInstance,
			updateArgs:             updateArgs,
			wantValidateSpecCalled: true,
		},
		{
			name:            "validate spec is rejected when disabled",
			workflowVersion: CheckWorkerControllerEnabledVersion,
			enabled:         false,
			updateName:      iface.ValidateWorkerControllerInstanceSpec,
			updateArgs:      &iface.ValidateSpecRequest{},
			wantDisabledErr: true,
		},
		{
			name:                   "validate spec proceeds when enabled",
			workflowVersion:        CheckWorkerControllerEnabledVersion,
			enabled:                true,
			updateName:             iface.ValidateWorkerControllerInstanceSpec,
			updateArgs:             &iface.ValidateSpecRequest{},
			wantValidateSpecCalled: true,
		},
		{
			name:                   "validate spec ignores the flag before the gated version",
			workflowVersion:        CancelTimersOnDeleteVersion,
			enabled:                false,
			updateName:             iface.ValidateWorkerControllerInstanceSpec,
			updateArgs:             &iface.ValidateSpecRequest{},
			wantValidateSpecCalled: true,
		},
		{
			// Ungated on purpose: cleanup must still work in a disabled namespace.
			name:            "delete instance still succeeds when disabled",
			workflowVersion: CheckWorkerControllerEnabledVersion,
			enabled:         false,
			updateName:      iface.DeleteWorkerControllerInstance,
			updateArgs:      &iface.DeleteWorkerControllerInstanceRequest{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newEnabledTestEnv(t, tc.workflowVersion, tc.enabled)

			var updateErr error
			h.sendUpdate(time.Millisecond, tc.updateName, "update-1", tc.updateArgs, &updateErr)
			if tc.updateName != iface.DeleteWorkerControllerInstance {
				// delete the entity so the workflow ends cleanly instead of timing out of CaN'ing
				var deleteErr error
				h.sendUpdate(2*time.Millisecond, iface.DeleteWorkerControllerInstance, "delete-1", &iface.DeleteWorkerControllerInstanceRequest{}, &deleteErr)
			}

			h.env.ExecuteWorkflow(h.testWorkflow, h.args)

			require.True(t, h.env.IsWorkflowCompleted())
			require.NoError(t, h.env.GetWorkflowError())
			if tc.wantDisabledErr {
				requireWorkerControllerDisabledError(t, updateErr)
			} else {
				require.NoError(t, updateErr)
			}
			require.Equal(t, tc.wantValidateSpecCalled, h.validateSpecCalled)
		})
	}
}

// Updates and dry runs with changes skip provider validation for groups they don't modify; a dry run without changes skips none.
func TestVersionWorkflow_ValidateSpecSkipsGroupsWithoutProviderChanges(t *testing.T) {
	newGroup := iface.ScalingGroupSpec{
		TaskTypes: []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_ACTIVITY},
		Compute:   iface.ComputeProviderSpec{ProviderType: iface.ComputeProviderTypeTestWorkerSet},
	}
	changedConfig, err := sdk.PreferProtoDataConverter.ToPayload(map[string]any{"changed": true})
	require.NoError(t, err)
	storedConfig, err := sdk.PreferProtoDataConverter.ToPayload(map[string]any{})
	require.NoError(t, err)
	sameProvider := iface.ScalingGroupSpec{Compute: iface.ComputeProviderSpec{ProviderType: iface.ComputeProviderTypeTestWorkerSet, Config: storedConfig}}
	upsert := func(key string, spec iface.ScalingGroupSpec, mask ...string) map[string]iface.ScalingGroupSpecUpdate {
		return map[string]iface.ScalingGroupSpecUpdate{key: {Spec: spec, UpdateMask: mask}}
	}

	tests := []struct {
		name       string
		updateName string
		updateArgs any
		wantSkip   []string
	}{
		{
			name:       "update adding a group validates only the new one",
			updateName: iface.UpdateWorkerControllerInstance,
			updateArgs: &iface.UpdateWorkerControllerInstanceRequest{UpsertScalingGroups: upsert("test", newGroup)},
			wantSkip:   []string{"workflow"},
		},
		{
			name:       "update changing a group's compute provider validates it",
			updateName: iface.UpdateWorkerControllerInstance,
			updateArgs: &iface.UpdateWorkerControllerInstanceRequest{UpsertScalingGroups: upsert("workflow",
				iface.ScalingGroupSpec{Compute: iface.ComputeProviderSpec{Config: changedConfig}}, "provider.details")},
		},
		{
			name:       "update re-sending the same provider validates it",
			updateName: iface.UpdateWorkerControllerInstance,
			updateArgs: &iface.UpdateWorkerControllerInstanceRequest{UpsertScalingGroups: upsert("workflow",
				sameProvider, "provider.type", "provider.details")},
		},
		{
			name:       "update changing only task types validates no provider",
			updateName: iface.UpdateWorkerControllerInstance,
			updateArgs: &iface.UpdateWorkerControllerInstanceRequest{UpsertScalingGroups: upsert("workflow", newGroup, "task_queue_types")},
			wantSkip:   []string{"workflow"},
		},
		{
			name:       "update with an empty mask validates no provider",
			updateName: iface.UpdateWorkerControllerInstance,
			updateArgs: &iface.UpdateWorkerControllerInstanceRequest{UpsertScalingGroups: upsert("workflow", newGroup)},
			wantSkip:   []string{"workflow"},
		},
		{
			name:       "dry run without changes validates every group",
			updateName: iface.ValidateWorkerControllerInstanceSpec,
			updateArgs: &iface.ValidateSpecRequest{},
		},
		{
			name:       "dry run with changes validates only the new group",
			updateName: iface.ValidateWorkerControllerInstanceSpec,
			updateArgs: &iface.ValidateSpecRequest{UpsertScalingGroups: upsert("test", newGroup)},
			wantSkip:   []string{"workflow"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newEnabledTestEnv(t, CheckWorkerControllerEnabledVersion, true)

			var updateErr, deleteErr error
			h.sendUpdate(time.Millisecond, tc.updateName, "update-1", tc.updateArgs, &updateErr)
			h.sendUpdate(2*time.Millisecond, iface.DeleteWorkerControllerInstance, "delete-1", &iface.DeleteWorkerControllerInstanceRequest{}, &deleteErr)

			h.env.ExecuteWorkflow(h.testWorkflow, h.args)

			require.True(t, h.env.IsWorkflowCompleted())
			require.NoError(t, updateErr)
			require.Len(t, h.validateSpecRequests, 1)
			require.Equal(t, tc.wantSkip, h.validateSpecRequests[0].ScalingGroupsToSkipProviderValidation)
		})
	}
}

// Test that the version workflow's periodic tasks no-op when WCI is disabled
func TestVersionWorkflow_PeriodicTasksGatedOnEnabled(t *testing.T) {
	tests := []struct {
		name                   string
		workflowVersion        WorkerControllerInstanceWorkflowVersion
		enabled                bool
		wantPullStatsCalled    bool
		wantValidateSpecCalled bool
	}{
		{
			name:                   "disabled skips both periodic tasks",
			workflowVersion:        CheckWorkerControllerEnabledVersion,
			enabled:                false,
			wantPullStatsCalled:    false,
			wantValidateSpecCalled: false,
		},
		{
			name:                   "enabled runs both periodic tasks",
			workflowVersion:        CheckWorkerControllerEnabledVersion,
			enabled:                true,
			wantPullStatsCalled:    true,
			wantValidateSpecCalled: true,
		},
		{
			name:                   "pre-gate version runs both periodic tasks even when disabled",
			workflowVersion:        CancelTimersOnDeleteVersion,
			enabled:                false,
			wantPullStatsCalled:    true,
			wantValidateSpecCalled: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newEnabledTestEnv(t, tc.workflowVersion, tc.enabled)

			// Run past one periodic validation interval, which also covers several
			// stats-poll intervals, then delete to end the run.
			var deleteErr error
			h.sendUpdate(periodicValidationInterval+time.Minute, iface.DeleteWorkerControllerInstance, "delete-1", &iface.DeleteWorkerControllerInstanceRequest{}, &deleteErr)

			h.env.ExecuteWorkflow(h.testWorkflow, h.args)

			require.True(t, h.env.IsWorkflowCompleted())
			require.NoError(t, deleteErr)
			require.Equal(t, tc.wantPullStatsCalled, h.pullStatsCalled)
			require.Equal(t, tc.wantValidateSpecCalled, h.validateSpecCalled)
			for _, req := range h.validateSpecRequests {
				require.Nil(t, req.ScalingGroupsToSkipProviderValidation, "periodic validation validates every group")
			}
		})
	}
}

// When WCI is disabled, the no-sync-match signal handler should do nothing
func TestVersionWorkflow_TaskAddSignalGatedOnEnabled(t *testing.T) {
	tests := []struct {
		name            string
		workflowVersion WorkerControllerInstanceWorkflowVersion
		enabled         bool
		wantSignalCalls int
	}{
		{
			name:            "disabled drops the signal",
			workflowVersion: CheckWorkerControllerEnabledVersion,
			enabled:         false,
			wantSignalCalls: 0,
		},
		{
			name:            "enabled processes the signal",
			workflowVersion: CheckWorkerControllerEnabledVersion,
			enabled:         true,
			wantSignalCalls: 1,
		},
		{
			name:            "pre-gate version processes the signal even when disabled",
			workflowVersion: CancelTimersOnDeleteVersion,
			enabled:         false,
			wantSignalCalls: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newEnabledTestEnv(t, tc.workflowVersion, tc.enabled)

			signal := newTestSignalTaskAddEvent()
			h.env.RegisterDelayedCallback(func() {
				h.env.SignalWorkflow(iface.SignalTaskAdd, &signal)
			}, time.Millisecond)

			// don't bother cleaning up here, let the test env time out the workflow
			h.env.ExecuteWorkflow(h.testWorkflow, h.args)

			require.True(t, h.env.IsWorkflowCompleted())
			require.Equal(t, tc.wantSignalCalls, h.handleTaskAddSignalCalls)
		})
	}
}

var previousValidationTime = testValidationTime.Add(-6 * time.Hour)

func unscopedScalingGroupFinding(group string, run time.Time) iface.ConfigFinding {
	return iface.ConfigFinding{
		Severity:       iface.ConfigFindingSeverityWarning,
		Type:           iface.ConfigFindingTypeUnscopedScalingGroup,
		ScalingGroup:   group,
		Message:        group + ": no region_ids set",
		ValidationTime: run,
	}
}

func providerUnreachableScalingGroupFinding(group string, run time.Time) iface.ConfigFinding {
	return iface.ConfigFinding{
		Severity:       iface.ConfigFindingSeverityError,
		Type:           iface.ConfigFindingTypeProviderUnreachable,
		ScalingGroup:   group,
		Message:        group + ": compute provider is unreachable",
		ValidationTime: run,
	}
}

// storedValidationStatus is what an earlier run left behind: an unreachable group, and the same
// group unscoped. Both name a group the stored spec already has.
func storedValidationStatus() *iface.ValidationStatus {
	return &iface.ValidationStatus{
		LastValidationTime: previousValidationTime,
		Status:             iface.ValidationResultFailed,
		ErrMessage:         "workflow: compute provider is unreachable",
		Findings: []iface.ConfigFinding{
			providerUnreachableScalingGroupFinding("workflow", previousValidationTime),
			unscopedScalingGroupFinding("workflow", previousValidationTime),
		},
	}
}

func rejectsProviderUnreachable(req *ValidateSpecRequest) (*ValidateSpecActivityResponse, error) {
	f := providerUnreachableScalingGroupFinding("test", req.ValidationTime)
	return nil, temporal.NewApplicationError(f.Message, "InvalidArgument", []iface.ConfigFinding{f})
}

// runValidationStatus reads back the status the run stored, and the time the run used, which the
// activity request carries.
func runValidationStatus(t *testing.T, h *enabledTestEnv) (*iface.ValidationStatus, time.Time) {
	t.Helper()
	require.True(t, h.env.IsWorkflowCompleted())

	require.NotEmpty(t, h.validateSpecRequests)
	run := h.validateSpecRequests[0].ValidationTime
	require.True(t, run.After(previousValidationTime), "this run is later than the one that stored the previous status")

	val, err := h.env.QueryWorkflow(iface.QueryDumpWorkerControllerInstanceLocalState)
	require.NoError(t, err)
	var state iface.WorkerControllerInstanceLocalState
	require.NoError(t, val.Get(&state))
	return state.ValidationStatus, run
}

// The status the workflow stores after an update or a dry run: its result, the message that
// explains a rejection, and the findings that are stored.
func TestVersionWorkflow_ValidationStatus(t *testing.T) {
	changedConfig, err := sdk.PreferProtoDataConverter.ToPayload(map[string]any{"changed": true})
	require.NoError(t, err)
	addGroup := map[string]iface.ScalingGroupSpecUpdate{"test": {Spec: iface.ScalingGroupSpec{
		TaskTypes: []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_ACTIVITY},
		Compute:   iface.ComputeProviderSpec{ProviderType: iface.ComputeProviderTypeTestWorkerSet},
	}}}
	changeProvider := map[string]iface.ScalingGroupSpecUpdate{"workflow": {
		Spec:       iface.ScalingGroupSpec{Compute: iface.ComputeProviderSpec{Config: changedConfig}},
		UpdateMask: []string{"provider.details"},
	}}

	warnsAboutTest := func(req *ValidateSpecRequest) (*ValidateSpecActivityResponse, error) {
		return &ValidateSpecActivityResponse{
			Findings: []iface.ConfigFinding{unscopedScalingGroupFinding("test", req.ValidationTime)},
		}, nil
	}
	rejects := func(*ValidateSpecRequest) (*ValidateSpecActivityResponse, error) {
		return nil, temporal.NewApplicationError("test: spec is invalid", "InvalidArgument")
	}
	rejectsWithoutFindings := func(*ValidateSpecRequest) (*ValidateSpecActivityResponse, error) {
		return nil, temporal.NewApplicationError("test: no scaling algorithm", "InvalidArgument")
	}

	update := func(args *iface.UpdateWorkerControllerInstanceRequest) (string, any) {
		return iface.UpdateWorkerControllerInstance, args
	}
	dryRun := func(args *iface.ValidateSpecRequest) (string, any) {
		return iface.ValidateWorkerControllerInstanceSpec, args
	}

	tests := []struct {
		name string
		send func() (string, any)
		// answers is how validation replies; unset, it clears the spec.
		answers func(*ValidateSpecRequest) (*ValidateSpecActivityResponse, error)
		// rejected says the caller is told the request failed.
		rejected bool
		// notRechecked are the groups this run did not re-check with the compute provider.
		notRechecked []string
		// want is the whole status stored afterwards, given the time of this run.
		want func(run time.Time) *iface.ValidationStatus
	}{
		{
			name: "an update elsewhere keeps the error of the group it never re-checked",
			send: func() (string, any) {
				return update(&iface.UpdateWorkerControllerInstanceRequest{UpsertScalingGroups: addGroup})
			},
			notRechecked: []string{"keep", "workflow"},
			want: func(run time.Time) *iface.ValidationStatus {
				return &iface.ValidationStatus{
					LastValidationTime: run,
					Status:             iface.ValidationResultFailed,
					ErrMessage:         "workflow: compute provider is unreachable",
					Findings:           []iface.ConfigFinding{providerUnreachableScalingGroupFinding("workflow", previousValidationTime)},
				}
			},
		},
		{
			name: "what this run finds sits alongside what it kept",
			send: func() (string, any) {
				return update(&iface.UpdateWorkerControllerInstanceRequest{UpsertScalingGroups: addGroup})
			},
			answers:      warnsAboutTest,
			notRechecked: []string{"keep", "workflow"},
			want: func(run time.Time) *iface.ValidationStatus {
				return &iface.ValidationStatus{
					LastValidationTime: run,
					Status:             iface.ValidationResultFailed,
					ErrMessage:         "workflow: compute provider is unreachable",
					Findings: []iface.ConfigFinding{
						unscopedScalingGroupFinding("test", run),
						providerUnreachableScalingGroupFinding("workflow", previousValidationTime),
					},
				}
			},
		},
		{
			name: "an update that re-checks the group clears its error",
			send: func() (string, any) {
				return update(&iface.UpdateWorkerControllerInstanceRequest{UpsertScalingGroups: changeProvider})
			},
			notRechecked: []string{"keep"},
			want: func(run time.Time) *iface.ValidationStatus {
				return &iface.ValidationStatus{LastValidationTime: run, Status: iface.ValidationResultSuccess}
			},
		},
		{
			name: "an update removing the group drops its error",
			send: func() (string, any) {
				return update(&iface.UpdateWorkerControllerInstanceRequest{RemoveScalingGroups: []string{"workflow"}})
			},
			notRechecked: []string{"keep"},
			want: func(run time.Time) *iface.ValidationStatus {
				return &iface.ValidationStatus{LastValidationTime: run, Status: iface.ValidationResultSuccess}
			},
		},
		{
			name: "a rejected update leaves the stored status untouched",
			send: func() (string, any) {
				return update(&iface.UpdateWorkerControllerInstanceRequest{UpsertScalingGroups: addGroup})
			},
			answers:      rejects,
			rejected:     true,
			notRechecked: []string{"keep", "workflow"},
			want:         func(time.Time) *iface.ValidationStatus { return storedValidationStatus() },
		},
		{
			name:         "a dry run of a change stores nothing",
			send:         func() (string, any) { return dryRun(&iface.ValidateSpecRequest{UpsertScalingGroups: addGroup}) },
			notRechecked: []string{"keep", "workflow"},
			want:         func(time.Time) *iface.ValidationStatus { return storedValidationStatus() },
		},
		{
			name: "a re-validation of the stored spec replaces the status",
			send: func() (string, any) { return dryRun(&iface.ValidateSpecRequest{}) },
			want: func(run time.Time) *iface.ValidationStatus {
				return &iface.ValidationStatus{LastValidationTime: run, Status: iface.ValidationResultSuccess}
			},
		},
		{
			name:     "a re-validation that stops at one group reports only that group",
			send:     func() (string, any) { return dryRun(&iface.ValidateSpecRequest{}) },
			answers:  rejectsProviderUnreachable,
			rejected: true,
			want: func(run time.Time) *iface.ValidationStatus {
				return &iface.ValidationStatus{
					LastValidationTime: run,
					Status:             iface.ValidationResultFailed,
					ErrMessage:         "test: compute provider is unreachable",
					Findings:           []iface.ConfigFinding{providerUnreachableScalingGroupFinding("test", run)},
				}
			},
		},
		{
			name:     "a rejection carrying no findings empties the stored list",
			send:     func() (string, any) { return dryRun(&iface.ValidateSpecRequest{}) },
			answers:  rejectsWithoutFindings,
			rejected: true,
			want: func(run time.Time) *iface.ValidationStatus {
				return &iface.ValidationStatus{
					LastValidationTime: run,
					Status:             iface.ValidationResultFailed,
					ErrMessage:         "test: no scaling algorithm",
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newEnabledTestEnv(t, CheckWorkerControllerEnabledVersion, true)
			// A second group, so removing "workflow" still leaves a spec to validate. Its task
			// type has to differ: one type cannot be served by two groups.
			existing := h.args.State.Spec.ScalingGroupSpecs["workflow"]
			keep := existing.Clone()
			keep.TaskTypes = []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_NEXUS}
			h.args.State.Spec.ScalingGroupSpecs["keep"] = *keep
			h.args.State.ValidationStatus = storedValidationStatus()
			h.validateSpec = tc.answers

			var updateErr, deleteErr error
			name, args := tc.send()
			h.sendUpdate(time.Millisecond, name, "update-1", args, &updateErr)
			h.sendUpdate(2*time.Millisecond, iface.DeleteWorkerControllerInstance, "delete-1", &iface.DeleteWorkerControllerInstanceRequest{}, &deleteErr)

			h.env.ExecuteWorkflow(h.testWorkflow, h.args)

			require.NoError(t, deleteErr)
			if tc.rejected {
				require.Error(t, updateErr)
			} else {
				require.NoError(t, updateErr)
			}

			got, run := runValidationStatus(t, h)
			assert.Equal(t, tc.notRechecked, h.validateSpecRequests[0].ScalingGroupsToSkipProviderValidation)
			assert.Equal(t, tc.want(run), got)
		})
	}
}

// Verify the validation status is marked as failed if retained findings have an error, even though
// the current update's validation succeeded.
func TestVersionWorkflow_CarriedErrorFindingFailsStatus(t *testing.T) {
	h := newEnabledTestEnv(t, CheckWorkerControllerEnabledVersion, true)
	h.args.State.ValidationStatus = storedValidationStatus()

	addGroup := map[string]iface.ScalingGroupSpecUpdate{"test": {Spec: iface.ScalingGroupSpec{
		TaskTypes: []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_ACTIVITY},
		Compute:   iface.ComputeProviderSpec{ProviderType: iface.ComputeProviderTypeTestWorkerSet},
	}}}

	var updateErr, deleteErr error
	h.sendUpdate(time.Millisecond, iface.UpdateWorkerControllerInstance, "update-1",
		&iface.UpdateWorkerControllerInstanceRequest{UpsertScalingGroups: addGroup}, &updateErr)
	h.sendUpdate(2*time.Millisecond, iface.DeleteWorkerControllerInstance, "delete-1",
		&iface.DeleteWorkerControllerInstanceRequest{}, &deleteErr)

	h.env.ExecuteWorkflow(h.testWorkflow, h.args)

	require.NoError(t, updateErr)
	require.NoError(t, deleteErr)

	got, run := runValidationStatus(t, h)
	assert.Equal(t, &iface.ValidationStatus{
		LastValidationTime: run,
		Status:             iface.ValidationResultFailed,
		ErrMessage:         "workflow: compute provider is unreachable",
		Findings:           []iface.ConfigFinding{providerUnreachableScalingGroupFinding("workflow", previousValidationTime)},
	}, got)
}

// Periodic validation re-checks the whole spec, so what it reports replaces the stored status
// outright. It skips no group, and no caller is waiting on the result.
func TestVersionWorkflow_PeriodicValidationStatus(t *testing.T) {
	tests := []struct {
		name string
		// answers is how validation replies; unset, it clears the spec.
		answers func(*ValidateSpecRequest) (*ValidateSpecActivityResponse, error)
		want    func(run time.Time) *iface.ValidationStatus
	}{
		{
			name: "a clean run replaces the status",
			want: func(run time.Time) *iface.ValidationStatus {
				return &iface.ValidationStatus{LastValidationTime: run, Status: iface.ValidationResultSuccess}
			},
		},
		{
			name:    "a rejection reports only the group it stopped at",
			answers: rejectsProviderUnreachable,
			want: func(run time.Time) *iface.ValidationStatus {
				return &iface.ValidationStatus{
					LastValidationTime: run,
					Status:             iface.ValidationResultFailed,
					ErrMessage:         "test: compute provider is unreachable",
					Findings:           []iface.ConfigFinding{providerUnreachableScalingGroupFinding("test", run)},
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newEnabledTestEnv(t, CheckWorkerControllerEnabledVersion, true)
			h.args.State.ValidationStatus = storedValidationStatus()
			h.validateSpec = tc.answers

			// Nothing is sent but the delete, held past the interval so validation runs first.
			var deleteErr error
			h.sendUpdate(periodicValidationInterval+time.Minute, iface.DeleteWorkerControllerInstance, "delete-1", &iface.DeleteWorkerControllerInstanceRequest{}, &deleteErr)

			h.env.ExecuteWorkflow(h.testWorkflow, h.args)
			require.NoError(t, deleteErr)

			got, run := runValidationStatus(t, h)
			assert.Empty(t, h.validateSpecRequests[0].ScalingGroupsToSkipProviderValidation)
			assert.Equal(t, tc.want(run), got)
		})
	}
}
