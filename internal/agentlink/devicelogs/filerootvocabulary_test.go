package devicelogs_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	agentlogs "github.com/flightctl/flightctl/internal/agent/device/logs"
	wire "github.com/flightctl/flightctl/internal/agentlink/devicelogs"
	service "github.com/flightctl/flightctl/internal/service/devicelogs"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The permitted file root is declared twice: once where the service refuses a
// path before dispatching it, and once where the agent refuses it again at the
// open. Both declarations say so in their own comments, and nothing compares
// them. Permitting a second tree at one end only would leave a path the API
// accepts and the device then refuses with an opaque source failure, or a path
// the API refuses that the device would happily have read -- neither of which
// fails any test in either package, because each one asks only about its own
// end. This file is what makes that drift a build failure instead.
//
// Where the two ends legitimately differ is not pinned here. The service
// decides containment lexically before dispatch; the agent decides it again at
// the open, against the real tree, which is also how it catches a replacement
// file that leaves the root after a rotation. Each end's own containment
// behaviour belongs to its own package and is covered there.

const deviceUnderTest = "dev-root-agreement"

func TestPermittedFileRootIsTheSameAtBothEnds(t *testing.T) {
	assert.Equal(t, service.PermittedFileRoot, agentlogs.PermittedFileRoot,
		"the root the service validates against and the root the agent reads from must be one tree")
}

func TestFilePathLengthBoundIsTheSameAtBothEnds(t *testing.T) {
	assert.EqualValues(t, wire.MaxPathLength, agentlogs.MaxFilePathLength,
		"a path one end refuses for its length must not be one the other end tries to open")
}

// TestLexicalPathRulesAgreeAtBothEnds walks the rules both ends express on the
// path as written, before either of them looks at a filesystem.
//
// The paths are ordinary: a file in the root, the root itself, a relative
// name, a name that ends in a separator, and one longer than either end will
// consider. None of them reaches for anything outside the tree.
func TestLexicalPathRulesAgreeAtBothEnds(t *testing.T) {
	testCases := []struct {
		name     string
		path     string
		accepted bool
	}{
		{
			name:     "a file inside the permitted root",
			path:     agentlogs.PermittedFileRoot + "/messages",
			accepted: true,
		},
		{
			name:     "a file nested inside the permitted root",
			path:     agentlogs.PermittedFileRoot + "/pods/app/0.log",
			accepted: true,
		},
		{
			name:     "the permitted root itself",
			path:     agentlogs.PermittedFileRoot,
			accepted: true,
		},
		{
			name: "a relative path",
			path: strings.TrimPrefix(agentlogs.PermittedFileRoot, "/") + "/messages",
		},
		{
			name: "a path that ends in a separator",
			path: agentlogs.PermittedFileRoot + "/pods/",
		},
		{
			name: "a path longer than the maximum",
			path: agentlogs.PermittedFileRoot + "/" + strings.Repeat("a", wire.MaxPathLength),
		},
	}

	svc := service.NewUnavailableServiceHandler()
	for _, tc := range testCases {
		t.Run("When the path names "+tc.name+" both ends should reach the same verdict", func(t *testing.T) {
			require := require.New(t)

			// The agent is asked through the request it is handed, which is
			// the only way in; the service is asked through the handler that
			// validates and then finds no device, so a path it accepts shows
			// up as the unreachable device rather than as a refusal.
			agentErr := (&agentlogs.FileRequest{Path: tc.path}).Validate()
			path := tc.path
			_, status := svc.GetDeviceLogs(context.Background(), uuid.New(), deviceUnderTest,
				service.Request{Source: wire.SourceFile, Path: &path})

			if tc.accepted {
				require.NoError(agentErr, "the agent should accept %s", tc.name)
				require.EqualValues(http.StatusServiceUnavailable, status.Code,
					"the service should carry %s as far as dispatch: %s", tc.name, status.Message)
				return
			}

			require.Error(agentErr, "the agent should refuse %s", tc.name)
			require.EqualValues(http.StatusBadRequest, status.Code,
				"the service should refuse %s before dispatch", tc.name)
			require.Equal(service.ReasonSourceNotPermitted, status.Reason,
				"a path refused for its shape is refused as not permitted")
		})
	}
}
