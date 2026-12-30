package workflow

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/auto-scaled-workers/wci/client"
	"go.temporal.io/auto-scaled-workers/wci/handover"
)

// The CHASM target owns how the server's answers read, and the activities record them as (bool, error) so
// running workflows replay: Unclear is the error, Rejected is a definite false.
func TestCHASMTargetOutcomes(t *testing.T) {
	req := &CHASMMigrationRequest{Token: "t1"}
	newTarget := func(f *fakeMigrationClient) chasmTarget {
		return chasmTarget{client: f, pendingTTL: func() time.Duration { return time.Minute }}
	}
	unclear := fmt.Errorf("wrapped: %w", errors.New("deadline exceeded"))

	for name, tc := range map[string]struct {
		client *fakeMigrationClient
		call   func(chasmTarget) (handover.Outcome, error)
		want   handover.Outcome
		result bool
	}{
		"prepare accepted": {&fakeMigrationClient{}, func(c chasmTarget) (handover.Outcome, error) { return c.Prepare(t.Context(), req) }, handover.Accepted, true},
		"prepare unsupported": {&fakeMigrationClient{prepareErr: fmt.Errorf("x: %w", client.ErrProviderNotSupportedOnCHASM)},
			func(c chasmTarget) (handover.Outcome, error) { return c.Prepare(t.Context(), req) }, handover.Rejected, false},
		"prepare over a target with another token": {&fakeMigrationClient{prepareErr: serviceerror.NewAlreadyExists("exists")},
			func(c chasmTarget) (handover.Outcome, error) { return c.Prepare(t.Context(), req) }, handover.Rejected, false},
		"prepare with no answer":    {&fakeMigrationClient{prepareErr: unclear}, func(c chasmTarget) (handover.Outcome, error) { return c.Prepare(t.Context(), req) }, handover.Unclear, false},
		"activate accepted":         {&fakeMigrationClient{prepares: []string{"t1"}}, func(c chasmTarget) (handover.Outcome, error) { return c.Activate(t.Context(), req) }, handover.Accepted, true},
		"activate on a gone target": {&fakeMigrationClient{}, func(c chasmTarget) (handover.Outcome, error) { return c.Activate(t.Context(), req) }, handover.Rejected, false},
		"activate with no answer": {&fakeMigrationClient{prepares: []string{"t1"}, activateErr: []error{unclear}},
			func(c chasmTarget) (handover.Outcome, error) { return c.Activate(t.Context(), req) }, handover.Unclear, false},
	} {
		t.Run(name, func(t *testing.T) {
			outcome, err := tc.call(newTarget(tc.client))
			require.Equal(t, tc.want, outcome)
			ok, recordedErr := handoverResult(outcome, err)
			require.Equal(t, tc.result, ok)
			require.Equal(t, tc.want, handover.Of(ok, recordedErr), "the workflow reads the recorded result back as the same outcome")
		})
	}
}
