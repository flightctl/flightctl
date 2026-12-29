package tasks_test

import (
	"context"
	"crypto/fips140"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	b64 "encoding/base64"
	"encoding/pem"
	"fmt"
	"net"
	"sync/atomic"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/tasks"
	"github.com/gliderlabs/ssh"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	gossh "golang.org/x/crypto/ssh"
)

// startSshGitServerForFIPSTest starts a minimal SSH server for testing git clone operations.
// It returns the server's address and a function reporting successful authentication.
func startSshGitServerForFIPSTest(pubKey gossh.PublicKey) (string, func() bool) {
	var authenticated atomic.Bool

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())

	server := &ssh.Server{
		Handler: func(s ssh.Session) {
			// Simulate a minimal git server response
			// In a real scenario, this would be a proper git-upload-pack interaction
			fmt.Fprintf(s, "# service=git-upload-pack\n")
			fmt.Fprintf(s, "0000")
			<-s.Context().Done()
		},
		PublicKeyHandler: func(ctx ssh.Context, key ssh.PublicKey) bool {
			if ctx.User() != "git" || !ssh.KeysEqual(key, pubKey) {
				return false
			}
			authenticated.Store(true)
			return true
		},
	}

	served := make(chan error, 1)
	go func() { served <- server.Serve(ln) }()
	DeferCleanup(func() {
		Expect(server.Close()).To(Succeed())
		Expect(<-served).To(MatchError(ssh.ErrServerClosed))
	})

	return ln.Addr().String(), authenticated.Load
}

// cloneOverSSH clones from a minimal SSH git server with a fresh RSA key and returns the clone error.
// The server does not speak the git protocol, so the clone itself may fail; authentication must not.
func cloneOverSSH(name string) error {
	privateKey, err := rsa.GenerateKey(rand.Reader, 4096)
	Expect(err).NotTo(HaveOccurred())

	publicRsaKey, err := gossh.NewPublicKey(&privateKey.PublicKey)
	Expect(err).NotTo(HaveOccurred())

	address, authenticated := startSshGitServerForFIPSTest(publicRsaKey)

	privatePEM := pem.EncodeToMemory(&pem.Block{
		Type:    "RSA PRIVATE KEY",
		Headers: nil,
		Bytes:   x509.MarshalPKCS1PrivateKey(privateKey),
	})
	privKey := b64.StdEncoding.EncodeToString(privatePEM)

	spec := api.RepositorySpec{}
	Expect(spec.FromGitRepoSpec(api.GitRepoSpec{
		Url:  fmt.Sprintf("ssh://git@%s/test.git", address),
		Type: api.GitRepoSpecTypeGit,
		SshConfig: &api.SshConfig{
			SshPrivateKey:          &privKey,
			SkipServerVerification: lo.ToPtr(true), // Skip host key verification for test
		},
	})).To(Succeed())

	repo := &domain.Repository{
		Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
		Spec:     spec,
	}
	_, _, err = tasks.CloneGitRepo(context.Background(), repo, nil, nil, nil)
	Expect(authenticated()).To(BeTrue(), "SSH public-key authentication should succeed for user git: %v", err)
	return err
}

// Native FIPS mode is selected when the test process starts, so each run covers one of the two modes.
var _ = Describe("Git clone over SSH", func() {
	// go-git defaults to algorithms that are not FIPS-compliant, such as curve25519.
	It("When FIPS mode is enabled it should negotiate only FIPS-compliant algorithms", func() {
		if !fips140.Enabled() {
			Skip("set GODEBUG=fips140=on to run")
		}
		if err := cloneOverSSH("test-fips-ssh-repo"); err != nil {
			// The clone may fail due to the minimal SSH server, but it must NOT fail
			// due to FIPS algorithm restrictions.
			Expect(err.Error()).NotTo(ContainSubstring("curve25519"), "FIPS algorithm restriction should not cause failure")
			Expect(err.Error()).NotTo(ContainSubstring("no common algorithm"), "SSH algorithm negotiation should succeed in FIPS mode")
			Expect(err.Error()).NotTo(ContainSubstring("ssh-ed25519"), "Ed25519 should not be required in FIPS mode")
			GinkgoWriter.Printf("Clone error (unrelated to FIPS crypto): %v\n", err)
		}
	})

	It("When FIPS mode is disabled it should negotiate the default algorithms", func() {
		if fips140.Enabled() {
			Skip("native FIPS mode is enabled")
		}
		if err := cloneOverSSH("test-non-fips-ssh-repo"); err != nil {
			Expect(err.Error()).NotTo(ContainSubstring("no common algorithm"), "SSH algorithm negotiation should succeed in non-FIPS mode")
			GinkgoWriter.Printf("Clone error (may be expected with minimal server): %v\n", err)
		}
	})
})
