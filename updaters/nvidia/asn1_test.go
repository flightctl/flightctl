package nvidia

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"errors"
	"math/big"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var (
	testOIDSignedData = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 2}
	testOIDData       = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 1}
	testOIDSha256     = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 1}
	testOIDRSA        = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 11}
)

func generateTestCertDER(t *testing.T, cn string) (der []byte, fingerprint string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	certDER, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	sum := sha256.Sum256(certDER)
	return certDER, hex.EncodeToString(sum[:])
}

func buildAlgID(oid asn1.ObjectIdentifier) []byte {
	oidDER, _ := asn1.Marshal(oid)
	nullParam, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagNull, Class: asn1.ClassUniversal})
	body := append(oidDER, nullParam...)
	alg, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: body})
	return alg
}

func buildMinimalSignerInfo() []byte {
	version, _ := asn1.Marshal(1)
	issuer, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true})
	serial, _ := asn1.Marshal(1)
	issuerAndSerial, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: append(issuer, serial...)})
	digestAlg := buildAlgID(testOIDSha256)
	sigAlg := buildAlgID(testOIDRSA)
	signature, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagOctetString, Class: asn1.ClassUniversal, Bytes: []byte{0xDE, 0xAD}})
	body := concat(version, issuerAndSerial, digestAlg, sigAlg, signature)
	si, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: body})
	return si
}

func buildCompleteSignedData(certs ...[]byte) []byte {
	version, _ := asn1.Marshal(1)
	digestAlgSet, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSet, Class: asn1.ClassUniversal, IsCompound: true, Bytes: buildAlgID(testOIDSha256)})
	dataOID, _ := asn1.Marshal(testOIDData)
	encapInfo, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: dataOID})
	body := concat(version, digestAlgSet, encapInfo)
	if len(certs) > 0 {
		var certBag []byte
		for _, c := range certs {
			certBag = append(certBag, c...)
		}
		certSet, _ := asn1.Marshal(asn1.RawValue{Tag: 0, Class: asn1.ClassContextSpecific, IsCompound: true, Bytes: certBag})
		body = append(body, certSet...)
	}
	signerInfoSet, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSet, Class: asn1.ClassUniversal, IsCompound: true, Bytes: buildMinimalSignerInfo()})
	body = append(body, signerInfoSet...)
	sd, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: body})
	return sd
}

func wrapContentInfo(signedDataDER []byte) []byte {
	explicitDER, _ := asn1.Marshal(asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: signedDataDER})
	oidDER, _ := asn1.Marshal(testOIDSignedData)
	ci, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: append(oidDER, explicitDER...)})
	return ci
}

func concat(slices ...[]byte) []byte {
	var out []byte
	for _, s := range slices {
		out = append(out, s...)
	}
	return out
}

func generousBudgets() BudgetLimits {
	return BudgetLimits{MaxCertificates: 10, MaxAsn1Depth: 50, MaxAsn1Nodes: 1000, MaxScratchBytes: 1 << 20}
}

func TestAdaptSignedData(t *testing.T) {
	certDER, certFP := generateTestCertDER(t, "Test Signer")

	t.Run("When valid ContentInfo-wrapped it should return fingerprints and preserve inner bytes", func(t *testing.T) {
		sd := buildCompleteSignedData(certDER)
		ci := wrapContentInfo(sd)
		result, err := AdaptSignedData(ci, generousBudgets(), nil)
		require.NoError(t, err)
		require.Len(t, result.CertFingerprints, 1)
		require.Equal(t, certFP, result.CertFingerprints[0])
		require.Equal(t, ci, result.DER, "wrapped input should be zero-copy alias")
	})

	t.Run("When valid bare SignedData it should wrap and preserve inner bytes", func(t *testing.T) {
		sd := buildCompleteSignedData(certDER)
		result, err := AdaptSignedData(sd, generousBudgets(), nil)
		require.NoError(t, err)
		require.Len(t, result.CertFingerprints, 1)
		var outer asn1.RawValue
		_, err = asn1.Unmarshal(result.DER, &outer)
		require.NoError(t, err)
		var oid asn1.ObjectIdentifier
		rest, _ := asn1.Unmarshal(outer.Bytes, &oid)
		var explicit asn1.RawValue
		_, err = asn1.Unmarshal(rest, &explicit)
		require.NoError(t, err)
		require.Equal(t, sd, explicit.Bytes, "inner SignedData bytes must be preserved exactly")
	})

	t.Run("When no certs it should succeed with empty fingerprints", func(t *testing.T) {
		sd := buildCompleteSignedData()
		ci := wrapContentInfo(sd)
		result, err := AdaptSignedData(ci, generousBudgets(), nil)
		require.NoError(t, err)
		require.Empty(t, result.CertFingerprints)
	})

	t.Run("When cert on deny list it should reject", func(t *testing.T) {
		sd := buildCompleteSignedData(certDER)
		ci := wrapContentInfo(sd)
		_, err := AdaptSignedData(ci, generousBudgets(), []string{certFP})
		require.Error(t, err)
		require.True(t, IsAuthError(err))
	})

	t.Run("When empty input it should reject", func(t *testing.T) {
		_, err := AdaptSignedData(nil, generousBudgets(), nil)
		require.Error(t, err)
		require.True(t, IsAuthError(err))
	})

	t.Run("When malformed input it should reject", func(t *testing.T) {
		_, err := AdaptSignedData([]byte{0xFF, 0xFF}, generousBudgets(), nil)
		require.Error(t, err)
	})

	t.Run("When embedded content it should reject", func(t *testing.T) {
		version, _ := asn1.Marshal(1)
		digestAlgSet, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSet, Class: asn1.ClassUniversal, IsCompound: true, Bytes: buildAlgID(testOIDSha256)})
		dataOID, _ := asn1.Marshal(testOIDData)
		content, _ := asn1.Marshal(asn1.RawValue{Tag: 0, Class: asn1.ClassContextSpecific, IsCompound: true, Bytes: []byte{0x04, 0x01, 0x00}})
		encapInfo, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: append(dataOID, content...)})
		signerInfoSet, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSet, Class: asn1.ClassUniversal, IsCompound: true, Bytes: buildMinimalSignerInfo()})
		body := concat(version, digestAlgSet, encapInfo, signerInfoSet)
		sd, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: body})
		_, err := AdaptSignedData(wrapContentInfo(sd), generousBudgets(), nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "embedded content")
	})

	t.Run("When signerInfos empty it should reject", func(t *testing.T) {
		version, _ := asn1.Marshal(1)
		digestAlgSet, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSet, Class: asn1.ClassUniversal, IsCompound: true, Bytes: buildAlgID(testOIDSha256)})
		dataOID, _ := asn1.Marshal(testOIDData)
		encapInfo, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: dataOID})
		emptySigners, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSet, Class: asn1.ClassUniversal, IsCompound: true, Bytes: []byte{}})
		body := concat(version, digestAlgSet, encapInfo, emptySigners)
		sd, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: body})
		_, err := AdaptSignedData(wrapContentInfo(sd), generousBudgets(), nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "empty")
	})
}

func TestAlgorithmValidation(t *testing.T) {
	certDER, _ := generateTestCertDER(t, "AlgTest")

	t.Run("When detached content type is not id-data it should reject", func(t *testing.T) {
		wrongOID := asn1.ObjectIdentifier{1, 2, 3, 4, 5}
		version, _ := asn1.Marshal(1)
		digestAlgSet, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSet, Class: asn1.ClassUniversal, IsCompound: true, Bytes: buildAlgID(testOIDSha256)})
		wrongOIDDER, _ := asn1.Marshal(wrongOID)
		encapInfo, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: wrongOIDDER})
		signerInfoSet, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSet, Class: asn1.ClassUniversal, IsCompound: true, Bytes: buildMinimalSignerInfo()})
		body := concat(version, digestAlgSet, encapInfo, signerInfoSet)
		sd, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: body})
		result, err := AdaptSignedData(wrapContentInfo(sd), generousBudgets(), nil)
		requireAuthFormatFailure(t, result, err)
		require.Contains(t, err.Error(), "not id-data")
	})

	t.Run("When outer digestAlgorithm has no OID it should reject", func(t *testing.T) {
		badAlg, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: []byte{0x02, 0x01, 0x01}})
		version, _ := asn1.Marshal(1)
		digestAlgSet, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSet, Class: asn1.ClassUniversal, IsCompound: true, Bytes: badAlg})
		dataOID, _ := asn1.Marshal(testOIDData)
		encapInfo, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: dataOID})
		signerInfoSet, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSet, Class: asn1.ClassUniversal, IsCompound: true, Bytes: buildMinimalSignerInfo()})
		body := concat(version, digestAlgSet, encapInfo, signerInfoSet)
		sd, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: body})
		result, err := AdaptSignedData(wrapContentInfo(sd), generousBudgets(), nil)
		requireAuthFormatFailure(t, result, err)
		require.Contains(t, err.Error(), "OID")
	})

	for _, role := range []string{"digest", "signature"} {
		t.Run("When the "+role+" algorithm has extra fields it should reject", func(t *testing.T) {
			structDER := func(tag int, children ...[]byte) []byte {
				t.Helper()
				raw, err := asn1.Marshal(asn1.RawValue{Class: asn1.ClassUniversal, Tag: tag, IsCompound: true, Bytes: concat(children...)})
				require.NoError(t, err)
				return raw
			}
			digestAlg, sigAlg := buildAlgID(testOIDSha256), buildAlgID(testOIDRSA)
			oid := testOIDSha256
			if role == "signature" {
				oid = testOIDRSA
			}
			oidDER, _ := asn1.Marshal(oid)
			null, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagNull})
			bad := structDER(asn1.TagSequence, oidDER, null, null)
			if role == "digest" {
				digestAlg = bad
			} else {
				sigAlg = bad
			}
			signedDataVersion, _ := asn1.Marshal(1)
			serial, _ := asn1.Marshal(1)
			issuerAndSerial := structDER(asn1.TagSequence, structDER(asn1.TagSequence), serial)
			placeholderSig, _ := asn1.Marshal([]byte{1})
			signer := structDER(asn1.TagSequence, signedDataVersion, issuerAndSerial, digestAlg, sigAlg, placeholderSig)
			detachedOID, _ := asn1.Marshal(testOIDData)
			data := structDER(asn1.TagSequence, signedDataVersion,
				structDER(asn1.TagSet, buildAlgID(testOIDSha256)),
				structDER(asn1.TagSequence, detachedOID), structDER(asn1.TagSet, signer))
			result, err := AdaptSignedData(wrapContentInfo(data), generousBudgets(), nil)
			requireAuthFormatFailure(t, result, err)
			require.Contains(t, err.Error(), "signer "+role+"Algorithm")
		})
	}

	t.Run("When valid structure with correct algorithms it should pass", func(t *testing.T) {
		sd := buildCompleteSignedData(certDER)
		result, err := AdaptSignedData(wrapContentInfo(sd), generousBudgets(), nil)
		require.NoError(t, err)
		require.Len(t, result.CertFingerprints, 1)
	})
}

func requireAuthFormatFailure(t *testing.T, result *ContentInfoDER, err error) {
	t.Helper()
	require.Nil(t, result)
	var typed *AuthError
	require.ErrorAs(t, err, &typed)
	require.Equal(t, "ArtifactUnauthenticated", typed.Reason)
	require.Empty(t, typed.ExceededBudget)
}

func TestOIDEncoding(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value asn1.RawValue
		valid bool
	}{
		{"known OID", asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagOID, Bytes: []byte{42, 3}}, true},
		{"empty", asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagOID}, false},
		{"unterminated", asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagOID, Bytes: []byte{42, 0x81}}, false},
		{"non-minimal arc", asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagOID, Bytes: []byte{42, 0x80, 3}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) { require.Equal(t, tc.valid, validOID(tc.value)) })
	}
}

func TestSignerSchemaValidation(t *testing.T) {
	t.Run("When v3 signer has SEQUENCE sid it should reject", func(t *testing.T) {
		version, _ := asn1.Marshal(3)
		issuer, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true})
		serial, _ := asn1.Marshal(1)
		wrongSid, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: append(issuer, serial...)})
		digestAlg := buildAlgID(testOIDSha256)
		sigAlg := buildAlgID(testOIDRSA)
		signature, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagOctetString, Class: asn1.ClassUniversal, Bytes: []byte{0xDE}})
		siBody := concat(version, wrongSid, digestAlg, sigAlg, signature)
		si, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: siBody})

		sdVersion, _ := asn1.Marshal(1)
		digestAlgSet, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSet, Class: asn1.ClassUniversal, IsCompound: true, Bytes: buildAlgID(testOIDSha256)})
		dataOID, _ := asn1.Marshal(testOIDData)
		encapInfo, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: dataOID})
		signerInfoSet, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSet, Class: asn1.ClassUniversal, IsCompound: true, Bytes: si})
		body := concat(sdVersion, digestAlgSet, encapInfo, signerInfoSet)
		sd, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: body})
		_, err := AdaptSignedData(wrapContentInfo(sd), generousBudgets(), nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "v3 sid")
	})

	t.Run("When signer has empty signature it should reject", func(t *testing.T) {
		version, _ := asn1.Marshal(1)
		issuer, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true})
		serial, _ := asn1.Marshal(1)
		issuerAndSerial, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: append(issuer, serial...)})
		digestAlg := buildAlgID(testOIDSha256)
		sigAlg := buildAlgID(testOIDRSA)
		emptySig, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagOctetString, Class: asn1.ClassUniversal, Bytes: []byte{}})
		siBody := concat(version, issuerAndSerial, digestAlg, sigAlg, emptySig)
		si, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: siBody})

		sdVersion, _ := asn1.Marshal(1)
		digestAlgSet, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSet, Class: asn1.ClassUniversal, IsCompound: true, Bytes: buildAlgID(testOIDSha256)})
		dataOID, _ := asn1.Marshal(testOIDData)
		encapInfo, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: dataOID})
		signerInfoSet, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSet, Class: asn1.ClassUniversal, IsCompound: true, Bytes: si})
		body := concat(sdVersion, digestAlgSet, encapInfo, signerInfoSet)
		sd, _ := asn1.Marshal(asn1.RawValue{Tag: asn1.TagSequence, Class: asn1.ClassUniversal, IsCompound: true, Bytes: body})
		_, err := AdaptSignedData(wrapContentInfo(sd), generousBudgets(), nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "signature is empty")
	})
}

// fixtureDERStats counts a small local fixture independently of the adapter.
func fixtureDERStats(t *testing.T, spans []byte, depth int64) (maxDepth, nodes int64) {
	t.Helper()
	for len(spans) != 0 {
		var v asn1.RawValue
		rest, err := asn1.Unmarshal(spans, &v)
		require.NoError(t, err)
		maxDepth = max(maxDepth, depth)
		nodes++
		if v.IsCompound {
			childDepth, childNodes := fixtureDERStats(t, v.Bytes, depth+1)
			maxDepth = max(maxDepth, childDepth)
			nodes += childNodes
		}
		spans = rest
	}
	return maxDepth, nodes
}

func TestAdmissionDepthBoundary(t *testing.T) {
	cert, fingerprint := generateTestCertDER(t, "DepthTest")
	bare, bareControl := buildCompleteSignedData(cert), buildCompleteSignedData()
	bareDepth, _ := fixtureDERStats(t, bare, 1)
	wrappedDepth, _ := fixtureDERStats(t, wrapContentInfo(bare), 1)
	require.Equal(t, bareDepth+2, wrappedDepth)

	for _, tc := range []struct {
		name           string
		input, control []byte
		depth          int64
	}{
		{"Bare", bare, bareControl, bareDepth},
		{"Wrapped", wrapContentInfo(bare), wrapContentInfo(bareControl), wrappedDepth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controlDepth, _ := fixtureDERStats(t, tc.control, 1)
			require.Less(t, controlDepth, tc.depth, "certificate must determine the boundary")
			opts := defaultAdaptOpts()
			calls := 0
			opts.parseCert = func(raw []byte) (*x509.Certificate, error) {
				calls++
				require.Equal(t, cert, raw)
				return x509.ParseCertificate(raw)
			}
			limits := generousBudgets()
			limits.MaxAsn1Depth = tc.depth - 1
			result, err := adaptSignedDataWith(tc.control, limits, nil, opts)
			require.NoError(t, err)
			require.Empty(t, result.CertFingerprints)
			result, err = adaptSignedDataWith(tc.input, limits, nil, opts)
			requireBudgetFailure(t, result, err, "maxAsn1Depth")
			require.Zero(t, calls, "X.509 must not run below the global limit")

			limits.MaxAsn1Depth = tc.depth
			result, err = adaptSignedDataWith(tc.input, limits, nil, opts)
			require.NoError(t, err)
			require.Equal(t, []string{fingerprint}, result.CertFingerprints)
			require.Equal(t, 1, calls)
		})
	}
}

func TestAdmissionNodeBoundary(t *testing.T) {
	cert, _ := generateTestCertDER(t, "NodeTest")
	input := wrapContentInfo(buildCompleteSignedData(cert))
	_, nodes := fixtureDERStats(t, input, 1)
	limits := generousBudgets()
	limits.MaxAsn1Nodes = nodes - 1
	calls := 0
	opts := defaultAdaptOpts()
	opts.parseCert = func(raw []byte) (*x509.Certificate, error) {
		calls++
		return x509.ParseCertificate(raw)
	}
	result, err := adaptSignedDataWith(input, limits, nil, opts)
	requireBudgetFailure(t, result, err, "maxAsn1Nodes")
	require.Zero(t, calls)
	limits.MaxAsn1Nodes = nodes
	result, err = adaptSignedDataWith(input, limits, nil, opts)
	require.NoError(t, err)
	require.Len(t, result.CertFingerprints, 1)
	require.Equal(t, 1, calls)
}

func TestBudgetCertificates(t *testing.T) {
	certDER, _ := generateTestCertDER(t, "CertBudget")
	sd := buildCompleteSignedData(certDER)
	ci := wrapContentInfo(sd)

	t.Run("When cert count at limit it should pass", func(t *testing.T) {
		budgets := BudgetLimits{MaxCertificates: 1, MaxAsn1Depth: 50, MaxAsn1Nodes: 1000, MaxScratchBytes: 1 << 20}
		_, err := AdaptSignedData(ci, budgets, nil)
		require.NoError(t, err)
	})

	t.Run("When cert count exceeds it should reject", func(t *testing.T) {
		cert2, _ := generateTestCertDER(t, "CertBudget2")
		sd2 := buildCompleteSignedData(certDER, cert2)
		ci2 := wrapContentInfo(sd2)
		budgets := BudgetLimits{MaxCertificates: 1, MaxAsn1Depth: 50, MaxAsn1Nodes: 1000, MaxScratchBytes: 1 << 20}
		result, err := AdaptSignedData(ci2, budgets, nil)
		require.Nil(t, result)
		var ae *AuthError
		require.ErrorAs(t, err, &ae)
		require.Equal(t, "ResourceLimitExceeded", ae.Reason)
		require.Equal(t, "maxCertificates", ae.ExceededBudget)
	})
}

func requireBudgetFailure(t *testing.T, result *ContentInfoDER, err error, key string) {
	t.Helper()
	require.Nil(t, result)
	var ae *AuthError
	require.ErrorAs(t, err, &ae)
	require.Equal(t, "ResourceLimitExceeded", ae.Reason)
	require.Equal(t, key, ae.ExceededBudget)
}

func TestScratchBoundary(t *testing.T) {
	cert, _ := generateTestCertDER(t, "ScratchTest")
	bare := buildCompleteSignedData(cert)
	wrapped := wrapContentInfo(bare) // encoding/asn1 is independent of production sizing.
	certCharge := len(cert) + 2*sha256.Size + int(reflect.TypeOf("").Size())
	var allocationSizes []int
	opts := defaultAdaptOpts()
	opts.allocWrap = func(size int) []byte {
		allocationSizes = append(allocationSizes, size)
		return make([]byte, size)
	}
	limits := generousBudgets()
	limits.MaxScratchBytes = int64(len(bare) + len(wrapped) + certCharge - 1)
	result, err := adaptSignedDataWith(bare, limits, nil, opts)
	requireBudgetFailure(t, result, err, "maxScratchBytes")
	require.Empty(t, allocationSizes, "bare wrapper must not allocate before reservation")

	limits.MaxScratchBytes++
	result, err = adaptSignedDataWith(bare, limits, nil, opts)
	require.NoError(t, err)
	require.Equal(t, []int{len(wrapped)}, allocationSizes)
	require.Equal(t, wrapped, result.DER, "wrapper and inner SignedData bytes must match exactly")

	allocationSizes = nil
	limits.MaxScratchBytes = int64(len(wrapped) + certCharge)
	result, err = adaptSignedDataWith(wrapped, limits, nil, opts)
	require.NoError(t, err)
	require.Empty(t, allocationSizes)
	require.True(t, &wrapped[0] == &result.DER[0], "wrapped input must be reused")
}

func TestBareWrapperLengthWidths(t *testing.T) {
	for _, n := range []int{114, 115, 127, 128, 255, 256} {
		// This test only checks DER header sizing for an opaque byte span.
		inner := bytes.Repeat([]byte{0}, n)
		want := wrapContentInfo(inner)
		body, total, ok := bareWrapperSize(n)
		require.True(t, ok)
		require.Len(t, want, total)
		got := make([]byte, total)
		writeBareWrapper(got, inner, body)
		require.Equal(t, want, got)
	}
}

func TestAuthErrorTypes(t *testing.T) {
	t.Run("IsBudgetError", func(t *testing.T) {
		err := error(&AuthError{Reason: "ResourceLimitExceeded", ExceededBudget: "maxNodes", Message: "test"})
		require.True(t, IsBudgetError(err))
		require.False(t, IsAuthError(err))
	})
	t.Run("IsAuthError", func(t *testing.T) {
		err := error(&AuthError{Reason: "ArtifactUnauthenticated", Message: "test"})
		require.True(t, IsAuthError(err))
		require.False(t, IsBudgetError(err))
	})
	t.Run("non-AuthError", func(t *testing.T) {
		err := errors.New("plain")
		require.False(t, IsBudgetError(err))
		require.False(t, IsAuthError(err))
	})
}
