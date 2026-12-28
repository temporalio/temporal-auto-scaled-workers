package scalingalgorithm

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
)

// Every path stamps and compares times with the injected clock, so CHASM decides on the component clock. Each
// prior time sits just before the fixed clock: wall time would see it long past and act.
var fixedNow = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func fixedClock(t *testing.T) func() time.Time {
	t.Helper()
	return func() time.Time { return fixedNow }
}

func TestNoSyncProcessTaskAddUsesTheClock(t *testing.T) {
	a := newNoSync()
	ctx := WithClock(t.Context(), fixedClock(t))
	noSync := iface.SignalTaskAddRequest{NoSyncMatchSignalsSinceLast: 1}

	resp, err := a.ProcessTaskAdd(ctx, iface.ScalingAlgorithmConfig{}, nil, noSync)
	require.NoError(t, err)
	require.Len(t, resp.Actions, 1)
	assert.Equal(t, fixedNow.UnixMilli(), resp.Status[stateLastScaleUpTimestampKey])

	withinCooloff := iface.ScalingAlgorithmStatus{stateLastScaleUpTimestampKey: fixedNow.UnixMilli() - configNoSyncScaleUpCooloffMsDefault/2}
	resp, err = a.ProcessTaskAdd(ctx, iface.ScalingAlgorithmConfig{}, withinCooloff, noSync)
	require.NoError(t, err)
	assert.Empty(t, resp.Actions, "still cooling off by the injected clock")
}

func TestNoSyncInvokePerTaskUsesTheClock(t *testing.T) {
	a := newNoSync()
	ctx := WithClock(t.Context(), fixedClock(t))
	cfg := iface.ScalingAlgorithmConfig{configNoSyncInvokePerTaskKey: true}

	resp, err := a.ProcessTaskAdd(ctx, cfg, nil, iface.SignalTaskAddRequest{NoSyncMatchSignalsSinceLast: 2})
	require.NoError(t, err)
	require.Len(t, resp.Actions, 2)
	assert.Equal(t, fixedNow.UnixMilli(), resp.Status[stateLastScaleUpTimestampKey])
}

func TestNoSyncProcessMetricsPollUsesTheClock(t *testing.T) {
	a := newNoSync()
	ctx := WithClock(t.Context(), fixedClock(t))
	backlog := ScalingMetricsSnapshot{Workflow: &iface.QueueTypeScalingMetrics{LastBacklogCount: 5}}

	resp, err := a.ProcessMetricsPoll(ctx, iface.ScalingAlgorithmConfig{}, nil, backlog)
	require.NoError(t, err)
	require.Len(t, resp.Actions, 1)
	assert.Equal(t, fixedNow.UnixMilli(), resp.Status[stateLastScaleUpTimestampKey])

	withinCooloff := iface.ScalingAlgorithmStatus{stateLastScaleUpTimestampKey: fixedNow.UnixMilli() - configNoSyncScaleUpCooloffMsDefault/2}
	resp, err = a.ProcessMetricsPoll(ctx, iface.ScalingAlgorithmConfig{}, withinCooloff, backlog)
	require.NoError(t, err)
	assert.Empty(t, resp.Actions, "still cooling off by the injected clock")
}

func TestRateBasedProcessMetricsPollUsesTheClock(t *testing.T) {
	a := newRateBased()
	ctx := WithClock(t.Context(), fixedClock(t))
	scaleUp := iface.ScalingAlgorithmConfig{
		configRateBasedEWMAAlphaKey:                  float64(1),
		configRateBasedInitialPerConsumerCapacityKey: float64(2),
		configRateBasedTargetBacklogDrainRateKey:     float64(0),
		configRateBasedUtilizationTargetKey:          float64(0.8),
		configRateBasedHalfinWhittBetaKey:            float64(0.5),
		configRateBasedMaxScaleUpStepKey:             int64(4),
		configRateBasedScaleUpCooldownMsKey:          int64(60_000),
	}
	arrivals := ScalingMetricsSnapshot{Workflow: &iface.QueueTypeScalingMetrics{LastArrivalRate: 20}}

	t.Run("scale-up", func(t *testing.T) {
		state := iface.ScalingAlgorithmStatus{stateRateBasedWorkerCount: int64(2), stateRateBasedLastScaleUpTimestamp: fixedNow.UnixMilli() - 120_000}
		resp, err := a.ProcessMetricsPoll(ctx, scaleUp, state, arrivals)
		require.NoError(t, err)
		require.Len(t, resp.Actions, 1)
		assert.Equal(t, fixedNow.UnixMilli(), resp.Status.GetInt64Field(stateRateBasedLastScaleUpTimestamp, 0))
	})
	t.Run("scale-up cooldown", func(t *testing.T) {
		state := iface.ScalingAlgorithmStatus{stateRateBasedWorkerCount: int64(2), stateRateBasedLastScaleUpTimestamp: fixedNow.UnixMilli() - 1_000}
		resp, err := a.ProcessMetricsPoll(ctx, scaleUp, state, arrivals)
		require.NoError(t, err)
		assert.Empty(t, resp.Actions, "still cooling down by the injected clock")
	})
	t.Run("scale-down", func(t *testing.T) {
		state := iface.ScalingAlgorithmStatus{
			stateRateBasedWorkerCount:              int64(3),
			stateRateBasedEWMAArrivalRate:          float64(0),
			stateRateBasedLastNoSyncMatchTimestamp: fixedNow.UnixMilli() - int64(time.Hour/time.Millisecond),
			stateRateBasedLastScaleDownTimestamp:   fixedNow.UnixMilli() - int64(time.Hour/time.Millisecond),
		}
		resp, err := a.ProcessMetricsPoll(ctx, iface.ScalingAlgorithmConfig{}, state, ScalingMetricsSnapshot{Workflow: &iface.QueueTypeScalingMetrics{}})
		require.NoError(t, err)
		require.Len(t, resp.Actions, 1)
		assert.Equal(t, fixedNow.UnixMilli(), resp.Status.GetInt64Field(stateRateBasedLastScaleDownTimestamp, 0))
	})
}
