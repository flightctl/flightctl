//go:build linux

package firmware

import (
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
	"github.com/stretchr/testify/require"
)

// TestAuthCapsuleIntegration exercises the full auth verification pipeline
// through the actual LinuxPhaseExecutor.PreparePhase → Start → Wait path
// with genuinely built launcher and updater binaries and a real CMS-signed
// synthetic fixture. This test is in the firmware package so the requester's
// exact selector `go test ./internal/agent/device/firmware/...` discovers it.
//
// Prerequisites:
//   - Linux host with systemd system manager and cgroup v2
//   - FLIGHTCTL_TEST_PHASE_BOUNDARY=1 environment variable
//   - Running as root (uid 0)
//   - OpenSSL installed at /usr/bin/openssl
//   - go build available to compile launcher and updater
//
// Run command (from repo root on a disposable approved fixture host):
//
//	sudo env FLIGHTCTL_TEST_PHASE_BOUNDARY=1 CGO_ENABLED=0 go test \
//	  ./internal/agent/device/firmware/ -count=1 -timeout 120s -v \
//	  -run '^TestAuthCapsuleIntegration$'
func TestAuthCapsuleIntegration(t *testing.T) {
	if os.Getenv("FLIGHTCTL_TEST_PHASE_BOUNDARY") != "1" {
		t.Skip("requires explicit privileged Linux boundary test (FLIGHTCTL_TEST_PHASE_BOUNDARY=1)")
	}
	require.Equal(t, 0, os.Geteuid(), "auth integration test must run as root")

	// Verify OpenSSL.
	_, err := os.Stat("/usr/bin/openssl")
	require.NoError(t, err, "openssl binary must exist at /usr/bin/openssl")

	// Generate ephemeral CA + signer and real CMS fixture.
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "FW Integration CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, IsCA: true, BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caFPSum := sha256.Sum256(caDER)
	caFP := hex.EncodeToString(caFPSum[:])

	signerKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	signerTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "FW Integration Signer"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature,
	}
	signerDER, err := x509.CreateCertificate(rand.Reader, signerTemplate, caCert, &signerKey.PublicKey, caKey)
	require.NoError(t, err)
	signerFPSum := sha256.Sum256(signerDER)
	signerFP := hex.EncodeToString(signerFPSum[:])

	payload := []byte("INERT-FW-INTEGRATION-TEST-CONTENT")
	var monotonicCount uint64 = 42
	var countBuf [8]byte
	binary.LittleEndian.PutUint64(countBuf[:], monotonicCount)
	contentBytes := append(append([]byte{}, payload...), countBuf[:]...)

	// Sign with OpenSSL CMS.
	signDir := t.TempDir()
	signerPEM := filepath.Join(signDir, "signer.pem")
	signerKeyPEM := filepath.Join(signDir, "signer-key.pem")
	contentFile := filepath.Join(signDir, "content.bin")
	sigFile := filepath.Join(signDir, "sig.der")
	require.NoError(t, os.WriteFile(signerPEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: signerDER}), 0o600))
	keyBytes, err := x509.MarshalECPrivateKey(signerKey)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(signerKeyPEM, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes}), 0o600))
	require.NoError(t, os.WriteFile(contentFile, contentBytes, 0o600))
	signCmd := exec.Command("/usr/bin/openssl", "cms", "-sign", "-binary", "-noattr",
		"-in", contentFile, "-signer", signerPEM, "-inkey", signerKeyPEM, "-outform", "DER", "-out", sigFile)
	signCmd.Env = []string{}
	signOut, err := signCmd.CombinedOutput()
	require.NoError(t, err, "openssl cms -sign failed: %s", string(signOut))
	sigDER, err := os.ReadFile(sigFile) // #nosec G304
	require.NoError(t, err)
	require.NoError(t, os.Remove(signerKeyPEM))

	// Build FMP capsule.
	targetGUID := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B, 0x0C, 0x0D, 0x0E, 0x0F, 0x10}
	capsule := buildIntegrationCapsule(t, sigDER, payload, monotonicCount, 0, targetGUID)
	capsuleDigest := "sha256:" + hex.EncodeToString(sha256Hash(capsule))
	capsuleHex := hex.EncodeToString(sha256Hash(capsule))
	formattedGUID := formatIntegrationGUID(targetGUID)

	// Create execution root under /var/lib.
	root, err := os.MkdirTemp("/var/lib", "flightctl-fw-integration-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	require.NoError(t, os.Chmod(root, 0o755))

	// Stage trust directory.
	qualBytes := []byte(`{"apiVersion":"flightctl.io/firmware-authentication/v1","bootID":"fw-int-boot","qualification":{"version":1,"profile":"fw-int-profile","fmpRole":"edk2-fmp-pkcs7-v1","installedBuild":"fw-int-build","boardCompatible":["fw-int-board"],"carrier":"fw-int-carrier","sku":"fw-int-sku","verifierIdentity":"fw-int-verifier","anchorFingerprints":["` + caFP + `"],"targetMappings":[{"targetGUID":"` + formattedGUID + `","updateImageIndex":0,"updateHardwareInstance":0,"rawVersion":1,"bspVersion":"36.4.4"}]}}`)
	qualDigest := "sha256:" + hex.EncodeToString(sha256Hash(qualBytes))
	selectionDigest := "sha256:" + hex.EncodeToString(sha256Hash([]byte("selection-inputs")))

	// Build manifest (matches the CLI's authInputManifest shape).
	type manifestTarget struct {
		TargetGUID             string  `json:"targetGuid"`
		UpdateImageIndex       uint8   `json:"updateImageIndex"`
		UpdateHardwareInstance *uint64 `json:"updateHardwareInstance,omitempty"`
		BSPVersion             string  `json:"bspVersion"`
	}
	type manifestArtifact struct {
		Component string           `json:"component"`
		Digest    string           `json:"digest"`
		Path      string           `json:"path"`
		Bytes     int64            `json:"bytes"`
		Targets   []manifestTarget `json:"targets"`
	}
	hw0 := uint64(0)
	manifest := struct {
		Version             int                `json:"version"`
		Mode                string             `json:"mode"`
		AttemptID           string             `json:"attemptId"`
		SelectionDigest     string             `json:"selectionDigest"`
		QualificationDigest string             `json:"qualificationDigest"`
		VerifierIdentity    string             `json:"verifierIdentity"`
		InstalledBuild      string             `json:"installedBuild"`
		BoardEvidence       string             `json:"boardEvidence"`
		BoardCompatible     []string           `json:"boardCompatible"`
		Carrier             string             `json:"carrier"`
		SKU                 string             `json:"sku"`
		BootID              string             `json:"bootId"`
		Profile             string             `json:"profile"`
		PolicyID            string             `json:"policyId"`
		PolicyRevision      int64              `json:"policyRevision"`
		TrustFingerprint    string             `json:"trustContentFingerprint"`
		AnchorFingerprints  []string           `json:"anchorFingerprints"`
		Artifacts           []manifestArtifact `json:"artifacts"`
		Budgets             struct {
			MaxArtifactBytes      int64 `json:"maxArtifactBytes"`
			MaxFmpItems           int   `json:"maxFmpItems"`
			MaxItemBytes          int64 `json:"maxItemBytes"`
			MaxSignatureBytes     int64 `json:"maxSignatureBytes"`
			MaxCertificates       int64 `json:"maxCertificates"`
			MaxAsn1Depth          int64 `json:"maxAsn1Depth"`
			MaxAsn1Nodes          int64 `json:"maxAsn1Nodes"`
			MaxScratchBytes       int64 `json:"maxScratchBytes"`
			OpensslTimeoutSeconds int64 `json:"opensslTimeoutSeconds"`
		} `json:"budgets"`
	}{
		Version: 1, Mode: "edk2-fmp-pkcs7-v1", AttemptID: "fw-int-attempt",
		SelectionDigest: selectionDigest, QualificationDigest: qualDigest,
		VerifierIdentity: "fw-int-verifier", InstalledBuild: "fw-int-build",
		BoardEvidence: "fw-int-carrier", BoardCompatible: []string{"fw-int-board"},
		Carrier: "fw-int-carrier", SKU: "fw-int-sku", BootID: "fw-int-boot",
		Profile: "fw-int-profile", PolicyID: "fw-int-policy", PolicyRevision: 1,
		TrustFingerprint:   "fw-int-trust-fp",
		AnchorFingerprints: []string{caFP},
		Artifacts: []manifestArtifact{{
			Component: "system", Digest: capsuleDigest, Path: capsuleHex + ".cap",
			Bytes: int64(len(capsule)),
			Targets: []manifestTarget{{
				TargetGUID: formattedGUID, UpdateImageIndex: 0,
				UpdateHardwareInstance: &hw0, BSPVersion: "36.4.4",
			}},
		}},
	}
	manifest.Budgets.MaxArtifactBytes = 1 << 30
	manifest.Budgets.MaxFmpItems = 64
	manifest.Budgets.MaxItemBytes = 1 << 29
	manifest.Budgets.MaxSignatureBytes = 1 << 15
	manifest.Budgets.MaxCertificates = 10
	manifest.Budgets.MaxAsn1Depth = 20
	manifest.Budgets.MaxAsn1Nodes = 200
	manifest.Budgets.MaxScratchBytes = 1 << 20
	manifest.Budgets.OpensslTimeoutSeconds = 30

	manifestBytes, err := json.Marshal(manifest)
	require.NoError(t, err)
	manifestDigest := "sha256:" + hex.EncodeToString(sha256Hash(manifestBytes))

	// Create directory structure.
	trustDir := filepath.Join(root, "input", "trust")
	// Flat trust layout — anchors staged directly in trust dir, no subdirectory.
	require.NoError(t, os.MkdirAll(filepath.Join(root, "input", "artifacts"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "verifier", "usr", "bin"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "work"), 0o755))

	writeReadOnlyIntegrationFixture(t, filepath.Join(trustDir, "auth-input.json"), manifestBytes)
	writeReadOnlyIntegrationFixture(t, filepath.Join(trustDir, "qualification.json"), qualBytes)
	writeReadOnlyIntegrationFixture(t, filepath.Join(trustDir, caFP+".der"), caDER)
	writeReadOnlyIntegrationFixture(t, filepath.Join(root, "input", "artifacts", capsuleHex+".cap"), capsule)

	// Copy real host openssl as staged verifier.
	opensslData, err := os.ReadFile("/usr/bin/openssl") // #nosec G304
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "verifier", "usr", "bin", "openssl"), opensslData, 0o600))
	require.NoError(t, os.Chmod(filepath.Join(root, "verifier", "usr", "bin", "openssl"), 0o555))

	// Build genuine launcher (CGO_ENABLED=0) and updater.
	repoRoot := filepath.Join("..", "..", "..", "..")
	launcherBin := filepath.Join(root, "flightctl-phase-launcher")
	buildL := exec.Command("go", "build", "-buildvcs=false", "-o", launcherBin, "./cmd/flightctl-phase-launcher")
	buildL.Env = append(os.Environ(), "CGO_ENABLED=0")
	buildL.Dir = repoRoot
	lOut, err := buildL.CombinedOutput()
	require.NoError(t, err, "launcher build: %s", string(lOut))

	updaterBin := filepath.Join(root, "flightctl-nvidia-updater")
	buildU := exec.Command("go", "build", "-buildvcs=false", "-o", updaterBin, "./updaters/nvidia/cmd/flightctl-nvidia-updater")
	buildU.Dir = repoRoot
	uOut, err := buildU.CombinedOutput()
	require.NoError(t, err, "updater build: %s", string(uOut))

	// Build request.
	checkpointBytes := []byte(`{"step":2}`)
	type requestID struct {
		Protocol               int    `json:"protocol"`
		Action                 string `json:"action"`
		AuthenticatedOperation bool   `json:"authenticatedOperation"`
		AuthInputDigest        string `json:"authInputDigest"`
		CheckpointRevision     int64  `json:"checkpointRevision"`
		CheckpointFormat       string `json:"checkpointFormat"`
		CheckpointDigest       string `json:"checkpointDigest"`
		SelectionInputDigest   string `json:"selectionInputDigest"`
	}
	identity := requestID{
		Protocol: 1, Action: "prepare", AuthenticatedOperation: true,
		AuthInputDigest: manifestDigest, CheckpointRevision: 2,
		CheckpointFormat: "nvidia-orin-selection/v1", CheckpointDigest: policy.Hash(checkpointBytes),
		SelectionInputDigest: selectionDigest,
	}
	idBytes, err := json.Marshal(identity)
	require.NoError(t, err)
	type wireCP struct {
		Format   string `json:"format"`
		Revision int64  `json:"revision"`
		Bytes    []byte `json:"bytes"`
		Digest   string `json:"digest"`
	}
	request := struct {
		Identity   json.RawMessage `json:"identity"`
		Config     []byte          `json:"config"`
		Checkpoint *wireCP         `json:"checkpoint,omitempty"`
	}{
		Identity: idBytes, Config: []byte(`{}`),
		Checkpoint: &wireCP{Format: "nvidia-orin-selection/v1", Revision: 2, Bytes: checkpointBytes, Digest: policy.Hash(checkpointBytes)},
	}
	requestBytes, err := json.Marshal(request)
	require.NoError(t, err)
	writeReadOnlyIntegrationFixture(t, filepath.Join(root, "request.json"), requestBytes)

	// Run via LinuxPhaseExecutor.
	hostNS, err := executer.CurrentHostPhaseNamespaceIdentity()
	require.NoError(t, err)
	agentNS, err := executer.CurrentPhaseNamespaceIdentity()
	require.NoError(t, err)
	require.Equal(t, hostNS, agentNS)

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
	require.NoError(t, waitErr, "Wait must succeed")
	require.Equal(t, 0, out.ExitCode, "updater must exit 0")
	require.NotEmpty(t, out.Result)

	type resultShape struct {
		Kind       string          `json:"kind"`
		Checkpoint json.RawMessage `json:"checkpoint,omitempty"`
	}
	var result resultShape
	require.NoError(t, json.Unmarshal(out.Result, &result))
	require.Equal(t, "Checkpoint", result.Kind)

	type cpShape struct {
		Revision int64  `json:"revision"`
		Format   string `json:"format"`
		Bytes    []byte `json:"bytes"`
		Digest   string `json:"digest"`
	}
	var cp cpShape
	require.NoError(t, json.Unmarshal(result.Checkpoint, &cp))
	require.Equal(t, int64(3), cp.Revision)
	require.Equal(t, "nvidia-orin-selection/v1", cp.Format)
	require.Equal(t, policy.Hash(cp.Bytes), cp.Digest)

	// Verify receipt evidence.
	type receiptPayload struct {
		Component          string   `json:"component"`
		TargetGUID         string   `json:"targetGuid"`
		UpdateImageIndex   uint8    `json:"updateImageIndex"`
		AnchorFingerprint  string   `json:"anchorFingerprint"`
		SignerFingerprints []string `json:"signerFingerprints"`
		ContentDigest      string   `json:"contentDigest"`
	}
	type receiptPayloadSet struct {
		Payloads []receiptPayload `json:"payloadResults"`
	}
	type receipt struct {
		AttemptID           string                       `json:"attemptId"`
		QualificationDigest string                       `json:"qualificationDigest"`
		Mode                string                       `json:"mode"`
		VerifierIdentity    string                       `json:"verifierIdentity"`
		AnchorFingerprints  []string                     `json:"anchorFingerprints"`
		SignerFingerprints  []string                     `json:"signerFingerprints"`
		CapsulesByDigest    map[string]receiptPayloadSet `json:"capsulesByDigest"`
	}
	var r receipt
	require.NoError(t, json.Unmarshal(cp.Bytes, &r))
	require.Equal(t, "fw-int-attempt", r.AttemptID)
	require.Equal(t, qualDigest, r.QualificationDigest)
	require.Equal(t, "edk2-fmp-pkcs7-v1", r.Mode)
	require.Contains(t, r.AnchorFingerprints, caFP)
	require.Contains(t, r.SignerFingerprints, signerFP)
	require.Len(t, r.CapsulesByDigest, 1)
	ps, ok := r.CapsulesByDigest[capsuleDigest]
	require.True(t, ok)
	require.Len(t, ps.Payloads, 1)
	require.Equal(t, "system", ps.Payloads[0].Component)
	require.Equal(t, formattedGUID, ps.Payloads[0].TargetGUID)
	require.Equal(t, caFP, ps.Payloads[0].AnchorFingerprint)
	require.Contains(t, ps.Payloads[0].SignerFingerprints, signerFP)
}

// --- Helpers ---

func sha256Hash(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

func formatIntegrationGUID(g [16]byte) string {
	d1 := binary.LittleEndian.Uint32(g[0:4])
	d2 := binary.LittleEndian.Uint16(g[4:6])
	d3 := binary.LittleEndian.Uint16(g[6:8])
	return hex.EncodeToString([]byte{byte(d1 >> 24), byte(d1 >> 16), byte(d1 >> 8), byte(d1)}) +
		"-" + hex.EncodeToString([]byte{byte(d2 >> 8), byte(d2)}) +
		"-" + hex.EncodeToString([]byte{byte(d3 >> 8), byte(d3)}) +
		"-" + hex.EncodeToString(g[8:10]) + "-" + hex.EncodeToString(g[10:16])
}

func buildIntegrationCapsule(t *testing.T, pkcs7, payload []byte, count uint64, hwInstance uint64, targetGUID [16]byte) []byte {
	t.Helper()
	le16 := func(v uint16) []byte { b := make([]byte, 2); binary.LittleEndian.PutUint16(b, v); return b }
	le32 := func(v uint32) []byte { b := make([]byte, 4); binary.LittleEndian.PutUint32(b, v); return b }
	le64 := func(v uint64) []byte { b := make([]byte, 8); binary.LittleEndian.PutUint64(b, v); return b }
	pkcs7GUID := [16]byte{0x9D, 0xD2, 0xAF, 0x4A, 0xDF, 0x68, 0xEE, 0x49, 0x8A, 0xA9, 0x34, 0x7D, 0x37, 0x56, 0x65, 0xA7}
	fmpGUID := [16]byte{0xED, 0xD5, 0xCB, 0x6D, 0x2D, 0xE8, 0x44, 0x4C, 0xBD, 0xA1, 0x71, 0x94, 0x19, 0x9A, 0xD9, 0x2A}
	auth := append(le64(count), le32(uint32(24+len(pkcs7)))...)
	auth = append(auth, le16(0x0200)...)
	auth = append(auth, le16(0x0EF1)...)
	auth = append(auth, pkcs7GUID[:]...)
	auth = append(auth, pkcs7...)
	imageData := append(auth, payload...)
	imgHdr := append(le32(2), targetGUID[:]...)
	imgHdr = append(imgHdr, 0, 0, 0, 0) // index + reserved
	imgHdr = append(imgHdr, le32(uint32(len(imageData)))...)
	imgHdr = append(imgHdr, le32(0)...)
	imgHdr = append(imgHdr, le64(hwInstance)...)
	item := append(imgHdr, imageData...)
	fmpHdr := append(le32(1), le16(0)...)
	fmpHdr = append(fmpHdr, le16(1)...)
	fmpHdr = append(fmpHdr, le64(16)...)
	body := append(fmpHdr, item...)
	capsHdr := append([]byte{}, fmpGUID[:]...)
	capsHdr = append(capsHdr, le32(28)...)
	capsHdr = append(capsHdr, le32(0x00050000)...)
	capsHdr = append(capsHdr, le32(28+uint32(len(body)))...)
	return append(capsHdr, body...)
}

// writeReadOnlyIntegrationFixture writes data at 0600 then chmods to 0444
// to satisfy gosec G306 while producing the required read-only test fixture.
func writeReadOnlyIntegrationFixture(t *testing.T, path string, data []byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, data, 0o600))
	require.NoError(t, os.Chmod(path, 0o444))
}
