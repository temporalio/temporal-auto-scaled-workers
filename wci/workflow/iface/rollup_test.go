package iface

import (
	"testing"

	"github.com/stretchr/testify/require"

	enumspb "go.temporal.io/api/enums/v1"
)

func TestRollUpTaskAdd(t *testing.T) {
	add := func(name string, typ enumspb.TaskQueueType, sync bool, noSync int) *SignalTaskAddRequest {
		return &SignalTaskAddRequest{TaskQueueName: name, TaskQueueType: typ, IsSyncMatch: sync, NoSyncMatchSignalsSinceLast: noSync}
	}
	wf, act := enumspb.TASK_QUEUE_TYPE_WORKFLOW, enumspb.TASK_QUEUE_TYPE_ACTIVITY

	var queue []*SignalTaskAddRequest
	var grew bool
	queue, grew = RollUpTaskAdd(queue, 0, add("q", wf, true, 0))
	require.True(t, grew)
	queue, grew = RollUpTaskAdd(queue, 0, add("q", wf, false, 0))
	require.False(t, grew)
	queue, _ = RollUpTaskAdd(queue, 0, add("q", act, true, 0))
	queue, _ = RollUpTaskAdd(queue, 0, add("other", wf, true, 0))
	require.Len(t, queue, 3, "one entry per task queue name and type")
	require.Equal(t, &SignalTaskAddRequest{TaskQueueName: "q", TaskQueueType: wf, SyncMatchSignalsSinceLast: 1, NoSyncMatchSignalsSinceLast: 1}, queue[0],
		"a sync and a no-sync event: no-sync, each counted")

	sent := queue[0]
	queue, grew = RollUpTaskAdd(queue, 3, add("q", wf, false, 2))
	require.True(t, grew, "an add after a send opens a new entry")
	require.Same(t, sent, queue[0])
	require.Equal(t, 1, queue[0].NoSyncMatchSignalsSinceLast, "sent entries never change")
	queue, _ = RollUpTaskAdd(queue, 3, add("q", wf, true, 0))
	require.Equal(t, &SignalTaskAddRequest{TaskQueueName: "q", TaskQueueType: wf, SyncMatchSignalsSinceLast: 1, NoSyncMatchSignalsSinceLast: 2}, queue[3])
}
