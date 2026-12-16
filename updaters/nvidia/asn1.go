package nvidia

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
)

// ASN.1 adapter for PKCS#7/CMS signature processing.
//
// Accepts raw PKCS#7 bytes in two supported representations:
//   - ContentInfo { signedData OID, [0] EXPLICIT SignedData }
//   - Bare SignedData SEQUENCE
//
// Three admission invariants are enforced in order:
//  1. admitDER: full-root bounded DER traversal with fixed frame stack,
//     charges absolute depth and nodes from outer root before any allocating decode.
//  2. Strict CMS schema: validates complete detached CMS including non-empty
//     signerInfos with structurally valid signer entries per RFC 5652 §5.
//  3. Exact scratch pre-charge: reserves wrapper/fingerprint allocation before
//     any controlled allocation using checked DER length arithmetic.
//
// Inner SignedData DER is preserved exactly, never re-marshaled.

// ContentInfoDER is the DER-encoded ContentInfo suitable for OpenSSL CMS input.
type ContentInfoDER struct {
	DER              []byte
	CertFingerprints []string
}

// BudgetLimits are the caller-supplied limits for ASN.1 processing.
type BudgetLimits struct {
	MaxCertificates int64
	MaxAsn1Depth    int64
	MaxAsn1Nodes    int64
	MaxScratchBytes int64
}

// Fixed DER encodings for the supported ContentInfo and detached content OIDs.
const (
	signedDataOIDDER     = "\x06\x09\x2a\x86\x48\x86\xf7\x0d\x01\x07\x02"
	dataOIDDER           = "\x06\x09\x2a\x86\x48\x86\xf7\x0d\x01\x07\x01"
	fingerprintTextBytes = sha256.Size * 2
	// A retained string takes a pointer, a length, and its hex text.
	fingerprintScratchBytes = fingerprintTextBytes + 2*(strconv.IntSize/8)
)

// AuthError is a capsule authentication error with a specific reason and
// optional budget key.
type AuthError struct {
	Reason         string
	ExceededBudget string
	Message        string
}

func (e *AuthError) Error() string { return e.Message }

const (
	reasonArtifactUnauthenticated = "ArtifactUnauthenticated"
	reasonResourceLimitExceeded   = "ResourceLimitExceeded"
)

func authError(msg string) *AuthError {
	return &AuthError{Reason: reasonArtifactUnauthenticated, Message: msg}
}

func budgetError(budget, msg string) *AuthError {
	return &AuthError{
		Reason:         reasonResourceLimitExceeded,
		ExceededBudget: budget,
		Message:        fmt.Sprintf("%s: %s", budget, msg),
	}
}

// adaptOpts carries per-call private seams for testing. Production callers
// use defaultAdaptOpts(). No exported mutable package state.
type adaptOpts struct {
	parseCert func([]byte) (*x509.Certificate, error)
	allocWrap func(int) []byte
}

func defaultAdaptOpts() adaptOpts {
	return adaptOpts{
		parseCert: x509.ParseCertificate,
		allocWrap: func(n int) []byte { return make([]byte, n) },
	}
}

// AdaptSignedData accepts raw PKCS#7 bytes, validates complete detached CMS
// structure, extracts certificate identities, checks the deny list, and
// produces DER ContentInfo for OpenSSL.
func AdaptSignedData(raw []byte, budgets BudgetLimits, denied []string) (*ContentInfoDER, error) {
	return adaptSignedDataWith(raw, budgets, denied, defaultAdaptOpts())
}

func adaptSignedDataWith(raw []byte, budgets BudgetLimits, denied []string, opts adaptOpts) (*ContentInfoDER, error) {
	if len(raw) == 0 {
		return nil, authError("empty PKCS#7 data")
	}

	// Invariant 3: Pre-charge scratch for raw input.
	var scratch int64
	if err := addChecked(&scratch, int64(len(raw)), budgets.MaxScratchBytes); err != nil {
		return nil, err
	}

	// Invariant 1: Full-root bounded DER admission before any allocating decode.
	if err := admitDER(raw, budgets); err != nil {
		return nil, err
	}

	// Parse outer SEQUENCE (zero-copy on admitted bytes).
	var outer asn1.RawValue
	rest, err := asn1.Unmarshal(raw, &outer)
	if err != nil {
		return nil, authError(fmt.Sprintf("cannot parse outer structure: %v", err))
	}
	if len(rest) > 0 {
		return nil, authError("trailing data after outer structure")
	}
	if outer.Tag != asn1.TagSequence || outer.Class != asn1.ClassUniversal || !outer.IsCompound {
		return nil, authError("outer structure is not a constructed SEQUENCE")
	}

	// Discriminate ContentInfo vs bare SignedData. No fallback.
	sdContent, isWrapped, err := classifyAndUnwrap(outer.Bytes)
	if err != nil {
		return nil, err
	}

	// Invariant 2: Validate the CMS schema, retaining just the cert bag view and count.
	certBag, certCount, err := validateCMSSchema(sdContent, budgets.MaxCertificates)
	if err != nil {
		return nil, err
	}

	// Budget each certificate's admitted DER and the retained fingerprint
	// storage, including the string slots. This is adapter scratch accounting;
	// X.509 internals are separately bounded by byte, node, depth and count admission.
	if err := addChecked(&scratch, int64(len(certBag)), budgets.MaxScratchBytes); err != nil {
		return nil, err
	}
	if int64(certCount) > (budgets.MaxScratchBytes-scratch)/fingerprintScratchBytes {
		return nil, budgetError("maxScratchBytes", "certificate fingerprint storage exceeds limit")
	}
	if err := addChecked(&scratch, int64(certCount)*fingerprintScratchBytes, budgets.MaxScratchBytes); err != nil {
		return nil, err
	}

	// Output wrapper for bare input.
	var wrapBody, wrapTotal int
	if !isWrapped {
		body, total, ok := bareWrapperSize(len(raw))
		if !ok {
			return nil, budgetError("maxScratchBytes", "wrapper size overflow")
		}
		wrapBody, wrapTotal = body, total
		if err := addChecked(&scratch, int64(total), budgets.MaxScratchBytes); err != nil {
			return nil, err
		}
	}

	// Only the single admitted bag is retained. The second pass reads views
	// of the same bytes; it does not collect intermediate certificate buffers.
	fingerprints := make([]string, certCount)
	for i := range fingerprints {
		var certRaw asn1.RawValue
		rest, err := asn1.Unmarshal(certBag, &certRaw)
		if err != nil {
			return nil, authError("cannot read admitted certificate")
		}
		certBag = rest
		if _, err := opts.parseCert(certRaw.FullBytes); err != nil {
			return nil, authError("cannot parse X.509 certificate")
		}
		sum := sha256.Sum256(certRaw.FullBytes)
		var fp [fingerprintTextBytes]byte
		hex.Encode(fp[:], sum[:])
		for _, deniedFP := range denied {
			if string(fp[:]) == deniedFP {
				return nil, authError("certificate is on the deny list")
			}
		}
		fingerprints[i] = string(fp[:])
	}

	// Produce output DER.
	var outputDER []byte
	if isWrapped {
		outputDER = raw // zero-copy alias, no allocation
	} else {
		outputDER = opts.allocWrap(wrapTotal)
		writeBareWrapper(outputDER, raw, wrapBody)
	}

	return &ContentInfoDER{DER: outputDER, CertFingerprints: fingerprints}, nil
}

// admitDER checks depth and nodes of the entire DER tree from root depth 1.
// The frame array is fixed; primitive content is opaque. Trailing root bytes are rejected.
func admitDER(raw []byte, limits BudgetLimits) error {
	var frames [256][]byte
	frames[0] = raw
	var nodes int64
	for depth := 1; depth > 0; {
		remaining := frames[depth-1]
		if len(remaining) == 0 {
			depth--
			continue
		}
		if int64(depth) > limits.MaxAsn1Depth {
			return budgetError("maxAsn1Depth", "DER depth exceeds limit")
		}
		if nodes >= limits.MaxAsn1Nodes {
			return budgetError("maxAsn1Nodes", "DER node count exceeds limit")
		}
		nodes++
		var v asn1.RawValue
		tail, err := asn1.Unmarshal(remaining, &v)
		if err != nil || len(tail) >= len(remaining) || (depth == 1 && len(tail) != 0) {
			return authError("invalid DER structure")
		}
		frames[depth-1] = tail
		if v.IsCompound && len(v.Bytes) != 0 {
			if depth == len(frames) || int64(depth) >= limits.MaxAsn1Depth {
				return budgetError("maxAsn1Depth", "DER depth exceeds limit")
			}
			depth++
			frames[depth-1] = v.Bytes
		}
	}
	return nil
}

// classifyAndUnwrap discriminates ContentInfo (OID first) from bare SignedData
// (INTEGER first). No fallback after classification.
func classifyAndUnwrap(outerContent []byte) (sdContent []byte, isWrapped bool, err error) {
	if len(outerContent) == 0 {
		return nil, false, authError("empty outer content")
	}
	if outerContent[0] == 0x02 {
		return outerContent, false, nil
	}
	if outerContent[0] != 0x06 {
		return nil, false, authError(fmt.Sprintf("unexpected first tag 0x%02x", outerContent[0]))
	}

	// ContentInfo: OID + [0] EXPLICIT SignedData.
	var oid asn1.RawValue
	oidRest, err := asn1.Unmarshal(outerContent, &oid)
	if err != nil || string(oid.FullBytes) != signedDataOIDDER {
		return nil, false, authError("ContentInfo contentType is not signedData")
	}
	if len(oidRest) == 0 {
		return nil, false, authError("ContentInfo has no content")
	}

	var explicit asn1.RawValue
	explicitRest, err := asn1.Unmarshal(oidRest, &explicit)
	if err != nil {
		return nil, false, authError(fmt.Sprintf("cannot parse ContentInfo [0]: %v", err))
	}
	if len(explicitRest) > 0 {
		return nil, false, authError("trailing data after ContentInfo [0]")
	}
	if explicit.Class != asn1.ClassContextSpecific || explicit.Tag != 0 || !explicit.IsCompound {
		return nil, false, authError("ContentInfo content is not [0] CONSTRUCTED")
	}

	var sdSeq asn1.RawValue
	sdSeqRest, err := asn1.Unmarshal(explicit.Bytes, &sdSeq)
	if err != nil {
		return nil, false, authError(fmt.Sprintf("cannot parse inner SignedData SEQUENCE: %v", err))
	}
	if len(sdSeqRest) > 0 {
		return nil, false, authError("trailing data after SignedData in [0]")
	}
	if sdSeq.Tag != asn1.TagSequence || sdSeq.Class != asn1.ClassUniversal || !sdSeq.IsCompound {
		return nil, false, authError("inner content is not a constructed SEQUENCE")
	}
	return sdSeq.Bytes, true, nil
}

// validateCMSSchema validates complete CMS SignedData structure and returns
// a single certificate bag view and count, without retaining per-certificate views.
func validateCMSSchema(sdContent []byte, maxCertificates int64) (certBag []byte, certCount int, err error) {
	remaining := sdContent

	// version INTEGER
	var version int
	remaining, err = asn1.Unmarshal(remaining, &version)
	if err != nil {
		return nil, 0, authError(fmt.Sprintf("cannot parse SignedData version: %v", err))
	}
	if version != 1 && version != 3 {
		return nil, 0, authError(fmt.Sprintf("unsupported SignedData version %d", version))
	}

	// digestAlgorithms SET OF AlgorithmIdentifier — validate each entry.
	var digestAlgs asn1.RawValue
	remaining, err = asn1.Unmarshal(remaining, &digestAlgs)
	if err != nil {
		return nil, 0, authError(fmt.Sprintf("cannot parse digestAlgorithms: %v", err))
	}
	if !isUniversal(digestAlgs, asn1.TagSet, true) {
		return nil, 0, authError("digestAlgorithms is not a SET")
	}
	if err := validateAlgorithmSet(digestAlgs.Bytes, "digestAlgorithms"); err != nil {
		return nil, 0, err
	}

	// encapContentInfo SEQUENCE — must be detached id-data.
	var encapInfo asn1.RawValue
	remaining, err = asn1.Unmarshal(remaining, &encapInfo)
	if err != nil {
		return nil, 0, authError(fmt.Sprintf("cannot parse encapContentInfo: %v", err))
	}
	if !isUniversal(encapInfo, asn1.TagSequence, true) {
		return nil, 0, authError("encapContentInfo is not a SEQUENCE")
	}
	var contentType asn1.RawValue
	encapRest, err := asn1.Unmarshal(encapInfo.Bytes, &contentType)
	if err != nil {
		return nil, 0, authError(fmt.Sprintf("cannot parse contentType: %v", err))
	}
	if string(contentType.FullBytes) != dataOIDDER {
		return nil, 0, authError("detached content type is not id-data")
	}
	if len(encapRest) > 0 {
		return nil, 0, authError("SignedData has embedded content; only detached is accepted")
	}

	// Optional [0] certificates, [1] crls, then mandatory signerInfos SET.
	var foundCerts, foundCRLs, foundSignerInfos bool
	for len(remaining) > 0 {
		var field asn1.RawValue
		var fieldRest []byte
		fieldRest, err = asn1.Unmarshal(remaining, &field)
		if err != nil {
			return nil, 0, authError(fmt.Sprintf("cannot parse SignedData field: %v", err))
		}

		switch {
		case field.Class == asn1.ClassContextSpecific && field.Tag == 0 && field.IsCompound && !foundCerts && !foundCRLs && !foundSignerInfos:
			foundCerts = true
			certBag = field.Bytes
			certCount, err = countCerts(certBag, maxCertificates)
			if err != nil {
				return nil, 0, err
			}
		case field.Class == asn1.ClassContextSpecific && field.Tag == 1 && field.IsCompound && !foundCRLs && !foundSignerInfos:
			foundCRLs = true // Revocation evaluation belongs to the verifier.
		case isUniversal(field, asn1.TagSet, true) && !foundSignerInfos:
			foundSignerInfos = true
			if err := validateSignerInfos(field.Bytes); err != nil {
				return nil, 0, err
			}
		default:
			return nil, 0, authError(fmt.Sprintf("unexpected or out-of-order SignedData field tag %d class %d", field.Tag, field.Class))
		}
		remaining = fieldRest
	}

	if !foundSignerInfos {
		return nil, 0, authError("SignedData is missing mandatory signerInfos SET")
	}
	return certBag, certCount, nil
}

// countCerts accepts only ordinary X.509 certificate choices and never accumulates spans.
func countCerts(remaining []byte, limit int64) (int, error) {
	count := 0
	for len(remaining) > 0 {
		if int64(count) >= limit {
			return 0, budgetError("maxCertificates", "certificate count exceeds limit")
		}
		var value asn1.RawValue
		rest, err := asn1.Unmarshal(remaining, &value)
		if err != nil || !isUniversal(value, asn1.TagSequence, true) {
			return 0, authError("unsupported certificate choice")
		}
		count++
		remaining = rest
	}
	return count, nil
}

func isUniversal(value asn1.RawValue, tag int, constructed bool) bool {
	return value.Class == asn1.ClassUniversal && value.Tag == tag && value.IsCompound == constructed
}

// A DER OID contains one or more minimally encoded, terminated base-128
// subidentifiers. Validate their encoding without allocating an array of arcs.
func validOID(value asn1.RawValue) bool {
	if !isUniversal(value, asn1.TagOID, false) || len(value.Bytes) == 0 {
		return false
	}
	start := true
	for _, digit := range value.Bytes {
		if start && digit == 0x80 {
			return false
		}
		start = digit&0x80 == 0
	}
	return start
}

// validateAlgorithmSet validates each AlgorithmIdentifier in a SET OF.
func validateAlgorithmSet(content []byte, context string) error {
	remaining := content
	for len(remaining) > 0 {
		var err error
		remaining, err = consumeAlgorithmIdentifier(remaining, context)
		if err != nil {
			return err
		}
	}
	return nil
}

// validateSignerInfos validates that the signerInfos SET is non-empty and each
// SignerInfo has the required structural fields per RFC 5652 §5.3.
func validateSignerInfos(setContent []byte) error {
	if len(setContent) == 0 {
		return authError("signerInfos SET is empty; at least one signer required")
	}
	remaining := setContent
	count := 0
	for len(remaining) > 0 {
		var siSeq asn1.RawValue
		rest, err := asn1.Unmarshal(remaining, &siSeq)
		if err != nil {
			return authError(fmt.Sprintf("cannot parse SignerInfo SEQUENCE: %v", err))
		}
		if !isUniversal(siSeq, asn1.TagSequence, true) {
			return authError("SignerInfo is not a constructed SEQUENCE")
		}
		if err := validateOneSignerInfo(siSeq.Bytes); err != nil {
			return err
		}
		count++
		remaining = rest
	}
	if count == 0 {
		return authError("signerInfos SET is empty; at least one signer required")
	}
	return nil
}

// validateOneSignerInfo validates structural fields of a single SignerInfo
// per RFC 5652 §5.3 with version-identifier consistency.
func validateOneSignerInfo(content []byte) error {
	remaining := content

	// version INTEGER
	var siVersion int
	var err error
	remaining, err = asn1.Unmarshal(remaining, &siVersion)
	if err != nil {
		return authError(fmt.Sprintf("cannot parse SignerInfo version: %v", err))
	}
	if siVersion != 1 && siVersion != 3 {
		return authError(fmt.Sprintf("unsupported SignerInfo version %d", siVersion))
	}

	// sid: version-dependent identifier
	var sid asn1.RawValue
	remaining, err = asn1.Unmarshal(remaining, &sid)
	if err != nil {
		return authError(fmt.Sprintf("cannot parse SignerInfo sid: %v", err))
	}

	if err := validateSignerIdentifier(siVersion, sid); err != nil {
		return err
	}

	// digestAlgorithm AlgorithmIdentifier
	remaining, err = consumeAlgorithmIdentifier(remaining, "signer digestAlgorithm")
	if err != nil {
		return err
	}

	// Optional signedAttrs [0] IMPLICIT
	remaining, err = consumeOptionalSignerAttributes(remaining, 0xA0, "signedAttrs")
	if err != nil {
		return err
	}

	// signatureAlgorithm AlgorithmIdentifier
	remaining, err = consumeAlgorithmIdentifier(remaining, "signer signatureAlgorithm")
	if err != nil {
		return err
	}

	// signature OCTET STRING (must be non-empty)
	remaining, err = consumeSignerSignature(remaining)
	if err != nil {
		return err
	}

	// Optional unsignedAttrs [1] IMPLICIT
	remaining, err = consumeOptionalSignerAttributes(remaining, 0xA1, "unsignedAttrs")
	if err != nil {
		return err
	}

	if len(remaining) > 0 {
		return authError("trailing data in SignerInfo")
	}
	return nil
}

// validateSignerIdentifier checks the version-dependent sid structure.
func validateSignerIdentifier(version int, sid asn1.RawValue) error {
	switch version {
	case 1:
		return validateV1SignerIdentifier(sid)
	case 3:
		return validateV3SignerIdentifier(sid)
	}
	return nil
}

func validateV1SignerIdentifier(sid asn1.RawValue) error {
	if sid.Tag != asn1.TagSequence || sid.Class != asn1.ClassUniversal || !sid.IsCompound {
		return authError("SignerInfo v1 sid must be IssuerAndSerialNumber SEQUENCE")
	}
	var issuer asn1.RawValue
	sidRest, err := asn1.Unmarshal(sid.Bytes, &issuer)
	if err != nil || !validIssuerName(issuer) {
		return authError("SignerInfo v1 sid: invalid issuer Name")
	}
	var serial asn1.RawValue
	sidRest, err = asn1.Unmarshal(sidRest, &serial)
	if err != nil || !validSerial(serial) {
		return authError("SignerInfo v1 sid: invalid serialNumber")
	}
	if len(sidRest) > 0 {
		return authError("SignerInfo v1 sid: trailing data")
	}
	return nil
}

func validateV3SignerIdentifier(sid asn1.RawValue) error {
	if sid.Tag != 0 || sid.Class != asn1.ClassContextSpecific || sid.IsCompound {
		return authError("SignerInfo v3 sid must be [0] SubjectKeyIdentifier")
	}
	if len(sid.Bytes) == 0 {
		return authError("SignerInfo v3 sid: empty SubjectKeyIdentifier")
	}
	return nil
}

// consumeOptionalSignerAttributes consumes an optional IMPLICIT attribute set
// carried at the given context-specific tag byte.
func consumeOptionalSignerAttributes(data []byte, tag byte, name string) ([]byte, error) {
	if len(data) == 0 || data[0] != tag {
		return data, nil
	}
	var attrs asn1.RawValue
	rest, err := asn1.Unmarshal(data, &attrs)
	if err != nil {
		return nil, authError(fmt.Sprintf("cannot parse %s: %v", name, err))
	}
	if err := validateAttributeSet(attrs.Bytes); err != nil {
		return nil, err
	}
	return rest, nil
}

// consumeSignerSignature consumes the mandatory non-empty signature OCTET STRING.
func consumeSignerSignature(data []byte) ([]byte, error) {
	var sig asn1.RawValue
	rest, err := asn1.Unmarshal(data, &sig)
	if err != nil {
		return nil, authError(fmt.Sprintf("cannot parse signature: %v", err))
	}
	if !isUniversal(sig, asn1.TagOctetString, false) {
		return nil, authError("signature is not an OCTET STRING")
	}
	if len(sig.Bytes) == 0 {
		return nil, authError("SignerInfo signature is empty")
	}
	return rest, nil
}

// validIssuerName checks the RDN sequence and complete attribute entries without
// interpreting certificate name values. X.509 matching remains verifier work.
func validIssuerName(issuer asn1.RawValue) bool {
	if !isUniversal(issuer, asn1.TagSequence, true) {
		return false
	}
	for rdns := issuer.Bytes; len(rdns) != 0; {
		var rdn asn1.RawValue
		rest, err := asn1.Unmarshal(rdns, &rdn)
		if err != nil || !isUniversal(rdn, asn1.TagSet, true) || len(rdn.Bytes) == 0 {
			return false
		}
		for attrs := rdn.Bytes; len(attrs) != 0; {
			var attr, oid, value asn1.RawValue
			next, err := asn1.Unmarshal(attrs, &attr)
			if err != nil || !isUniversal(attr, asn1.TagSequence, true) {
				return false
			}
			valueDER, err := asn1.Unmarshal(attr.Bytes, &oid)
			if err != nil || !validOID(oid) {
				return false
			}
			tail, err := asn1.Unmarshal(valueDER, &value)
			if err != nil || len(tail) != 0 {
				return false
			}
			attrs = next
		}
		rdns = rest
	}
	return true
}

func validSerial(value asn1.RawValue) bool {
	b := value.Bytes
	return isUniversal(value, asn1.TagInteger, false) && len(b) != 0 &&
		b[0]&0x80 == 0 && !(b[0] == 0 && (len(b) == 1 || b[1]&0x80 == 0))
}

// consumeAlgorithmIdentifier validates an AlgorithmIdentifier SEQUENCE:
// canonical primitive OID + zero or one complete DER parameter, no extra.
func consumeAlgorithmIdentifier(data []byte, name string) ([]byte, error) {
	var alg asn1.RawValue
	rest, err := asn1.Unmarshal(data, &alg)
	if err != nil {
		return nil, authError(fmt.Sprintf("cannot parse %s: %v", name, err))
	}
	if alg.Tag != asn1.TagSequence || alg.Class != asn1.ClassUniversal || !alg.IsCompound {
		return nil, authError(fmt.Sprintf("%s is not a SEQUENCE", name))
	}
	var oid asn1.RawValue
	algRest, err := asn1.Unmarshal(alg.Bytes, &oid)
	if err != nil || !validOID(oid) {
		return nil, authError(fmt.Sprintf("%s: invalid or non-primitive OID", name))
	}
	if len(algRest) > 0 {
		var param asn1.RawValue
		paramRest, err := asn1.Unmarshal(algRest, &param)
		if err != nil {
			return nil, authError(fmt.Sprintf("%s: invalid parameter", name))
		}
		if len(paramRest) > 0 {
			return nil, authError(fmt.Sprintf("%s: extra data after parameter", name))
		}
	}
	return rest, nil
}

// validateAttributeSet validates each Attribute in a SET OF.
func validateAttributeSet(content []byte) error {
	if len(content) == 0 {
		return authError("attribute SET is empty")
	}
	remaining := content
	for len(remaining) > 0 {
		var attr asn1.RawValue
		var err error
		remaining, err = asn1.Unmarshal(remaining, &attr)
		if err != nil {
			return authError(fmt.Sprintf("cannot parse attribute: %v", err))
		}
		if !isUniversal(attr, asn1.TagSequence, true) {
			return authError("attribute is not a SEQUENCE")
		}
		var attrOID asn1.RawValue
		attrRest, err := asn1.Unmarshal(attr.Bytes, &attrOID)
		if err != nil || !validOID(attrOID) {
			return authError("attribute: missing or invalid OID")
		}
		var values asn1.RawValue
		attrRest, err = asn1.Unmarshal(attrRest, &values)
		if err != nil {
			return authError("attribute: missing value SET")
		}
		if !isUniversal(values, asn1.TagSet, true) || len(values.Bytes) == 0 {
			return authError("attribute: empty or invalid value SET")
		}
		if len(attrRest) > 0 {
			return authError("attribute: trailing data")
		}
	}
	return nil
}

// --- Exact bare wrapper (Invariant 3) ---

func derLenWidth(n int) int {
	if n < 128 {
		return 1
	}
	width := 1
	for v := n; v != 0; v >>= 8 {
		width++
	}
	return width
}

func bareWrapperSize(inner int) (body, total int, ok bool) {
	const maxInt = int(^uint(0) >> 1)
	if inner < 0 || inner > maxInt-(len(signedDataOIDDER)+1+derLenWidth(inner)) {
		return 0, 0, false
	}
	body = len(signedDataOIDDER) + 1 + derLenWidth(inner) + inner
	header := 1 + derLenWidth(body)
	if body > maxInt-header {
		return 0, 0, false
	}
	return body, body + header, true
}

func putDERHeader(dst []byte, tag byte, n int) int {
	dst[0] = tag
	width := derLenWidth(n)
	if width == 1 {
		dst[1] = byte(n)
		return 2
	}
	dst[1] = 0x80 | byte(width-1)
	for i := width; i > 1; i-- {
		dst[i] = byte(n)
		n >>= 8
	}
	return width + 1
}

func writeBareWrapper(dst, inner []byte, body int) {
	pos := putDERHeader(dst, 0x30, body)
	pos += copy(dst[pos:], signedDataOIDDER)
	pos += putDERHeader(dst[pos:], 0xa0, len(inner))
	copy(dst[pos:], inner)
}

// addChecked adds n to *total and returns a budget error if it would exceed max.
func addChecked(total *int64, n, max int64) error {
	if n < 0 {
		return budgetError("maxScratchBytes", "negative scratch value")
	}
	sum := *total + n
	if sum < *total {
		return budgetError("maxScratchBytes", "scratch overflow")
	}
	if sum > max {
		return budgetError("maxScratchBytes", fmt.Sprintf("scratch %d exceeds limit %d", sum, max))
	}
	*total = sum
	return nil
}

// IsBudgetError reports whether err is an AuthError with ResourceLimitExceeded.
func IsBudgetError(err error) bool {
	var ae *AuthError
	return errors.As(err, &ae) && ae.Reason == reasonResourceLimitExceeded
}

// IsAuthError reports whether err is an AuthError with ArtifactUnauthenticated.
func IsAuthError(err error) bool {
	var ae *AuthError
	return errors.As(err, &ae) && ae.Reason == reasonArtifactUnauthenticated
}
