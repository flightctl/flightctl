package dependency

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestCRISourceReferenceInspectionBudget(t *testing.T) {
	for _, tc := range []struct {
		name           string
		remoteTimesOut bool
	}{
		{name: "When local lookups exceed the remote budget it should still inspect remotely"},
		{name: "When local matches cover all sources it should skip later local probes and survive a remote timeout", remoteTimesOut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				require := require.New(t)
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				const remoteBudget = time.Millisecond
				repositoryDigestA := "sha256:" + strings.Repeat("0", 64)
				platformDigest := "sha256:" + strings.Repeat("9", 64)
				sourceIndex, repositoryDigestB := testApplicationTargetIndex(t, platformDigest)
				repositoryDigestC := "sha256:" + strings.Repeat("f", 64)
				exactDigest := "sha256:" + strings.Repeat("8", 64)
				repositoryRefA := "quay.io/local/base@" + repositoryDigestA
				repositoryRefB := "quay.io/local/base@" + repositoryDigestB
				repositoryRefC := "quay.io/local/base@" + repositoryDigestC
				exactRef := "quay.io/local/exact@" + exactDigest

				exec := executer.NewMockExecuter(ctrl)
				imageList := `{"images":[{"repoDigests":["` + repositoryRefA + `","` + repositoryRefB + `","` + repositoryRefC + `","` + exactRef + `"]}]}`
				imageListCall := exec.EXPECT().ExecuteWithContext(
					gomock.Any(), "crictl", "images", "--output", "json",
				).Return(imageList, "", 0)
				runtimeInfoCall := exec.EXPECT().ExecuteWithContext(
					gomock.Any(), "crictl", "version",
				).Return("RuntimeName: containerd\n", "", 0)
				firstLocalLookup := exec.EXPECT().ExecuteWithContext(
					gomock.Any(), "ctr", "--address", "/run/containerd/containerd.sock", "--namespace", "k8s.io", "content", "get", repositoryDigestA,
				).Return("", "content not found", 1)
				secondLocalLookup := exec.EXPECT().ExecuteWithContext(
					gomock.Any(), "ctr", "--address", "/run/containerd/containerd.sock", "--namespace", "k8s.io", "content", "get", repositoryDigestB,
				)
				firstRemoteLookup := exec.EXPECT().ExecuteWithContext(
					gomock.Any(), "skopeo", "inspect", "--raw", "docker://"+repositoryRefA, "--no-creds",
				)
				lookupOrder := []any{imageListCall, runtimeInfoCall, firstLocalLookup, secondLocalLookup}
				if tc.remoteTimesOut {
					secondLocalLookup.Return(sourceIndex, "", 0)
					firstRemoteLookup.DoAndReturn(func(ctx context.Context, _ string, _ ...string) (string, string, int) {
						<-ctx.Done()
						return "", "remote inspection timed out", 1
					})
					lookupOrder = append(lookupOrder, firstRemoteLookup)
				} else {
					secondLocalLookup.DoAndReturn(func(context.Context, string, ...string) (string, string, int) {
						time.Sleep(5 * remoteBudget)
						return "", "content not found", 1
					})
					thirdLocalLookup := exec.EXPECT().ExecuteWithContext(
						gomock.Any(), "ctr", "--address", "/run/containerd/containerd.sock", "--namespace", "k8s.io", "content", "get", repositoryDigestC,
					).Return("", "content not found", 1)
					firstRemoteLookup.Return("", "manifest not found", 1)
					secondRemoteLookup := exec.EXPECT().ExecuteWithContext(
						gomock.Any(), "skopeo", "inspect", "--raw", "docker://"+repositoryRefB, "--no-creds",
					).Return(sourceIndex, "", 0)
					lookupOrder = append(lookupOrder, thirdLocalLookup, firstRemoteLookup, secondRemoteLookup)
				}
				gomock.InOrder(lookupOrder...)

				root := t.TempDir()
				readWriter := fileio.NewReadWriter(
					fileio.NewReader(fileio.WithReaderRootDir(root)),
					fileio.NewWriter(fileio.WithWriterRootDir(root)),
				)
				logger := log.NewPrefixLogger("test")
				cri := client.NewCRI(logger, exec, readWriter, poll.NewConfig(time.Millisecond, 2))
				skopeo := client.NewSkopeo(logger, exec, readWriter)
				manager := &prefetchManager{log: logger, pullTimeout: remoteBudget}

				sourceRefs, lookupErr := manager.criSourceReferences(
					t.Context(),
					cri,
					skopeo,
					[]string{exactDigest, platformDigest},
					client.WithCRIConfig(filepath.Join(root, "missing.yaml")),
				)
				require.NoError(lookupErr)
				require.Equal(map[string]string{exactDigest: exactRef, platformDigest: repositoryRefB}, sourceRefs)
			})
		})
	}
}
