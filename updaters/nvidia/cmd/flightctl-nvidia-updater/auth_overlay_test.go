//go:build linux

package main

import (
	"bytes"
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
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/updaters/nvidia"
	"github.com/stretchr/testify/require"
)

// fixtureOverlayReader decodes container revision, member revision, member path
// and member offset/length from physically encoded fields in the authenticated
// payload. The fixture encoding is: 4 bytes container rev (LE) + 4 bytes member
// rev (LE) + 1 byte path length + path bytes + member bytes (remaining).
// This reader parses from the payload bytes, not from struct fields.
type fixtureOverlayReader struct {
	calls       int
	lastPayload []byte
}

// pathTamperingReader wraps a fixtureOverlayReader and overrides the MemberPath
// in the returned desc to simulate a signed member that reports a different path
// than the approved binding expects.
type pathTamperingReader struct {
	inner        *fixtureOverlayReader
	overridePath string
}

func (r *pathTamperingReader) ReadItem(payload []byte) (overlayMemberDesc, error) {
	desc, err := r.inner.ReadItem(payload)
	if err != nil {
		return desc, err
	}
	desc.MemberPath = r.overridePath
	return desc, nil
}

func (r *fixtureOverlayReader) ReadItem(payload []byte) (overlayMemberDesc, error) {
	r.calls++
	r.lastPayload = append([]byte{}, payload...)
	if len(payload) < 2 {
		return overlayMemberDesc{}, errors.New("payload too small for fixture encoding")
	}
	// Decode name
	nameLen := int(payload[0])
	if 1+nameLen+9 > len(payload) {
		return overlayMemberDesc{}, errors.New("name length exceeds payload")
	}
	name := string(payload[1 : 1+nameLen])
	off := 1 + nameLen
	containerRev := binary.LittleEndian.Uint32(payload[off : off+4])
	memberRev := binary.LittleEndian.Uint32(payload[off+4 : off+8])
	pathLen := int(payload[off+8])
	if off+9+pathLen > len(payload) {
		return overlayMemberDesc{}, errors.New("path length exceeds payload")
	}
	memberPath := string(payload[off+9 : off+9+pathLen])
	memberOffset := off + 9 + pathLen
	memberLength := len(payload) - memberOffset
	if memberLength <= 0 {
		return overlayMemberDesc{}, errors.New("no member bytes")
	}
	return overlayMemberDesc{
		Name:                    name,
		SignedContainerRevision: containerRev,
		MemberRevision:          memberRev,
		MemberPath:              memberPath,
		Offset:                  memberOffset,
		Length:                  memberLength,
	}, nil
}

// encodeFixturePayload builds an authenticated payload with physically encoded
// overlay name, container revision, member revision, member path and member bytes.
// A leading prefix ensures the member is distinct from the whole payload.
func encodeFixturePayload(name string, containerRev, memberRev uint32, memberPath string, memberBytes []byte) []byte {
	var buf []byte
	buf = append(buf, byte(len(name)))
	buf = append(buf, []byte(name)...)
	var rev [4]byte
	binary.LittleEndian.PutUint32(rev[:], containerRev)
	buf = append(buf, rev[:]...)
	binary.LittleEndian.PutUint32(rev[:], memberRev)
	buf = append(buf, rev[:]...)
	buf = append(buf, byte(len(memberPath)))
	buf = append(buf, []byte(memberPath)...)
	buf = append(buf, memberBytes...)
	return buf
}

func overlayDigestHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func buildFmpCapsuleBytes(t *testing.T, pkcs7, payload []byte, count uint64, hwInstance uint64, targetGUID [16]byte) []byte {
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
	imgHdr = append(imgHdr, 0, 0, 0, 0)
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

// buildOverlayFixture creates a CMS-signed inert payload with physically
// encoded revision/member fields and writes all required auth files.
func buildOverlayFixture(t *testing.T, containerRev, memberRev uint32, memberPath string, memberBytes []byte, monotonicCount uint64) (root string, capsuleDigest, anchorFP, formattedGUID, memberDigest string) {
	t.Helper()

	payload := encodeFixturePayload("carrier-dtbo", containerRev, memberRev, memberPath, memberBytes)

	// Generate CA + CMS signature
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Overlay CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageCertSign, IsCA: true, BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caFP := overlayDigestHex(caDER)

	var countBuf [8]byte
	binary.LittleEndian.PutUint64(countBuf[:], monotonicCount)
	content := append(append([]byte{}, payload...), countBuf[:]...)
	dir := t.TempDir()
	sPEM := filepath.Join(dir, "signer.pem")
	sKeyPEM := filepath.Join(dir, "signer-key.pem")
	cFile := filepath.Join(dir, "content.bin")
	sFile := filepath.Join(dir, "sig.der")
	require.NoError(t, os.WriteFile(sPEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600))
	kBytes, err := x509.MarshalECPrivateKey(caKey)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(sKeyPEM, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kBytes}), 0o600))
	require.NoError(t, os.WriteFile(cFile, content, 0o600))
	cmd := exec.Command("/usr/bin/openssl", "cms", "-sign", "-binary", "-noattr",
		"-in", cFile, "-signer", sPEM, "-inkey", sKeyPEM, "-outform", "DER", "-out", sFile)
	cmd.Env = []string{}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "openssl: %s", string(out))
	sigDER, err := os.ReadFile(sFile) // #nosec G304
	require.NoError(t, err)
	_ = os.Remove(sKeyPEM)

	targetGUID := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B, 0x0C, 0x0D, 0x0E, 0x0F, 0x10}
	capsule := buildFmpCapsuleBytes(t, sigDER, payload, monotonicCount, 0, targetGUID)
	cDigest := policy.Hash(capsule)
	cHex := overlayDigestHex(capsule)
	fGUID := nvidia.FormatGUID(targetGUID)

	root = t.TempDir()
	trustDir := filepath.Join(root, "trust")
	artDir := filepath.Join(root, "artifacts")
	require.NoError(t, os.MkdirAll(trustDir, 0o755))
	require.NoError(t, os.MkdirAll(artDir, 0o755))

	require.NoError(t, os.WriteFile(filepath.Join(artDir, cHex+".cap"), capsule, 0o600))
	require.NoError(t, os.Chmod(filepath.Join(artDir, cHex+".cap"), 0o444))
	require.NoError(t, os.WriteFile(filepath.Join(trustDir, caFP+".der"), caDER, 0o600))
	require.NoError(t, os.Chmod(filepath.Join(trustDir, caFP+".der"), 0o444))

	// Base qualification without overlay locators; setupOverlayExecute adds them
	// when it writes the manifest and qualification together.
	qualBytes := []byte(`{"apiVersion":"flightctl.io/firmware-authentication/v1","bootID":"overlay-test-boot","qualification":{"version":1,"profile":"overlay-test","fmpRole":"edk2-fmp-pkcs7-v1","installedBuild":"overlay-build","boardCompatible":["overlay-board"],"carrier":"overlay-carrier","sku":"overlay-sku","verifierIdentity":"overlay-verifier","anchorFingerprints":["` + caFP + `"],"targetMappings":[{"targetGUID":"` + fGUID + `","updateImageIndex":0,"updateHardwareInstance":0,"rawVersion":1,"bspVersion":"36.4.4"}]}}`)
	qualDigest := policy.Hash(qualBytes)
	require.NoError(t, os.WriteFile(filepath.Join(trustDir, "qualification.json"), qualBytes, 0o600))
	require.NoError(t, os.Chmod(filepath.Join(trustDir, "qualification.json"), 0o444))

	mSum := sha256.Sum256(memberBytes)
	mDigest := "sha256:" + hex.EncodeToString(mSum[:])

	hw0 := uint64(0)
	manifest := authInputManifest{
		Version: 1, Mode: "edk2-fmp-pkcs7-v1", AttemptID: "overlay-test",
		SelectionDigest: policy.Hash([]byte("selection")), QualificationDigest: qualDigest,
		VerifierIdentity: "overlay-verifier", InstalledBuild: "overlay-build",
		BoardEvidence: "overlay-carrier", BoardCompatible: []string{"overlay-board"},
		Carrier: "overlay-carrier", SKU: "overlay-sku", BootID: "overlay-test-boot",
		Profile: "overlay-test", PolicyID: "overlay-policy", PolicyRevision: 1,
		TrustFingerprint: "overlay-trust-fp", AnchorFingerprints: []string{caFP},
		Artifacts: []authArtifact{{
			Component: "system", Digest: cDigest, Path: cHex + ".cap",
			Bytes: int64(len(capsule)),
			Targets: []authTarget{{
				TargetGUID: fGUID, UpdateImageIndex: 0,
				UpdateHardwareInstance: &hw0, BSPVersion: "36.4.4",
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
	require.NoError(t, os.WriteFile(filepath.Join(trustDir, "auth-input.json"), manifestBytes, 0o600))
	require.NoError(t, os.Chmod(filepath.Join(trustDir, "auth-input.json"), 0o444))

	return root, cDigest, caFP, fGUID, mDigest
}

// setupOverlayExecute creates a complete execute() environment with overlay requirements.
func setupOverlayExecute(t *testing.T, sharedRoot, dir string, payloadRevision uint32, overlayExpectedDigest string) authExecution {
	t.Helper()
	trustDir := filepath.Join(dir, "trust")
	artDir := filepath.Join(dir, "artifacts")
	require.NoError(t, os.MkdirAll(trustDir, 0o755))
	require.NoError(t, os.MkdirAll(artDir, 0o755))

	copyFile(t, filepath.Join(sharedRoot, "trust", "qualification.json"), filepath.Join(trustDir, "qualification.json"))
	entries, _ := os.ReadDir(filepath.Join(sharedRoot, "trust"))
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".der" {
			copyFile(t, filepath.Join(sharedRoot, "trust", e.Name()), filepath.Join(trustDir, e.Name()))
		}
	}
	artEntries, _ := os.ReadDir(filepath.Join(sharedRoot, "artifacts"))
	for _, e := range artEntries {
		copyFile(t, filepath.Join(sharedRoot, "artifacts", e.Name()), filepath.Join(artDir, e.Name()))
	}

	baseManifest, err := os.ReadFile(filepath.Join(sharedRoot, "trust", "auth-input.json"))
	require.NoError(t, err)
	var manifest authInputManifest
	require.NoError(t, json.Unmarshal(baseManifest, &manifest))

	if overlayExpectedDigest != "" {
		capsuleDigest := manifest.Artifacts[0].Digest
		targetGUID := manifest.Artifacts[0].Targets[0].TargetGUID
		hw0 := uint64(0)
		idx0 := uint8(0)
		manifest.OverlayRequirements = []authOverlayWire{{
			Name: "carrier-dtbo", Component: "system",
			CapsuleDigest: capsuleDigest, TargetGUID: targetGUID,
			UpdateImageIndex: &idx0, UpdateHardwareInstance: &hw0,
			PayloadRevision: &payloadRevision,
			MemberPath:      "overlay.dtbo", Format: "test-synth",
			ExpectedDigest: overlayExpectedDigest,
		}}
		// Rebuild qualification with matching overlay locators so
		// compareOverlayApproval can verify manifest-vs-approval agreement.
		require.NoError(t, os.Chmod(filepath.Join(trustDir, "qualification.json"), 0o600))
		qualOld, err := os.ReadFile(filepath.Join(trustDir, "qualification.json"))
		require.NoError(t, err)
		// Insert overlayLocators before the closing }} of the inner qualification.
		qualStr := string(qualOld)
		locatorJSON := fmt.Sprintf(`,"overlayLocators":[{"name":"carrier-dtbo","component":"system","format":"test-synth","capsuleDigest":"%s","targetGUID":"%s","updateImageIndex":0,"updateHardwareInstance":0,"memberPath":"overlay.dtbo","payloadRevision":%d,"expectedDigest":"%s"}]`, capsuleDigest, targetGUID, payloadRevision, overlayExpectedDigest)
		// Find the last "}}" and insert before it.
		idx := strings.LastIndex(qualStr, "}}")
		qualStr = qualStr[:idx] + locatorJSON + qualStr[idx:]
		qualDigest := policy.Hash([]byte(qualStr))
		require.NoError(t, os.WriteFile(filepath.Join(trustDir, "qualification.json"), []byte(qualStr), 0o600))
		require.NoError(t, os.Chmod(filepath.Join(trustDir, "qualification.json"), 0o444))
		manifest.QualificationDigest = qualDigest
	}

	manifestBytes, err := json.Marshal(manifest)
	require.NoError(t, err)
	_ = os.Chmod(filepath.Join(trustDir, "auth-input.json"), 0o600) // may not exist yet
	require.NoError(t, os.WriteFile(filepath.Join(trustDir, "auth-input.json"), manifestBytes, 0o600))
	require.NoError(t, os.Chmod(filepath.Join(trustDir, "auth-input.json"), 0o444))

	cpBytes := []byte(`{"step":2}`)
	reqBytes := buildExecuteRequest(t, policy.Hash(manifestBytes), manifest.SelectionDigest, policy.Hash(cpBytes))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "request.json"), reqBytes, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "profile.json"), []byte(`{}`), 0o600))

	return authExecution{
		paths: authPaths{
			manifest:      filepath.Join(trustDir, "auth-input.json"),
			qualification: filepath.Join(trustDir, "qualification.json"),
			anchorDir:     trustDir,
			artifactDir:   artDir,
			verifierSSL:   "/usr/bin/openssl",
			scratchDir:    t.TempDir(),
		},
	}
}

func buildExecuteRequest(t *testing.T, manifestDigest, selectionDigest, checkpointDigest string) []byte {
	t.Helper()
	identity := requestIdentity{
		Protocol: 1, Action: "prepare",
		AuthenticatedOperation: true,
		AuthInputDigest:        manifestDigest,
		CheckpointRevision:     2,
		CheckpointFormat:       "nvidia-orin-selection/v1",
		CheckpointDigest:       checkpointDigest,
		SelectionInputDigest:   selectionDigest,
	}
	idBytes, err := json.Marshal(identity)
	require.NoError(t, err)
	cpBytes := []byte(`{"step":2}`)
	request := prepareRequest{
		Identity: idBytes, Config: []byte(`{}`),
		Checkpoint: &wireCheckpoint{
			Format: "nvidia-orin-selection/v1", Revision: 2,
			Bytes: cpBytes, Digest: policy.Hash(cpBytes),
		},
	}
	raw, err := json.Marshal(request)
	require.NoError(t, err)
	return raw
}

func TestExecuteOverlayAdmission(t *testing.T) {
	memberBytes := []byte("OVERLAY-MEMBER-BYTES-CARRIER-DTBO-00")
	var containerRev uint32 = 7777
	var memberRev uint32 = 7777 // must equal containerRev
	memberPath := "overlay.dtbo"
	var monotonicCount uint64 = 42

	root, capsuleDigest, _, formattedGUID, memberDigest := buildOverlayFixture(
		t, containerRev, memberRev, memberPath, memberBytes, monotonicCount)
	_ = capsuleDigest
	_ = formattedGUID

	t.Run("When overlay digest matches approved it should return Checkpoint with one hash call", func(t *testing.T) {
		dir := t.TempDir()
		reader := &fixtureOverlayReader{}
		var hashCalls int
		var capturedMember []byte
		auth := setupOverlayExecute(t, root, dir, containerRev, memberDigest)
		auth.readers = map[string]overlayReader{"test-synth": reader}
		auth.hashOverlay = func(data []byte) [sha256.Size]byte {
			hashCalls++
			capturedMember = append([]byte{}, data...)
			return sha256.Sum256(data)
		}
		var capturedErr error
		auth.observeAuthErr = func(err error) { capturedErr = err }

		var output bytes.Buffer
		err := execute(filepath.Join(dir, "request.json"), filepath.Join(dir, "profile.json"), nil, &output, dir, auth)
		require.NoError(t, err)

		var result prepareResult
		require.NoError(t, json.Unmarshal(output.Bytes(), &result))
		if result.Kind != "Checkpoint" && capturedErr != nil {
			t.Logf("POSITIVE DETAIL: capturedErr=%q", capturedErr.Error())
		}
		require.Equal(t, "Checkpoint", result.Kind)
		require.NotNil(t, result.Checkpoint)
		require.Equal(t, int64(3), result.Checkpoint.Revision)
		require.Equal(t, 1, hashCalls, "hash must be called exactly once")
		require.Equal(t, memberBytes, capturedMember, "hash must receive exact member bytes")
		require.NotEqual(t, reader.lastPayload, capturedMember, "member must differ from whole payload")
		require.Equal(t, 1, reader.calls, "reader called once")
		require.Nil(t, capturedErr)

		// Verify overlay evidence is recorded in the rev3 receipt.
		var receipt authReceipt
		require.NoError(t, json.Unmarshal(result.Checkpoint.Bytes, &receipt))
		require.Len(t, receipt.OverlayEvidence, 1, "positive overlay must record evidence")
		ov := receipt.OverlayEvidence[0]
		require.Equal(t, "carrier-dtbo", ov.Name)
		require.Equal(t, "overlay.dtbo", ov.MemberPath)
		require.Equal(t, memberDigest, ov.MemberDigest, "receipt must carry actual derived digest")
		require.Equal(t, containerRev, ov.SignedRevision)
	})

	t.Run("When overlay digest mismatches it should return Failed with ErrOverlayDigestMismatch and one hash", func(t *testing.T) {
		dir := t.TempDir()
		wrongDigest := "sha256:" + overlayDigestHex([]byte("WRONG-BYTES"))
		reader := &fixtureOverlayReader{}
		var hashCalls int
		auth := setupOverlayExecute(t, root, dir, containerRev, wrongDigest)
		auth.readers = map[string]overlayReader{"test-synth": reader}
		auth.hashOverlay = func(data []byte) [sha256.Size]byte {
			hashCalls++
			return sha256.Sum256(data)
		}
		var capturedErr error
		auth.observeAuthErr = func(err error) { capturedErr = err }

		var output bytes.Buffer
		err := execute(filepath.Join(dir, "request.json"), filepath.Join(dir, "profile.json"), nil, &output, dir, auth)
		require.NoError(t, err)

		var result prepareResult
		require.NoError(t, json.Unmarshal(output.Bytes(), &result))
		require.Equal(t, "Failed", result.Kind)
		require.Equal(t, "TrustPrerequisiteMissing", result.Evidence.Reason)
		require.Nil(t, result.Checkpoint)
		require.Equal(t, 1, hashCalls, "hash called once before mismatch")
		require.True(t, errors.Is(capturedErr, ErrOverlayDigestMismatch),
			"internal error must be ErrOverlayDigestMismatch, got: %v", capturedErr)
	})

	t.Run("When overlay references missing target it should fail with zero hash calls", func(t *testing.T) {
		dir := t.TempDir()
		reader := &fixtureOverlayReader{}
		var hashCalls int
		auth := setupOverlayExecute(t, root, dir, containerRev, memberDigest)
		// Override overlay requirement to reference a nonexistent target GUID
		trustDir := filepath.Join(dir, "trust")
		mBytes, err := os.ReadFile(filepath.Join(trustDir, "auth-input.json"))
		require.NoError(t, err)
		var manifest authInputManifest
		require.NoError(t, json.Unmarshal(mBytes, &manifest))
		manifest.OverlayRequirements[0].TargetGUID = "nonexistent-guid-0000"
		badIdx := uint8(99)
		manifest.OverlayRequirements[0].UpdateImageIndex = &badIdx
		newM, err := json.Marshal(manifest)
		require.NoError(t, err)
		require.NoError(t, os.Chmod(filepath.Join(trustDir, "auth-input.json"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(trustDir, "auth-input.json"), newM, 0o600))
		require.NoError(t, os.Chmod(filepath.Join(trustDir, "auth-input.json"), 0o444))
		// Update request with new manifest digest
		reqBytes := buildExecuteRequest(t, policy.Hash(newM), manifest.SelectionDigest, policy.Hash([]byte(`{"step":2}`)))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "request.json"), reqBytes, 0o600))

		auth.readers = map[string]overlayReader{"test-synth": reader}
		auth.hashOverlay = func(data []byte) [sha256.Size]byte { hashCalls++; return sha256.Sum256(data) }

		var output bytes.Buffer
		err = execute(filepath.Join(dir, "request.json"), filepath.Join(dir, "profile.json"), nil, &output, dir, auth)
		require.NoError(t, err)

		var result prepareResult
		require.NoError(t, json.Unmarshal(output.Bytes(), &result))
		require.Equal(t, "Failed", result.Kind)
		require.Equal(t, "TrustPrerequisiteMissing", result.Evidence.Reason)
		require.Equal(t, 0, hashCalls, "no hash when target missing")
	})

	t.Run("When reader reports wrong signed revision it should fail with zero hash calls", func(t *testing.T) {
		dir := t.TempDir()
		// Use a different containerRev in the fixture encoding so the reader
		// reports a revision that doesn't match the expected one.
		wrongPayload := encodeFixturePayload("carrier-dtbo", 999, 999, memberPath, memberBytes)
		_ = wrongPayload // We can't use a different fixture for the capsule already built
		// Instead, use the existing fixture but set expected revision different
		reader := &fixtureOverlayReader{} // will decode containerRev=7777 from fixture bytes
		var hashCalls int
		auth := setupOverlayExecute(t, root, dir, 999, memberDigest) // expect rev 999 but fixture has 7777
		auth.readers = map[string]overlayReader{"test-synth": reader}
		auth.hashOverlay = func(data []byte) [sha256.Size]byte { hashCalls++; return sha256.Sum256(data) }

		var output bytes.Buffer
		err := execute(filepath.Join(dir, "request.json"), filepath.Join(dir, "profile.json"), nil, &output, dir, auth)
		require.NoError(t, err)

		var result prepareResult
		require.NoError(t, json.Unmarshal(output.Bytes(), &result))
		require.Equal(t, "Failed", result.Kind)
		require.Equal(t, "TrustPrerequisiteMissing", result.Evidence.Reason)
		// The manifest and approval revisions both say 999, so approval passes.
		// The reader IS called and returns containerRev=7777 from the fixture bytes.
		// The verifier detects 7777 != 999 and rejects AFTER reading but BEFORE hashing.
		require.Equal(t, 1, reader.calls, "reader called to observe signed revision")
		require.Equal(t, 0, hashCalls, "no hash when reader-observed revision mismatches")
	})

	t.Run("When manifest overlay identity disagrees with approval it should fail with zero reader and zero hash", func(t *testing.T) {
		dir := t.TempDir()
		reader := &fixtureOverlayReader{}
		var hashCalls int
		auth := setupOverlayExecute(t, root, dir, containerRev, memberDigest)
		// Tamper manifest overlay Component to disagree with qualification's approved binding.
		trustDir := filepath.Join(dir, "trust")
		mBytes, err := os.ReadFile(filepath.Join(trustDir, "auth-input.json"))
		require.NoError(t, err)
		var manifest authInputManifest
		require.NoError(t, json.Unmarshal(mBytes, &manifest))
		require.NotEmpty(t, manifest.OverlayRequirements, "setup must produce overlay")
		manifest.OverlayRequirements[0].Component = "tampered-component"
		newM, err := json.Marshal(manifest)
		require.NoError(t, err)
		require.NoError(t, os.Chmod(filepath.Join(trustDir, "auth-input.json"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(trustDir, "auth-input.json"), newM, 0o600))
		require.NoError(t, os.Chmod(filepath.Join(trustDir, "auth-input.json"), 0o444))
		reqBytes := buildExecuteRequest(t, policy.Hash(newM), manifest.SelectionDigest, policy.Hash([]byte(`{"step":2}`)))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "request.json"), reqBytes, 0o600))

		auth.readers = map[string]overlayReader{"test-synth": reader}
		auth.hashOverlay = func(data []byte) [sha256.Size]byte { hashCalls++; return sha256.Sum256(data) }

		var output bytes.Buffer
		err = execute(filepath.Join(dir, "request.json"), filepath.Join(dir, "profile.json"), nil, &output, dir, auth)
		require.NoError(t, err)

		var result prepareResult
		require.NoError(t, json.Unmarshal(output.Bytes(), &result))
		require.Equal(t, "Failed", result.Kind)
		require.Equal(t, "TrustPrerequisiteMissing", result.Evidence.Reason)
		require.Equal(t, 0, reader.calls, "reader must not run when approval mismatches")
		require.Equal(t, 0, hashCalls, "hash must not run when approval mismatches")
	})

	t.Run("When reader observed member path differs from approved it should fail with reader but no hash", func(t *testing.T) {
		dir := t.TempDir()
		// Use a reader that returns a different MemberPath than expected.
		wrongPathReader := &pathTamperingReader{inner: &fixtureOverlayReader{}, overridePath: "wrong/path.dtbo"}
		var hashCalls int
		auth := setupOverlayExecute(t, root, dir, containerRev, memberDigest)
		auth.readers = map[string]overlayReader{"test-synth": wrongPathReader}
		auth.hashOverlay = func(data []byte) [sha256.Size]byte { hashCalls++; return sha256.Sum256(data) }

		var output bytes.Buffer
		err := execute(filepath.Join(dir, "request.json"), filepath.Join(dir, "profile.json"), nil, &output, dir, auth)
		require.NoError(t, err)

		var result prepareResult
		require.NoError(t, json.Unmarshal(output.Bytes(), &result))
		require.Equal(t, "Failed", result.Kind)
		require.Equal(t, "TrustPrerequisiteMissing", result.Evidence.Reason)
		require.Equal(t, 1, wrongPathReader.inner.calls, "reader must be called to observe signed path")
		require.Equal(t, 0, hashCalls, "no hash when reader-observed path mismatches approved")
	})

	t.Run("When no overlay requirements exist behavior is unchanged", func(t *testing.T) {
		dir := t.TempDir()
		auth := setupOverlayExecute(t, root, dir, 0, "") // no overlay requirements

		var output bytes.Buffer
		err := execute(filepath.Join(dir, "request.json"), filepath.Join(dir, "profile.json"), nil, &output, dir, auth)
		require.NoError(t, err)

		var result prepareResult
		require.NoError(t, json.Unmarshal(output.Bytes(), &result))
		require.Equal(t, "Checkpoint", result.Kind)
		require.NotNil(t, result.Checkpoint)
		require.Equal(t, int64(3), result.Checkpoint.Revision)
	})
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src) // #nosec G304
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(dst, data, 0o600))
	require.NoError(t, os.Chmod(dst, 0o444))
}
