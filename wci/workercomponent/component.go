package workercomponent

import (
	"time"

	"go.temporal.io/auto-scaled-workers/wci/client"
	instancewf "go.temporal.io/auto-scaled-workers/wci/workflow"
	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	sdkclient "go.temporal.io/sdk/client"
	sdkworker "go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"go.temporal.io/server/common/cluster"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/namespace"
	"go.temporal.io/server/common/sdk"
	workercommon "go.temporal.io/server/service/worker/common"
)

type (
	workerComponent struct {
		dynamicConfig    *dynamicconfig.Collection
		sdkClientFactory sdk.ClientFactory
		staticConfig     *client.StaticConfig
		clusterMetadata  cluster.Metadata
		nsRegistry       namespace.Registry
		wciClient        client.Client
	}
)

func NewWCIPerNSWorkerComponent(dc *dynamicconfig.Collection, sdkClientFactory sdk.ClientFactory, staticConfig *client.StaticConfig, clusterMetadata cluster.Metadata, nsRegistry namespace.Registry, wciClient client.Client) workercommon.PerNSWorkerComponent {
	return &workerComponent{dynamicConfig: dc, sdkClientFactory: sdkClientFactory, staticConfig: staticConfig, clusterMetadata: clusterMetadata, nsRegistry: nsRegistry, wciClient: wciClient}
}

func (s *workerComponent) DedicatedWorkerOptions(ns *namespace.Namespace) *workercommon.PerNSDedicatedWorkerOptions {
	return &workercommon.PerNSDedicatedWorkerOptions{
		Enabled: true,
	}
}

func (s *workerComponent) Register(registry sdkworker.Registry, ns *namespace.Namespace, details workercommon.RegistrationDetails) func() {
	sdkClient := s.sdkClientFactory.NewClient(sdkclient.Options{
		Namespace:     ns.Name().String(),
		DataConverter: sdk.PreferProtoDataConverter,
	})

	activities := instancewf.NewActivities(ns, s.dynamicConfig, sdkClient.WorkflowService(), s.staticConfig, s.clusterMetadata, s.nsRegistry, s.wciClient)
	versionWorkflow := func(ctx workflow.Context, args *iface.WorkerControllerInstanceWorkflowArgs) error {
		workflowVersionGetter := func() instancewf.WorkerControllerInstanceWorkflowVersion {
			return instancewf.WorkerControllerInstanceWorkflowVersion(client.WorkerControllerInstanceWorkflowVersion.Get(s.dynamicConfig)(ns.Name().String()))
		}
		workerControllerEnabledGetter := func() bool {
			return client.WorkerControllerEnabled.Get(s.dynamicConfig)(ns.Name().String())
		}
		maxVersionsGetter := func() int {
			return client.WorkerControllerMaxInstances.Get(s.dynamicConfig)(ns.Name().String())
		}
		validationIntervalGetter := func() time.Duration {
			sec := client.WorkerControllerPeriodicValidationIntervalSeconds.Get(s.dynamicConfig)()
			return time.Duration(sec) * time.Second
		}
		sessionIdleTimeoutGetter := client.SessionIdleTimeoutGetter(s.dynamicConfig, ns.Name().String())
		return instancewf.Workflow(ctx, workflowVersionGetter, workerControllerEnabledGetter, maxVersionsGetter, validationIntervalGetter, args, activities,
			instancewf.WithSessionIdleTimeout(sessionIdleTimeoutGetter))
	}
	registry.RegisterWorkflowWithOptions(versionWorkflow, workflow.RegisterOptions{Name: iface.WorkerControllerInstanceWorkflowType})
	validateWorkflow := func(ctx workflow.Context, args *iface.ValidateWorkerControllerInstanceSpecWorkflowArgs) error {
		validateWorkflowVersionGetter := func() instancewf.WorkerControllerValidateWorkflowVersion {
			return instancewf.WorkerControllerValidateWorkflowVersion(client.WorkerControllerValidateWorkflowVersion.Get(s.dynamicConfig)(ns.Name().String()))
		}
		workerControllerEnabledGetter := func() bool {
			return client.WorkerControllerEnabled.Get(s.dynamicConfig)(ns.Name().String())
		}
		return instancewf.ValidateSpecWorkflow(ctx, validateWorkflowVersionGetter, workerControllerEnabledGetter, args, activities)
	}
	registry.RegisterWorkflowWithOptions(validateWorkflow, workflow.RegisterOptions{Name: iface.WorkerControllerInstanceValidateWorkflowType})
	registry.RegisterActivity(activities)

	return func() { sdkClient.Close() }
}
