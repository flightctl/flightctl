package service_test

import (
	"crypto"
	"crypto/rand"
	"crypto/x509"
	"encoding/base32"
	"encoding/base64"
	"io"
	"math/big"
	"path/filepath"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/tpm"
	fcrypto "github.com/flightctl/flightctl/pkg/crypto"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/google/go-tpm-tools/simulator"
	"github.com/google/go-tpm/tpm2"
	"github.com/google/go-tpm/tpm2/transport"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type enrollmentTestTPMSigner struct {
	key     crypto.PublicKey
	session tpm.Session
}

func (s enrollmentTestTPMSigner) Public() crypto.PublicKey { return s.key }
func (s enrollmentTestTPMSigner) Sign(_ io.Reader, digest []byte, _ crypto.SignerOpts) ([]byte, error) {
	return s.session.Sign(tpm.LDevID, digest)
}

func simulatedTPMRequest() (domain.EnrollmentRequest, tpm.Session) {
	sim, err := simulator.Get()
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(sim.Close)
	conn := transport.FromReadWriter(sim)
	ek, err := (tpm2.CreatePrimary{
		PrimaryHandle: tpm2.TPMRHEndorsement, InPublic: tpm2.New2B(tpm2.RSAEKTemplate),
	}).Execute(conn)
	Expect(err).NotTo(HaveOccurred())
	public, err := ek.OutPublic.Contents()
	Expect(err).NotTo(HaveOccurred())
	ekKey, err := tpm2.Pub(*public)
	Expect(err).NotTo(HaveOccurred())
	_, err = (tpm2.FlushContext{FlushHandle: ek.ObjectHandle}).Execute(conn)
	Expect(err).NotTo(HaveOccurred())

	rootPublic, rootPrivate, err := fcrypto.NewKeyPair()
	Expect(err).NotTo(HaveOccurred())
	root := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign,
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, root, root, rootPublic, rootPrivate)
	Expect(err).NotTo(HaveOccurred())
	root, err = x509.ParseCertificate(rootDER)
	Expect(err).NotTo(HaveOccurred())
	ekDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2), NotBefore: root.NotBefore, NotAfter: root.NotAfter, KeyUsage: x509.KeyUsageKeyEncipherment,
	}, root, ekKey, rootPrivate)
	Expect(err).NotTo(HaveOccurred())

	// Store the simulator's manufacturer certificate at the RSA EK index.
	index := tpm2.TPMHandle(0x01c00002)
	_, err = (tpm2.NVDefineSpace{
		AuthHandle: tpm2.TPMRHPlatform,
		PublicInfo: tpm2.New2B(tpm2.TPMSNVPublic{
			NVIndex: index, NameAlg: tpm2.TPMAlgSHA256, DataSize: uint16(len(ekDER)),
			Attributes: tpm2.TPMANV{PPWrite: true, PPRead: true, OwnerRead: true, AuthRead: true, NoDA: true, PlatformCreate: true},
		}),
	}).Execute(conn)
	Expect(err).NotTo(HaveOccurred())
	nv, err := (tpm2.NVReadPublic{NVIndex: index}).Execute(conn)
	Expect(err).NotTo(HaveOccurred())
	_, err = (tpm2.NVWrite{
		AuthHandle: tpm2.TPMRHPlatform,
		NVIndex:    tpm2.NamedHandle{Handle: index, Name: nv.NVName},
		Data:       tpm2.TPM2BMaxNVBuffer{Buffer: ekDER},
	}).Execute(conn)
	Expect(err).NotTo(HaveOccurred())

	dir := GinkgoT().TempDir()
	logger := log.NewPrefixLogger("enrollment-test")
	rw := fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter())
	session, err := tpm.NewSession(sim, logger, tpm.WithInitialization(), tpm.WithKeyAlgo(tpm.ECDSA),
		tpm.WithStorage(tpm.NewFileStorage(rw, filepath.Join(dir, "tpm-keys.json"), logger)))
	Expect(err).NotTo(HaveOccurred())
	attestationKey, err := session.GetPublicKey(tpm.LAK)
	Expect(err).NotTo(HaveOccurred())
	deviceKey, err := session.GetPublicKey(tpm.LDevID)
	Expect(err).NotTo(HaveOccurred())
	info, signature, err := session.CertifyKey(tpm.LDevID, nil)
	Expect(err).NotTo(HaveOccurred())
	devicePublic, err := deviceKey.Contents()
	Expect(err).NotTo(HaveOccurred())
	key, err := tpm2.Pub(*devicePublic)
	Expect(err).NotTo(HaveOccurred())
	hash, err := fcrypto.HashPublicKey(key)
	Expect(err).NotTo(HaveOccurred())
	name := strings.ToLower(base32.HexEncoding.WithPadding(base32.NoPadding).EncodeToString(hash))
	signer := enrollmentTestTPMSigner{key: key, session: session}
	standard, err := fcrypto.MakeCSR(signer, name)
	Expect(err).NotTo(HaveOccurred())
	csr, err := tpm.BuildTCGCSRIDevID(standard, "simulator", "test", ekDER, tpm2.Marshal(*attestationKey), tpm2.Marshal(*deviceKey), info, signature, signer)
	Expect(err).NotTo(HaveOccurred())
	roots := x509.NewCertPool()
	roots.AddCert(root)
	Expect(tpm.VerifyTCGCSRChainOfTrustWithRoots(csr, roots)).To(Succeed())
	return domain.EnrollmentRequest{Metadata: domain.ObjectMeta{Name: &name}, Spec: domain.EnrollmentRequestSpec{Csr: base64.StdEncoding.EncodeToString(csr)}}, session
}
