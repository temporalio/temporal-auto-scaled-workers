package client

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/server/common/dynamicconfig"
)

// A handover between the router's probes must not start a second workflow run.
func TestRouting_UpdateDuringHandover(t *testing.T) {
	notFound := serviceerror.NewNotFound("workflow execution already completed")
	gateOn := dynamicconfig.StaticClient{
		WorkerControllerCHASMCreationEnabled.Key():        true,
		WorkerControllerCHASMCreationRolloutPercent.Key(): 100,
	}
	tests := []struct {
		name          string
		chasm         *fakeBackend
		workflow      *fakeBackend
		settings      dynamicconfig.StaticClient
		wantCHASM     []string
		wantWorkflow  []string
		wantErrNotNil bool
	}{
		{
			// Create on CHASM is unsupported, but the handover activated meanwhile: no workflow fallback.
			name:          "unsupported_create_after_activation",
			chasm:         &fakeBackend{existsSeq: []bool{false, true}, err: ErrProviderNotSupportedOnCHASM},
			workflow:      &fakeBackend{},
			settings:      gateOn,
			wantCHASM:     []string{"exists", "update", "exists", "exists", "update"},
			wantWorkflow:  []string{"exists"},
			wantErrNotNil: true,
		},
		{
			name:         "unsupported_create_falls_back",
			chasm:        &fakeBackend{err: ErrProviderNotSupportedOnCHASM},
			workflow:     &fakeBackend{},
			settings:     gateOn,
			wantCHASM:    []string{"exists", "update", "exists"},
			wantWorkflow: []string{"exists", "update"},
		},
		{
			// CHASM probe sees a pending target, the workflow probe sees the run closed: re-probe CHASM.
			name:         "to_chasm_activates_between_probes",
			chasm:        &fakeBackend{existsSeq: []bool{false, true}},
			workflow:     &fakeBackend{},
			wantCHASM:    []string{"exists", "exists", "update"},
			wantWorkflow: []string{"exists"},
		},
		{
			// The probed run closes before the update lands: start over, find it on CHASM.
			name:         "to_chasm_activates_after_probes",
			chasm:        &fakeBackend{existsSeq: []bool{false, true}},
			workflow:     &fakeBackend{exists: true, runningErr: notFound},
			wantCHASM:    []string{"exists", "exists", "update"},
			wantWorkflow: []string{"exists", "update-running"},
		},
		{
			name:          "keeps_moving",
			chasm:         &fakeBackend{},
			workflow:      &fakeBackend{exists: true, runningErr: notFound},
			wantCHASM:     []string{"exists", "exists", "exists"},
			wantWorkflow:  []string{"exists", "update-running", "exists", "update-running", "exists", "update-running"},
			wantErrNotNil: true,
		},
		{
			name:         "new_on_workflow",
			chasm:        &fakeBackend{},
			workflow:     &fakeBackend{},
			wantCHASM:    []string{"exists", "exists"},
			wantWorkflow: []string{"exists", "update"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newTestRouter(tc.workflow, tc.chasm, tc.settings).UpdateWorkerControllerInstance(t.Context(), newTestNamespace(), newTestVersion(), nil, "id", nil, nil)
			require.Equal(t, tc.wantErrNotNil, err != nil, err)
			require.Equal(t, tc.wantCHASM, tc.chasm.calls)
			require.Equal(t, tc.wantWorkflow, tc.workflow.calls)
		})
	}
}

func TestRouting_DeleteRechecksCHASM(t *testing.T) {
	notFound := serviceerror.NewNotFound("missing")
	other := errors.New("boom")
	tests := []struct {
		name         string
		chasmErrs    []error
		workflowErrs []error
		settings     dynamicconfig.StaticClient
		wantCHASM    int
		wantErr      error
	}{
		{name: "served_by_chasm", wantCHASM: 1},
		// Pending target at the first probe, activated by the re-check.
		{name: "handover_between_calls", chasmErrs: []error{notFound}, wantCHASM: 2},
		{name: "absent_everywhere", chasmErrs: []error{notFound, notFound}, wantCHASM: 2},
		{name: "recheck_error", chasmErrs: []error{notFound, other}, wantCHASM: 2, wantErr: other},
		{name: "workflow_error", chasmErrs: []error{notFound}, workflowErrs: []error{other}, wantCHASM: 1, wantErr: other},
		{name: "routing_disabled", settings: dynamicconfig.StaticClient{WorkerControllerCHASMRoutingEnabled.Key(): false}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			workflow := &fakeBackend{deleteErrs: tc.workflowErrs}
			chasm := &fakeBackend{deleteErrs: tc.chasmErrs}
			err := newTestRouter(workflow, chasm, tc.settings).DeleteWorkerControllerInstance(t.Context(), newTestNamespace(), newTestVersion(), "id")
			require.ErrorIs(t, err, tc.wantErr)
			require.Len(t, chasm.calls, tc.wantCHASM)
		})
	}
}

func frozenErr() error {
	return fmt.Errorf("%w: %w", ErrMigrationPending, serviceerror.NewUnavailable("frozen"))
}

func fastPendingRetry(r *routingClient) *migrationChecks {
	m := r.handover.(*migrationChecks)
	m.pendingRetryInitial, m.pendingRetryMax, m.pendingRetryMargin = time.Millisecond, 5*time.Millisecond, 20*time.Millisecond
	return m
}

// A WCI frozen for a handover is retried until the handover ends, so the caller sees the outcome, not the freeze.
func TestRouting_RetriesWhileMigrating(t *testing.T) {
	t.Run("update", func(t *testing.T) {
		workflow, chasm := &fakeBackend{}, &fakeBackend{exists: true, updateErrs: []error{frozenErr(), frozenErr()}}
		r := newTestRouter(workflow, chasm, nil)
		fastPendingRetry(r)
		_, err := r.UpdateWorkerControllerInstance(t.Context(), newTestNamespace(), newTestVersion(), nil, "id", nil, nil)
		require.NoError(t, err)
		require.Equal(t, 3, countOf(chasm.calls, "update"))
	})
	t.Run("delete", func(t *testing.T) {
		workflow, chasm := &fakeBackend{}, &fakeBackend{deleteErrs: []error{frozenErr(), frozenErr()}}
		r := newTestRouter(workflow, chasm, nil)
		fastPendingRetry(r)
		require.NoError(t, r.DeleteWorkerControllerInstance(t.Context(), newTestNamespace(), newTestVersion(), "id"))
		require.Equal(t, []string{"delete", "delete", "delete"}, chasm.calls)
		require.Empty(t, workflow.calls)
	})
	t.Run("other errors are not retried", func(t *testing.T) {
		workflow, chasm := &fakeBackend{}, &fakeBackend{deleteErrs: []error{serviceerror.NewInvalidArgument("bad")}}
		r := newTestRouter(workflow, chasm, nil)
		fastPendingRetry(r)
		var invalid *serviceerror.InvalidArgument
		require.ErrorAs(t, r.DeleteWorkerControllerInstance(t.Context(), newTestNamespace(), newTestVersion(), "id"), &invalid)
		require.Equal(t, []string{"delete"}, chasm.calls)
	})
}

// A freeze that outlasts the caller's deadline returns the retryable error a margin before it, not at it.
func TestRouting_StopsRetryingBeforeTheDeadline(t *testing.T) {
	workflow, chasm := &fakeBackend{}, &fakeBackend{exists: true, err: frozenErr()}
	r := newTestRouter(workflow, chasm, nil)
	m := fastPendingRetry(r)
	m.pendingRetryMargin = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	deadline, _ := ctx.Deadline()
	_, err := r.UpdateWorkerControllerInstance(ctx, newTestNamespace(), newTestVersion(), nil, "id", nil, nil)
	require.ErrorIs(t, err, ErrMigrationPending)
	require.Greater(t, time.Until(deadline), m.pendingRetryMargin/2, "returned about a margin before the deadline")
	require.Greater(t, countOf(chasm.calls, "update"), 1)
}

// Without a caller deadline, retries stop at the activation deadline, by which the handover has ended.
func TestRouting_RetriesAtMostTheActivationTimeout(t *testing.T) {
	workflow, chasm := &fakeBackend{}, &fakeBackend{deleteErrs: slices.Repeat([]error{frozenErr()}, 1000)}
	r := newTestRouter(workflow, chasm, dynamicconfig.StaticClient{WorkerControllerCHASMMigrationPendingTTL.Key(): 30 * time.Millisecond})
	fastPendingRetry(r)
	start := time.Now()
	require.ErrorIs(t, r.DeleteWorkerControllerInstance(t.Context(), newTestNamespace(), newTestVersion(), "id"), ErrMigrationPending)
	require.Less(t, time.Since(start), time.Second)
	require.Greater(t, len(chasm.calls), 1)
}

// A WCI may move between backends while the router probes them, so a double miss re-checks both before creating.
func TestRouting_WorkflowFirstUpdateRechecksBeforeCreate(t *testing.T) {
	tests := []struct {
		name         string
		chasm        *fakeBackend
		workflow     *fakeBackend
		wantCHASM    []string
		wantWorkflow []string
	}{
		{
			// Missed on both: probe the workflow and CHASM again before creating, as the WCI may have moved.
			name:         "new_rechecks_both",
			chasm:        &fakeBackend{},
			workflow:     &fakeBackend{},
			wantCHASM:    []string{"exists", "exists"},
			wantWorkflow: []string{"exists", "exists", "update"},
		},
		{
			// The workflow's run moved back to CHASM between the probes: found on the re-check, no second owner.
			name:         "moved_to_chasm_between_probes",
			chasm:        &fakeBackend{existsSeq: []bool{false, true}},
			workflow:     &fakeBackend{},
			wantCHASM:    []string{"exists", "exists", "update"},
			wantWorkflow: []string{"exists", "exists"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newTestRouter(tc.workflow, tc.chasm, workflowFirst).UpdateWorkerControllerInstance(t.Context(), newTestNamespace(), newTestVersion(), nil, "id", nil, nil)
			require.NoError(t, err)
			require.Equal(t, tc.wantCHASM, tc.chasm.calls)
			require.Equal(t, tc.wantWorkflow, tc.workflow.calls)
		})
	}
}

func countOf(calls []string, name string) int {
	n := 0
	for _, c := range calls {
		if c == name {
			n++
		}
	}
	return n
}
