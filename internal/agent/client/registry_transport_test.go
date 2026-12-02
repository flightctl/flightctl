package client

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

var stagedTransport = RegistryTransport{
	Insecure: map[string]bool{
		"registry.example.com:5000": true,
		"http.example.com":          true,
		"docker.io":                 true,
	},
	CertDirs: map[string]string{
		"registry.example.com:5000": "/certs/registry-with-port",
		"quay.io":                   "/certs/quay",
	},
}

type transportCase struct {
	name  string
	image string
	args  []string
}

var transportCases = []transportCase{
	{
		name:  "When an endpoint with an explicit port is insecure it should disable verification for that port",
		image: "registry.example.com:5000/team/app:v1",
		args:  []string{"--cert-dir", "/certs/registry-with-port", "--tls-verify=false"},
	},
	{
		name:  "When the endpoint is insecure it should disable verification",
		image: "http.example.com/app:v1",
		args:  []string{"--tls-verify=false"},
	},
	{
		name:  "When a Docker Hub reference names its registry it should use the Docker Hub settings",
		image: "docker.io/library/busybox:latest",
		args:  []string{"--tls-verify=false"},
	},
	{
		name:  "When a short name is resolved by the runtime it should keep verification",
		image: "busybox:latest",
	},
	{
		name:  "When the same host is used without the configured port it should pass no settings",
		image: "registry.example.com/team/app:v1",
	},
	{
		name:  "When the endpoint has a custom CA it should use it with verification enabled",
		image: "quay.io/other/app:v1",
		args:  []string{"--cert-dir", "/certs/quay"},
	},
	{
		name:  "When the endpoint has no staged settings it should pass no settings",
		image: "other.example.com/team/app:v1",
	},
}

func TestPodmanRegistryTransport(t *testing.T) {
	// Podman receives references unchanged, including digested short names and
	// references it cannot parse locally.
	cases := append(slices.Clone(transportCases),
		transportCase{name: "When a digested short name is resolved by the runtime it should keep verification", image: "library/busybox@sha256:" + strings.Repeat("a", 64)},
		transportCase{name: "When the reference cannot be parsed it should keep verification", image: "registry.example.com:5000/Team/App:v1"},
	)
	for _, artifact := range []bool{false, true} {
		for _, tc := range cases {
			name := "image/" + tc.name
			if artifact {
				name = "artifact/" + tc.name
			}
			t.Run(name, func(t *testing.T) {
				require := require.New(t)
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				mockExec := executer.NewMockExecuter(ctrl)
				rw := fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter())
				podman := NewPodman(log.NewPrefixLogger("test"), mockExec, rw, poll.Config{BaseDelay: time.Millisecond, Factor: 1, MaxSteps: 1})

				pull := podman.Pull
				args := append([]string{"pull", tc.image}, tc.args...)
				if artifact {
					pull = podman.PullArtifact
					args = append([]string{"artifact", "pull", tc.image}, tc.args...)
					mockExec.EXPECT().ExecuteWithContext(gomock.Any(), "podman", "--version").Return("podman version 5.8.0\n", "", 0)
				}
				mockExec.EXPECT().ExecuteWithContext(gomock.Any(), "podman", args).Return("sha256:abc\n", "", 0)

				_, err := pull(t.Context(), tc.image, WithRegistryTransport(stagedTransport))
				require.NoError(err)
			})
		}
	}
}

func TestSkopeoInspectRegistryTransport(t *testing.T) {
	for _, tc := range transportCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			mockExec := executer.NewMockExecuter(ctrl)
			skopeo := NewSkopeo(log.NewPrefixLogger("test"), mockExec, fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter()))

			digestArgs := append([]string{"inspect", "--format", "{{.Digest}}", "docker://" + tc.image, "--no-creds"}, tc.args...)
			mockExec.EXPECT().ExecuteWithContext(gomock.Any(), "skopeo", digestArgs).Return("sha256:abc\n", "", 0)
			_, err := skopeo.InspectDigest(t.Context(), tc.image, WithRegistryTransport(stagedTransport))
			require.NoError(err)

			rawArgs := append([]string{"inspect", "--raw", "docker://" + tc.image, "--no-creds"}, tc.args...)
			mockExec.EXPECT().ExecuteWithContext(gomock.Any(), "skopeo", rawArgs).Return(`{"schemaVersion":2}`, "", 0)
			_, err = skopeo.InspectManifest(t.Context(), tc.image, WithRegistryTransport(stagedTransport))
			require.NoError(err)

			mockExec.EXPECT().ExecuteWithContext(gomock.Any(), "skopeo", rawArgs).Return(`{"schemaVersion":2}`, "", 0)
			_, err = skopeo.InspectPlatformDigest(t.Context(), tc.image, WithRegistryTransport(stagedTransport))
			require.NoError(err)
		})
	}
}

func TestSkopeoCopyRegistryTransport(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
		dest string
		args []string
	}{
		{
			name: "When the source is a registry it should apply its settings to the source side only",
			src:  "docker://registry.example.com:5000/team/delta:v1",
			dest: "oci-archive:/tmp/delta.oci",
			args: []string{"--src-cert-dir", "/certs/registry-with-port", "--src-tls-verify=false"},
		},
		{
			name: "When the destination is a registry it should apply its settings to the destination side only",
			src:  "containers-storage:quay.io/other/app:v1",
			dest: "docker://http.example.com/app:v1",
			args: []string{"--dest-tls-verify=false"},
		},
		{
			name: "When both sides are registries it should configure each endpoint independently",
			src:  "docker://quay.io/other/app:v1",
			dest: "docker://registry.example.com:5000/app:v1",
			args: []string{"--src-cert-dir", "/certs/quay", "--dest-cert-dir", "/certs/registry-with-port", "--dest-tls-verify=false"},
		},
		{
			name: "When neither side is a registry it should pass no settings",
			src:  "oci-archive:/tmp/delta.oci",
			dest: "containers-storage:registry.example.com:5000/team/app:v1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			mockExec := executer.NewMockExecuter(ctrl)
			skopeo := NewSkopeo(log.NewPrefixLogger("test"), mockExec, fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter()))

			args := append([]string{"copy", tc.src, tc.dest, "--src-no-creds"}, tc.args...)
			mockExec.EXPECT().ExecuteWithContext(gomock.Any(), "skopeo", args).Return("", "", 0)
			require.NoError(skopeo.Copy(t.Context(), tc.src, tc.dest, WithRegistryTransport(stagedTransport)))
		})
	}
}
