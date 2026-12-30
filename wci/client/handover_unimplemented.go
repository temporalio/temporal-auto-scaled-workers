package client

import (
	"context"

	deploymentpb "go.temporal.io/api/deployment/v1"
	failurepb "go.temporal.io/api/failure/v1"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/namespace"
)

// noHandover is the router's behaviour while WCIs never move between backends.
type noHandover struct{}

func newHandoverChecks(ChasmBackend, *dynamicconfig.Collection) handoverChecks { return noHandover{} }

func (noHandover) retryWhileMigrating(_ context.Context, op func() error) error { return op() }

func (noHandover) arrivedOnCHASM(context.Context, *namespace.Namespace, *deploymentpb.WorkerDeploymentVersion) (bool, error) {
	return false, nil
}

func (noHandover) leftWorkflow(error) bool { return false }

func (noHandover) deleteArrivedOnCHASM(context.Context, *namespace.Namespace, *deploymentpb.WorkerDeploymentVersion, string) error {
	return nil
}

// A workflow never freezes without handovers.
func migrationPendingError(*failurepb.Failure) error { return nil }
