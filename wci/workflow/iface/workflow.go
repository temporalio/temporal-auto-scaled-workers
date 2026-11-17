// Package iface contains the interface definitions to interact with the WCI workflows
// these are internal to the project. External callers should use the Client
package iface

import (
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/server/common/sdk"
	"go.temporal.io/server/common/searchattribute/sadefs"
)

const (
	// Workflow types
	WorkerControllerInstanceWorkflowType         = "temporal-sys-worker-controller-instance-workflow"
	WorkerControllerInstanceValidateWorkflowType = "temporal-sys-worker-controller-instance-validate-workflow"

	// Namespace division
	WorkerControllerInstanceNamespaceDivision        = "TemporalWorkerControllerInstance"
	WorkerControllerSessionInstanceNamespaceDivision = "TemporalWorkerControllerSessionInstance"

	// Queries
	QueryDescribeWorkerControllerInstance       = "describe-wci"
	QueryDumpWorkerControllerInstanceLocalState = "dump-local-state"

	// Memos
	WorkerControllerInstanceMemoField = "WorkerControllerInstanceMemo"

	// Updates
	UpdateWorkerControllerInstance       = "update-worker-controller-instance"
	DeleteWorkerControllerInstance       = "delete-worker-controller-instance"
	ValidateWorkerControllerInstanceSpec = "validate-spec"

	// Signals
	SignalTaskAdd = "task-add-signal"

	// Errors
	ErrInstanceDeleted    = "worker deployment deleted" // returned in the race condition that the deployment is deleted but the workflow is not yet closed.
	ErrLongHistory        = "errLongHistory"            // update is not accepted until CaN happens. client should retry
	ErrFailedPrecondition = "FailedPrecondition"
	// ErrSessionModeNotSupported is returned when a session WCI runs with a workflow version
	// that predates session mode.
	ErrSessionModeNotSupported = "SessionModeNotSupported"
	// ErrSessionInstanceReadOnly is returned for updates that a session WCI does not accept
	// because its config comes from the parent version WCI.
	ErrSessionInstanceReadOnly = "SessionInstanceReadOnly"

	// ValidationResult values
	ValidationResultSuccess ValidationResult = "success"
	ValidationResultFailed  ValidationResult = "failed"

	// ConfigFindingSeverity values
	ConfigFindingSeverityWarning ConfigFindingSeverity = "warning"
	ConfigFindingSeverityError   ConfigFindingSeverity = "error"

	// ConfigFindingType values
	ConfigFindingTypeUncoveredRegion       ConfigFindingType = "uncovered_region"
	ConfigFindingTypeUnmatchedScalingGroup ConfigFindingType = "unmatched_scaling_group"
	ConfigFindingTypeUnscopedScalingGroup  ConfigFindingType = "unscoped_scaling_group"
	ConfigFindingTypeProviderNotSupported  ConfigFindingType = "provider_not_supported"
	ConfigFindingTypeProviderUnreachable   ConfigFindingType = "provider_unreachable"
)

var WorkerControllerInstanceVisibilityBaseListQuery = fmt.Sprintf(
	"%s = '%s' AND %s = '%s' AND %s = '%s'",
	sadefs.WorkflowType,
	WorkerControllerInstanceWorkflowType,
	sadefs.TemporalNamespaceDivision,
	WorkerControllerInstanceNamespaceDivision,
	sadefs.ExecutionStatus,
	enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING.String(),
)

type (
	QueueTypeScalingMetrics struct {
		LastBacklogCount   int64         `json:"last_backlog_count"`
		LastArrivalRate    float32       `json:"last_arrival_rate"`
		LastProcessingRate float32       `json:"last_processing_rate"`
		LastBacklogAge     time.Duration `json:"last_backlog_age"`
	}

	ValidateWorkerControllerInstanceSpecWorkflowArgs struct {
		UpsertScalingGroups map[string]ScalingGroupSpecUpdate `json:"upsert_scaling_groups"`
	}

	WorkerControllerInstanceWorkflowArgs struct {
		NamespaceName  string                              `json:"namespace_name,omitempty"`
		NamespaceId    string                              `json:"namespace_id,omitempty"`
		DeploymentName string                              `json:"deployment_name,omitempty"`
		BuildId        string                              `json:"build_id,omitempty"`
		State          *WorkerControllerInstanceLocalState `json:"state"`

		// Session is set only for session WCIs. A nil value means this is a version WCI.
		// It is carried through continue-as-new together with State.
		Session *WorkerControllerInstanceSessionArgs `json:"session,omitempty"`
	}

	// WorkerControllerInstanceSessionArgs identifies the session a session WCI scales. The
	// worker deployment version (parent version WCI) it takes its compute config from is
	// WorkerControllerInstanceWorkflowArgs.DeploymentName / BuildId.
	WorkerControllerInstanceSessionArgs struct {
		// SessionID is the AgentCore runtime session ID.
		SessionID string `json:"session_id,omitempty"`
		// SessionQueue is the session sticky task queue name.
		SessionQueue string `json:"session_queue,omitempty"`
		// SessionNormalQueue is the normal task queue name the session sticky queue belongs to.
		// Describing the sticky queue needs it. Optional: empty when sent by an older hook.
		SessionNormalQueue string `json:"session_normal_queue,omitempty"`
	}

	WorkerControllerInstanceLocalState struct {
		Spec *WorkerControllerInstanceSpec `json:"spec,omitempty"`

		// ScalingStatus contains the state information keyd by the ScalingGroups key
		ScalingStatus map[string]ScalingAlgorithmStatus `json:"scaling_state"`

		PendingTaskAddSignals []*SignalTaskAddRequest `json:"pending_task_add_signals,omitempty"`

		// NextPollTime is the persisted deadline for the next metrics poll; carried across
		// continue-as-new so the poll cadence survives CaN.
		NextPollTime *timestamppb.Timestamp `json:"next_poll_time,omitempty"`

		ConflictToken        []byte                 `json:"conflict_token,omitempty"`
		CreateTime           *timestamppb.Timestamp `json:"create_time,omitempty"`
		LastModifierIdentity string                 `json:"last_modifier_identity,omitempty"`

		// ValidationStatus holds the result of the last validation.
		ValidationStatus *ValidationStatus `json:"validation_state,omitempty"`

		// LastNoSyncSignalTime is when the session WCI last processed a no-sync task-add
		// signal (or started). The session WCI completes once it has been idle for the
		// configured idle timeout; carried across continue-as-new. Only used by session WCIs.
		LastNoSyncSignalTime *timestamppb.Timestamp `json:"last_no_sync_signal_time,omitempty"`
	}

	QueryDescribeWorkerControllerInstanceResponse struct {
		DeploymentName    string                 `json:"deployment_name,omitempty"`
		DeploymentBuildID string                 `json:"deployment_build_id,omitempty"`
		CreateTime        *timestamppb.Timestamp `json:"create_time,omitempty"`

		Spec *WorkerControllerInstanceSpec `json:"spec,omitempty"`

		ConflictToken        []byte `json:"conflict_token,omitempty"`
		LastModifierIdentity string `json:"last_modifier_identity,omitempty"`

		ValidationStatus *ValidationStatus `json:"validation_state,omitempty"`
	}

	UpdateWorkerControllerInstanceRequest struct {
		Identity      string `json:"identity,omitempty"`
		ConflictToken []byte `json:"conflict_token,omitempty"`

		UpsertScalingGroups map[string]ScalingGroupSpecUpdate `json:"upsert_scaling_groups"`
		RemoveScalingGroups []string                          `json:"remove_scaling_groups"`
	}

	UpdateWorkerControllerInstanceResponse struct {
		Spec *WorkerControllerInstanceSpec `json:"spec,omitempty"`
	}

	DeleteWorkerControllerInstanceRequest struct {
		Identity string `json:"identity,omitempty"`
	}
	DeleteWorkerControllerInstanceResponse struct{}

	ValidateSpecRequest struct {
		Identity string `json:"identity,omitempty"`

		UpsertScalingGroups map[string]ScalingGroupSpecUpdate `json:"upsert_scaling_groups"`
		RemoveScalingGroups []string                          `json:"remove_scaling_groups"`
	}

	ValidateSpecResponse struct{}

	ValidationResult string

	ConfigFindingSeverity string

	ConfigFindingType string

	ConfigFinding struct {
		Severity ConfigFindingSeverity `json:"severity"`
		Type     ConfigFindingType     `json:"type"`
		// Message is a human-readable description of the finding.
		Message string `json:"message"`
		// ScalingGroup and RegionId are empty when the finding is not about a particular one.
		ScalingGroup   string    `json:"scaling_group,omitempty"`
		RegionId       string    `json:"region_id,omitempty"`
		ValidationTime time.Time `json:"validation_time"`
	}

	ValidationStatus struct {
		// LastValidationTime is the time of the last validation attempt.
		LastValidationTime time.Time `json:"last_validation_time"`
		// Status is the outcome of the last validation attempt.
		Status ValidationResult `json:"status"`
		// ErrMessage is a description of any encountered validation errors. It should be empty if validation succeeded.
		ErrMessage string `json:"err_message,omitempty"`
		// Findings are the concerns found by the last validation. Empty if it found none.
		Findings []ConfigFinding `json:"findings,omitempty"`
	}

	SignalTaskAddRequest struct {
		TaskQueueName string                `json:"task_queue_name"`
		TaskQueueType enumspb.TaskQueueType `json:"task_queue_type"`

		IsSyncMatch                 bool `json:"is_sync_match"`
		SyncMatchSignalsSinceLast   int  `json:"sync_match_signals_batched,omitempty"`
		NoSyncMatchSignalsSinceLast int  `json:"no_sync_match_signals_batched,omitempty"`

		// LoadedSingleSessionQueues is matching's estimate of loaded single-session sticky partitions in the
		// namespace, as observed on the task add that sent this signal. Not used by the workflow yet.
		LoadedSingleSessionQueues int64 `json:"loaded_single_session_queues,omitempty"`
	}

	WorkerControllerInstanceMemo struct {
		DeploymentName string                 `json:"deployment_name,omitempty"`
		BuildId        string                 `json:"build_id,omitempty"`
		CreateTime     *timestamppb.Timestamp `json:"create_time,omitempty"`
		// SessionID is only set for session WCIs.
		SessionID string `json:"session_id,omitempty"`
	}
)

func NewValidationStatusSuccess(t time.Time, findings []ConfigFinding) *ValidationStatus {
	return &ValidationStatus{
		LastValidationTime: t,
		Status:             ValidationResultSuccess,
		Findings:           findings,
	}
}

func NewValidationStatusFailed(t time.Time, msg string, findings ...ConfigFinding) *ValidationStatus {
	return &ValidationStatus{
		LastValidationTime: t,
		Status:             ValidationResultFailed,
		ErrMessage:         msg,
		Findings:           findings,
	}
}

func (a *WorkerControllerInstanceWorkflowArgs) IsSession() bool {
	return a != nil && a.Session != nil
}

func (s *WorkerControllerInstanceSessionArgs) Validate() error {
	if s == nil {
		return errors.New("session args are required")
	}
	var errs []error
	if s.SessionID == "" {
		errs = append(errs, errors.New("session ID is required"))
	}
	if s.SessionQueue == "" {
		errs = append(errs, errors.New("session queue is required"))
	}
	return errors.Join(errs...)
}

func DecodeWorkerControllerInstanceMemo(memo *commonpb.Memo) (*WorkerControllerInstanceMemo, error) {
	if memo == nil || memo.Fields == nil {
		return nil, errors.New("decoding WorkerControllerInstanceMemo failed: Memo or it's fields are nil")
	}

	var workerControllerInstanceWorkflowMemo WorkerControllerInstanceMemo
	err := sdk.PreferProtoDataConverter.FromPayload(memo.Fields[WorkerControllerInstanceMemoField], &workerControllerInstanceWorkflowMemo)
	if err != nil {
		return nil, err
	}
	return &workerControllerInstanceWorkflowMemo, nil
}
