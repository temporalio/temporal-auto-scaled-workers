package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/auto-scaled-workers/wci/client"
	"go.temporal.io/auto-scaled-workers/wci/handover"
	wcimetrics "go.temporal.io/auto-scaled-workers/wci/metrics"
	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
	"go.temporal.io/server/common/dynamicconfig"
)

const maxActivateMigrationBackoff = time.Minute

// handoverState is the run's workflow-to-CHASM handover state.
type handoverState struct {
	// migrating: the run hands over to CHASM and rejects updates.
	migrating bool
	// manualMigration: an operator asked to hand over at this run's CaN. Run-scoped, so a declined
	// or failed handover is not retried.
	manualMigration bool
}

// chasmRoutingEnabled: without routing, clients could not reach a migrated WCI and an update would
// recreate it as a workflow.
func (a *Activities) chasmRoutingEnabled() bool {
	if a.migrationClient == nil || a.dc == nil || a.namespace == nil {
		return false
	}
	return client.WorkerControllerCHASMRoutingEnabled.Get(a.dc)(a.namespace.Name().String())
}

// MigrationClient is the CHASM side of the two-phase handover to CHASM; the server provides it.
type MigrationClient interface {
	// CreateFromWorkflowState prepares the CHASM WCI: it stays inert and invisible until activated,
	// and aborts itself at expireTime.
	CreateFromWorkflowState(ctx context.Context, args *iface.WorkerControllerInstanceWorkflowArgs, token string, expireTime time.Time) error
	// ActivateMigration commits the handover. client.ErrMigrationAborted means the target expired,
	// was aborted or never existed; any other error is ambiguous.
	ActivateMigration(ctx context.Context, args *iface.WorkerControllerInstanceWorkflowArgs, token string, pendingTaskAdds []*iface.SignalTaskAddRequest) error
	// AbortMigration closes a pending target; a missing or already closed one is success.
	AbortMigration(ctx context.Context, args *iface.WorkerControllerInstanceWorkflowArgs, token string) error
	// RecordTaskAdds hands task-adds to the CHASM WCI; a missing or closed one takes none, which is success.
	RecordTaskAdds(ctx context.Context, args *iface.WorkerControllerInstanceWorkflowArgs, taskAdds []*iface.SignalTaskAddRequest) error
	// RunsProvider reports whether CHASM can run the compute provider type in the namespace.
	RunsProvider(namespaceName string, providerType iface.ComputeProviderType) bool
}

// chasmTarget is the workflow-to-CHASM handover target, reached through the server's MigrationClient.
type chasmTarget struct {
	client     MigrationClient
	pendingTTL func() time.Duration
}

var _ handover.Target[*CHASMMigrationRequest] = chasmTarget{}

// NewCHASMTarget is the workflow-to-CHASM target, for the server's conformance test.
func NewCHASMTarget(client MigrationClient, pendingTTL func() time.Duration) handover.Target[*CHASMMigrationRequest] {
	return chasmTarget{client: client, pendingTTL: pendingTTL}
}

func (t chasmTarget) Prepare(ctx context.Context, req *CHASMMigrationRequest) (handover.Outcome, error) {
	err := t.client.CreateFromWorkflowState(ctx, req.Args, req.Token, time.Now().Add(t.pendingTTL()))
	switch {
	case err == nil:
		return handover.Accepted, nil
	// CHASM can't run the spec, or already holds this WCI under another token or running.
	case errors.Is(err, client.ErrProviderNotSupportedOnCHASM), isAlreadyExists(err):
		return handover.Rejected, err
	default:
		return handover.Unclear, err
	}
}

func (t chasmTarget) Activate(ctx context.Context, req *CHASMMigrationRequest) (handover.Outcome, error) {
	err := t.client.ActivateMigration(ctx, req.Args, req.Token, req.PendingTaskAdds)
	switch {
	case err == nil:
		return handover.Accepted, nil
	case errors.Is(err, client.ErrMigrationAborted):
		return handover.Rejected, err
	default:
		return handover.Unclear, err
	}
}

func (t chasmTarget) Abort(ctx context.Context, req *CHASMMigrationRequest) (handover.Outcome, error) {
	if err := t.client.AbortMigration(ctx, req.Args, req.Token); err != nil {
		return handover.Unclear, err
	}
	return handover.Accepted, nil
}

func isAlreadyExists(err error) bool {
	_, ok := errors.AsType[*serviceerror.AlreadyExists](err)
	return ok
}

// migrateToCHASM hands the WCI to CHASM with a two-phase commit and reports whether CHASM now owns it.
// Updates are rejected throughout; task-adds still scale until the first activation, which carries the
// statuses. CHASM is pending, inert and invisible until activated.
func (d *WorkflowRunner) migrateToCHASM(ctx workflow.Context) bool {
	// Session WCIs aren't supported on CHASM.
	if d.IsSession() {
		return false
	}
	if !d.hasMinVersion(MigrateToCHASMVersion) || !d.chasmMigrationGateOpen(ctx, "chasmMigrationGate") {
		return false
	}
	d.migrating = true
	outcome := d.handOverToCHASM(ctx, workflow.GetInfo(ctx).WorkflowExecution.RunID)
	d.migrating = outcome == migrationOutcomeMigrated
	d.metrics.WithTags(map[string]string{wcimetrics.MigrationOutcomeTagName: outcome}).Counter(wcimetrics.CHASMMigrationCount.Name()).Inc(1)
	return d.migrating
}

// returnTaskAddsTimeout bounds how long an unactivated run keeps retrying to hand its task-adds back.
const returnTaskAddsTimeout = 5 * time.Minute

const (
	migrationOutcomeMigrated = "migrated"
	migrationOutcomeFailed   = "failed"
	// CHASM refused the prepare: it can't run the spec, or already holds the WCI.
	migrationOutcomeRejected = "rejected"
	migrationOutcomeAborted  = "aborted"
)

// Handover steps run as regular activities, so history records that each started. Prepare and abort get one
// attempt: an ambiguous prepare aborts, and a failed abort leaves the target to expire.
func handoverOnceOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{StartToCloseTimeout: MigrateToCHASMActivityTimeout, RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 1}}
}

// Activate retries on the server until the answer is definitive: CHASM may be live after any attempt.
func handoverActivateOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		StartToCloseTimeout: MigrateToCHASMActivityTimeout,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: maxActivateMigrationBackoff},
	}
}

func (d *WorkflowRunner) handOverToCHASM(ctx workflow.Context, token string) string {
	onceCtx := workflow.WithActivityOptions(ctx, handoverOnceOptions())
	req := func() *CHASMMigrationRequest {
		return &CHASMMigrationRequest{Args: d.WorkerControllerInstanceWorkflowArgs, Token: token, PendingTaskAdds: d.State.PendingTaskAddSignals}
	}

	prepared, err := d.prepareCHASM(ctx, onceCtx, req())
	switch handover.Of(prepared, err) {
	case handover.Unclear:
		// Nothing is live on CHASM before activation, so an unclear prepare is safe to abort.
		d.logger.Warn("Failed to prepare CHASM migration, staying a workflow", "error", err)
		d.abortCHASMMigration(onceCtx, req())
		return migrationOutcomeFailed
	case handover.Rejected:
		return migrationOutcomeRejected
	case handover.Accepted:
	}
	if !d.chasmMigrationGateOpen(ctx, "chasmMigrationGateCommit") {
		d.abortCHASMMigration(onceCtx, req())
		return migrationOutcomeAborted
	}

	// Commit point: only a definitive answer ends it, even if the run is cancelled. The run freezes here: later
	// task-adds queue for CHASM, and every activation carries the same statuses.
	commitCtx, _ := workflow.NewDisconnectedContext(ctx)
	activateCtx := workflow.WithActivityOptions(commitCtx, handoverActivateOptions())
	d.drainTaskAddSignalsForCaN()
	switch d.activateCHASM(commitCtx, activateCtx, req) {
	case handover.Accepted:
		// Task-adds that arrived while activate retried go out here.
		d.forwardTaskAdds(commitCtx, activateCtx, req)
		return migrationOutcomeMigrated
	default:
		return migrationOutcomeAborted
	}
}

// prepareCHASM serves task-adds while CHASM prepares, so scaling doesn't pause for the round trip.
func (d *WorkflowRunner) prepareCHASM(ctx, onceCtx workflow.Context, req *CHASMMigrationRequest) (bool, error) {
	var prepared, done bool
	var err error
	sel := workflow.NewSelector(ctx)
	sel.AddFuture(workflow.ExecuteActivity(onceCtx, d.a.PrepareCHASMMigration, req), func(f workflow.Future) {
		err = f.Get(ctx, &prepared)
		done = true
	})
	if d.signalHandler != nil && d.signalHandler.taskAddSignalChannel != nil {
		sel.AddReceive(d.signalHandler.taskAddSignalChannel, func(c workflow.ReceiveChannel, _ bool) {
			var taskAdd *iface.SignalTaskAddRequest
			c.Receive(ctx, &taskAdd)
			d.handleNoSyncMatchSignal(ctx, taskAdd)
		})
	}
	d.preparingHandover = true
	for !done {
		sel.Select(ctx)
	}
	d.preparingHandover = false
	return prepared, err
}

// activateCHASM returns once activation is accepted or rejected. The activity retries on the server; it only
// fails here if it can't be retried, and CHASM may still be live, so it is scheduled again.
func (d *WorkflowRunner) activateCHASM(ctx, activateCtx workflow.Context, req func() *CHASMMigrationRequest) handover.Outcome {
	for {
		var activated bool
		err := workflow.ExecuteActivity(activateCtx, d.a.ActivateCHASMMigration, req()).Get(ctx, &activated)
		if outcome := handover.Of(activated, err); outcome != handover.Unclear {
			return outcome
		}
		d.logger.Warn("CHASM migration activation failed without retry, scheduling it again", "error", err)
		if err := workflow.Sleep(ctx, maxActivateMigrationBackoff); err != nil {
			d.logger.Warn("Activation retry interrupted", "error", err)
		}
	}
}

// forwardTaskAdds re-sends the queue through activation until a drain finds nothing new; CHASM applies
// only entries past those it has. The run can't complete past an unread signal, so the last drain sees all.
func (d *WorkflowRunner) forwardTaskAdds(ctx, activateCtx workflow.Context, req func() *CHASMMigrationRequest) {
	for {
		sent := len(d.State.PendingTaskAddSignals)
		d.drainTaskAddSignalsForCaN()
		if len(d.State.PendingTaskAddSignals) == sent {
			return
		}
		if d.activateCHASM(ctx, activateCtx, req) == handover.Rejected {
			return
		}
	}
}

func (d *WorkflowRunner) abortCHASMMigration(onceCtx workflow.Context, req *CHASMMigrationRequest) {
	// Best effort: the pending target also expires on its own.
	if err := workflow.ExecuteActivity(onceCtx, d.a.AbortCHASMMigration, req).Get(onceCtx, nil); err != nil {
		d.logger.Warn("Failed to abort CHASM migration; the target expires on its own", "error", err)
	}
}

func (d *WorkflowRunner) chasmMigrationGateOpen(ctx workflow.Context, id string) bool {
	var open bool
	err := workflow.MutableSideEffect(ctx, id,
		func(_ workflow.Context) any {
			return d.a.chasmMigrationGateOpen(d.DeploymentName, d.BuildId, d.manualMigration)
		},
		func(a, b any) bool { return a == b }).
		Get(&open)
	return err == nil && open
}

func (d *WorkflowRunner) validateMigrateToCHASM(_ *iface.MigrateToCHASMRequest) error {
	if err := d.ensureNotDeleted(); err != nil {
		return err
	}
	if err := d.ensureNotMigrating(); err != nil {
		return err
	}
	if !d.hasMinVersion(MigrateToCHASMVersion) {
		return temporal.NewApplicationError("workflow version does not support migration to CHASM", iface.ErrFailedPrecondition)
	}
	if d.IsSession() {
		return temporal.NewApplicationError("session worker controller instances can't migrate to CHASM", iface.ErrFailedPrecondition)
	}
	// Advisory: the gate re-checks routing at prepare and commit.
	if !d.a.chasmRoutingEnabled() {
		return temporal.NewApplicationError("CHASM routing is disabled for this namespace", iface.ErrFailedPrecondition)
	}
	// CHASM would refuse the prepare anyway; refusing here tells the caller now.
	if d.State == nil || d.State.Spec == nil {
		return nil
	}
	for id, spec := range d.State.Spec.ScalingGroupSpecs {
		if provider := spec.Compute.ProviderType; !d.a.migrationClient.RunsProvider(d.NamespaceName, provider) {
			return temporal.NewApplicationError(fmt.Sprintf("scaling group %s: compute provider %s can't run on CHASM in this namespace", id, provider), iface.ErrFailedPrecondition)
		}
	}
	return nil
}

// handleMigrateToCHASM returns once accepted; the handover runs at the CaN it forces.
func (d *WorkflowRunner) handleMigrateToCHASM(_ workflow.Context, _ *iface.MigrateToCHASMRequest) error {
	d.manualMigration = true
	d.forceCAN = true
	return nil
}

// awaitMigrationActivation keeps a run started by CHASM → workflow migration inert until CHASM commits.
func (d *WorkflowRunner) awaitMigrationActivation(ctx workflow.Context) (bool, error) {
	pending := d.PendingMigration
	var activated, aborted bool
	validate := func(req *iface.MigrationTokenRequest) error {
		if req == nil || req.Token != pending.Token {
			return temporal.NewApplicationError("migration token mismatch", iface.ErrFailedPrecondition)
		}
		if aborted {
			return temporal.NewApplicationError("migration aborted", iface.ErrFailedPrecondition)
		}
		return nil
	}
	// Stays registered after activation, so CHASM's later forwards land here too.
	if err := workflow.SetUpdateHandlerWithOptions(ctx, iface.UpdateActivateMigration, func(_ workflow.Context, req *iface.MigrationTokenRequest) error {
		activated = true
		d.applyCHASMTaskAdds(req)
		return nil
	}, workflow.UpdateHandlerOptions{Validator: validate}); err != nil {
		return false, err
	}
	if err := workflow.SetUpdateHandlerWithOptions(ctx, iface.UpdateAbortMigration, func(_ workflow.Context, _ *iface.MigrationTokenRequest) error {
		aborted = true
		return nil
	}, workflow.UpdateHandlerOptions{Validator: func(req *iface.MigrationTokenRequest) error {
		if err := validate(req); err != nil {
			return err
		}
		if activated {
			return temporal.NewApplicationError("migration already activated", iface.ErrFailedPrecondition)
		}
		return nil
	}}); err != nil {
		return false, err
	}

	timeout := max(pending.ExpireTime.AsTime().Sub(workflow.Now(ctx)), 0)
	if _, err := workflow.AwaitWithTimeout(ctx, timeout, func() bool { return activated || aborted }); err != nil {
		return false, err
	}
	// Re-read the flag: an activation accepted in the same task as the expiry must still win.
	if !activated {
		d.logger.Info("Pending migration not activated; completing", "aborted", aborted)
		// The run stays open while it hands task-adds back; a late activation must not land on it.
		aborted = true
		return false, nil
	}
	d.PendingMigration = nil
	d.ActivatedMigrationToken = pending.Token
	return true, nil
}

// returnTaskAddsToCHASM hands the task-adds signalled to a run that was never activated (a stale router cache)
// back to CHASM. The run can't complete past an unread signal, so the last drain sees all.
func (d *WorkflowRunner) returnTaskAddsToCHASM(ctx workflow.Context) {
	ch := workflow.GetSignalChannel(ctx, iface.SignalTaskAdd)
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout:    MigrateToCHASMActivityTimeout,
		ScheduleToCloseTimeout: returnTaskAddsTimeout,
		RetryPolicy:            &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: maxActivateMigrationBackoff},
	})
	for {
		var adds []*iface.SignalTaskAddRequest
		for {
			var req *iface.SignalTaskAddRequest
			if !ch.ReceiveAsync(&req) {
				break
			}
			if req != nil {
				adds, _ = iface.RollUpTaskAdd(adds, 0, req)
			}
		}
		if len(adds) == 0 {
			return
		}
		ret := &CHASMMigrationRequest{Args: d.WorkerControllerInstanceWorkflowArgs, PendingTaskAdds: adds}
		if err := workflow.ExecuteActivity(actx, d.a.ReturnTaskAddsToCHASM, ret).Get(ctx, nil); err != nil {
			d.logger.Warn("Failed to return task-adds to CHASM; dropping them", "error", err, "entries", len(adds))
			d.signalMetric(wcimetrics.SignalTypeTaskAdd).recordSkipped(wcimetrics.SkippedReasonMigrating)
		}
	}
}

// rejectUpdatesWhilePending answers a pending run's regular updates with the retryable ErrMigrationPending rather than
// the SDK's unknown-update error. The regular handlers replace these once the run is activated.
func (d *WorkflowRunner) rejectUpdatesWhilePending(ctx workflow.Context) error {
	pending := temporal.NewApplicationError(iface.ErrMigrationPending, iface.ErrMigrationPending)
	if err := workflow.SetUpdateHandlerWithOptions(ctx, iface.UpdateWorkerControllerInstance, d.handleUpdateInstance, workflow.UpdateHandlerOptions{
		Validator: func(*iface.UpdateWorkerControllerInstanceRequest) error { return pending },
	}); err != nil {
		return err
	}
	if err := workflow.SetUpdateHandlerWithOptions(ctx, iface.DeleteWorkerControllerInstance, d.handleDeleteInstance, workflow.UpdateHandlerOptions{
		Validator: func(*iface.DeleteWorkerControllerInstanceRequest) error { return pending },
	}); err != nil {
		return err
	}
	if err := workflow.SetUpdateHandlerWithOptions(ctx, iface.ValidateWorkerControllerInstanceSpec, d.handleValidateSpec, workflow.UpdateHandlerOptions{
		Validator: func(*iface.ValidateSpecRequest) error { return pending },
	}); err != nil {
		return err
	}
	return workflow.SetUpdateHandlerWithOptions(ctx, iface.UpdateMigrateToCHASM, d.handleMigrateToCHASM, workflow.UpdateHandlerOptions{
		Validator: func(*iface.MigrateToCHASMRequest) error { return pending },
	})
}

// applyCHASMTaskAdds queues the task-adds CHASM held while migrating, skipping those already applied.
func (d *WorkflowRunner) applyCHASMTaskAdds(req *iface.MigrationTokenRequest) {
	if req.FirstTaskAddSeq <= 0 {
		return
	}
	for i, taskAdd := range req.TaskAdds {
		if seq := req.FirstTaskAddSeq + int64(i); seq > d.AppliedCHASMTaskAddSeq {
			d.AppliedCHASMTaskAddSeq = seq
			d.appliedCHASMTaskAdds++
			d.queueTaskAddSignal(taskAdd)
		}
	}
}

// acceptRetriedActivation answers an activation retried after this chain continued as new: CHASM's
// task may not have seen the first answer, and a rejection would make it resume next to this run.
func (d *WorkflowRunner) acceptRetriedActivation(ctx workflow.Context) error {
	if d.ActivatedMigrationToken == "" {
		return nil
	}
	return workflow.SetUpdateHandlerWithOptions(ctx, iface.UpdateActivateMigration, func(_ workflow.Context, req *iface.MigrationTokenRequest) error {
		d.applyCHASMTaskAdds(req)
		return nil
	}, workflow.UpdateHandlerOptions{Validator: func(req *iface.MigrationTokenRequest) error {
		if req == nil || req.Token != d.ActivatedMigrationToken {
			return temporal.NewApplicationError("migration token mismatch", iface.ErrFailedPrecondition)
		}
		return nil
	}})
}

func (d *WorkflowRunner) ensureNotMigrating() error {
	if d.migrating {
		return temporal.NewApplicationError(iface.ErrMigrationPending, iface.ErrMigrationPending)
	}
	return nil
}

// chasmMigrationGateOpen is read through a MutableSideEffect, so it may consult dynamic config.
// A manual migration skips the rollout gate but still needs routing.
func (a *Activities) chasmMigrationGateOpen(deploymentName, buildID string, manual bool) bool {
	if !a.chasmRoutingEnabled() {
		return false
	}
	ns := a.namespace.Name().String()
	if manual {
		return true
	}
	// Guards high-traffic namespaces against cell-wide migration settings.
	if client.WorkerControllerCHASMMigrationManualOnly.Get(a.dc)(ns) || !client.WorkerControllerCHASMMigrationEnabled.Get(a.dc)(ns) {
		return false
	}
	// Rollout key: do not change while a rollout is in progress.
	return dynamicconfig.RolloutAccepts([]byte(deploymentName+"\x00"+buildID), client.WorkerControllerCHASMMigrationRolloutPercent.Get(a.dc)(ns))
}

// CHASMMigrationRequest carries one step of the two-phase handover to CHASM.
type CHASMMigrationRequest struct {
	Args            *iface.WorkerControllerInstanceWorkflowArgs `json:"args"`
	Token           string                                      `json:"token"`
	PendingTaskAdds []*iface.SignalTaskAddRequest               `json:"pending_task_adds,omitempty"`
}

func (a *Activities) chasmTarget() chasmTarget {
	return chasmTarget{client: a.migrationClient, pendingTTL: client.WorkerControllerCHASMMigrationPendingTTL.Get(a.dc)}
}

// handoverResult keeps the activities' (bool, error) results, recorded in history: an Unclear outcome is the
// error, so the workflow reads it back with handover.Of.
func handoverResult(outcome handover.Outcome, err error) (bool, error) {
	switch outcome {
	case handover.Accepted:
		return true, nil
	case handover.Rejected:
		return false, nil
	default:
		return false, err
	}
}

// PrepareCHASMMigration creates the pending CHASM WCI; false means stay a workflow.
func (a *Activities) PrepareCHASMMigration(ctx context.Context, req *CHASMMigrationRequest) (bool, error) {
	if a.migrationClient == nil {
		return false, nil
	}
	return handoverResult(a.chasmTarget().Prepare(ctx, req))
}

// ActivateCHASMMigration commits; false means the target is gone, so the workflow keeps the WCI.
func (a *Activities) ActivateCHASMMigration(ctx context.Context, req *CHASMMigrationRequest) (bool, error) {
	if a.migrationClient == nil {
		return false, nil
	}
	return handoverResult(a.chasmTarget().Activate(ctx, req))
}

// ReturnTaskAddsToCHASM sends an unactivated pending run's task-adds to CHASM, which kept the WCI.
func (a *Activities) ReturnTaskAddsToCHASM(ctx context.Context, req *CHASMMigrationRequest) error {
	if a.migrationClient == nil {
		return nil
	}
	// CHASM adds each entry to its counts, so a retry resumes after the entries it already took.
	sent := 0
	if activity.HasHeartbeatDetails(ctx) {
		if err := activity.GetHeartbeatDetails(ctx, &sent); err != nil {
			activity.GetLogger(ctx).Warn("Unreadable task-add progress; resending from the start", "error", err)
			sent = 0
		}
	}
	for i := max(sent, 0); i < len(req.PendingTaskAdds); i++ {
		if err := a.migrationClient.RecordTaskAdds(ctx, req.Args, req.PendingTaskAdds[i:i+1]); err != nil {
			return err
		}
		activity.RecordHeartbeat(ctx, i+1)
	}
	return nil
}

func (a *Activities) AbortCHASMMigration(ctx context.Context, req *CHASMMigrationRequest) error {
	if a.migrationClient == nil {
		return nil
	}
	_, err := a.chasmTarget().Abort(ctx, req)
	return err
}
