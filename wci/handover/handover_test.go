package handover

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// An error is never a rejection: only a definite false is.
func TestOf(t *testing.T) {
	require.Equal(t, Accepted, Of(true, nil))
	require.Equal(t, Rejected, Of(false, nil))
	require.Equal(t, Unclear, Of(false, errors.New("timed out")))
	require.Equal(t, Unclear, Of(true, errors.New("timed out")), "an error wins over a stale ok")
}
