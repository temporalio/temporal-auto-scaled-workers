package wci

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"

	"go.temporal.io/auto-scaled-workers/wci/client"
	"go.temporal.io/auto-scaled-workers/wci/workflow/compute_provider/modal"
	"go.temporal.io/server/chasm"
	serverclient "go.temporal.io/server/client"
	"go.temporal.io/server/common/cluster"
	"go.temporal.io/server/common/config"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/membership/ringpop"
	"go.temporal.io/server/common/metrics"
	"go.temporal.io/server/common/persistence"
	"go.temporal.io/server/common/persistence/visibility"
	"go.temporal.io/server/common/primitives"
	"go.temporal.io/server/common/resolver"
	"go.temporal.io/server/common/rpc/auth"
	"go.temporal.io/server/common/rpc/encryption"
	"go.temporal.io/server/common/searchattribute"
	"go.temporal.io/server/common/testing/testhooks"
	"go.temporal.io/server/temporal"
)

// moduleGraph is the dependency graph a hosting binary builds around Module; fx.ValidateApp checks it without
// running constructors, so nil stubs are fine.
func moduleGraph(opts ...fx.Option) []fx.Option {
	logger := log.NewNoopLogger()
	cfg := &config.Config{ClusterMetadata: &cluster.Config{}}
	return append([]fx.Option{
		fx.Supply(cfg, &cfg.Global.PProf, &cfg.Persistence, cfg.ClusterMetadata),
		config.Module,
		temporal.FxLogAdapter,
		ringpop.MembershipModule,
		fx.Provide(
			func() primitives.ServiceName { return ServiceName },
			func() log.Logger { return logger },
			func() log.SnTaggedLogger { return logger },
			func() metrics.Handler { return metrics.NoopMetricsHandler },
			func() resolver.ServiceResolver { return resolver.NewNoopResolver() },
			func() persistence.MetadataStore { return nil },
			func() persistence.ClusterMetadataStore { return nil },
			func() dynamicconfig.Client { return dynamicconfig.NewNoopClient() },
			func() encryption.TLSConfigProvider { return nil },
			// Supplied by the hosting binary for the WCI client's History client and
			// visibility manager (see wciClientModule).
			func() serverclient.FactoryProvider { return nil },
			func() auth.TokenProvider { return nil },
			testhooks.NewTestHooks,
			func() visibility.VisibilityStoreFactory { return nil },
			func() *chasm.Registry { return nil },
			func() searchattribute.Mapper { return nil },
		),
		Module,
	}, opts...)
}

func TestModuleWithoutStaticConfig(t *testing.T) {
	require.NoError(t, fx.ValidateApp(moduleGraph()...))
}

func TestModuleWithStaticConfig(t *testing.T) {
	require.NoError(t, fx.ValidateApp(moduleGraph(fx.Supply(&client.StaticConfig{RegionID: "aws-us-east-1"}))...))
}

func TestModuleProvidesWCIClientToTheWCIComponent(t *testing.T) {
	require.NoError(t, fx.ValidateApp(moduleGraph(fx.Invoke(func(deps staticConfigDeps) {}))...))

	var deps staticConfigDeps
	err := fx.ValidateApp(fx.Populate(&deps))
	require.ErrorContains(t, err, "missing type: client.Client")
}

func TestStaticConfigDepsResolvesOptionalStaticConfig(t *testing.T) {
	var supplied, absent staticConfigDeps
	wciClient := fx.Provide(func() client.Client { return fakeWCIClient{} })
	fxtest.New(t, wciClient, fx.Supply(&client.StaticConfig{RegionID: "aws-us-east-1"}), fx.Populate(&supplied)).RequireStart().RequireStop()
	fxtest.New(t, wciClient, fx.Populate(&absent)).RequireStart().RequireStop()

	assert.Equal(t, &client.StaticConfig{RegionID: "aws-us-east-1"}, supplied.StaticConfig)
	assert.Nil(t, absent.StaticConfig)
}

type namespaceSecretSource struct{}

func (namespaceSecretSource) Credentials(context.Context, string, string) (*modal.Credentials, error) {
	return nil, modal.ErrCredentialsNotFound
}

func TestModuleInstallsTheModalSecretSource(t *testing.T) {
	type testCase struct {
		name     string
		opts     []fx.Option
		expected modal.SecretSource
	}

	tests := []testCase{
		{name: "sdk_default_without_a_host_source", expected: modal.SDKDefaultSecretSource{}},
		{
			name: "host_source_replaces_the_default",
			opts: []fx.Option{fx.Decorate(func(modal.SecretSource) modal.SecretSource {
				return namespaceSecretSource{}
			})},
			expected: namespaceSecretSource{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Cleanup(func() { modal.SetSecretSource(modal.SDKDefaultSecretSource{}) })

			var installed modal.SecretSource
			fxtest.New(t, append(tt.opts, modalSecretSourceModule, fx.Populate(&installed))...).RequireStart().RequireStop()

			assert.Equal(t, tt.expected, installed)
		})
	}
}

type fakeWCIClient struct{ client.Client }
