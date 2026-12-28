package computeservice

import (
	"context"

	"github.com/nexus-rpc/sdk-go/nexus"
)

// History calls the compute service as sync Nexus operations on client.WorkerControllerComputeTaskQueue in the
// system namespace. Provider outcomes stay in the response's ComputeFailure, so an operation error is always ours.
const (
	NexusServiceName             = "temporal.wci.compute"
	OperationValidateConfig      = "validate-config"
	OperationInvokeWorker        = "invoke-worker"
	OperationUpdateWorkerSetSize = "update-worker-set-size"
)

// NewNexusService serves s as the compute Nexus service, for a worker polling the compute queue.
func NewNexusService(s *Server) (*nexus.Service, error) {
	svc := nexus.NewService(NexusServiceName)
	if err := svc.Register(
		syncOperation(OperationValidateConfig, s.ValidateConfig),
		syncOperation(OperationInvokeWorker, s.InvokeWorker),
		syncOperation(OperationUpdateWorkerSetSize, s.UpdateWorkerSetSize),
	); err != nil {
		return nil, err
	}
	return svc, nil
}

func syncOperation[Req, Resp any](name string, call func(context.Context, Req) (Resp, error)) nexus.Operation[Req, Resp] {
	return nexus.NewSyncOperation(name, func(ctx context.Context, req Req, _ nexus.StartOperationOptions) (resp Resp, err error) {
		// A panic is our bug, not the provider's answer: retryable, never a failed operation.
		defer func() {
			if r := recover(); r != nil {
				err = nexus.NewHandlerErrorf(nexus.HandlerErrorTypeInternal, "compute operation %s panicked: %v", name, r)
			}
		}()
		if resp, err = call(ctx, req); err != nil {
			return resp, nexus.NewHandlerErrorf(nexus.HandlerErrorTypeInternal, "compute operation %s: %v", name, err)
		}
		return resp, nil
	})
}
