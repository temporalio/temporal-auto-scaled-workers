package computeservice

import (
	"context"
	"errors"
	"testing"

	"github.com/nexus-rpc/sdk-go/nexus"
	"github.com/stretchr/testify/require"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/server/api/workercontrollerservice/v1"
)

func TestNexusServiceRegistersEachOperation(t *testing.T) {
	svc, err := NewNexusService(newTestServer("test-invoke"))
	require.NoError(t, err)
	require.Equal(t, NexusServiceName, svc.Name)
	for _, op := range []string{OperationValidateConfig, OperationInvokeWorker, OperationUpdateWorkerSetSize} {
		require.NotNil(t, svc.Operation(op), op)
	}
}

// A provider outcome is the operation's result, so its class reaches history; only our own errors fail it.
func TestNexusOperationReturnsProviderOutcomes(t *testing.T) {
	s := newTestServer("test-invoke")
	op := syncOperation(OperationValidateConfig, s.ValidateConfig)
	res, err := op.Start(t.Context(), &workercontrollerservice.ValidateConfigRequest{Context: testContext, Provider: &workercontrollerservice.ComputeProviderConfig{
		ProviderType: "test-invoke", Config: &commonpb.Payload{Metadata: map[string][]byte{"encoding": []byte("json/plain")}, Data: []byte("not json")},
	}}, nexus.StartOperationOptions{})
	require.NoError(t, err)
	resp := res.(*nexus.HandlerStartOperationResultSync[*workercontrollerservice.ValidateConfigResponse]).Value
	require.Equal(t, workercontrollerservice.FAILURE_CLASS_REJECTED, resp.GetFailure().GetFailureClass())
}

// Our errors and panics are retryable handler errors, never failed operations.
func TestNexusOperationErrorsAreRetryable(t *testing.T) {
	for name, call := range map[string]func(context.Context, *workercontrollerservice.InvokeWorkerRequest) (*workercontrollerservice.InvokeWorkerResponse, error){
		"error": func(context.Context, *workercontrollerservice.InvokeWorkerRequest) (*workercontrollerservice.InvokeWorkerResponse, error) {
			return nil, errors.New("deadline exceeded")
		},
		"panic": func(context.Context, *workercontrollerservice.InvokeWorkerRequest) (*workercontrollerservice.InvokeWorkerResponse, error) {
			panic("bug")
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := syncOperation(OperationInvokeWorker, call).Start(t.Context(), &workercontrollerservice.InvokeWorkerRequest{}, nexus.StartOperationOptions{})
			var handlerErr *nexus.HandlerError
			require.ErrorAs(t, err, &handlerErr)
			require.True(t, handlerErr.Retryable())
		})
	}
}
