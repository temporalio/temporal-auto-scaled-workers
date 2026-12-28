// Package wci contains the implementation for the worker controller instances
package wci

import (
	"go.uber.org/fx"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"

	"go.temporal.io/auto-scaled-workers/wci/client"
	"go.temporal.io/auto-scaled-workers/wci/computeservice"
	"go.temporal.io/auto-scaled-workers/wci/workercomponent"
	instancewf "go.temporal.io/auto-scaled-workers/wci/workflow"
	computeprovider "go.temporal.io/auto-scaled-workers/wci/workflow/compute_provider"
	"go.temporal.io/auto-scaled-workers/wci/workflow/compute_provider/modal"
	"go.temporal.io/server/common"
	"go.temporal.io/server/common/cluster"
	"go.temporal.io/server/common/config"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/membership"
	"go.temporal.io/server/common/metrics"
	"go.temporal.io/server/common/namespace"
	"go.temporal.io/server/common/namespace/nsregistry"
	"go.temporal.io/server/common/persistence"
	persistenceClient "go.temporal.io/server/common/persistence/client"
	"go.temporal.io/server/common/persistence/serialization"
	"go.temporal.io/server/common/pprof"
	"go.temporal.io/server/common/resource"
	"go.temporal.io/server/common/rpc/auth"
	"go.temporal.io/server/common/sdk"
	"go.temporal.io/server/service/worker"
	workercommon "go.temporal.io/server/service/worker/common"
	"go.temporal.io/server/temporal"
)

var Module = fx.Options(
	serialization.Module,
	temporal.ServiceTracingModule,
	dynamicconfig.Module,
	pprof.Module,
	resource.DefaultOptions,
	fx.Provide(resource.HostNameProvider),
	fx.Provide(ThrottledLoggerRpsFnProvider),
	membership.GRPCResolverModule,

	fx.Provide(persistenceClient.ClusterNameProvider),
	fx.Provide(persistenceClient.HealthSignalAggregatorProvider),
	fx.Provide(persistenceClient.EnableDataLossMetricsProvider),
	fx.Provide(newMetadataManager, newClusterMetadataManager),

	fx.Provide(resource.ClientFactoryProvider),
	fx.Provide(namespace.NewDefaultReplicationResolverFactory),
	fx.Provide(resource.NamespaceRegistryProvider),
	fx.Provide(func() namespace.NamespaceStateChangedFn { return nsregistry.DefaultNamespaceStateChanged }),
	nsregistry.RegistryLifetimeHooksModule,
	cluster.MetadataLifetimeHooksModule,

	fx.Provide(ConfigProvider),
	fx.Provide(WorkerConfigProvider),
	fx.Provide(ServiceResolverProvider),
	// WCI makes no remote-cluster dials; nil is valid.
	fx.Provide(func() auth.TokenProvider { return nil }),
	fx.Provide(GrpcServerProvider),
	fx.Provide(resource.GrpcListenerProvider),
	fx.Provide(health.NewServer),
	fx.Provide(computeservice.NewServer),
	fx.Provide(NewService),
	fx.Provide(PerNamespaceWorkerManagerProvider),
	fx.Provide(func() computeprovider.GCPImpersonationChainProvider {
		return computeprovider.NoopGCPImpersonationChainProvider{}
	}),
	// Install the (possibly fx.Decorate-replaced) chain provider into the
	// compute_provider package singleton, where the GCP Cloud Run provider
	// reads it. fx resolves the decorated value before this Invoke fires.
	fx.Invoke(func(p computeprovider.GCPImpersonationChainProvider) {
		computeprovider.SetGCPImpersonationChainProvider(p)
	}),
	modalSecretSourceModule,
	fx.Invoke(ServiceLifetimeHooks),
)

// modalSecretSourceModule installs the Modal SDK default, which a host replaces with fx.Decorate to
// supply credentials per namespace and workspace.
var modalSecretSourceModule = fx.Options(
	fx.Provide(func() modal.SecretSource { return modal.SDKDefaultSecretSource{} }),
	fx.Invoke(modal.SetSecretSource),
)

func ServiceResolverProvider(
	membershipMonitor membership.Monitor,
) (membership.ServiceResolver, error) {
	return membershipMonitor.GetResolver(ServiceName)
}

func ConfigProvider(
	dc *dynamicconfig.Collection,
	persistenceConfig *config.Persistence,
) *Config {
	return NewConfig(
		dc,
		persistenceConfig,
	)
}

func WorkerConfigProvider(config *Config) *worker.Config {
	return &config.Config
}

func newMetadataManager(
	store persistence.MetadataStore,
	serializer serialization.Serializer,
	logger log.Logger,
	clusterName persistenceClient.ClusterName,
	metricsHandler metrics.Handler,
	healthSignals persistence.HealthSignalAggregator,
	enableDataLossMetrics persistenceClient.EnableDataLossMetrics,
) (persistence.MetadataManager, error) {
	result := persistence.NewMetadataManagerImpl(store, serializer, logger, string(clusterName))
	// if f.systemRateLimiter != nil && f.namespaceRateLimiter != nil {
	// 	result = persistence.NewMetadataPersistenceRateLimitedClient(result, f.systemRateLimiter, f.namespaceRateLimiter, f.shardRateLimiter, f.logger)
	// }
	if metricsHandler != nil && healthSignals != nil {
		result = persistence.NewMetadataPersistenceMetricsClient(result, metricsHandler, healthSignals, logger, dynamicconfig.BoolPropertyFn(enableDataLossMetrics))
	}
	result = persistence.NewMetadataPersistenceRetryableClient(result, common.CreatePersistenceClientRetryPolicy(), persistenceClient.IsPersistenceTransientError)
	return result, nil
}

func newClusterMetadataManager(
	store persistence.ClusterMetadataStore,
	serializer serialization.Serializer,
	logger log.Logger,
	clusterName persistenceClient.ClusterName,
	metricsHandler metrics.Handler,
	healthSignals persistence.HealthSignalAggregator,
	enableDataLossMetrics persistenceClient.EnableDataLossMetrics,
) (persistence.ClusterMetadataManager, error) {
	result := persistence.NewClusterMetadataManagerImpl(store, serializer, string(clusterName), logger)
	// if f.systemRateLimiter != nil && f.namespaceRateLimiter != nil {
	// 	result = persistence.NewClusterMetadataPersistenceRateLimitedClient(result, f.systemRateLimiter, f.namespaceRateLimiter, f.shardRateLimiter, f.logger)
	// }
	if metricsHandler != nil && healthSignals != nil {
		result = persistence.NewClusterMetadataPersistenceMetricsClient(result, metricsHandler, healthSignals, logger, dynamicconfig.BoolPropertyFn(enableDataLossMetrics))
	}
	result = persistence.NewClusterMetadataPersistenceRetryableClient(result, common.CreatePersistenceClientRetryPolicy(), persistenceClient.IsPersistenceTransientError)
	return result, nil
}

func ThrottledLoggerRpsFnProvider(serviceConfig *worker.Config) resource.ThrottledLoggerRpsFn {
	return func() float64 { return float64(serviceConfig.ThrottledLogRPS()) }
}

type staticConfigDeps struct {
	fx.In
	StaticConfig *client.StaticConfig `optional:"true"`
}

type migrationClientIn struct {
	fx.In

	MigrationClient instancewf.MigrationClient `optional:"true"`
}

func PerNamespaceWorkerManagerProvider(
	logger log.Logger,
	sdkClientFactory sdk.ClientFactory,
	namespaceRegistry namespace.Registry,
	hostName resource.HostName,
	config *worker.Config,
	clusterMetadata cluster.Metadata,
	dynamicConfig *dynamicconfig.Collection,
	staticConfig staticConfigDeps,
	migration migrationClientIn,
) *worker.PerNamespaceWorkerManager {
	components := []workercommon.PerNSWorkerComponent{
		workercomponent.NewWCIPerNSWorkerComponent(dynamicConfig, sdkClientFactory, staticConfig.StaticConfig, clusterMetadata, namespaceRegistry, migration.MigrationClient),
	}

	return worker.NewPerNamespaceWorkerManager(
		logger,
		sdkClientFactory,
		namespaceRegistry,
		hostName,
		config,
		clusterMetadata,
		components,
		client.WorkerControllerPerNSWorkerTaskQueue,
	)
}

// Internode mTLS.
func GrpcServerProvider(rpcFactory common.RPCFactory) (*grpc.Server, error) {
	opts, err := rpcFactory.GetInternodeGRPCServerOptions()
	if err != nil {
		return nil, err
	}
	return grpc.NewServer(opts...), nil
}

func ServiceLifetimeHooks(lc fx.Lifecycle, svc *Service) {
	lc.Append(fx.StartStopHook(svc.Start, svc.Stop))
}
