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
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/systeminfo"
	"github.com/stretchr/testify/require"
)

func genCert(t *testing.T, cn string) (pemBytes, derBytes []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), der
}

func fpDER(der []byte) string { sum := sha256.Sum256(der); return hex.EncodeToString(sum[:]) }

func writePolicy(t *testing.T, rw fileio.ReadWriter, profile string, pol trustPolicyJSON, certs map[string][]byte) {
	t.Helper()
	dir := filepath.Join(trustBaseDir, profile)
	require.NoError(t, rw.MkdirAll(dir, 0o755))
	data, err := json.Marshal(pol)
	require.NoError(t, err)
	require.NoError(t, rw.WriteFile(filepath.Join(dir, trustPolicyFile), data, 0o644))
	for name, content := range certs {
		require.NoError(t, rw.WriteFile(filepath.Join(dir, name), content, 0o644))
	}
}

func basePol(profile string) trustPolicyJSON {
	return trustPolicyJSON{ID: "pol-1", Revision: 1, Profile: profile,
		InstalledBuilds: []string{"36.4.4-gcid-1"}, ResourceGUIDs: []string{"00000000-0000-4000-8000-000000000001"},
		FmpAnchors: []trustAnchorJSON{{Path: "anchor.pem"}}, VerifierMode: VerifierModeEDK2FmpPKCS7V1}
}

func newRW(root string) fileio.ReadWriter {
	return fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(root)), fileio.NewWriter(fileio.WithWriterRootDir(root)))
}

func loadEDK2TestRoot(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/edk2-testroot.cer")
	require.NoError(t, err)
	require.Equal(t, 1008, len(data))
	return data
}

type testBinding struct {
	anchorFP, profile, build, verifier, fmpRole, carrier, sku string
	boardCompat                                               []string
	targets                                                   []QualifiedTargetMapping
}

// testRecordJSON is a test-only marshal helper with explicit numeric fields.
type testRecordJSON struct {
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

func (tb testBinding) marshal(t *testing.T) ([]byte, string) {
	t.Helper()
	rec := testRecordJSON{Version: approvalRecordVersion, Profile: tb.profile, FmpRole: tb.fmpRole,
		InstalledBuild: tb.build, BoardCompatible: tb.boardCompat, Carrier: tb.carrier, SKU: tb.sku,
		AnchorFingerprints: []string{tb.anchorFP}, VerifierIdentity: tb.verifier, TargetMappings: tb.targets}
	data, err := json.Marshal(rec)
	require.NoError(t, err)
	return data, fpDER(data)
}

func (tb testBinding) wrapEnvelope(t *testing.T, extras ...[]byte) ([]byte, string) {
	t.Helper()
	recBytes, _ := tb.marshal(t)
	candidates := []json.RawMessage{json.RawMessage(recBytes)}
	for _, e := range extras {
		candidates = append(candidates, json.RawMessage(e))
	}
	env := approvalEnvelopeJSON{Version: 1, Candidates: candidates}
	data, err := json.Marshal(env)
	require.NoError(t, err)
	// Digest of ENTIRE envelope, not individual candidate
	return data, fpDER(data)
}

func (tb testBinding) input(t *testing.T, limit int64) ApprovalInput {
	t.Helper()
	data, digest := tb.marshal(t)
	if limit <= 0 {
		limit = DefaultMaxQualificationRecordBytes
	}
	return ApprovalInput{Source: &testSource{data: data}, Limit: limit,
		ExpectedDigest: digest, ExpectedRole: tb.fmpRole}
}

// testSource implements ApprovalSource for tests.
type testSource struct{ data []byte }

func (s *testSource) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(s.data)) {
		return 0, io.EOF
	}
	n := copy(p, s.data[off:])
	if off+int64(n) >= int64(len(s.data)) {
		return n, io.EOF
	}
	return n, nil
}
func (s *testSource) Size() int64 { return int64(len(s.data)) }

// readRequest records a single ReadAt call's parameters.
type readRequest struct {
	size   int
	offset int64
}

// instrumentedSource wraps a testSource and records every ReadAt call.
type instrumentedSource struct {
	inner    *testSource
	requests []readRequest
}

func (s *instrumentedSource) ReadAt(p []byte, off int64) (int, error) {
	s.requests = append(s.requests, readRequest{size: len(p), offset: off})
	return s.inner.ReadAt(p, off)
}
func (s *instrumentedSource) Size() int64    { return s.inner.Size() }
func (s *instrumentedSource) readCalls() int { return len(s.requests) }

// oversizeSource reports a large size but has no data to read.
type oversizeSource struct{ size int64 }

func (s *oversizeSource) ReadAt([]byte, int64) (int, error) {
	return 0, fmt.Errorf("unexpected ReadAt on oversize source")
}
func (s *oversizeSource) Size() int64 { return s.size }

// sizeOverrideSource reports a different size than the actual data.
type sizeOverrideSource struct {
	inner        *testSource
	reportedSize int64
}

func (s *sizeOverrideSource) ReadAt(p []byte, off int64) (int, error) {
	return s.inner.ReadAt(p, off)
}
func (s *sizeOverrideSource) Size() int64 { return s.reportedSize }

func goodBinding(anchorFP string) testBinding {
	hw := uint64(0)
	return testBinding{anchorFP: anchorFP, profile: "q", fmpRole: "orin-fmp", build: "36.4.4-gcid-1",
		verifier: "ossl", boardCompat: []string{"nvidia,p3737"}, carrier: "p3737", sku: "0000",
		targets: []QualifiedTargetMapping{{TargetGUID: "00000000-0000-4000-8000-000000000001",
			UpdateImageIndex: 1, UpdateHardwareInstance: &hw, RawVersion: 1, BSPVersion: "36.4.4"}}}
}

func goodObserved() InstalledIdentityObservation {
	return InstalledIdentityObservation{Build: "36.4.4-gcid-1",
		BoardCompatible: []string{"nvidia,p3737"}, Carrier: "p3737", SKU: "0000"}
}

func goodSelected() []SelectedTarget {
	hw := uint64(0)
	return []SelectedTarget{{TargetGUID: "00000000-0000-4000-8000-000000000001",
		UpdateImageIndex: 1, UpdateHardwareInstance: &hw}}
}

// --- LoadTrustPolicy tests ---

func TestLoadTrustPolicy(t *testing.T) {
	anchorPEM, anchorDER := genCert(t, "Test")
	anchorFP := fpDER(anchorDER)
	tests := []struct {
		name, profile, wantErr string
		setup                  func(*testing.T, fileio.ReadWriter)
		check                  func(*testing.T, *TrustPolicy)
	}{
		{"valid PEM", "v", "", func(t *testing.T, rw fileio.ReadWriter) {
			writePolicy(t, rw, "v", basePol("v"), map[string][]byte{"anchor.pem": anchorPEM})
		},
			func(t *testing.T, p *TrustPolicy) { require.Equal(t, anchorFP, p.FmpAnchors[0].Fingerprint) }},
		{"missing policy", "none", "cannot read", func(*testing.T, fileio.ReadWriter) {}, nil},
		{"extra PEM material", "e", "extra material", func(t *testing.T, rw fileio.ReadWriter) {
			writePolicy(t, rw, "e", basePol("e"), map[string][]byte{"anchor.pem": append(append([]byte{}, anchorPEM...), []byte("junk")...)})
		}, nil},
		{"invalid X.509", "b", "cannot parse X.509", func(t *testing.T, rw fileio.ReadWriter) {
			writePolicy(t, rw, "b", basePol("b"), map[string][]byte{"anchor.pem": []byte("garbage")})
		}, nil},
		{"duplicate anchor", "u", "duplicate anchor", func(t *testing.T, rw fileio.ReadWriter) {
			pol := basePol("u")
			pol.FmpAnchors = []trustAnchorJSON{{Path: "a.pem"}, {Path: "b.pem"}}
			writePolicy(t, rw, "u", pol, map[string][]byte{"a.pem": anchorPEM, "b.pem": anchorPEM})
		}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			rw := newRW(root)
			tt.setup(t, rw)
			p, err := LoadTrustPolicy(tt.profile, rw)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			if tt.check != nil {
				tt.check(t, p)
			}
		})
	}
}

// --- EDK II TestRoot built-in rejection ---

func TestEDK2TestRootBuiltInRejection(t *testing.T) {
	edk2DER := loadEDK2TestRoot(t)
	t.Run("When DER SHA-256 matches documented fingerprint", func(t *testing.T) {
		require.Equal(t, edk2TestRootFingerprint, fpDER(edk2DER))
	})
	t.Run("When configured as anchor it should be rejected at built-in check", func(t *testing.T) {
		root := t.TempDir()
		rw := newRW(root)
		writePolicy(t, rw, "edk2r", basePol("edk2r"), map[string][]byte{"anchor.pem": edk2DER})
		_, err := LoadTrustPolicy("edk2r", rw)
		require.ErrorContains(t, err, "EDK II TestRoot development certificate")
		var fe *FetchError
		require.True(t, errors.As(err, &fe))
		require.Equal(t, ReasonTrustPrerequisiteMissing, fe.Reason)
	})
	t.Run("When synthetic anchor is used it should load", func(t *testing.T) {
		prodPEM, _ := genCert(t, "Prod")
		root := t.TempDir()
		rw := newRW(root)
		writePolicy(t, rw, "ep", basePol("ep"), map[string][]byte{"anchor.pem": prodPEM})
		_, err := LoadTrustPolicy("ep", rw)
		require.NoError(t, err)
	})
	t.Run("When configured deny entry exists it should work independently", func(t *testing.T) {
		synPEM, synDER := genCert(t, "Denied")
		synFP := fpDER(synDER)
		root := t.TempDir()
		rw := newRW(root)
		pol := basePol("ed")
		pol.DeniedCerts = []certFingerprintJSON{{Fingerprint: synFP, Reason: "test"}}
		writePolicy(t, rw, "ed", pol, map[string][]byte{"anchor.pem": synPEM})
		_, err := LoadTrustPolicy("ed", rw)
		require.ErrorContains(t, err, "deny list")
	})
}

// --- Bounded read tests ---

func TestApprovalRecordBoundedRead(t *testing.T) {
	anchorPEM, anchorDER := genCert(t, "BoundTest")
	anchorFP := fpDER(anchorDER)
	root := t.TempDir()
	rw := newRW(root)
	writePolicy(t, rw, "q", basePol("q"), map[string][]byte{"anchor.pem": anchorPEM})
	p, err := LoadTrustPolicy("q", rw)
	require.NoError(t, err)

	tb := goodBinding(anchorFP)
	recBytes, recDigest := tb.marshal(t)
	recLen := int64(len(recBytes))

	t.Run("When source size exceeds limit it should produce ResourceLimitExceeded with no ReadAt call", func(t *testing.T) {
		src := &oversizeSource{size: recLen + 100}
		inp := ApprovalInput{Source: src, Limit: recLen, ExpectedDigest: recDigest, ExpectedRole: "orin-fmp"}
		_, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.Error(t, err)
		var fe *FetchError
		require.True(t, errors.As(err, &fe))
		require.Equal(t, ReasonResourceLimitExceeded, fe.Reason)
		require.Equal(t, QualificationRecordBudget, fe.ExceededBudget)
	})

	t.Run("When source size is exactly at limit it should read and accept", func(t *testing.T) {
		isrc := &instrumentedSource{inner: &testSource{data: recBytes}}
		inp := ApprovalInput{Source: isrc, Limit: recLen, ExpectedDigest: recDigest, ExpectedRole: "orin-fmp"}
		va, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.NoError(t, err)
		require.Equal(t, recDigest, va.Digest)
		require.Equal(t, 1, isrc.readCalls(), "exactly one ReadAt call for exact-limit input")
	})

	t.Run("When source size is within limit it should accept", func(t *testing.T) {
		inp := ApprovalInput{Source: &testSource{data: recBytes}, Limit: recLen + 100, ExpectedDigest: recDigest, ExpectedRole: "orin-fmp"}
		va, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.NoError(t, err)
		require.Equal(t, recDigest, va.Digest)
	})

	t.Run("When source is nil it should fail with TrustPrerequisiteMissing", func(t *testing.T) {
		inp := ApprovalInput{Source: nil, Limit: recLen, ExpectedDigest: recDigest, ExpectedRole: "orin-fmp"}
		_, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.ErrorContains(t, err, "no independently provisioned")
	})

	t.Run("When source returns short read it should fail with no approval", func(t *testing.T) {
		// Source claims size=recLen but only provides half the bytes.
		short := &testSource{data: recBytes[:recLen/2]}
		inp := ApprovalInput{Source: &sizeOverrideSource{inner: short, reportedSize: recLen}, Limit: recLen + 100, ExpectedDigest: recDigest, ExpectedRole: "orin-fmp"}
		va, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.Error(t, err)
		require.Nil(t, va)
	})

	t.Run("When negative limit it should fail with TrustPrerequisiteMissing not default", func(t *testing.T) {
		inp := ApprovalInput{Source: &testSource{data: recBytes}, Limit: -1,
			ExpectedDigest: recDigest, ExpectedRole: "orin-fmp"}
		va, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.Error(t, err)
		require.Nil(t, va)
		require.ErrorContains(t, err, "negative")
	})
}

// --- Bounded read guard shared budget tests ---

func TestBoundedReaderAtSharedBudget(t *testing.T) {
	data := []byte("hello world, this is test data for budget checks!!")
	inner := &testSource{data: data}

	t.Run("When first read consumes budget then second exceeding remaining is rejected without underlying call", func(t *testing.T) {
		isrc := &instrumentedSource{inner: inner}
		bounded := newBoundedReaderAt(isrc, int64(len(data)), int64(len(data)))
		// First read: consume 10 bytes (pre-reserved).
		buf1 := make([]byte, 10)
		n, err := bounded.ReadAt(buf1, 0)
		require.Equal(t, 10, n)
		require.NoError(t, err)
		require.Equal(t, 1, isrc.readCalls())
		// Second read: request more than remaining (len(data)-10 + 1).
		buf2 := make([]byte, len(data)-10+1)
		_, err = bounded.ReadAt(buf2, 10)
		require.Error(t, err)
		var fe *FetchError
		require.True(t, errors.As(err, &fe))
		require.Equal(t, ReasonResourceLimitExceeded, fe.Reason)
		require.Equal(t, QualificationRecordBudget, fe.ExceededBudget)
		// Counter must NOT have incremented — budget was pre-reserved, no underlying ReadAt.
		require.Equal(t, 1, isrc.readCalls(), "no underlying ReadAt on budget exceeded")
	})

	t.Run("When two reads fit within budget both should succeed", func(t *testing.T) {
		isrc := &instrumentedSource{inner: inner}
		bounded := newBoundedReaderAt(isrc, int64(len(data)), int64(len(data)))
		buf1 := make([]byte, len(data)-5)
		n1, err := bounded.ReadAt(buf1, 0)
		require.Equal(t, len(data)-5, n1)
		require.NoError(t, err)
		// Small final chunk.
		buf2 := make([]byte, 5)
		n2, err := bounded.ReadAt(buf2, int64(len(data)-5))
		require.Equal(t, 5, n2)
		// ReadAt at exact end may return EOF, that's ok.
		if err != nil {
			require.Equal(t, io.EOF, err)
		}
		require.Equal(t, 2, isrc.readCalls())
	})

	t.Run("When offset overflows it should return budget error", func(t *testing.T) {
		bounded := newBoundedReaderAt(inner, int64(len(data)), 1000)
		buf := make([]byte, 10)
		_, err := bounded.ReadAt(buf, -1)
		require.Error(t, err)
		var fe *FetchError
		require.True(t, errors.As(err, &fe))
		require.Equal(t, ReasonResourceLimitExceeded, fe.Reason)
	})
}

// --- Strict JSON field validation tests ---

func TestStrictJSONFieldValidation(t *testing.T) {
	anchorPEM, anchorDER := genCert(t, "Strict")
	anchorFP := fpDER(anchorDER)
	root := t.TempDir()
	rw := newRW(root)
	writePolicy(t, rw, "q", basePol("q"), map[string][]byte{"anchor.pem": anchorPEM})
	p, err := LoadTrustPolicy("q", rw)
	require.NoError(t, err)

	t.Run("When record has duplicate key it should reject", func(t *testing.T) {
		hw := uint64(0)
		dup := fmt.Sprintf(`{"version":1,"profile":"q","profile":"q","fmpRole":"orin-fmp","installedBuild":"36.4.4-gcid-1","boardCompatible":["nvidia,p3737"],"carrier":"p3737","sku":"0000","anchorFingerprints":["%s"],"verifierIdentity":"ossl","targetMappings":[{"targetGUID":"00000000-0000-4000-8000-000000000001","updateImageIndex":1,"updateHardwareInstance":%d,"rawVersion":1,"bspVersion":"36.4.4"}]}`, anchorFP, hw)
		digest := fpDER([]byte(dup))
		inp := ApprovalInput{Source: &testSource{data: []byte(dup)}, Limit: DefaultMaxQualificationRecordBytes,
			ExpectedDigest: digest, ExpectedRole: "orin-fmp"}
		_, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.Error(t, err)
		require.ErrorContains(t, err, "duplicate")
	})

	t.Run("When record has unknown field it should reject", func(t *testing.T) {
		hw := uint64(0)
		extra := fmt.Sprintf(`{"version":1,"profile":"q","fmpRole":"orin-fmp","installedBuild":"36.4.4-gcid-1","boardCompatible":["nvidia,p3737"],"carrier":"p3737","sku":"0000","anchorFingerprints":["%s"],"verifierIdentity":"ossl","targetMappings":[{"targetGUID":"00000000-0000-4000-8000-000000000001","updateImageIndex":1,"updateHardwareInstance":%d,"rawVersion":1,"bspVersion":"36.4.4"}],"extra":"bad"}`, anchorFP, hw)
		digest := fpDER([]byte(extra))
		inp := ApprovalInput{Source: &testSource{data: []byte(extra)}, Limit: DefaultMaxQualificationRecordBytes,
			ExpectedDigest: digest, ExpectedRole: "orin-fmp"}
		_, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.Error(t, err)
		require.ErrorContains(t, err, "unknown")
	})

	t.Run("When target mapping has duplicate key it should reject", func(t *testing.T) {
		dup := fmt.Sprintf(`{"version":1,"profile":"q","fmpRole":"orin-fmp","installedBuild":"36.4.4-gcid-1","boardCompatible":["nvidia,p3737"],"carrier":"p3737","sku":"0000","anchorFingerprints":["%s"],"verifierIdentity":"ossl","targetMappings":[{"targetGUID":"00000000-0000-4000-8000-000000000001","updateImageIndex":1,"updateImageIndex":2,"rawVersion":1,"bspVersion":"36.4.4"}]}`, anchorFP)
		digest := fpDER([]byte(dup))
		inp := ApprovalInput{Source: &testSource{data: []byte(dup)}, Limit: DefaultMaxQualificationRecordBytes,
			ExpectedDigest: digest, ExpectedRole: "orin-fmp"}
		_, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.Error(t, err)
		require.ErrorContains(t, err, "duplicate")
	})

	t.Run("When required field updateImageIndex is null it should reject", func(t *testing.T) {
		nullIdx := fmt.Sprintf(`{"version":1,"profile":"q","fmpRole":"orin-fmp","installedBuild":"36.4.4-gcid-1","boardCompatible":["nvidia,p3737"],"carrier":"p3737","sku":"0000","anchorFingerprints":["%s"],"verifierIdentity":"ossl","targetMappings":[{"targetGUID":"00000000-0000-4000-8000-000000000001","updateImageIndex":null,"rawVersion":1,"bspVersion":"36.4.4"}]}`, anchorFP)
		digest := fpDER([]byte(nullIdx))
		inp := ApprovalInput{Source: &testSource{data: []byte(nullIdx)}, Limit: DefaultMaxQualificationRecordBytes,
			ExpectedDigest: digest, ExpectedRole: "orin-fmp"}
		_, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.Error(t, err)
		require.ErrorContains(t, err, "null")
	})

	t.Run("When required field rawVersion is null it should reject", func(t *testing.T) {
		nullRV := fmt.Sprintf(`{"version":1,"profile":"q","fmpRole":"orin-fmp","installedBuild":"36.4.4-gcid-1","boardCompatible":["nvidia,p3737"],"carrier":"p3737","sku":"0000","anchorFingerprints":["%s"],"verifierIdentity":"ossl","targetMappings":[{"targetGUID":"00000000-0000-4000-8000-000000000001","updateImageIndex":1,"rawVersion":null,"bspVersion":"36.4.4"}]}`, anchorFP)
		digest := fpDER([]byte(nullRV))
		inp := ApprovalInput{Source: &testSource{data: []byte(nullRV)}, Limit: DefaultMaxQualificationRecordBytes,
			ExpectedDigest: digest, ExpectedRole: "orin-fmp"}
		_, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.Error(t, err)
		require.ErrorContains(t, err, "null")
	})
}

// --- Candidate cardinality tests ---

func TestApprovalCandidateCardinality(t *testing.T) {
	anchorPEM, anchorDER := genCert(t, "Cand")
	anchorFP := fpDER(anchorDER)
	root := t.TempDir()
	rw := newRW(root)
	writePolicy(t, rw, "q", basePol("q"), map[string][]byte{"anchor.pem": anchorPEM})
	p, err := LoadTrustPolicy("q", rw)
	require.NoError(t, err)

	tb := goodBinding(anchorFP)
	unrelatedBytes, _ := testBinding{anchorFP: anchorFP, profile: "other", fmpRole: "other",
		build: "99.0", verifier: "v2", boardCompat: []string{"x"}, carrier: "x", sku: "x",
		targets: []QualifiedTargetMapping{{TargetGUID: "00000000-0000-4000-8000-000000000001",
			UpdateImageIndex: 1, RawVersion: 2, BSPVersion: "99.0"}}}.marshal(t)

	t.Run("When envelope has exactly 1 contextual match it should validate", func(t *testing.T) {
		envBytes, envDigest := tb.wrapEnvelope(t, unrelatedBytes)
		inp := ApprovalInput{Source: &testSource{data: envBytes}, Limit: DefaultMaxQualificationRecordBytes,
			ExpectedDigest: envDigest, ExpectedRole: "orin-fmp"}
		va, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.NoError(t, err)
		require.Equal(t, envDigest, va.Digest)
	})

	t.Run("When envelope has 0 contextual matches it should fail", func(t *testing.T) {
		// All candidates have wrong role for the expected context.
		env := approvalEnvelopeJSON{Version: 1, Candidates: []json.RawMessage{json.RawMessage(unrelatedBytes)}}
		envBytes, _ := json.Marshal(env)
		envDigest := fpDER(envBytes)
		inp := ApprovalInput{Source: &testSource{data: envBytes}, Limit: DefaultMaxQualificationRecordBytes,
			ExpectedDigest: envDigest, ExpectedRole: "orin-fmp"}
		_, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.ErrorContains(t, err, "no candidate matches")
	})

	t.Run("When envelope has 2 identical contextual matches it should fail", func(t *testing.T) {
		recBytes, _ := tb.marshal(t)
		env := approvalEnvelopeJSON{Version: 1, Candidates: []json.RawMessage{json.RawMessage(recBytes), json.RawMessage(recBytes)}}
		envBytes, _ := json.Marshal(env)
		envDigest := fpDER(envBytes)
		inp := ApprovalInput{Source: &testSource{data: envBytes}, Limit: DefaultMaxQualificationRecordBytes,
			ExpectedDigest: envDigest, ExpectedRole: "orin-fmp"}
		_, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.ErrorContains(t, err, "2 candidates match")
	})

	t.Run("When envelope has malformed candidate before valid match it should reject entire document", func(t *testing.T) {
		recBytes, _ := tb.marshal(t)
		// Build envelope manually to include syntactically invalid JSON in a candidate.
		envBytes := []byte(`{"version":1,"candidates":[{"version":1,"INVALID_FIELD},` + string(recBytes) + `]}`)
		envDigest := fpDER(envBytes)
		inp := ApprovalInput{Source: &testSource{data: envBytes}, Limit: DefaultMaxQualificationRecordBytes,
			ExpectedDigest: envDigest, ExpectedRole: "orin-fmp"}
		_, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.Error(t, err)
		// Malformed candidate detected via duplicate key check or decode.
		var fe *FetchError
		require.True(t, errors.As(err, &fe))
		require.Equal(t, ReasonTrustPrerequisiteMissing, fe.Reason)
	})

	t.Run("When envelope has unsupported version candidate after valid match it should reject entire document", func(t *testing.T) {
		recBytes, _ := tb.marshal(t)
		// Second candidate has unsupported version.
		badVersion := []byte(`{"version":99,"profile":"q","fmpRole":"orin-fmp","installedBuild":"36.4.4-gcid-1","boardCompatible":["nvidia,p3737"],"carrier":"p3737","sku":"0000","anchorFingerprints":["0000000000000000000000000000000000000000000000000000000000000000"],"verifierIdentity":"ossl","targetMappings":[{"targetGUID":"00000000-0000-4000-8000-000000000001","updateImageIndex":1,"rawVersion":1,"bspVersion":"36.4.4"}]}`)
		env := approvalEnvelopeJSON{Version: 1, Candidates: []json.RawMessage{json.RawMessage(recBytes), json.RawMessage(badVersion)}}
		envBytes, _ := json.Marshal(env)
		envDigest := fpDER(envBytes)
		inp := ApprovalInput{Source: &testSource{data: envBytes}, Limit: DefaultMaxQualificationRecordBytes,
			ExpectedDigest: envDigest, ExpectedRole: "orin-fmp"}
		_, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.Error(t, err)
		require.ErrorContains(t, err, "malformed candidate")
	})

	t.Run("When envelope has 2 byte-distinct candidates with same context it should fail", func(t *testing.T) {
		// Same context but different BSP version → different bytes, same context match.
		hw := uint64(0)
		tb2 := goodBinding(anchorFP)
		tb2.targets = []QualifiedTargetMapping{{TargetGUID: "00000000-0000-4000-8000-000000000001",
			UpdateImageIndex: 1, UpdateHardwareInstance: &hw, RawVersion: 2, BSPVersion: "36.5.0"}}
		rec1Bytes, _ := tb.marshal(t)
		rec2Bytes, _ := tb2.marshal(t)
		require.NotEqual(t, rec1Bytes, rec2Bytes, "byte-distinct")
		env := approvalEnvelopeJSON{Version: 1, Candidates: []json.RawMessage{json.RawMessage(rec1Bytes), json.RawMessage(rec2Bytes)}}
		envBytes, _ := json.Marshal(env)
		envDigest := fpDER(envBytes)
		inp := ApprovalInput{Source: &testSource{data: envBytes}, Limit: DefaultMaxQualificationRecordBytes,
			ExpectedDigest: envDigest, ExpectedRole: "orin-fmp"}
		_, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.ErrorContains(t, err, "2 candidates match")
	})
}

// --- Field validation tests ---

func TestApprovalFieldValidation(t *testing.T) {
	anchorPEM, anchorDER := genCert(t, "Field")
	anchorFP := fpDER(anchorDER)
	root := t.TempDir()
	rw := newRW(root)
	writePolicy(t, rw, "q", basePol("q"), map[string][]byte{"anchor.pem": anchorPEM})
	p, err := LoadTrustPolicy("q", rw)
	require.NoError(t, err)

	// Blank required fields fail at evidence validation (before context matching)
	// with typed "malformed candidate" error.
	blankTests := []struct {
		name    string
		mutate  func(*testBinding)
		wantErr string
	}{
		{"missing FMP role", func(tb *testBinding) { tb.fmpRole = "" }, "blank FMP role"},
		{"missing build", func(tb *testBinding) { tb.build = "" }, "blank installed build"},
		{"missing carrier", func(tb *testBinding) { tb.carrier = "" }, "blank carrier"},
		{"missing SKU", func(tb *testBinding) { tb.sku = "" }, "blank SKU"},
		{"empty board", func(tb *testBinding) { tb.boardCompat = []string{} }, "no board compatible"},
	}
	for _, tt := range blankTests {
		t.Run(tt.name, func(t *testing.T) {
			tb := goodBinding(anchorFP)
			tt.mutate(&tb)
			recBytes, _ := tb.marshal(t)
			recDigest := fpDER(recBytes)
			inp := ApprovalInput{Source: &testSource{data: recBytes}, Limit: DefaultMaxQualificationRecordBytes,
				ExpectedDigest: recDigest, ExpectedRole: "orin-fmp"}
			va, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
			require.Error(t, err)
			require.Nil(t, va)
			require.ErrorContains(t, err, tt.wantErr)
			var fe *FetchError
			require.True(t, errors.As(err, &fe))
			require.Equal(t, ReasonTrustPrerequisiteMissing, fe.Reason)
		})
	}
	// Wrong-value fields fail at context matching with "no candidate matches".
	wrongTests := []struct {
		name   string
		mutate func(*testBinding)
	}{
		{"wrong FMP role", func(tb *testBinding) { tb.fmpRole = "wrong-role" }},
		{"wrong build", func(tb *testBinding) { tb.build = "99.0" }},
		{"wrong verifier", func(tb *testBinding) { tb.verifier = "other" }},
		{"wrong board", func(tb *testBinding) { tb.boardCompat = []string{"other"} }},
		{"wrong anchor", func(tb *testBinding) {
			tb.anchorFP = "0000000000000000000000000000000000000000000000000000000000000000"
		}},
	}
	for _, tt := range wrongTests {
		t.Run(tt.name, func(t *testing.T) {
			tb := goodBinding(anchorFP)
			tt.mutate(&tb)
			recBytes, _ := tb.marshal(t)
			recDigest := fpDER(recBytes)
			inp := ApprovalInput{Source: &testSource{data: recBytes}, Limit: DefaultMaxQualificationRecordBytes,
				ExpectedDigest: recDigest, ExpectedRole: "orin-fmp"}
			_, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
			require.Error(t, err)
			require.ErrorContains(t, err, "no candidate matches")
		})
	}
}

// --- Target identity tests ---

func TestApprovalTargetIdentity(t *testing.T) {
	anchorPEM, anchorDER := genCert(t, "Tgt")
	anchorFP := fpDER(anchorDER)
	root := t.TempDir()
	rw := newRW(root)
	writePolicy(t, rw, "q", basePol("q"), map[string][]byte{"anchor.pem": anchorPEM})
	p, err := LoadTrustPolicy("q", rw)
	require.NoError(t, err)

	tb := goodBinding(anchorFP)

	// With context-based selection, mismatched selected targets mean the
	// candidate doesn't match context → "no candidate matches".
	t.Run("When selected target has wrong image index it should fail", func(t *testing.T) {
		hw := uint64(0)
		sel := []SelectedTarget{{TargetGUID: "00000000-0000-4000-8000-000000000001", UpdateImageIndex: 99, UpdateHardwareInstance: &hw}}
		_, err := p.ValidateApprovalRecord(tb.input(t, 0), goodObserved(), "ossl", sel)
		require.ErrorContains(t, err, "no candidate matches")
	})

	t.Run("When selected target has wrong hardware instance it should fail", func(t *testing.T) {
		wrongHW := uint64(42)
		sel := []SelectedTarget{{TargetGUID: "00000000-0000-4000-8000-000000000001", UpdateImageIndex: 1, UpdateHardwareInstance: &wrongHW}}
		_, err := p.ValidateApprovalRecord(tb.input(t, 0), goodObserved(), "ossl", sel)
		require.ErrorContains(t, err, "no candidate matches")
	})

	t.Run("When selected has nil instance vs approved zero it should fail", func(t *testing.T) {
		sel := []SelectedTarget{{TargetGUID: "00000000-0000-4000-8000-000000000001", UpdateImageIndex: 1, UpdateHardwareInstance: nil}}
		_, err := p.ValidateApprovalRecord(tb.input(t, 0), goodObserved(), "ossl", sel)
		require.ErrorContains(t, err, "no candidate matches")
	})

	t.Run("When selected has extra target beyond approved it should fail", func(t *testing.T) {
		hw := uint64(0)
		sel := append(goodSelected(), SelectedTarget{TargetGUID: "00000000-0000-4000-8000-000000000002", UpdateImageIndex: 2, UpdateHardwareInstance: &hw})
		_, err := p.ValidateApprovalRecord(tb.input(t, 0), goodObserved(), "ossl", sel)
		require.ErrorContains(t, err, "no candidate matches")
	})

	t.Run("When exact match it should pass", func(t *testing.T) {
		va, err := p.ValidateApprovalRecord(tb.input(t, 0), goodObserved(), "ossl", goodSelected())
		require.NoError(t, err)
		require.NotEmpty(t, va.Digest)
	})
}

// --- Missing independent pin ---

func TestApprovalMissingPin(t *testing.T) {
	anchorPEM, anchorDER := genCert(t, "Pin")
	anchorFP := fpDER(anchorDER)
	root := t.TempDir()
	rw := newRW(root)
	writePolicy(t, rw, "q", basePol("q"), map[string][]byte{"anchor.pem": anchorPEM})
	p, err := LoadTrustPolicy("q", rw)
	require.NoError(t, err)

	tb := goodBinding(anchorFP)
	recBytes, _ := tb.marshal(t)
	inp := ApprovalInput{Source: &testSource{data: recBytes}, Limit: DefaultMaxQualificationRecordBytes, ExpectedDigest: "", ExpectedRole: "orin-fmp"}
	_, err = p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
	require.ErrorContains(t, err, "no independent expected digest")
}

// --- Unknown fields rejection ---

func TestApprovalUnknownFields(t *testing.T) {
	anchorPEM, anchorDER := genCert(t, "Unk")
	anchorFP := fpDER(anchorDER)
	root := t.TempDir()
	rw := newRW(root)
	writePolicy(t, rw, "q", basePol("q"), map[string][]byte{"anchor.pem": anchorPEM})
	p, err := LoadTrustPolicy("q", rw)
	require.NoError(t, err)

	hw := uint64(0)
	extra := fmt.Sprintf(`{"version":1,"profile":"q","fmpRole":"orin-fmp","installedBuild":"36.4.4-gcid-1","boardCompatible":["nvidia,p3737"],"carrier":"p3737","sku":"0000","anchorFingerprints":["%s"],"verifierIdentity":"ossl","targetMappings":[{"targetGUID":"00000000-0000-4000-8000-000000000001","updateImageIndex":1,"updateHardwareInstance":%d,"rawVersion":1,"bspVersion":"36.4.4"}],"extra":"bad"}`, anchorFP, hw)
	digest := fpDER([]byte(extra))
	inp := ApprovalInput{Source: &testSource{data: []byte(extra)}, Limit: DefaultMaxQualificationRecordBytes, ExpectedDigest: digest, ExpectedRole: "orin-fmp"}
	_, err = p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
	// Unknown fields cause strict field validation failure.
	require.Error(t, err)
	require.ErrorContains(t, err, "unknown")
}

// --- TC-NFR6-01 ---

func TestTCNFR6_01_MissingPrerequisiteFailsClosed(t *testing.T) {
	t.Run("When trust policy absent", func(t *testing.T) {
		root := t.TempDir()
		_, err := LoadTrustPolicy("none", newRW(root))
		var fe *FetchError
		require.True(t, errors.As(err, &fe))
		require.Equal(t, ReasonTrustPrerequisiteMissing, fe.Reason)
	})
	t.Run("When reader is nil", func(t *testing.T) {
		anchorPEM, _ := genCert(t, "N601")
		root := t.TempDir()
		rw := newRW(root)
		writePolicy(t, rw, "q", basePol("q"), map[string][]byte{"anchor.pem": anchorPEM})
		p, _ := LoadTrustPolicy("q", rw)
		_, err := p.ValidateApprovalRecord(ApprovalInput{Source: nil, Limit: DefaultMaxQualificationRecordBytes, ExpectedDigest: "x", ExpectedRole: "orin-fmp"}, goodObserved(), "", nil)
		require.ErrorContains(t, err, "no independently provisioned")
	})
}

// --- TC-NFR6-03 ---

func TestTCNFR6_03_ExactTrustBinding(t *testing.T) {
	anchorPEM, anchorDER := genCert(t, "N603")
	anchorFP := fpDER(anchorDER)
	root := t.TempDir()
	rw := newRW(root)
	writePolicy(t, rw, "q", basePol("q"), map[string][]byte{"anchor.pem": anchorPEM})
	p, _ := LoadTrustPolicy("q", rw)
	tb := goodBinding(anchorFP)

	t.Run("When exact binding matches it should pass", func(t *testing.T) {
		va, err := p.ValidateApprovalRecord(tb.input(t, 0), goodObserved(), "ossl", goodSelected())
		require.NoError(t, err)
		require.NotEmpty(t, va.Digest)
		require.Equal(t, "orin-fmp", va.Binding.FmpRole)
	})
	// With context-based selection, observed mismatches mean no candidate matches.
	t.Run("When observed build mismatches", func(t *testing.T) {
		bad := goodObserved()
		bad.Build = "99.0"
		_, err := p.ValidateApprovalRecord(tb.input(t, 0), bad, "ossl", goodSelected())
		require.ErrorContains(t, err, "no candidate matches")
	})
	t.Run("When board mismatches", func(t *testing.T) {
		bad := goodObserved()
		bad.BoardCompatible = []string{"other"}
		_, err := p.ValidateApprovalRecord(tb.input(t, 0), bad, "ossl", goodSelected())
		require.ErrorContains(t, err, "no candidate matches")
	})
	t.Run("When observed carrier blank it should fail", func(t *testing.T) {
		bad := goodObserved()
		bad.Carrier = ""
		_, err := p.ValidateApprovalRecord(tb.input(t, 0), bad, "ossl", goodSelected())
		require.ErrorContains(t, err, "no candidate matches")
	})
}

// --- TC-NFR8-10: cert rotation invalidates old approval ---

func TestTCNFR8_10_CertRotationInvalidatesApproval(t *testing.T) {
	cert1PEM, cert1DER := genCert(t, "Orig")
	cert1FP := fpDER(cert1DER)
	cert2PEM, cert2DER := genCert(t, "Repl")
	cert2FP := fpDER(cert2DER)
	root := t.TempDir()
	rw := newRW(root)
	writePolicy(t, rw, "q", basePol("q"), map[string][]byte{"anchor.pem": cert1PEM})
	p1, err := LoadTrustPolicy("q", rw)
	require.NoError(t, err)

	tb := goodBinding(cert1FP)

	t.Run("When original anchor matches it should pass", func(t *testing.T) {
		va, err := p1.ValidateApprovalRecord(tb.input(t, 0), goodObserved(), "ossl", goodSelected())
		require.NoError(t, err)
		require.NotEmpty(t, va.Digest)
	})

	// Replace cert at same path, same revision.
	dir := filepath.Join(root, trustBaseDir, "q")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "anchor.pem"), cert2PEM, 0o600))
	p2, err := LoadTrustPolicy("q", rw)
	require.NoError(t, err)

	t.Run("When old approval used after rotation it should fail with TrustPrerequisiteMissing", func(t *testing.T) {
		_, err := p2.ValidateApprovalRecord(tb.input(t, 0), goodObserved(), "ossl", goodSelected())
		// Old record's anchors don't match rotated policy → no context match.
		require.ErrorContains(t, err, "no candidate matches")
		var fe *FetchError
		require.True(t, errors.As(err, &fe))
		require.Equal(t, ReasonTrustPrerequisiteMissing, fe.Reason)
	})

	t.Run("When new approval matches rotated anchor it should pass", func(t *testing.T) {
		tb2 := goodBinding(cert2FP)
		va, err := p2.ValidateApprovalRecord(tb2.input(t, 0), goodObserved(), "ossl", goodSelected())
		require.NoError(t, err)
		require.NotEmpty(t, va.Digest)
	})
}

// --- Unstable source size ---

func TestUnstableSourceSize(t *testing.T) {
	anchorPEM, anchorDER := genCert(t, "Unstable")
	anchorFP := fpDER(anchorDER)
	root := t.TempDir()
	rw := newRW(root)
	writePolicy(t, rw, "q", basePol("q"), map[string][]byte{"anchor.pem": anchorPEM})
	p, err := LoadTrustPolicy("q", rw)
	require.NoError(t, err)

	tb := goodBinding(anchorFP)
	recBytes, recDigest := tb.marshal(t)

	// Source changes size after first read (via size override).
	t.Run("When source size changes after read it should reject with no approval", func(t *testing.T) {
		src := &unstableSource{data: recBytes, initialSize: int64(len(recBytes)), postReadSize: int64(len(recBytes)) + 1}
		inp := ApprovalInput{Source: src, Limit: DefaultMaxQualificationRecordBytes,
			ExpectedDigest: recDigest, ExpectedRole: "orin-fmp"}
		va, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.Error(t, err)
		require.Nil(t, va)
		require.ErrorContains(t, err, "size changed")
	})
}

// unstableSource returns different sizes before and after a read.
type unstableSource struct {
	data         []byte
	initialSize  int64
	postReadSize int64
	readCalled   bool
}

func (s *unstableSource) ReadAt(p []byte, off int64) (int, error) {
	s.readCalled = true
	n := copy(p, s.data[off:])
	return n, nil
}
func (s *unstableSource) Size() int64 {
	if s.readCalled {
		return s.postReadSize
	}
	return s.initialSize
}

// --- Incomplete evidence sibling tests ---

func TestIncompleteEvidenceSibling(t *testing.T) {
	anchorPEM, anchorDER := genCert(t, "IncSib")
	anchorFP := fpDER(anchorDER)
	root := t.TempDir()
	rw := newRW(root)
	writePolicy(t, rw, "q", basePol("q"), map[string][]byte{"anchor.pem": anchorPEM})
	p, err := LoadTrustPolicy("q", rw)
	require.NoError(t, err)

	tb := goodBinding(anchorFP)
	validBytes, _ := tb.marshal(t)

	for name, profile := range map[string]string{"empty profile": "", "whitespace-only profile": " \t"} {
		t.Run(name, func(t *testing.T) {
			sibling := goodBinding(anchorFP)
			sibling.profile = profile
			incompleteBytes, _ := sibling.marshal(t)
			for _, tc := range []struct {
				name   string
				first  []byte
				second []byte
			}{
				{"before valid match", incompleteBytes, validBytes},
				{"after valid match", validBytes, incompleteBytes},
			} {
				t.Run(tc.name, func(t *testing.T) {
					env := approvalEnvelopeJSON{Version: 1,
						Candidates: []json.RawMessage{json.RawMessage(tc.first), json.RawMessage(tc.second)}}
					envBytes, err := json.Marshal(env)
					require.NoError(t, err)
					inp := ApprovalInput{Source: &testSource{data: envBytes}, Limit: DefaultMaxQualificationRecordBytes,
						ExpectedDigest: fpDER(envBytes), ExpectedRole: "orin-fmp"}
					va, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
					require.Nil(t, va)
					var fe *FetchError
					require.ErrorAs(t, err, &fe)
					require.Equal(t, ReasonTrustPrerequisiteMissing, fe.Reason)
				})
			}
		})
	}
}

// --- Trailing data test ---

func TestTrailingData(t *testing.T) {
	anchorPEM, anchorDER := genCert(t, "Trail")
	anchorFP := fpDER(anchorDER)
	root := t.TempDir()
	rw := newRW(root)
	writePolicy(t, rw, "q", basePol("q"), map[string][]byte{"anchor.pem": anchorPEM})
	p, err := LoadTrustPolicy("q", rw)
	require.NoError(t, err)

	tb := goodBinding(anchorFP)
	recBytes, _ := tb.marshal(t)
	trailingData := append(append([]byte{}, recBytes...), []byte(" extra")...)
	trailDigest := fpDER(trailingData)

	t.Run("When record has trailing data after JSON it should reject", func(t *testing.T) {
		inp := ApprovalInput{Source: &testSource{data: trailingData}, Limit: DefaultMaxQualificationRecordBytes,
			ExpectedDigest: trailDigest, ExpectedRole: "orin-fmp"}
		va, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.Error(t, err)
		require.Nil(t, va)
		require.ErrorContains(t, err, "trailing")
	})
}

// --- Envelope version as quoted string ---

func TestEnvelopeVersionQuoted(t *testing.T) {
	anchorPEM, anchorDER := genCert(t, "Quoted")
	anchorFP := fpDER(anchorDER)
	root := t.TempDir()
	rw := newRW(root)
	writePolicy(t, rw, "q", basePol("q"), map[string][]byte{"anchor.pem": anchorPEM})
	p, err := LoadTrustPolicy("q", rw)
	require.NoError(t, err)

	tb := goodBinding(anchorFP)
	recBytes, _ := tb.marshal(t)
	quotedEnv := []byte(`{"version":"1","candidates":[` + string(recBytes) + `]}`)
	quotedDigest := fpDER(quotedEnv)

	t.Run("When envelope version is a quoted string it should reject", func(t *testing.T) {
		inp := ApprovalInput{Source: &testSource{data: quotedEnv}, Limit: DefaultMaxQualificationRecordBytes,
			ExpectedDigest: quotedDigest, ExpectedRole: "orin-fmp"}
		va, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.Error(t, err)
		require.Nil(t, va)
	})
}

// --- Strict policy key validation ---

func TestStrictPolicyKeys(t *testing.T) {
	t.Run("When policy has unknown key it should reject", func(t *testing.T) {
		root := t.TempDir()
		rw := newRW(root)
		anchorPEM, _ := genCert(t, "PolKey")
		dir := filepath.Join(trustBaseDir, "polkey")
		require.NoError(t, rw.MkdirAll(dir, 0o755))
		require.NoError(t, rw.WriteFile(filepath.Join(dir, "anchor.pem"), anchorPEM, 0o644))
		polJSON := `{"id":"pol-1","revision":1,"profile":"polkey","installedBuilds":["b1"],"resourceGUIDs":["g1"],"fmpAnchors":[{"path":"anchor.pem"}],"verifierMode":"edk2-fmp-pkcs7-v1","extra":"bad"}`
		require.NoError(t, rw.WriteFile(filepath.Join(dir, trustPolicyFile), []byte(polJSON), 0o644))
		_, err := LoadTrustPolicy("polkey", rw)
		require.Error(t, err)
		require.ErrorContains(t, err, "unknown")
	})

	t.Run("When policy has duplicate key it should reject", func(t *testing.T) {
		root := t.TempDir()
		rw := newRW(root)
		anchorPEM, _ := genCert(t, "PolDup")
		dir := filepath.Join(trustBaseDir, "poldup")
		require.NoError(t, rw.MkdirAll(dir, 0o755))
		require.NoError(t, rw.WriteFile(filepath.Join(dir, "anchor.pem"), anchorPEM, 0o644))
		polJSON := `{"id":"pol-1","id":"pol-2","revision":1,"profile":"poldup","installedBuilds":["b1"],"resourceGUIDs":["g1"],"fmpAnchors":[{"path":"anchor.pem"}],"verifierMode":"edk2-fmp-pkcs7-v1"}`
		require.NoError(t, rw.WriteFile(filepath.Join(dir, trustPolicyFile), []byte(polJSON), 0o644))
		_, err := LoadTrustPolicy("poldup", rw)
		require.Error(t, err)
		require.ErrorContains(t, err, "duplicate")
	})
}

// --- Chunked read at public entry ---

func TestBoundedChunkedReadAtPublicEntry(t *testing.T) {
	anchorPEM, anchorDER := genCert(t, "Chunk")
	anchorFP := fpDER(anchorDER)
	root := t.TempDir()
	rw := newRW(root)
	writePolicy(t, rw, "q", basePol("q"), map[string][]byte{"anchor.pem": anchorPEM})
	p, err := LoadTrustPolicy("q", rw)
	require.NoError(t, err)

	tb := goodBinding(anchorFP)

	t.Run("When input spans two chunks with small final remainder it should record exact sizes and offsets", func(t *testing.T) {
		recBytes, _ := tb.marshal(t)
		// Pad to exactly 32768+17 = 32785 bytes with trailing whitespace.
		padLen := 32768 + 17 - len(recBytes)
		if padLen < 0 {
			t.Skipf("record %d bytes exceeds chunk size; test not applicable", len(recBytes))
		}
		padded := make([]byte, 32785)
		// Insert valid JSON then whitespace padding. Valid JSON starts with '{'.
		// Close the JSON object first, pad outside.
		// Simplest: use record as-is, pad with spaces before final character
		// or just append spaces (valid trailing whitespace for our reader, but
		// will change digest). We need the full bytes to pass integrity check.
		// Use a whitespace-padded JSON: insert spaces before closing '}'.
		copy(padded, recBytes[:len(recBytes)-1]) // everything except final '}'
		for i := len(recBytes) - 1; i < 32784; i++ {
			padded[i] = ' '
		}
		padded[32784] = '}' // closing brace

		paddedDigest := fpDER(padded)
		isrc := &instrumentedSource{inner: &testSource{data: padded}}
		inp := ApprovalInput{Source: isrc, Limit: 32785,
			ExpectedDigest: paddedDigest, ExpectedRole: "orin-fmp"}
		va, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.NoError(t, err)
		require.NotEmpty(t, va.Digest)
		// Must have exactly 2 backend ReadAt calls.
		require.Equal(t, 2, isrc.readCalls(), "expected exactly 2 chunked reads")
		require.Equal(t, 32768, isrc.requests[0].size, "first chunk size")
		require.Equal(t, int64(0), isrc.requests[0].offset, "first chunk offset")
		require.Equal(t, 17, isrc.requests[1].size, "second chunk size")
		require.Equal(t, int64(32768), isrc.requests[1].offset, "second chunk offset")
	})
}

type callbackReaderAt func([]byte, int64) (int, error)

func (f callbackReaderAt) ReadAt(p []byte, off int64) (int, error) {
	return f(p, off)
}

func TestBoundedReaderAtNestedReservation(t *testing.T) {
	var bounded *boundedReaderAt
	calls := 0
	backend := callbackReaderAt(func(p []byte, off int64) (int, error) {
		calls++
		require.Equal(t, 1, calls, "nested read must not reach the backend")
		require.Equal(t, int64(0), off)
		require.Len(t, p, 8)
		require.EqualValues(t, 2, bounded.remaining, "reserve the outer request before entering the backend")

		// The nested request fits the extent, but not the remaining budget.
		n, err := bounded.ReadAt(make([]byte, 3), 0)
		require.Zero(t, n)
		var fe *FetchError
		require.ErrorAs(t, err, &fe)
		require.Equal(t, ReasonResourceLimitExceeded, fe.Reason)
		require.Equal(t, QualificationRecordBudget, fe.ExceededBudget)
		require.Equal(t, 1, calls)
		return copy(p, "01234567"), nil
	})
	bounded = newBoundedReaderAt(backend, 10, 10)
	buf := make([]byte, 8)
	n, err := bounded.ReadAt(buf, 0)
	require.NoError(t, err)
	require.Equal(t, 8, n)
	require.Equal(t, "01234567", string(buf))
	require.Equal(t, 1, calls)
	require.EqualValues(t, 2, bounded.remaining)
}

func TestApprovalLimitZeroDefault(t *testing.T) {
	anchorPEM, anchorDER := genCert(t, "LZ")
	anchorFP := fpDER(anchorDER)
	root := t.TempDir()
	rw := newRW(root)
	writePolicy(t, rw, "q", basePol("q"), map[string][]byte{"anchor.pem": anchorPEM})
	p, _ := LoadTrustPolicy("q", rw)

	tb := goodBinding(anchorFP)
	t.Run("When limit is zero it should use default and accept", func(t *testing.T) {
		inp := tb.input(t, 0)
		va, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.NoError(t, err)
		require.NotEmpty(t, va.Digest)
	})
	t.Run("When limit is negative it should reject with TrustPrerequisiteMissing", func(t *testing.T) {
		recBytes, recDigest := tb.marshal(t)
		inp := ApprovalInput{Source: &testSource{data: recBytes}, Limit: -1,
			ExpectedDigest: recDigest, ExpectedRole: "orin-fmp"}
		_, err := p.ValidateApprovalRecord(inp, goodObserved(), "ossl", goodSelected())
		require.Error(t, err)
		var fe *FetchError
		require.True(t, errors.As(err, &fe))
		require.Equal(t, ReasonTrustPrerequisiteMissing, fe.Reason)
	})
}

func TestStrictPolicyNestedKeys(t *testing.T) {
	anchorPEM, _ := genCert(t, "NPK")
	root := t.TempDir()
	rw := newRW(root)

	t.Run("When policy anchor has unknown key it should reject", func(t *testing.T) {
		pol := `{"id":"p","revision":1,"profile":"npk","installedBuilds":["b"],"resourceGUIDs":["g"],"fmpAnchors":[{"path":"anchor.pem","extra":"bad"}],"verifierMode":"edk2-fmp-pkcs7-v1"}`
		dir := filepath.Join(trustBaseDir, "npk")
		require.NoError(t, rw.MkdirAll(dir, 0o755))
		require.NoError(t, rw.WriteFile(filepath.Join(dir, trustPolicyFile), []byte(pol), 0o644))
		require.NoError(t, rw.WriteFile(filepath.Join(dir, "anchor.pem"), anchorPEM, 0o644))
		p, err := LoadTrustPolicy("npk", rw)
		require.Nil(t, p)
		require.Error(t, err)
		require.Contains(t, err.Error(), "strict policy nested")
		var fe *FetchError
		require.True(t, errors.As(err, &fe))
		require.Equal(t, ReasonTrustPrerequisiteMissing, fe.Reason)
	})
	t.Run("When policy denial has duplicate key it should reject", func(t *testing.T) {
		pol := `{"id":"p","revision":1,"profile":"npk2","installedBuilds":["b"],"resourceGUIDs":["g"],"fmpAnchors":[{"path":"anchor.pem"}],"deniedCerts":[{"fingerprint":"aa","fingerprint":"bb","reason":"dup"}],"verifierMode":"edk2-fmp-pkcs7-v1"}`
		dir := filepath.Join(trustBaseDir, "npk2")
		require.NoError(t, rw.MkdirAll(dir, 0o755))
		require.NoError(t, rw.WriteFile(filepath.Join(dir, trustPolicyFile), []byte(pol), 0o644))
		require.NoError(t, rw.WriteFile(filepath.Join(dir, "anchor.pem"), anchorPEM, 0o644))
		p, err := LoadTrustPolicy("npk2", rw)
		require.Nil(t, p)
		require.Error(t, err)
		var fe *FetchError
		require.True(t, errors.As(err, &fe))
		require.Equal(t, ReasonTrustPrerequisiteMissing, fe.Reason)
	})
}

func TestObserveInstalledIdentity(t *testing.T) {
	host := systeminfo.FirmwareHostInfo{FirmwareBuild: "36.4.4-gcid-1",
		BoardCompatible: []string{"nvidia,p3737"}, Carrier: "p3737", SKU: "0000"}
	obs := ObserveInstalledIdentity(host)
	require.Equal(t, "36.4.4-gcid-1", obs.Build)
	require.Equal(t, "p3737", obs.Carrier)
}

func TestPolicyChanged(t *testing.T) {
	anchorPEM, _ := genCert(t, "PC")
	root := t.TempDir()
	rw := newRW(root)
	writePolicy(t, rw, "pc", basePol("pc"), map[string][]byte{"anchor.pem": anchorPEM})
	p, _ := LoadTrustPolicy("pc", rw)
	require.False(t, p.PolicyChanged(p.ContentFingerprint))
	require.True(t, p.PolicyChanged("0000000000000000000000000000000000000000000000000000000000000000"))
}

func TestDecodeSingleCertificate(t *testing.T) {
	pemBytes, derBytes := genCert(t, "DS")
	t.Run("PEM", func(t *testing.T) {
		d, _, err := decodeSingleCertificate(pemBytes, "t")
		require.NoError(t, err)
		require.Equal(t, derBytes, d)
	})
	t.Run("DER", func(t *testing.T) {
		d, _, err := decodeSingleCertificate(derBytes, "t")
		require.NoError(t, err)
		require.Equal(t, derBytes, d)
	})
	t.Run("garbage", func(t *testing.T) { _, _, err := decodeSingleCertificate([]byte("x"), "t"); require.Error(t, err) })
}
