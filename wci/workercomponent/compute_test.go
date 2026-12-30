package workercomponent

import (
	"testing"

	"github.com/nexus-rpc/sdk-go/nexus"
	"github.com/stretchr/testify/require"

	"go.temporal.io/auto-scaled-workers/wci/client"
	"go.temporal.io/auto-scaled-workers/wci/computeservice"
	sdkworker "go.temporal.io/sdk/worker"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/log"
)

type nexusRegistry struct {
	sdkworker.Registry
	services []*nexus.Service
}

func (r *nexusRegistry) RegisterNexusService(s *nexus.Service) { r.services = append(r.services, s) }

// The worker service polls the configured compute queue with the compute Nexus service only; Cloud moves history
// and its WCI process to another queue, so this poller gets nothing there.
func TestComputeWorkerComponent(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings dynamicconfig.StaticClient
		queue    string
	}{
		{"OSS default", nil, "temporal-sys-compute-tq"},
		{"configured", dynamicconfig.StaticClient{client.WorkerControllerComputeTaskQueue.Key(): "temporal-sys-worker-controller-compute"}, "temporal-sys-worker-controller-compute"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewComputeWorkerComponent(dynamicconfig.NewCollection(tc.settings, log.NewNoopLogger()))
			require.NoError(t, err)
			require.Equal(t, tc.queue, c.DedicatedWorkflowWorkerOptions().TaskQueue)
			require.Nil(t, c.DedicatedActivityWorkerOptions())

			registry := &nexusRegistry{}
			c.RegisterWorkflow(registry)
			require.Len(t, registry.services, 1)
			require.Equal(t, computeservice.NexusServiceName, registry.services[0].Name)
		})
	}
}
