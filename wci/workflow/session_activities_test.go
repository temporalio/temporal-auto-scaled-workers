package workflow

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	deploymentpb "go.temporal.io/api/deployment/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/auto-scaled-workers/wci/client"
	"go.temporal.io/auto-scaled-workers/wci/workflow/iface"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	persistencespb "go.temporal.io/server/api/persistence/v1"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/namespace"
)

// fakeParentWCIClient implements the client.Client calls the session activities use to read
// the parent version WCI. Like clientImpl, WorkerControllerInstanceExists reports a missing or
// closed parent as false, and DescribeWorkerControllerInstance reports a missing or deleted
// parent as NotFound. Other methods hit the nil embedded interface and panic.
type fakeParentWCIClient struct {
	client.Client

	// WorkerControllerInstanceExists.
	running   bool
	existsErr error
	// DescribeWorkerControllerInstance (describe-wci).
	desc        *iface.QueryDescribeWorkerControllerInstanceResponse
	describeErr error

	existsCalls   []*deploymentpb.WorkerDeploymentVersion
	describeCalls []*deploymentpb.WorkerDeploymentVersion
	namespaces    []string
}

func (f *fakeParentWCIClient) WorkerControllerInstanceExists(_ context.Context, ns *namespace.Namespace, version *deploymentpb.WorkerDeploymentVersion) (bool, error) {
	f.existsCalls = append(f.existsCalls, version)
	f.namespaces = append(f.namespaces, ns.Name().String())
	return f.running, f.existsErr
}

func (f *fakeParentWCIClient) DescribeWorkerControllerInstance(_ context.Context, ns *namespace.Namespace, version *deploymentpb.WorkerDeploymentVersion) (*iface.QueryDescribeWorkerControllerInstanceResponse, []byte, error) {
	f.describeCalls = append(f.describeCalls, version)
	f.namespaces = append(f.namespaces, ns.Name().String())
	if f.describeErr != nil {
		return nil, nil, f.describeErr
	}
	desc := f.desc
	if desc == nil {
		desc = &iface.QueryDescribeWorkerControllerInstanceResponse{}
	}
	return desc, desc.ConflictToken, nil
}

func newParentSpec() *iface.WorkerControllerInstanceSpec {
	return &iface.WorkerControllerInstanceSpec{
		ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{
			"agentcore": {
				TaskTypes: []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_WORKFLOW},
				Compute:   iface.ComputeProviderSpec{ProviderType: iface.ComputeProviderTypeAWSAgentCore},
			},
			// Lambda uses the invoke strategy but does not support sessions.
			"lambda": {
				TaskTypes: []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_WORKFLOW},
				Compute:   iface.ComputeProviderSpec{ProviderType: iface.ComputeProviderTypeAWSLambda},
			},
			"worker-set": {
				TaskTypes: []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_ACTIVITY},
				Compute:   iface.ComputeProviderSpec{ProviderType: iface.ComputeProviderTypeTestWorkerSet},
			},
			"not-enabled": {
				TaskTypes: []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_NEXUS},
				Compute:   iface.ComputeProviderSpec{ProviderType: iface.ComputeProviderTypeGCPCloudRun},
			},
		},
	}
}

func runInitSessionFromParent(t *testing.T, parent *fakeParentWCIClient) (*InitSessionFromParentResponse, error) {
	t.Helper()
	return runSessionParentActivity(t, parent, false)
}

// runSessionParentActivity runs InitSessionFromParent, or RefreshSessionSpec if refresh is
// set. Both share the parent read, so they must behave the same.
func runSessionParentActivity(t *testing.T, parent *fakeParentWCIClient, refresh bool) (*InitSessionFromParentResponse, error) {
	t.Helper()
	return runSessionParentActivityWithProviders(t, parent, refresh, defaultSessionTestEnabledProviders)
}

// defaultSessionTestEnabledProviders are the providers enabled for the namespace in the
// session parent-read tests. aws-agentcore is the only session-capable one without test_dep.
var defaultSessionTestEnabledProviders = []string{
	string(iface.ComputeProviderTypeAWSAgentCore),
	string(iface.ComputeProviderTypeAWSLambda),
	string(iface.ComputeProviderTypeTestInvoke),
	string(iface.ComputeProviderTypeTestWorkerSet),
	string(testFailingComputeProviderType),
}

func runSessionParentActivityWithProviders(t *testing.T, parent *fakeParentWCIClient, refresh bool, enabledProviders []string) (*InitSessionFromParentResponse, error) {
	t.Helper()
	ns := namespace.NewLocalNamespaceForTest(&persistencespb.NamespaceInfo{Name: "test-namespace"}, nil, "active")
	dc := dynamicconfig.NewCollection(dynamicconfig.StaticClient(map[dynamicconfig.Key]any{
		client.WorkerControllerEnabledComputeProviders.Key(): enabledProviders,
	}), log.NewNoopLogger())
	var wciClient client.Client
	if parent != nil {
		wciClient = parent
	}
	activities := NewActivities(ns, dc, nil, nil, nil, nil, wciClient)

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	rc := RequestContext{
		NamespaceName:     "test-namespace",
		DeploymentName:    "test-deployment",
		DeploymentBuildID: "test-build",
		SessionID:         testSessionID,
	}
	var val converter.EncodedValue
	var err error
	if refresh {
		env.RegisterActivity(activities.RefreshSessionSpec)
		val, err = env.ExecuteActivity(activities.RefreshSessionSpec, &RefreshSessionSpecRequest{RequestContext: rc})
	} else {
		env.RegisterActivity(activities.InitSessionFromParent)
		val, err = env.ExecuteActivity(activities.InitSessionFromParent, &InitSessionFromParentRequest{RequestContext: rc})
	}
	if err != nil {
		return nil, err
	}
	var resp InitSessionFromParentResponse
	require.NoError(t, val.Get(&resp))
	return &resp, nil
}

func TestInitSessionFromParent_KeepsOnlySessionCapableGroups(t *testing.T) {
	parent := &fakeParentWCIClient{running: true, desc: &iface.QueryDescribeWorkerControllerInstanceResponse{Spec: newParentSpec()}}
	resp, err := runInitSessionFromParent(t, parent)
	require.NoError(t, err)

	require.NotNil(t, resp.Spec)
	assert.Equal(t, []string{"agentcore"}, keys(resp.Spec.ScalingGroupSpecs))
	assert.Equal(t, []string{"lambda", "not-enabled", "worker-set"}, resp.DroppedGroups)
	assert.Empty(t, resp.UnavailableReason)

	wantVersion := &deploymentpb.WorkerDeploymentVersion{DeploymentName: "test-deployment", BuildId: "test-build"}
	require.Len(t, parent.existsCalls, 1, "checks that the parent version WCI is running")
	assert.True(t, proto.Equal(wantVersion, parent.existsCalls[0]))
	require.Len(t, parent.describeCalls, 1, "then describes it")
	assert.True(t, proto.Equal(wantVersion, parent.describeCalls[0]))
	assert.Equal(t, []string{"test-namespace", "test-namespace"}, parent.namespaces)
}

func TestInitSessionFromParent_Unavailable(t *testing.T) {
	nonSessionSpec := newParentSpec()
	delete(nonSessionSpec.ScalingGroupSpecs, "agentcore")

	tests := []struct {
		name   string
		parent *fakeParentWCIClient
		reason string
	}{
		{"parent missing or closed", &fakeParentWCIClient{}, SessionInitReasonParentNotFound},
		{"parent deleted or gone before describe", &fakeParentWCIClient{running: true, describeErr: serviceerror.NewNotFound("no Worker Controller Instance found")}, SessionInitReasonParentNotFound},
		{"no session-capable group", &fakeParentWCIClient{running: true, desc: &iface.QueryDescribeWorkerControllerInstanceResponse{Spec: nonSessionSpec}}, SessionInitReasonNotSupportedBySpec},
		{"empty spec", &fakeParentWCIClient{running: true, desc: &iface.QueryDescribeWorkerControllerInstanceResponse{}}, SessionInitReasonNotSupportedBySpec},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := runInitSessionFromParent(t, tc.parent)
			require.NoError(t, err)
			assert.Nil(t, resp.Spec)
			assert.Equal(t, tc.reason, resp.UnavailableReason)
		})
	}
}

// A parent that is not running is not described.
func TestInitSessionFromParent_ClosedParentIsNotDescribed(t *testing.T) {
	parent := &fakeParentWCIClient{}
	_, err := runInitSessionFromParent(t, parent)
	require.NoError(t, err)
	assert.Empty(t, parent.describeCalls)
}

func TestInitSessionFromParent_TransientDescribeErrorIsReturned(t *testing.T) {
	_, err := runInitSessionFromParent(t, &fakeParentWCIClient{existsErr: serviceerror.NewUnavailable("describe unavailable")})
	requireRetryableError(t, err, "describe unavailable")
}

func TestInitSessionFromParent_TransientQueryErrorIsReturned(t *testing.T) {
	_, err := runInitSessionFromParent(t, &fakeParentWCIClient{running: true, describeErr: serviceerror.NewUnavailable("query unavailable")})
	requireRetryableError(t, err, "query unavailable")
}

// clientImpl reports a rejected describe-wci query as Internal. It is not a missing parent,
// so the activity returns it for its retry policy.
func TestInitSessionFromParent_InternalDescribeErrorIsReturned(t *testing.T) {
	_, err := runInitSessionFromParent(t, &fakeParentWCIClient{running: true, describeErr: serviceerror.NewInternal("describe worker controller instance query rejected")})
	requireRetryableError(t, err, "query rejected")
}

// A QueryFailed error other than the deleted marker is not treated as a missing parent.
func TestInitSessionFromParent_OtherQueryFailureIsReturned(t *testing.T) {
	_, err := runInitSessionFromParent(t, &fakeParentWCIClient{running: true, describeErr: serviceerror.NewQueryFailed("handler panicked")})
	requireRetryableError(t, err, "handler panicked")
}

func TestInitSessionFromParent_MissingWCIClientIsNonRetryable(t *testing.T) {
	_, err := runInitSessionFromParent(t, nil)
	requireApplicationErrorType(t, err, "InvalidArgument")
	var appErr *temporal.ApplicationError
	require.ErrorAs(t, err, &appErr)
	assert.True(t, appErr.NonRetryable())
	assert.Contains(t, appErr.Error(), "WCI client is not configured")
}

// requireRetryableError checks err carries msg and is not a non-retryable application error,
// so the activity retry policy retries it.
func requireRetryableError(t *testing.T, err error, msg string) {
	t.Helper()
	require.ErrorContains(t, err, msg)
	var appErr *temporal.ApplicationError
	if errors.As(err, &appErr) {
		assert.False(t, appErr.NonRetryable(), "error must be retryable: %v", err)
	}
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestInitSessionFromParent_InvalidRequestIsNonRetryable(t *testing.T) {
	activities := NewActivities(nil, nil, nil, nil, nil, nil, &fakeParentWCIClient{})
	for _, req := range []*InitSessionFromParentRequest{nil, {}} {
		_, err := activities.InitSessionFromParent(t.Context(), req)
		requireApplicationErrorType(t, err, "InvalidArgument")
	}
}

// A parent group whose provider cannot be instantiated fails the activity (so it is retried)
// rather than being silently dropped.
func TestInitSessionFromParent_ComputeProviderErrorIsReturned(t *testing.T) {
	makeSessionCapableForTest(t, testFailingComputeProviderType)
	_, err := runInitSessionFromParent(t, &fakeParentWCIClient{running: true, desc: &iface.QueryDescribeWorkerControllerInstanceResponse{Spec: newFailingProviderParentSpec()}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "constructor failed")
}

// makeSessionCapableForTest treats the given fake provider types as session-capable for the
// rest of the test. Tests that use it must not run in parallel.
func makeSessionCapableForTest(t *testing.T, providerTypes ...iface.ComputeProviderType) {
	t.Helper()
	orig := supportsSessions
	supportsSessions = func(providerType iface.ComputeProviderType) bool {
		return slices.Contains(providerTypes, providerType) || orig(providerType)
	}
	t.Cleanup(func() { supportsSessions = orig })
}

func newFailingProviderParentSpec() *iface.WorkerControllerInstanceSpec {
	spec := newParentSpec()
	spec.ScalingGroupSpecs["failing"] = iface.ScalingGroupSpec{
		TaskTypes: []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_ACTIVITY},
		Compute:   iface.ComputeProviderSpec{ProviderType: testFailingComputeProviderType},
	}
	return spec
}

// A parent whose only invoke-strategy group uses a provider without session support (Lambda) has
// nothing a session WCI can use.
func TestSessionParentRead_LambdaOnlySpecIsNotSupported(t *testing.T) {
	spec := &iface.WorkerControllerInstanceSpec{ScalingGroupSpecs: map[string]iface.ScalingGroupSpec{
		"lambda": newParentSpec().ScalingGroupSpecs["lambda"],
	}}
	for _, refresh := range []bool{false, true} {
		resp, err := runSessionParentActivity(t, &fakeParentWCIClient{running: true, desc: &iface.QueryDescribeWorkerControllerInstanceResponse{Spec: spec}}, refresh)
		require.NoError(t, err)
		assert.Nil(t, resp.Spec)
		assert.Equal(t, SessionInitReasonNotSupportedBySpec, resp.UnavailableReason)
		assert.Equal(t, []string{"lambda"}, resp.DroppedGroups)
	}
}

// A session-capable provider that is not enabled for the namespace is still dropped.
func TestSessionParentRead_DisabledSessionCapableProviderIsDropped(t *testing.T) {
	enabled := []string{string(iface.ComputeProviderTypeAWSLambda), string(iface.ComputeProviderTypeTestWorkerSet)}
	for _, refresh := range []bool{false, true} {
		resp, err := runSessionParentActivityWithProviders(t, &fakeParentWCIClient{running: true, desc: &iface.QueryDescribeWorkerControllerInstanceResponse{Spec: newParentSpec()}}, refresh, enabled)
		require.NoError(t, err)
		assert.Nil(t, resp.Spec)
		assert.Equal(t, SessionInitReasonNotSupportedBySpec, resp.UnavailableReason)
		assert.Equal(t, []string{"agentcore", "lambda", "not-enabled", "worker-set"}, resp.DroppedGroups)
	}
}

// A provider without session support is dropped before it is instantiated, so a failing
// constructor of such a provider does not fail the activity.
func TestSessionParentRead_NonSessionProviderIsNotInstantiated(t *testing.T) {
	spec := newFailingProviderParentSpec()
	resp, err := runInitSessionFromParent(t, &fakeParentWCIClient{running: true, desc: &iface.QueryDescribeWorkerControllerInstanceResponse{Spec: spec}})
	require.NoError(t, err)
	assert.Equal(t, []string{"agentcore"}, keys(resp.Spec.ScalingGroupSpecs))
	assert.Contains(t, resp.DroppedGroups, "failing")
}
