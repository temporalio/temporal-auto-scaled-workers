package client

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/server/service/history/consts"
)

func TestIsRetryableQueryError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"consistent query buffer full", consts.ErrConsistentQueryBufferExceeded, true},
		{"wrapped busy workflow", fmt.Errorf("query: %w", &serviceerror.ResourceExhausted{
			Cause: enumspb.RESOURCE_EXHAUSTED_CAUSE_BUSY_WORKFLOW,
		}), true},
		{"other resource exhausted", &serviceerror.ResourceExhausted{
			Cause: enumspb.RESOURCE_EXHAUSTED_CAUSE_RPS_LIMIT,
		}, false},
		{"unavailable", serviceerror.NewUnavailable("down"), true},
		{"internal", serviceerror.NewInternal("boom"), false},
		{"not found", serviceerror.NewNotFound("gone"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, isRetryableQueryError(tt.err))
		})
	}
}
