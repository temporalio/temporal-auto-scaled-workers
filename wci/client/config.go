package client

import (
	"time"

	"go.temporal.io/server/common/dynamicconfig"
)

type (
	AWSIAMRoleRequest struct {
		RoleARN         string
		RoleSessionName string
		ExternalID      *string
	}

	GCPIAMServiceAccountRequest struct {
		ServiceAccountEmail string
	}

	StaticConfig struct {
		RegionID string
	}
)

// Defaults for the Modal settings, also used when a setting is 0 or less.
const (
	// ModalCredentialReloadLimitDefault is the default for WorkerControllerModalCredentialReloadLimit.
	ModalCredentialReloadLimitDefault = 2
	// ModalCredentialReloadCooldownDefault is the default for WorkerControllerModalCredentialReloadCooldownSeconds.
	ModalCredentialReloadCooldownDefault = 15 * time.Minute
	// ModalCredentialMaxAgeDefault is the default for WorkerControllerModalCredentialMaxAgeSeconds.
	ModalCredentialMaxAgeDefault = time.Hour
	// ModalClientIdleTimeoutDefault is the default for WorkerControllerModalClientIdleTimeoutSeconds.
	ModalClientIdleTimeoutDefault = 30 * time.Minute
)

// Namespace-scoped settings.
var (
	WorkerControllerEnabled = dynamicconfig.NewNamespaceBoolSetting(
		"workercontroller.enabled",
		false,
		`WorkerControllerEnabled is a "feature enable" flag. When enabled it allows clients to configure compute providers.`,
	)
	WorkerControllerMaxInstances = dynamicconfig.NewNamespaceIntSetting(
		"workercontroller.maxInstances",
		100,
		`WorkerControllerMaxInstances represents the maximum number of worker controller instances that can be registered in a single namespace`,
	)
	WorkerControllerInstanceWorkflowVersion = dynamicconfig.NewNamespaceIntSetting(
		"workercontroller.instanceWorkflowVersion",
		4,
		`WorkerControllerInstanceWorkflowVersion controls what version of the logic should the manager workflows use.`,
	)
	WorkerControllerValidateWorkflowVersion = dynamicconfig.NewNamespaceIntSetting(
		"workercontroller.validateWorkflowVersion",
		1,
		`WorkerControllerValidateWorkflowVersion controls what version of the logic should the validate workflows use.`,
	)
	WorkerControllerMinSignalIntervalNoSyncMatchMilliseconds = dynamicconfig.NewNamespaceIntSetting(
		"workercontroller.hook.min_signal_interval_no_sync_match",
		500,
		`WorkerControllerMinSignalIntervalNoSyncMatchMilliseconds controls the batching interval of no-sync matches grouped by WCI in milliseconds (per namespace). Each batch triggers a signal. `,
	)
	WorkerControllerMinSignalIntervalSyncMatchMilliseconds = dynamicconfig.NewNamespaceIntSetting(
		"workercontroller.hook.min_signal_interval_sync_match",
		60_000, // 1 minute
		`WorkerControllerMinSignalIntervalSyncMatchMilliseconds controls the batching interval of sync matches grouped by WCI in milliseconds (per namespace). Each batch triggers a signal.`,
	)
	WorkerControllerEnabledComputeProviders = dynamicconfig.NewNamespaceTypedSetting(
		"workercontroller.compute_providers.enabled",
		[]string(nil),
		`WorkerControllerEnabledComputeProviders defines the list of compute providers enabled for use. Namespace-scoped: a namespace-level value overrides the cell-wide (global) value, and namespaces without an entry inherit the cell value.`,
	)
	WorkerControllerSessionEnabled = dynamicconfig.NewNamespaceBoolSetting(
		"workercontroller.session.enabled",
		false,
		`WorkerControllerSessionEnabled lets the matching task hook start session WCIs. When enabled, sticky partitions get a hook and sticky tasks with single-session options signal-with-start their session WCI. Checked on every task add; workercontroller.enabled must also be on.`,
	)
)

// Global settings.
var (
	WorkerControllerAWSIntermediaryRoles = dynamicconfig.NewGlobalTypedSetting(
		"workercontroller.compute_providers.aws.intermediary_roles",
		[][]AWSIAMRoleRequest(nil),
		`WorkerControllerAWSIntermediaryRoles defines the role chain to assume before assuming the per-provider role.`,
	)
	WorkerControllerGCPIntermediaryServiceAccounts = dynamicconfig.NewGlobalTypedSetting(
		"workercontroller.compute_providers.gcp.intermediary_service_accounts",
		[][]GCPIAMServiceAccountRequest(nil),
		`WorkerControllerGCPIntermediaryServiceAccounts defines the service account chaining to assume before assuming the per-provider role.`,
	)
	WorkerControllerGCPFirstDelegateAsBase = dynamicconfig.NewGlobalBoolSetting(
		"workercontroller.compute_providers.gcp.first_delegate_as_base",
		false,
		`WorkerControllerGCPFirstDelegateAsBase controls how the first entry of the resolved GCP impersonation chain is treated. `+
			`When true, the first delegate is the identity the pod's ambient Workload Identity can *directly* impersonate `+
			`(roles/iam.workloadIdentityUser -> getAccessToken): it is used as the base credential of the chain, and the remaining `+
			`delegates are passed as token-creator delegates to the target. When false, the entire chain is passed as token-creator `+
			`delegates starting from the ambient ADC (default), which requires the ambient identity to hold implicitDelegation on the first delegate.`,
	)
	WorkerControllerEnabledScalingAlgorithms = dynamicconfig.NewGlobalTypedSetting(
		"workercontroller.scaling_algorithms.enabled",
		[]string(nil),
		`WorkerControllerEnabledScalingAlgorithm defines the list of scaling algorithms enabled for use.`,
	)
	WorkerControllerAWSRequireRoleAndExternalID = dynamicconfig.NewGlobalBoolSetting(
		"workercontroller.compute_providers.aws.require_role_and_external_id",
		true,
		`WorkerControllerAWSRequireRoleAndExternalID controls whether AWS compute providers require a role ARN and external ID. Defaults to true. Set to false to allow configurations without these fields and accepting the associated security risks.`,
	)
	WorkerControllerModalCredentialReloadLimit = dynamicconfig.NewGlobalIntSetting(
		"workercontroller.compute_providers.modal.credential_reload_limit",
		ModalCredentialReloadLimitDefault,
		`WorkerControllerModalCredentialReloadLimit is how many times WCI re-reads a grant Modal rejected before pausing for the cooldown. Values of 0 or less use the default.`,
	)
	WorkerControllerModalCredentialReloadCooldownSeconds = dynamicconfig.NewGlobalIntSetting(
		"workercontroller.compute_providers.modal.credential_reload_cooldown_s",
		int(ModalCredentialReloadCooldownDefault/time.Second),
		`WorkerControllerModalCredentialReloadCooldownSeconds is how long WCI stops re-reading a grant after reaching the reload limit. Values of 0 or less use the default.`,
	)
	WorkerControllerModalCredentialMaxAgeSeconds = dynamicconfig.NewGlobalIntSetting(
		"workercontroller.compute_providers.modal.credential_max_age_s",
		int(ModalCredentialMaxAgeDefault/time.Second),
		`WorkerControllerModalCredentialMaxAgeSeconds is how long WCI uses cached credentials before checking for a newer grant. Values of 0 or less use the default.`,
	)
	WorkerControllerModalClientIdleTimeoutSeconds = dynamicconfig.NewGlobalIntSetting(
		"workercontroller.compute_providers.modal.client_idle_timeout_s",
		int(ModalClientIdleTimeoutDefault/time.Second),
		`WorkerControllerModalClientIdleTimeoutSeconds is how long WCI keeps an unused Modal connection open. Values of 0 or less use the default.`,
	)
	WorkerControllerCHASMCreationEnabled = dynamicconfig.NewNamespaceBoolSetting(
		"workercontroller.chasm.creation_enabled",
		false,
		`WorkerControllerCHASMCreationEnabled creates new WCIs as CHASM executions.`,
	)
	WorkerControllerCHASMCreationRolloutPercent = dynamicconfig.NewNamespaceIntSetting(
		"workercontroller.chasm.creation_rollout_percent",
		0,
		`WorkerControllerCHASMCreationRolloutPercent limits CHASM creation to this percent of deployment versions.`,
	)
	WorkerControllerCHASMRoutingEnabled = dynamicconfig.NewNamespaceBoolSetting(
		"workercontroller.chasm.routing_enabled",
		false,
		`WorkerControllerCHASMRoutingEnabled makes clients try the CHASM backend first, falling back to the workflow. Creation and migration also require it. Migrate WCIs back to the workflow before turning it off, or CHASM WCIs become unreachable.`,
	)
	WorkerControllerCHASMMigrationEnabled = dynamicconfig.NewNamespaceBoolSetting(
		"workercontroller.chasm.migration_enabled",
		false,
		`WorkerControllerCHASMMigrationEnabled migrates running workflow-backed WCIs to CHASM.`,
	)
	WorkerControllerCHASMMigrationManualOnly = dynamicconfig.NewNamespaceBoolSetting(
		"workercontroller.chasm.migration_manual_only",
		false,
		`WorkerControllerCHASMMigrationManualOnly turns automatic workflow → CHASM migration off whatever migration_enabled and migration_rollout_percent say; operator-requested migrations (tdbg worker-controller migrate-to-chasm) still run.`,
	)
	WorkerControllerCHASMMigrationPendingTTL = dynamicconfig.NewGlobalDurationSetting(
		"workercontroller.chasm.migration_pending_ttl",
		10*time.Minute,
		`WorkerControllerCHASMMigrationPendingTTL is how long a migration target waits, inert, for the source to activate it before aborting itself. It must exceed the source's activation retries.`,
	)
	WorkerControllerCHASMMigrationRolloutPercent = dynamicconfig.NewNamespaceIntSetting(
		"workercontroller.chasm.migration_rollout_percent",
		0,
		`WorkerControllerCHASMMigrationRolloutPercent limits migration to this percent of deployment versions.`,
	)
	WorkerControllerPeriodicValidationIntervalSeconds = dynamicconfig.NewGlobalIntSetting(
		"workercontroller.periodic_validation_interval_s",
		int((6 * time.Hour).Seconds()), // 21600
		`WorkerControllerPeriodicValidationIntervalSeconds controls the interval between periodic spec validation checks in seconds.`,
	)
)
