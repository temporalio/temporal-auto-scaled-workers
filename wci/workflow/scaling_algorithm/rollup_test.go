package scalingalgorithm

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
)

// A handover replays its queue at once, so an entry rolled up from a batch must decide as the batch replayed.
func TestRolledUpTaskAddDecidesAsTheBatch(t *testing.T) {
	batches := map[string][]iface.SignalTaskAddRequest{
		"sync_only":         {{IsSyncMatch: true}, {IsSyncMatch: true, SyncMatchSignalsSinceLast: 2}},
		"mixed":             {{IsSyncMatch: true}, {IsSyncMatch: false}, {IsSyncMatch: true, NoSyncMatchSignalsSinceLast: 3}},
		"no_sync_uncounted": {{IsSyncMatch: false}, {IsSyncMatch: false}, {IsSyncMatch: false}},
		"no_sync_counted":   {{IsSyncMatch: false, NoSyncMatchSignalsSinceLast: 2}, {IsSyncMatch: false}, {IsSyncMatch: true, NoSyncMatchSignalsSinceLast: 4}},
	}
	algos := map[string]struct {
		algo   ScalingAlgorithm
		config iface.ScalingAlgorithmConfig
	}{
		"no_sync":          {newNoSync(), iface.ScalingAlgorithmConfig{}},
		"no_sync_per_task": {newNoSync(), iface.ScalingAlgorithmConfig{configNoSyncInvokePerTaskKey: true}},
		"rate_based":       {newRateBased(), iface.ScalingAlgorithmConfig{}},
	}
	for algoName, a := range algos {
		for batchName, batch := range batches {
			t.Run(algoName+"/"+batchName, func(t *testing.T) {
				ctx := WithClock(t.Context(), fixedClock(t))
				var replayed iface.ScalingAlgorithmStatus
				replayedActions := map[ActionType]int{}
				var queue []*iface.SignalTaskAddRequest
				for _, event := range batch {
					resp, err := a.algo.ProcessTaskAdd(ctx, a.config, replayed, event)
					require.NoError(t, err)
					replayed = resp.Status
					for _, action := range resp.Actions {
						replayedActions[action.Action]++
					}
					queue, _ = iface.RollUpTaskAdd(queue, 0, &event)
				}
				require.Len(t, queue, 1)

				resp, err := a.algo.ProcessTaskAdd(ctx, a.config, nil, *queue[0])
				require.NoError(t, err)
				merged := map[ActionType]int{}
				for _, action := range resp.Actions {
					merged[action.Action]++
				}
				// A deferred decision re-reads metrics, so one is as good as several.
				require.Equal(t, replayedActions[ActionTypeDeferredScalingDecision] > 0, merged[ActionTypeDeferredScalingDecision] > 0)
				delete(replayedActions, ActionTypeDeferredScalingDecision)
				delete(merged, ActionTypeDeferredScalingDecision)
				require.Equal(t, replayedActions, merged)
				require.Equal(t, replayed, resp.Status)
			})
		}
	}
}
