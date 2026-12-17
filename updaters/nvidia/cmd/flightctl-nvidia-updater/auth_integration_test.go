//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/updaters/nvidia"
	"github.com/stretchr/testify/require"
)

// --- Synthetic CMS fixture generation ---
//
// Creates an ephemeral CA + signer cert pair and a real detached CMS
// signature over exact test bytes, using the host /usr/bin/openssl binary.
// No private keys or secrets are persisted beyond the test's TempDir.

// synthCMSFixture holds an independently generated real CMS fixture.
type synthCMSFixture struct {
	// CA (trust anchor)
	CADER []byte // DER-encoded self-signed CA certificate
	CAFP  string // hex SHA-256 fingerprint of CADER

	// Signer (distinct from CA, issued by CA)
	SignerDER []byte // DER-encoded signer certificate
	SignerFP  string // hex SHA-256 fingerprint of SignerDER

	// Content
	Payload        []byte // raw payload bytes (no count appended)
	MonotonicCount uint64
	ContentBytes   []byte // payload + LE64(count), the signed content
	ContentDigest  string // "sha256:<hex>" of ContentBytes

	// CMS signature
	SignatureDER []byte // detached CMS/PKCS#7 DER, ContentInfo-wrapped
}

// buildSynthCMSFixture generates ephemeral CA + signer certs and creates
// a real detached CMS signature over (payload || LE64(count)) using OpenSSL.
func buildSynthCMSFixture(t *testing.T) *synthCMSFixture {
	t.Helper()
	dir := t.TempDir()

	// Generate ephemeral CA key + self-signed cert.
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Synth Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caFPSum := sha256.Sum256(caDER)
	caFP := hex.EncodeToString(caFPSum[:])

	// Generate ephemeral signer key + cert issued by CA.
	signerKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	signerTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "Synth Test Signer"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	signerDER, err := x509.CreateCertificate(rand.Reader, signerTemplate, caCert, &signerKey.PublicKey, caKey)
	require.NoError(t, err)
	signerFPSum := sha256.Sum256(signerDER)
	signerFP := hex.EncodeToString(signerFPSum[:])

	// Build content bytes: payload + LE64(monotonicCount).
	payload := []byte("INERT-SYNTHETIC-TEST-CONTENT-NOT-FIRMWARE-00")
	var count uint64 = 42
	var countBuf [8]byte
	binary.LittleEndian.PutUint64(countBuf[:], count)
	contentBytes := append(append([]byte{}, payload...), countBuf[:]...)

	// Write PEM files for OpenSSL.
	signerPEM := filepath.Join(dir, "signer.pem")
	signerKeyPEM := filepath.Join(dir, "signer-key.pem")
	contentFile := filepath.Join(dir, "content.bin")
	sigFile := filepath.Join(dir, "sig.der")

	require.NoError(t, os.WriteFile(signerPEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: signerDER}), 0o600))
	keyBytes, err := x509.MarshalECPrivateKey(signerKey)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(signerKeyPEM, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes}), 0o600))
	require.NoError(t, os.WriteFile(contentFile, contentBytes, 0o600))

	// Run OpenSSL to create a real detached CMS signature.
	cmd := exec.Command("/usr/bin/openssl", "cms", "-sign", "-binary", "-noattr",
		"-in", contentFile,
		"-signer", signerPEM,
		"-inkey", signerKeyPEM,
		"-outform", "DER",
		"-out", sigFile)
	cmd.Env = []string{}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "openssl cms -sign failed: %s", string(out))

	sigDER, err := os.ReadFile(sigFile) // #nosec G304 -- test fixture
	require.NoError(t, err)
	require.NotEmpty(t, sigDER)

	// Securely wipe key file.
	require.NoError(t, os.Remove(signerKeyPEM))

	contentDigestSum := sha256.Sum256(contentBytes)
	contentDigest := "sha256:" + hex.EncodeToString(contentDigestSum[:])

	return &synthCMSFixture{
		CADER:          caDER,
		CAFP:           caFP,
		SignerDER:      signerDER,
		SignerFP:       signerFP,
		Payload:        payload,
		MonotonicCount: count,
		ContentBytes:   contentBytes,
		ContentDigest:  contentDigest,
		SignatureDER:   sigDER,
	}
}

// --- Synthetic FMP/CMS fixture construction helpers ---

func synthSHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func synthSHA256Prefixed(data []byte) string {
	return "sha256:" + synthSHA256Hex(data)
}

func synthAppendLE16(b []byte, v uint16) []byte {
	var buf [2]byte
	binary.LittleEndian.PutUint16(buf[:], v)
	return append(b, buf[:]...)
}

func synthAppendLE32(b []byte, v uint32) []byte {
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], v)
	return append(b, buf[:]...)
}

func synthAppendLE64(b []byte, v uint64) []byte {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], v)
	return append(b, buf[:]...)
}

var (
	synthFmpCapsuleGUID = [16]byte{
		0xED, 0xD5, 0xCB, 0x6D, 0x2D, 0xE8, 0x44, 0x4C,
		0xBD, 0xA1, 0x71, 0x94, 0x19, 0x9A, 0xD9, 0x2A,
	}
	synthPKCS7CertGUID = [16]byte{
		0x9D, 0xD2, 0xAF, 0x4A, 0xDF, 0x68, 0xEE, 0x49,
		0x8A, 0xA9, 0x34, 0x7D, 0x37, 0x56, 0x65, 0xA7,
	}
	synthTargetGUID = [16]byte{
		0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
		0x09, 0x0A, 0x0B, 0x0C, 0x0D, 0x0E, 0x0F, 0x10,
	}
)

// synthFmpCapsule constructs a minimal valid UEFI FMP capsule with one
// image header v2 and the given auth/payload content.
func synthFmpCapsule(t *testing.T, pkcs7, payload []byte, monotonicCount uint64, hwInstance uint64) []byte {
	t.Helper()
	const capsHdrSize uint32 = 28
	dwLength := uint32(24 + len(pkcs7))
	auth := synthAppendLE64(nil, monotonicCount)
	auth = synthAppendLE32(auth, dwLength)
	auth = synthAppendLE16(auth, 0x0200)
	auth = synthAppendLE16(auth, 0x0EF1)
	auth = append(auth, synthPKCS7CertGUID[:]...)
	auth = append(auth, pkcs7...)
	imageData := append(auth, payload...)
	updateImageSize := uint32(len(imageData))
	imgHdr := synthAppendLE32(nil, 2)
	imgHdr = append(imgHdr, synthTargetGUID[:]...)
	imgHdr = append(imgHdr, 0)
	imgHdr = append(imgHdr, 0, 0, 0)
	imgHdr = synthAppendLE32(imgHdr, updateImageSize)
	imgHdr = synthAppendLE32(imgHdr, 0)
	imgHdr = synthAppendLE64(imgHdr, hwInstance)
	itemBytes := append(imgHdr, imageData...)
	fmpFixedSize := 8 + 8
	fmpHdr := synthAppendLE32(nil, 1)
	fmpHdr = synthAppendLE16(fmpHdr, 0)
	fmpHdr = synthAppendLE16(fmpHdr, 1)
	fmpHdr = synthAppendLE64(fmpHdr, uint64(fmpFixedSize))
	body := append(fmpHdr, itemBytes...)
	totalSize := capsHdrSize + uint32(len(body))
	capsHdr := append([]byte{}, synthFmpCapsuleGUID[:]...)
	capsHdr = synthAppendLE32(capsHdr, capsHdrSize)
	capsHdr = synthAppendLE32(capsHdr, 0x00050000)
	capsHdr = synthAppendLE32(capsHdr, totalSize)
	return append(capsHdr, body...)
}

func formatSynthGUID(g [16]byte) string {
	return nvidia.FormatGUID(g)
}

func ptrUint64(v uint64) *uint64 { return &v }

// --- Unprivileged positive crypto test ---

// TestSynthCMSVerification exercises the real FMP parser → AdaptSignedData →
// VerifyCMS pipeline with a genuinely signed synthetic fixture. No mock crypto.
// This test runs with ordinary test-process permissions using the host
// /usr/bin/openssl binary.
func TestSynthCMSVerification(t *testing.T) {
	fixture := buildSynthCMSFixture(t)

	// Build the FMP capsule with the real CMS signature.
	capsule := synthFmpCapsule(t, fixture.SignatureDER, fixture.Payload, fixture.MonotonicCount, 0)

	t.Run("When real CMS fixture is parsed and verified it should produce exact matching evidence", func(t *testing.T) {
		// Step 1: Parse the FMP capsule.
		fmpResult, err := nvidia.ParseFmpCapsule(
			bytes.NewReader(capsule), int64(len(capsule)),
			nvidia.FmpParseLimits{
				MaxArtifactSize:  int64(len(capsule)) + 1024,
				MaxItems:         64,
				MaxItemSize:      int64(len(capsule)),
				MaxSignatureSize: int64(len(fixture.SignatureDER)) + 1024,
			},
		)
		require.NoError(t, err, "ParseFmpCapsule must succeed on valid fixture")
		require.Len(t, fmpResult.Items, 1)
		item := fmpResult.Items[0]
		require.Equal(t, fixture.MonotonicCount, item.MonotonicCount)
		require.Equal(t, fixture.Payload, item.AuthenticatedPayload)

		// Step 2: Adapt the PKCS7 for OpenSSL CMS.
		budgets := nvidia.BudgetLimits{
			MaxCertificates: 10,
			MaxAsn1Depth:    20,
			MaxAsn1Nodes:    200,
			MaxScratchBytes: 1 << 20,
		}
		adapted, err := nvidia.AdaptSignedData(item.PKCS7Bytes, budgets, nil)
		require.NoError(t, err, "AdaptSignedData must succeed on real CMS fixture")
		require.NotEmpty(t, adapted.DER)
		require.NotEmpty(t, adapted.CertFingerprints)
		// The signer cert's fingerprint must appear in the adapted chain.
		require.Contains(t, adapted.CertFingerprints, fixture.SignerFP,
			"signer fingerprint must appear in adapted cert chain")

		// Step 3: Real VerifyCMS with /usr/bin/openssl — no mock.
		cmsInput := nvidia.CmsVerifyInput{
			Mode:           "edk2-fmp-pkcs7-v1",
			SignatureDER:   adapted.DER,
			Payload:        item.AuthenticatedPayload,
			MonotonicCount: item.MonotonicCount,
			AnchorDER:      fixture.CADER,
			ScratchDir:     t.TempDir(),
			TimeoutSec:     30,
			Budgets:        budgets,
		}
		cmdExec := executer.NewCommonExecuter()
		cmsResult, err := nvidia.VerifyCMS(context.Background(), cmsInput, cmdExec)
		require.NoError(t, err, "VerifyCMS must succeed on validly signed fixture")
		require.True(t, cmsResult.Verified, "CMS verification must report verified")

		// Step 4: Assert exact independently computed evidence.
		require.Equal(t, fixture.CAFP, cmsResult.AnchorFingerprint,
			"anchor fingerprint must match independently computed CA fingerprint")
		require.Contains(t, cmsResult.SignerFingerprints, fixture.SignerFP,
			"signer fingerprint must match independently computed signer fingerprint")
		require.NotEqual(t, fixture.CAFP, fixture.SignerFP,
			"CA and signer must be distinct certificates")

		// CmsResult.ContentDigest is bare hex SHA-256 of (payload + LE64(count)).
		expectedContentDigest := synthSHA256Hex(fixture.ContentBytes)
		require.Equal(t, expectedContentDigest, cmsResult.ContentDigest,
			"CMS content digest must match independently computed fixture content hash")
	})

	t.Run("When anchor is wrong VerifyCMS should reject", func(t *testing.T) {
		capsuleBad := synthFmpCapsule(t, fixture.SignatureDER, fixture.Payload, fixture.MonotonicCount, 0)
		fmpResult, err := nvidia.ParseFmpCapsule(
			bytes.NewReader(capsuleBad), int64(len(capsuleBad)),
			nvidia.DefaultFmpParseLimits(),
		)
		require.NoError(t, err)
		item := fmpResult.Items[0]
		adapted, err := nvidia.AdaptSignedData(item.PKCS7Bytes,
			nvidia.BudgetLimits{MaxCertificates: 10, MaxAsn1Depth: 20, MaxAsn1Nodes: 200, MaxScratchBytes: 1 << 20}, nil)
		require.NoError(t, err)

		// Use an unrelated anchor (a fresh self-signed cert).
		wrongKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		wrongTemplate := &x509.Certificate{
			SerialNumber: big.NewInt(99), Subject: pkix.Name{CommonName: "Wrong Anchor"},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			IsCA: true, BasicConstraintsValid: true,
			KeyUsage: x509.KeyUsageCertSign,
		}
		wrongDER, err := x509.CreateCertificate(rand.Reader, wrongTemplate, wrongTemplate, &wrongKey.PublicKey, wrongKey)
		require.NoError(t, err)

		cmsInput := nvidia.CmsVerifyInput{
			Mode: "edk2-fmp-pkcs7-v1", SignatureDER: adapted.DER,
			Payload: item.AuthenticatedPayload, MonotonicCount: item.MonotonicCount,
			AnchorDER: wrongDER, ScratchDir: t.TempDir(), TimeoutSec: 30,
			Budgets: nvidia.BudgetLimits{MaxCertificates: 10, MaxAsn1Depth: 20, MaxAsn1Nodes: 200, MaxScratchBytes: 1 << 20},
		}
		_, err = nvidia.VerifyCMS(context.Background(), cmsInput, executer.NewCommonExecuter())
		require.Error(t, err, "VerifyCMS must reject signature with wrong anchor")
	})
}

// --- Auth execution root builder ---

type synthAuthRoot struct {
	RootDir          string
	ManifestBytes    []byte
	ManifestDigest   string
	QualBytes        []byte
	QualDigest       string
	AnchorDER        []byte
	AnchorFP         string
	CapsuleBytes     []byte
	CapsuleDigest    string
	CapsuleCanonical string
	TargetGUID       string
	SelectionDigest  string
	HWInstance       uint64
}

func buildSynthAuthRoot(t *testing.T, root string, anchorDER []byte, anchorFP string, capsuleBytes []byte) *synthAuthRoot {
	t.Helper()
	capsuleDigest := synthSHA256Prefixed(capsuleBytes)
	hexDigest := synthSHA256Hex(capsuleBytes)
	canonicalName := hexDigest + ".cap"
	formattedGUID := formatSynthGUID(synthTargetGUID)
	selectionDigest := synthSHA256Prefixed([]byte("selection-inputs"))
	// Qualification fixture includes target mappings matching the manifest targets.
	qualBytes := []byte(`{"apiVersion":"flightctl.io/firmware-authentication/v1","bootID":"synth-boot","qualification":{"version":1,"profile":"synth-test","fmpRole":"edk2-fmp-pkcs7-v1","installedBuild":"synth-build-1","boardCompatible":["synth-board"],"carrier":"synth-board","sku":"synth-sku","verifierIdentity":"synth-verifier-identity","anchorFingerprints":["` + anchorFP + `"],"targetMappings":[{"targetGUID":"` + formattedGUID + `","updateImageIndex":0,"updateHardwareInstance":0,"rawVersion":1,"bspVersion":"36.4.4"}]}}`)
	qualDigest := synthSHA256Prefixed(qualBytes)

	manifest := authInputManifest{
		Version: 1, Mode: "edk2-fmp-pkcs7-v1",
		AttemptID: "synth-attempt-1", SelectionDigest: selectionDigest,
		QualificationDigest: qualDigest, VerifierIdentity: "synth-verifier-identity",
		InstalledBuild: "synth-build-1", BoardEvidence: "synth-board",
		BoardCompatible: []string{"synth-board"}, Carrier: "synth-board", SKU: "synth-sku",
		BootID: "synth-boot", Profile: "synth-test",
		PolicyID: "synth-policy", PolicyRevision: 1,
		TrustFingerprint:   "synth-trust-fp",
		AnchorFingerprints: []string{anchorFP},
		Artifacts: []authArtifact{{
			Component: "system", Digest: capsuleDigest, Path: canonicalName,
			Bytes: int64(len(capsuleBytes)),
			Targets: []authTarget{{
				TargetGUID: formattedGUID, UpdateImageIndex: 0,
				UpdateHardwareInstance: ptrUint64(0), BSPVersion: "36.4.4",
			}},
		}},
		Budgets: authBudgets{
			MaxArtifactBytes: 1 << 30, MaxFmpItems: 64, MaxItemBytes: 1 << 29,
			MaxSignatureBytes: 1 << 15, MaxCertificates: 10, MaxAsn1Depth: 20,
			MaxAsn1Nodes: 200, MaxScratchBytes: 1 << 20, OpensslTimeoutSeconds: 30,
		},
	}
	manifestBytes, err := json.Marshal(manifest)
	require.NoError(t, err)
	manifestDigest := synthSHA256Prefixed(manifestBytes)

	trustDir := filepath.Join(root, "input", "trust")
	require.NoError(t, os.MkdirAll(trustDir, 0o755))
	artDir := filepath.Join(root, "input", "artifacts")
	require.NoError(t, os.MkdirAll(artDir, 0o755))
	verDir := filepath.Join(root, "verifier", "usr", "bin")
	require.NoError(t, os.MkdirAll(verDir, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "work"), 0o755))

	writeReadOnlyFixture(t, filepath.Join(root, "input", "trust", "auth-input.json"), manifestBytes)
	writeReadOnlyFixture(t, filepath.Join(root, "input", "trust", "qualification.json"), qualBytes)
	writeReadOnlyFixture(t, filepath.Join(trustDir, anchorFP+".der"), anchorDER)
	writeReadOnlyFixture(t, filepath.Join(artDir, canonicalName), capsuleBytes)

	// Copy real host openssl as staged verifier member.
	if data, err := os.ReadFile("/usr/bin/openssl"); err == nil { // #nosec G304 -- test fixture
		require.NoError(t, os.WriteFile(filepath.Join(verDir, "openssl"), data, 0o600))
		require.NoError(t, os.Chmod(filepath.Join(verDir, "openssl"), 0o555))
	}
	return &synthAuthRoot{
		RootDir: root, ManifestBytes: manifestBytes, ManifestDigest: manifestDigest,
		QualBytes: qualBytes, QualDigest: qualDigest,
		AnchorDER: anchorDER, AnchorFP: anchorFP,
		CapsuleBytes: capsuleBytes, CapsuleDigest: capsuleDigest,
		CapsuleCanonical: canonicalName, TargetGUID: formattedGUID,
		SelectionDigest: selectionDigest, HWInstance: 0,
	}
}

// --- Real integration test ---

// TestAuthCapsuleIntegration exercises the full auth verification pipeline
// through the actual LinuxPhaseExecutor.PreparePhase → Start → Wait path
// with genuinely built launcher and updater binaries and a real CMS-signed
// synthetic fixture. This test requires explicit opt-in.
//
// Prerequisites:
//   - Linux host with systemd system manager and cgroup v2
//   - FLIGHTCTL_TEST_PHASE_BOUNDARY=1 environment variable
//   - Running as root (uid 0)
//   - OpenSSL installed at /usr/bin/openssl
//   - go build available to compile launcher and updater binaries
//
// Run command:
//
//	sudo FLIGHTCTL_TEST_PHASE_BOUNDARY=1 go test ./updaters/nvidia/cmd/flightctl-nvidia-updater/ \
//	  -count=1 -timeout 120s -v -run TestAuthCapsuleIntegration
func TestAuthCapsuleIntegration(t *testing.T) {
	if os.Getenv("FLIGHTCTL_TEST_PHASE_BOUNDARY") != "1" {
		t.Skip("requires explicit privileged Linux boundary test (FLIGHTCTL_TEST_PHASE_BOUNDARY=1)")
	}
	require.Equal(t, 0, os.Geteuid(), "auth integration test must run as root")

	// Generate real CMS fixture.
	fixture := buildSynthCMSFixture(t)
	capsule := synthFmpCapsule(t, fixture.SignatureDER, fixture.Payload, fixture.MonotonicCount, 0)

	// Create execution root under /var/lib for systemd access.
	root, err := os.MkdirTemp("/var/lib", "flightctl-auth-integration-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	require.NoError(t, os.Chmod(root, 0o755))

	authRoot := buildSynthAuthRoot(t, root, fixture.CADER, fixture.CAFP, capsule)

	// Build genuine phase-launcher binary (CGO_ENABLED=0, same as Makefile L172).
	launcherBin := filepath.Join(root, "flightctl-phase-launcher")
	buildLauncher := exec.Command("go", "build", "-buildvcs=false", "-o", launcherBin, "./cmd/flightctl-phase-launcher")
	buildLauncher.Env = append(os.Environ(), "CGO_ENABLED=0")
	buildLauncher.Dir = filepath.Join(".", "..", "..", "..", "..")
	launcherOut, err := buildLauncher.CombinedOutput()
	require.NoError(t, err, "launcher build failed: %s", string(launcherOut))
	require.FileExists(t, launcherBin)

	// Build genuine updater binary.
	updaterBin := filepath.Join(root, "flightctl-nvidia-updater")
	buildUpdater := exec.Command("go", "build", "-buildvcs=false", "-o", updaterBin, ".")
	buildUpdater.Dir = "."
	updaterOut, err := buildUpdater.CombinedOutput()
	require.NoError(t, err, "updater build failed: %s", string(updaterOut))
	require.FileExists(t, updaterBin)

	// Build structurally coherent rev2 checkpoint matching accepted wire format.
	capsuleDigest := synthSHA256Prefixed(capsule)
	rev2Checkpoint := struct {
		Format    string `json:"format"`
		Selection struct {
			Artifacts []struct {
				Component    string `json:"component"`
				Version      string `json:"version"`
				ResourceGUID string `json:"resourceGuid"`
			} `json:"artifacts"`
		} `json:"selection"`
		Artifacts []struct {
			Role   string `json:"role"`
			Digest string `json:"digest"`
			Path   string `json:"path"`
			Bytes  int64  `json:"bytes"`
		} `json:"objects"`
		SelectionInputDigest string `json:"selectionInputDigest"`
		SourceIdentityDigest string `json:"sourceIdentityDigest"`
	}{
		Format: "nvidia-orin-selection/v1",
		Artifacts: []struct {
			Role   string `json:"role"`
			Digest string `json:"digest"`
			Path   string `json:"path"`
			Bytes  int64  `json:"bytes"`
		}{
			{Role: "payload", Digest: capsuleDigest, Path: authRoot.CapsuleCanonical, Bytes: int64(len(capsule))},
		},
		SelectionInputDigest: authRoot.SelectionDigest,
		SourceIdentityDigest: synthSHA256Prefixed([]byte("source-identity")),
	}
	rev2Checkpoint.Selection.Artifacts = []struct {
		Component    string `json:"component"`
		Version      string `json:"version"`
		ResourceGUID string `json:"resourceGuid"`
	}{
		{Component: "system", Version: "36.4.4", ResourceGUID: authRoot.TargetGUID},
	}
	checkpointBytes, err := json.Marshal(rev2Checkpoint)
	require.NoError(t, err)
	checkpointDigest := policy.Hash(checkpointBytes)

	// Build request identity.
	identity := requestIdentity{
		Protocol: 1, Action: "prepare",
		AuthenticatedOperation: true,
		AuthInputDigest:        authRoot.ManifestDigest,
		CheckpointRevision:     2,
		CheckpointFormat:       "nvidia-orin-selection/v1",
		CheckpointDigest:       checkpointDigest,
		SelectionInputDigest:   authRoot.SelectionDigest,
	}
	identityBytes, err := json.Marshal(identity)
	require.NoError(t, err)

	request := prepareRequest{
		Identity: identityBytes,
		Config:   []byte(`{}`),
		Checkpoint: &wireCheckpoint{
			Format: "nvidia-orin-selection/v1", Revision: 2,
			Bytes: checkpointBytes, Digest: checkpointDigest,
		},
	}
	requestBytes, err := json.Marshal(request)
	require.NoError(t, err)
	writeReadOnlyFixture(t, filepath.Join(root, "request.json"), requestBytes)

	// Get host namespace identity.
	hostNS, err := executer.CurrentHostPhaseNamespaceIdentity()
	require.NoError(t, err)
	agentNS, err := executer.CurrentPhaseNamespaceIdentity()
	require.NoError(t, err)
	require.Equal(t, hostNS, agentNS, "test must run in PID 1 namespace")

	// Prepare, start, wait — real executor, real binaries.
	spec := executer.PhaseExecSpec{
		RootDir: root, Entrypoint: "/flightctl-nvidia-updater",
		Args:         []string{"--protocol", "1", "--action", "prepare", "--request", "/request.json"},
		Auth:         &executer.PhaseAuthSpec{AuthInputRoot: root},
		WritableWork: true, LauncherPath: launcherBin, HostNamespaces: hostNS,
		Limits: executer.PhaseExecLimits{
			ResultBytes: 32768, StderrBytes: 4096, ScratchBytes: 1 << 20,
			MemoryBytes: 128 << 20, Processes: 32,
			Invocation: 30 * time.Second, Cleanup: 5 * time.Second,
		},
	}
	job, err := (&executer.LinuxPhaseExecutor{}).PreparePhase(t.Context(), spec)
	require.NoError(t, err, "PreparePhase must succeed")
	t.Cleanup(func() { require.NoError(t, job.Close()) })

	require.NoError(t, job.Start(t.Context()), "Start must succeed")

	out, waitErr := job.Wait(t.Context())
	require.NoError(t, waitErr, "Wait must not error — auth rejection is in result, not Wait error")
	require.Equal(t, 0, out.ExitCode, "updater must exit cleanly (exit 0)")
	require.NotEmpty(t, out.Result, "result must not be empty")

	// Parse and validate the result.
	var result prepareResult
	require.NoError(t, json.Unmarshal(out.Result, &result), "result must be valid JSON")
	require.Equal(t, "Checkpoint", result.Kind, "result kind must be Checkpoint for successful auth")
	require.NotNil(t, result.Checkpoint, "checkpoint must be present")
	require.Equal(t, int64(3), result.Checkpoint.Revision, "checkpoint must be rev3")
	require.Equal(t, "nvidia-orin-selection/v1", result.Checkpoint.Format)

	// Verify checkpoint digest independently.
	require.Equal(t, policy.Hash(result.Checkpoint.Bytes), result.Checkpoint.Digest)

	// Decode the rev3 receipt and verify exact evidence.
	var receipt authReceipt
	require.NoError(t, json.Unmarshal(result.Checkpoint.Bytes, &receipt))

	require.Equal(t, "synth-attempt-1", receipt.AttemptID)
	require.Equal(t, authRoot.SelectionDigest, receipt.SelectionDigest)
	require.Equal(t, authRoot.QualDigest, receipt.QualificationDigest)
	require.Equal(t, "synth-trust-fp", receipt.TrustContentFingerprint)
	require.Equal(t, "edk2-fmp-pkcs7-v1", receipt.Mode)
	require.Equal(t, "synth-verifier-identity", receipt.VerifierIdentity)

	// Exact anchor and signer fingerprints (independently computed).
	require.Contains(t, receipt.AnchorFingerprints, fixture.CAFP,
		"receipt must contain independently computed CA anchor fingerprint")
	require.Contains(t, receipt.SignerFingerprints, fixture.SignerFP,
		"receipt must contain independently computed signer fingerprint")
	require.NotEqual(t, fixture.CAFP, fixture.SignerFP,
		"CA and signer must be distinct in fixture")

	// Exact capsule/payload tuple.
	require.Len(t, receipt.CapsulesByDigest, 1)
	payloadSet, ok := receipt.CapsulesByDigest[capsuleDigest]
	require.True(t, ok, "receipt must contain capsule with digest %s", capsuleDigest)
	require.Len(t, payloadSet.Payloads, 1)
	p := payloadSet.Payloads[0]
	require.Equal(t, "system", p.Component)
	require.Equal(t, authRoot.TargetGUID, p.TargetGUID)
	require.Equal(t, uint8(0), p.UpdateImageIndex)
	require.NotNil(t, p.UpdateHardwareInstance)
	require.Equal(t, uint64(0), *p.UpdateHardwareInstance)
	require.Equal(t, "36.4.4", p.BSPVersion)
	require.Equal(t, fixture.CAFP, p.AnchorFingerprint)
	require.Contains(t, p.SignerFingerprints, fixture.SignerFP)

	// Content digest in the receipt is sha256 of AuthenticatedPayload only (not
	// payload+count), prefixed with "sha256:". Independently computed from fixture.
	expectedPayloadDigest := synthSHA256Prefixed(fixture.Payload)
	require.Equal(t, expectedPayloadDigest, p.ContentDigest,
		"payload content digest must match independently computed fixture payload digest")
}

// writeReadOnlyFixture writes data at 0600 then chmods to 0444 to satisfy
// gosec G306 while producing the required read-only test fixture mode.
func writeReadOnlyFixture(t *testing.T, path string, data []byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, data, 0o600))
	require.NoError(t, os.Chmod(path, 0o444))
}
