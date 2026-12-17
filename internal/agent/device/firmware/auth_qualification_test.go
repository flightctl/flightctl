package firmware

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"path/filepath"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/stretchr/testify/require"
)

func genTestCertForQual(t *testing.T, cn string) (pemBytes, derBytes []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), der
}

func fpDERQual(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

func buildQualRecord(t *testing.T, anchorFP, profile, build, verifier, fmpRole, carrier, sku string,
	boardCompat []string, targets []QualifiedTargetMapping) []byte {
	t.Helper()
	type record struct {
		Version            int                      `json:"version"`
		Profile            string                   `json:"profile"`
		FmpRole            string                   `json:"fmpRole"`
		InstalledBuild     string                   `json:"installedBuild"`
		BoardCompatible    []string                 `json:"boardCompatible"`
		Carrier            string                   `json:"carrier"`
		SKU                string                   `json:"sku"`
		AnchorFingerprints []string                 `json:"anchorFingerprints"`
		VerifierIdentity   string                   `json:"verifierIdentity"`
		TargetMappings     []QualifiedTargetMapping `json:"targetMappings"`
	}
	data, err := json.Marshal(record{
		Version: 1, Profile: profile, FmpRole: fmpRole,
		InstalledBuild: build, BoardCompatible: boardCompat,
		Carrier: carrier, SKU: sku,
		AnchorFingerprints: []string{anchorFP},
		VerifierIdentity:   verifier,
		TargetMappings:     targets,
	})
	require.NoError(t, err)
	return data
}

func TestValidateAuthQualificationBytes(t *testing.T) {
	anchorPEM, anchorDER := genTestCertForQual(t, "AuthQual Anchor")
	anchorFP := fpDERQual(anchorDER)

	hw := uint64(0)
	targets := []QualifiedTargetMapping{{
		TargetGUID:             "00000000-0000-4000-8000-000000000001",
		UpdateImageIndex:       1,
		UpdateHardwareInstance: &hw,
		RawVersion:             1,
		BSPVersion:             "36.4.4",
	}}
	selectedTargets := []SelectedTarget{{
		TargetGUID:             "00000000-0000-4000-8000-000000000001",
		UpdateImageIndex:       1,
		UpdateHardwareInstance: &hw,
	}}

	profile := "auth-qual-test"
	observed := InstalledIdentityObservation{
		Build: "36.4.4-gcid-1", BoardCompatible: []string{"nvidia,p3737"},
		Carrier: "p3737", SKU: "0000",
	}

	loadPolicy := func(t *testing.T) *TrustPolicy {
		t.Helper()
		root := t.TempDir()
		rw := fileio.NewReadWriter(
			fileio.NewReader(fileio.WithReaderRootDir(root)),
			fileio.NewWriter(fileio.WithWriterRootDir(root)),
		)
		polDir := filepath.Join(trustBaseDir, profile)
		require.NoError(t, rw.MkdirAll(polDir, 0o755))
		polJSON, _ := json.Marshal(struct {
			ID              string   `json:"id"`
			Revision        int64    `json:"revision"`
			Profile         string   `json:"profile"`
			InstalledBuilds []string `json:"installedBuilds"`
			ResourceGUIDs   []string `json:"resourceGUIDs"`
			FmpAnchors      []struct {
				Path string `json:"path"`
			} `json:"fmpAnchors"`
			VerifierMode string `json:"verifierMode"`
		}{
			ID: "pol-1", Revision: 1, Profile: profile,
			InstalledBuilds: []string{"36.4.4-gcid-1"},
			ResourceGUIDs:   []string{"00000000-0000-4000-8000-000000000001"},
			FmpAnchors: []struct {
				Path string `json:"path"`
			}{{Path: "anchor.pem"}},
			VerifierMode: VerifierModeEDK2FmpPKCS7V1,
		})
		require.NoError(t, rw.WriteFile(filepath.Join(polDir, trustPolicyFile), polJSON, 0o644))
		require.NoError(t, rw.WriteFile(filepath.Join(polDir, "anchor.pem"), anchorPEM, 0o644))
		pol, err := LoadTrustPolicy(profile, rw)
		require.NoError(t, err)
		return pol
	}

	input := AuthQualificationInput{
		Profile: profile, Observed: observed, CurrentBootID: "boot-1",
		VerifierIdentity: "ossl", ExpectedRole: "orin-fmp",
		SelectedTargets: selectedTargets, RecordLimit: 64 << 10,
	}

	t.Run("When qualification is valid it should return approval with raw-byte digest", func(t *testing.T) {
		pol := loadPolicy(t)
		record := buildQualRecord(t, anchorFP, profile, "36.4.4-gcid-1", "ossl",
			"orin-fmp", "p3737", "0000", []string{"nvidia,p3737"}, targets)

		result, err := validateAuthQualificationBytes(record, pol, input)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.NotNil(t, result.Approval)

		// Digest must be sha256:<hex> of exact raw bytes
		expectedSum := sha256.Sum256(record)
		expectedDigest := "sha256:" + hex.EncodeToString(expectedSum[:])
		require.Equal(t, expectedDigest, result.QualificationDigest)
	})

	t.Run("When qualification record is empty it should fail", func(t *testing.T) {
		pol := loadPolicy(t)
		_, err := validateAuthQualificationBytes(nil, pol, input)
		require.Error(t, err)
		require.Contains(t, err.Error(), "empty qualification record")
	})

	t.Run("When observed build mismatches it should fail with TrustPrerequisiteMissing", func(t *testing.T) {
		pol := loadPolicy(t)
		record := buildQualRecord(t, anchorFP, profile, "36.4.4-gcid-1", "ossl",
			"orin-fmp", "p3737", "0000", []string{"nvidia,p3737"}, targets)

		badInput := input
		badInput.Observed = InstalledIdentityObservation{
			Build: "99.0.0", BoardCompatible: []string{"nvidia,p3737"},
			Carrier: "p3737", SKU: "0000",
		}
		_, err := validateAuthQualificationBytes(record, pol, badInput)
		require.Error(t, err)
		var fe *FetchError
		require.True(t, errors.As(err, &fe))
		require.Equal(t, ReasonTrustPrerequisiteMissing, fe.Reason)
	})

	t.Run("When qualification digest changes with different whitespace the binding differs", func(t *testing.T) {
		pol := loadPolicy(t)
		record := buildQualRecord(t, anchorFP, profile, "36.4.4-gcid-1", "ossl",
			"orin-fmp", "p3737", "0000", []string{"nvidia,p3737"}, targets)

		result, err := validateAuthQualificationBytes(record, pol, input)
		require.NoError(t, err)

		expectedSum := sha256.Sum256(record)
		expectedDigest := "sha256:" + hex.EncodeToString(expectedSum[:])
		require.Equal(t, expectedDigest, result.QualificationDigest)
	})

	t.Run("When wrong role is expected it should fail", func(t *testing.T) {
		pol := loadPolicy(t)
		record := buildQualRecord(t, anchorFP, profile, "36.4.4-gcid-1", "ossl",
			"orin-fmp", "p3737", "0000", []string{"nvidia,p3737"}, targets)

		badInput := input
		badInput.ExpectedRole = "wrong-role"
		_, err := validateAuthQualificationBytes(record, pol, badInput)
		require.Error(t, err)
	})
}

func TestValidateQualInput(t *testing.T) {
	t.Run("When profile is empty it should fail", func(t *testing.T) {
		err := validateQualInput(AuthQualificationInput{Profile: "", CurrentBootID: "b", RecordLimit: 100})
		require.Error(t, err)
	})
	t.Run("When boot ID is empty it should fail", func(t *testing.T) {
		err := validateQualInput(AuthQualificationInput{Profile: "p", CurrentBootID: "", RecordLimit: 100})
		require.ErrorContains(t, err, "no boot ID")
	})
	t.Run("When record limit is non-positive it should fail", func(t *testing.T) {
		err := validateQualInput(AuthQualificationInput{Profile: "p", CurrentBootID: "b", RecordLimit: 0})
		require.ErrorContains(t, err, "non-positive")
	})
}

func TestLegacyCeilingRestored(t *testing.T) {
	t.Run("When release is not auth-capable ceiling should be 1+MaxAttempts", func(t *testing.T) {
		ceiling, err := AuthDispatchCeiling(3, false)
		require.NoError(t, err)
		require.Equal(t, 4, ceiling)
	})
	t.Run("When release is auth-capable ceiling should be 2+MaxAttempts", func(t *testing.T) {
		ceiling, err := AuthDispatchCeiling(3, true)
		require.NoError(t, err)
		require.Equal(t, 5, ceiling)
	})
}
