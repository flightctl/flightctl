package auxiliary

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestPushArtifactViaPodmanCleansUpAfterCancellation checks that removal runs after
// a cancelled push and that both errors are reported.
func TestPushArtifactViaPodmanCleansUpAfterCancellation(t *testing.T) {
	dir := t.TempDir()
	pushStarted := filepath.Join(dir, "push-started")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PODMAN_PUSH_STARTED", pushStarted)
	//nolint:gosec // G306: the temporary Podman fixture needs owner execute permission.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "podman"), []byte(`#!/bin/sh
case "$2" in
  add) exit 0 ;;
  push) : > "$PODMAN_PUSH_STARTED"; exec sleep 60 ;;
  rm)
    if [ -f "$PODMAN_PUSH_STARTED" ]; then
      echo 'cleanup denied' >&2
    else
      echo 'artifact does not exist' >&2
    fi
    exit 125 ;;
esac
exit 1
`), 0700))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- pushArtifactViaPodman(ctx, "registry.example.test/quadlet:fixture", []string{"app.tar.gz"})
	}()
	require.Eventually(t, func() bool {
		_, err := os.Stat(pushStarted)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "the fake Podman push must start before cancellation")
	cancel()

	select {
	case err := <-result:
		require.ErrorContains(t, err, "podman artifact push failed")
		require.ErrorContains(t, err, "podman artifact rm failed")
		require.ErrorContains(t, err, "cleanup denied")
	case <-time.After(5 * time.Second):
		t.Fatal("cancelling the push did not finish cleanup")
	}
}
