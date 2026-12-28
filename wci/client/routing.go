package client

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	deploymentpb "go.temporal.io/api/deployment/v1"
	"go.temporal.io/api/serviceerror"
	wcimetrics "go.temporal.io/auto-scaled-workers/wci/metrics"
	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	"go.temporal.io/server/common/cache"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/log/tag"
	"go.temporal.io/server/common/metrics"
	"go.temporal.io/server/common/namespace"
)

const (
	backendWorkflow = "workflow"
	backendCHASM    = "chasm"

	// Bounds re-probing when the WCI keeps moving between backends.
	maxUpdateAttempts = 3

	signalBackendCacheSize = 10_000
	signalBackendCacheTTL  = 5 * time.Minute
)

type routingClient struct {
	workflow workflowBackend
	chasm    ChasmBackend

	enabled             dynamicconfig.BoolPropertyFnWithNamespaceFilter
	routingEnabled      dynamicconfig.BoolPropertyFnWithNamespaceFilter
	creationEnabled     dynamicconfig.BoolPropertyFnWithNamespaceFilter
	creationPercent     dynamicconfig.IntPropertyFnWithNamespaceFilter
	migrationEnabled    dynamicconfig.BoolPropertyFnWithNamespaceFilter
	migrationManualOnly dynamicconfig.BoolPropertyFnWithNamespaceFilter
	migrationPercent    dynamicconfig.IntPropertyFnWithNamespaceFilter
	metricsHandler      metrics.Handler
	metricTags          dynamicconfig.TypedPropertyFn[MetricTagConfig]
	logger              log.Logger
	// Namespace to the uncovered provider types last warned about.
	warnedUncovered sync.Map

	// WCI ID → backend that last accepted a task-add signal.
	signalBackends cache.Cache

	handover handoverChecks
}

// handoverChecks cover a WCI that moves between backends during a call; only a handover moves one.
type handoverChecks interface {
	// retryWhileMigrating repeats op while the WCI is frozen for a handover.
	retryWhileMigrating(ctx context.Context, op func() error) error
	// arrivedOnCHASM re-probes CHASM after a probe missed the WCI.
	arrivedOnCHASM(ctx context.Context, ns *namespace.Namespace, version *deploymentpb.WorkerDeploymentVersion) (bool, error)
	// leftWorkflow reports whether err means the probed run closed because the WCI moved.
	leftWorkflow(err error) bool
	// deleteArrivedOnCHASM deletes the WCI from CHASM if it moved there during a workflow delete.
	deleteArrivedOnCHASM(ctx context.Context, ns *namespace.Namespace, version *deploymentpb.WorkerDeploymentVersion, identity string) error
}

var _ Client = (*routingClient)(nil)

func newRoutingClient(workflow workflowBackend, chasm ChasmBackend, dc *dynamicconfig.Collection, metricsHandler metrics.Handler, logger log.Logger) *routingClient {
	return &routingClient{
		workflow:            workflow,
		chasm:               chasm,
		enabled:             WorkerControllerEnabled.Get(dc),
		routingEnabled:      WorkerControllerCHASMRoutingEnabled.Get(dc),
		creationEnabled:     WorkerControllerCHASMCreationEnabled.Get(dc),
		creationPercent:     WorkerControllerCHASMCreationRolloutPercent.Get(dc),
		migrationEnabled:    WorkerControllerCHASMMigrationEnabled.Get(dc),
		migrationManualOnly: WorkerControllerCHASMMigrationManualOnly.Get(dc),
		migrationPercent:    WorkerControllerCHASMMigrationRolloutPercent.Get(dc),
		metricsHandler:      metricsHandler,
		metricTags:          WorkerControllerMetricTags.Get(dc),
		logger:              logger,
		signalBackends:      cache.New(signalBackendCacheSize, &cache.Options{TTL: signalBackendCacheTTL}),
		handover:            newHandoverChecks(chasm, dc),
	}
}

func (r *routingClient) useCHASM(ns *namespace.Namespace) bool {
	return r.chasm != nil && r.routingEnabled(ns.Name().String())
}

// warnUncoveredProviders: with a gate open, a WCI using an enabled type CHASM can't run stays a workflow, or can't
// change to it once on CHASM. Logged once per namespace until the list changes.
func (r *routingClient) warnUncoveredProviders(ns *namespace.Namespace) {
	name := ns.Name().String()
	if !r.creationEnabled(name) && (!r.migrationEnabled(name) || r.migrationManualOnly(name)) {
		return
	}
	uncovered := strings.Join(r.chasm.UncoveredProviders(name), ",")
	if last, ok := r.warnedUncovered.Load(name); (ok && last == uncovered) || (!ok && uncovered == "") {
		return
	}
	r.warnedUncovered.Store(name, uncovered)
	if uncovered != "" {
		r.logger.Warn("CHASM WCI gate open with enabled compute providers CHASM can't run; add them to "+
			"workercontroller.inProcessComputeProviders or remoteComputeProviders",
			tag.WorkflowNamespace(name), tag.NewStringTag("providers", uncovered))
	}
}

// workflowFirst: neither gate would put this version on CHASM, so it most likely lives on the workflow. Order
// only: a miss still tries CHASM, so WCIs left there after a reversal stay reachable.
func (r *routingClient) workflowFirst(ns *namespace.Namespace, version *deploymentpb.WorkerDeploymentVersion) bool {
	name := ns.Name().String()
	if r.createOnCHASM(ns, version) {
		return false
	}
	if !r.migrationEnabled(name) || r.migrationManualOnly(name) {
		return true
	}
	return !dynamicconfig.RolloutAccepts(rolloutKey(version), r.migrationPercent(name))
}

// rolloutKey is shared with the workflow's migration check. Do not change while a rollout is in progress.
func rolloutKey(version *deploymentpb.WorkerDeploymentVersion) []byte {
	return []byte(version.DeploymentName + "\x00" + version.BuildId)
}

// fallsThrough reports whether the other backend should be tried.
func fallsThrough(err error) bool {
	var notFound *serviceerror.NotFound
	return errors.As(err, &notFound) || errors.Is(err, ErrInstanceClosed)
}

func (r *routingClient) backend(name string) Client {
	if name == backendCHASM {
		return r.chasm
	}
	return r.workflow
}

func (r *routingClient) served(operation, backend string) {
	tags := []metrics.Tag{metrics.OperationTag(operation)}
	if r.metricTags().IncludeBackendTag {
		tags = append(tags, metrics.StringTag(wcimetrics.BackendTagName, backend))
	}
	wcimetrics.ClientRequests.With(r.metricsHandler).Record(1, tags...)
}

func (r *routingClient) UpdateTaskQueueName(ctx context.Context, newTaskQueueName string) error {
	return r.workflow.UpdateTaskQueueName(ctx, newTaskQueueName)
}

func (r *routingClient) WorkerControllerInstanceExists(ctx context.Context, ns *namespace.Namespace, version *deploymentpb.WorkerDeploymentVersion) (bool, error) {
	if !r.useCHASM(ns) {
		r.served("exists", backendWorkflow)
		return r.workflow.WorkerControllerInstanceExists(ctx, ns, version)
	}
	first, second := backendCHASM, backendWorkflow
	if r.workflowFirst(ns, version) {
		first, second = second, first
	}
	exists, err := r.backend(first).WorkerControllerInstanceExists(ctx, ns, version)
	if err != nil || exists {
		r.served("exists", first)
		return exists, err
	}
	r.served("exists", second)
	return r.backend(second).WorkerControllerInstanceExists(ctx, ns, version)
}

func (r *routingClient) DescribeWorkerControllerInstance(ctx context.Context, ns *namespace.Namespace, version *deploymentpb.WorkerDeploymentVersion) (*iface.QueryDescribeWorkerControllerInstanceResponse, []byte, error) {
	if !r.useCHASM(ns) {
		r.served("describe", backendWorkflow)
		return r.workflow.DescribeWorkerControllerInstance(ctx, ns, version)
	}
	first, second := backendCHASM, backendWorkflow
	if r.workflowFirst(ns, version) {
		first, second = second, first
	}
	resp, token, err := r.backend(first).DescribeWorkerControllerInstance(ctx, ns, version)
	if !fallsThrough(err) {
		r.served("describe", first)
		return resp, token, err
	}
	r.served("describe", second)
	return r.backend(second).DescribeWorkerControllerInstance(ctx, ns, version)
}

// UpdateWorkerControllerInstance probes both backends so an existing WCI is updated where it lives and the
// creation gate only applies to new ones. Alternative: probe only the workflow — cheaper, but a CHASM WCI
// gets duplicated if the gate flips off.
func (r *routingClient) UpdateWorkerControllerInstance(
	ctx context.Context,
	ns *namespace.Namespace,
	version *deploymentpb.WorkerDeploymentVersion,
	conflictToken []byte,
	identity string,
	upsertScalingGroups map[string]iface.ScalingGroupSpecUpdate,
	removeScalingGroups []string,
) (*iface.UpdateWorkerControllerInstanceResponse, error) {
	if !r.useCHASM(ns) {
		r.served("update", backendWorkflow)
		return r.workflow.UpdateWorkerControllerInstance(ctx, ns, version, conflictToken, identity, upsertScalingGroups, removeScalingGroups)
	}
	// The workflow client checks this itself; the CHASM backend doesn't.
	if name := ns.Name().String(); !r.enabled(name) {
		return nil, serviceerror.NewFailedPrecondition("worker controller is disabled in namespace " + name)
	}
	r.warnUncoveredProviders(ns)
	var resp *iface.UpdateWorkerControllerInstanceResponse
	err := r.handover.retryWhileMigrating(ctx, func() error {
		var err error
		resp, err = r.updateAttempts(ctx, ns, version, conflictToken, identity, upsertScalingGroups, removeScalingGroups)
		return err
	})
	return resp, err
}

func (r *routingClient) updateAttempts(
	ctx context.Context,
	ns *namespace.Namespace,
	version *deploymentpb.WorkerDeploymentVersion,
	conflictToken []byte,
	identity string,
	upsertScalingGroups map[string]iface.ScalingGroupSpecUpdate,
	removeScalingGroups []string,
) (*iface.UpdateWorkerControllerInstanceResponse, error) {
	var err error
	for range maxUpdateAttempts {
		var resp *iface.UpdateWorkerControllerInstanceResponse
		var retry bool
		resp, retry, err = r.updateOnce(ctx, ns, version, conflictToken, identity, upsertScalingGroups, removeScalingGroups)
		if !retry {
			return resp, err
		}
	}
	return nil, err
}

// updateOnce reports retry when the run it probed closed before the update; a handover moved the WCI.
func (r *routingClient) updateOnce(
	ctx context.Context,
	ns *namespace.Namespace,
	version *deploymentpb.WorkerDeploymentVersion,
	conflictToken []byte,
	identity string,
	upsertScalingGroups map[string]iface.ScalingGroupSpecUpdate,
	removeScalingGroups []string,
) (*iface.UpdateWorkerControllerInstanceResponse, bool, error) {
	if r.workflowFirst(ns, version) {
		onWorkflow, err := r.workflow.WorkerControllerInstanceExists(ctx, ns, version)
		if err != nil {
			return nil, false, err
		}
		if onWorkflow {
			return r.updateRunningWorkflow(ctx, ns, version, conflictToken, identity, upsertScalingGroups, removeScalingGroups)
		}
		// Missed: the WCI may be moving between backends, so go on as CHASM first does, which checks the
		// workflow again after CHASM and CHASM again before creating.
	}
	onCHASM, err := r.chasm.WorkerControllerInstanceExists(ctx, ns, version)
	if err != nil {
		return nil, false, err
	}
	create := false
	if !onCHASM {
		onWorkflow, err := r.workflow.WorkerControllerInstanceExists(ctx, ns, version)
		if err != nil {
			return nil, false, err
		}
		if onWorkflow {
			return r.updateRunningWorkflow(ctx, ns, version, conflictToken, identity, upsertScalingGroups, removeScalingGroups)
		}
		create = r.createOnCHASM(ns, version) || needsCHASM(upsertScalingGroups)
		if !create {
			// A workflow → CHASM handover may have activated between the probes.
			if onCHASM, err = r.handover.arrivedOnCHASM(ctx, ns, version); err != nil {
				return nil, false, err
			}
		}
	}
	if create {
		if err := r.workflow.checkInstanceLimit(ctx, ns); err != nil {
			return nil, false, err
		}
	}
	if onCHASM || create {
		resp, err := r.chasm.UpdateWorkerControllerInstance(ctx, ns, version, conflictToken, identity, upsertScalingGroups, removeScalingGroups)
		if !create || !errors.Is(err, ErrProviderNotSupportedOnCHASM) {
			r.served("update", backendCHASM)
			return resp, false, err
		}
		// A handover may have activated between the probes; falling back would start a second run.
		onCHASM, existsErr := r.handover.arrivedOnCHASM(ctx, ns, version)
		if existsErr != nil {
			return nil, false, existsErr
		}
		if onCHASM {
			return nil, true, err
		}
	}
	r.served("update", backendWorkflow)
	resp, err := r.workflow.UpdateWorkerControllerInstance(ctx, ns, version, conflictToken, identity, upsertScalingGroups, removeScalingGroups)
	return resp, false, err
}

// needsCHASM: only CHASM serves Nexus compute providers, so such a WCI skips the creation rollout.
func needsCHASM(upserts map[string]iface.ScalingGroupSpecUpdate) bool {
	for _, u := range upserts {
		if u.Spec.Compute.ProviderType == iface.ComputeProviderTypeNexus {
			return true
		}
	}
	return false
}

// updateRunningWorkflow retries when the probed run closed before the update; a handover moved the WCI.
func (r *routingClient) updateRunningWorkflow(
	ctx context.Context,
	ns *namespace.Namespace,
	version *deploymentpb.WorkerDeploymentVersion,
	conflictToken []byte,
	identity string,
	upsertScalingGroups map[string]iface.ScalingGroupSpecUpdate,
	removeScalingGroups []string,
) (*iface.UpdateWorkerControllerInstanceResponse, bool, error) {
	r.served("update", backendWorkflow)
	resp, err := r.workflow.updateRunningWorkerControllerInstance(ctx, ns, version, conflictToken, identity, upsertScalingGroups, removeScalingGroups)
	if r.handover.leftWorkflow(err) {
		return nil, true, err
	}
	return resp, false, err
}

func (r *routingClient) createOnCHASM(ns *namespace.Namespace, version *deploymentpb.WorkerDeploymentVersion) bool {
	name := ns.Name().String()
	if !r.creationEnabled(name) {
		return false
	}
	return dynamicconfig.RolloutAccepts(rolloutKey(version), r.creationPercent(name))
}

func (r *routingClient) ValidateWorkerControllerInstanceSpec(
	ctx context.Context,
	ns *namespace.Namespace,
	version *deploymentpb.WorkerDeploymentVersion,
	identity string,
	upsertScalingGroups map[string]iface.ScalingGroupSpecUpdate,
	removeScalingGroups []string,
) error {
	// No version is a dry run, which the workflow client serves without an instance.
	if version != nil && r.useCHASM(ns) {
		if r.workflowFirst(ns, version) {
			onWorkflow, err := r.workflow.WorkerControllerInstanceExists(ctx, ns, version)
			if err != nil {
				return err
			}
			if onWorkflow {
				r.served("validate", backendWorkflow)
				return r.workflow.ValidateWorkerControllerInstanceSpec(ctx, ns, version, identity, upsertScalingGroups, removeScalingGroups)
			}
		}
		onCHASM, err := r.chasm.WorkerControllerInstanceExists(ctx, ns, version)
		if err != nil {
			return err
		}
		if onCHASM {
			r.served("validate", backendCHASM)
			return r.chasm.ValidateWorkerControllerInstanceSpec(ctx, ns, version, identity, upsertScalingGroups, removeScalingGroups)
		}
	}
	r.served("validate", backendWorkflow)
	return r.workflow.ValidateWorkerControllerInstanceSpec(ctx, ns, version, identity, upsertScalingGroups, removeScalingGroups)
}

func (r *routingClient) DeleteWorkerControllerInstance(ctx context.Context, ns *namespace.Namespace, version *deploymentpb.WorkerDeploymentVersion, identity string) error {
	return r.handover.retryWhileMigrating(ctx, func() error {
		return r.deleteOnce(ctx, ns, version, identity)
	})
}

func (r *routingClient) deleteOnce(ctx context.Context, ns *namespace.Namespace, version *deploymentpb.WorkerDeploymentVersion, identity string) error {
	if r.useCHASM(ns) {
		err := r.chasm.DeleteWorkerControllerInstance(ctx, ns, version, identity)
		if !fallsThrough(err) {
			r.served("delete", backendCHASM)
			return err
		}
	}
	r.served("delete", backendWorkflow)
	if err := r.workflow.DeleteWorkerControllerInstance(ctx, ns, version, identity); err != nil || !r.useCHASM(ns) {
		return err
	}
	// The workflow reports a missing run as success.
	return r.handover.deleteArrivedOnCHASM(ctx, ns, version, identity)
}

// NotifySessionTaskAdd always goes to the workflow: session WCIs aren't supported on CHASM.
func (r *routingClient) NotifySessionTaskAdd(ctx context.Context, ns *namespace.Namespace, version *deploymentpb.WorkerDeploymentVersion, session *iface.WorkerControllerInstanceSessionArgs, request *iface.SignalTaskAddRequest) error {
	return r.workflow.NotifySessionTaskAdd(ctx, ns, version, session, request)
}

// SignalTaskAddEvent tries the cached backend first so steady state is one call.
func (r *routingClient) SignalTaskAddEvent(ctx context.Context, ns *namespace.Namespace, version *deploymentpb.WorkerDeploymentVersion, request *iface.SignalTaskAddRequest) error {
	if !r.useCHASM(ns) {
		return r.workflow.SignalTaskAddEvent(ctx, ns, version, request)
	}

	key := ns.ID().String() + "/" + GenerateWorkerControllerInstanceWorkflowID(version)
	order := []string{backendCHASM, backendWorkflow}
	if cached, ok := r.signalBackends.Get(key).(string); ok && cached == backendWorkflow {
		order = []string{backendWorkflow, backendCHASM}
	}

	var err error
	for _, name := range order {
		err = r.backend(name).SignalTaskAddEvent(ctx, ns, version, request)
		if err == nil {
			r.signalBackends.Put(key, name)
			r.served("signal", name)
			return nil
		}
		if !fallsThrough(err) {
			return err
		}
	}
	r.signalBackends.Delete(key)
	return err
}
