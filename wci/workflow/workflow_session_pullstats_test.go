package workflow

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	wcimetrics "go.temporal.io/auto-scaled-workers/wci/metrics"
	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	scalingalgorithm "go.temporal.io/auto-scaled-workers/wci/workflow/scaling_algorithm"
)

const testSessionNormalQueue = "test-normal-queue"

// newSessionPollTestEnv returns a session env whose args carry the normal queue name, so the
// session WCI polls its sticky queue. resp is what every poll returns.
func newSessionPollTestEnv(t *testing.T, resp PullStatsActivityResponse) *sessionTestEnv {
	h := newSessionTestEnv(t, SessionModeVersion, true)
	h.args.Session.SessionNormalQueue = testSessionNormalQueue
	h.pullStats = func(*PullStatsActivityRequest) (*PullStatsActivityResponse, error) {
		r := resp
		return &r, nil
	}
	return h
}

func backlogPollResponse() PullStatsActivityResponse {
	return PullStatsActivityResponse{
		Actions:         []scalingalgorithm.ScalingAction{{ScalingGroupKey: "workflow", Action: scalingalgorithm.ActionTypeInvokeWorker}},
		NextPollSeconds: uint32(maxPollInterval.Seconds()),
		BacklogObserved: true,
	}
}

// The poll timer is armed for session WCIs, and each poll describes the session queue.
func TestSessionPullStats_PollsSessionQueue(t *testing.T) {
	h := newSessionPollTestEnv(t, PullStatsActivityResponse{NextPollSeconds: uint32(maxPollInterval.Seconds())})
	h.deleteAt(sessionInitDuration + 3*maxPollInterval - time.Second)

	require.NoError(t, h.run())
	require.Len(t, h.pullStatsReqs, 2)
	assert.Equal(t, []time.Duration{sessionInitDuration + maxPollInterval, sessionInitDuration + 2*maxPollInterval}, h.pullStatsAt)
	req := h.pullStatsReqs[0]
	assert.Equal(t, testSessionQueue, req.SessionQueue)
	assert.Equal(t, testSessionNormalQueue, req.SessionNormalQueue)
	assert.Equal(t, testSessionID, req.SessionID)
	assert.Equal(t, newTestInvokeSpec(), req.Spec)
	assert.Equal(t, int64(2), h.operationCount(wcimetrics.OperationTypePullStats, wcimetrics.SkippedReasonNone))
	assert.Empty(t, h.invokeReqs)
}

// A poll that sees a backlog invokes through the poll path, with the session ID, and resets
// the idle timer, so the session doesn't idle out while tasks wait.
func TestSessionPullStats_BacklogInvokesAndResetsIdle(t *testing.T) {
	h := newSessionPollTestEnv(t, backlogPollResponse())
	h.idleTimeout = maxPollInterval + time.Minute
	h.deleteAt(sessionInitDuration + 4*maxPollInterval)

	require.NoError(t, h.run())
	assert.Len(t, h.pullStatsReqs, 3, "polling continues past the idle timeout")
	require.Len(t, h.invokeReqs, 3)
	assert.Equal(t, testSessionID, h.invokeReqs[0].SessionID)
	assert.Zero(t, h.operationCount(wcimetrics.OperationTypeSessionIdle, wcimetrics.SkippedReasonNone))
}

// Polls without a backlog don't count as session activity.
func TestSessionPullStats_NoBacklogDoesNotResetIdle(t *testing.T) {
	h := newSessionPollTestEnv(t, PullStatsActivityResponse{NextPollSeconds: uint32(maxPollInterval.Seconds())})
	h.idleTimeout = maxPollInterval + time.Minute

	require.NoError(t, h.run())
	assert.Len(t, h.pullStatsReqs, 1)
	assert.Equal(t, sessionInitDuration+h.idleTimeout, h.elapsed())
	assert.Equal(t, int64(1), h.operationCount(wcimetrics.OperationTypeSessionIdle, wcimetrics.SkippedReasonNone))
}

// A sticky queue with no single-session worker bound is skipped: no invoke, no idle reset,
// and polling continues.
func TestSessionPullStats_QueueNotBoundSkips(t *testing.T) {
	h := newSessionPollTestEnv(t, PullStatsActivityResponse{
		NextPollSeconds: uint32(maxPollInterval.Seconds()),
		SkipReason:      wcimetrics.SkippedReasonSessionQueueNotBound,
		BacklogObserved: true,
	})
	h.idleTimeout = maxPollInterval + time.Minute

	require.NoError(t, h.run())
	assert.Len(t, h.pullStatsReqs, 1)
	assert.Equal(t, sessionInitDuration+h.idleTimeout, h.elapsed(), "a skipped poll doesn't reset the idle timer")
	assert.Empty(t, h.invokeReqs)
	assert.Equal(t, int64(1), h.operationCount(wcimetrics.OperationTypePullStats, wcimetrics.SkippedReasonSessionQueueNotBound))
	assert.Zero(t, h.operationCount(wcimetrics.OperationTypePullStats, wcimetrics.SkippedReasonNone))
}

func TestSessionPullStats_QueueNotBoundKeepsPolling(t *testing.T) {
	h := newSessionPollTestEnv(t, PullStatsActivityResponse{
		NextPollSeconds: uint32(maxPollInterval.Seconds()),
		SkipReason:      wcimetrics.SkippedReasonSessionQueueNotBound,
	})
	h.deleteAt(sessionInitDuration + 3*maxPollInterval - time.Second)

	require.NoError(t, h.run())
	assert.Len(t, h.pullStatsReqs, 2)
	assert.Empty(t, h.invokeReqs)
	assert.Equal(t, int64(2), h.operationCount(wcimetrics.OperationTypePullStats, wcimetrics.SkippedReasonSessionQueueNotBound))
}

// Session WCIs started by a hook that didn't send the normal queue name don't poll at all.
func TestSessionPullStats_MissingNormalQueueSkipsPolling(t *testing.T) {
	h := newSessionTestEnv(t, SessionModeVersion, true)
	h.deleteAt(sessionTestDeleteAt)

	require.NoError(t, h.run())
	assert.Empty(t, h.pullStatsReqs)
	assert.Equal(t, int64(1), h.operationCount(wcimetrics.OperationTypePullStats, wcimetrics.SkippedReasonSessionNormalQueueMissing))
}

// The next poll time carried over continue-as-new is honoured by the next run.
func TestSessionPullStats_NextPollTimeSurvivesContinueAsNew(t *testing.T) {
	h := newSessionPollTestEnv(t, PullStatsActivityResponse{NextPollSeconds: uint32(maxPollInterval.Seconds())})
	h.args.State = sessionWithSpecState(nil)
	h.args.State.NextPollTime = timestamppb.New(h.start.Add(90 * time.Second))
	h.deleteAt(maxPollInterval)

	require.NoError(t, h.run())
	assert.Equal(t, []time.Duration{90 * time.Second}, h.pullStatsAt)
	assert.NotContains(t, h.calls, "init")
}

// A poll result's next poll time is persisted in state, so it is carried over continue-as-new.
func TestSessionPullStats_NextPollTimeCarriedIntoContinueAsNew(t *testing.T) {
	h := newSessionPollTestEnv(t, PullStatsActivityResponse{NextPollSeconds: 120})
	h.args.State = sessionWithSpecState(nil)
	h.env.RegisterDelayedCallback(func() { h.env.SetContinueAsNewSuggested(true) }, maxPollInterval+time.Minute)

	h.env.ExecuteWorkflow(iface.WorkerControllerInstanceWorkflowType, h.args)
	require.True(t, h.env.IsWorkflowCompleted())
	args := requireContinuedAsNew(t, h.env.GetWorkflowError())
	require.NotNil(t, args.State.NextPollTime)
	assert.WithinDuration(t, h.start.Add(maxPollInterval+120*time.Second), args.State.NextPollTime.AsTime(), 0)
	assert.Equal(t, testSessionNormalQueue, args.Session.SessionNormalQueue)
}
