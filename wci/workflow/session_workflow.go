package workflow

import (
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	wcimetrics "go.temporal.io/auto-scaled-workers/wci/metrics"
	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	// Amount of time a session instance can sit idle prior to completing to garbage collect
	DefaultSessionIdleTimeout = 24 * time.Hour
	// MinSessionIdleTimeout bounds the configured idle timeout from below.
	MinSessionIdleTimeout = time.Minute
)

// minSessionIdleTimeout is the effective floor; exposed for integration tests
var minSessionIdleTimeout = MinSessionIdleTimeout

// WorkflowOption configures optional WorkflowRunner settings.
type WorkflowOption func(*WorkflowRunner)

// WithSessionIdleTimeout applies the idleTimeout option to workflow runner
func WithSessionIdleTimeout(getter func() time.Duration) WorkflowOption {
	return func(d *WorkflowRunner) {
		d.unsafeSessionIdleTimeout = getter
	}
}

// Session mode: a WCI started with session args (args.Session != nil) scales a single session's sticky queue. It takes
// its spec from the parent version WCI (re-read on every processed no-sync task-add signal), only invokes workers on
// no-sync task-add signals, completes after the idle timeout without one. Currently, PullStats is not supported for
// sticky queues, so there is a gap in session support until the matching team implements a solution. Everything in this file only runs on the session branch, so version WCIs
// keep their command sequence.

// checkSessionMode fails the run with a non-retryable error if session mode is not
// supported by the effective workflow version or the session args are invalid.
func (d *WorkflowRunner) checkSessionMode() error {
	if !d.hasMinVersion(SessionModeVersion) {
		d.logger.Error("Session WCI started on a workflow version without session mode", "workflow_version", d.workflowVersion, "min_version", SessionModeVersion)
		d.operationMetric(wcimetrics.OperationTypeSessionInit).recordFailure(wcimetrics.ErrorTypeSessionModeNotSupported)
		return temporal.NewNonRetryableApplicationError("session mode requires a newer worker controller instance workflow version", iface.ErrSessionModeNotSupported, nil)
	}
	if err := d.Session.Validate(); err != nil {
		d.operationMetric(wcimetrics.OperationTypeSessionInit).recordFailure(wcimetrics.ErrorTypeInvalidRequest)
		return temporal.NewNonRetryableApplicationError(err.Error(), "InvalidArgument", err)
	}
	return nil
}

// initSessionFromParent resolves the session's spec from the parent version WCI on the first
// run. After continue-as-new the spec is already in state and the parent is not queried again.
// It returns the activity's error if the parent could not be read. When the parent is
// unavailable or has no session-capable group, it marks the instance deleted (markDeleted),
// so the caller completes the run when d.deleteInstance is set; that also covers a delete
// that landed while the activity ran.
func (d *WorkflowRunner) initSessionFromParent(ctx workflow.Context) error {
	if d.State.Spec != nil && len(d.State.Spec.ScalingGroupSpecs) > 0 {
		return nil
	}

	var resp InitSessionFromParentResponse
	if err := workflow.ExecuteActivity(
		workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: InitSessionFromParentActivityTimeout,
			RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, MaximumAttempts: 5},
		}),
		d.a.InitSessionFromParent,
		&InitSessionFromParentRequest{RequestContext: d.requestContext()},
	).Get(ctx, &resp); err != nil {
		d.logger.Error("Failed to initialize session WCI from parent version WCI", "error", err)
		d.operationMetric(wcimetrics.OperationTypeSessionInit).recordActivityError(err)
		return err
	}

	if resp.Spec == nil || len(resp.Spec.ScalingGroupSpecs) == 0 {
		reason := sessionUnavailableSkipReason(resp.UnavailableReason)
		d.logger.Info("Session WCI cannot be initialized from parent version WCI; completing", "reason", resp.UnavailableReason, "dropped_groups", resp.DroppedGroups)
		d.operationMetric(wcimetrics.OperationTypeSessionInit).recordSkipped(reason)
		d.markDeleted()
		return nil
	}

	if len(resp.DroppedGroups) > 0 {
		d.logger.Info("Session WCI ignores parent scaling groups whose provider does not support sessions", "dropped_groups", resp.DroppedGroups)
	}
	d.State.Spec = resp.Spec
	// The parent was just read, so the first signal processed in this run skips the refresh.
	d.sessionSpecFresh = true
	d.operationMetric(wcimetrics.OperationTypeSessionInit).recordSuccess()
	return nil
}

// ensureNotSession rejects updates whose config would otherwise come from the parent.
func (d *WorkflowRunner) ensureNotSession() error {
	if d.IsSession() {
		return temporal.NewNonRetryableApplicationError("session worker controller instances take their config from the version worker controller instance", iface.ErrSessionInstanceReadOnly, nil)
	}
	return nil
}

func (d *WorkflowRunner) sessionID() string {
	if d.IsSession() {
		return d.Session.SessionID
	}
	return ""
}

// sessionIdleTimeout returns the configured idle timeout, clamped to the minimum. It reads
// dynamic config, so workflow code must only use it through recordedSessionIdleTimeout.
func (d *WorkflowRunner) sessionIdleTimeout() time.Duration {
	timeout := DefaultSessionIdleTimeout
	if d.unsafeSessionIdleTimeout != nil {
		timeout = d.unsafeSessionIdleTimeout()
	}
	return max(timeout, minSessionIdleTimeout)
}

// recordedSessionIdleTimeout reads the idle timeout through a MutableSideEffect.
func (d *WorkflowRunner) recordedSessionIdleTimeout(ctx workflow.Context) time.Duration {
	var timeout time.Duration
	err := workflow.MutableSideEffect(ctx, "sessionIdleTimeout",
		func(_ workflow.Context) any { return d.sessionIdleTimeout() },
		func(a, b any) bool { return a == b }).
		Get(&timeout)
	if err == nil {
		return timeout
	}

	d.logger.Warn("failed to retrieve session idle timeout, using the default", "error", err)
	return DefaultSessionIdleTimeout
}

func (d *WorkflowRunner) sessionQueue() string {
	if !d.IsSession() {
		return ""
	}
	return d.Session.SessionQueue
}

func (d *WorkflowRunner) sessionNormalQueue() string {
	if !d.IsSession() {
		return ""
	}
	return d.Session.SessionNormalQueue
}

// sessionPollingEnabled reports whether this run arms the metrics poll timer. Version WCIs
// always poll. Session WCIs poll their sticky queue, which can only be described together
// with the session's normal queue name; session WCIs started by a hook that didn't send it
// skip polling for the run.
func (d *WorkflowRunner) sessionPollingEnabled() bool {
	if !d.IsSession() {
		return true
	}
	if d.Session.SessionNormalQueue == "" {
		d.logger.Warn("Session args have no normal task queue name; not polling the session queue in this run", "session_queue", d.Session.SessionQueue)
		d.operationMetric(wcimetrics.OperationTypePullStats).recordSkipped(wcimetrics.SkippedReasonSessionNormalQueueMissing)
		return false
	}
	return true
}

// updateStateLastSignalTime records a processed no-sync task-add signal, which pushes out the
// idle deadline. It does not set stateChanged: the time is carried in state at the next CaN.
func (d *WorkflowRunner) updateStateLastSignalTime(ctx workflow.Context) {
	d.State.LastNoSyncSignalTime = timestamppb.New(workflow.Now(ctx))
}

// sessionIdleTimer tracks the single outstanding idle timer of a session WCI run.
type sessionIdleTimer struct {
	timeout  time.Duration
	timerCtx workflow.Context
	timerSel workflow.Selector
	// fired is set by the timer callback. The main loop then decides, in
	// checkSessionIdle, whether to complete or re-arm. While it is set, no timer is
	// outstanding.
	fired bool
}

// armSessionIdleTimer arms the idle timer. The session WCI completes once no no-sync
// task-add signal has been processed for the idle timeout. The start of the session counts
// as activity. The last activity time is persisted in state, so the deadline survives
// continue-as-new; a past-due deadline fires immediately.
//
// The timer callback only wakes the main loop. Completion is decided by checkSessionIdle
// in the main loop, so task-add signals accepted before the deadline check are processed
// first and never dropped.
func (d *WorkflowRunner) armSessionIdleTimer(ctx, timerCtx workflow.Context, timerSel workflow.Selector) {
	// Recorded once at run start. Dynamic config changes take effect at the next CaN.
	d.sessionIdle = &sessionIdleTimer{timeout: d.recordedSessionIdleTimeout(ctx), timerCtx: timerCtx, timerSel: timerSel}
	if d.State.LastNoSyncSignalTime == nil {
		d.updateStateLastSignalTime(ctx)
	}
	d.addSessionIdleTimer(d.sessionIdleRemaining(ctx))
}

// sessionIdleRemaining returns the time left until the idle deadline, or 0 once it passed.
func (d *WorkflowRunner) sessionIdleRemaining(ctx workflow.Context) time.Duration {
	return max(d.State.LastNoSyncSignalTime.AsTime().Add(d.sessionIdle.timeout).Sub(workflow.Now(ctx)), 0)
}

func (d *WorkflowRunner) addSessionIdleTimer(next time.Duration) {
	t := d.sessionIdle
	t.fired = false
	timerFuture := workflow.NewTimer(t.timerCtx, next)
	t.timerSel.AddFuture(timerFuture, func(f workflow.Future) {
		if err := f.Get(t.timerCtx, nil); err != nil {
			d.logger.Debug("Session idle timer cancelled, not re-arming", "error", err)
			return
		}
		t.fired = true
	})
}

// checkSessionIdle runs in the main loop after the timer selector. Once the idle timer has
// fired it completes the session WCI if the idle deadline has passed and no task-add signal
// is pending in state or buffered on the signal channel. If the deadline moved (a no-sync
// signal was processed), the timer is re-armed for the remainder. If signals are still
// pending, they are processed first and the check runs again on the next loop iteration.
func (d *WorkflowRunner) checkSessionIdle(ctx workflow.Context) {
	if !d.IsSession() || d.sessionIdle == nil || !d.sessionIdle.fired || d.deleteInstance {
		return
	}
	if next := d.sessionIdleRemaining(ctx); next > 0 {
		d.addSessionIdleTimer(next)
		return
	}
	// Move anything buffered on the channel into the queue so it is processed before
	// completing.
	d.drainTaskAddSignalChannelToQueue()
	if d.hasQueuedTaskAdds() {
		return
	}
	d.logger.Info("Session WCI has been idle for the idle timeout; completing", "idle_timeout", d.sessionIdle.timeout, "last_no_sync_signal_time", d.State.LastNoSyncSignalTime.AsTime())
	d.operationMetric(wcimetrics.OperationTypeSessionIdle).recordSuccess()
	d.markDeleted()
}

// refreshSessionSpec re-reads the parent version WCI's spec before a no-sync task-add
// signal is processed. It returns done=true when the session WCI completes because the
// parent is gone or has no session-capable group left; the signal must then not invoke.
// Otherwise the parent's spec is applied as is. If the parent cannot be read, the current
// spec is kept and the signal is still processed.
func (d *WorkflowRunner) refreshSessionSpec(ctx workflow.Context) (done bool) {
	if d.sessionSpecFresh {
		d.sessionSpecFresh = false
		return false
	}
	recorder := d.operationMetric(wcimetrics.OperationTypeSessionSpecRefresh)

	var resp RefreshSessionSpecResponse
	if err := workflow.ExecuteActivity(
		workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: RefreshSessionSpecActivityTimeout,
			RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, MaximumAttempts: 3},
		}),
		d.a.RefreshSessionSpec,
		&RefreshSessionSpecRequest{RequestContext: d.requestContext()},
	).Get(ctx, &resp); err != nil {
		d.logger.Warn("Failed to refresh session spec from parent version WCI; keeping the current spec", "error", err)
		recorder.recordActivityError(err)
		return false
	}

	if resp.Spec == nil || len(resp.Spec.ScalingGroupSpecs) == 0 {
		reason := sessionUnavailableSkipReason(resp.UnavailableReason)
		d.logger.Info("Parent version WCI is no longer available to the session WCI; completing", "reason", resp.UnavailableReason, "dropped_groups", resp.DroppedGroups)
		recorder.recordSkipped(reason)
		d.markDeleted()
		return true
	}

	recorder.recordSuccess()
	if len(resp.DroppedGroups) > 0 {
		d.logger.Info("Parent version WCI has groups the session WCI cannot use", "dropped_groups", resp.DroppedGroups)
	}
	d.applyParentSpec(resp.Spec)
	// A delete may have landed while the activity ran.
	return d.deleteInstance
}

// sessionUnavailableSkipReason maps a parent read's UnavailableReason to a skip reason.
func sessionUnavailableSkipReason(unavailableReason string) wcimetrics.SkippedReason {
	if unavailableReason == SessionInitReasonNotSupportedBySpec {
		return wcimetrics.SkippedReasonSessionNotSupportedBySpec
	}
	return wcimetrics.SkippedReasonSessionParentUnavailable
}

// applyParentSpec replaces the session's spec with the parent's. The scaling status of
// groups that still exist is kept; that of removed groups is dropped. It does not set
// stateChanged: a change can't be told apart from a re-read of the same spec, so forcing a
// CaN here would CaN after every processed no-sync signal. The new spec is carried over on
// the next CaN triggered by another state change or ContinueAsNewSuggested.
func (d *WorkflowRunner) applyParentSpec(spec *iface.WorkerControllerInstanceSpec) {
	d.State.Spec = spec
	for key := range d.State.ScalingStatus {
		if _, ok := spec.ScalingGroupSpecs[key]; !ok {
			delete(d.State.ScalingStatus, key)
		}
	}
}
