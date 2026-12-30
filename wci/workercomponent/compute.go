package workercomponent

import (
	"github.com/nexus-rpc/sdk-go/nexus"

	"go.temporal.io/auto-scaled-workers/wci/client"
	"go.temporal.io/auto-scaled-workers/wci/computeservice"
	sdkworker "go.temporal.io/sdk/worker"
	"go.temporal.io/server/common/dynamicconfig"
	workercommon "go.temporal.io/server/service/worker/common"
)

// computeComponent serves remote compute calls from the worker service's system worker, for OSS. Cloud points
// history and its WCI process at another queue, so this poller gets none there.
type computeComponent struct {
	svc   *nexus.Service
	queue string
}

func NewComputeWorkerComponent(dc *dynamicconfig.Collection) (workercommon.WorkerComponent, error) {
	svc, err := computeservice.NewNexusService(computeservice.NewServer(dc))
	if err != nil {
		return nil, err
	}
	return &computeComponent{svc: svc, queue: client.WorkerControllerComputeTaskQueue.Get(dc)()}, nil
}

// RegisterWorkflow is the only hook the dedicated worker gets; it registers no workflows, so it polls Nexus only.
func (c *computeComponent) RegisterWorkflow(registry sdkworker.Registry) {
	registry.RegisterNexusService(c.svc)
}

func (c *computeComponent) DedicatedWorkflowWorkerOptions() *workercommon.DedicatedWorkerOptions {
	return &workercommon.DedicatedWorkerOptions{TaskQueue: c.queue}
}

func (c *computeComponent) RegisterActivities(sdkworker.Registry) {}

func (c *computeComponent) DedicatedActivityWorkerOptions() *workercommon.DedicatedWorkerOptions {
	return nil
}
