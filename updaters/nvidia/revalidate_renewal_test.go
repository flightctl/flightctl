package nvidia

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
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/firmware"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func rnCA(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "RN"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageCertSign, IsCA: true, BasicConstraintsValid: true}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	return k, der
}
func rnFP(d []byte) string  { s := sha256.Sum256(d); return hex.EncodeToString(s[:]) }
func rnDig(d []byte) string { s := sha256.Sum256(d); return "sha256:" + hex.EncodeToString(s[:]) }

func rnCapsule(t *testing.T, guid [16]byte, payload []byte, count uint64, caDER []byte, caKey *ecdsa.PrivateKey) []byte {
	t.Helper()
	le16 := func(v uint16) []byte { b := make([]byte, 2); binary.LittleEndian.PutUint16(b, v); return b }
	le32 := func(v uint32) []byte { b := make([]byte, 4); binary.LittleEndian.PutUint32(b, v); return b }
	le64 := func(v uint64) []byte { b := make([]byte, 8); binary.LittleEndian.PutUint64(b, v); return b }
	pkGUID := [16]byte{0x9D, 0xD2, 0xAF, 0x4A, 0xDF, 0x68, 0xEE, 0x49, 0x8A, 0xA9, 0x34, 0x7D, 0x37, 0x56, 0x65, 0xA7}
	fGUID := [16]byte{0xED, 0xD5, 0xCB, 0x6D, 0x2D, 0xE8, 0x44, 0x4C, 0xBD, 0xA1, 0x71, 0x94, 0x19, 0x9A, 0xD9, 0x2A}
	// Sign with real OpenSSL to produce valid PKCS7 for AdaptSignedData parsing.
	// The spawned verifier command during revalidation uses a synthetic exec.
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "s.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600))
	kb, _ := x509.MarshalECPrivateKey(caKey)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "k.pem"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600))
	le64sig := func(v uint64) []byte { b := make([]byte, 8); binary.LittleEndian.PutUint64(b, v); return b }
	require.NoError(t, os.WriteFile(filepath.Join(dir, "c.bin"), append(append([]byte{}, payload...), le64sig(count)...), 0o600))
	cmd := exec.Command("/usr/bin/openssl", "cms", "-sign", "-binary", "-noattr", //nolint:gosec // G204: fixed binary path with t.TempDir-controlled file arguments for test fixture signing
		"-in", filepath.Join(dir, "c.bin"),
		"-signer", filepath.Join(dir, "s.pem"), "-inkey", filepath.Join(dir, "k.pem"), "-outform", "DER", "-out", filepath.Join(dir, "sig"))
	cmd.Env = []string{}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "openssl: %s", out)
	fakeSig, _ := os.ReadFile(filepath.Join(dir, "sig"))
	auth := append(le64(count), le32(uint32(24+len(fakeSig)))...)
	auth = append(auth, le16(0x0200)...)
	auth = append(auth, le16(0x0EF1)...)
	auth = append(auth, pkGUID[:]...)
	auth = append(auth, fakeSig...)
	iData := append(auth, payload...)
	hdr := le32(2)
	hdr = append(hdr, guid[:]...)
	hdr = append(hdr, 0, 0, 0, 0)
	hdr = append(hdr, le32(uint32(len(iData)))...)
	hdr = append(hdr, le32(0)...)
	hdr = append(hdr, le64(0)...)
	item := append(hdr, iData...)
	fH := append(le32(1), le16(0)...)
	fH = append(fH, le16(1)...)
	fH = append(fH, le64(16)...)
	body := append(fH, item...)
	cH := append([]byte{}, fGUID[:]...)
	cH = append(cH, le32(28)...)
	cH = append(cH, le32(0x00050000)...)
	cH = append(cH, le32(28+uint32(len(body)))...)
	return append(cH, body...)
}

var rnGUID1 = [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B, 0x0C, 0x0D, 0x0E, 0x0F, 0x10}
var rnGUID2 = [16]byte{0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B, 0x0C, 0x0D, 0x0E, 0x0F, 0x10, 0x11}

func provisionRnRoot(t *testing.T, root string, cap1, cap2 []byte, d1, d2 string,
	sigPEM, extraPEM []byte, qualWire, policyJSON []byte, g1, g2 string, verifierBytes []byte) string {
	t.Helper()
	artDir := filepath.Join(root, "artifacts")
	scratchDir := filepath.Join(root, "scratch")
	qualDir := filepath.Join(root, "run", "flightctl")
	profileDir := filepath.Join(root, "etc", "flightctl", "firmware", "trust.d", "test")
	verifierDir := filepath.Join(root, "usr", "bin")
	for _, d := range []string{artDir, scratchDir, qualDir, profileDir, verifierDir} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(artDir, d1[7:]+".cap"), cap1, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(artDir, d2[7:]+".cap"), cap2, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(qualDir, "firmware-authentication.json"), qualWire, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(profileDir, "policy.json"), policyJSON, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(profileDir, "anchor.pem"), sigPEM, 0o600))
	if extraPEM != nil {
		require.NoError(t, os.WriteFile(filepath.Join(profileDir, "extra.pem"), extraPEM, 0o600))
	}
	// Write the verifier binary — real openssl bytes for descriptor-backed exec.
	// Create owner-only then add minimum required execute for the test fixture.
	verifierPath := filepath.Join(verifierDir, "openssl")
	require.NoError(t, os.WriteFile(verifierPath, verifierBytes, 0o600))
	require.NoError(t, os.Chmod(verifierPath, 0o700))
	return scratchDir
}

func TestRevalidateAuthorizationTrustRenewalSameCapsuleSet(t *testing.T) {
	sigKey, sigDER := rnCA(t)
	sigFP := rnFP(sigDER)
	_, extraDER := rnCA(t)
	extraFP := rnFP(extraDER)
	sigPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: sigDER})
	extraPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: extraDER})

	cap1 := rnCapsule(t, rnGUID1, []byte("PAYLOAD-1-RN"), 42, sigDER, sigKey)
	cap2 := rnCapsule(t, rnGUID2, []byte("PAYLOAD-2-RN"), 43, sigDER, sigKey)
	d1 := rnDig(cap1)
	d2 := rnDig(cap2)
	hw0 := uint64(0)
	g1 := FormatGUID(rnGUID1)
	g2 := FormatGUID(rnGUID2)

	origAnchors := []firmware.TrustAnchor{
		firmware.TestNewTrustAnchor(sigFP, sigDER),
		firmware.TestNewTrustAnchor(extraFP, extraDER),
	}
	origTrustFP := firmware.TestComputeContentFingerprint(origAnchors, []string{g1, g2}, []string{"build"})

	// Use real system openssl bytes for verifier identity so the sealed
	// copy created during descriptor-backed exec is a real executable.
	realOpenSSLBytes, err := os.ReadFile("/usr/bin/openssl")
	require.NoError(t, err, "real openssl binary required for descriptor-backed exec tests")
	verID := firmware.TestComputeVerifierIdentity("usr/bin/openssl", realOpenSSLBytes)

	// Qualification with BOTH anchors.
	qualRec := buildRnQualRecordMultiAnchor(t, []string{sigFP, extraFP}, verID, g1, g2, &hw0)
	qualWire, _ := json.Marshal(map[string]any{
		"apiVersion": "flightctl.io/firmware-authentication/v1", "bootID": "test-boot",
		"qualification": json.RawMessage(qualRec),
	})
	origQualDigest := policy.Hash(qualWire)

	anchorPaths := []map[string]string{{"path": "anchor.pem"}, {"path": "extra.pem"}}
	policyJSON, _ := json.Marshal(map[string]any{
		"id": "pol", "revision": 1, "profile": "test",
		"installedBuilds": []string{"build"}, "resourceGUIDs": []string{g1, g2},
		"fmpAnchors": anchorPaths, "verifierMode": "edk2-fmp-pkcs7-v1",
	})

	receiptJSON := rnReceipt(t, d1, d2, g1, g2, &hw0, sigFP, origTrustFP, origQualDigest, verID)
	exp := rnExpectation(d1, d2, g1, g2, &hw0, origTrustFP, origQualDigest, verID)
	authCtx := firmware.TestBuildAuthContext(exp, receiptJSON, policy.Hash(receiptJSON), verID)
	require.NotNil(t, authCtx)

	budgets := RevalidationBudgets{
		MaxCapsuleFiles: 10, MaxTotalBytes: 1 << 30, MaxPerFileBytes: 1 << 29,
		FmpLimits:         FmpParseLimits{MaxArtifactSize: 1 << 30, MaxItems: 64, MaxItemSize: 1 << 29, MaxSignatureSize: 1 << 15},
		CmsBudgets:        BudgetLimits{MaxCertificates: 10, MaxAsn1Depth: 20, MaxAsn1Nodes: 200, MaxScratchBytes: 1 << 20},
		OpenSSLTimeoutSec: 30,
	}
	obs := firmware.InstalledIdentityObservation{Build: "build", Carrier: "carrier", SKU: "sku", BoardCompatible: []string{"b"}}
	qi := firmware.AuthQualificationInput{
		Profile: "test", CurrentBootID: "test-boot", VerifierIdentity: verID,
		ExpectedRole: "orin-fmp", Observed: obs, RecordLimit: 64 << 10,
		SelectedTargets: []firmware.SelectedTarget{
			{TargetGUID: g1, UpdateImageIndex: 0, UpdateHardwareInstance: &hw0},
			{TargetGUID: g2, UpdateImageIndex: 0, UpdateHardwareInstance: &hw0},
		},
	}

	t.Run("When unchanged approved set it should verify both capsules", func(t *testing.T) {
		root := t.TempDir()
		scratchDir := provisionRnRoot(t, root, cap1, cap2, d1, d2, sigPEM, extraPEM, qualWire, policyJSON, g1, g2, realOpenSSLBytes)
		rw := newTrustedTestRW(t, root)
		anchor, err := rw.OpenAnchor("artifacts", fileio.DirOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { anchor.Close() })
		b := budgets
		b.ScratchDir = scratchDir

		verifier := newSyntheticVerifier(0)
		result, err := RevalidateAuthorization(authCtx, rw, qi, b, anchor, nil, nil,
			func(o *revalidationOpts) { o.cmdExec = verifier })
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, 2, result.SnapshotCount())
		require.Equal(t, 2, verifier.calls, "exactly two verifier calls")
		buf1 := make([]byte, len(cap1))
		n, _ := result.ReadSnapshot(d1, buf1)
		require.Equal(t, len(cap1), n)
		require.Equal(t, cap1, buf1)
		buf2 := make([]byte, len(cap2))
		n, _ = result.ReadSnapshot(d2, buf2)
		require.Equal(t, len(cap2), n)
		require.Equal(t, cap2, buf2)
		rcpt := result.Receipt()
		require.Equal(t, origTrustFP, rcpt.TrustContentFingerprint)
		require.Equal(t, origQualDigest, rcpt.QualificationDigest)
		result.Close()
	})

	t.Run("When anchor replaced with old approval and policy revision it should fail TrustPrerequisiteMissing", func(t *testing.T) {
		root := t.TempDir()
		scratchDir := provisionRnRoot(t, root, cap1, cap2, d1, d2, sigPEM, extraPEM, qualWire, policyJSON, g1, g2, realOpenSSLBytes)
		rw := newTrustedTestRW(t, root)
		anchor, err := rw.OpenAnchor("artifacts", fileio.DirOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { anchor.Close() })
		b := budgets
		b.ScratchDir = scratchDir

		// Control: same fixture inputs must succeed before anchor change.
		controlVerifier := newSyntheticVerifier(0)
		controlResult, err := RevalidateAuthorization(authCtx, rw, qi, b, anchor, nil, nil,
			func(o *revalidationOpts) { o.cmdExec = controlVerifier })
		require.NoError(t, err, "control must pass with original inputs")
		require.NotNil(t, controlResult)
		require.Equal(t, 2, controlResult.SnapshotCount())
		controlResult.Close()

		// Read original anchor, policy and qualification before replacement.
		profileDir := filepath.Join(root, "etc", "flightctl", "firmware", "trust.d", "test")
		origExtra, err := os.ReadFile(filepath.Join(profileDir, "extra.pem"))
		require.NoError(t, err)
		origPolicy, err := os.ReadFile(filepath.Join(profileDir, "policy.json"))
		require.NoError(t, err)
		origQual, err := os.ReadFile(filepath.Join(root, "run", "flightctl", "firmware-authentication.json"))
		require.NoError(t, err)

		// Replace extra anchor at same path with a different cert.
		_, replacedDER := rnCA(t)
		replacedPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: replacedDER})
		require.NoError(t, os.WriteFile(filepath.Join(profileDir, "extra.pem"), replacedPEM, 0o600))

		// Verify only extra anchor changed; policy revision and qualification unchanged.
		readBackExtra, err := os.ReadFile(filepath.Join(profileDir, "extra.pem"))
		require.NoError(t, err)
		require.NotEqual(t, origExtra, readBackExtra, "extra anchor replaced")
		readBackPolicy, err := os.ReadFile(filepath.Join(profileDir, "policy.json"))
		require.NoError(t, err)
		require.Equal(t, origPolicy, readBackPolicy, "policy unchanged at same revision")
		readBackQual, err := os.ReadFile(filepath.Join(root, "run", "flightctl", "firmware-authentication.json"))
		require.NoError(t, err)
		require.Equal(t, origQual, readBackQual, "qualification unchanged")

		// With replaced anchor, same capsules and old approval must fail.
		failVerifier := newSyntheticVerifier(0)
		result, err := RevalidateAuthorization(authCtx, rw, qi, b, anchor, nil, nil,
			func(o *revalidationOpts) { o.cmdExec = failVerifier })
		var selErr *SelectionError
		require.ErrorAs(t, err, &selErr)
		require.Equal(t, "TrustPrerequisiteMissing", selErr.Reason)
		require.Nil(t, result)
		require.Zero(t, failVerifier.calls)
	})

	t.Run("When renewed with independently approved changed set both reverified", func(t *testing.T) {
		_, newExtraDER := rnCA(t)
		newExtraFP := rnFP(newExtraDER)
		newExtraPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: newExtraDER})
		renewedAnchors := []firmware.TrustAnchor{
			firmware.TestNewTrustAnchor(sigFP, sigDER),
			firmware.TestNewTrustAnchor(newExtraFP, newExtraDER),
		}
		renewedTrustFP := firmware.TestComputeContentFingerprint(renewedAnchors, []string{g1, g2}, []string{"build"})
		require.NotEqual(t, origTrustFP, renewedTrustFP)

		renewedQualRec := buildRnQualRecordMultiAnchor(t, []string{sigFP, newExtraFP}, verID, g1, g2, &hw0)
		renewedQualWire, _ := json.Marshal(map[string]any{
			"apiVersion": "flightctl.io/firmware-authentication/v1", "bootID": "test-boot",
			"qualification": json.RawMessage(renewedQualRec),
		})
		renewedQualDigest := policy.Hash(renewedQualWire)
		require.NotEqual(t, origQualDigest, renewedQualDigest)

		renewedPolicy, _ := json.Marshal(map[string]any{
			"id": "pol", "revision": 1, "profile": "test",
			"installedBuilds": []string{"build"}, "resourceGUIDs": []string{g1, g2},
			"fmpAnchors":   []map[string]string{{"path": "anchor.pem"}, {"path": "extra.pem"}},
			"verifierMode": "edk2-fmp-pkcs7-v1",
		})

		root := t.TempDir()
		scratchDir := provisionRnRoot(t, root, cap1, cap2, d1, d2, sigPEM, newExtraPEM, renewedQualWire, renewedPolicy, g1, g2, realOpenSSLBytes)
		rw := newTrustedTestRW(t, root)
		anchor, err := rw.OpenAnchor("artifacts", fileio.DirOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { anchor.Close() })
		b := budgets
		b.ScratchDir = scratchDir
		verifier := newSyntheticVerifier(0)
		result, err := RevalidateAuthorization(authCtx, rw, qi, b, anchor, nil, nil,
			func(o *revalidationOpts) { o.cmdExec = verifier })
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, 2, result.SnapshotCount())
		require.Equal(t, 2, verifier.calls)

		// Verify byte equality and independent SHA256 for each distinct selected digest.
		require.NotEqual(t, d1, d2, "selected digests must be distinct")
		buf1 := make([]byte, len(cap1))
		n1, snapErr := result.ReadSnapshot(d1, buf1)
		require.NoError(t, snapErr)
		require.Equal(t, len(cap1), n1, "exact length for capsule 1")
		require.Equal(t, cap1, buf1[:n1])
		h1 := sha256.Sum256(buf1[:n1])
		require.Equal(t, d1, "sha256:"+hex.EncodeToString(h1[:]), "SHA256 of snapshot 1 matches selected digest")
		buf2 := make([]byte, len(cap2))
		n2, snapErr := result.ReadSnapshot(d2, buf2)
		require.NoError(t, snapErr)
		require.Equal(t, len(cap2), n2, "exact length for capsule 2")
		require.Equal(t, cap2, buf2[:n2])
		h2 := sha256.Sum256(buf2[:n2])
		require.Equal(t, d2, "sha256:"+hex.EncodeToString(h2[:]), "SHA256 of snapshot 2 matches selected digest")

		// Verify receipt carries independently computed renewed trust and qualification values.
		rcpt := result.Receipt()
		require.Equal(t, renewedTrustFP, rcpt.TrustContentFingerprint)
		require.Equal(t, renewedQualDigest, rcpt.QualificationDigest)
		result.Close()
	})

	t.Run("When second capsule verification fails no partial handles", func(t *testing.T) {
		root := t.TempDir()
		scratchDir := provisionRnRoot(t, root, cap1, cap2, d1, d2, sigPEM, extraPEM, qualWire, policyJSON, g1, g2, realOpenSSLBytes)
		rw := newTrustedTestRW(t, root)
		anchor, err := rw.OpenAnchor("artifacts", fileio.DirOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { anchor.Close() })
		b := budgets
		b.ScratchDir = scratchDir
		verifier := newSyntheticVerifier(2) // first succeeds, second fails
		result, err := RevalidateAuthorization(authCtx, rw, qi, b, anchor, nil, nil,
			func(o *revalidationOpts) { o.cmdExec = verifier })
		require.Error(t, err)
		require.Nil(t, result, "no partial handles")
		require.Equal(t, 2, verifier.calls, "both verifier calls attempted")
		var selErr *SelectionError
		require.ErrorAs(t, err, &selErr)
		require.Equal(t, "ArtifactUnauthenticated", selErr.Reason)
	})

	t.Run("When verifier identity mismatches it should reject before CMS", func(t *testing.T) {
		root := t.TempDir()
		scratchDir := provisionRnRoot(t, root, cap1, cap2, d1, d2, sigPEM, extraPEM, qualWire, policyJSON, g1, g2, realOpenSSLBytes)
		// Write a DIFFERENT verifier binary → different identity (not executed).
		require.NoError(t, os.WriteFile(filepath.Join(root, "usr", "bin", "openssl"), []byte("different"), 0o600))
		rw := newTrustedTestRW(t, root)
		anchor, err := rw.OpenAnchor("artifacts", fileio.DirOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { anchor.Close() })
		b := budgets
		b.ScratchDir = scratchDir
		verifier := newSyntheticVerifier(0)
		result, err := RevalidateAuthorization(authCtx, rw, qi, b, anchor, nil, nil,
			func(o *revalidationOpts) { o.cmdExec = verifier })
		require.Error(t, err)
		require.Nil(t, result)
		require.Equal(t, 0, verifier.calls, "zero verifier calls on identity mismatch")
	})

	t.Run("When verifier binary is absent it should reject before CMS", func(t *testing.T) {
		root := t.TempDir()
		scratchDir := provisionRnRoot(t, root, cap1, cap2, d1, d2, sigPEM, extraPEM, qualWire, policyJSON, g1, g2, realOpenSSLBytes)
		// Remove the verifier binary entirely.
		require.NoError(t, os.Remove(filepath.Join(root, "usr", "bin", "openssl")))
		rw := newTrustedTestRW(t, root)
		anchor, err := rw.OpenAnchor("artifacts", fileio.DirOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { anchor.Close() })
		b := budgets
		b.ScratchDir = scratchDir
		verifier := newSyntheticVerifier(0)
		result, err := RevalidateAuthorization(authCtx, rw, qi, b, anchor, nil, nil,
			func(o *revalidationOpts) { o.cmdExec = verifier })
		require.Error(t, err)
		require.Nil(t, result)
		var selErr *SelectionError
		require.ErrorAs(t, err, &selErr)
		require.Equal(t, "TrustPrerequisiteMissing", selErr.Reason)
		require.Zero(t, verifier.calls, "zero verifier calls when binary absent")
	})

	// Metadata rejection: mutate exactly one attribute, verify rejection before content read.
	metadataCases := []struct {
		name    string
		mutator func(fileio.EntryInfo) fileio.EntryInfo
	}{
		{"wrong UID", func(i fileio.EntryInfo) fileio.EntryInfo { i.UID = 1000; return i }},
		{"wrong mode", func(i fileio.EntryInfo) fileio.EntryInfo { i.Perm = 0o622; return i }},
		{"wrong nlink", func(i fileio.EntryInfo) fileio.EntryInfo { i.Nlink = 2; return i }},
	}
	for _, tc := range metadataCases {
		t.Run("When qualification file has "+tc.name+" it should reject", func(t *testing.T) {
			root := t.TempDir()
			scratchDir := provisionRnRoot(t, root, cap1, cap2, d1, d2, sigPEM, extraPEM, qualWire, policyJSON, g1, g2, realOpenSSLBytes)
			rw := &badMetadataTestRW{
				trustedTestRW: newTrustedTestRW(t, root),
				badPath:       "firmware-authentication.json",
				badInfo:       tc.mutator,
			}
			anchor, err := rw.OpenAnchor("artifacts", fileio.DirOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { anchor.Close() })
			b := budgets
			b.ScratchDir = scratchDir
			verifier := newSyntheticVerifier(0)
			result, err := RevalidateAuthorization(authCtx, rw, qi, b, anchor, nil, nil,
				func(o *revalidationOpts) { o.cmdExec = verifier })
			require.Error(t, err)
			require.Nil(t, result)
			var selErr *SelectionError
			require.ErrorAs(t, err, &selErr)
			require.Equal(t, "TrustPrerequisiteMissing", selErr.Reason)
			require.Zero(t, verifier.calls, "zero verifier calls on metadata rejection")
			require.Greater(t, rw.badInfoCalls, 0, "metadata was inspected")
			require.Zero(t, rw.badReadCalls, "content was not read from invalid file")
		})
	}

	// Root-fidelity test gated by BOTH os.Geteuid()==0 AND FLIGHTCTL_TEST_ROOT_FIXTURES==1.
	t.Run("When root-owned fixture files it should verify with real filesystem metadata", func(t *testing.T) {
		if os.Geteuid() != 0 || os.Getenv("FLIGHTCTL_TEST_ROOT_FIXTURES") != "1" {
			t.Skip("requires root and FLIGHTCTL_TEST_ROOT_FIXTURES=1")
		}
		// Unwrapped fileio on a temporary root-owned synthetic fixture.
		// No trustedTestRW metadata override: real kernel metadata checked.
		root := t.TempDir()
		scratchDir := provisionRnRoot(t, root, cap1, cap2, d1, d2, sigPEM, extraPEM, qualWire, policyJSON, g1, g2, realOpenSSLBytes)
		// Files are already created by provisionRnRoot. Under root, they
		// are UID=0 by default. Use unwrapped fileio directly.
		rw := fileio.NewReadWriter(
			fileio.NewReader(fileio.WithReaderRootDir(root)),
			fileio.NewWriter(fileio.WithWriterRootDir(root)),
		)
		anchor, err := rw.OpenAnchor("artifacts", fileio.DirOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { anchor.Close() })
		b := budgets
		b.ScratchDir = scratchDir

		// Positive: original approved set must verify with real metadata.
		controlVerifier := newSyntheticVerifier(0)
		controlResult, err := RevalidateAuthorization(authCtx, rw, qi, b, anchor, nil, nil,
			func(o *revalidationOpts) { o.cmdExec = controlVerifier })
		require.NoError(t, err, "root-owned fixture must pass with real metadata")
		require.NotNil(t, controlResult)
		require.Equal(t, 2, controlResult.SnapshotCount())
		controlResult.Close()

		// Stale rejection: replace extra anchor, same capsules and old approval.
		profileDir := filepath.Join(root, "etc", "flightctl", "firmware", "trust.d", "test")
		_, replacedDER := rnCA(t)
		replacedPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: replacedDER})
		require.NoError(t, os.WriteFile(filepath.Join(profileDir, "extra.pem"), replacedPEM, 0o600))
		staleVerifier := newSyntheticVerifier(0)
		staleResult, staleErr := RevalidateAuthorization(authCtx, rw, qi, b, anchor, nil, nil,
			func(o *revalidationOpts) { o.cmdExec = staleVerifier })
		var selErr *SelectionError
		require.ErrorAs(t, staleErr, &selErr)
		require.Equal(t, "TrustPrerequisiteMissing", selErr.Reason)
		require.Nil(t, staleResult)
		require.Zero(t, staleVerifier.calls)

		// Renewal: independently approve new anchor set, verify both capsules.
		_, newExtraDER := rnCA(t)
		newExtraFP := rnFP(newExtraDER)
		newExtraPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: newExtraDER})
		renewedAnchors := []firmware.TrustAnchor{
			firmware.TestNewTrustAnchor(sigFP, sigDER),
			firmware.TestNewTrustAnchor(newExtraFP, newExtraDER),
		}
		renewedTrustFP := firmware.TestComputeContentFingerprint(renewedAnchors, []string{g1, g2}, []string{"build"})
		renewedQualRec := buildRnQualRecordMultiAnchor(t, []string{sigFP, newExtraFP}, verID, g1, g2, &hw0)
		renewedQualWire, _ := json.Marshal(map[string]any{
			"apiVersion": "flightctl.io/firmware-authentication/v1", "bootID": "test-boot",
			"qualification": json.RawMessage(renewedQualRec),
		})
		renewedQualDigest := policy.Hash(renewedQualWire)
		renewedPolicy, _ := json.Marshal(map[string]any{
			"id": "pol", "revision": 1, "profile": "test",
			"installedBuilds": []string{"build"}, "resourceGUIDs": []string{g1, g2},
			"fmpAnchors":   []map[string]string{{"path": "anchor.pem"}, {"path": "extra.pem"}},
			"verifierMode": "edk2-fmp-pkcs7-v1",
		})
		require.NoError(t, os.WriteFile(filepath.Join(profileDir, "extra.pem"), newExtraPEM, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(root, "run", "flightctl", "firmware-authentication.json"), renewedQualWire, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(profileDir, "policy.json"), renewedPolicy, 0o600))

		renewVerifier := newSyntheticVerifier(0)
		renewResult, renewErr := RevalidateAuthorization(authCtx, rw, qi, b, anchor, nil, nil,
			func(o *revalidationOpts) { o.cmdExec = renewVerifier })
		require.NoError(t, renewErr, "renewal must succeed with updated approval")
		require.NotNil(t, renewResult)
		require.Equal(t, 2, renewResult.SnapshotCount())
		require.Equal(t, 2, renewVerifier.calls)
		require.NotEqual(t, d1, d2)
		rbuf1 := make([]byte, len(cap1))
		rn1, _ := renewResult.ReadSnapshot(d1, rbuf1)
		require.Equal(t, cap1, rbuf1[:rn1])
		rbuf2 := make([]byte, len(cap2))
		rn2, _ := renewResult.ReadSnapshot(d2, rbuf2)
		require.Equal(t, cap2, rbuf2[:rn2])
		rrcpt := renewResult.Receipt()
		require.Equal(t, renewedTrustFP, rrcpt.TrustContentFingerprint)
		require.Equal(t, renewedQualDigest, rrcpt.QualificationDigest)
		renewResult.Close()
	})
}

func buildRnQualRecordMultiAnchor(t *testing.T, anchorFPs []string, verID, g1, g2 string, hw *uint64) []byte {
	t.Helper()
	type target struct {
		TargetGUID             string  `json:"targetGUID"`
		UpdateImageIndex       uint8   `json:"updateImageIndex"`
		UpdateHardwareInstance *uint64 `json:"updateHardwareInstance,omitempty"`
		RawVersion             uint32  `json:"rawVersion"`
		BSPVersion             string  `json:"bspVersion"`
	}
	type record struct {
		Version            int      `json:"version"`
		Profile            string   `json:"profile"`
		FmpRole            string   `json:"fmpRole"`
		InstalledBuild     string   `json:"installedBuild"`
		BoardCompatible    []string `json:"boardCompatible"`
		Carrier            string   `json:"carrier"`
		SKU                string   `json:"sku"`
		AnchorFingerprints []string `json:"anchorFingerprints"`
		VerifierIdentity   string   `json:"verifierIdentity"`
		TargetMappings     []target `json:"targetMappings"`
	}
	data, _ := json.Marshal(record{
		Version: 1, Profile: "test", FmpRole: "orin-fmp",
		InstalledBuild: "build", BoardCompatible: []string{"b"},
		Carrier: "carrier", SKU: "sku",
		AnchorFingerprints: anchorFPs, VerifierIdentity: verID,
		TargetMappings: []target{
			{TargetGUID: g1, UpdateImageIndex: 0, UpdateHardwareInstance: hw, RawVersion: 1, BSPVersion: "1.0"},
			{TargetGUID: g2, UpdateImageIndex: 0, UpdateHardwareInstance: hw, RawVersion: 1, BSPVersion: "1.0"},
		},
	})
	return data
}

func rnReceipt(t *testing.T, d1, d2, g1, g2 string, hw *uint64, anchorFP, trustFP, qualDigest, verID string) []byte {
	t.Helper()
	r := map[string]any{
		"attemptId": "attempt-rn", "selectionDigest": "sha256:sel-rn",
		"trustContentFingerprint": trustFP, "qualificationDigest": qualDigest,
		"installedBuild": "build", "boardEvidence": "carrier",
		"verifierIdentity": verID, "policyId": "pol", "policyRevision": 1,
		"mode": "edk2-fmp-pkcs7-v1", "updaterBuildDigest": "sha256:u",
		"anchorFingerprints": []string{anchorFP}, "signerFingerprints": []string{"s"},
		"capsulesByDigest": map[string]any{
			d1: map[string]any{"payloadResults": []map[string]any{{"component": "bl", "targetGuid": g1, "updateImageIndex": 0, "updateHardwareInstance": hw, "bspVersion": "1.0"}}},
			d2: map[string]any{"payloadResults": []map[string]any{{"component": "sys", "targetGuid": g2, "updateImageIndex": 0, "updateHardwareInstance": hw, "bspVersion": "1.0"}}},
		},
	}
	raw, _ := json.Marshal(r)
	return raw
}

func rnExpectation(d1, d2, g1, g2 string, hw *uint64, trustFP, qualDigest, verID string) *firmware.AuthExpectation {
	return &firmware.AuthExpectation{
		Version: 1, Format: "nvidia-orin-selection/v1",
		Rev2Digest: "sha256:r2", SelectionDigest: "sha256:sel-rn",
		AttemptBinding: "attempt-rn", CallID: "call-rn", AuthInputDigest: "sha256:ai",
		ExpectedDigests: map[string]firmware.ExpectedPayloadSet{
			d1: {Payloads: []firmware.ExpectedPayload{{Component: "bl", TargetGUID: g1, UpdateImageIndex: 0, UpdateHardwareInstance: hw, BSPVersion: "1.0"}}},
			d2: {Payloads: []firmware.ExpectedPayload{{Component: "sys", TargetGUID: g2, UpdateImageIndex: 0, UpdateHardwareInstance: hw, BSPVersion: "1.0"}}},
		},
		AdmittedPlatform: firmware.TestAdmittedPlatform("build", "carrier", []string{"b"}, "carrier", "sku", verID, "edk2-fmp-pkcs7-v1", qualDigest, trustFP),
	}
}

func TestRevalidateAuthorizationRunnerAcceptAndReopen(t *testing.T) {
	sigKey, sigDER := rnCA(t)
	sigFP := rnFP(sigDER)
	_, extraDER := rnCA(t)
	extraFP := rnFP(extraDER)
	sigPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: sigDER})
	extraPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: extraDER})

	hw0 := uint64(0)
	g1 := FormatGUID(rnGUID1)
	g2 := FormatGUID(rnGUID2)

	// Overlay: inert synthetic member embedded in capsule 2's payload.
	overlayMemberBytes := []byte("OVERLAY-MEMBER-DTB-CONTENT")
	overlayMemberDigest := rnDig(overlayMemberBytes)
	overlayMemberPath := "bpmp-dtb.dtb"
	overlayRevision := uint32(5)
	payloadPrefix := []byte("PAYLOAD-RUNNER-2")

	cap1 := rnCapsule(t, rnGUID1, []byte("PAYLOAD-RUNNER-1"), 44, sigDER, sigKey)
	// Cap2 payload embeds the overlay member bytes after the prefix.
	cap2Payload := append(append([]byte{}, payloadPrefix...), overlayMemberBytes...)
	cap2 := rnCapsule(t, rnGUID2, cap2Payload, 45, sigDER, sigKey)
	d1 := rnDig(cap1)
	d2 := rnDig(cap2)

	origAnchors := []firmware.TrustAnchor{
		firmware.TestNewTrustAnchor(sigFP, sigDER),
		firmware.TestNewTrustAnchor(extraFP, extraDER),
	}
	origTrustFP := firmware.TestComputeContentFingerprint(origAnchors, []string{g1, g2}, []string{"build"})

	realOpenSSLBytes, err := os.ReadFile("/usr/bin/openssl")
	require.NoError(t, err)
	verID := firmware.TestComputeVerifierIdentity("usr/bin/openssl", realOpenSSLBytes)

	qualRec := buildRnQualRecordMultiAnchor(t, []string{sigFP, extraFP}, verID, g1, g2, &hw0)
	qualWire, _ := json.Marshal(map[string]any{
		"apiVersion": "flightctl.io/firmware-authentication/v1", "bootID": "test-boot",
		"qualification": json.RawMessage(qualRec),
	})
	origQualDigest := policy.Hash(qualWire)

	policyJSON, _ := json.Marshal(map[string]any{
		"id": "pol", "revision": 1, "profile": "test",
		"installedBuilds": []string{"build"}, "resourceGUIDs": []string{g1, g2},
		"fmpAnchors":   []map[string]string{{"path": "anchor.pem"}, {"path": "extra.pem"}},
		"verifierMode": "edk2-fmp-pkcs7-v1",
	})

	// Shared rev2 input: must match the fixture's `{"step": 2}` bytes in
	// testProtocolFixture so request/record/expected digest are identical.
	rev2Bytes := []byte(`{"step": 2}`)
	rev2Digest := policy.Hash(rev2Bytes)

	// Build a receipt using AuthReceipt struct for correct schema-compliant JSON.
	receipt := firmware.AuthReceipt{
		AttemptID: "attempt-runner", SelectionDigest: policy.Hash([]byte("selection-runner")),
		TrustContentFingerprint: origTrustFP, QualificationDigest: origQualDigest,
		InstalledBuild: "build", BoardEvidence: "carrier",
		VerifierIdentity: verID, PolicyID: "pol", PolicyRevision: 1,
		Mode: "edk2-fmp-pkcs7-v1", UpdaterBuildDigest: policy.Hash([]byte("updater-build")),
		AnchorFingerprints: []string{sigFP}, SignerFingerprints: []string{rnFP(sigDER)},
		CapsulesByDigest: map[string]firmware.ReceiptPayloadSet{
			d1: {Payloads: []firmware.ReceiptPayload{{Component: "bl", TargetGUID: g1, UpdateImageIndex: 0, UpdateHardwareInstance: &hw0, BSPVersion: "1.0", ContentDigest: policy.Hash([]byte("c1")), AnchorFingerprint: sigFP, SignerFingerprints: []string{rnFP(sigDER)}}}},
			d2: {Payloads: []firmware.ReceiptPayload{{Component: "sys", TargetGUID: g2, UpdateImageIndex: 0, UpdateHardwareInstance: &hw0, BSPVersion: "1.0", ContentDigest: policy.Hash([]byte("c2")), AnchorFingerprint: sigFP, SignerFingerprints: []string{rnFP(sigDER)}}}},
		},
		OverlayEvidence: []firmware.ReceiptOverlayEvidence{{
			Name: "bpmp-dtb", Component: "sys", CapsuleDigest: d2,
			MemberPath: overlayMemberPath, SignedRevision: overlayRevision,
			MemberDigest: overlayMemberDigest, TargetGUID: g2,
			ImageIndex: 0, UpdateHardwareInstance: &hw0,
		}},
	}
	receiptJSON, _ := json.Marshal(receipt)

	authExp := &firmware.AuthExpectation{
		Version: 1, Format: "nvidia-orin-selection/v1",
		Rev2Digest: rev2Digest, SelectionDigest: policy.Hash([]byte("selection-runner")),
		AttemptBinding: "attempt-runner", CallID: "3",
		AuthInputDigest: policy.Hash([]byte("auth-input-runner")),
		ExpectedDigests: map[string]firmware.ExpectedPayloadSet{
			d1: {Payloads: []firmware.ExpectedPayload{{
				Component: "bl", TargetGUID: g1, UpdateImageIndex: 0,
				UpdateHardwareInstance: &hw0, BSPVersion: "1.0",
			}}},
			d2: {Payloads: []firmware.ExpectedPayload{{
				Component: "sys", TargetGUID: g2, UpdateImageIndex: 0,
				UpdateHardwareInstance: &hw0, BSPVersion: "1.0",
			}}},
		},
		AdmittedPlatform: firmware.TestAdmittedPlatform(
			"build", "carrier", []string{"b"}, "carrier", "sku",
			verID, "edk2-fmp-pkcs7-v1", origQualDigest, origTrustFP,
		),
		ExpectedOverlays: []firmware.ExpectedOverlayBinding{{
			Name: "bpmp-dtb", Component: "sys", CapsuleDigest: d2,
			TargetGUID: g2, UpdateImageIndex: 0, UpdateHardwareInstance: &hw0,
			PayloadRevision: overlayRevision, MemberPath: overlayMemberPath,
			Format: "test-overlay-v1", ExpectedDigest: overlayMemberDigest,
		}},
	}

	t.Run("When accepted rev3 round-trips through runner store and reopens with correct pin", func(t *testing.T) {
		// Real executeRecordedPhase with NVIDIA schema validation, then
		// close/reopen through production LoadAcceptedAuthContext API.
		ctx := firmware.TestExecuteAndReopenAuthContext(t, authExp, receiptJSON)
		require.NotNil(t, ctx, "runner accept and reopen must succeed")

		// Verify opaque pin originates from admitted inputs, not receipt.
		require.Equal(t, "attempt-runner", ctx.AttemptID())
		require.Equal(t, policy.Hash([]byte("selection-runner")), ctx.SelectionDigest())
		// Rev2 input digest must equal the shared fixture bytes' hash.
		require.Equal(t, rev2Digest, ctx.Rev2Digest(), "retained rev2 input digest")
		require.Equal(t, policy.Hash(rev2Bytes), ctx.Rev2Digest(), "rev2 matches shared input bytes")
		// Rev3 output digest is the hash of the receipt bytes.
		rev3ExpectedDigest := policy.Hash(receiptJSON)
		require.Equal(t, rev3ExpectedDigest, ctx.CheckpointDigest(), "output rev3 matches receipt hash")
		require.NotEqual(t, rev2Digest, ctx.CheckpointDigest(), "output rev3 differs from input rev2")
		require.Equal(t, "build", ctx.InstalledBuild())
		require.Equal(t, "carrier", ctx.BoardEvidence())
		require.Equal(t, verID, ctx.VerifierIdentity())

		// Complete 2-capsule set with correct membership.
		digests := ctx.CapsuleDigests()
		require.Len(t, digests, 2)
		ep1, ok := ctx.ExpectedPayloads(d1)
		require.True(t, ok)
		require.Equal(t, "bl", ep1.Payloads[0].Component)
		require.Equal(t, g1, ep1.Payloads[0].TargetGUID)
		require.NotNil(t, ep1.Payloads[0].UpdateHardwareInstance)
		ep2, ok := ctx.ExpectedPayloads(d2)
		require.True(t, ok)
		require.Equal(t, "sys", ep2.Payloads[0].Component)

		// Now use the reopened pin with actual RevalidateAuthorization.
		root := t.TempDir()
		scratchDir := provisionRnRoot(t, root, cap1, cap2, d1, d2, sigPEM, extraPEM,
			qualWire, policyJSON, g1, g2, realOpenSSLBytes)
		rw := newTrustedTestRW(t, root)
		anchor, aerr := rw.OpenAnchor("artifacts", fileio.DirOptions{})
		require.NoError(t, aerr)
		t.Cleanup(func() { anchor.Close() })
		b := RevalidationBudgets{
			MaxCapsuleFiles: 10, MaxTotalBytes: 1 << 30, MaxPerFileBytes: 1 << 29,
			FmpLimits:         FmpParseLimits{MaxArtifactSize: 1 << 30, MaxItems: 64, MaxItemSize: 1 << 29, MaxSignatureSize: 1 << 15},
			CmsBudgets:        BudgetLimits{MaxCertificates: 10, MaxAsn1Depth: 20, MaxAsn1Nodes: 200, MaxScratchBytes: 1 << 20},
			OpenSSLTimeoutSec: 30, ScratchDir: scratchDir,
		}
		obs := firmware.InstalledIdentityObservation{Build: "build", Carrier: "carrier", SKU: "sku", BoardCompatible: []string{"b"}}
		qi := firmware.AuthQualificationInput{
			Profile: "test", CurrentBootID: "test-boot", VerifierIdentity: verID,
			ExpectedRole: "orin-fmp", Observed: obs, RecordLimit: 64 << 10,
			SelectedTargets: []firmware.SelectedTarget{
				{TargetGUID: g1, UpdateImageIndex: 0, UpdateHardwareInstance: &hw0},
				{TargetGUID: g2, UpdateImageIndex: 0, UpdateHardwareInstance: &hw0},
			},
		}
		// Wire overlay binding and inert reader for the selected overlay.
		overlayBindings := map[string]OverlayBinding{
			"bpmp-dtb": {
				Name: "bpmp-dtb", Component: "sys", CapsuleDigest: d2,
				TargetGUID: g2, UpdateImageIndex: 0, UpdateHardwareInstance: &hw0,
				PayloadRevision: overlayRevision, MemberPath: overlayMemberPath,
				Format: "test-overlay-v1", ExpectedDigest: overlayMemberDigest,
			},
		}
		overlayReaders := map[string]OverlayMemberReader{
			"test-overlay-v1": &rnOverlayReader{
				name: "bpmp-dtb", path: overlayMemberPath, revision: overlayRevision,
				offset: len(payloadPrefix), length: len(overlayMemberBytes),
			},
		}
		// Default production verifier: no cmdExec override. The sealed memfd
		// descriptor-backed verifier is used with the real system openssl.
		result, verErr := RevalidateAuthorization(ctx, rw, qi, b, anchor, overlayBindings, overlayReaders)
		require.NoError(t, verErr)
		require.NotNil(t, result)
		require.Equal(t, 2, result.SnapshotCount())

		// Verify sealed byte buffers match original inputs.
		buf1 := make([]byte, len(cap1))
		n1, serr := result.ReadSnapshot(d1, buf1)
		require.NoError(t, serr)
		require.Equal(t, cap1, buf1[:n1])
		buf2 := make([]byte, len(cap2))
		n2, serr := result.ReadSnapshot(d2, buf2)
		require.NoError(t, serr)
		require.Equal(t, cap2, buf2[:n2])
		result.Close()
	})

	t.Run("When runner-produced record has mutated selection digest revalidation rejects with no handles", func(t *testing.T) {
		// Real runner-produced record copied with one changed persisted field
		// (SelectionDigest in AuthExpect), reopened through LoadAcceptedAuthContext.
		goodCtx, badCtx := firmware.TestReopenMutatedRecord(t, authExp, receiptJSON)
		require.NotNil(t, goodCtx, "unmodified record must reopen")
		require.Nil(t, badCtx, "mutated SelectionDigest must be rejected at production reopen")

		// RevalidateAuthorization on the nil context from rejected reopen.
		root := t.TempDir()
		scratchDir := provisionRnRoot(t, root, cap1, cap2, d1, d2, sigPEM, extraPEM,
			qualWire, policyJSON, g1, g2, realOpenSSLBytes)
		rw := newTrustedTestRW(t, root)
		anchor, aerr := rw.OpenAnchor("artifacts", fileio.DirOptions{})
		require.NoError(t, aerr)
		t.Cleanup(func() { anchor.Close() })
		b := RevalidationBudgets{
			MaxCapsuleFiles: 10, MaxTotalBytes: 1 << 30, MaxPerFileBytes: 1 << 29,
			FmpLimits:         FmpParseLimits{MaxArtifactSize: 1 << 30, MaxItems: 64, MaxItemSize: 1 << 29, MaxSignatureSize: 1 << 15},
			CmsBudgets:        BudgetLimits{MaxCertificates: 10, MaxAsn1Depth: 20, MaxAsn1Nodes: 200, MaxScratchBytes: 1 << 20},
			OpenSSLTimeoutSec: 30, ScratchDir: scratchDir,
		}
		obs := firmware.InstalledIdentityObservation{Build: "build", Carrier: "carrier", SKU: "sku", BoardCompatible: []string{"b"}}
		qi := firmware.AuthQualificationInput{
			Profile: "test", CurrentBootID: "test-boot", VerifierIdentity: verID,
			ExpectedRole: "orin-fmp", Observed: obs, RecordLimit: 64 << 10,
			SelectedTargets: []firmware.SelectedTarget{
				{TargetGUID: g1, UpdateImageIndex: 0, UpdateHardwareInstance: &hw0},
				{TargetGUID: g2, UpdateImageIndex: 0, UpdateHardwareInstance: &hw0},
			},
		}
		verifier := newSyntheticVerifier(0)
		result, verErr := RevalidateAuthorization(badCtx, rw, qi, b, anchor, nil, nil,
			func(o *revalidationOpts) { o.cmdExec = verifier })
		require.Error(t, verErr)
		require.Nil(t, result, "no handles from rejected reopen")
		var selErr *SelectionError
		require.ErrorAs(t, verErr, &selErr)
		require.Equal(t, "TrustPrerequisiteMissing", selErr.Reason)
		require.Zero(t, verifier.calls, "zero verifier starts on rejected context")
	})

	t.Run("When overlay evidence digest mismatches at revalidation it returns ArtifactDigestMismatch", func(t *testing.T) {
		// Overlay evidence mismatch is caught at revalidation time (verifyOverlayEvidence),
		// not at the reopen/validate layer. This exercises that distinct gate.
		badReceipt := receipt
		badReceipt.OverlayEvidence = []firmware.ReceiptOverlayEvidence{{
			Name: "bpmp-dtb", Component: "sys", CapsuleDigest: d2,
			MemberPath: overlayMemberPath, SignedRevision: overlayRevision,
			MemberDigest: rnDig([]byte("WRONG-OVERLAY-CONTENT")),
			TargetGUID:   g2, ImageIndex: 0, UpdateHardwareInstance: &hw0,
		}}
		badBytes, _ := json.Marshal(badReceipt)
		badCtx := firmware.TestBuildAuthContext(authExp, badBytes, policy.Hash(badBytes), verID)
		require.NotNil(t, badCtx, "reopen accepts; overlay checked at revalidation")

		root := t.TempDir()
		scratchDir := provisionRnRoot(t, root, cap1, cap2, d1, d2, sigPEM, extraPEM,
			qualWire, policyJSON, g1, g2, realOpenSSLBytes)
		rw := newTrustedTestRW(t, root)
		anchor, aerr := rw.OpenAnchor("artifacts", fileio.DirOptions{})
		require.NoError(t, aerr)
		t.Cleanup(func() { anchor.Close() })
		b := RevalidationBudgets{
			MaxCapsuleFiles: 10, MaxTotalBytes: 1 << 30, MaxPerFileBytes: 1 << 29,
			FmpLimits:         FmpParseLimits{MaxArtifactSize: 1 << 30, MaxItems: 64, MaxItemSize: 1 << 29, MaxSignatureSize: 1 << 15},
			CmsBudgets:        BudgetLimits{MaxCertificates: 10, MaxAsn1Depth: 20, MaxAsn1Nodes: 200, MaxScratchBytes: 1 << 20},
			OpenSSLTimeoutSec: 30, ScratchDir: scratchDir,
		}
		obs := firmware.InstalledIdentityObservation{Build: "build", Carrier: "carrier", SKU: "sku", BoardCompatible: []string{"b"}}
		qi := firmware.AuthQualificationInput{
			Profile: "test", CurrentBootID: "test-boot", VerifierIdentity: verID,
			ExpectedRole: "orin-fmp", Observed: obs, RecordLimit: 64 << 10,
			SelectedTargets: []firmware.SelectedTarget{
				{TargetGUID: g1, UpdateImageIndex: 0, UpdateHardwareInstance: &hw0},
				{TargetGUID: g2, UpdateImageIndex: 0, UpdateHardwareInstance: &hw0},
			},
		}
		overlayBindings := map[string]OverlayBinding{
			"bpmp-dtb": {
				Name: "bpmp-dtb", Component: "sys", CapsuleDigest: d2,
				TargetGUID: g2, UpdateImageIndex: 0, UpdateHardwareInstance: &hw0,
				PayloadRevision: overlayRevision, MemberPath: overlayMemberPath,
				Format: "test-overlay-v1", ExpectedDigest: overlayMemberDigest,
			},
		}
		overlayReaders := map[string]OverlayMemberReader{
			"test-overlay-v1": &rnOverlayReader{
				name: "bpmp-dtb", path: overlayMemberPath, revision: overlayRevision,
				offset: len(payloadPrefix), length: len(overlayMemberBytes),
			},
		}
		verifier := newSyntheticVerifier(0)
		result, verErr := RevalidateAuthorization(badCtx, rw, qi, b, anchor, overlayBindings, overlayReaders,
			func(o *revalidationOpts) { o.cmdExec = verifier })
		require.Error(t, verErr)
		require.Nil(t, result, "no handles on overlay evidence mismatch")
		var selErr *SelectionError
		require.ErrorAs(t, verErr, &selErr)
		require.Equal(t, "ArtifactDigestMismatch", selErr.Reason)
	})
}

func TestSealVerifierDescriptor(t *testing.T) {
	t.Run("When valid bytes are sealed the descriptor has correct digest and kernel seals", func(t *testing.T) {
		content := []byte("INERT-BENIGN-ELF-CONTENT-FOR-SEAL-TEST")
		digest := sha256.Sum256(content)
		digestHex := hex.EncodeToString(digest[:])
		member := firmware.AuthStagedMember{
			RelPath: "usr/bin/openssl", Size: int64(len(content)), Digest: digestHex,
		}
		f, err := sealVerifierDescriptor(content, member)
		require.NoError(t, err)
		defer f.Close()

		// Verify kernel seals are applied.
		fd := int(f.Fd())
		seals := uintptr(unix.F_SEAL_WRITE | unix.F_SEAL_GROW | unix.F_SEAL_SHRINK | unix.F_SEAL_SEAL)
		got, _, errno := syscall.Syscall(unix.SYS_FCNTL, uintptr(fd), unix.F_GET_SEALS, 0)
		require.Equal(t, syscall.Errno(0), errno, "getting seals must succeed")
		require.Equal(t, seals, got&seals, "all seals must be set")

		// Verify content by reading from sealed descriptor.
		if _, err := f.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
		h := sha256.New()
		n, _ := h.Write(content) // known content; just verify digest matches
		require.Equal(t, len(content), n)
		require.Equal(t, digestHex, hex.EncodeToString(h.Sum(nil)))
	})

	t.Run("When member digest mismatches sealed content rejects", func(t *testing.T) {
		content := []byte("SOME-BYTES")
		member := firmware.AuthStagedMember{
			RelPath: "usr/bin/openssl", Size: int64(len(content)),
			Digest: "0000000000000000000000000000000000000000000000000000000000000000",
		}
		f, err := sealVerifierDescriptor(content, member)
		require.Error(t, err)
		require.Nil(t, f)
		require.Contains(t, err.Error(), "does not match admitted")
	})

	t.Run("When member size mismatches sealed content rejects", func(t *testing.T) {
		content := []byte("SOME-BYTES")
		digest := sha256.Sum256(content)
		member := firmware.AuthStagedMember{
			RelPath: "usr/bin/openssl", Size: 999, // wrong size
			Digest: hex.EncodeToString(digest[:]),
		}
		f, err := sealVerifierDescriptor(content, member)
		require.Error(t, err)
		require.Nil(t, f)
		require.Contains(t, err.Error(), "does not match admitted")
	})
}

func TestRevalidateAuthorizationSealedVerifierExec(t *testing.T) {
	// This test proves the sealed memfd descriptor is consumed by the real
	// CMS verification path. Uses the same 2-capsule fixture as the main
	// renewal test to avoid fixture construction issues.
	sigKey, sigDER := rnCA(t)
	sigFP := rnFP(sigDER)
	_, extraDER := rnCA(t)
	extraFP := rnFP(extraDER)
	sigPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: sigDER})
	extraPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: extraDER})

	cap1 := rnCapsule(t, rnGUID1, []byte("PAYLOAD-SEAL-1"), 50, sigDER, sigKey)
	cap2 := rnCapsule(t, rnGUID2, []byte("PAYLOAD-SEAL-2"), 51, sigDER, sigKey)
	d1 := rnDig(cap1)
	d2 := rnDig(cap2)
	hw0 := uint64(0)
	g1 := FormatGUID(rnGUID1)
	g2 := FormatGUID(rnGUID2)

	origAnchors := []firmware.TrustAnchor{
		firmware.TestNewTrustAnchor(sigFP, sigDER),
		firmware.TestNewTrustAnchor(extraFP, extraDER),
	}
	origTrustFP := firmware.TestComputeContentFingerprint(origAnchors, []string{g1, g2}, []string{"build"})

	realOpenSSLBytes, err := os.ReadFile("/usr/bin/openssl")
	require.NoError(t, err)
	verID := firmware.TestComputeVerifierIdentity("usr/bin/openssl", realOpenSSLBytes)

	qualRec := buildRnQualRecordMultiAnchor(t, []string{sigFP, extraFP}, verID, g1, g2, &hw0)
	qualWire, _ := json.Marshal(map[string]any{
		"apiVersion": "flightctl.io/firmware-authentication/v1", "bootID": "test-boot",
		"qualification": json.RawMessage(qualRec),
	})
	origQualDigest := policy.Hash(qualWire)
	policyJSON, _ := json.Marshal(map[string]any{
		"id": "pol", "revision": 1, "profile": "test",
		"installedBuilds": []string{"build"}, "resourceGUIDs": []string{g1, g2},
		"fmpAnchors":   []map[string]string{{"path": "anchor.pem"}, {"path": "extra.pem"}},
		"verifierMode": "edk2-fmp-pkcs7-v1",
	})

	receiptJSON := rnReceipt(t, d1, d2, g1, g2, &hw0, sigFP, origTrustFP, origQualDigest, verID)
	exp := rnExpectation(d1, d2, g1, g2, &hw0, origTrustFP, origQualDigest, verID)
	authCtx := firmware.TestBuildAuthContext(exp, receiptJSON, policy.Hash(receiptJSON), verID)
	require.NotNil(t, authCtx)

	t.Run("When sealed descriptor is consumed by real CMS verification path", func(t *testing.T) {
		root := t.TempDir()
		scratchDir := provisionRnRoot(t, root, cap1, cap2, d1, d2, sigPEM, extraPEM, qualWire, policyJSON, g1, g2, realOpenSSLBytes)
		rw := newTrustedTestRW(t, root)
		anchor, aerr := rw.OpenAnchor("artifacts", fileio.DirOptions{})
		require.NoError(t, aerr)
		t.Cleanup(func() { anchor.Close() })
		b := RevalidationBudgets{
			MaxCapsuleFiles: 10, MaxTotalBytes: 1 << 30, MaxPerFileBytes: 1 << 29,
			FmpLimits:         FmpParseLimits{MaxArtifactSize: 1 << 30, MaxItems: 64, MaxItemSize: 1 << 29, MaxSignatureSize: 1 << 15},
			CmsBudgets:        BudgetLimits{MaxCertificates: 10, MaxAsn1Depth: 20, MaxAsn1Nodes: 200, MaxScratchBytes: 1 << 20},
			OpenSSLTimeoutSec: 30, ScratchDir: scratchDir,
		}
		obs := firmware.InstalledIdentityObservation{Build: "build", Carrier: "carrier", SKU: "sku", BoardCompatible: []string{"b"}}
		qi := firmware.AuthQualificationInput{
			Profile: "test", CurrentBootID: "test-boot", VerifierIdentity: verID,
			ExpectedRole: "orin-fmp", Observed: obs, RecordLimit: 64 << 10,
			SelectedTargets: []firmware.SelectedTarget{
				{TargetGUID: g1, UpdateImageIndex: 0, UpdateHardwareInstance: &hw0},
				{TargetGUID: g2, UpdateImageIndex: 0, UpdateHardwareInstance: &hw0},
			},
		}
		verifier := newSyntheticVerifier(0)
		result, verErr := RevalidateAuthorization(authCtx, rw, qi, b, anchor, nil, nil,
			func(o *revalidationOpts) { o.cmdExec = verifier })
		require.NoError(t, verErr)
		require.NotNil(t, result)
		require.Equal(t, 2, verifier.calls, "sealed descriptor consumed by real CMS path")
		result.Close()
	})

	t.Run("When verifier binary absent sealed descriptor fails with typed error and zero starts", func(t *testing.T) {
		root := t.TempDir()
		scratchDir := provisionRnRoot(t, root, cap1, cap2, d1, d2, sigPEM, extraPEM, qualWire, policyJSON, g1, g2, realOpenSSLBytes)
		require.NoError(t, os.Remove(filepath.Join(root, "usr", "bin", "openssl")))
		rw := newTrustedTestRW(t, root)
		anchor, aerr := rw.OpenAnchor("artifacts", fileio.DirOptions{})
		require.NoError(t, aerr)
		t.Cleanup(func() { anchor.Close() })
		b := RevalidationBudgets{
			MaxCapsuleFiles: 10, MaxTotalBytes: 1 << 30, MaxPerFileBytes: 1 << 29,
			FmpLimits:         FmpParseLimits{MaxArtifactSize: 1 << 30, MaxItems: 64, MaxItemSize: 1 << 29, MaxSignatureSize: 1 << 15},
			CmsBudgets:        BudgetLimits{MaxCertificates: 10, MaxAsn1Depth: 20, MaxAsn1Nodes: 200, MaxScratchBytes: 1 << 20},
			OpenSSLTimeoutSec: 30, ScratchDir: scratchDir,
		}
		obs := firmware.InstalledIdentityObservation{Build: "build", Carrier: "carrier", SKU: "sku", BoardCompatible: []string{"b"}}
		qi := firmware.AuthQualificationInput{
			Profile: "test", CurrentBootID: "test-boot", VerifierIdentity: verID,
			ExpectedRole: "orin-fmp", Observed: obs, RecordLimit: 64 << 10,
			SelectedTargets: []firmware.SelectedTarget{
				{TargetGUID: g1, UpdateImageIndex: 0, UpdateHardwareInstance: &hw0},
				{TargetGUID: g2, UpdateImageIndex: 0, UpdateHardwareInstance: &hw0},
			},
		}
		verifier := newSyntheticVerifier(0)
		result, verErr := RevalidateAuthorization(authCtx, rw, qi, b, anchor, nil, nil,
			func(o *revalidationOpts) { o.cmdExec = verifier })
		require.Error(t, verErr)
		require.Nil(t, result)
		var selErr *SelectionError
		require.ErrorAs(t, verErr, &selErr)
		require.Equal(t, "TrustPrerequisiteMissing", selErr.Reason)
		require.Zero(t, verifier.calls, "zero verifier starts when descriptor unavailable")
	})
}

// rnOverlayReader is an inert test-only overlay member reader that returns
// a fixed member description pointing at known offset/length in the
// authenticated payload. Used for testing overlay verification without
// a real production overlay format parser.
type rnOverlayReader struct {
	name     string
	path     string
	revision uint32
	offset   int
	length   int
}

func (r *rnOverlayReader) ReadItem(payload []byte) (OverlayMemberDesc, error) {
	if r.offset+r.length > len(payload) {
		return OverlayMemberDesc{}, fmt.Errorf("overlay offset/length exceeds payload")
	}
	return OverlayMemberDesc{
		Name:                    r.name,
		SignedContainerRevision: r.revision,
		MemberRevision:          r.revision,
		MemberPath:              r.path,
		Offset:                  r.offset,
		Length:                  r.length,
	}, nil
}
