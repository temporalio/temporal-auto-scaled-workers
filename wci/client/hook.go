package client

import (
	"context"
	"errors"
	"sync"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	wcimetrics "go.temporal.io/auto-scaled-workers/wci/metrics"
	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	"go.temporal.io/server/common/cluster"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/log/tag"
	"go.temporal.io/server/common/metrics"
	"go.temporal.io/server/common/namespace"
	"go.temporal.io/server/service/matching/hooks"
)

const taskAddSignalTimeout = time.Second

type (
	taskHookFactoryImpl struct {
		logger          log.Logger
		client          Client
		dc              *dynamicconfig.Collection
		metricsHandler  metrics.Handler
		nsRegistry      namespace.Registry
		clusterMetadata cluster.Metadata
	}

	signalBatchDetails struct {
		timestamp        time.Time
		syncMatchCount   int
		noSyncMatchCount int
	}

	taskHookImpl struct {
		logger         log.Logger
		client         Client
		dc             *dynamicconfig.Collection
		metricsHandler metrics.Handler

		nsRegistry      namespace.Registry
		clusterMetadata cluster.Metadata

		namespace       *namespace.Namespace
		taskQueueName   string
		taskQueueType   enumspb.TaskQueueType
		isSticky        bool
		stickyQueueName string

		lastSignalMu      sync.Mutex
		lastSignalDetails map[string]*signalBatchDetails
	}
)

var (
	_ hooks.TaskHookFactory = (*taskHookFactoryImpl)(nil)
	_ hooks.TaskHook        = (*taskHookImpl)(nil)
)

func (thf *taskHookFactoryImpl) Create(details *hooks.TaskHookFactoryCreateDetails) hooks.TaskHook {
	if details == nil || details.Namespace == nil || details.Partition == nil {
		return nil
	}

	if !WorkerControllerEnabled.Get(thf.dc)(details.Namespace.Name().String()) {
		return nil
	}

	isSticky := details.Partition.Kind() == enumspb.TASK_QUEUE_KIND_STICKY
	var stickyQueueName string
	if isSticky {
		// Session WCIs are opt-in per namespace; with the flag off sticky partitions get no hook, as before.
		if !WorkerControllerSessionEnabled.Get(thf.dc)(details.Namespace.Name().String()) {
			return nil
		}
		// hooks.TaskQueuePartition doesn't expose the sticky name; *tqid.StickyPartition does.
		sp, ok := details.Partition.(interface{ StickyName() string })
		if !ok || sp.StickyName() == "" {
			return nil
		}
		stickyQueueName = sp.StickyName()
	}

	return &taskHookImpl{
		logger:         thf.logger,
		client:         thf.client,
		dc:             thf.dc,
		metricsHandler: thf.metricsHandler,

		nsRegistry:      thf.nsRegistry,
		clusterMetadata: thf.clusterMetadata,

		namespace:     details.Namespace,
		taskQueueName: details.Partition.TaskQueue().Name(),
		taskQueueType: details.Partition.TaskQueue().TaskType(),

		isSticky:        isSticky,
		stickyQueueName: stickyQueueName,

		lastSignalDetails: map[string]*signalBatchDetails{},
	}
}

func (th *taskHookImpl) Start() {
}

func (th *taskHookImpl) Stop() {
}

func (th *taskHookImpl) ProcessTaskAdd(ctx context.Context, event *hooks.TaskAddHookDetails) {
	if event == nil || event.DeploymentVersion == nil {
		return
	}
	if !WorkerControllerEnabled.Get(th.dc)(th.namespace.Name().String()) {
		return
	}
	if th.isSticky {
		th.processSessionTaskAdd(ctx, event)
		return
	}
	th.processVersionTaskAdd(ctx, event)
}

func (th *taskHookImpl) processVersionTaskAdd(ctx context.Context, event *hooks.TaskAddHookDetails) {
	workflowID := GenerateWorkerControllerInstanceWorkflowID(event.DeploymentVersion)

	// batch signals per WCI in minSignalInterval* time buckets (the session path doesn't batch no-sync tasks)
	syncMatchBatchCount, noSyncMatchBatchCount, skip := th.batchMatchSignals(ctx, workflowID, event.IsSyncMatch)
	if skip {
		return
	}

	// Standby clusters also get task adds, but the instance workflow can only be signaled where the namespace is active.
	// Matching's state can be stale during a failover; skipping here may drop a needed signal, but the next poll picks up the backlog.
	if !th.namespaceActiveHere() {
		wcimetrics.TaskAddNamespaceNotActiveCount.With(th.metricsHandler).Record(1)
		return
	}

	request := &iface.SignalTaskAddRequest{
		TaskQueueName:               th.taskQueueName,
		TaskQueueType:               th.taskQueueType,
		IsSyncMatch:                 event.IsSyncMatch,
		NoSyncMatchSignalsSinceLast: noSyncMatchBatchCount,
		SyncMatchSignalsSinceLast:   syncMatchBatchCount,
		LoadedSingleSessionQueues:   event.LoadedSingleSessionQueues,
	}

	// Bound the time this adds to matching's AddTask.
	signalCtx, cancel := context.WithTimeout(ctx, taskAddSignalTimeout)
	defer cancel()
	err := th.client.SignalTaskAddEvent(signalCtx, th.namespace, event.DeploymentVersion, request)
	if err == nil {
		return
	}
	// Matching's state can be stale during a failover; history is authoritative and rejects the signal, so treat it as a skip.
	var notActiveErr *serviceerror.NamespaceNotActive
	if errors.As(err, &notActiveErr) {
		wcimetrics.TaskAddNamespaceNotActiveCount.With(th.metricsHandler).Record(1)
		return
	}
	// No WCI, or a closed one; the router returns the last backend's miss, which may be a closed CHASM WCI.
	var notFound *serviceerror.NotFound
	if errors.As(err, &notFound) || errors.Is(err, ErrInstanceClosed) {
		return
	}
	// Mid-migration to the workflow backend; the next poll covers the dropped signal.
	if errors.Is(err, ErrMigrationPending) {
		return
	}
	th.recordSignalError(th.metricsHandler, err, "Failed to signal task add event", workflowID)
}

func (th *taskHookImpl) processSessionTaskAdd(ctx context.Context, event *hooks.TaskAddHookDetails) {
	// Re-checked on every task so turning the flag off takes effect without reloading partitions.
	if !WorkerControllerSessionEnabled.Get(th.dc)(th.namespace.Name().String()) {
		return
	}
	sessionID := event.SingleSessionOptions.WorkerStableIdentity
	if sessionID == "" {
		return
	}
	metricsHandler := th.metricsHandler.WithTags(metrics.StringTag(wcimetrics.SessionTagName, wcimetrics.SessionTagValue(true)))
	version := event.DeploymentVersion
	workflowID := GenerateSessionWorkerControllerInstanceWorkflowID(version.GetDeploymentName(), version.GetBuildId(), sessionID)

	// Every no-sync session task needs its own invoke, so no-sync tasks are never batched here: each one is sent
	// right away with a count of 1, carrying any held sync-match count. Sync-only tasks are still batched.
	var syncMatchBatchCount, noSyncMatchBatchCount int
	if event.IsSyncMatch {
		var skip bool
		syncMatchBatchCount, noSyncMatchBatchCount, skip = th.batchMatchSignals(ctx, workflowID, true)
		if skip {
			return
		}
	} else {
		syncMatchBatchCount = th.takeHeldSyncMatchCount(workflowID)
		noSyncMatchBatchCount = 1
	}

	// Same standby-cluster skip as the version path: the session WCI can only be started where the namespace is active.
	if !th.namespaceActiveHere() {
		wcimetrics.TaskAddNamespaceNotActiveCount.With(metricsHandler).Record(1)
		return
	}

	session := &iface.WorkerControllerInstanceSessionArgs{
		SessionID:          sessionID,
		SessionQueue:       th.stickyQueueName,
		SessionNormalQueue: th.taskQueueName,
	}
	request := &iface.SignalTaskAddRequest{
		TaskQueueName:               th.stickyQueueName,
		TaskQueueType:               th.taskQueueType,
		IsSyncMatch:                 event.IsSyncMatch,
		NoSyncMatchSignalsSinceLast: noSyncMatchBatchCount,
		SyncMatchSignalsSinceLast:   syncMatchBatchCount,
		LoadedSingleSessionQueues:   event.LoadedSingleSessionQueues,
	}

	if err := th.client.NotifySessionTaskAdd(ctx, th.namespace, version, session, request); err != nil {
		var notActiveErr *serviceerror.NamespaceNotActive
		if errors.As(err, &notActiveErr) {
			wcimetrics.TaskAddNamespaceNotActiveCount.With(metricsHandler).Record(1)
			return
		}
		th.recordSignalError(metricsHandler, err, "Failed to notify session worker controller instance of task add", workflowID)
	}
}

// recordSignalError classifies a hook RPC error into the busy / canceled / error metrics.
func (th *taskHookImpl) recordSignalError(metricsHandler metrics.Handler, err error, msg string, workflowID string) {
	var resourceExhaustedErr *serviceerror.ResourceExhausted
	if errors.As(err, &resourceExhaustedErr) && resourceExhaustedErr.Cause == enumspb.RESOURCE_EXHAUSTED_CAUSE_BUSY_WORKFLOW {
		// 'Workflow is busy' error - emit a metric and move on
		wcimetrics.WorkflowBusyCount.With(metricsHandler).Record(1)
		return
	}
	if errors.Is(err, context.Canceled) {
		// Caller went away (e.g. the AddTask request was canceled) - emit a metric and move on
		wcimetrics.TaskAddContextCanceledCount.With(metricsHandler).Record(1)
		return
	}
	th.logger.Error(msg, tag.Error(err), tag.WorkflowID(workflowID))
	wcimetrics.TaskMatchErrorCount.With(metricsHandler).Record(1)
}

// namespaceActiveHere reports whether the namespace is active in this cluster.
func (th *taskHookImpl) namespaceActiveHere() bool {
	if th.nsRegistry == nil || th.clusterMetadata == nil {
		return true
	}
	ns, err := th.nsRegistry.GetNamespaceByID(th.namespace.ID())
	if err != nil {
		return true
	}
	return ns.ActiveInCluster(th.clusterMetadata.GetCurrentClusterName())
}

// takeHeldSyncMatchCount returns the sync-match count held for workflowID and starts a new batch, as a sent batch
// would, so the count is sent exactly once. Used by the session path, which sends no-sync tasks without batching.
func (th *taskHookImpl) takeHeldSyncMatchCount(workflowID string) int {
	th.lastSignalMu.Lock()
	defer th.lastSignalMu.Unlock()

	held := 0
	if last := th.lastSignalDetails[workflowID]; last != nil {
		held = last.syncMatchCount
	}
	th.lastSignalDetails[workflowID] = &signalBatchDetails{timestamp: time.Now()}
	return held
}

func (th *taskHookImpl) batchMatchSignals(_ context.Context, workflowID string, isSyncMatch bool) (int, int, bool) {
	now := time.Now()

	th.lastSignalMu.Lock()
	defer th.lastSignalMu.Unlock()

	last, ok := th.lastSignalDetails[workflowID]
	if !ok || last == nil {
		last = &signalBatchDetails{
			timestamp:        time.Unix(0, 0),
			syncMatchCount:   0,
			noSyncMatchCount: 0,
		}
	}

	if isSyncMatch {
		last.syncMatchCount++
	} else {
		last.noSyncMatchCount++
	}

	minSignalIntervalSyncMatch := WorkerControllerMinSignalIntervalSyncMatchMilliseconds.Get(th.dc)(th.namespace.Name().String())
	if minSignalIntervalSyncMatch <= 0 {
		minSignalIntervalSyncMatch = 60_000
	}
	sendBy := last.timestamp.Add(time.Duration(minSignalIntervalSyncMatch) * time.Millisecond)
	if last.noSyncMatchCount > 0 {
		minSignalIntervalNoSyncMatch := WorkerControllerMinSignalIntervalNoSyncMatchMilliseconds.Get(th.dc)(th.namespace.Name().String())
		if minSignalIntervalNoSyncMatch <= 0 {
			minSignalIntervalNoSyncMatch = 500
		}
		sendBy = last.timestamp.Add(time.Duration(minSignalIntervalNoSyncMatch) * time.Millisecond)
	}

	if sendBy.Before(now) {
		th.lastSignalDetails[workflowID] = &signalBatchDetails{
			timestamp:        now,
			syncMatchCount:   0,
			noSyncMatchCount: 0,
		}
		return last.syncMatchCount, last.noSyncMatchCount, false
	}
	th.lastSignalDetails[workflowID] = last
	return last.syncMatchCount, last.noSyncMatchCount, true
}
