package iface

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSessionArgsNormalQueueJSONRoundTrip(t *testing.T) {
	args := WorkerControllerInstanceWorkflowArgs{
		DeploymentName: "dep",
		BuildId:        "build-1",
		Session: &WorkerControllerInstanceSessionArgs{
			SessionID:          "session-1",
			SessionQueue:       "sticky-q",
			SessionNormalQueue: "normal-q",
		},
	}
	data, err := json.Marshal(args)
	require.NoError(t, err)
	require.Contains(t, string(data), `"session_normal_queue":"normal-q"`)

	var decoded WorkerControllerInstanceWorkflowArgs
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Equal(t, args, decoded)
	require.NoError(t, decoded.Session.Validate())
}

// Args from a hook that predates SessionNormalQueue still decode and validate.
func TestSessionArgsWithoutNormalQueue(t *testing.T) {
	session := &WorkerControllerInstanceSessionArgs{SessionID: "session-1", SessionQueue: "sticky-q"}
	data, err := json.Marshal(session)
	require.NoError(t, err)
	require.NotContains(t, string(data), "session_normal_queue")
	require.NoError(t, session.Validate())

	var decoded WorkerControllerInstanceSessionArgs
	require.NoError(t, json.Unmarshal([]byte(`{"session_id":"session-1","session_queue":"sticky-q"}`), &decoded))
	require.Empty(t, decoded.SessionNormalQueue)
	require.NoError(t, decoded.Validate())
}
