// Package workflow contains the actual workflow of a worker controller instance
package workflow

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	wcimetrics "go.temporal.io/auto-scaled-workers/wci/metrics"
	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	scalingalgorithm "go.temporal.io/auto-scaled-workers/wci/workflow/scaling_algorithm"
	sdkclient "go.temporal.io/sdk/client"
	sdklog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
	worker_versioning "go.temporal.io/server/common/worker_versioning"
)

const (
	ValidateSpecActivityTimeout                  = 15 * time.Second
	PullStatsActivityTimeout                     = 60 * time.Second
	HandleTaskAddSignalActivityTimeout           = 15 * time.Second
	HandleDeferredScalingDecisionActivityTimeout = 15 * time.Second
	InvokeWorkerActivityTimeout                  = 2 * time.Minute
	UpdateWorkerSetSizeActivityTimeout           = 2 * time.Minute
	RegisterTaskQueuesViaWorkersActivityTimeout  = 30 * time.Second
	MigrateToCHASMActivityTimeout                = 15 * time.Second

	periodicValidationInterval = 6 * time.Hour

	errWorkerControllerDisabledMessage = "worker controller is disabled in namespace"

	// maxPendingTaskAddSignals defines how many past signals are kept around. At the
	// default batching of 500ms this means we keep a bit more than 30min around, which
	// seems like a reasonable cutoff while managing workflow state size.
	maxPendingTaskAddSignals = 4000

	taskAddSignalBatchSizePerRunLoopIteration = 100

	taskAddSignalQueueLimitPatch = "taskAddSignalQueueLimit"

	// timerSelector: the poll/validation timers move to their own selector, leaving the task-add
	// signal alone in signalSelector, so the timers never share a Select with the always ready
	// signal under sustained load. The poll deadline is persisted across CaN.
	timerSelectorPatch = "timerSelector"

	// workerSetTargetCheck: specs where two groups resize the same worker set are rejected.
	workerSetTargetCheckPatch = "workerSetTargetCheck"

	// conflictTokenRotation: each update rotates the conflict token, checked again under the lock.
	conflictTokenRotationPatch = "conflictTokenRotation"
)

type WorkerControllerInstanceWorkflowVersion int64

const (
	// Versions of workflow logic. When introducing a new version, consider generating a new
	// history for TestReplays using generate_history.sh.

	// Represents the very first version of the workflow
	InitialVersion WorkerControllerInstanceWorkflowVersion = iota

	// Adds periodic background re-validation of the spec. The timer fires every
	// periodic validation interval (default 6h; configurable via dynamic config).
	PeriodicValidationVersion

	// Signals the version workflow after each ValidationStatus change so the
	// deployment workflow can maintain an aggregate connectivity summary in its memo.
	SignalVersionWorkflowVersion

	// Cancels the child context which is attached to the timer futures,
	// which, on deletion, will mark the future as failed and prevent the body of
	// the associated callback from running.
	CancelTimersOnDeleteVersion

	// Skip most mutating operations on the version workflow if
	// workercontroller.enabled is false in the dynamic config.
	CheckWorkerControllerEnabledVersion

	// At the CaN boundary, hand the WCI to CHASM when the migration gate is open.
	MigrateToCHASMVersion
)

type (
	// SignalHandler encapsulates the signal handling logic
	SignalHandler struct {
		signalSelector       workflow.Selector
		timerSelector        workflow.Selector
		taskAddSignalChannel workflow.ReceiveChannel
	}

	// WorkflowRunner holds the local state while running a worker controller workflow
	WorkflowRunner struct {
		*iface.WorkerControllerInstanceWorkflowArgs
		a       *Activities
		logger  sdklog.Logger
		metrics sdkclient.MetricsHandler
		lock    workflow.Mutex

		deleteInstance bool
		handoverState
		// preparingHandover: CHASM is preparing, and the run still scales on task-adds.
		preparingHandover bool
		// CHASM-queued task-adds applied in this run; QueryCHASMTaskAdds only.
		appliedCHASMTaskAdds             int
		unsafeWorkerControllerEnabled    func() bool
		unsafeMaxVersion                 func() int
		unsafePeriodicValidationInterval func() time.Duration

		cancelTimerTasks workflow.CancelFunc

		// stateChanged is used to track if the state of the workflow has undergone a local state change since the last signal/update.
		// This prevents a workflow from continuing-as-new if the state has not changed.
		stateChanged  bool
		signalHandler *SignalHandler
		forceCAN      bool

		limitPendingTaskAddSignals bool
		useTimerSelector           bool

		// workflowVersion is set at workflow start based on the dynamic config of the worker
		// that completes the first task. It remains constant for the lifetime of the run and
		// only updates when the workflow performs continue-as-new.
		workflowVersion WorkerControllerInstanceWorkflowVersion
	}
)

// Workflow is implemented in a way such that it always CaNs after some
// history events are added to it and when it has no pending work to do. This is to keep the
// history clean so that we have less concern about backwards and forwards compatibility.
// In steady state (i.e. absence of ongoing updates or signals) the wf should only have
// a single wft in the history.
func Workflow(
	ctx workflow.Context,
	unsafeWorkflowVersionGetter func() WorkerControllerInstanceWorkflowVersion,
	unsafeWorkerControllerEnabledGetter func() bool,
	unsafeMaxVersion func() int,
	unsafePeriodicValidationInterval func() time.Duration,
	args *iface.WorkerControllerInstanceWorkflowArgs,
	activities *Activities,
) error {
	// compute_provider is always present as a base tag (the "none" sentinel here)
	// so that every workflow metric carries a stable tag key-set; emissions made in
	// the context of a single scaling group override it with that group's provider
	// (see handleActions).
	metricTags := map[string]string{
		wcimetrics.NamespaceTag:               args.NamespaceName,
		wcimetrics.WorkerDeploymentNameTag:    args.DeploymentName,
		wcimetrics.WorkerDeploymentBuildIDTag: args.BuildId,
		wcimetrics.ComputeProviderTag:         wcimetrics.ComputeProviderNone,
	}

	workflowRunner := &WorkflowRunner{
		WorkerControllerInstanceWorkflowArgs: args,
		workflowVersion:                      getWorkflowVersion(ctx, unsafeWorkflowVersionGetter),
		a:                                    activities,
		logger:                               sdklog.With(workflow.GetLogger(ctx), "wf-namespace", args.NamespaceName, "wf-deployment-name", args.DeploymentName, "wf-build-id", args.BuildId),
		metrics:                              workflow.GetMetricsHandler(ctx).WithTags(metricTags),
		lock:                                 workflow.NewMutex(ctx),
		unsafeWorkerControllerEnabled:        unsafeWorkerControllerEnabledGetter,
		unsafeMaxVersion:                     unsafeMaxVersion,
		unsafePeriodicValidationInterval:     unsafePeriodicValidationInterval,
		signalHandler: &SignalHandler{
			signalSelector: workflow.NewSelector(ctx),
			timerSelector:  workflow.NewSelector(ctx),
		},
	}

	err := workflowRunner.run(ctx)

	var continueAsNewErr *workflow.ContinueAsNewError
	if err != nil && !errors.As(err, &continueAsNewErr) {
		workflowRunner.metrics.Counter(wcimetrics.WorkflowErrorCount.Name()).Inc(1)
	}

	return err
}

func (d *WorkflowRunner) run(ctx workflow.Context) error {
	var err error

	if d.PendingMigration != nil {
		if err := d.rejectUpdatesWhilePending(ctx); err != nil {
			return err
		}
		activated, err := d.awaitMigrationActivation(ctx)
		if err != nil {
			return err
		}
		if !activated {
			d.returnTaskAddsToCHASM(ctx)
			return nil
		}
	} else if err := d.acceptRetriedActivation(ctx); err != nil {
		return err
	}

	// Create a Context to use for periodic background tasks.
	// This allows us to cancel these tasks when the WCI is deleted.
	timerCtx, cancelTimerTasks := workflow.WithCancel(ctx)
	d.cancelTimerTasks = cancelTimerTasks

	// make sure we got all fields we want
	if d.State == nil {
		d.State = &iface.WorkerControllerInstanceLocalState{}
	}
	if d.State.CreateTime == nil {
		d.State.CreateTime = timestamppb.New(workflow.Now(ctx))
	}
	if d.State.ConflictToken == nil {
		d.State.ConflictToken, err = workflow.Now(ctx).MarshalBinary()
		if err != nil {
			return err
		}
	}
	if err = d.updateMemo(ctx); err != nil {
		return err
	}
	d.metrics.Counter(wcimetrics.InstanceCreated.Name()).Inc(1)

	if err = workflow.SetQueryHandler(ctx, iface.QueryDescribeWorkerControllerInstance, func() (*iface.QueryDescribeWorkerControllerInstanceResponse, error) {
		if d.deleteInstance {
			return nil, errors.New(iface.ErrInstanceDeleted)
		}
		return &iface.QueryDescribeWorkerControllerInstanceResponse{
			DeploymentName:    d.DeploymentName,
			DeploymentBuildID: d.BuildId,

			Spec: d.State.Spec,

			ConflictToken:        d.State.ConflictToken,
			CreateTime:           d.State.CreateTime,
			LastModifierIdentity: d.State.LastModifierIdentity,
			ValidationStatus:     d.State.ValidationStatus,
		}, nil
	}); err != nil {
		return err
	}
	if err = workflow.SetQueryHandler(ctx, iface.QueryDumpWorkerControllerInstanceLocalState, func() (*iface.WorkerControllerInstanceLocalState, error) {
		return d.State, nil
	}); err != nil {
		return err
	}

	if err = workflow.SetQueryHandler(ctx, iface.QueryCHASMTaskAdds, func() (*iface.CHASMTaskAddsResponse, error) {
		return &iface.CHASMTaskAddsResponse{AppliedSeq: d.AppliedCHASMTaskAddSeq, Applied: d.appliedCHASMTaskAdds}, nil
	}); err != nil {
		return err
	}

	// Registering runs queued updates at once, so the state must be set up first.
	if err = workflow.SetUpdateHandlerWithOptions(ctx, iface.UpdateWorkerControllerInstance, d.handleUpdateInstance, workflow.UpdateHandlerOptions{Validator: d.validateUpdateInstance}); err != nil {
		return err
	}
	if err = workflow.SetUpdateHandlerWithOptions(ctx, iface.DeleteWorkerControllerInstance, d.handleDeleteInstance, workflow.UpdateHandlerOptions{Validator: d.validateDeleteInstance}); err != nil {
		return err
	}
	if err = workflow.SetUpdateHandlerWithOptions(ctx, iface.ValidateWorkerControllerInstanceSpec, d.handleValidateSpec, workflow.UpdateHandlerOptions{Validator: d.validateValidateSpec}); err != nil {
		return err
	}
	if err = workflow.SetUpdateHandlerWithOptions(ctx, iface.UpdateMigrateToCHASM, d.handleMigrateToCHASM, workflow.UpdateHandlerOptions{Validator: d.validateMigrateToCHASM}); err != nil {
		return err
	}

	d.limitPendingTaskAddSignals = workflow.GetVersion(ctx, taskAddSignalQueueLimitPatch, workflow.DefaultVersion, 1) > workflow.DefaultVersion
	if !d.limitPendingTaskAddSignals {
		// Process the signals from the prior run (pre-CaN)
		d.processPendingTaskAddSignals(ctx)
	}

	d.useTimerSelector = d.limitPendingTaskAddSignals && workflow.GetVersion(ctx, timerSelectorPatch, workflow.DefaultVersion, 1) > workflow.DefaultVersion
	timerSel := d.signalHandler.signalSelector
	if d.useTimerSelector {
		timerSel = d.signalHandler.timerSelector
	}

	// Setup the signal handler for the two signals we are dealing with
	d.signalHandler.taskAddSignalChannel = workflow.GetSignalChannel(ctx, iface.SignalTaskAdd)
	d.signalHandler.signalSelector.AddReceive(d.signalHandler.taskAddSignalChannel, func(c workflow.ReceiveChannel, more bool) {
		var req *iface.SignalTaskAddRequest
		c.Receive(ctx, &req)

		if d.limitPendingTaskAddSignals {
			d.queueTaskAddSignal(req)
		} else {
			d.handleNoSyncMatchSignal(ctx, req)
		}
	})

	var addStatsPullTimer func(nextPoll time.Duration)
	addStatsPullTimer = func(nextPoll time.Duration) {
		if d.useTimerSelector && d.State != nil {
			// persist the next poll time so the poll cadence survives continue-as-new
			// (the next run re-arms for the remaining time instead of a fresh full interval).
			d.State.NextPollTime = timestamppb.New(workflow.Now(ctx).Add(nextPoll))
		}
		timerFuture := workflow.NewTimer(timerCtx, nextPoll)
		timerSel.AddFuture(timerFuture, func(f workflow.Future) {
			if err = f.Get(timerCtx, nil); err != nil {
				d.logger.Debug("Periodic stats timer cancelled, not re-arming", "error", err)

				// Context was cancelled (e.g., continue-as-new). Do not validate or re-arm.
				return
			}
			nextPollDuration := d.pullStatsAndUpdate(timerCtx)

			// for now we don't want to mark things as dirty to avoid excessive CaN
			// d.stateChanged = true
			addStatsPullTimer(nextPollDuration)
		})
	}
	if d.useTimerSelector && d.State != nil && d.State.NextPollTime != nil {
		remaining := d.State.NextPollTime.AsTime().Sub(workflow.Now(ctx))
		// Past due timer needs to be armed to get the subsequent ones going on.
		if remaining < 0 {
			remaining = 0
		}
		addStatsPullTimer(remaining)
	} else {
		addStatsPullTimer(maxPollInterval)
	}

	if d.hasMinVersion(PeriodicValidationVersion) {
		// Read once at run start. Dynamic config changes take effect at the next
		// ContinueAsNew. The interval defaults to 6h and is
		// unlikely to change frequently, so waiting for a CaN boundary is acceptable.
		validationInterval := max(d.unsafePeriodicValidationInterval(), time.Minute)

		var addPeriodicValidationTimer func()
		addPeriodicValidationTimer = func() {
			timerFuture := workflow.NewTimer(timerCtx, validationInterval)
			timerSel.AddFuture(timerFuture, func(f workflow.Future) {
				if err = f.Get(timerCtx, nil); err != nil {
					d.logger.Debug("Periodic validation timer cancelled, not re-arming", "error", err)

					// Context was cancelled (e.g., continue-as-new). Do not validate or re-arm.
					return
				}
				d.periodicValidateSpec(timerCtx)
				addPeriodicValidationTimer()
			})
		}
		addPeriodicValidationTimer()
	}

	// before we start processing, we quickly drain the task add signals into the queue to make sure
	// they get processed in this workflow task and not further queued for the next one. This makes
	// it easier to debug the resulting queue.
	if d.limitPendingTaskAddSignals {
		d.drainTaskAddSignalChannelToQueue()
	}

	if d.useTimerSelector {
		d.runTimerSelectorLoop(ctx, timerSel)
	} else {
		// Keep waiting for signals, when it's time to CaN the main goroutine will exit.
		for !d.shouldContinueAsNew(ctx) {
			if d.limitPendingTaskAddSignals && d.processNextQueuedTaskAddSignal(ctx) {
				continue
			}

			// process signals after the queue, as any signals that don't go into the queue
			// are background processes and so should only be done if there is no more urgent work
			d.signalHandler.signalSelector.Select(ctx)
		}
	}

	// instance is deleted -> it's ok to drop all signals and updates.
	if d.deleteInstance {
		return nil
	}

	// Wait for all handlers to finish before continueing.
	if err = workflow.Await(ctx, func() bool { return workflow.AllHandlersFinished(ctx) }); err != nil {
		return err
	}

	// We perform a continue-as-new after each update and signal is handled to ensure compatibility
	// even if the server rolls back to a previous minor version. By continuing-as-new,
	// we pass the current state as input to the next workflow execution, resulting in a new
	// workflow history with just two initial events. This minimizes the risk of NDE (Non-Deterministic Execution)
	// errors during server rollbacks.
	d.drainTaskAddSignalsForCaN()

	if d.migrateToCHASM(ctx) {
		return nil
	}
	// Task-adds signalled after a failed handover froze are still on the channel.
	d.drainTaskAddSignalsForCaN()

	return workflow.NewContinueAsNewError(ctx, iface.WorkerControllerInstanceWorkflowType, d.WorkerControllerInstanceWorkflowArgs)
}

func (d *WorkflowRunner) runTimerSelectorLoop(ctx workflow.Context, timerSel workflow.Selector) {
	signalSel := d.signalHandler.signalSelector
	for !d.shouldContinueAsNew(ctx) {
		d.processTaskAddBatch(ctx)

		if !d.shouldContinueAsNew(ctx) && timerSel.HasPending() {
			timerSel.Select(ctx)
		}

		if err := workflow.Await(ctx, func() bool {
			return d.shouldContinueAsNew(ctx) || signalSel.HasPending() || d.hasQueuedTaskAdds() || timerSel.HasPending()
		}); err != nil {
			d.logger.Error("Run loop await cancelled, exiting loop", "error", err)
			return
		}
	}
}

func (d *WorkflowRunner) processTaskAddBatch(ctx workflow.Context) {
	signalSel := d.signalHandler.signalSelector
	for range taskAddSignalBatchSizePerRunLoopIteration {
		if d.shouldContinueAsNew(ctx) {
			return
		}
		processed := d.processNextQueuedTaskAddSignal(ctx)
		if signalSel.HasPending() {
			signalSel.Select(ctx)
		} else if !processed {
			return
		}
	}
}

func (d *WorkflowRunner) hasQueuedTaskAdds() bool {
	return d.State != nil && len(d.State.PendingTaskAddSignals) > 0
}

func (d *WorkflowRunner) validateValidateSpec(args *iface.ValidateSpecRequest) error {
	// Unlike validateUpdateInstance, an empty request is valid here.
	// It allows validating the current configuration rather than a dry-run of changes.
	if err := d.ensureNotMigrating(); err != nil {
		return err
	}
	return d.ensureNotDeleted()
}

// handleValidateSpec is the handler for the validateSpec update request. It implements a dry-run for any submitted changes,
// or validates the current configuration if no changes are provided.
func (d *WorkflowRunner) handleValidateSpec(ctx workflow.Context, args *iface.ValidateSpecRequest) (*iface.ValidateSpecResponse, error) {
	if err := d.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	if err := d.preUpdateChecks(ctx); err != nil {
		return nil, err
	}

	updatedSpec, scalingGroupsWithoutComputeProviderChanges, err := iface.BuildUpdatedSpec(d.State.Spec, &iface.UpdateWorkerControllerInstanceRequest{
		Identity:            args.Identity,
		UpsertScalingGroups: args.UpsertScalingGroups,
		RemoveScalingGroups: args.RemoveScalingGroups,
	})
	if err != nil {
		d.updateMetric(wcimetrics.UpdateTypeValidateSpec).recordFailure(wcimetrics.ErrorTypeBuildUpdatedSpecFailure)

		return nil, serviceerror.NewInvalidArgumentf("%s", err.Error())
	}

	var activityResp ValidateSpecActivityResponse
	validationTime := workflow.Now(ctx)
	if updatedSpec != nil {
		if err := validateSpec(ctx, updatedSpec); err != nil {
			d.updateMetric(wcimetrics.UpdateTypeValidateSpec).recordFailure(wcimetrics.ErrorTypeInvalidSpec)

			return nil, serviceerror.NewInvalidArgumentf("%s", err.Error())
		}

		if err := workflow.ExecuteActivity(
			workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: ValidateSpecActivityTimeout, RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 1}}),
			d.a.ValidateSpec,
			&ValidateSpecRequest{
				RequestContext:                        d.requestContext(),
				Spec:                                  updatedSpec,
				ScalingGroupsToSkipProviderValidation: scalingGroupsWithoutComputeProviderChanges,
				ValidationTime:                        validationTime,
			},
		).Get(ctx, &activityResp); err != nil {
			d.updateMetric(wcimetrics.UpdateTypeValidateSpec).recordActivityError(err)

			if appErr, ok := errors.AsType[*temporal.ApplicationError](err); ok {
				if len(args.RemoveScalingGroups) == 0 && len(args.UpsertScalingGroups) == 0 {
					d.State.ValidationStatus = iface.NewValidationStatusFailed(validationTime, appErr.Message(), findingsFromError(appErr)...)
					d.signalVersionWorkflow(ctx)
				}
				return nil, serviceerror.NewInvalidArgumentf("%s", appErr.Message())
			} else {
				return nil, err
			}
		}
	}

	if len(args.RemoveScalingGroups) == 0 && len(args.UpsertScalingGroups) == 0 {
		d.State.ValidationStatus = iface.NewValidationStatusSuccess(validationTime, activityResp.Findings)
		d.signalVersionWorkflow(ctx)
	}

	d.updateMetric(wcimetrics.UpdateTypeValidateSpec).recordSuccess()

	return &iface.ValidateSpecResponse{}, nil
}

func (d *WorkflowRunner) validateUpdateInstance(args *iface.UpdateWorkerControllerInstanceRequest) error {
	if err := d.ensureNotMigrating(); err != nil {
		return err
	}
	if err := d.ensureNotDeleted(); err != nil {
		return err
	}
	if len(args.RemoveScalingGroups) == 0 && len(args.UpsertScalingGroups) == 0 {
		return temporal.NewApplicationError("no change found", iface.ErrFailedPrecondition)
	}
	if args.ConflictToken != nil && !bytes.Equal(args.ConflictToken, d.State.ConflictToken) {
		return temporal.NewApplicationError("conflict token mismatch", iface.ErrFailedPrecondition)
	}
	return nil
}

func (d *WorkflowRunner) handleUpdateInstance(ctx workflow.Context, args *iface.UpdateWorkerControllerInstanceRequest) (*iface.UpdateWorkerControllerInstanceResponse, error) {
	if err := d.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	if err := d.preUpdateChecks(ctx); err != nil {
		return nil, err
	}

	// use lock to enforce only one update at a time
	if err := d.lock.Lock(ctx); err != nil {
		d.logger.Error("Could not acquire workflow lock", "error", err)
		d.updateMetric(wcimetrics.UpdateTypeUpdateInstance).recordFailure(wcimetrics.ErrorTypeLockFailure)
		return nil, serviceerror.NewDeadlineExceeded("Could not acquire workflow lock")
	}
	defer func() {
		// Even if the update doesn't change the state we mark it as dirty because of created history events.
		d.stateChanged = true
		d.lock.Unlock()
	}()

	// Patched: a run that applied two same-token updates under the old code must replay the same way.
	nextToken := args.ConflictToken
	if workflow.GetVersion(ctx, conflictTokenRotationPatch, workflow.DefaultVersion, 1) > workflow.DefaultVersion {
		// Again under the lock: two updates holding the same token can both pass the validator.
		if args.ConflictToken != nil && !bytes.Equal(args.ConflictToken, d.State.ConflictToken) {
			return nil, temporal.NewApplicationError("conflict token mismatch", iface.ErrFailedPrecondition)
		}
		nextToken = nextConflictToken(d.State.ConflictToken, workflow.GetCurrentUpdateInfo(ctx).ID)
	}

	updatedSpec, scalingGroupsWithoutComputeProviderChanges, err := iface.BuildUpdatedSpec(d.State.Spec, args)
	if err != nil {
		d.updateMetric(wcimetrics.UpdateTypeUpdateInstance).recordFailure(wcimetrics.ErrorTypeBuildUpdatedSpecFailure)
		return nil, serviceerror.NewInvalidArgumentf("%s", err.Error())
	}

	var activityResp ValidateSpecActivityResponse
	if updatedSpec != nil {
		// if there are no scaling groups after the update, it is seen as implicit delete
		// that way no orphaned workflows stick around and waste cycles
		if len(updatedSpec.ScalingGroupSpecs) == 0 {
			d.markDeleted()
			d.State.ConflictToken = nextToken
			d.State.Spec = updatedSpec

			d.updateMetric(wcimetrics.UpdateTypeUpdateInstance).recordSuccess()

			return &iface.UpdateWorkerControllerInstanceResponse{Spec: d.State.Spec}, nil
		}

		validationTime := workflow.Now(ctx)

		if err := validateSpec(ctx, updatedSpec); err != nil {
			d.updateMetric(wcimetrics.UpdateTypeUpdateInstance).recordFailure(wcimetrics.ErrorTypeInvalidSpec)
			return nil, serviceerror.NewInvalidArgumentf("%s", err.Error())
		}

		if err := workflow.ExecuteActivity(
			workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: ValidateSpecActivityTimeout, RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 1}}),
			d.a.ValidateSpec,
			&ValidateSpecRequest{
				RequestContext:                        d.requestContext(),
				Spec:                                  updatedSpec,
				ScalingGroupsToSkipProviderValidation: scalingGroupsWithoutComputeProviderChanges,
				ValidationTime:                        validationTime,
			},
		).Get(ctx, &activityResp); err != nil {
			d.updateMetric(wcimetrics.UpdateTypeUpdateInstance).recordActivityError(err)

			if appErr, ok := errors.AsType[*temporal.ApplicationError](err); ok {
				return nil, serviceerror.NewInvalidArgumentf("%s", appErr.Message())
			}
			return nil, err
		}

		// we need to scale up each of the groups for a moment to get them to register the task queues
		var regResp InvokeWorkersToRegisterTaskQueuesResponse
		if err := workflow.ExecuteActivity(
			workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: RegisterTaskQueuesViaWorkersActivityTimeout, RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 1}}),
			d.a.InvokeWorkersToRegisterTaskQueues,
			&InvokeWorkersToRegisterTaskQueuesRequest{
				RequestContext:               d.requestContext(),
				WorkerControllerInstanceSpec: *updatedSpec,
				ScalingStatus:                d.State.ScalingStatus,
			},
		).Get(ctx, &regResp); err != nil {
			d.updateMetric(wcimetrics.UpdateTypeUpdateInstance).recordActivityError(err)

			if appErr, ok := errors.AsType[*temporal.ApplicationError](err); ok {
				switch appErr.Type() {
				case "InvalidArgument":
					return nil, serviceerror.NewInvalidArgumentf("%s", appErr.Message())
				case "ResourceExhausted":
					// no need to pass through the cause as the client will strip that before returning
					return nil, serviceerror.NewResourceExhausted(enumspb.RESOURCE_EXHAUSTED_CAUSE_UNSPECIFIED, appErr.Message())
				}
				return nil, serviceerror.NewFailedPreconditionf("%s", appErr.Message())
			}
			return nil, err
		}

		d.State.ScalingStatus = regResp.UpdatedScalingStatus

		retained := d.unreachableFindingsFromState(scalingGroupsWithoutComputeProviderChanges)
		findings := append(activityResp.Findings, retained...)
		// Mark the validation status as failed if retained findings have an error, even though the
		// current update's validation succeeded.
		if msg := errorFindingsMessage(retained); msg != "" {
			d.State.ValidationStatus = iface.NewValidationStatusFailed(validationTime, msg, findings...)
		} else {
			d.State.ValidationStatus = iface.NewValidationStatusSuccess(validationTime, findings)
		}
		d.signalVersionWorkflow(ctx)
		d.State.ConflictToken = nextToken
		d.State.Spec = updatedSpec
	}

	d.updateMetric(wcimetrics.UpdateTypeUpdateInstance).recordSuccess()

	return &iface.UpdateWorkerControllerInstanceResponse{Spec: d.State.Spec}, nil
}

func (d *WorkflowRunner) validateDeleteInstance(args *iface.DeleteWorkerControllerInstanceRequest) error {
	if err := d.ensureNotMigrating(); err != nil {
		return err
	}
	if err := d.ensureNotDeleted(); err != nil {
		return err
	}
	return nil
}

// markDeleted sets the deleteInstance flag to true as well as cancelling the background
// task context - so that any further tasks will abort on next invocation.
func (d *WorkflowRunner) markDeleted() {
	d.deleteInstance = true
	if d.hasMinVersion(CancelTimersOnDeleteVersion) {
		d.cancelTimerTasks()
	}
}

func (d *WorkflowRunner) handleDeleteInstance(ctx workflow.Context, args *iface.DeleteWorkerControllerInstanceRequest) (*iface.DeleteWorkerControllerInstanceResponse, error) {
	// purposely don't call d.ensureEnabled() to allow cleanup even if disabled

	if err := d.preUpdateChecks(ctx); err != nil {
		return &iface.DeleteWorkerControllerInstanceResponse{}, err
	}

	// use lock to enforce only one update at a time
	if err := d.lock.Lock(ctx); err != nil {
		d.logger.Error("Could not acquire workflow lock", "error", err)
		d.updateMetric(wcimetrics.UpdateTypeDeleteInstance).recordFailure(wcimetrics.ErrorTypeLockFailure)

		return &iface.DeleteWorkerControllerInstanceResponse{}, serviceerror.NewDeadlineExceeded("Could not acquire workflow lock")
	}
	defer func() {
		// Even if the update doesn't change the state we mark it as dirty because of created history events.
		d.stateChanged = true
		d.lock.Unlock()
	}()

	d.markDeleted()

	d.updateMetric(wcimetrics.UpdateTypeDeleteInstance).recordSuccess()

	return &iface.DeleteWorkerControllerInstanceResponse{}, nil
}

func (d *WorkflowRunner) pullStatsAndUpdate(ctx workflow.Context) time.Duration {
	if d.State == nil || d.State.Spec == nil || len(d.State.Spec.ScalingGroupSpecs) == 0 {
		return maxPollInterval
	}
	if err := d.ensureEnabled(ctx); err != nil {
		return maxPollInterval
	}

	pollStart := workflow.Now(ctx)

	var resp PullStatsActivityResponse
	if err := workflow.ExecuteActivity(
		workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: PullStatsActivityTimeout, RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 1}}),
		d.a.PullStats,
		&PullStatsActivityRequest{
			RequestContext: d.requestContext(),
			Spec:           d.State.Spec,
			ScalingStatus:  d.State.ScalingStatus,
		}).Get(ctx, &resp); err != nil {
		d.logger.Warn("PullStats activity failed", "error", err)

		d.operationMetric(wcimetrics.OperationTypePullStats).recordActivityError(err)

		return maxPollInterval
	} else {
		d.logger.Info("Completed PullStats", "action_count", len(resp.Actions), "next_poll_seconds", resp.NextPollSeconds)

		d.operationMetric(wcimetrics.OperationTypePullStats).recordSuccess()

		// Apply the updated status before handleActions for consistency between this
		// and the no-sync-match path
		if resp.UpdatedScalingStatus != nil {
			d.State.ScalingStatus = resp.UpdatedScalingStatus
		}
		d.handleActions(ctx, resp.Actions, nil, scalingActionProcessingLatencyOrigin{start: pollStart, path: wcimetrics.PathPullStats})

		return time.Duration(resp.NextPollSeconds) * time.Second
	}
}

func (d *WorkflowRunner) periodicValidateSpec(ctx workflow.Context) {
	if d.State == nil || d.State.Spec == nil || len(d.State.Spec.ScalingGroupSpecs) == 0 {
		return
	}
	if err := d.ensureEnabled(ctx); err != nil {
		return
	}

	now := workflow.Now(ctx)

	var activityResp ValidateSpecActivityResponse
	if err := workflow.ExecuteActivity(
		workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: ValidateSpecActivityTimeout,
			RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
		}),
		d.a.ValidateSpec,
		&ValidateSpecRequest{
			RequestContext: d.requestContext(),
			Spec:           d.State.Spec,
			ValidationTime: now,
		},
	).Get(ctx, &activityResp); err != nil {
		d.operationMetric(wcimetrics.OperationTypeValidateSpec).recordActivityError(err)

		if appErr, ok := errors.AsType[*temporal.ApplicationError](err); ok {
			d.State.ValidationStatus = iface.NewValidationStatusFailed(now, appErr.Message(), findingsFromError(appErr)...)
			d.signalVersionWorkflow(ctx)
			d.logger.Warn("Periodic spec validation failed with spec error", "error", err)
		} else {
			// Transient infrastructure errors (timeouts, server errors, cancellation) are not
			// spec failures — leave ValidationStatus at its last known value.
			d.logger.Warn("Periodic spec validation failed with transient error, leaving validation state unchanged", "error", err)
		}
	} else {
		d.operationMetric(wcimetrics.OperationTypeValidateSpec).recordSuccess()

		d.State.ValidationStatus = iface.NewValidationStatusSuccess(now, activityResp.Findings)
		d.signalVersionWorkflow(ctx)
	}

	// We are not setting stateChanged to true to avoid unneccessary CaNs here.
}

func (d *WorkflowRunner) handleNoSyncMatchSignal(ctx workflow.Context, req *iface.SignalTaskAddRequest) {
	if err := d.ensureEnabled(ctx); err != nil {
		return
	}

	signalReceiptTime := workflow.Now(ctx)
	if req == nil {
		d.logger.Warn("Received nil task-add signal request; dropping")
		d.signalMetric(wcimetrics.SignalTypeTaskAdd).recordSkipped(wcimetrics.SkippedReasonInvalidRequest)
		return
	}

	var resp HandleTaskAddSignalActivityResponse
	if err := workflow.ExecuteLocalActivity(
		workflow.WithLocalActivityOptions(ctx, workflow.LocalActivityOptions{StartToCloseTimeout: HandleTaskAddSignalActivityTimeout, RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 1}}),
		d.a.HandleTaskAddSignal,
		HandleTaskAddSignalActivityRequest{
			RequestContext: d.requestContext(),

			Request: *req,

			Spec:          d.State.Spec,
			ScalingStatus: d.State.ScalingStatus,
		},
	).Get(ctx, &resp); err != nil {
		d.logger.Warn("Failed to process task match signal", "error", err)
		d.signalMetric(wcimetrics.SignalTypeTaskAdd).recordActivityError(err)
	} else {
		d.signalMetric(wcimetrics.SignalTypeTaskAdd).recordSuccess()

		d.logger.Debug("Completed match-signal processing", "action_count", len(resp.Actions), "sync_match", req.IsSyncMatch, "no_sync_match_batch", req.NoSyncMatchSignalsSinceLast)

		// Apply the updated status before handleActions: deferred scaling decisions read
		// d.State.ScalingStatus when forwarding it to their follow-up activity, and must
		// see the freshly-computed status rather than the pre-process snapshot.
		if resp.UpdatedScalingStatus != nil {
			d.State.ScalingStatus = resp.UpdatedScalingStatus
		}
		d.handleActions(ctx, resp.Actions, req, scalingActionProcessingLatencyOrigin{start: signalReceiptTime, path: wcimetrics.PathTaskAdd})
	}
}

// scalingActionProcessingLatencyOrigin carries where the latency clock started and which path
// produced the action. A zero start means "do not record".
type scalingActionProcessingLatencyOrigin struct {
	start time.Time
	path  string
}

// handleActions dispatches scaling actions returned by the scaling algorithm.
//
// ScalingStatus is treated as intent, not confirmation: callers must persist
// resp.UpdatedScalingStatus into d.State.ScalingStatus before invoking this
// function. The deferred scaling decision case forwards d.State.ScalingStatus to its
// follow-up activity and so must see the freshly-computed status. If a
// dispatched action subsequently fails, the persisted status is not rolled
// back.
func (d *WorkflowRunner) handleActions(ctx workflow.Context, actions []scalingalgorithm.ScalingAction, taskAddRequest *iface.SignalTaskAddRequest, origin scalingActionProcessingLatencyOrigin) {
	if d.State == nil || d.State.Spec == nil {
		return
	}

	for _, action := range actions {
		if action.ScalingGroupKey == "" {
			d.logger.Warn("Scaling action misses spec key", "action", action.Action)
			continue
		}

		spec, specOk := d.State.Spec.ScalingGroupSpecs[action.ScalingGroupKey]
		if !specOk {
			d.logger.Warn("No compute provider spec for scale up action", "scaling_group_key", action.ScalingGroupKey)
			continue
		}

		// Every emission below is in the context of this single scaling group, so
		// bind its provider.
		p := d.forProvider(spec.Compute.ProviderType)

		switch action.Action {
		case scalingalgorithm.ActionTypeDeferredScalingDecision:
			if action.Count != nil {
				d.logger.Warn("Deferred scaling decision must not carry a count; dropping action", "scaling_group_key", action.ScalingGroupKey, "count", *action.Count)
				p.operationMetric(wcimetrics.OperationTypeDeferredScalingDecision).recordSkipped(wcimetrics.SkippedReasonInvalidCount)
				continue
			}
			// It fetches metrics, which the handover doesn't do; the status update stays.
			if d.preparingHandover {
				p.operationMetric(wcimetrics.OperationTypeDeferredScalingDecision).recordSkipped(wcimetrics.SkippedReasonMigrating)
				continue
			}
			if taskAddRequest == nil {
				d.logger.Error("Deferred scaling decision cannot be handled without source task-add request; dropping (only ProcessTaskAdd may return ActionTypeDeferredScalingDecision)", "scaling_group_key", action.ScalingGroupKey)
				p.operationMetric(wcimetrics.OperationTypeDeferredScalingDecision).recordSkipped(wcimetrics.SkippedReasonNoSourceRequest)
				continue
			}

			// Actions recorded before ScalingAction.EffectiveTaskTypes existed don't carry it; resolve their task types here, region-agnostically.
			effectiveTaskTypes := action.EffectiveTaskTypes
			if effectiveTaskTypes == nil {
				effectiveTaskTypes = d.State.Spec.EffectiveTaskTypesForGroup(action.ScalingGroupKey, "")
			}

			p.recordEvent(wcimetrics.DeferredScalingDecisionCount.Name())

			var resp HandleDeferredScalingDecisionActivityResponse
			if err := workflow.ExecuteActivity(
				workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: HandleDeferredScalingDecisionActivityTimeout, RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 2}}),
				d.a.HandleDeferredScalingDecision,
				HandleDeferredScalingDecisionActivityRequest{
					RequestContext: d.requestContext(),

					Request:         *taskAddRequest,
					ScalingGroupKey: action.ScalingGroupKey,

					ScalingGroupSpec:   spec,
					EffectiveTaskTypes: effectiveTaskTypes,
					ScalingStatus:      d.State.ScalingStatus[action.ScalingGroupKey],
				},
			).Get(ctx, &resp); err != nil {
				d.logger.Error("Failed to process deferred scaling decision", "namespace", d.NamespaceName, "deployment_name", d.DeploymentName, "scaling_group_key", action.ScalingGroupKey, "error", err)
				p.operationMetric(wcimetrics.OperationTypeDeferredScalingDecision).recordActivityError(err)
			} else {

				if resp.UpdatedScalingStatus != nil {
					d.State.ScalingStatus[action.ScalingGroupKey] = resp.UpdatedScalingStatus
				}
				d.handleActions(ctx, resp.Actions, nil, origin)
				p.operationMetric(wcimetrics.OperationTypeDeferredScalingDecision).recordSuccess()
			}

		case scalingalgorithm.ActionTypeInvokeWorker:
			if action.Count != nil && *action.Count != 1 {
				d.logger.Warn("Invalid count for action type invoke worker received", "count", *action.Count)
			}

			p.recordEvent(wcimetrics.ScaleUpCount.Name())

			now := workflow.Now(ctx)
			if err := workflow.ExecuteActivity(
				workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: InvokeWorkerActivityTimeout, RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 2}}),
				d.a.InvokeWorker,
				InvokeWorkerActivityRequest{
					RequestContext: d.requestContext(),
					ComputeConfig:  &spec.Compute,
				},
			).Get(ctx, nil); err != nil {
				d.logger.Warn("Failed to execute new worker instance activity", "namespace", d.NamespaceName, "deployment_name", d.DeploymentName, "error", err)

				// only application errors can indicate validation errors, so filtering for them first
				if appErr, ok := errors.AsType[*temporal.ApplicationError](err); ok {
					// TODO: filter out further transient errors to avoid the validation state oscillating
					// Scaling failed; nothing re-checked the config, so its findings stand.
					d.State.ValidationStatus = iface.NewValidationStatusFailed(now, appErr.Message(), d.findingsFromState()...)
					d.signalVersionWorkflow(ctx)
				}
				p.operationMetric(wcimetrics.OperationTypeInvokeWorker).recordActivityError(err)
			} else {
				p.operationMetric(wcimetrics.OperationTypeInvokeWorker).recordSuccess()

				p.recordLatency(ctx, origin, wcimetrics.OperationTypeInvokeWorker)
				// We are not setting stateChanged to true to avoid unneccessary CaNs here.
			}
		case scalingalgorithm.ActionTypeUpdateWorkerSetSize:
			count := int32(1)
			if action.Count != nil {
				if *action.Count < 0 {
					d.logger.Warn("Scaling action has invalid count value", "count", *action.Count)
					p.operationMetric(wcimetrics.OperationTypeUpdateWorkerSetSize).recordSkipped(wcimetrics.SkippedReasonInvalidRequest)
					continue
				}
				count = *action.Count
			}

			now := workflow.Now(ctx)
			if err := workflow.ExecuteActivity(
				workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: UpdateWorkerSetSizeActivityTimeout, RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 2}}),
				d.a.UpdateWorkerSetSize,
				UpdateWorkerSetSizeActivityRequest{
					RequestContext: d.requestContext(),
					ComputeConfig:  &spec.Compute,
					UpdatedSize:    count,
				},
			).Get(ctx, nil); err != nil {
				d.logger.Warn("Failed to execute update worker-set size activity", "namespace", d.NamespaceName, "deployment_name", d.DeploymentName, "error", err)

				// only application errors can indicate validation errors, so filtering for them first
				if appErr, ok := errors.AsType[*temporal.ApplicationError](err); ok {
					// TODO: filter out transient errors to avoid the validation state oscillating
					// Scaling failed; nothing re-checked the config, so its findings stand.
					d.State.ValidationStatus = iface.NewValidationStatusFailed(now, appErr.Message(), d.findingsFromState()...)
					d.signalVersionWorkflow(ctx)
				}
				p.operationMetric(wcimetrics.OperationTypeUpdateWorkerSetSize).recordActivityError(err)
			} else {
				p.operationMetric(wcimetrics.OperationTypeUpdateWorkerSetSize).recordSuccess()
				// Record the target worker-set size once the update was applied successfully.
				p.recordTargetWorkerCount(count)
				p.recordLatency(ctx, origin, wcimetrics.OperationTypeUpdateWorkerSetSize)
				// We are not setting stateChanged to true to avoid unneccessary CaNs here.
			}
		default:
			d.logger.Warn("Unknown scaling action", "action", action.Action)
		}
	}
}

func (d *WorkflowRunner) processPendingTaskAddSignals(ctx workflow.Context) {
	if d.State == nil || len(d.State.PendingTaskAddSignals) == 0 {
		return
	}

	pendingSignals := d.State.PendingTaskAddSignals
	d.State.PendingTaskAddSignals = nil
	for _, req := range pendingSignals {
		d.handleNoSyncMatchSignal(ctx, req)
	}
}

func (d *WorkflowRunner) queueTaskAddSignal(req *iface.SignalTaskAddRequest) {
	if req == nil {
		d.logger.Warn("Received nil task-add signal request; dropping")
		d.signalMetric(wcimetrics.SignalTypeTaskAdd).recordSkipped(wcimetrics.SkippedReasonInvalidRequest)
		return
	}
	if d.State == nil {
		d.State = &iface.WorkerControllerInstanceLocalState{}
	}
	if d.limitPendingTaskAddSignals && len(d.State.PendingTaskAddSignals) >= maxPendingTaskAddSignals {
		d.logger.Warn(
			"Dropping task-add signal because pending signal queue is full",
			"queue_size", len(d.State.PendingTaskAddSignals),
			"max_queue_size", maxPendingTaskAddSignals,
			"task_queue", req.TaskQueueName,
			"task_queue_type", req.TaskQueueType.String(),
			"sync_match", req.IsSyncMatch,
			"sync_match_batch", req.SyncMatchSignalsSinceLast,
			"no_sync_match_batch", req.NoSyncMatchSignalsSinceLast,
		)
		d.signalMetric(wcimetrics.SignalTypeTaskAdd).recordSkipped(wcimetrics.SkippedReasonQueueFull)
		return
	}
	d.State.PendingTaskAddSignals = append(d.State.PendingTaskAddSignals, req)
}

func (d *WorkflowRunner) processNextQueuedTaskAddSignal(ctx workflow.Context) bool {
	if d.State == nil || len(d.State.PendingTaskAddSignals) == 0 {
		return false
	}

	req := d.State.PendingTaskAddSignals[0]
	d.State.PendingTaskAddSignals[0] = nil
	d.State.PendingTaskAddSignals = d.State.PendingTaskAddSignals[1:]

	d.handleNoSyncMatchSignal(ctx, req)
	return true
}

func (d *WorkflowRunner) drainTaskAddSignalChannelToQueue() {
	if d.signalHandler == nil || d.signalHandler.taskAddSignalChannel == nil {
		return
	}

	for {
		var req *iface.SignalTaskAddRequest
		if !d.signalHandler.taskAddSignalChannel.ReceiveAsync(&req) {
			return
		}
		d.queueTaskAddSignal(req)
	}
}

// drainTaskAddSignalsForCaN rolls the channel into new queue entries, one per task queue; entries already in the
// queue may have been sent with an activation, so they never change.
func (d *WorkflowRunner) drainTaskAddSignalsForCaN() {
	if d.signalHandler == nil || d.signalHandler.taskAddSignalChannel == nil {
		return
	}
	if d.State == nil {
		d.State = &iface.WorkerControllerInstanceLocalState{}
	}
	open := len(d.State.PendingTaskAddSignals)
	for {
		var req *iface.SignalTaskAddRequest
		if !d.signalHandler.taskAddSignalChannel.ReceiveAsync(&req) {
			return
		}
		if req == nil {
			d.logger.Warn("Received nil task-add signal request; dropping")
			d.signalMetric(wcimetrics.SignalTypeTaskAdd).recordSkipped(wcimetrics.SkippedReasonInvalidRequest)
			continue
		}
		if d.limitPendingTaskAddSignals && len(d.State.PendingTaskAddSignals) >= maxPendingTaskAddSignals && !hasOpenEntry(d.State.PendingTaskAddSignals[open:], req) {
			d.logger.Warn("Dropping task-add signal because pending signal queue is full", "queue_size", len(d.State.PendingTaskAddSignals), "task_queue", req.TaskQueueName)
			d.signalMetric(wcimetrics.SignalTypeTaskAdd).recordSkipped(wcimetrics.SkippedReasonQueueFull)
			continue
		}
		d.State.PendingTaskAddSignals, _ = iface.RollUpTaskAdd(d.State.PendingTaskAddSignals, open, req)
		d.stateChanged = true
	}
}

func hasOpenEntry(open []*iface.SignalTaskAddRequest, req *iface.SignalTaskAddRequest) bool {
	for _, q := range open {
		if q != nil && q.TaskQueueName == req.TaskQueueName && q.TaskQueueType == req.TaskQueueType {
			return true
		}
	}
	return false
}

// nextConflictToken is unique per update and replay-stable; workflow.Now alone repeats for updates
// handled in the same workflow task.
func nextConflictToken(prev []byte, updateID string) []byte {
	h := sha256.New()
	h.Write(prev)
	h.Write([]byte(updateID))
	return h.Sum(nil)[:16]
}

func (d *WorkflowRunner) shouldContinueAsNew(ctx workflow.Context) bool {
	return d.deleteInstance || d.forceCAN || d.stateChanged || workflow.GetInfo(ctx).GetContinueAsNewSuggested()
}

func (d *WorkflowRunner) hasMinVersion(version WorkerControllerInstanceWorkflowVersion) bool {
	return d.workflowVersion >= version
}

func (d *WorkflowRunner) ensureEnabled(ctx workflow.Context) error {
	if !d.workerControllerEnabled(ctx) {
		return temporal.NewNonRetryableApplicationError(errWorkerControllerDisabledMessage, iface.ErrFailedPrecondition, nil)
	}
	return nil
}

func (d *WorkflowRunner) preUpdateChecks(ctx workflow.Context) error {
	err := d.ensureNotDeleted()
	if err != nil {
		return err
	}

	if workflow.GetInfo(ctx).GetContinueAsNewSuggested() {
		// History is too large, do not accept new updates until wf CaNs.
		// Since this needs workflow context we cannot do it in validators.
		return temporal.NewApplicationError(iface.ErrLongHistory, iface.ErrLongHistory)
	}
	return nil
}

func (d *WorkflowRunner) requestContext() RequestContext {
	return RequestContext{
		NamespaceName:     d.NamespaceName,
		DeploymentName:    d.DeploymentName,
		DeploymentBuildID: d.BuildId,
	}
}

func (d *WorkflowRunner) ensureNotDeleted() error {
	if d.deleteInstance {
		return temporal.NewNonRetryableApplicationError(iface.ErrInstanceDeleted, iface.ErrInstanceDeleted, nil)
	}
	return nil
}

func (d *WorkflowRunner) updateMemo(ctx workflow.Context) error {
	return workflow.UpsertMemo(ctx, map[string]any{
		iface.WorkerControllerInstanceMemoField: &iface.WorkerControllerInstanceMemo{
			DeploymentName: d.DeploymentName,
			BuildId:        d.BuildId,
			CreateTime:     d.State.CreateTime,
		},
	})
}

func getWorkflowVersion(ctx workflow.Context, unsafeWorkflowVersionGetter func() WorkerControllerInstanceWorkflowVersion) WorkerControllerInstanceWorkflowVersion {
	if workflow.GetVersion(ctx, "workflowVersionAdded", workflow.DefaultVersion, 0) >= 0 {
		var ver WorkerControllerInstanceWorkflowVersion
		err := workflow.MutableSideEffect(ctx, "workflowVersion",
			func(_ workflow.Context) any { return unsafeWorkflowVersionGetter() },
			func(a, b any) bool { return a == b }).
			Get(&ver)
		if err == nil {
			return ver
		}

		logger := workflow.GetLogger(ctx)
		logger.Warn("failed to retrieve intended workflow version", "error", err)
	}
	return 0
}

func (d *WorkflowRunner) workerControllerEnabled(ctx workflow.Context) bool {
	if !d.hasMinVersion(CheckWorkerControllerEnabledVersion) {
		return true // prior to this version, we weren't checking this flag, which is equivalent to if it were true
	}
	var enabled bool
	err := workflow.MutableSideEffect(ctx, "workerControllerEnabled",
		func(_ workflow.Context) any { return d.unsafeWorkerControllerEnabled() },
		func(a, b any) bool { return a == b }).
		Get(&enabled)
	if err == nil {
		return enabled
	}

	// To prevent failure to read the config flag from stalling serverless workers, default to true
	logger := workflow.GetLogger(ctx)
	logger.Warn("failed to retrieve workflow enabled flag", "error", err)
	return true
}

// signalVersionWorkflow sends the current ValidationStatus to the version workflow
// so the deployment workflow can maintain an aggregate validation summary in its memo.
func (d *WorkflowRunner) signalVersionWorkflow(ctx workflow.Context) {
	if !d.hasMinVersion(SignalVersionWorkflowVersion) {
		return
	}
	if d.State.ValidationStatus == nil {
		return
	}
	versionWfID := worker_versioning.WorkerDeploymentVersionWorkflowIDPrefix +
		worker_versioning.WorkerDeploymentVersionDelimiter +
		d.DeploymentName +
		worker_versioning.WorkerDeploymentVersionDelimiter +
		d.BuildId
	err := workflow.SignalExternalWorkflow(ctx, versionWfID, "", worker_versioning.SignalSyncValidationStatus, d.State.ValidationStatus).Get(ctx, nil)
	if err != nil {
		var notFound *serviceerror.NotFound
		if !errors.As(err, &notFound) {
			d.logger.Warn("failed to signal version workflow with validation status", "error", err, "version_wf_id", versionWfID)
		}
	}
}

// findingsFromState are everything the last run recorded.
func (d *WorkflowRunner) findingsFromState() []iface.ConfigFinding {
	if d.State == nil || d.State.ValidationStatus == nil {
		return nil
	}
	return d.State.ValidationStatus.Findings
}

// unreachableFindingsFromState are the reachability findings the last run recorded for these
// groups, the one check this run skipped.
func (d *WorkflowRunner) unreachableFindingsFromState(scalingGroups []string) []iface.ConfigFinding {
	var findings []iface.ConfigFinding
	for _, f := range d.findingsFromState() {
		if f.Type == iface.ConfigFindingTypeProviderUnreachable && slices.Contains(scalingGroups, f.ScalingGroup) {
			findings = append(findings, f)
		}
	}
	return findings
}

// errorFindingsMessage joins the messages of the error-severity findings, empty if there are none.
func errorFindingsMessage(findings []iface.ConfigFinding) string {
	var messages []string
	for _, f := range findings {
		if f.Severity == iface.ConfigFindingSeverityError {
			messages = append(messages, f.Message)
		}
	}
	return strings.Join(messages, "; ")
}

// findingsFromError reads the findings off the rejection, since a failed activity's response is
// discarded and the error is the only thing that reaches the workflow.
func findingsFromError(appErr *temporal.ApplicationError) []iface.ConfigFinding {
	var findings []iface.ConfigFinding
	if appErr == nil || appErr.Details(&findings) != nil {
		return nil
	}
	return findings
}

// validateSpec runs the spec checks, gating ones added later so replayed handlers decide as they did.
func validateSpec(ctx workflow.Context, spec *iface.WorkerControllerInstanceSpec) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	if workflow.GetVersion(ctx, workerSetTargetCheckPatch, workflow.DefaultVersion, 1) > workflow.DefaultVersion {
		return spec.ValidateWorkerSetTargets()
	}
	return nil
}
