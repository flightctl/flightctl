package tasks

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

func TestGetAuthSSHClientConfigHasConnectTimeout(t *testing.T) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	privateKeyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(privateKey),
	})
	privateKeyBase64 := base64.StdEncoding.EncodeToString(privateKeyPEM)
	skipServerVerification := true

	spec := domain.RepositorySpec{}
	require.NoError(t, spec.FromGitRepoSpec(domain.GitRepoSpec{
		Type: domain.GitRepoSpecTypeGit,
		Url:  "ssh://git@example.com/org/repo.git",
		SshConfig: &domain.SshConfig{
			SshPrivateKey:          &privateKeyBase64,
			SkipServerVerification: &skipServerVerification,
		},
	}))

	auth, err := getAuth(context.Background(), &domain.Repository{Spec: spec}, nil)
	require.NoError(t, err)

	sshAuth, ok := auth.(interface {
		ClientConfig() (*gossh.ClientConfig, error)
	})
	require.True(t, ok)

	clientConfig, err := sshAuth.ClientConfig()
	require.NoError(t, err)
	require.Equal(t, 30*time.Second, clientConfig.Timeout)
}

func TestGetAuthSSHAgentClientConfigHasConnectTimeout(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "agent.sock")
	listener, err := net.Listen("unix", socketPath)
	require.NoError(t, err)

	var mu sync.Mutex
	var connections []net.Conn
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			mu.Lock()
			connections = append(connections, conn)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		if closeErr := listener.Close(); closeErr != nil {
			t.Errorf("failed to close SSH agent listener: %v", closeErr)
		}
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range connections {
			if closeErr := conn.Close(); closeErr != nil {
				t.Errorf("failed to close SSH agent connection: %v", closeErr)
			}
		}
	})
	t.Setenv("SSH_AUTH_SOCK", socketPath)
	knownHostsPath := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, os.WriteFile(knownHostsPath, nil, 0600))
	t.Setenv("SSH_KNOWN_HOSTS", knownHostsPath)

	spec := domain.RepositorySpec{}
	require.NoError(t, spec.FromGitRepoSpec(domain.GitRepoSpec{
		Type: domain.GitRepoSpecTypeGit,
		Url:  "ssh://git@example.com/org/repo.git",
	}))

	auth, err := getAuth(context.Background(), &domain.Repository{Spec: spec}, nil)
	require.NoError(t, err)
	require.NotNil(t, auth)

	sshAuth, ok := auth.(interface {
		ClientConfig() (*gossh.ClientConfig, error)
	})
	require.True(t, ok)

	clientConfig, err := sshAuth.ClientConfig()
	require.NoError(t, err)
	require.Equal(t, 30*time.Second, clientConfig.Timeout)
}

func TestGetAuthMalformedURLFallsBackToNoAuth(t *testing.T) {
	spec := domain.RepositorySpec{}
	require.NoError(t, spec.FromGitRepoSpec(domain.GitRepoSpec{
		Type: domain.GitRepoSpecTypeGit,
		Url:  "https://[::1/repo.git",
	}))

	auth, err := getAuth(context.Background(), &domain.Repository{Spec: spec}, nil)
	require.NoError(t, err)
	require.Nil(t, auth)
}
