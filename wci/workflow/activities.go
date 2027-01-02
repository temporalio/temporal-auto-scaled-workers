package workflow

import (
	"context"
	stderrors "errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/pkg/errors"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	workflowservice "go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/auto-scaled-workers/wci/client"
	wcimetrics "go.temporal.io/auto-scaled-workers/wci/metrics"
	computeprovider "go.temporal.io/auto-scaled-workers/wci/workflow/compute_provider"
	// Registers itself with computeprovider, which cannot import it without a cycle.
	_ "go.temporal.io/auto-scaled-workers/wci/workflow/compute_provider/modal"
	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	scalingalgorithm "go.temporal.io/auto-scaled-workers/wci/workflow/scaling_algorithm"
	"go.temporal.io/sdk/activity"
	sdkclient "go.temporal.io/sdk/client"
	sdklog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/server/common/cluster"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/namespace"
	"go.temporal.io/server/common/sdk"
)

const (
	validateSpecTimeout           = 15 * time.Second
	startNewWorkerInstanceTimeout = 60 * time.Second
	updateWorkerSetSizeTimeout    = 60 * time.Second
)

// Min/max polling interval for PullStats. Constant in production, but a
// test hook enables modifying these values during integration tests for
// better coverage avoiding the 30s wait.
var (
	minPollInterval = 30 * time.Second
	maxPollInterval = 5 * time.Minute
)

type (
	Activities struct {
		dc                    *dynamicconfig.Collection
		namespace             *namespace.Namespace
		workflowserviceClient workflowservice.WorkflowServiceClient
		staticConfig          *client.StaticConfig
		clusterMetadata       cluster.Metadata
		nsRegistry            namespace.Registry
		wciClient             client.Client
	}

	// RequestContext aliases the compute-provider request context so activity
	// request types can embed it while compute providers consume the same type
	// directly. The alias keeps it defined in compute_provider (which the
	// ComputeProvider interface depends on) without an import cycle.
	RequestContext = computeprovider.RequestContext

	ValidateSpecRequest struct {
		RequestContext

		Spec *iface.WorkerControllerInstanceSpec `json:"spec"`
		// ScalingGroupsToSkipProviderValidation lists the scaling groups to skip provider validation for.
		ScalingGroupsToSkipProviderValidation []string  `json:"scaling_groups_to_skip_provider_validation,omitempty"`
		ValidationTime                        time.Time `json:"validation_time"`
	}

	ValidateSpecActivityResponse struct {
		Findings []iface.ConfigFinding `json:"findings,omitempty"`
	}

	InvokeWorkerActivityRequest struct {
		RequestContext

		ComputeConfig *iface.ComputeProviderSpec `json:"compute_config"`
	}

	UpdateWorkerSetSizeActivityRequest struct {
		RequestContext

		ComputeConfig *iface.ComputeProviderSpec `json:"compute_config"`
		UpdatedSize   int32                      `json:"updated_size"`
	}

	HandleTaskAddSignalActivityRequest struct {
		RequestContext

		Request iface.SignalTaskAddRequest `json:"request"`

		Spec          *iface.WorkerControllerInstanceSpec     `json:"spec"`
		ScalingStatus map[string]iface.ScalingAlgorithmStatus `json:"scaling_status"`
	}

	HandleTaskAddSignalActivityResponse struct {
		UpdatedScalingStatus map[string]iface.ScalingAlgorithmStatus `json:"scaling_status"`
		Actions              []scalingalgorithm.ScalingAction        `json:"actions,omitempty"`
	}

	HandleDeferredScalingDecisionActivityRequest struct {
		RequestContext

		Request         iface.SignalTaskAddRequest `json:"request"`
		ScalingGroupKey string                     `json:"scaling_group_key"`

		ScalingGroupSpec   iface.ScalingGroupSpec       `json:"scaling_group_spec"`
		EffectiveTaskTypes []enumspb.TaskQueueType      `json:"effective_task_types"`
		ScalingStatus      iface.ScalingAlgorithmStatus `json:"scaling_status"`
	}

	HandleDeferredScalingDecisionActivityResponse struct {
		UpdatedScalingStatus iface.ScalingAlgorithmStatus     `json:"scaling_status"`
		Actions              []scalingalgorithm.ScalingAction `json:"actions,omitempty"`
	}

	PullStatsActivityRequest struct {
		RequestContext

		Spec          *iface.WorkerControllerInstanceSpec     `json:"spec"`
		ScalingStatus map[string]iface.ScalingAlgorithmStatus `json:"scaling_status"`

		// SessionQueue and SessionNormalQueue are set for session WCIs. Stats then come from
		// the session sticky queue instead of the version's task queues.
		SessionQueue       string `json:"session_queue,omitempty"`
		SessionNormalQueue string `json:"session_normal_queue,omitempty"`
	}

	PullStatsActivityResponse struct {
		UpdatedScalingStatus map[string]iface.ScalingAlgorithmStatus `json:"scaling_status"`
		Actions              []scalingalgorithm.ScalingAction        `json:"actions,omitempty"`
		NextPollSeconds      uint32                                  `json:"next_poll_seconds"`
		// SkipReason is set when the poll was skipped without processing any stats.
		SkipReason wcimetrics.SkippedReason `json:"skip_reason,omitempty"`
		// BacklogObserved is true when the pulled stats showed a backlog on any task type.
		BacklogObserved bool `json:"backlog_observed,omitempty"`
	}

	InvokeWorkersToRegisterTaskQueuesRequest struct {
		RequestContext
		iface.WorkerControllerInstanceSpec

		// ScalingStatus is the per-group scaling status, used to size a worker-set
		// registration resize to the algorithm's planned count.
		ScalingStatus map[string]iface.ScalingAlgorithmStatus `json:"scaling_status,omitempty"`
	}

	InvokeWorkersToRegisterTaskQueuesResponse struct {
		// UpdatedScalingStatus is the complete next-state scaling status for every group in
		// the spec: resized groups carry their reconciled count, skipped (already-registered)
		// groups carry their prior status forward. The workflow assigns it wholesale.
		UpdatedScalingStatus map[string]iface.ScalingAlgorithmStatus `json:"scaling_status,omitempty"`
	}
)

// metricsHandler returns the activity-side MetricsHandler pre-tagged with the
// namespace/deployment identity and the supplied activity type. It is a free
// function because RequestContext is an alias of a compute_provider type, so
// methods can't be declared on it from this package.
func metricsHandler(ctx context.Context, rc RequestContext, activityType wcimetrics.ActivityType, provider iface.ComputeProviderType) sdkclient.MetricsHandler {
	// compute_provider is the scaling group's provider for activities that operate on
	// a single group, or the "none" sentinel (noComputeProvider) for all-groups
	// activities. It is always set to keep the tag key-set stable.
	return activity.GetMetricsHandler(ctx).WithTags(map[string]string{
		wcimetrics.NamespaceTag:               rc.NamespaceName,
		wcimetrics.WorkerDeploymentNameTag:    rc.DeploymentName,
		wcimetrics.WorkerDeploymentBuildIDTag: rc.DeploymentBuildID,
		wcimetrics.ActivityTypeTag:            string(activityType),
		wcimetrics.ComputeProviderTag:         computeProviderTagValue(provider),
		wcimetrics.SessionTagName:             wcimetrics.SessionTagValue(rc.SessionID != ""),
	})
}

// computeProviderTagValue maps a compute provider type to its compute_provider
// tag value, using the "none" sentinel for the empty/unset case so the tag is
// always a visible.
func computeProviderTagValue(provider iface.ComputeProviderType) string {
	if provider == "" {
		return wcimetrics.ComputeProviderNone
	}
	return string(provider)
}

// computeProviderMetrics returns h re-tagged with the given compute provider,
// overriding the base compute_provider tag.
func computeProviderMetrics(h sdkclient.MetricsHandler, provider iface.ComputeProviderType) sdkclient.MetricsHandler {
	return h.WithTags(map[string]string{wcimetrics.ComputeProviderTag: computeProviderTagValue(provider)})
}

func NewActivities(
	namespace *namespace.Namespace,
	dc *dynamicconfig.Collection,
	workflowserviceClient workflowservice.WorkflowServiceClient,
	staticConfig *client.StaticConfig,
	clusterMetadata cluster.Metadata,
	nsRegistry namespace.Registry,
	wciClient client.Client,
) *Activities {
	return &Activities{
		dc:                    dc,
		namespace:             namespace,
		workflowserviceClient: workflowserviceClient,
		staticConfig:          staticConfig,
		clusterMetadata:       clusterMetadata,
		nsRegistry:            nsRegistry,
		wciClient:             wciClient,
	}
}

// workerControllerEnabled checks whether the Worker Controller Instance (WCI) feature is enabled for the current
// activity's namespace.
func (a *Activities) workerControllerEnabled() bool {
	return client.WorkerControllerEnabled.Get(a.dc)(a.namespace.Name().String())
}

func (a *Activities) ValidateSpec(ctx context.Context, req *ValidateSpecRequest) (*ValidateSpecActivityResponse, error) {
	if req == nil || req.Spec == nil {
		return nil, temporal.NewApplicationError("Invalid activity request", "InvalidArgument")
	}

	logger := activity.GetLogger(ctx)
	metricsHandler := metricsHandler(ctx, req.RequestContext, wcimetrics.ActivityTypeValidateSpec, noComputeProvider)
	_, _, recordSuccess := newActivityRecorders(metricsHandler)

	timeoutCtx, cancel := context.WithTimeout(ctx, validateSpecTimeout)
	defer cancel()

	findings := a.specFindings(logger, req.Spec, req.ValidationTime)

	for key, entry := range req.Spec.ScalingGroupSpecs {
		// Errors here are attributable to this specific scaling group's provider.
		recordError, _, _ := newActivityRecorders(computeProviderMetrics(metricsHandler, entry.Compute.ProviderType))

		// Without a regionId set for the worker controller instance, region_ids could never match and the group would be silently ignored.
		if len(entry.RegionIds) > 0 && a.regionID() == "" {
			recordError(wcimetrics.ErrorTypeInvalidRequest)
			return nil, temporal.NewApplicationError(fmt.Sprintf("%s: region_ids is not supported because this server has no region configured", key), "InvalidArgument")
		}

		provider, err := computeprovider.GetComputeProvider(timeoutCtx, entry.Compute.ProviderType, a.namespace.Name().String(), a.dc)
		if err != nil {
			recordError(wcimetrics.ErrorTypeComputeProviderFailed)
			return nil, temporal.NewApplicationErrorWithCause(fmt.Sprintf("%s: %s", key, err.Error()), "InvalidArgument", err)
		}
		if provider == nil {
			recordError(wcimetrics.ErrorTypeComputeProviderNotEnabled)
			msg := fmt.Sprintf("%s: Could not instantiate compute provider with type '%s'", key, entry.Compute.ProviderType)
			findings = append(findings, errorFinding(key, iface.ConfigFindingTypeProviderNotSupported, msg, req.ValidationTime))
			return nil, temporal.NewApplicationError(msg, "InvalidArgument", findings)
		}

		if !a.isProviderEnabledAcrossNamespaceClusters(logger, entry.Compute.ProviderType) {
			recordError(wcimetrics.ErrorTypeComputeProviderNotEnabled)
			msg := fmt.Sprintf("%s: compute provider '%s' is not enabled across all of the namespace's clusters", key, entry.Compute.ProviderType)
			findings = append(findings, errorFinding(key, iface.ConfigFindingTypeProviderNotSupported, msg, req.ValidationTime))
			return nil, temporal.NewApplicationError(msg, "InvalidArgument", findings)
		}
		logger.Debug("Validating compute provider", "scaling_group_name", key, "compute_provider_type", entry.Compute.ProviderType)
		config := map[string]any{}
		if err := sdk.PreferProtoDataConverter.FromPayload(entry.Compute.Config, &config); err != nil {
			recordError(wcimetrics.ErrorTypeInvalidRequest)
			return nil, temporal.NewApplicationErrorWithCause(fmt.Sprintf("%s: %s", key, err.Error()), "InvalidArgument", err)
		}
		if !slices.Contains(req.ScalingGroupsToSkipProviderValidation, key) {
			if err := provider.ValidateConfig(timeoutCtx, req.RequestContext, config); err != nil {
				recordError(wcimetrics.ErrorTypeInvalidRequest)
				msg := fmt.Sprintf("%s: %s", key, err.Error())
				findings = append(findings, errorFinding(key, iface.ConfigFindingTypeProviderUnreachable, msg, req.ValidationTime))
				return nil, temporal.NewApplicationErrorWithCause(msg, "InvalidArgument", err, findings)
			}
		}

		if entry.Scaling != nil {
			scalingAlgo, err := scalingalgorithm.GetScalingAlgorithm(timeoutCtx, entry.Scaling.ScalingAlgorithm, a.dc)
			if err != nil {
				recordError(wcimetrics.ErrorTypeAlgorithmFailed)
				return nil, temporal.NewApplicationErrorWithCause(fmt.Sprintf("%s: %s", key, err.Error()), "InvalidArgument", err)
			}
			if scalingAlgo == nil {
				recordError(wcimetrics.ErrorTypeAlgorithmUnavailable)
				return nil, temporal.NewApplicationError(fmt.Sprintf("%s: Could not instantiate scaling algorithm with type '%s'", key, entry.Scaling.ScalingAlgorithm), "InvalidArgument")
			}
			logger.Debug("Validating scaling algorithm", "scaling_algorithm_type", entry.Scaling.ScalingAlgorithm)
			config := map[string]any{}
			if err := sdk.PreferProtoDataConverter.FromPayload(entry.Scaling.Config, &config); err != nil {
				recordError(wcimetrics.ErrorTypeInvalidRequest)
				return nil, temporal.NewApplicationErrorWithCause(fmt.Sprintf("%s: %s", key, err.Error()), "InvalidArgument", err)
			}
			if err := scalingAlgo.ValidateConfig(timeoutCtx, config); err != nil {
				recordError(wcimetrics.ErrorTypeInvalidRequest)
				return nil, temporal.NewApplicationErrorWithCause(fmt.Sprintf("%s: %s", key, err), "InvalidArgument", err)
			}

			compatibleLaunchStrategies := scalingAlgo.CompatibleLaunchStrategies()
			if !slices.Contains(compatibleLaunchStrategies, provider.LaunchStrategy()) {
				recordError(wcimetrics.ErrorTypeInvalidRequest)
				return nil, temporal.NewApplicationError(fmt.Sprintf("%s: Scaling Algorithm '%s' is not compatible with compute provider '%s'", key, entry.Scaling.ScalingAlgorithm, entry.Compute.ProviderType), "InvalidArgument")
			}
		}
	}

	recordSuccess()
	return &ValidateSpecActivityResponse{Findings: findings}, nil
}

func errorFinding(key string, findingType iface.ConfigFindingType, message string, validationTime time.Time) iface.ConfigFinding {
	return iface.ConfigFinding{
		Severity:       iface.ConfigFindingSeverityError,
		Type:           findingType,
		Message:        message,
		ScalingGroup:   key,
		ValidationTime: validationTime,
	}
}

// specFindings reports concerns that do not make a spec invalid: a regionId the namespace has a
// replica in that no scaling group serves, a group scoped to a regionId where the namespace never
// runs, and a group not scoped to any regionId that could become the group that serves a future
// replica unintentionally.
func (a *Activities) specFindings(logger sdklog.Logger, spec *iface.WorkerControllerInstanceSpec, validationTime time.Time) []iface.ConfigFinding {
	ns := a.currentNamespace()
	if ns == nil || spec == nil {
		logger.Warn("Skipping spec finding evaluation, no namespace or spec to check against")
		return nil
	}
	clusters := ns.ClusterNames(namespace.EmptyBusinessID)
	if len(clusters) == 0 {
		return nil
	}

	var findings []iface.ConfigFinding
	groupKeys := slices.Sorted(maps.Keys(spec.ScalingGroupSpecs))

	// A group not scoped to any regionId is the expected shape on a single cluster; it only becomes
	// a surprise fallback once the namespace has replicas, if it was never meant to be a catch-all.
	if len(clusters) > 1 {
		for _, key := range groupKeys {
			if len(spec.ScalingGroupSpecs[key].RegionIds) > 0 {
				continue
			}
			findings = append(findings, iface.ConfigFinding{
				Severity:     iface.ConfigFindingSeverityWarning,
				Type:         iface.ConfigFindingTypeUnscopedScalingGroup,
				ScalingGroup: key,
				Message: fmt.Sprintf(
					"%s: no region_ids set, so this scaling group is the fallback for any regionId no other group covers, including replicas added later, where compute provider '%s' may not be able to run",
					key, spec.ScalingGroupSpecs[key].Compute.ProviderType),
				ValidationTime: validationTime,
			})
		}
	}

	nsRegionIds := a.clusterRegionIds(clusters)
	if len(nsRegionIds) == 0 {
		logger.Warn("Skipping the regionId coverage findings, not every cluster of the namespace has a region-id tag", "clusters", clusters)
		return findings
	}

	for _, regionId := range slices.Sorted(slices.Values(nsRegionIds)) {
		if spec.ServesRegionId(regionId) {
			continue
		}
		message := "the namespace has a replica there but no scaling group serves it; a failover leaves this version without workers"
		if len(nsRegionIds) == 1 {
			message = "the namespace has a replica there but no scaling group serves it, so this version has no workers"
		}
		findings = append(findings, iface.ConfigFinding{
			Severity:       iface.ConfigFindingSeverityWarning,
			Type:           iface.ConfigFindingTypeUncoveredRegion,
			RegionId:       regionId,
			Message:        fmt.Sprintf("regionId %s: %s", regionId, message),
			ValidationTime: validationTime,
		})
	}

	for _, key := range groupKeys {
		regionIds := spec.ScalingGroupSpecs[key].RegionIds
		if len(regionIds) == 0 || slices.ContainsFunc(regionIds, func(r string) bool { return slices.Contains(nsRegionIds, r) }) {
			continue
		}
		findings = append(findings, iface.ConfigFinding{
			Severity:     iface.ConfigFindingSeverityWarning,
			Type:         iface.ConfigFindingTypeUnmatchedScalingGroup,
			ScalingGroup: key,
			Message: fmt.Sprintf(
				"%s: region_ids %v match no regionId the namespace runs in, so this scaling group is never selected", key, regionIds),
			ValidationTime: validationTime,
		})
	}

	return findings
}

func (a *Activities) InvokeWorkersToRegisterTaskQueues(ctx context.Context, req *InvokeWorkersToRegisterTaskQueuesRequest) (*InvokeWorkersToRegisterTaskQueuesResponse, error) {
	if req == nil {
		return nil, temporal.NewApplicationError("Invalid activity request", "InternalError")
	}

	logger := activity.GetLogger(ctx)
	metricsHandler := metricsHandler(ctx, req.RequestContext, wcimetrics.ActivityTypeInvokeWorkersToRegisterTaskQueues, noComputeProvider)
	recordError, _, recordSuccess := newActivityRecorders(metricsHandler)

	// A task queue type is registered once a worker has polled it under this version;
	// the association is durable for the version's lifetime, so there's no need for a
	// worker invocation. Fail open (empty set results in a worker invocation) so a describe hiccup
	// cannot block an update.
	registered, err := a.registeredTaskQueueTypes(ctx, req.NamespaceName, req.DeploymentName, req.DeploymentBuildID)
	if err != nil {
		// Exception: on rate limiting, don't fail open. Powering through invokes a worker for every
		// group, resulting in extra load that worsens the throttling. Abort so the
		// caller backs off and retries once capacity returns.
		var rateLimited *serviceerror.ResourceExhausted
		if stderrors.As(err, &rateLimited) {
			recordError(wcimetrics.ErrorTypeDescribeWorkerDeploymentVersionFailed)
			return nil, temporal.NewApplicationErrorWithCause(err.Error(), "ResourceExhausted", err)
		}
		logger.Warn("Could not determine registered task queues; invoking workers unconditionally", "error", err)
	}

	updatedScalingStatus := map[string]iface.ScalingAlgorithmStatus{}

	for k, v := range req.ScalingGroupSpecs {
		// Errors here are attributable to this specific scaling group's provider.
		recordError, _, _ := newActivityRecorders(computeProviderMetrics(metricsHandler, v.Compute.ProviderType))

		if prior := req.ScalingStatus[k]; prior != nil {
			updatedScalingStatus[k] = prior
		}

		effectiveTaskTypes := req.EffectiveTaskTypesForGroup(k, a.regionID())
		// A group scoped to other regions, or whose task types other groups all serve here, has nothing to register.
		if len(effectiveTaskTypes) == 0 {
			logger.Debug("Scaling group serves no task types in this region; skipping worker invocation", "scaling_group_key", k, "region_id", a.regionID())
			continue
		}

		// Skip groups whose task types are all already registered: a worker of that type
		// has polled before, so the queue exists and any live worker set must not be disturbed.
		if taskTypesAllRegistered(effectiveTaskTypes, registered) {
			logger.Debug("Task queues already registered; skipping worker invocation", "scaling_group_key", k)
			continue
		}

		provider, err := computeprovider.GetComputeProvider(ctx, v.Compute.ProviderType, a.namespace.Name().String(), a.dc)
		if err != nil {
			recordError(wcimetrics.ErrorTypeComputeProviderFailed)
			return nil, temporal.NewApplicationErrorWithCause(fmt.Sprintf("%s: %s", k, err.Error()), "InvalidArgument", err)
		}
		if provider == nil {
			recordError(wcimetrics.ErrorTypeComputeProviderNotEnabled)
			return nil, temporal.NewApplicationError(fmt.Sprintf("%s: '%s' is an unknown compute provider", k, v.Compute.ProviderType), "InvalidArgument")
		}

		config := map[string]any{}
		if err := sdk.PreferProtoDataConverter.FromPayload(v.Compute.Config, &config); err != nil {
			recordError(wcimetrics.ErrorTypeInvalidRequest)
			return nil, temporal.NewApplicationErrorWithCause(fmt.Sprintf("%s: %s", k, err.Error()), "InvalidArgument", err)
		}

		// The algorithm decides both the launch strategy and the resize target: it returns an
		// InvokeWorker (invoke-only) or an UpdateWorkerSetSize sized to its floor/initial count,
		// plus the reconciled status to persist. This keeps the count inside the algorithm rather
		// than the activity reading/writing it out of band.
		algo, scalingConfig, err := a.getScalingAlgorithmAndConfig(ctx, v)
		if err != nil {
			recordError(wcimetrics.ErrorTypeAlgorithmFailed)
			return nil, temporal.NewApplicationErrorWithCause(fmt.Sprintf("%s: %s", k, err.Error()), "InvalidArgument", err)
		}
		regResp, err := algo.TaskQueueRegistrationActions(ctx, scalingConfig, req.ScalingStatus[k])
		if err != nil {
			recordError(wcimetrics.ErrorTypeAlgorithmFailed)
			return nil, temporal.NewApplicationErrorWithCause(fmt.Sprintf("%s: %s", k, err.Error()), "AlgorithmFailed", err)
		}

		for _, action := range regResp.Actions {
			switch action.Action {
			case scalingalgorithm.ActionTypeInvokeWorker:
				if err := provider.InvokeWorker(ctx, req.RequestContext, config); err != nil {
					recordError(wcimetrics.ErrorTypeComputeProviderFailed)
					return nil, temporal.NewApplicationErrorWithCause(fmt.Sprintf("%s: %s", k, err.Error()), "InvokeWorkerFailed", err)
				}
			case scalingalgorithm.ActionTypeUpdateWorkerSetSize:
				if action.Count == nil {
					recordError(wcimetrics.ErrorTypeInvalidRequest)
					return nil, temporal.NewApplicationError(fmt.Sprintf("%s: registration action %q missing count", k, action.Action), "InternalError")
				}
				if err := provider.UpdateWorkerSetSize(ctx, req.RequestContext, config, *action.Count); err != nil {
					recordError(wcimetrics.ErrorTypeComputeProviderFailed)
					return nil, temporal.NewApplicationErrorWithCause(fmt.Sprintf("%s: %s", k, err.Error()), "UpdateWorkerSetSizeFailed", err)
				}
			default:
				recordError(wcimetrics.ErrorTypeInvalidRequest)
				return nil, temporal.NewApplicationError(fmt.Sprintf("%s: unexpected registration action %q", k, action.Action), "InternalError")
			}
		}

		if regResp.Status != nil {
			updatedScalingStatus[k] = regResp.Status
		}
	}

	recordSuccess()
	return &InvokeWorkersToRegisterTaskQueuesResponse{UpdatedScalingStatus: updatedScalingStatus}, nil
}

// regionID returns the regionId set for this worker controller instance, or "" if none is set.
func (a *Activities) regionID() string {
	if a.staticConfig == nil {
		return ""
	}
	return a.staticConfig.RegionID
}

func (a *Activities) InvokeWorker(ctx context.Context, req *InvokeWorkerActivityRequest) error {
	if req == nil || req.ComputeConfig == nil {
		return errors.Errorf("Invalid activity request")
	}

	logger := activity.GetLogger(ctx)
	metricsHandler := metricsHandler(ctx, req.RequestContext, wcimetrics.ActivityTypeInvokeWorker, req.ComputeConfig.ProviderType)
	recordError, _, recordSuccess := newActivityRecorders(metricsHandler)

	provider, err := computeprovider.GetComputeProvider(ctx, req.ComputeConfig.ProviderType, a.namespace.Name().String(), a.dc)
	if err != nil {
		recordError(wcimetrics.ErrorTypeComputeProviderFailed)
		return err
	}
	if provider == nil {
		recordError(wcimetrics.ErrorTypeComputeProviderNotEnabled)
		return temporal.NewApplicationError(fmt.Sprintf("Could not instantiate compute provider with type '%s'", req.ComputeConfig.ProviderType), "InvalidArgument")
	}

	logger.Debug("Instantiated compute provider", "compute_provider_type", req.ComputeConfig.ProviderType)

	config := map[string]any{}
	if err := sdk.PreferProtoDataConverter.FromPayload(req.ComputeConfig.Config, &config); err != nil {
		recordError(wcimetrics.ErrorTypeInvalidRequest)
		return temporal.NewApplicationErrorWithCause(err.Error(), "InvalidArgument", err)
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, startNewWorkerInstanceTimeout)
	defer cancel()
	if err := provider.InvokeWorker(timeoutCtx, req.RequestContext, config); err != nil {
		recordError(computeProviderErrorType(err))
		// A provider marks failures that will keep failing (e.g. an invalid session ID)
		// with its own non-retryable error; surface those as non-retryable so the
		// activity is not retried. The provider error is kept as the cause.
		var nrErr *computeprovider.NonRetryableError
		if stderrors.As(err, &nrErr) {
			return temporal.NewNonRetryableApplicationError(err.Error(), "InvokeWorkerFailed", err)
		}
		return temporal.NewApplicationErrorWithCause(err.Error(), "InvokeWorkerFailed", err)
	}

	recordSuccess()
	return nil
}

func (a *Activities) UpdateWorkerSetSize(ctx context.Context, req *UpdateWorkerSetSizeActivityRequest) error {
	if req == nil || req.ComputeConfig == nil {
		return errors.Errorf("Invalid activity request")
	}

	logger := activity.GetLogger(ctx)
	metricsHandler := metricsHandler(ctx, req.RequestContext, wcimetrics.ActivityTypeUpdateWorkerSetSize, req.ComputeConfig.ProviderType)
	recordError, _, recordSuccess := newActivityRecorders(metricsHandler)

	provider, err := computeprovider.GetComputeProvider(ctx, req.ComputeConfig.ProviderType, a.namespace.Name().String(), a.dc)
	if err != nil {
		recordError(wcimetrics.ErrorTypeComputeProviderFailed)
		return err
	}
	if provider == nil {
		recordError(wcimetrics.ErrorTypeComputeProviderNotEnabled)
		return errors.Errorf("Could not instantiate compute provider with type '%s'", req.ComputeConfig.ProviderType)
	}

	logger.Debug("Instantiated compute provider", "compute_provider_type", req.ComputeConfig.ProviderType)

	config := map[string]any{}
	if err := sdk.PreferProtoDataConverter.FromPayload(req.ComputeConfig.Config, &config); err != nil {
		recordError(wcimetrics.ErrorTypeInvalidRequest)
		return temporal.NewApplicationErrorWithCause(err.Error(), "InvalidArgument", err)
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, updateWorkerSetSizeTimeout)
	defer cancel()
	if err := provider.UpdateWorkerSetSize(timeoutCtx, req.RequestContext, config, req.UpdatedSize); err != nil {
		recordError(computeProviderErrorType(err))
		return temporal.NewApplicationErrorWithCause(err.Error(), "UpdateWorkerSetSizeFailed", err)
	}

	recordSuccess()
	return nil
}

func (a *Activities) HandleDeferredScalingDecision(ctx context.Context, req HandleDeferredScalingDecisionActivityRequest) (*HandleDeferredScalingDecisionActivityResponse, error) {
	logger := activity.GetLogger(ctx)
	metricsHandler := metricsHandler(ctx, req.RequestContext, wcimetrics.ActivityTypeHandleDeferredScalingDecision, req.ScalingGroupSpec.Compute.ProviderType)
	recordError, recordSkipped, recordSuccess := newActivityRecorders(metricsHandler)

	scalingStatus := maps.Clone(req.ScalingStatus)

	if !slices.Contains(req.EffectiveTaskTypes, req.Request.TaskQueueType) {
		logger.Warn("Deferred scaling decision does not match scaling group task types", "scaling_group_key", req.ScalingGroupKey, "task_queue_type", req.Request.TaskQueueType)
		recordSkipped(wcimetrics.SkippedReasonTaskTypeMismatch)
		return &HandleDeferredScalingDecisionActivityResponse{UpdatedScalingStatus: scalingStatus}, nil
	}

	scalingAlgo, scalingConfig, err := a.getScalingAlgorithmAndConfig(ctx, req.ScalingGroupSpec)
	if err != nil {
		logger.Warn("failed to get scaling algorithm for deferred scaling decision", "error", err, "scaling_group_key", req.ScalingGroupKey)
		recordSkipped(wcimetrics.SkippedReasonAlgorithmUnavailable)
		return &HandleDeferredScalingDecisionActivityResponse{UpdatedScalingStatus: scalingStatus}, nil
	}

	getCachedMetricsSnapshot := sync.OnceValues(func() (*scalingalgorithm.ScalingMetricsSnapshot, error) {
		metricsSnapshot, err := a.pullScalingMetricsSnapshot(ctx, req.NamespaceName, req.DeploymentName, req.DeploymentBuildID)
		if err != nil {
			metricsHandler.Counter(wcimetrics.DeferredScalingDecisionMetricsPullFailedCount.Name()).Inc(1)
			logger.Error("failed to pull deferred scaling decision metrics snapshot", "error", err)
			return nil, err
		}
		return metricsSnapshot, nil
	})

	getScalingMetricsSnapshot := func() (*scalingalgorithm.ScalingMetricsSnapshot, error) {
		metricsSnapshot, err := getCachedMetricsSnapshot()
		if err != nil {
			return nil, err
		}
		return filterScalingMetricsSnapshotByTaskTypes(metricsSnapshot, req.EffectiveTaskTypes), nil
	}

	response, err := scalingAlgo.ProcessDeferredScalingDecision(ctx, scalingConfig, scalingStatus, req.Request, getScalingMetricsSnapshot)
	if err != nil {
		logger.Error("failed to process deferred scaling decision", "error", err, "scaling_group_key", req.ScalingGroupKey)
		recordError(wcimetrics.ErrorTypeAlgorithmFailed)
		return nil, temporal.NewApplicationErrorWithCause(err.Error(), "AlgorithmFailed", err)
	}
	if response == nil {
		logger.Error("deferred scaling decision returned nil response", "scaling_group_key", req.ScalingGroupKey)
		recordSkipped(wcimetrics.SkippedReasonAlgorithmFailed)
		return &HandleDeferredScalingDecisionActivityResponse{UpdatedScalingStatus: scalingStatus}, nil
	}

	updatedActions := []scalingalgorithm.ScalingAction{}
	for _, act := range response.Actions {
		// Reject nested deferred actions: chaining them would grow workflow history
		// unbounded as each deferred dispatch schedules another activity.
		if act.Action == scalingalgorithm.ActionTypeDeferredScalingDecision {
			logger.Error("deferred scaling decision response contained a nested deferred action; dropping", "scaling_group_key", req.ScalingGroupKey)
			continue
		}
		act.ScalingGroupKey = req.ScalingGroupKey
		updatedActions = append(updatedActions, act)
	}

	recordSuccess()
	return &HandleDeferredScalingDecisionActivityResponse{Actions: updatedActions, UpdatedScalingStatus: response.Status}, nil
}

func (a *Activities) HandleTaskAddSignal(ctx context.Context, req HandleTaskAddSignalActivityRequest) (*HandleTaskAddSignalActivityResponse, error) {
	logger := activity.GetLogger(ctx)
	updatedScalingStatus := req.ScalingStatus
	if updatedScalingStatus == nil {
		updatedScalingStatus = map[string]iface.ScalingAlgorithmStatus{}
	}

	metricsHandler := metricsHandler(ctx, req.RequestContext, wcimetrics.ActivityTypeHandleTaskAddSignal, noComputeProvider)
	// Base recorder (empty compute_provider) for skips emitted outside a matched group.
	_, recordSkipped, _ := newActivityRecorders(metricsHandler)

	if req.Spec == nil {
		logger.Error("Did not receive a spec")
		recordSkipped(wcimetrics.SkippedReasonSpecMissing)
		return &HandleTaskAddSignalActivityResponse{UpdatedScalingStatus: updatedScalingStatus}, nil
	}

	key := req.Spec.ScalingGroupKeyForTaskQueueType(req.Request.TaskQueueType, a.regionID())
	if key == "" {
		// no scaling group serves the task type here, so nothing to do
		recordSkipped(wcimetrics.SkippedReasonNoMatchingScalingGroup)
		return &HandleTaskAddSignalActivityResponse{UpdatedScalingStatus: updatedScalingStatus}, nil
	}
	entry := req.Spec.ScalingGroupSpecs[key]

	// This task-add matched this scaling group; attribute its metrics to the group's provider.
	groupMetrics := computeProviderMetrics(metricsHandler, entry.Compute.ProviderType)
	_, recordSkippedForGroup, recordSuccess := newActivityRecorders(groupMetrics)

	scalingAlgo, scalingConfig, err := a.getScalingAlgorithmAndConfig(ctx, entry)
	if err != nil {
		logger.Error("failed to get scaling algorithm", "error", err)
		recordSkippedForGroup(wcimetrics.SkippedReasonAlgorithmUnavailable)
		return &HandleTaskAddSignalActivityResponse{UpdatedScalingStatus: updatedScalingStatus}, nil
	}

	scalingStatus := req.ScalingStatus[key]

	response, err := scalingAlgo.ProcessTaskAdd(ctx, scalingConfig, scalingStatus, req.Request)
	if err != nil {
		logger.Error("failed to process task add", "error", err)
		recordSkippedForGroup(wcimetrics.SkippedReasonAlgorithmFailed)
		return &HandleTaskAddSignalActivityResponse{UpdatedScalingStatus: updatedScalingStatus}, nil
	}
	if response == nil {
		logger.Error("task-add scaling algorithm returned nil response", "scaling_group_key", key)
		recordSkippedForGroup(wcimetrics.SkippedReasonAlgorithmFailed)
		return &HandleTaskAddSignalActivityResponse{UpdatedScalingStatus: updatedScalingStatus}, nil
	}

	updatedScalingStatus[key] = response.Status
	updatedActions := []scalingalgorithm.ScalingAction{}
	effectiveTaskTypes := req.Spec.EffectiveTaskTypesForGroup(key, a.regionID())
	for _, act := range response.Actions {
		act.ScalingGroupKey = key
		if act.Action == scalingalgorithm.ActionTypeDeferredScalingDecision {
			act.EffectiveTaskTypes = effectiveTaskTypes
		}
		updatedActions = append(updatedActions, act)
	}

	if response.ThrottledCount > 0 {
		groupMetrics.Counter(wcimetrics.ScaleUpThrottledCount.Name()).Inc(int64(response.ThrottledCount))
	}

	recordSuccess()

	return &HandleTaskAddSignalActivityResponse{Actions: updatedActions, UpdatedScalingStatus: updatedScalingStatus}, nil
}

func (a *Activities) PullStats(ctx context.Context, req *PullStatsActivityRequest) (*PullStatsActivityResponse, error) {
	if req == nil || req.Spec == nil {
		return nil, errors.Errorf("Invalid activity request")
	}

	logger := activity.GetLogger(ctx)
	metricsHandler := metricsHandler(ctx, req.RequestContext, wcimetrics.ActivityTypePullStats, noComputeProvider)
	recordError, recordSkipped, recordSuccess := newActivityRecorders(metricsHandler)

	if !a.workerControllerEnabled() {
		logger.Info("WorkerController disabled for namespace, skipping PullStats", "namespace", a.namespace.Name().String())
		recordSkipped(wcimetrics.SkippedReasonWciDisabled)
		return &PullStatsActivityResponse{
			UpdatedScalingStatus: req.ScalingStatus,
			NextPollSeconds:      uint32(maxPollInterval.Seconds()),
		}, nil
	}

	var metricsSnapshot *scalingalgorithm.ScalingMetricsSnapshot
	var err error
	if req.SessionQueue != "" {
		skipped := func(reason wcimetrics.SkippedReason) *PullStatsActivityResponse {
			recordSkipped(reason)
			return &PullStatsActivityResponse{
				UpdatedScalingStatus: req.ScalingStatus,
				NextPollSeconds:      uint32(maxPollInterval.Seconds()),
				SkipReason:           reason,
			}
		}
		// Never describe a sticky queue without its normal name: the server would load the
		// sticky partition with a wrong normal name and break single-session acquisition.
		if req.SessionNormalQueue == "" {
			logger.Warn("Session args have no normal task queue name; skipping PullStats", "session_queue", req.SessionQueue)
			return skipped(wcimetrics.SkippedReasonSessionNormalQueueMissing), nil
		}
		metricsSnapshot, err = a.pullSessionScalingMetricsSnapshot(ctx, req.NamespaceName, req.SessionQueue, req.SessionNormalQueue, sessionPollTaskTypes(req.Spec, a.regionID()))
		if isInvalidArgument(err) {
			logger.Info("Session sticky queue is not bound to a single-session worker; skipping PullStats", "session_queue", req.SessionQueue, "error", err)
			return skipped(wcimetrics.SkippedReasonSessionQueueNotBound), nil
		}
		if err != nil {
			recordError(wcimetrics.ErrorTypeDescribeTaskQueueFailed)
			return nil, temporal.NewApplicationErrorWithCause(err.Error(), "PullScalingMetricsSnapshotFailed", err)
		}
	} else {
		metricsSnapshot, err = a.pullScalingMetricsSnapshot(ctx, req.NamespaceName, req.DeploymentName, req.DeploymentBuildID)
		if err != nil {
			recordError(wcimetrics.ErrorTypeDescribeWorkerDeploymentVersionFailed)
			return nil, temporal.NewApplicationErrorWithCause(err.Error(), "PullScalingMetricsSnapshotFailed", err)
		}
	}

	totalBacklog := metricsSnapshot.Workflow.LastBacklogCount +
		metricsSnapshot.Activity.LastBacklogCount +
		metricsSnapshot.Nexus.LastBacklogCount

	maxBacklogAge := max(
		metricsSnapshot.Workflow.LastBacklogAge,
		metricsSnapshot.Activity.LastBacklogAge,
		metricsSnapshot.Nexus.LastBacklogAge,
	)

	metricsHandler.Gauge(wcimetrics.BacklogCount.Name()).Update(float64(totalBacklog))
	metricsHandler.Gauge(wcimetrics.BacklogAge.Name()).Update(maxBacklogAge.Seconds())

	actions := []scalingalgorithm.ScalingAction{}
	updatedScalingStatus := map[string]iface.ScalingAlgorithmStatus{}
	nextPoll := maxPollInterval

	for key, entry := range req.Spec.ScalingGroupSpecs {
		scalingGroupEffectiveTaskTypes := req.Spec.EffectiveTaskTypesForGroup(key, a.regionID())
		if len(scalingGroupEffectiveTaskTypes) == 0 {
			// Scoped to other regions, or other groups serve all of its task types here. Worker-set algorithms scale down
			// workers left from when it served, e.g. before a failover.
			scalingAlgo, scalingConfig, err := a.getScalingAlgorithmAndConfig(ctx, entry)
			if err != nil {
				logger.Error("failed to get scaling algorithm", "error", err)
				updatedScalingStatus[key] = req.ScalingStatus[key]
				continue
			}
			response, err := scalingAlgo.InactiveGroupActions(ctx, scalingConfig, req.ScalingStatus[key])
			if err != nil {
				logger.Error("failed to process inactive scaling group", "scaling_group_key", key, "error", err)
				updatedScalingStatus[key] = req.ScalingStatus[key]
				continue
			}
			// Save the status the algorithm returns; invoke-only algorithms return none and start fresh when the group serves here again.
			if response.Status != nil {
				updatedScalingStatus[key] = response.Status
			}
			for _, act := range response.Actions {
				act.ScalingGroupKey = key
				actions = append(actions, act)
			}
			continue
		}
		scalingStatus := req.ScalingStatus[key]

		scalingMetricsSnapshot := filterScalingMetricsSnapshotByTaskTypes(metricsSnapshot, scalingGroupEffectiveTaskTypes)
		if scalingMetricsSnapshot == nil {
			scalingMetricsSnapshot = &scalingalgorithm.ScalingMetricsSnapshot{}
		}

		scalingAlgo, scalingConfig, err := a.getScalingAlgorithmAndConfig(ctx, entry)
		if err != nil {
			logger.Error("failed to get scaling algorithm", "error", err)

			// let's keep the last state so we can try again in the next round
			// instead of from scratch
			updatedScalingStatus[key] = scalingStatus
			continue
		}

		logger.Debug("Loaded scaling algo", "scaling_algo", scalingAlgo, "config", scalingConfig)

		response, err := scalingAlgo.ProcessMetricsPoll(ctx, scalingConfig, scalingStatus, *scalingMetricsSnapshot)
		if err != nil {
			logger.Error("failed to process metrics poll", "error", err)

			// let's keep the last state so we can try again in the next round
			// instead of from scratch
			updatedScalingStatus[key] = scalingStatus
			continue
		}

		updatedScalingStatus[key] = response.Status
		for _, act := range response.Actions {
			// Reject nested deferred actions as metric polls have no reason to defer things
			if act.Action == scalingalgorithm.ActionTypeDeferredScalingDecision {
				logger.Error("metrics-poll response contained a deferred scaling decision; dropping", "scaling_group_key", key)
				continue
			}
			act.ScalingGroupKey = key
			actions = append(actions, act)
		}

		if response.NextPoll != nil {
			nextPoll = max(minPollInterval, min(nextPoll, *response.NextPoll))
		}
	}

	recordSuccess()

	return &PullStatsActivityResponse{
		Actions:              actions,
		UpdatedScalingStatus: updatedScalingStatus,
		NextPollSeconds:      uint32(nextPoll.Seconds()),
		BacklogObserved:      totalBacklog > 0,
	}, nil
}

func isInvalidArgument(err error) bool {
	if err == nil {
		return false
	}
	var invalidArgument *serviceerror.InvalidArgument
	return stderrors.As(err, &invalidArgument) || status.Code(err) == codes.InvalidArgument
}

// getScalingAlgorithmAndConfig resolves the scaling algorithm and config for a ScalingGroupSpec entry.
func (a *Activities) getScalingAlgorithmAndConfig(ctx context.Context, entry iface.ScalingGroupSpec) (scalingalgorithm.ScalingAlgorithm, iface.ScalingAlgorithmConfig, error) {
	var scalingAlgo scalingalgorithm.ScalingAlgorithm
	var err error

	if entry.Scaling == nil {
		scalingAlgo, err = scalingalgorithm.GetDefaultScalingAlgorithmForComputeProvider(ctx, entry.Compute.ProviderType)
	} else {
		scalingAlgo, err = scalingalgorithm.GetScalingAlgorithmWithoutValidation(ctx, entry.Scaling.ScalingAlgorithm)
	}
	if err != nil {
		return nil, nil, err
	}
	if scalingAlgo == nil {
		if entry.Scaling != nil {
			return nil, nil, fmt.Errorf("unknown scaling algorithm %q", entry.Scaling.ScalingAlgorithm)
		}
		return nil, nil, fmt.Errorf("unknown default scaling algorithm for compute provider %q", entry.Compute.ProviderType)
	}
	var scalingConfig iface.ScalingAlgorithmConfig
	if entry.Scaling != nil {
		scalingConfig = map[string]any{}
		if err := sdk.PreferProtoDataConverter.FromPayload(entry.Scaling.Config, &scalingConfig); err != nil {
			return nil, nil, fmt.Errorf("invalid scaling config: %v", err)
		}
	}
	return scalingAlgo, scalingConfig, nil
}

// computeProviderErrorType maps a compute provider's failure classification onto an
// error_type tag value. Providers classify their own SDK's errors; the metrics
// vocabulary stays out of the compute provider package.
func computeProviderErrorType(err error) wcimetrics.ErrorType {
	var pErr *computeprovider.ProviderError
	if !stderrors.As(err, &pErr) {
		return wcimetrics.ErrorTypeComputeProviderFailed
	}
	switch pErr.Class {
	case computeprovider.FailureRejected:
		return wcimetrics.ErrorTypeComputeProviderRejected
	case computeprovider.FailureNotFound:
		return wcimetrics.ErrorTypeComputeProviderRejectedNotFound
	case computeprovider.FailureAccessDenied:
		return wcimetrics.ErrorTypeComputeProviderRejectedAccessDenied
	case computeprovider.FailureUnavailable:
		return wcimetrics.ErrorTypeComputeProviderServiceUnavailable
	case computeprovider.FailureThrottled:
		return wcimetrics.ErrorTypeComputeProviderThrottled
	case computeprovider.FailureConflict:
		return wcimetrics.ErrorTypeComputeProviderConflict
	case computeprovider.FailureInternal:
		return wcimetrics.ErrorTypeComputeProviderInternal
	default:
		return wcimetrics.ErrorTypeComputeProviderFailed
	}
}

// newActivityRecorders returns three closures that increment the Activities counter
// from h: recordError adds an `error_type` tag, recordSkipped adds a `skip_reason`
// tag, and recordSuccess emits the bare counter.
func newActivityRecorders(h sdkclient.MetricsHandler) (
	recordError func(wcimetrics.ErrorType),
	recordSkipped func(wcimetrics.SkippedReason),
	recordSuccess func(),
) {
	name := wcimetrics.Activities.Name()
	// emit writes the fixed tag schema on every path; non-applicable dimensions
	// take their sentinel value so the tag set never varies across call sites.
	emit := func(errorType wcimetrics.ErrorType, reason wcimetrics.SkippedReason) {
		h.WithTags(map[string]string{
			wcimetrics.ErrorTypeTagName:  string(errorType),
			wcimetrics.SkipReasonTagName: string(reason),
		}).Counter(name).Inc(1)
	}
	recordError = func(errorType wcimetrics.ErrorType) {
		emit(errorType, wcimetrics.SkippedReasonNone)
	}
	recordSkipped = func(reason wcimetrics.SkippedReason) {
		emit(wcimetrics.ErrorTypeNone, reason)
	}
	recordSuccess = func() {
		emit(wcimetrics.ErrorTypeNone, wcimetrics.SkippedReasonNone)
	}
	return
}
