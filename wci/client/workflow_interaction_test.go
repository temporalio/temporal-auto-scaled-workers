package client

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/server/api/historyservice/v1"
	"go.temporal.io/server/api/historyservicemock/v1"
)

func TestStartWorkflowAndWait(t *testing.T) {
	completed := &historypb.History{Events: []*historypb.HistoryEvent{{
		Attributes: &historypb.HistoryEvent_WorkflowExecutionCompletedEventAttributes{
			WorkflowExecutionCompletedEventAttributes: &historypb.WorkflowExecutionCompletedEventAttributes{},
		},
	}}}

	for _, tc := range []struct {
		name    string
		resp    *historyservice.GetWorkflowExecutionHistoryResponse
		wantErr bool
	}{
		{
			name: "close event in response history",
			resp: &historyservice.GetWorkflowExecutionHistoryResponse{
				Response: &workflowservice.GetWorkflowExecutionHistoryResponse{History: completed},
			},
		},
		{
			name: "close event in top-level history",
			resp: &historyservice.GetWorkflowExecutionHistoryResponse{History: completed},
		},
		{
			name:    "closed without readable events",
			resp:    &historyservice.GetWorkflowExecutionHistoryResponse{},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hc := historyservicemock.NewMockHistoryServiceClient(gomock.NewController(t))
			hc.EXPECT().StartWorkflowExecution(gomock.Any(), gomock.Any()).Return(&historyservice.StartWorkflowExecutionResponse{}, nil)
			hc.EXPECT().GetWorkflowExecutionHistory(gomock.Any(), gomock.Any()).Return(tc.resp, nil).Times(1)

			err := startWorkflowAndWait(t.Context(), hc, newTestNamespace(), "tq", "wf-type", "wf-id", nil, "id", "req", time.Second)
			if !tc.wantErr {
				require.NoError(t, err)
				return
			}
			var internal *serviceerror.Internal
			require.ErrorAs(t, err, &internal)
		})
	}
}
