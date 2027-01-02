package workflow

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	sdkworker "go.temporal.io/sdk/worker"
	sdkworkflow "go.temporal.io/sdk/workflow"
)

// TestReplaySessionIdleTimeoutConfigChange replays a session WCI history recorded with a 3s
// idle timeout (floor lowered to 1ms). The run started after continue-as-new with a carried
// LastNoSyncSignalTime 1s in the past, armed a timer for the remaining ~2s, and completed
// when it fired. The replay uses a different configured timeout: a longer one would re-arm
// the timer instead of completing, and a shorter one would start no timer at all. Both
// replay cleanly only because the timeout is read through a MutableSideEffect.
//
// The history was generated against a dev server (temporal server start-dev) with stub
// activities; the spec and LastNoSyncSignalTime came in through the start args.
func TestReplaySessionIdleTimeoutConfigChange(t *testing.T) {
	file := filepath.Join("testdata", "replay-session", "session_idle_timer_fires_and_completes.json")
	restoreFloor := minSessionIdleTimeout
	minSessionIdleTimeout = time.Millisecond
	t.Cleanup(func() { minSessionIdleTimeout = restoreFloor })

	activities := NewActivities(nil, nil, nil, nil, nil, nil, nil)
	for name, timeout := range map[string]time.Duration{
		"recorded timeout": 3 * time.Second,
		"longer timeout":   time.Hour,
		"shorter timeout":  time.Millisecond,
	} {
		t.Run(name, func(t *testing.T) {
			replayer := sdkworker.NewWorkflowReplayer()
			replayer.RegisterWorkflowWithOptions(func(ctx sdkworkflow.Context, args *iface.WorkerControllerInstanceWorkflowArgs) error {
				return Workflow(ctx,
					func() WorkerControllerInstanceWorkflowVersion { return SessionModeVersion },
					func() bool { return true },
					func() int { return 100 },
					func() time.Duration { return time.Minute },
					args, activities,
					WithSessionIdleTimeout(func() time.Duration { return timeout }))
			}, sdkworkflow.RegisterOptions{Name: iface.WorkerControllerInstanceWorkflowType})
			require.NoError(t, replayer.ReplayWorkflowHistoryFromJSONFile(nil, file))
		})
	}
}
