package client

import (
	"context"
	"errors"
	"time"

	deploymentpb "go.temporal.io/api/deployment/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/namespace"
)

const (
	// Retrying a WCI frozen for a handover; the margin leaves the last attempt's error time to reach the caller.
	pendingRetryInitialInterval = 100 * time.Millisecond
	pendingRetryMaxInterval     = 2 * time.Second
	pendingRetryMargin          = 2 * time.Second
)

// migrationChecks are the router's handover checks.
type migrationChecks struct {
	chasm ChasmBackend
	// A handover ends by its activation deadline, so a frozen WCI is retried at most that long.
	activationTimeout   dynamicconfig.DurationPropertyFn
	pendingRetryInitial time.Duration
	pendingRetryMax     time.Duration
	pendingRetryMargin  time.Duration
}

func newHandoverChecks(chasm ChasmBackend, dc *dynamicconfig.Collection) handoverChecks {
	return &migrationChecks{
		chasm:               chasm,
		activationTimeout:   WorkerControllerCHASMMigrationPendingTTL.Get(dc),
		pendingRetryInitial: pendingRetryInitialInterval,
		pendingRetryMax:     pendingRetryMaxInterval,
		pendingRetryMargin:  pendingRetryMargin,
	}
}

// retryWhileMigrating repeats op while the WCI is frozen for a handover, until the activation deadline or shortly
// before the caller's deadline, whichever comes first; then it returns the last error.
func (m *migrationChecks) retryWhileMigrating(ctx context.Context, op func() error) error {
	stop := time.Now().Add(m.activationTimeout())
	if deadline, ok := ctx.Deadline(); ok && deadline.Add(-m.pendingRetryMargin).Before(stop) {
		stop = deadline.Add(-m.pendingRetryMargin)
	}
	wait := m.pendingRetryInitial
	for {
		err := op()
		if !errors.Is(err, ErrMigrationPending) || time.Now().Add(wait).After(stop) {
			return err
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
		wait = min(2*wait, m.pendingRetryMax)
	}
}

func (m *migrationChecks) arrivedOnCHASM(ctx context.Context, ns *namespace.Namespace, version *deploymentpb.WorkerDeploymentVersion) (bool, error) {
	return m.chasm.WorkerControllerInstanceExists(ctx, ns, version)
}

func (m *migrationChecks) leftWorkflow(err error) bool {
	_, ok := errors.AsType[*serviceerror.NotFound](err)
	return ok
}

func (m *migrationChecks) deleteArrivedOnCHASM(ctx context.Context, ns *namespace.Namespace, version *deploymentpb.WorkerDeploymentVersion, identity string) error {
	if err := m.chasm.DeleteWorkerControllerInstance(ctx, ns, version, identity); !fallsThrough(err) {
		return err
	}
	return nil
}
