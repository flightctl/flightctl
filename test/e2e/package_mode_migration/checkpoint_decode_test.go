//go:build linux

package packagemodemigration_test

import (
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

// storeEncodedCheckpoint renders a checkpoint payload the way the checkpoint
// store writes it: gzip-compressed into a bytea column, which psql returns as
// hex. See internal/store/checkpoint/store.go.
func storeEncodedCheckpoint(t *testing.T, payload string) string {
	t.Helper()

	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write([]byte(payload))
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	return hex.EncodeToString(buf.Bytes())
}

func TestDecodeCheckpointHex(t *testing.T) {
	const completed = `{"version":3,"phase":"complete","transformed":2,` +
		`"deferred":[{"name":"rs-fleet","owner":"ResourceSync/from-git"}]}`

	t.Run("When the checkpoint is completed it should report the complete phase", func(t *testing.T) {
		require := require.New(t)

		got, err := decodeCheckpointHex(storeEncodedCheckpoint(t, completed))
		require.NoError(err)
		require.Equal("complete", got["phase"])

		// The task has no boolean completion field; a test matching on one
		// would wait out its whole timeout against a finished migration.
		require.NotContains(got, "complete")
	})

	t.Run("When the checkpoint is still running it should not report completion", func(t *testing.T) {
		require := require.New(t)

		got, err := decodeCheckpointHex(storeEncodedCheckpoint(t, `{"version":3,"phase":"running"}`))
		require.NoError(err)
		require.Equal("running", got["phase"])
	})

	t.Run("When the checkpoint names a deferred fleet it should decode the entry", func(t *testing.T) {
		require := require.New(t)

		got, err := decodeCheckpointHex(storeEncodedCheckpoint(t, completed))
		require.NoError(err)

		deferredList, ok := got["deferred"].([]interface{})
		require.True(ok, "the deferred field must decode as a list")
		require.Len(deferredList, 1)

		entry, ok := deferredList[0].(map[string]interface{})
		require.True(ok)
		require.Equal("rs-fleet", entry["name"])
		require.Equal("ResourceSync/from-git", entry["owner"])
	})

	t.Run("When psql prefixes the bytea with a backslash-x it should still decode", func(t *testing.T) {
		require := require.New(t)

		got, err := decodeCheckpointHex(`\x` + storeEncodedCheckpoint(t, completed))
		require.NoError(err)
		require.Equal("complete", got["phase"])
	})

	t.Run("When the checkpoint does not exist it should decode to nothing", func(t *testing.T) {
		require := require.New(t)

		got, err := decodeCheckpointHex("   ")
		require.NoError(err)
		require.Nil(got)
	})

	t.Run("When the stored value is not a gzip payload it should report an error", func(t *testing.T) {
		require := require.New(t)

		// The raw compressed bytes are not JSON, which is why reading the
		// column as text and matching a substring cannot work.
		_, err := decodeCheckpointHex(hex.EncodeToString([]byte(completed)))
		require.Error(err)
	})
}
