package client

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	deploymentpb "go.temporal.io/api/deployment/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	wcimetrics "go.temporal.io/auto-scaled-workers/wci/metrics"
	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/metrics"
	"go.temporal.io/server/common/metrics/metricstest"
	"go.temporal.io/server/common/namespace"
)

// fakeBackend implements the Client methods the router calls and records them.
type fakeBackend struct {
	Client
	count       int64
	countErr    error
	limitErr    error
	uncovered   []string
	limitChecks int

	exists bool
	// existsSeq, when set, answers successive probes (the last repeats): a handover between probes.
	existsSeq  []bool
	err        error
	runningErr error
	deleteErrs []error
	// updateErrs, when set, answers successive updates before err applies.
	updateErrs []error
	calls      []string
}

func (f *fakeBackend) WorkerControllerInstanceExists(context.Context, *namespace.Namespace, *deploymentpb.WorkerDeploymentVersion) (bool, error) {
	f.calls = append(f.calls, "exists")
	if len(f.existsSeq) > 0 {
		f.exists = f.existsSeq[0]
		if len(f.existsSeq) > 1 {
			f.existsSeq = f.existsSeq[1:]
		}
	}
	return f.exists, nil
}

func (f *fakeBackend) updateRunningWorkerControllerInstance(context.Context, *namespace.Namespace, *deploymentpb.WorkerDeploymentVersion, []byte, string, map[string]iface.ScalingGroupSpecUpdate, []string) (*iface.UpdateWorkerControllerInstanceResponse, error) {
	f.calls = append(f.calls, "update-running")
	return &iface.UpdateWorkerControllerInstanceResponse{}, f.runningErr
}

func (f *fakeBackend) DeleteWorkerControllerInstance(context.Context, *namespace.Namespace, *deploymentpb.WorkerDeploymentVersion, string) error {
	f.calls = append(f.calls, "delete")
	if len(f.deleteErrs) == 0 {
		return nil
	}
	err := f.deleteErrs[0]
	f.deleteErrs = f.deleteErrs[1:]
	return err
}

func (f *fakeBackend) DescribeWorkerControllerInstance(context.Context, *namespace.Namespace, *deploymentpb.WorkerDeploymentVersion) (*iface.QueryDescribeWorkerControllerInstanceResponse, []byte, error) {
	f.calls = append(f.calls, "describe")
	return &iface.QueryDescribeWorkerControllerInstanceResponse{}, nil, f.err
}

func (f *fakeBackend) UpdateWorkerControllerInstance(context.Context, *namespace.Namespace, *deploymentpb.WorkerDeploymentVersion, []byte, string, map[string]iface.ScalingGroupSpecUpdate, []string) (*iface.UpdateWorkerControllerInstanceResponse, error) {
	f.calls = append(f.calls, "update")
	if len(f.updateErrs) > 0 {
		err := f.updateErrs[0]
		f.updateErrs = f.updateErrs[1:]
		return &iface.UpdateWorkerControllerInstanceResponse{}, err
	}
	return &iface.UpdateWorkerControllerInstanceResponse{}, f.err
}

func (f *fakeBackend) CountRunningInstances(context.Context, *namespace.Namespace) (int64, error) {
	return f.count, f.countErr
}

func (f *fakeBackend) UncoveredProviders(string) []string {
	return f.uncovered
}

func (f *fakeBackend) checkInstanceLimit(context.Context, *namespace.Namespace) error {
	f.limitChecks++
	return f.limitErr
}

func (f *fakeBackend) ValidateWorkerControllerInstanceSpec(context.Context, *namespace.Namespace, *deploymentpb.WorkerDeploymentVersion, string, map[string]iface.ScalingGroupSpecUpdate, []string) error {
	f.calls = append(f.calls, "validate")
	return f.err
}

func (f *fakeBackend) SignalTaskAddEvent(context.Context, *namespace.Namespace, *deploymentpb.WorkerDeploymentVersion, *iface.SignalTaskAddRequest) error {
	f.calls = append(f.calls, "signal")
	return f.err
}

func (f *fakeBackend) NotifySessionTaskAdd(context.Context, *namespace.Namespace, *deploymentpb.WorkerDeploymentVersion, *iface.WorkerControllerInstanceSessionArgs, *iface.SignalTaskAddRequest) error {
	f.calls = append(f.calls, "session")
	return f.err
}

// newTestRouter enables routing unless settings say otherwise. The open migration gate keeps CHASM first;
// workflowFirst closes it.
func newTestRouter(workflow, chasm *fakeBackend, settings dynamicconfig.StaticClient) *routingClient {
	merged := dynamicconfig.StaticClient{
		WorkerControllerCHASMRoutingEnabled.Key():          true,
		WorkerControllerEnabled.Key():                      true,
		WorkerControllerCHASMMigrationEnabled.Key():        true,
		WorkerControllerCHASMMigrationRolloutPercent.Key(): 100,
	}
	for k, v := range settings {
		merged[k] = v
	}
	return newRoutingClient(workflow, chasm, dynamicconfig.NewCollection(merged, log.NewNoopLogger()), metrics.NoopMetricsHandler, log.NewNoopLogger())
}

// A dry run has no version, so there is no instance to probe on CHASM.
func TestRouting_ValidateWithoutVersionIsAWorkflowDryRun(t *testing.T) {
	workflow, chasm := &fakeBackend{}, &fakeBackend{exists: true}
	r := newTestRouter(workflow, chasm, nil)
	require.NoError(t, r.ValidateWorkerControllerInstanceSpec(t.Context(), newTestNamespace(), nil, "id", nil, nil))
	require.Empty(t, chasm.calls)
	require.Equal(t, []string{"validate"}, workflow.calls)

	require.NoError(t, r.ValidateWorkerControllerInstanceSpec(t.Context(), newTestNamespace(), newTestVersion(), "id", nil, nil))
	require.Equal(t, []string{"exists", "validate"}, chasm.calls, "a version on CHASM validates there")
}

var workflowFirst = dynamicconfig.StaticClient{WorkerControllerCHASMMigrationEnabled.Key(): false}

func TestRouting_WorkflowFirstOrder(t *testing.T) {
	tests := []struct {
		name     string
		settings dynamicconfig.StaticClient
		want     bool
	}{
		{name: "both_gates_closed", settings: workflowFirst, want: true},
		{name: "migration_manual_only", settings: dynamicconfig.StaticClient{WorkerControllerCHASMMigrationManualOnly.Key(): true}, want: true},
		{name: "outside_both_percents", settings: dynamicconfig.StaticClient{
			WorkerControllerCHASMMigrationRolloutPercent.Key(): 0,
			WorkerControllerCHASMCreationEnabled.Key():         true,
		}, want: true},
		{name: "migration_open", want: false},
		{name: "creation_open", settings: dynamicconfig.StaticClient{
			WorkerControllerCHASMMigrationEnabled.Key():       false,
			WorkerControllerCHASMCreationEnabled.Key():        true,
			WorkerControllerCHASMCreationRolloutPercent.Key(): 100,
		}, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, newTestRouter(&fakeBackend{}, &fakeBackend{}, tc.settings).workflowFirst(newTestNamespace(), newTestVersion()))
		})
	}
}

// Workflow first, a workflow WCI is served in one call and a CHASM one is found on the fall-through.
func TestRouting_WorkflowFirstReadsFallThrough(t *testing.T) {
	for name, onWorkflow := range map[string]bool{"on_workflow": true, "on_chasm": false} {
		t.Run(name, func(t *testing.T) {
			describeWorkflow, describeCHASM := &fakeBackend{}, &fakeBackend{}
			if !onWorkflow {
				describeWorkflow.err = serviceerror.NewNotFound("no run")
			}
			_, _, err := newTestRouter(describeWorkflow, describeCHASM, workflowFirst).DescribeWorkerControllerInstance(t.Context(), newTestNamespace(), newTestVersion())
			require.NoError(t, err)
			require.Equal(t, []string{"describe"}, describeWorkflow.calls)
			require.Equal(t, !onWorkflow, len(describeCHASM.calls) == 1)

			existsWorkflow, existsCHASM := &fakeBackend{exists: onWorkflow}, &fakeBackend{exists: !onWorkflow}
			exists, err := newTestRouter(existsWorkflow, existsCHASM, workflowFirst).WorkerControllerInstanceExists(t.Context(), newTestNamespace(), newTestVersion())
			require.NoError(t, err)
			require.True(t, exists)
			require.Equal(t, []string{"exists"}, existsWorkflow.calls)
			require.Equal(t, !onWorkflow, len(existsCHASM.calls) == 1)

			validateWorkflow, validateCHASM := &fakeBackend{exists: onWorkflow}, &fakeBackend{exists: !onWorkflow}
			require.NoError(t, newTestRouter(validateWorkflow, validateCHASM, workflowFirst).ValidateWorkerControllerInstanceSpec(t.Context(), newTestNamespace(), newTestVersion(), "id", nil, nil))
			if onWorkflow {
				require.Equal(t, []string{"exists", "validate"}, validateWorkflow.calls)
				require.Empty(t, validateCHASM.calls)
			} else {
				require.Equal(t, []string{"exists"}, validateWorkflow.calls)
				require.Equal(t, []string{"exists", "validate"}, validateCHASM.calls)
			}
		})
	}
}

func TestRouting_WorkflowFirstUpdate(t *testing.T) {
	tests := []struct {
		name         string
		chasm        *fakeBackend
		workflow     *fakeBackend
		wantCHASM    []string
		wantWorkflow []string
	}{
		{
			name:         "on_workflow_one_probe",
			chasm:        &fakeBackend{},
			workflow:     &fakeBackend{exists: true},
			wantWorkflow: []string{"exists", "update-running"},
		},
		{
			name:         "on_chasm",
			chasm:        &fakeBackend{exists: true},
			workflow:     &fakeBackend{},
			wantCHASM:    []string{"exists", "update"},
			wantWorkflow: []string{"exists"},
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

// An existing CHASM WCI's unsupported-provider rejection reaches the caller; it never moves to the workflow.
func TestRouting_UnsupportedProviderOnExistingCHASMIsRejected(t *testing.T) {
	workflow, chasm := &fakeBackend{}, &fakeBackend{exists: true, err: ErrProviderNotSupportedOnCHASM}
	_, err := newTestRouter(workflow, chasm, nil).UpdateWorkerControllerInstance(t.Context(), newTestNamespace(), newTestVersion(), nil, "id", nil, nil)
	require.ErrorIs(t, err, ErrProviderNotSupportedOnCHASM)
	require.NotContains(t, workflow.calls, "update")
}

func TestRouting_WarnsAboutUncoveredProviders(t *testing.T) {
	creationOpen := dynamicconfig.StaticClient{WorkerControllerCHASMCreationEnabled.Key(): true}
	gatesClosed := dynamicconfig.StaticClient{WorkerControllerCHASMMigrationEnabled.Key(): false}
	tests := []struct {
		name      string
		settings  dynamicconfig.StaticClient
		uncovered [][]string
		wantWarns int
	}{
		{name: "once_per_namespace", settings: creationOpen, uncovered: [][]string{{"gcp-cloud-run"}, {"gcp-cloud-run"}}, wantWarns: 1},
		{name: "again_when_the_list_changes", settings: creationOpen, uncovered: [][]string{{"gcp-cloud-run"}, {"gcp-cloud-run", "k8s"}}, wantWarns: 2},
		{name: "after_being_fixed_and_broken_again", settings: creationOpen, uncovered: [][]string{{"k8s"}, nil, {"k8s"}}, wantWarns: 2},
		{name: "migration_gate_open", uncovered: [][]string{{"k8s"}}, wantWarns: 1},
		{name: "covered", settings: creationOpen, uncovered: [][]string{nil, nil}},
		{name: "gates_closed", settings: gatesClosed, uncovered: [][]string{{"k8s"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logger := log.NewMockLogger(gomock.NewController(t))
			logger.EXPECT().Warn(gomock.Any(), gomock.Any()).Times(tc.wantWarns)
			chasm := &fakeBackend{exists: true}
			r := newTestRouter(&fakeBackend{}, chasm, tc.settings)
			r.logger = logger
			for _, uncovered := range tc.uncovered {
				chasm.uncovered = uncovered
				_, err := r.UpdateWorkerControllerInstance(t.Context(), newTestNamespace(), newTestVersion(), nil, "id", nil, nil)
				require.NoError(t, err)
			}
		})
	}
}

// Deletes stay CHASM first under the workflow-first order: a workflow-first delete can complete a run that CHASM
// is still activating, and CHASM would then resume the deleted WCI.
func TestRouting_DeleteStaysCHASMFirst(t *testing.T) {
	workflow, chasm := &fakeBackend{}, &fakeBackend{}
	require.NoError(t, newTestRouter(workflow, chasm, workflowFirst).DeleteWorkerControllerInstance(t.Context(), newTestNamespace(), newTestVersion(), "id"))
	require.Equal(t, []string{"delete"}, chasm.calls)
}

// The served backend is tagged only when workercontroller.metrics.tags asks for it.
func TestRouting_BackendTagIsOptional(t *testing.T) {
	for name, include := range map[string]bool{"off": false, "on": true} {
		t.Run(name, func(t *testing.T) {
			r := newTestRouter(&fakeBackend{}, &fakeBackend{}, dynamicconfig.StaticClient{
				WorkerControllerMetricTags.Key(): map[string]any{"IncludeBackendTag": include},
			})
			capture := metricstest.NewCaptureHandler()
			c := capture.StartCapture()
			defer capture.StopCapture(c)
			r.metricsHandler = capture
			_, _, err := r.DescribeWorkerControllerInstance(t.Context(), newTestNamespace(), newTestVersion())
			require.NoError(t, err)
			recs := c.Snapshot()[wcimetrics.ClientRequests.Name()]
			require.Len(t, recs, 1)
			backend, ok := recs[0].Tags[wcimetrics.BackendTagName]
			require.Equal(t, include, ok)
			if include {
				require.Equal(t, backendCHASM, backend)
			}
		})
	}
}

func TestRouting_DescribeFallsThrough(t *testing.T) {
	other := errors.New("boom")
	tests := []struct {
		name         string
		chasmErr     error
		settings     dynamicconfig.StaticClient
		wantWorkflow bool
		wantErr      error
	}{
		{name: "served_by_chasm"},
		{name: "chasm_not_found", chasmErr: serviceerror.NewNotFound("missing"), wantWorkflow: true},
		{name: "chasm_closed", chasmErr: ErrInstanceClosed, wantWorkflow: true},
		{name: "chasm_other_error", chasmErr: other, wantErr: other},
		{name: "routing_disabled", settings: dynamicconfig.StaticClient{WorkerControllerCHASMRoutingEnabled.Key(): false}, wantWorkflow: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			workflow, chasm := &fakeBackend{}, &fakeBackend{err: tc.chasmErr}
			_, _, err := newTestRouter(workflow, chasm, tc.settings).DescribeWorkerControllerInstance(t.Context(), newTestNamespace(), newTestVersion())
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, tc.wantWorkflow, len(workflow.calls) == 1)
		})
	}
}

var nexusUpsert = map[string]iface.ScalingGroupSpecUpdate{"g": {Spec: iface.ScalingGroupSpec{
	Compute: iface.ComputeProviderSpec{ProviderType: iface.ComputeProviderTypeNexus, NexusEndpoint: "ep"},
}}}

func TestRouting_UpdatePlacement(t *testing.T) {
	gateOn := dynamicconfig.StaticClient{
		WorkerControllerCHASMCreationEnabled.Key():        true,
		WorkerControllerCHASMCreationRolloutPercent.Key(): 100,
	}
	tests := []struct {
		name      string
		onCHASM   bool
		onWF      bool
		chasmErr  error
		settings  dynamicconfig.StaticClient
		upserts   map[string]iface.ScalingGroupSpecUpdate
		wantCHASM bool
	}{
		{name: "existing_chasm", onCHASM: true, wantCHASM: true},
		// Gate on must not move an existing workflow WCI.
		{name: "existing_workflow", onWF: true, settings: gateOn},
		{name: "new_gate_on", settings: gateOn, wantCHASM: true},
		{name: "new_gate_off"},
		{name: "new_gate_zero_percent", settings: dynamicconfig.StaticClient{WorkerControllerCHASMCreationEnabled.Key(): true}},
		{name: "new_provider_unsupported", settings: gateOn, chasmErr: ErrProviderNotSupportedOnCHASM},
		{name: "new_nexus_provider_gate_off", upserts: nexusUpsert, wantCHASM: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			workflow := &fakeBackend{exists: tc.onWF}
			chasm := &fakeBackend{exists: tc.onCHASM, err: tc.chasmErr}
			_, err := newTestRouter(workflow, chasm, tc.settings).UpdateWorkerControllerInstance(t.Context(), newTestNamespace(), newTestVersion(), nil, "id", tc.upserts, nil)
			require.NoError(t, err)
			require.Equal(t, tc.wantCHASM, !slices.Contains(workflow.calls, "update") && !slices.Contains(workflow.calls, "update-running"))
		})
	}
}

// A CHASM create is held to the namespace's instance limit; an existing CHASM WCI isn't.
func TestRouting_CHASMCreateChecksInstanceLimit(t *testing.T) {
	gateOn := dynamicconfig.StaticClient{
		WorkerControllerCHASMCreationEnabled.Key():        true,
		WorkerControllerCHASMCreationRolloutPercent.Key(): 100,
	}
	full := serviceerror.NewResourceExhausted(enumspb.RESOURCE_EXHAUSTED_CAUSE_WORKER_DEPLOYMENT_LIMITS, "full")

	workflow, chasm := &fakeBackend{limitErr: full}, &fakeBackend{}
	_, err := newTestRouter(workflow, chasm, gateOn).UpdateWorkerControllerInstance(t.Context(), newTestNamespace(), newTestVersion(), nil, "id", nil, nil)
	require.ErrorIs(t, err, full)
	require.NotContains(t, chasm.calls, "update", "nothing created")
	require.Equal(t, 1, workflow.limitChecks)

	workflow, chasm = &fakeBackend{limitErr: full}, &fakeBackend{exists: true}
	_, err = newTestRouter(workflow, chasm, gateOn).UpdateWorkerControllerInstance(t.Context(), newTestNamespace(), newTestVersion(), nil, "id", nil, nil)
	require.NoError(t, err)
	require.Zero(t, workflow.limitChecks)
}

// With the controller disabled, the CHASM path rejects updates as the workflow client does.
func TestRouting_UpdateRequiresWorkerControllerEnabled(t *testing.T) {
	for name, existing := range map[string]bool{"create": false, "existing": true} {
		t.Run(name, func(t *testing.T) {
			workflow, chasm := &fakeBackend{}, &fakeBackend{exists: existing}
			_, err := newTestRouter(workflow, chasm, dynamicconfig.StaticClient{
				WorkerControllerEnabled.Key():                     false,
				WorkerControllerCHASMCreationEnabled.Key():        true,
				WorkerControllerCHASMCreationRolloutPercent.Key(): 100,
			}).UpdateWorkerControllerInstance(t.Context(), newTestNamespace(), newTestVersion(), nil, "id", nexusUpsert, nil)
			var precondition *serviceerror.FailedPrecondition
			require.ErrorAs(t, err, &precondition)
			require.Empty(t, chasm.calls)
			require.Empty(t, workflow.calls)
		})
	}
}

func TestRouting_SignalCachesBackend(t *testing.T) {
	workflow := &fakeBackend{}
	chasm := &fakeBackend{err: serviceerror.NewNotFound("missing")}
	router := newTestRouter(workflow, chasm, nil)

	require.NoError(t, router.SignalTaskAddEvent(t.Context(), newTestNamespace(), newTestVersion(), &iface.SignalTaskAddRequest{}))
	require.Equal(t, []string{"signal"}, chasm.calls)

	// Cached on workflow: CHASM is not probed again.
	require.NoError(t, router.SignalTaskAddEvent(t.Context(), newTestNamespace(), newTestVersion(), &iface.SignalTaskAddRequest{}))
	require.Equal(t, []string{"signal"}, chasm.calls)
	require.Equal(t, []string{"signal", "signal"}, workflow.calls)

	// Migrated to CHASM: workflow now NotFound, CHASM accepts.
	workflow.err, chasm.err = serviceerror.NewNotFound("completed"), nil
	require.NoError(t, router.SignalTaskAddEvent(t.Context(), newTestNamespace(), newTestVersion(), &iface.SignalTaskAddRequest{}))
	require.Equal(t, []string{"signal", "signal"}, chasm.calls)
}

func TestRouting_SessionTaskAddGoesToWorkflow(t *testing.T) {
	workflow, chasm := &fakeBackend{}, &fakeBackend{}
	router := newTestRouter(workflow, chasm, nil)

	require.NoError(t, router.NotifySessionTaskAdd(t.Context(), newTestNamespace(), newTestVersion(), &iface.WorkerControllerInstanceSessionArgs{}, &iface.SignalTaskAddRequest{}))
	require.Equal(t, []string{"session"}, workflow.calls)
	require.Empty(t, chasm.calls)
}

func TestRouting_SignalStopsOnNonFallthroughError(t *testing.T) {
	other := errors.New("boom")
	workflow, chasm := &fakeBackend{}, &fakeBackend{err: other}
	err := newTestRouter(workflow, chasm, nil).SignalTaskAddEvent(t.Context(), newTestNamespace(), newTestVersion(), &iface.SignalTaskAddRequest{})
	require.ErrorIs(t, err, other)
	require.Empty(t, workflow.calls)
}
