package registryseed_test

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/registryseed"
	"github.com/flightctl/flightctl/pkg/k8sclient"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
)

const sentinel = "source-content-sentinel"

func TestResolveStartupDisabled(t *testing.T) {
	log, hook := logtest.NewNullLogger()
	missing := filepath.Join(t.TempDir(), "missing.json")
	for _, source := range []config.RegistrySeedSource{
		{SecretRef: &config.RegistrySeedSecretRef{Namespace: "install", Name: "pull-secret", Key: "auth"}},
		{AuthFile: &missing},
	} {
		got := registryseed.ResolveStartup(t.Context(), config.RegistrySeedConfig{Source: source}, unexpectedClient(t), log)
		require.Nil(t, got)
	}
	require.Empty(t, hook.AllEntries())
}

func TestResolveStartupAuthFile(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte("user:" + sentinel + ":password"))
	for _, tt := range []struct {
		name string
		data string
		want *v1beta1.DockerAuth
	}{
		{
			name: "When multiple registry entries exist it should retain only the exact host credential",
			data: `{"auths":{"registry.redhat.io":{"auth":"` + encoded + `"},"other.example":"ignored","registry.redhat.io/path":{"auth":"ignored"}}}`,
			want: &v1beta1.DockerAuth{AuthType: v1beta1.Docker, Username: "user", Password: sentinel + ":password"},
		},
		{
			name: "When auth is omitted it should accept an explicit username and password",
			data: `{"auths":{"registry.redhat.io":{"username":"user","password":"` + sentinel + `"}}}`,
			want: &v1beta1.DockerAuth{AuthType: v1beta1.Docker, Username: "user", Password: sentinel},
		},
		{name: "When JSON is malformed it should return no credential", data: `{"` + sentinel},
		{name: "When only a scoped or aliased entry exists it should return no credential", data: `{"auths":{"registry.redhat.io/path":{"auth":"` + encoded + `"},"https://registry.redhat.io":{"auth":"` + encoded + `"},"REGISTRY.REDHAT.IO":{"auth":"` + encoded + `"}}}`},
		{name: "When auth is malformed it should return no credential", data: `{"auths":{"registry.redhat.io":{"auth":"!` + sentinel + `","username":"user","password":"ignored"}}}`},
		{name: "When decoded auth has no separator it should return no credential", data: `{"auths":{"registry.redhat.io":{"auth":"` + base64.StdEncoding.EncodeToString([]byte(sentinel)) + `"}}}`},
		{name: "When decoded auth has no username it should return no credential", data: `{"auths":{"registry.redhat.io":{"auth":"` + base64.StdEncoding.EncodeToString([]byte(":"+sentinel)) + `"}}}`},
		{name: "When the entry has no password it should return no credential", data: `{"auths":{"registry.redhat.io":{"username":"` + sentinel + `"}}}`},
		{name: "When the target entry has the wrong shape it should return no credential", data: `{"auths":{"registry.redhat.io":"` + sentinel + `"}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "auth.json")
			require.NoError(t, os.WriteFile(path, []byte(tt.data), 0600))
			log, hook := logtest.NewNullLogger()
			seed := config.RegistrySeedConfig{Enabled: true, Source: config.RegistrySeedSource{AuthFile: &path}}
			got := registryseed.ResolveStartup(t.Context(), seed, unexpectedClient(t), log)
			if tt.want == nil {
				require.Empty(t, got)
				requireSanitizedWarning(t, hook)
			} else {
				require.Equal(t, map[string]v1beta1.DockerAuth{"registry.redhat.io": *tt.want}, got)
				require.Empty(t, hook.AllEntries())
			}
		})
	}

	dir := t.TempDir()
	for _, path := range []string{dir, filepath.Join(dir, "missing.json")} {
		log, hook := logtest.NewNullLogger()
		seed := config.RegistrySeedConfig{Enabled: true, Source: config.RegistrySeedSource{AuthFile: &path}}
		require.Nil(t, registryseed.ResolveStartup(t.Context(), seed, unexpectedClient(t), log))
		requireSanitizedWarning(t, hook)
	}
}

func TestResolveStartupSecret(t *testing.T) {
	const registryJSON = `{"auths":{"registry.redhat.io":{"username":"user","password":"` + sentinel + `"},"other.example":{"username":"other","password":"ignored"}}}`
	ref := &config.RegistrySeedSecretRef{Namespace: "install", Name: "pull-secret", Key: "custom-key"}
	seed := config.RegistrySeedConfig{Enabled: true, Source: config.RegistrySeedSource{SecretRef: ref}}
	for _, tt := range []struct {
		name      string
		data      map[string][]byte
		clientErr error
		getErr    error
		canceled  bool
		want      *v1beta1.DockerAuth
	}{
		{
			name: "When the Secret contains multiple keys it should read only the configured key",
			data: map[string][]byte{"custom-key": []byte(registryJSON), ".dockerconfigjson": []byte(sentinel)},
			want: &v1beta1.DockerAuth{AuthType: v1beta1.Docker, Username: "user", Password: sentinel},
		},
		{name: "When the requested key is missing it should return no credential", data: map[string][]byte{".dockerconfigjson": []byte(registryJSON)}},
		{name: "When the key contents are unusable it should return no credential", data: map[string][]byte{"custom-key": []byte(sentinel)}},
		{name: "When the client cannot initialize it should return no credential", clientErr: errors.New(sentinel)},
		{name: "When the named GET fails it should return no credential", getErr: errors.New(sentinel)},
		{name: "When startup is canceled it should return no credential", canceled: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			log, hook := logtest.NewNullLogger()
			client := k8sclient.NewMockK8SClient(gomock.NewController(t))
			ctx := t.Context()
			if tt.canceled {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if tt.clientErr == nil {
				client.EXPECT().GetSecret(gomock.Any(), ref.Namespace, ref.Name).DoAndReturn(func(reqCtx context.Context, _, _ string) (*corev1.Secret, error) {
					deadline, ok := reqCtx.Deadline()
					require.True(t, ok)
					require.LessOrEqual(t, time.Until(deadline), 5*time.Second)
					if tt.canceled {
						return nil, reqCtx.Err()
					}
					if tt.getErr != nil {
						return nil, tt.getErr
					}
					return &corev1.Secret{Data: tt.data}, nil
				})
			}
			got := registryseed.ResolveStartup(ctx, seed, func() (k8sclient.K8SClient, error) {
				return client, tt.clientErr
			}, log)
			if tt.want == nil {
				require.Empty(t, got)
				requireSanitizedWarning(t, hook)
			} else {
				require.Equal(t, map[string]v1beta1.DockerAuth{"registry.redhat.io": *tt.want}, got)
				require.Empty(t, hook.AllEntries())
			}
		})
	}
}

func TestResolveStartupRegistryAllowlist(t *testing.T) {
	const redHatEntry = `"registry.redhat.io":{"username":"redhat","password":"` + sentinel + `"}`
	const quayEntry = `"quay.io":{"username":"quay","password":"` + sentinel + `"}`
	for _, tt := range []struct {
		name, entries string
		registries    []string
		wantUsers     map[string]string
		wantWarning   bool
	}{
		{
			name:       "When both allowed registries are available it should return both from one Secret read",
			entries:    redHatEntry + `,` + quayEntry + `,"docker.io":{"username":"ignored","password":"ignored"}`,
			registries: []string{"registry.redhat.io", "quay.io"},
			wantUsers:  map[string]string{"registry.redhat.io": "redhat", "quay.io": "quay"},
		},
		{
			name:       "When Quay has only a scoped credential it should retain the valid Red Hat credential",
			entries:    redHatEntry + `,"quay.io/team":{"username":"ignored","password":"` + sentinel + `"}`,
			registries: []string{"registry.redhat.io", "quay.io"},
			wantUsers:  map[string]string{"registry.redhat.io": "redhat"}, wantWarning: true,
		},
		{
			name:    "When the configured list contains only Quay it should ignore the default registry",
			entries: redHatEntry + `,` + quayEntry, registries: []string{"quay.io"},
			wantUsers: map[string]string{"quay.io": "quay"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			log, hook := logtest.NewNullLogger()
			client := k8sclient.NewMockK8SClient(gomock.NewController(t))
			client.EXPECT().GetSecret(gomock.Any(), "install", "pull-secret").Return(&corev1.Secret{
				Data: map[string][]byte{"auth": []byte(`{"auths":{` + tt.entries + `}}`)},
			}, nil)
			seed := config.RegistrySeedConfig{Enabled: true, Registries: tt.registries, Source: config.RegistrySeedSource{
				SecretRef: &config.RegistrySeedSecretRef{Namespace: "install", Name: "pull-secret", Key: "auth"},
			}}
			got := registryseed.ResolveStartup(t.Context(), seed, func() (k8sclient.K8SClient, error) { return client, nil }, log)
			want := make(map[string]v1beta1.DockerAuth, len(tt.wantUsers))
			for registry, user := range tt.wantUsers {
				want[registry] = v1beta1.DockerAuth{AuthType: v1beta1.Docker, Username: user, Password: sentinel}
			}
			require.Equal(t, want, got)
			if tt.wantWarning {
				requireSanitizedWarning(t, hook)
			} else {
				require.Empty(t, hook.AllEntries())
			}
		})
	}
}

func unexpectedClient(t *testing.T) func() (k8sclient.K8SClient, error) {
	t.Helper()
	return func() (k8sclient.K8SClient, error) {
		t.Fatal("Kubernetes client must not be constructed for this source")
		return nil, nil
	}
}

func requireSanitizedWarning(t *testing.T, hook *logtest.Hook) {
	t.Helper()
	entries := hook.AllEntries()
	require.Len(t, entries, 1)
	require.Equal(t, logrus.WarnLevel, entries[0].Level)
	require.NotContains(t, entries[0].Message, sentinel)
	require.Empty(t, entries[0].Data)
}
