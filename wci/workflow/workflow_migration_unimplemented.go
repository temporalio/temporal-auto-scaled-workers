package workflow

import (
	"errors"

	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	"go.temporal.io/sdk/workflow"
)

// MigrationClient moves a WCI to CHASM; unused while WCIs never move between backends.
type MigrationClient interface{}

// handoverState holds no state while WCIs never move between backends.
type handoverState struct{}

var errMigrationUnsupported = errors.New("moving a worker controller instance to CHASM is not supported")

// A run never starts pending, so these never run.
func (handoverState) rejectUpdatesWhilePending(workflow.Context) error { return nil }

func (handoverState) awaitMigrationActivation(workflow.Context) (bool, error) { return true, nil }

func (handoverState) returnTaskAddsToCHASM(workflow.Context) {}

func (handoverState) acceptRetriedActivation(workflow.Context) error { return nil }

func (handoverState) validateMigrateToCHASM(*iface.MigrateToCHASMRequest) error {
	return errMigrationUnsupported
}

func (handoverState) handleMigrateToCHASM(workflow.Context, *iface.MigrateToCHASMRequest) error {
	return errMigrationUnsupported
}

func (handoverState) migrateToCHASM(workflow.Context) bool { return false }

func (handoverState) ensureNotMigrating() error { return nil }
