package iface

// RollUpTaskAdd merges add into the entry for its task queue at or after open, or appends it. Entries before open
// were sent, and the target marks them applied, so they never change. It returns the queue and whether it grew.
func RollUpTaskAdd(queue []*SignalTaskAddRequest, open int, add *SignalTaskAddRequest) ([]*SignalTaskAddRequest, bool) {
	for i := max(open, 0); i < len(queue); i++ {
		if q := queue[i]; q != nil && q.TaskQueueName == add.TaskQueueName && q.TaskQueueType == add.TaskQueueType {
			queue[i] = mergeTaskAdds(q, add)
			return queue, false
		}
	}
	return append(queue, add), true
}

// mergeTaskAdds decides as both replayed together: the algorithms read only the no-sync trigger and count, and each
// event counts at least itself, so per-task invokes add up.
func mergeTaskAdds(a, b *SignalTaskAddRequest) *SignalTaskAddRequest {
	return &SignalTaskAddRequest{
		TaskQueueName:               a.TaskQueueName,
		TaskQueueType:               a.TaskQueueType,
		IsSyncMatch:                 a.IsSyncMatch && b.IsSyncMatch,
		SyncMatchSignalsSinceLast:   eventCount(a.SyncMatchSignalsSinceLast, a.IsSyncMatch) + eventCount(b.SyncMatchSignalsSinceLast, b.IsSyncMatch),
		NoSyncMatchSignalsSinceLast: eventCount(a.NoSyncMatchSignalsSinceLast, !a.IsSyncMatch) + eventCount(b.NoSyncMatchSignalsSinceLast, !b.IsSyncMatch),
		LoadedSingleSessionQueues:   b.LoadedSingleSessionQueues,
	}
}

func eventCount(count int, self bool) int {
	if count == 0 && self {
		return 1
	}
	return count
}
