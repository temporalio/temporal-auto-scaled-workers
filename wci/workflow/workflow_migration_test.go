package workflow

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/auto-scaled-workers/wci/client"
	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	scalingalgorithm "go.temporal.io/auto-scaled-workers/wci/workflow/scaling_algorithm"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	sdkworkflow "go.temporal.io/sdk/workflow"
	persistencespb "go.temporal.io/server/api/persistence/v1"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/namespace"
	"go.temporal.io/server/common/sdk"
)

type fakeMigrationClient struct {
	mu          sync.Mutex
	prepareErr  error
	activateErr []error // one per call; nil once exhausted
	onPrepare   func()
	onActivate  func()
	// taskAddResp answers the n-th HandleTaskAddSignal; nil returns an empty response.
	taskAddResp func(n int) *HandleTaskAddSignalActivityResponse

	activateStatuses []map[string]iface.ScalingAlgorithmStatus
	returned         [][]*iface.SignalTaskAddRequest
	activateSpec     *iface.WorkerControllerInstanceSpec
	unsupported      []iface.ComputeProviderType
	onReturn         func()
	returnErr        []error // one per RecordTaskAdds call; nil once exhausted

	prepares  []string
	expires   []time.Time
	activates [][]*iface.SignalTaskAddRequest
	aborts    []string
	args      *iface.WorkerControllerInstanceWorkflowArgs
}

func (f *fakeMigrationClient) CreateFromWorkflowState(_ context.Context, args *iface.WorkerControllerInstanceWorkflowArgs, token string, expireTime time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prepares = append(f.prepares, token)
	f.expires = append(f.expires, expireTime)
	f.args = args
	if f.onPrepare != nil {
		f.onPrepare()
	}
	return f.prepareErr
}

func (f *fakeMigrationClient) ActivateMigration(_ context.Context, args *iface.WorkerControllerInstanceWorkflowArgs, token string, pending []*iface.SignalTaskAddRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.prepares) == 0 || token != f.prepares[0] {
		return client.ErrMigrationAborted
	}
	f.activates = append(f.activates, pending)
	if args != nil && args.State != nil {
		f.activateStatuses = append(f.activateStatuses, args.State.ScalingStatus)
		f.activateSpec = args.State.Spec
	}
	if f.onActivate != nil {
		f.onActivate()
	}
	if len(f.activateErr) == 0 {
		return nil
	}
	err := f.activateErr[0]
	f.activateErr = f.activateErr[1:]
	return err
}

func (f *fakeMigrationClient) AbortMigration(_ context.Context, _ *iface.WorkerControllerInstanceWorkflowArgs, token string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.aborts = append(f.aborts, token)
	return nil
}

func (f *fakeMigrationClient) RecordTaskAdds(_ context.Context, _ *iface.WorkerControllerInstanceWorkflowArgs, taskAdds []*iface.SignalTaskAddRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.returnErr) > 0 {
		err := f.returnErr[0]
		f.returnErr = f.returnErr[1:]
		if err != nil {
			return err
		}
	}
	f.returned = append(f.returned, taskAdds)
	if f.onReturn != nil {
		f.onReturn()
	}
	return nil
}

func (f *fakeMigrationClient) RunsProvider(_ string, providerType iface.ComputeProviderType) bool {
	return !slices.Contains(f.unsupported, providerType)
}

type migrationRun struct {
	handled int
	err     error
	dc      *dynamicconfig.MemoryClient
}

func newMigrationDC(gateOpen, routing bool) *dynamicconfig.MemoryClient {
	dc := dynamicconfig.NewMemoryClient()
	dc.OverrideValue(client.WorkerControllerCHASMMigrationEnabled.Key(), gateOpen)
	dc.OverrideValue(client.WorkerControllerCHASMRoutingEnabled.Key(), routing)
	dc.OverrideValue(client.WorkerControllerCHASMMigrationRolloutPercent.Key(), 100)
	return dc
}

// newMigrationEnv wires a test environment around one WCI run that can hand over to CHASM.
func newMigrationEnv(t *testing.T, version WorkerControllerInstanceWorkflowVersion, dc *dynamicconfig.MemoryClient, mc *fakeMigrationClient) (*testsuite.TestWorkflowEnvironment, *Activities, any, *int) {
	t.Helper()
	env, activities, testWorkflow, handled := newRunEnv(t, version, dc, mc, func(n int) *HandleTaskAddSignalActivityResponse {
		if mc.taskAddResp != nil {
			return mc.taskAddResp(n)
		}
		return nil
	})
	env.RegisterActivity(activities.PrepareCHASMMigration)
	env.RegisterActivity(activities.ActivateCHASMMigration)
	env.RegisterActivity(activities.AbortCHASMMigration)
	env.RegisterActivity(activities.ReturnTaskAddsToCHASM)
	return env, activities, testWorkflow, handled
}

func forceCaNUpdate(t *testing.T, env *testsuite.TestWorkflowEnvironment) {
	env.UpdateWorkflow(iface.UpdateWorkerControllerInstance, "update-1", &testsuite.TestUpdateCallback{
		OnReject: func(err error) { t.Errorf("update rejected: %v", err) }, OnAccept: func() {}, OnComplete: func(any, error) {},
	}, &iface.UpdateWorkerControllerInstanceRequest{
		UpsertScalingGroups: map[string]iface.ScalingGroupSpecUpdate{
			"test": {Spec: iface.ScalingGroupSpec{
				TaskTypes: []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_ACTIVITY},
				Compute:   iface.ComputeProviderSpec{ProviderType: iface.ComputeProviderTypeTestWorkerSet},
			}},
		},
	})
}

// runMigrationWorkflow drives one run to its CaN boundary, where it tries to hand over to CHASM.
func runMigrationWorkflow(t *testing.T, version WorkerControllerInstanceWorkflowVersion, dc *dynamicconfig.MemoryClient, mc *fakeMigrationClient) migrationRun {
	t.Helper()
	env, _, testWorkflow, handled := newMigrationEnv(t, version, dc, mc)
	// The update forces the CaN boundary; the signals arrive with it and are still queued there.
	env.RegisterDelayedCallback(func() {
		forceCaNUpdate(t, env)
		for range 3 {
			signal := newTestSignalTaskAddEvent()
			env.SignalWorkflow(iface.SignalTaskAdd, &signal)
		}
	}, time.Millisecond)
	env.ExecuteWorkflow(testWorkflow, testRunArgs(t))
	require.True(t, env.IsWorkflowCompleted())
	return migrationRun{handled: *handled, err: env.GetWorkflowError(), dc: dc}
}

func isContinueAsNew(err error) bool {
	var can *sdkworkflow.ContinueAsNewError
	return errors.As(err, &can)
}

func TestWorkflowMigratesToCHASM(t *testing.T) {
	mc := &fakeMigrationClient{}
	before := time.Now()
	run := runMigrationWorkflow(t, MigrateToCHASMVersion, newMigrationDC(true, true), mc)

	require.NoError(t, run.err, "workflow completes instead of continuing as new")
	require.Len(t, mc.prepares, 1)
	require.NotEmpty(t, mc.prepares[0], "the run ID is the token")
	require.Len(t, mc.activates, 1)
	require.Empty(t, mc.aborts)
	require.Equal(t, 3, run.handled+len(mc.activates[0]), "each task-add is handled or shipped at commit, exactly once")
	require.Equal(t, "test-deployment", mc.args.DeploymentName)
	ttl := client.WorkerControllerCHASMMigrationPendingTTL.Get(dynamicconfig.NewNoopCollection())()
	require.WithinDuration(t, before.Add(ttl), mc.expires[0], 10*time.Second)
}

func TestWorkflowAbortsOnPrepareFailure(t *testing.T) {
	mc := &fakeMigrationClient{prepareErr: errors.New("history unavailable")}
	run := runMigrationWorkflow(t, MigrateToCHASMVersion, newMigrationDC(true, true), mc)

	require.True(t, isContinueAsNew(run.err), "stays a workflow: %v", run.err)
	require.Equal(t, mc.prepares, mc.aborts, "an ambiguous prepare is aborted, since nothing is live yet")
	require.Empty(t, mc.activates)
}

func TestWorkflowStaysWhenProviderUnsupported(t *testing.T) {
	mc := &fakeMigrationClient{prepareErr: client.ErrProviderNotSupportedOnCHASM}
	run := runMigrationWorkflow(t, MigrateToCHASMVersion, newMigrationDC(true, true), mc)

	require.True(t, isContinueAsNew(run.err), "stays a workflow: %v", run.err)
	require.Empty(t, mc.activates)
}

func TestWorkflowAbortsWhenGateClosesBeforeCommit(t *testing.T) {
	dc := newMigrationDC(true, true)
	mc := &fakeMigrationClient{onPrepare: func() { dc.OverrideValue(client.WorkerControllerCHASMMigrationEnabled.Key(), false) }}
	run := runMigrationWorkflow(t, MigrateToCHASMVersion, dc, mc)

	require.True(t, isContinueAsNew(run.err), "stays a workflow: %v", run.err)
	require.Len(t, mc.aborts, 1)
	require.Empty(t, mc.activates)
}

func TestWorkflowRetriesAmbiguousActivation(t *testing.T) {
	mc := &fakeMigrationClient{activateErr: []error{errors.New("timeout"), errors.New("timeout")}}
	run := runMigrationWorkflow(t, MigrateToCHASMVersion, newMigrationDC(true, true), mc)

	require.NoError(t, run.err, "only a definitive answer ends the commit")
	require.Len(t, mc.activates, 3)
	require.Empty(t, mc.aborts, "CHASM may be live after an ambiguous activation, so it is never aborted")
}

// Ambiguous activations are retried by the server as attempts of one scheduled activity, not rescheduled by the
// workflow, so history records the intent once.
func TestActivationRetriesAsOneActivity(t *testing.T) {
	mc := &fakeMigrationClient{activateErr: []error{errors.New("timeout"), errors.New("timeout")}}
	env, activities, testWorkflow, _ := newMigrationEnv(t, MigrateToCHASMVersion, newMigrationDC(true, true), mc)
	var attempts []int32
	env.SetOnActivityStartedListener(func(info *activity.Info, _ context.Context, _ converter.EncodedValues) {
		if info.ActivityType.Name == activityName(activities.ActivateCHASMMigration) {
			attempts = append(attempts, info.Attempt)
		}
	})
	env.RegisterDelayedCallback(func() { forceCaNUpdate(t, env) }, time.Millisecond)
	env.ExecuteWorkflow(testWorkflow, testRunArgs(t))

	require.True(t, env.IsWorkflowCompleted())
	require.Equal(t, []int32{1, 2, 3}, attempts)
}

func TestWorkflowStaysWhenActivationRejected(t *testing.T) {
	mc := &fakeMigrationClient{activateErr: []error{client.ErrMigrationAborted}}
	run := runMigrationWorkflow(t, MigrateToCHASMVersion, newMigrationDC(true, true), mc)

	require.True(t, isContinueAsNew(run.err), "the target is gone, so the workflow keeps the WCI: %v", run.err)
	require.Len(t, mc.activates, 1)
}

// Task-adds reaching the run after the committing activation are forwarded before it returns.
func TestWorkflowForwardsTaskAddsAfterActivation(t *testing.T) {
	tests := []struct {
		name        string
		activateErr []error
		calls       int
	}{
		{name: "activated", calls: 2},
		{name: "ambiguous_forward", activateErr: []error{nil, errors.New("timeout")}, calls: 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mc := &fakeMigrationClient{activateErr: tc.activateErr}
			env, _, testWorkflow, handled := newMigrationEnv(t, MigrateToCHASMVersion, newMigrationDC(true, true), mc)
			signalled := false
			mc.onActivate = func() {
				if !signalled {
					signalled = true
					signal := newTestSignalTaskAddEvent()
					env.SignalWorkflow(iface.SignalTaskAdd, &signal)
				}
			}
			env.RegisterDelayedCallback(func() { forceCaNUpdate(t, env) }, time.Millisecond)
			env.ExecuteWorkflow(testWorkflow, testRunArgs(t))
			require.True(t, env.IsWorkflowCompleted())
			require.NoError(t, env.GetWorkflowError())

			require.Len(t, mc.activates, tc.calls, "the task-add is forwarded, retried until definitive")
			last := mc.activates[len(mc.activates)-1]
			require.Len(t, last, 1, "each call carries the whole queue")
			require.Zero(t, *handled)
		})
	}
}

// The run keeps scaling while CHASM prepares, and activation carries the statuses that produced.
func TestWorkflowScalesWhilePreparing(t *testing.T) {
	mc := &fakeMigrationClient{taskAddResp: func(n int) *HandleTaskAddSignalActivityResponse {
		return &HandleTaskAddSignalActivityResponse{
			UpdatedScalingStatus: map[string]iface.ScalingAlgorithmStatus{"workflow": {"handled": n}},
			Actions:              []scalingalgorithm.ScalingAction{{Action: scalingalgorithm.ActionTypeDeferredScalingDecision, ScalingGroupKey: "workflow"}},
		}
	}}
	env, activities, testWorkflow, handled := newMigrationEnv(t, MigrateToCHASMVersion, newMigrationDC(true, true), mc)
	deferred := 0
	env.OnActivity(activities.HandleDeferredScalingDecision, mock.Anything, mock.Anything).
		Return(&HandleDeferredScalingDecisionActivityResponse{}, nil).
		Run(func(mock.Arguments) { deferred++ })
	mc.onPrepare = func() {
		signal := newTestSignalTaskAddEvent()
		env.SignalWorkflow(iface.SignalTaskAdd, &signal)
	}
	env.RegisterDelayedCallback(func() { forceCaNUpdate(t, env) }, time.Millisecond)
	env.ExecuteWorkflow(testWorkflow, testRunArgs(t))
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	require.Equal(t, 1, *handled, "handled during prepare, not queued")
	require.Len(t, mc.activates, 1)
	require.Empty(t, mc.activates[0])
	require.Equal(t, map[string]iface.ScalingAlgorithmStatus{"workflow": {"handled": float64(1)}}, mc.activateStatuses[0])
	require.Zero(t, deferred, "deferred decisions fetch metrics, which the handover doesn't")
}

// Task-adds after the freeze roll up per task queue; entries already sent stay as they were.
func TestFrozenRunRollsUpTaskAdds(t *testing.T) {
	mc := &fakeMigrationClient{}
	env, _, testWorkflow, _ := newMigrationEnv(t, MigrateToCHASMVersion, newMigrationDC(true, true), mc)
	activations := 0
	mc.onActivate = func() {
		activations++
		if activations <= 2 {
			for range 3 {
				env.SignalWorkflow(iface.SignalTaskAdd, namedTaskAddSignal("q"))
			}
		}
	}
	env.RegisterDelayedCallback(func() { forceCaNUpdate(t, env) }, time.Millisecond)
	env.ExecuteWorkflow(testWorkflow, testRunArgs(t))
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	each := namedTaskAddSignal("q").NoSyncMatchSignalsSinceLast
	require.Len(t, mc.activates, 3, "each forward that drained something is sent")
	require.Len(t, mc.activates[1], 1, "three task-adds, one entry")
	require.Equal(t, 3*each, mc.activates[1][0].NoSyncMatchSignalsSinceLast)
	require.Len(t, mc.activates[2], 2)
	require.Equal(t, 3*each, mc.activates[2][0].NoSyncMatchSignalsSinceLast, "a sent entry never changes")
	require.Equal(t, 3*each, mc.activates[2][1].NoSyncMatchSignalsSinceLast)
}

// Task-adds signalled while the handover's activities run must survive its failure.
func TestWorkflowKeepsTaskAddsWhenHandoverFails(t *testing.T) {
	tests := []struct {
		name  string
		setup func(dc *dynamicconfig.MemoryClient, mc *fakeMigrationClient, signal func())
	}{
		{name: "prepare_failed", setup: func(_ *dynamicconfig.MemoryClient, mc *fakeMigrationClient, signal func()) {
			mc.prepareErr = errors.New("history unavailable")
			mc.onPrepare = signal
		}},
		{name: "provider_unsupported", setup: func(_ *dynamicconfig.MemoryClient, mc *fakeMigrationClient, signal func()) {
			mc.prepareErr = client.ErrProviderNotSupportedOnCHASM
			mc.onPrepare = signal
		}},
		{name: "gate_closed_before_commit", setup: func(dc *dynamicconfig.MemoryClient, mc *fakeMigrationClient, signal func()) {
			mc.onPrepare = func() {
				dc.OverrideValue(client.WorkerControllerCHASMMigrationEnabled.Key(), false)
				signal()
			}
		}},
		{name: "activation_rejected", setup: func(_ *dynamicconfig.MemoryClient, mc *fakeMigrationClient, signal func()) {
			mc.activateErr = []error{client.ErrMigrationAborted}
			mc.onActivate = signal
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dc := newMigrationDC(true, true)
			mc := &fakeMigrationClient{}
			env, _, testWorkflow, handled := newMigrationEnv(t, MigrateToCHASMVersion, dc, mc)
			tc.setup(dc, mc, func() {
				signal := newTestSignalTaskAddEvent()
				env.SignalWorkflow(iface.SignalTaskAdd, &signal)
			})
			env.RegisterDelayedCallback(func() { forceCaNUpdate(t, env) }, time.Millisecond)
			env.ExecuteWorkflow(testWorkflow, testRunArgs(t))
			require.True(t, env.IsWorkflowCompleted())

			var can *sdkworkflow.ContinueAsNewError
			require.ErrorAs(t, env.GetWorkflowError(), &can)
			var next iface.WorkerControllerInstanceWorkflowArgs
			require.NoError(t, sdk.PreferProtoDataConverter.FromPayloads(can.Input, &next))
			require.Equal(t, 1, *handled+len(next.State.PendingTaskAddSignals), "the task-add is handled or carried into the next run")
		})
	}
}

// With routing off a migrated WCI would be unreachable, so the gate stays closed.
func TestWorkflowSkipsMigrationWithoutRouting(t *testing.T) {
	mc := &fakeMigrationClient{}
	run := runMigrationWorkflow(t, MigrateToCHASMVersion, newMigrationDC(true, false), mc)
	require.True(t, isContinueAsNew(run.err), "continues as new: %v", run.err)
	require.Empty(t, mc.prepares)
}

func TestWorkflowSkipsMigrationWhenGated(t *testing.T) {
	tests := []struct {
		name     string
		version  WorkerControllerInstanceWorkflowVersion
		gateOpen bool
	}{
		{name: "gate_closed", version: MigrateToCHASMVersion},
		{name: "pre_migration_version", version: CheckWorkerControllerEnabledVersion, gateOpen: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mc := &fakeMigrationClient{}
			run := runMigrationWorkflow(t, tc.version, newMigrationDC(tc.gateOpen, true), mc)
			require.True(t, isContinueAsNew(run.err), "continues as new: %v", run.err)
			require.Empty(t, mc.prepares)
		})
	}
}

// An update admitted between prepare and activate would be lost once CHASM activates with the prepared spec.
func TestUpdateDuringHandoverIsRejected(t *testing.T) {
	mc := &fakeMigrationClient{}
	env, _, testWorkflow, _ := newMigrationEnv(t, MigrateToCHASMVersion, newMigrationDC(true, true), mc)
	during := &updateResult{}
	mc.onPrepare = func() {
		env.UpdateWorkflow(iface.UpdateWorkerControllerInstance, "during", during.callbacks(), &iface.UpdateWorkerControllerInstanceRequest{
			UpsertScalingGroups: map[string]iface.ScalingGroupSpecUpdate{"during": {Spec: iface.ScalingGroupSpec{
				TaskTypes: []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_NEXUS},
				Compute:   iface.ComputeProviderSpec{ProviderType: iface.ComputeProviderTypeTestWorkerSet},
			}}},
		})
	}
	env.RegisterDelayedCallback(func() { forceCaNUpdate(t, env) }, time.Millisecond)
	env.ExecuteWorkflow(testWorkflow, testRunArgs(t))
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError(), "migrated")

	var appErr *temporal.ApplicationError
	require.ErrorAs(t, during.rejected, &appErr)
	require.Equal(t, iface.ErrMigrationPending, appErr.Type())
	require.Len(t, mc.activates, 1)
	require.Equal(t, mc.args.State.Spec, mc.activateSpec, "CHASM activates with the spec it prepared")
}

func TestFrozenRunRejectsMutations(t *testing.T) {
	d := &WorkflowRunner{WorkerControllerInstanceWorkflowArgs: testRunArgs(t), handoverState: handoverState{migrating: true}}
	isMigrationPending := func(err error) bool {
		var appErr *temporal.ApplicationError
		return errors.As(err, &appErr) && appErr.Type() == iface.ErrMigrationPending
	}
	require.True(t, isMigrationPending(d.validateUpdateInstance(&iface.UpdateWorkerControllerInstanceRequest{RemoveScalingGroups: []string{"workflow"}})))
	require.True(t, isMigrationPending(d.validateDeleteInstance(&iface.DeleteWorkerControllerInstanceRequest{})))
	require.True(t, isMigrationPending(d.validateValidateSpec(&iface.ValidateSpecRequest{})))
}

// ---- CHASM → workflow: a run started pending ----

const testPendingToken = "chasm:7"

// runManualMigration sends migrate-to-chasm instead of an update; rejected is the validator's answer.
func runManualMigration(t *testing.T, version WorkerControllerInstanceWorkflowVersion, dc *dynamicconfig.MemoryClient, mc *fakeMigrationClient) (migrationRun, error) {
	t.Helper()
	env, _, testWorkflow, handled := newMigrationEnv(t, version, dc, mc)
	var rejected error
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflow(iface.UpdateMigrateToCHASM, "manual", &testsuite.TestUpdateCallback{
			OnReject: func(err error) { rejected = err }, OnAccept: func() {}, OnComplete: func(any, error) {},
		}, &iface.MigrateToCHASMRequest{Identity: "operator"})
	}, time.Millisecond)
	// Without an accepted update nothing forces a CaN; end the run at the timeout.
	env.ExecuteWorkflow(testWorkflow, testRunArgs(t))
	require.True(t, env.IsWorkflowCompleted())
	return migrationRun{handled: *handled, err: env.GetWorkflowError(), dc: dc}, rejected
}

func TestManualMigrationBypassesRolloutGate(t *testing.T) {
	dc := newMigrationDC(false, true)
	dc.OverrideValue(client.WorkerControllerCHASMMigrationRolloutPercent.Key(), 0)
	mc := &fakeMigrationClient{}
	run, rejected := runManualMigration(t, MigrateToCHASMVersion, dc, mc)

	require.NoError(t, rejected)
	require.NoError(t, run.err, "hands over instead of continuing as new")
	require.Len(t, mc.prepares, 1)
	require.Len(t, mc.activates, 1)
}

func TestManualMigrationRejected(t *testing.T) {
	tests := []struct {
		name        string
		version     WorkerControllerInstanceWorkflowVersion
		routing     bool
		unsupported bool
	}{
		{name: "routing_off", version: MigrateToCHASMVersion},
		{name: "pre_migration_version", version: CheckWorkerControllerEnabledVersion, routing: true},
		{name: "provider_chasm_cant_run", version: MigrateToCHASMVersion, routing: true, unsupported: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mc := &fakeMigrationClient{}
			if tc.unsupported {
				mc.unsupported = []iface.ComputeProviderType{iface.ComputeProviderTypeTestWorkerSet}
			}
			_, rejected := runManualMigration(t, tc.version, newMigrationDC(false, tc.routing), mc)
			var appErr *temporal.ApplicationError
			require.ErrorAs(t, rejected, &appErr)
			require.Equal(t, iface.ErrFailedPrecondition, appErr.Type())
			require.Empty(t, mc.prepares)
		})
	}
}

// The request is run-scoped: a failed handover leaves a plain workflow that doesn't retry it.
func TestManualMigrationNotCarriedAcrossCaN(t *testing.T) {
	mc := &fakeMigrationClient{prepareErr: errors.New("history unavailable")}
	run, rejected := runManualMigration(t, MigrateToCHASMVersion, newMigrationDC(false, true), mc)

	require.NoError(t, rejected)
	var can *sdkworkflow.ContinueAsNewError
	require.ErrorAs(t, run.err, &can, "stays a workflow")
	require.Len(t, mc.prepares, 1)
	require.Equal(t, mc.prepares, mc.aborts)

	// The next run reaches its own CaN boundary without trying again.
	var args *iface.WorkerControllerInstanceWorkflowArgs
	require.NoError(t, sdk.PreferProtoDataConverter.FromPayloads(can.Input, &args))
	env, _, testWorkflow, _ := newMigrationEnv(t, MigrateToCHASMVersion, run.dc, mc)
	env.RegisterDelayedCallback(func() { forceCaNUpdate(t, env) }, time.Millisecond)
	env.ExecuteWorkflow(testWorkflow, args)
	require.True(t, isContinueAsNew(env.GetWorkflowError()), "continues as new: %v", env.GetWorkflowError())
	require.Len(t, mc.prepares, 1)
}

func pendingArgs(t *testing.T, expireIn time.Duration) *iface.WorkerControllerInstanceWorkflowArgs {
	args := testRunArgs(t)
	args.PendingMigration = &iface.PendingMigration{Token: testPendingToken, ExpireTime: timestamppb.New(time.Now().Add(expireIn))}
	return args
}

func migrationUpdate(t *testing.T, env *testsuite.TestWorkflowEnvironment, name, token string, rejected *error) {
	env.UpdateWorkflow(name, name+":"+token, &testsuite.TestUpdateCallback{
		OnReject: func(err error) { *rejected = err }, OnAccept: func() {}, OnComplete: func(any, error) {},
	}, &iface.MigrationTokenRequest{Token: token})
}

// A pending run answers regular updates with the retryable ErrMigrationPending, which the router retries.
func TestPendingRunRejectsRegularUpdates(t *testing.T) {
	env, _, testWorkflow, _ := newMigrationEnv(t, MigrateToCHASMVersion, newMigrationDC(false, true), &fakeMigrationClient{})
	updates := map[string]any{
		iface.UpdateWorkerControllerInstance:       &iface.UpdateWorkerControllerInstanceRequest{RemoveScalingGroups: []string{"workflow"}},
		iface.DeleteWorkerControllerInstance:       &iface.DeleteWorkerControllerInstanceRequest{},
		iface.ValidateWorkerControllerInstanceSpec: &iface.ValidateSpecRequest{},
		iface.UpdateMigrateToCHASM:                 &iface.MigrateToCHASMRequest{},
	}
	rejected := map[string]error{}
	env.RegisterDelayedCallback(func() {
		for name, req := range updates {
			env.UpdateWorkflow(name, name, &testsuite.TestUpdateCallback{
				OnReject: func(err error) { rejected[name] = err },
				OnAccept: func() { t.Errorf("%s accepted while pending", name) }, OnComplete: func(any, error) {},
			}, req)
		}
		var abortRejected error
		migrationUpdate(t, env, iface.UpdateAbortMigration, testPendingToken, &abortRejected)
	}, time.Millisecond)
	env.ExecuteWorkflow(testWorkflow, pendingArgs(t, time.Hour))
	require.NoError(t, env.GetWorkflowError())

	require.Len(t, rejected, len(updates))
	for name, err := range rejected {
		var appErr *temporal.ApplicationError
		require.ErrorAs(t, err, &appErr, name)
		require.Equal(t, iface.ErrMigrationPending, appErr.Type(), name)
	}
}

func TestPendingRunActivatesThenRunsNormally(t *testing.T) {
	env, _, testWorkflow, _ := newMigrationEnv(t, MigrateToCHASMVersion, newMigrationDC(false, true), &fakeMigrationClient{})
	var rejected error
	env.RegisterDelayedCallback(func() {
		migrationUpdate(t, env, iface.UpdateActivateMigration, testPendingToken, &rejected)
	}, time.Millisecond)
	env.RegisterDelayedCallback(func() { forceCaNUpdate(t, env) }, time.Second)

	env.ExecuteWorkflow(testWorkflow, pendingArgs(t, time.Hour))

	require.NoError(t, rejected)
	err := env.GetWorkflowError()
	var can *sdkworkflow.ContinueAsNewError
	require.ErrorAs(t, err, &can, "an activated run serves updates and continues as new")
	var next iface.WorkerControllerInstanceWorkflowArgs
	require.NoError(t, sdk.PreferProtoDataConverter.FromPayloads(can.Input, &next))
	require.Nil(t, next.PendingMigration, "the next run is a normal one")
	require.Equal(t, testPendingToken, next.ActivatedMigrationToken, "carried so a retried activation stays accepted")
}

// forwardUpdate sends activate-migration carrying n CHASM-queued task-adds numbered from 1.
func forwardUpdate(t *testing.T, env *testsuite.TestWorkflowEnvironment, n int, rejected *error) {
	taskAdds := make([]*iface.SignalTaskAddRequest, n)
	for i := range taskAdds {
		signal := newTestSignalTaskAddEvent()
		taskAdds[i] = &signal
	}
	env.UpdateWorkflow(iface.UpdateActivateMigration, fmt.Sprintf("%s:%s:%d", iface.UpdateActivateMigration, testPendingToken, n), &testsuite.TestUpdateCallback{
		OnReject: func(err error) { *rejected = err }, OnAccept: func() {}, OnComplete: func(any, error) {},
	}, &iface.MigrationTokenRequest{Token: testPendingToken, TaskAdds: taskAdds, FirstTaskAddSeq: 1})
}

// CHASM forwards the task-adds it queued while migrating with the activation and after it; each applies once.
func TestCHASMTaskAddsAppliedOnce(t *testing.T) {
	tests := []struct {
		name    string
		args    func(*testing.T) *iface.WorkerControllerInstanceWorkflowArgs
		sends   []int
		applied int
	}{
		{name: "pending_run", args: func(t *testing.T) *iface.WorkerControllerInstanceWorkflowArgs { return pendingArgs(t, time.Hour) },
			sends: []int{2, 3, 3}, applied: 3},
		{name: "after_continue_as_new", args: func(t *testing.T) *iface.WorkerControllerInstanceWorkflowArgs {
			args := testRunArgs(t)
			args.ActivatedMigrationToken = testPendingToken
			args.AppliedCHASMTaskAddSeq = 2
			return args
		}, sends: []int{3, 3}, applied: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env, _, testWorkflow, handled := newMigrationEnv(t, MigrateToCHASMVersion, newMigrationDC(false, true), &fakeMigrationClient{})
			var rejected error
			for i, n := range tc.sends {
				env.RegisterDelayedCallback(func() { forwardUpdate(t, env, n, &rejected) }, time.Duration(i+1)*time.Millisecond)
			}
			env.RegisterDelayedCallback(func() { forceCaNUpdate(t, env) }, time.Second)
			env.ExecuteWorkflow(testWorkflow, tc.args(t))

			require.NoError(t, rejected)
			var can *sdkworkflow.ContinueAsNewError
			require.ErrorAs(t, env.GetWorkflowError(), &can)
			var next iface.WorkerControllerInstanceWorkflowArgs
			require.NoError(t, sdk.PreferProtoDataConverter.FromPayloads(can.Input, &next))
			require.Equal(t, tc.applied, *handled+len(next.State.PendingTaskAddSignals), "each forwarded task-add is handled or queued once")
			require.EqualValues(t, tc.sends[len(tc.sends)-1], next.AppliedCHASMTaskAddSeq, "the mark is carried across continue-as-new")
		})
	}
}

// CHASM's task can retry an activation after the activated run continued as new.
func TestActivatedChainAcceptsRetriedActivation(t *testing.T) {
	env, _, testWorkflow, _ := newMigrationEnv(t, MigrateToCHASMVersion, newMigrationDC(false, true), &fakeMigrationClient{})
	var retried, other error
	env.RegisterDelayedCallback(func() {
		migrationUpdate(t, env, iface.UpdateActivateMigration, testPendingToken, &retried)
		migrationUpdate(t, env, iface.UpdateActivateMigration, "chasm:other", &other)
	}, time.Millisecond)
	env.RegisterDelayedCallback(func() { forceCaNUpdate(t, env) }, time.Second)

	args := testRunArgs(t)
	args.ActivatedMigrationToken = testPendingToken
	env.ExecuteWorkflow(testWorkflow, args)

	require.NoError(t, retried)
	require.Error(t, other, "a different handover is still rejected")
	var can *sdkworkflow.ContinueAsNewError
	require.ErrorAs(t, env.GetWorkflowError(), &can)
	var next iface.WorkerControllerInstanceWorkflowArgs
	require.NoError(t, sdk.PreferProtoDataConverter.FromPayloads(can.Input, &next))
	require.Equal(t, testPendingToken, next.ActivatedMigrationToken)
}

func TestUnactivatedChainRejectsActivation(t *testing.T) {
	env, _, testWorkflow, _ := newMigrationEnv(t, MigrateToCHASMVersion, newMigrationDC(false, true), &fakeMigrationClient{})
	var rejected error
	env.RegisterDelayedCallback(func() {
		migrationUpdate(t, env, iface.UpdateActivateMigration, testPendingToken, &rejected)
	}, time.Millisecond)
	env.RegisterDelayedCallback(func() { forceCaNUpdate(t, env) }, time.Second)

	env.ExecuteWorkflow(testWorkflow, testRunArgs(t))

	require.Error(t, rejected, "no handler without an activated token")
}

func TestPendingRunRejectsWrongToken(t *testing.T) {
	env, _, testWorkflow, _ := newMigrationEnv(t, MigrateToCHASMVersion, newMigrationDC(false, true), &fakeMigrationClient{})
	var rejected error
	env.RegisterDelayedCallback(func() {
		migrationUpdate(t, env, iface.UpdateActivateMigration, "chasm:other", &rejected)
	}, time.Millisecond)

	env.ExecuteWorkflow(testWorkflow, pendingArgs(t, time.Minute))

	require.Error(t, rejected)
	require.NoError(t, env.GetWorkflowError(), "unactivated, the run expires and completes")
	env.AssertNotCalled(t, "PullStats", mock.Anything, mock.Anything)
}

func TestPendingRunCompletesOnExpiryOrAbort(t *testing.T) {
	t.Run("expiry", func(t *testing.T) {
		env, _, testWorkflow, handled := newMigrationEnv(t, MigrateToCHASMVersion, newMigrationDC(false, true), &fakeMigrationClient{})
		env.ExecuteWorkflow(testWorkflow, pendingArgs(t, time.Minute))
		require.NoError(t, env.GetWorkflowError())
		require.Zero(t, *handled)
		env.AssertNotCalled(t, "PullStats", mock.Anything, mock.Anything)
	})
	t.Run("abort", func(t *testing.T) {
		env, _, testWorkflow, _ := newMigrationEnv(t, MigrateToCHASMVersion, newMigrationDC(false, true), &fakeMigrationClient{})
		var rejected error
		env.RegisterDelayedCallback(func() {
			migrationUpdate(t, env, iface.UpdateAbortMigration, testPendingToken, &rejected)
		}, time.Millisecond)
		env.ExecuteWorkflow(testWorkflow, pendingArgs(t, time.Hour))
		require.NoError(t, rejected)
		require.NoError(t, env.GetWorkflowError())
		env.AssertNotCalled(t, "PullStats", mock.Anything, mock.Anything)
	})
}

// An expired run stays open while it hands task-adds back; an activation then must be rejected, or CHASM would
// close while this run completes.
func TestExpiredPendingRunRejectsLateActivation(t *testing.T) {
	mc := &fakeMigrationClient{}
	env, _, testWorkflow, handled := newMigrationEnv(t, MigrateToCHASMVersion, newMigrationDC(false, true), mc)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(iface.SignalTaskAdd, namedTaskAddSignal("q"))
	}, time.Millisecond)
	var rejected error
	sent := false
	mc.onReturn = func() {
		mc.onReturn = nil
		sent = true
		migrationUpdate(t, env, iface.UpdateActivateMigration, testPendingToken, &rejected)
	}
	env.ExecuteWorkflow(testWorkflow, pendingArgs(t, time.Minute))
	require.NoError(t, env.GetWorkflowError())
	require.True(t, sent)
	require.Error(t, rejected)
	require.Zero(t, *handled)
	env.AssertNotCalled(t, "PullStats", mock.Anything, mock.Anything)
}

// A stale router cache can signal a pending run that is never activated; CHASM kept the WCI, so the run hands
// the task-adds back before completing.
func TestUnactivatedPendingRunReturnsTaskAdds(t *testing.T) {
	for _, tc := range []struct {
		name     string
		expireIn time.Duration
		abort    bool
	}{{name: "expiry", expireIn: time.Minute}, {name: "abort", expireIn: time.Hour, abort: true}} {
		t.Run(tc.name, func(t *testing.T) {
			mc := &fakeMigrationClient{}
			env, _, testWorkflow, handled := newMigrationEnv(t, MigrateToCHASMVersion, newMigrationDC(false, true), mc)
			env.RegisterDelayedCallback(func() {
				env.SignalWorkflow(iface.SignalTaskAdd, namedTaskAddSignal("q"))
				env.SignalWorkflow(iface.SignalTaskAdd, namedTaskAddSignal("q"))
				env.SignalWorkflow(iface.SignalTaskAdd, namedTaskAddSignal("other"))
				if tc.abort {
					var rejected error
					migrationUpdate(t, env, iface.UpdateAbortMigration, testPendingToken, &rejected)
				}
			}, time.Millisecond)
			mc.onReturn = func() {
				mc.onReturn = nil
				env.SignalWorkflow(iface.SignalTaskAdd, namedTaskAddSignal("q"))
			}
			env.ExecuteWorkflow(testWorkflow, pendingArgs(t, tc.expireIn))
			require.NoError(t, env.GetWorkflowError())
			require.Zero(t, *handled, "the run never scales")

			// One entry per call; the first batch is rolled up per task queue, and the "q" that arrived while it was
			// returned goes in a second batch.
			var queues []string
			for _, call := range mc.returned {
				require.Len(t, call, 1)
				queues = append(queues, call[0].TaskQueueName)
			}
			require.Equal(t, []string{"q", "other", "q"}, queues)
			each := namedTaskAddSignal("q").NoSyncMatchSignalsSinceLast
			require.Equal(t, 2*each, mc.returned[0][0].NoSyncMatchSignalsSinceLast)
		})
	}
}

func TestCHASMMigrationGateMatrix(t *testing.T) {
	ns := namespace.NewLocalNamespaceForTest(&persistencespb.NamespaceInfo{Name: "test-namespace"}, nil, "active")
	for _, routing := range []bool{false, true} {
		for _, manualOnly := range []bool{false, true} {
			for _, enabled := range []bool{false, true} {
				for _, percent := range []int{0, 100} {
					for _, manual := range []bool{false, true} {
						dc := newMigrationDC(enabled, routing)
						dc.OverrideValue(client.WorkerControllerCHASMMigrationManualOnly.Key(), manualOnly)
						dc.OverrideValue(client.WorkerControllerCHASMMigrationRolloutPercent.Key(), percent)
						a := NewActivities(ns, dynamicconfig.NewCollection(dc, log.NewNoopLogger()), nil, nil, nil, nil, &fakeMigrationClient{})

						want := routing && (manual || (!manualOnly && enabled && percent == 100))
						require.Equal(t, want, a.chasmMigrationGateOpen("dep", "build", manual),
							"routing=%v manualOnly=%v enabled=%v percent=%d manual=%v", routing, manualOnly, enabled, percent, manual)
					}
				}
			}
		}
	}
}

// Manual-only stops the automatic handover but not an operator's request.
func TestManualOnlyBlocksAutomaticMigration(t *testing.T) {
	dc := newMigrationDC(true, true)
	dc.OverrideValue(client.WorkerControllerCHASMMigrationManualOnly.Key(), true)
	mc := &fakeMigrationClient{}
	run := runMigrationWorkflow(t, MigrateToCHASMVersion, dc, mc)
	require.True(t, isContinueAsNew(run.err), "continues as new: %v", run.err)
	require.Empty(t, mc.prepares)

	run, rejected := runManualMigration(t, MigrateToCHASMVersion, dc, mc)
	require.NoError(t, rejected)
	require.NoError(t, run.err, "hands over on request")
	require.Len(t, mc.activates, 1)
}

func TestSessionWCIDoesNotMigrate(t *testing.T) {
	mc := &fakeMigrationClient{}
	env, _, testWorkflow, _ := newMigrationEnv(t, MigrateToCHASMVersion, newMigrationDC(true, true), mc)
	var rejected error
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflow(iface.UpdateMigrateToCHASM, "manual", &testsuite.TestUpdateCallback{
			OnReject: func(err error) { rejected = err }, OnAccept: func() {}, OnComplete: func(any, error) {},
		}, &iface.MigrateToCHASMRequest{Identity: "operator"})
		forceCaNUpdate(t, env)
	}, time.Millisecond)
	args := testRunArgs(t)
	args.Session = &iface.WorkerControllerInstanceSessionArgs{SessionID: "session-1"}
	env.ExecuteWorkflow(testWorkflow, args)

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, rejected)
	require.True(t, isContinueAsNew(env.GetWorkflowError()), "continues as new instead of handing over")
	require.Empty(t, mc.prepares)
}

func activityName(fn any) string {
	name := runtime.FuncForPC(reflect.ValueOf(fn).Pointer()).Name()
	name = name[strings.LastIndex(name, ".")+1:]
	return strings.TrimSuffix(name, "-fm")
}

// A retry after a partial failure resends only the entries CHASM didn't take.
func TestReturnTaskAddsResumesAfterPartialFailure(t *testing.T) {
	mc := &fakeMigrationClient{returnErr: []error{nil, serviceerror.NewUnavailable("down")}}
	ns := namespace.NewLocalNamespaceForTest(&persistencespb.NamespaceInfo{Name: "test-namespace"}, nil, "active")
	activities := NewActivities(ns, dynamicconfig.NewCollection(dynamicconfig.NewMemoryClient(), log.NewNoopLogger()), nil, nil, nil, nil, mc)
	req := &CHASMMigrationRequest{Args: testRunArgs(t), PendingTaskAdds: []*iface.SignalTaskAddRequest{
		{TaskQueueName: "a"}, {TaskQueueName: "b"}, {TaskQueueName: "c"},
	}}

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	env.RegisterActivity(activities.ReturnTaskAddsToCHASM)
	var progress converter.EncodedValues
	env.SetOnActivityHeartbeatListener(func(_ *activity.Info, details converter.EncodedValues) { progress = details })
	_, err := env.ExecuteActivity(activities.ReturnTaskAddsToCHASM, req)
	require.Error(t, err)

	var sent int
	require.NoError(t, progress.Get(&sent))
	env.SetHeartbeatDetails(sent)
	_, err = env.ExecuteActivity(activities.ReturnTaskAddsToCHASM, req)
	require.NoError(t, err)

	var queues []string
	for _, call := range mc.returned {
		for _, add := range call {
			queues = append(queues, add.TaskQueueName)
		}
	}
	require.Equal(t, []string{"a", "b", "c"}, queues)
}
