// Package handovertest checks that a handover target keeps the contract its source relies on. Each target
// runs the same suite through its own transport, so a target that misreads an answer fails here.
package handovertest

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.temporal.io/auto-scaled-workers/wci/handover"
)

// Harness drives one target through its real transport, plus the test-only controls the protocol lacks.
type Harness interface {
	// Prepare creates the target pending for token.
	Prepare(t *testing.T, token string) (handover.Outcome, error)
	// Activate commits token, delivering the first taskAdds entries of the source's queue.
	Activate(t *testing.T, token string, taskAdds int) (handover.Outcome, error)
	Abort(t *testing.T, token string) (handover.Outcome, error)
	// PassDeadline lets a pending target reach its activation deadline and abort itself.
	PassDeadline(t *testing.T)
	// Delete deletes the live target.
	Delete(t *testing.T)
	// Live reports whether the target is the live controller.
	Live(t *testing.T) bool
	// AppliedTaskAdds counts the entries of the source's queue the target has applied.
	AppliedTaskAdds(t *testing.T) int
}

const (
	token      = "handover-1"
	otherToken = "handover-2"
)

// Run checks every clause of the contract, each against a new target.
func Run(t *testing.T, newHarness func(t *testing.T) Harness) {
	accepted := func(t *testing.T, outcome handover.Outcome, err error) {
		t.Helper()
		require.Equal(t, handover.Accepted, outcome, "error: %v", err)
	}

	t.Run("prepare is idempotent and leaves the target inert", func(t *testing.T) {
		h := newHarness(t)
		o, err := h.Prepare(t, token)
		accepted(t, o, err)
		o, err = h.Prepare(t, token)
		accepted(t, o, err)
		require.False(t, h.Live(t))
	})

	// A target may only see the competing token as refused at activate: the workflow target can't tell a run
	// with another token from its own run after a continue-as-new until it asks it to activate.
	t.Run("a competing prepare does not take over a pending target", func(t *testing.T) {
		h := newHarness(t)
		o, err := h.Prepare(t, token)
		accepted(t, o, err)
		_, _ = h.Prepare(t, otherToken)
		o, _ = h.Activate(t, otherToken, 0)
		require.Equal(t, handover.Rejected, o)
		o, err = h.Activate(t, token, 0)
		accepted(t, o, err)
	})

	t.Run("activate commits only with the pending token", func(t *testing.T) {
		h := newHarness(t)
		o, err := h.Prepare(t, token)
		accepted(t, o, err)
		o, _ = h.Activate(t, otherToken, 0)
		require.Equal(t, handover.Rejected, o)
		require.False(t, h.Live(t))
		o, err = h.Activate(t, token, 0)
		accepted(t, o, err)
		require.True(t, h.Live(t))
	})

	t.Run("a retried activate after success is accepted", func(t *testing.T) {
		h := newHarness(t)
		o, err := h.Prepare(t, token)
		accepted(t, o, err)
		o, err = h.Activate(t, token, 0)
		accepted(t, o, err)
		o, err = h.Activate(t, token, 0)
		accepted(t, o, err)
		require.True(t, h.Live(t))
	})

	// A lost response to the commit: reading the retry as a rejection would unfreeze the source while the
	// target lived on, or after it was deleted.
	t.Run("a retried activate after the target was deleted is accepted and does not revive it", func(t *testing.T) {
		h := newHarness(t)
		o, err := h.Prepare(t, token)
		accepted(t, o, err)
		o, err = h.Activate(t, token, 0)
		accepted(t, o, err)
		h.Delete(t)
		o, err = h.Activate(t, token, 0)
		accepted(t, o, err)
		require.False(t, h.Live(t))
	})

	t.Run("activate after abort is rejected", func(t *testing.T) {
		h := newHarness(t)
		o, err := h.Prepare(t, token)
		accepted(t, o, err)
		o, err = h.Abort(t, token)
		accepted(t, o, err)
		o, _ = h.Activate(t, token, 0)
		require.Equal(t, handover.Rejected, o)
		require.False(t, h.Live(t))
	})

	t.Run("activate past the deadline is rejected", func(t *testing.T) {
		h := newHarness(t)
		o, err := h.Prepare(t, token)
		accepted(t, o, err)
		h.PassDeadline(t)
		o, _ = h.Activate(t, token, 0)
		require.Equal(t, handover.Rejected, o)
		require.False(t, h.Live(t))
	})

	t.Run("abort without a target is accepted", func(t *testing.T) {
		h := newHarness(t)
		o, err := h.Abort(t, token)
		accepted(t, o, err)
	})

	t.Run("queued task-adds are applied once across retries and forwards", func(t *testing.T) {
		h := newHarness(t)
		o, err := h.Prepare(t, token)
		accepted(t, o, err)
		o, err = h.Activate(t, token, 2)
		accepted(t, o, err)
		require.Equal(t, 2, h.AppliedTaskAdds(t))
		o, err = h.Activate(t, token, 2)
		accepted(t, o, err)
		require.Equal(t, 2, h.AppliedTaskAdds(t), "a retry applies nothing again")
		o, err = h.Activate(t, token, 3)
		accepted(t, o, err)
		require.Equal(t, 3, h.AppliedTaskAdds(t), "a forward applies only the new entry")
	})
}
