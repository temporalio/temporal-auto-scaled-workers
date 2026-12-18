//go:build test_dep

package integration

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"go.temporal.io/server/tests/testutils"
)

// TestMain points testcore at a writable TEMPORAL_ROOT when none is set.
//
// testcore resolves both the SQL schema (<root>/schema/...) and its on-demand
// log output dir (<root>/.testoutput, created when a cluster starts) from
// testutils.GetRepoRootDirectory(). Without TEMPORAL_ROOT that is the server
// module's directory in GOMODCACHE, which is read-only, so cluster startup
// fails with "mkdir .../.testoutput: permission denied". This repo doesn't
// vendor the server's schema, so TEMPORAL_ROOT can't be this checkout either.
// Instead, use a temp dir whose schema/ symlinks to the server module's schema.
func TestMain(m *testing.M) {
	os.Exit(runWithTemporalRoot(m))
}

func runWithTemporalRoot(m *testing.M) int {
	if os.Getenv("TEMPORAL_ROOT") != "" {
		return m.Run()
	}

	root, err := os.MkdirTemp("", "asw-temporal-root-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create TEMPORAL_ROOT: %v\n", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(root) }()

	serverSchema := filepath.Join(testutils.GetRepoRootDirectory(), "schema")
	if err := os.Symlink(serverSchema, filepath.Join(root, "schema")); err != nil {
		fmt.Fprintf(os.Stderr, "link server schema into TEMPORAL_ROOT: %v\n", err)
		return 1
	}
	if err := os.Setenv("TEMPORAL_ROOT", root); err != nil {
		fmt.Fprintf(os.Stderr, "set TEMPORAL_ROOT: %v\n", err)
		return 1
	}

	return m.Run()
}
