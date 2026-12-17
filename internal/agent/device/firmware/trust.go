package firmware

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/systeminfo"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
)

// ApprovalSource provides bounded read-only access to independently
// provisioned approval data from a trusted immutable snapshot. Compatible
// with fileio.File (io.ReaderAt + Size()). The source extent is trusted;
// the caller does not independently supply a detached size.
type ApprovalSource interface {
	io.ReaderAt
	Size() int64
}

// Trust policy directory and file naming conventions.
const (
	trustBaseDir     = "/etc/flightctl/firmware/trust.d"
	trustPolicyFile  = "policy.json"
	trustMaxFileSize = 1 << 20 // 1 MiB limit for policy and certificate files
)

// Supported verifier modes.
const (
	VerifierModeEDK2FmpPKCS7V1 = "edk2-fmp-pkcs7-v1"
)

// edk2TestRootFingerprint is the SHA-256 of the DER-encoded EDK II TestRoot
// certificate (BaseTools/Source/Python/Pkcs7Sign/TestRoot.cer,
// CN=TestRoot, O=TianoCore, OU=EDKII). This development-only signing anchor
// must never be accepted for production firmware trust. The fingerprint
// matches the value published in FmpDevicePkg/FmpDevicePkg.dec
// PcdFmpDeviceTestKeySha256Digest. Built-in rejection cannot be disabled,
// replaced or satisfied by policy configuration.
//
// Source: https://github.com/tianocore/edk2 at commit
// f89b6fe0858b631c6c8f51850c427e88f6655f4b, file
// BaseTools/Source/Python/Pkcs7Sign/TestRoot.cer (1008 bytes DER).
const edk2TestRootFingerprint = "2e97891bdbe708aa8cb28fad20a983c7847d4fee4825e94d39fa349ab8b1c426"

// validVerifierModes lists the supported verifier mode identifiers.
var validVerifierModes = []string{
	VerifierModeEDK2FmpPKCS7V1,
}

// TrustPolicy is the provisioned trust configuration for one firmware profile.
// Loaded from /etc/flightctl/firmware/trust.d/<profile>/policy.json and its
// referenced certificate files. ContentFingerprint is derived from actual
// parsed DER certificate bytes, not raw file content.
type TrustPolicy struct {
	ID                 string
	Revision           int64
	Profile            string
	InstalledBuilds    []string          // allowed installed-UEFI build identities
	ResourceGUIDs      []string          // expected FMP resource GUIDs
	FmpAnchors         []TrustAnchor     // capsule trust anchors with DER fingerprints
	DeniedCerts        []CertFingerprint // denied certificate fingerprints
	VerifierMode       string            // e.g. "edk2-fmp-pkcs7-v1"
	ContentFingerprint string            // SHA-256 of canonical trust content (DER bytes)
}

// TrustAnchor identifies one public certificate file for signature verification.
// Fingerprint is computed from the parsed X.509 DER bytes, not from the file.
type TrustAnchor struct {
	Path        string // relative to trust.d/<profile>/; diagnostics only
	Fingerprint string // SHA-256 of parsed DER-encoded certificate bytes
	Subject     string // certificate subject DN; diagnostics only
	derBytes    []byte // unexported; for content fingerprint computation
}

// DERBytes returns the raw DER-encoded certificate bytes for the anchor.
func (a TrustAnchor) DERBytes() []byte { return a.derBytes }

// CertFingerprint is a SHA-256 fingerprint identifying a denied certificate.
type CertFingerprint struct {
	Fingerprint string
	Reason      string // human-readable denial reason
}

// InstalledIdentityObservation holds the runtime-observed installed-UEFI and
// board identity from the actual host platform. The adapter reads these values
// from the host; it does not mint approval.
type InstalledIdentityObservation struct {
	Build           string   // observed installed-UEFI firmware build
	BoardCompatible []string // observed device-tree compatible list
	Carrier         string   // observed carrier/board name
	SKU             string   // observed product SKU
}

// ObserveInstalledIdentity reads the current installed-UEFI build and board
// identity from the host via the systeminfo provider. The adapter feeds
// observed identity but does not mint its own approval — approval comes
// from the independently provisioned qualification record.
func ObserveInstalledIdentity(host systeminfo.FirmwareHostInfo) InstalledIdentityObservation {
	return InstalledIdentityObservation{
		Build:           host.FirmwareBuild,
		BoardCompatible: host.BoardCompatible,
		Carrier:         host.Carrier,
		SKU:             host.SKU,
	}
}

// QualificationBinding is the independently provisioned and approved record
// that binds exact certificate DER fingerprints to the observed installed-UEFI
// build/board, firmware FMP trust for the selected profile/targets, and
// qualified verifier. Config/policy.json alone cannot approve bindings.
// Obtained only via ValidateApprovalRecord from independently provisioned bytes.
type QualificationBinding struct {
	Profile            string                    `json:"profile"`
	FmpRole            string                    `json:"fmpRole"`
	InstalledBuild     string                    `json:"installedBuild"`
	BoardCompatible    []string                  `json:"boardCompatible"`
	Carrier            string                    `json:"carrier"`
	SKU                string                    `json:"sku"`
	AnchorFingerprints []string                  `json:"anchorFingerprints"`
	VerifierIdentity   string                    `json:"verifierIdentity"`
	TargetMappings     []QualifiedTargetMapping  `json:"targetMappings"`
	OverlayLocators    []QualifiedOverlayLocator `json:"overlayLocators,omitempty"`
}

// QualifiedTargetMapping is a type alias for the shared definition.
type QualifiedTargetMapping = policy.QualifiedTargetMapping

// trustPolicyJSON is the JSON schema for a trust policy file.
type trustPolicyJSON struct {
	ID              string                `json:"id"`
	Revision        int64                 `json:"revision"`
	Profile         string                `json:"profile"`
	InstalledBuilds []string              `json:"installedBuilds"`
	ResourceGUIDs   []string              `json:"resourceGUIDs"`
	FmpAnchors      []trustAnchorJSON     `json:"fmpAnchors"`
	DeniedCerts     []certFingerprintJSON `json:"deniedCerts"`
	VerifierMode    string                `json:"verifierMode"`
}

type trustAnchorJSON struct {
	Path string `json:"path"`
}

type certFingerprintJSON struct {
	Fingerprint string `json:"fingerprint"`
	Reason      string `json:"reason"`
}

// LoadTrustPolicy reads the trust policy for the named profile from
// /etc/flightctl/firmware/trust.d/<profile>/policy.json and its referenced
// certificate files via fileio.ReadWriter. Each certificate file is strictly
// decoded as PEM or raw DER containing exactly one X.509 certificate;
// extra material, non-certificate PEM blocks, and duplicate certs are
// rejected. Fingerprints are computed from the parsed DER bytes.
// Built-in rejection of the EDK II TestRoot development anchor cannot be
// disabled, replaced or satisfied by policy configuration.
// Returns TrustPrerequisiteMissing-typed FetchError for missing/invalid policy.
func LoadTrustPolicy(profile string, rw fileio.ReadWriter) (*TrustPolicy, error) {
	if err := validateTrustProfile(profile); err != nil {
		return nil, err
	}
	profileDir := trustBaseDir + "/" + profile
	return loadTrustPolicy(profile, func(name string, limit int64) ([]byte, error) {
		return rw.ReadFileLimited(profileDir+"/"+name, limit)
	}, func(name string, limit int64) ([]byte, error) {
		return rw.ReadFileInRoot(profileDir, name, limit)
	})
}

func validateTrustProfile(profile string) error {
	if profile == "" {
		return trustError("trust policy profile name is empty")
	}
	if strings.ContainsAny(profile, "/\\\x00") || profile == "." || profile == ".." {
		return trustError("trust policy profile name contains invalid characters")
	}
	return nil
}

func loadTrustPolicy(profile string, readPolicy, readAnchor func(string, int64) ([]byte, error)) (*TrustPolicy, error) {
	policyData, err := readPolicy(trustPolicyFile, trustMaxFileSize)
	if err != nil {
		return nil, trustError(fmt.Sprintf("cannot read trust policy for profile %q: %v", profile, err))
	}

	// Strict field validation on policy JSON: exact keys, no duplicates.
	policyReqNonNull := map[string]bool{
		"id": true, "revision": true, "profile": true,
		"installedBuilds": true, "resourceGUIDs": true,
		"fmpAnchors": true, "verifierMode": true,
	}
	rootFields, err := strictParseObject(policyData, policyAllowedKeys, policyReqNonNull)
	if err != nil {
		return nil, trustError(fmt.Sprintf("strict policy validation for profile %q: %v", profile, err))
	}

	// Validate nested anchor and denial entries.
	if err := validatePolicyNestedKeys(rootFields); err != nil {
		return nil, trustError(fmt.Sprintf("strict policy nested validation for profile %q: %v", profile, err))
	}

	var raw trustPolicyJSON
	if err := json.Unmarshal(policyData, &raw); err != nil {
		return nil, trustError(fmt.Sprintf("cannot parse trust policy for profile %q: %v", profile, err))
	}

	if err := validatePolicyFields(raw, profile); err != nil {
		return nil, err
	}

	// Load anchor certificates: strict X.509 decode, single cert per file.
	anchors, err := loadAnchors(raw.FmpAnchors, readAnchor)
	if err != nil {
		return nil, err
	}

	// Check for duplicate anchor fingerprints.
	seenFP := make(map[string]string, len(anchors))
	for _, a := range anchors {
		if prev, dup := seenFP[a.Fingerprint]; dup {
			return nil, trustError(fmt.Sprintf("duplicate anchor fingerprint %s from %q and %q",
				a.Fingerprint, prev, a.Path))
		}
		seenFP[a.Fingerprint] = a.Path
	}

	// Parse denied certificate fingerprints.
	denied, err := parseDeniedCerts(raw.DeniedCerts)
	if err != nil {
		return nil, err
	}

	// Cross-check: anchors must not be on the deny list.
	for _, a := range anchors {
		for _, deny := range denied {
			if a.Fingerprint == deny.Fingerprint {
				return nil, trustError(fmt.Sprintf("trust anchor %q is on the deny list: %s",
					a.Path, deny.Reason))
			}
		}
	}

	contentFP := computeContentFingerprint(anchors, denied, raw.ResourceGUIDs, raw.InstalledBuilds)

	return &TrustPolicy{
		ID:                 raw.ID,
		Revision:           raw.Revision,
		Profile:            raw.Profile,
		InstalledBuilds:    raw.InstalledBuilds,
		ResourceGUIDs:      raw.ResourceGUIDs,
		FmpAnchors:         anchors,
		DeniedCerts:        denied,
		VerifierMode:       raw.VerifierMode,
		ContentFingerprint: contentFP,
	}, nil
}

// PolicyChanged reports whether the effective trust content fingerprint differs
// from the fingerprint recorded in a prior authentication receipt.
func (p *TrustPolicy) PolicyChanged(priorFingerprint string) bool {
	return p.ContentFingerprint != priorFingerprint
}

// QualificationRecordBudget is the local budget key for the qualification
// record size limit. Task 6 carries this forward to the release admission.
const QualificationRecordBudget = "maxQualificationRecordBytes"

// DefaultMaxQualificationRecordBytes is the default limit for the approval
// record read.
const DefaultMaxQualificationRecordBytes int64 = 64 * 1024

// approvalRecordVersion and approvalEnvelopeJSON are aliases for test compatibility.
const approvalRecordVersion = 1

type approvalEnvelopeJSON struct {
	Version    int               `json:"version"`
	Candidates []json.RawMessage `json:"candidates"`
}

// QualifiedOverlayLocator aliases the shared type for existing consumers.
type QualifiedOverlayLocator = policy.QualifiedOverlayLocator

// ValidatedApproval is the result of ValidateApprovalRecord. Contains the
// decoded binding and the SHA-256 digest of the exact verified input bytes.
// Only returned after all checks pass.
type ValidatedApproval struct {
	Binding QualificationBinding
	Digest  string // SHA-256 of the exact verified input bytes
}

// SelectedTarget is a type alias for the shared definition.
type SelectedTarget = policy.SelectedTarget

// ApprovalInput carries the independently provisioned approval record source
// and the trusted pin for validation.
type ApprovalInput struct {
	// Source is the read-only handle to an immutable trusted snapshot.
	// Its Size() is the trustworthy extent; no detached caller-supplied size.
	Source         ApprovalSource
	Limit          int64  // configured budget; zero uses default
	ExpectedDigest string // independently supplied trusted pin for ENTIRE input
	ExpectedRole   string // independently expected FMP firmware role
}

// boundedReaderAt wraps an underlying io.ReaderAt, tracking remaining byte
// budget. Capacity is reserved BEFORE forwarding to the underlying reader.
// One instance is shared for all reads within a single snapshot validation;
// nested or chained reads share the same remaining budget.
type boundedReaderAt struct {
	underlying io.ReaderAt
	extent     int64 // total trusted snapshot size
	remaining  int64
}

func newBoundedReaderAt(r io.ReaderAt, extent, budget int64) *boundedReaderAt {
	return &boundedReaderAt{underlying: r, extent: extent, remaining: budget}
}

func (b *boundedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	size := int64(len(p))
	if size > b.remaining {
		return 0, qualificationLimitError(fmt.Sprintf(
			"read request %d exceeds remaining budget %d", size, b.remaining))
	}
	if off < 0 || off > b.extent || size > b.extent-off {
		return 0, qualificationLimitError("read offset/size out of bounds")
	}
	if size == 0 {
		return 0, nil
	}
	b.remaining -= size // Reserve the whole request BEFORE calling out.
	return b.underlying.ReadAt(p, off)
}

func qualificationLimitError(detail string) *FetchError {
	return &FetchError{
		Reason:         ReasonResourceLimitExceeded,
		ExceededBudget: QualificationRecordBudget,
		Err:            errors.New(detail),
	}
}

// ValidateApprovalRecord reads bounded approval record bytes from a trusted
// immutable snapshot, verifies the entire content against an independently
// supplied digest pin, validates all entries structurally, selects exactly one
// contextually matching candidate, and validates the full binding. Size over
// limit yields ResourceLimitExceeded with QualificationRecordBudget.
// Any malformed or unsupported entry in the document rejects the entire input.
func (p *TrustPolicy) ValidateApprovalRecord(
	input ApprovalInput,
	observed InstalledIdentityObservation,
	verifierIdentity string,
	selectedTargets []SelectedTarget,
) (*ValidatedApproval, error) {
	if input.ExpectedDigest == "" {
		return nil, trustError("no independent expected digest for approval record")
	}
	if input.ExpectedRole == "" {
		return nil, trustError("no independent expected FMP role for approval record")
	}
	rawBytes, err := readTrustSnapshot(input.Source, input.Limit)
	if err != nil {
		return nil, err
	}

	// Pin the ENTIRE input bytes with the independent expected digest.
	inputDigest := derSHA256(rawBytes)
	if inputDigest != input.ExpectedDigest {
		return nil, trustError("approval record digest does not match independent expected digest")
	}

	return validateApprovalBytes(rawBytes, inputDigest, approvalContext{
		policy: p, observed: observed, verifierIdentity: verifierIdentity,
		expectedRole: input.ExpectedRole, selectedTargets: selectedTargets,
	})
}

func readTrustSnapshot(source ApprovalSource, limit int64) ([]byte, error) {
	if limit < 0 {
		return nil, trustError(fmt.Sprintf("negative qualification record limit %d", limit))
	}
	if limit == 0 {
		limit = DefaultMaxQualificationRecordBytes
	}
	if source == nil {
		return nil, trustError("no independently provisioned qualification record")
	}

	// Trusted extent from the same open snapshot.
	extent := source.Size()
	if extent < 0 || extent > limit {
		return nil, &FetchError{
			Reason:         ReasonResourceLimitExceeded,
			ExceededBudget: QualificationRecordBudget,
			Err: fmt.Errorf("approval record size %d exceeds limit %d",
				extent, limit),
		}
	}
	if extent == 0 {
		return nil, trustError("approval record is empty")
	}

	// Check extent fits in int for allocation.
	if extent > int64(^uint(0)>>1) {
		return nil, qualificationLimitError("approval record extent overflows int")
	}

	// Read in bounded chunks through a shared guard.
	bounded := newBoundedReaderAt(source, extent, limit)
	rawBytes := make([]byte, int(extent))
	const chunkSize = 32768
	var total int64
	for total < extent {
		step := chunkSize
		if remain := extent - total; remain < int64(step) {
			step = int(remain)
		}
		n, err := bounded.ReadAt(rawBytes[total:total+int64(step)], total)
		if err != nil && !(err == io.EOF && total+int64(n) == extent) {
			// Preserve typed budget errors from the guard.
			var fe *FetchError
			if errors.As(err, &fe) {
				return nil, fe
			}
			return nil, trustError(fmt.Sprintf("cannot read approval record: %v", err))
		}
		if n != step {
			return nil, trustError(fmt.Sprintf("short read at offset %d: got %d expected %d",
				total, n, step))
		}
		total += int64(n)
	}

	// Recheck source size after reading — reject if snapshot changed.
	if source.Size() != extent {
		return nil, trustError("approval record source size changed during read")
	}

	return rawBytes, nil
}

// validateApprovalBytes only checks an already admitted snapshot's contents.
// Its caller is responsible for establishing byte provenance and identity.
// Uses the shared strict pipeline from internal/firmwarepolicy.
func validateApprovalBytes(rawBytes []byte, inputDigest string, ctx approvalContext) (*ValidatedApproval, error) {
	// Use the shared ExtractCandidates → DecodeAllCandidates → SelectByContext pipeline.
	candidates, err := policy.ExtractCandidates(rawBytes)
	if err != nil {
		return nil, trustError(fmt.Sprintf("approval document: %v", err))
	}

	decodedCandidates, err := policy.DecodeAllCandidates(candidates)
	if err != nil {
		return nil, trustError(fmt.Sprintf("malformed candidate in approval document: %v", err))
	}

	// Build the shared ApprovalContext from the agent-specific approvalContext.
	pCtx := policy.ApprovalContext{
		Profile:          ctx.policy.Profile,
		ExpectedRole:     ctx.expectedRole,
		InstalledBuild:   ctx.observed.Build,
		BoardCompatible:  ctx.observed.BoardCompatible,
		Carrier:          ctx.observed.Carrier,
		SKU:              ctx.observed.SKU,
		VerifierIdentity: ctx.verifierIdentity,
		AnchorFPs:        sortedAnchorFingerprints(ctx.policy.FmpAnchors),
		SelectedTargets:  ctx.selectedTargets,
		PolicyGUIDs:      ctx.policy.ResourceGUIDs,
	}

	matched, err := policy.SelectByContext(decodedCandidates, pCtx)
	if err != nil {
		return nil, trustError(fmt.Sprintf("context matching: %v", err))
	}

	targetMappings, err := policy.ConvertTargetMappings(matched.TargetMappings)
	if err != nil {
		return nil, trustError(fmt.Sprintf("target mapping validation: %v", err))
	}

	binding := QualificationBinding{
		Profile:            matched.Profile,
		FmpRole:            matched.FmpRole,
		InstalledBuild:     matched.InstalledBuild,
		BoardCompatible:    matched.BoardCompatible,
		Carrier:            matched.Carrier,
		SKU:                matched.SKU,
		AnchorFingerprints: matched.AnchorFingerprints,
		VerifierIdentity:   matched.VerifierIdentity,
		TargetMappings:     targetMappings,
		OverlayLocators:    matched.OverlayLocators,
	}

	return &ValidatedApproval{Binding: binding, Digest: inputDigest}, nil
}

type approvalContext struct {
	policy           *TrustPolicy
	observed         InstalledIdentityObservation
	verifierIdentity string
	expectedRole     string
	selectedTargets  []SelectedTarget
}

// Local aliases for the key sets used by policy-specific code that stays
// in this package (validatePolicyNestedKeys).
var (
	policyAllowedKeys = []string{"id", "revision", "profile", "installedBuilds",
		"resourceGUIDs", "fmpAnchors", "deniedCerts", "verifierMode"}
)

// requiredNonNull lists fields that must not be JSON null in a record.
// strictParseObject delegates to the shared implementation in firmwarepolicy.
// Kept as a package-level function for use by policy-specific validation code.
var strictParseObject = policy.StrictParseObject

// validatePolicyNestedKeys strictly validates nested anchor and denial JSON
// objects within the policy. Each anchor must have only {"path"} (required).
// Each denial must have only {"fingerprint","reason"} (fingerprint required).
func validatePolicyNestedKeys(fields map[string]json.RawMessage) error {
	anchorKeys := []string{"path"}
	anchorReq := map[string]bool{"path": true}
	if anchors, ok := fields["fmpAnchors"]; ok {
		var arr []json.RawMessage
		if err := json.Unmarshal(anchors, &arr); err != nil {
			return fmt.Errorf("fmpAnchors: %w", err)
		}
		for i, a := range arr {
			if _, err := strictParseObject(a, anchorKeys, anchorReq); err != nil {
				return fmt.Errorf("fmpAnchors[%d]: %w", i, err)
			}
		}
	}
	denialKeys := []string{"fingerprint", "reason"}
	denialReq := map[string]bool{"fingerprint": true}
	if denials, ok := fields["deniedCerts"]; ok && string(denials) != "null" {
		var arr []json.RawMessage
		if err := json.Unmarshal(denials, &arr); err != nil {
			return fmt.Errorf("deniedCerts: %w", err)
		}
		for i, d := range arr {
			if _, err := strictParseObject(d, denialKeys, denialReq); err != nil {
				return fmt.Errorf("deniedCerts[%d]: %w", i, err)
			}
		}
	}
	return nil
}

func validatePolicyFields(raw trustPolicyJSON, profile string) error {
	if raw.ID == "" {
		return trustError("trust policy ID is empty")
	}
	if raw.Revision < 1 {
		return trustError("trust policy revision must be positive")
	}
	if raw.Profile == "" {
		return trustError("trust policy profile is empty")
	}
	if raw.Profile != profile {
		return trustError(fmt.Sprintf("trust policy profile %q does not match requested %q",
			raw.Profile, profile))
	}
	if len(raw.InstalledBuilds) == 0 {
		return trustError("trust policy declares no installed-UEFI build identities")
	}
	for _, b := range raw.InstalledBuilds {
		if b == "" {
			return trustError("trust policy contains an empty installed build identity")
		}
	}
	if len(raw.ResourceGUIDs) == 0 {
		return trustError("trust policy declares no expected FMP resource GUIDs")
	}
	for _, g := range raw.ResourceGUIDs {
		if g == "" {
			return trustError("trust policy contains an empty resource GUID")
		}
	}
	if len(raw.FmpAnchors) == 0 {
		return trustError("trust policy declares no FMP trust anchors")
	}
	if !slices.Contains(validVerifierModes, raw.VerifierMode) {
		return trustError(fmt.Sprintf("unknown verifier mode %q", raw.VerifierMode))
	}
	return nil
}

// loadAnchors loads each anchor certificate file, strictly decoding exactly
// one X.509 certificate per file. Built-in rejection of the EDK II TestRoot
// development anchor is enforced before any policy-level deny check.
func loadAnchors(anchors []trustAnchorJSON, readAnchor func(string, int64) ([]byte, error)) ([]TrustAnchor, error) {
	result := make([]TrustAnchor, 0, len(anchors))
	for _, a := range anchors {
		if a.Path == "" {
			return nil, trustError("trust policy contains an anchor with empty path")
		}

		fileData, err := readAnchor(a.Path, trustMaxFileSize)
		if err != nil {
			return nil, trustError(fmt.Sprintf("cannot read anchor %q: %v", a.Path, err))
		}
		if len(fileData) == 0 {
			return nil, trustError(fmt.Sprintf("anchor %q is empty", a.Path))
		}

		derBytes, subject, err := decodeSingleCertificate(fileData, a.Path)
		if err != nil {
			return nil, trustError(fmt.Sprintf("anchor %q: %v", a.Path, err))
		}

		fp := derSHA256(derBytes)

		// Built-in rejection: EDK II TestRoot development anchor.
		// This check cannot be disabled, replaced or satisfied by policy.
		if fp == edk2TestRootFingerprint {
			return nil, trustError(fmt.Sprintf(
				"anchor %q is the EDK II TestRoot development certificate (subject=%s); "+
					"production firmware trust must not use this anchor", a.Path, subject))
		}

		result = append(result, TrustAnchor{
			Path:        a.Path,
			Fingerprint: fp,
			Subject:     subject,
			derBytes:    derBytes,
		})
	}
	return result, nil
}

// decodeSingleCertificate strictly decodes exactly one X.509 certificate from
// data. If PEM, requires exactly one CERTIFICATE block with no trailing data.
// If raw DER, parses directly. Returns DER bytes and subject string.
func decodeSingleCertificate(data []byte, name string) ([]byte, string, error) {
	block, rest := pem.Decode(data)
	if block != nil {
		if block.Type != "CERTIFICATE" {
			return nil, "", fmt.Errorf("PEM block type %q is not CERTIFICATE", block.Type)
		}
		rest = trimWhitespace(rest)
		if len(rest) > 0 {
			return nil, "", fmt.Errorf("extra material after PEM CERTIFICATE block")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, "", fmt.Errorf("cannot parse X.509 from PEM: %w", err)
		}
		return block.Bytes, cert.Subject.String(), nil
	}
	cert, err := x509.ParseCertificate(data)
	if err != nil {
		return nil, "", fmt.Errorf("cannot parse X.509 certificate: %w", err)
	}
	return cert.Raw, cert.Subject.String(), nil
}

func parseDeniedCerts(raw []certFingerprintJSON) ([]CertFingerprint, error) {
	result := make([]CertFingerprint, 0, len(raw))
	for _, d := range raw {
		if d.Fingerprint == "" {
			return nil, trustError("denied certificate has empty fingerprint")
		}
		fp := strings.ToLower(d.Fingerprint)
		if !isHexSHA256(fp) {
			return nil, trustError(fmt.Sprintf("denied fingerprint %q is not valid hex SHA-256", d.Fingerprint))
		}
		result = append(result, CertFingerprint{Fingerprint: fp, Reason: d.Reason})
	}
	return result, nil
}

func computeContentFingerprint(anchors []TrustAnchor, denied []CertFingerprint, guids, builds []string) string {
	h := sha256.New()
	sorted := make([]TrustAnchor, len(anchors))
	copy(sorted, anchors)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Fingerprint < sorted[j].Fingerprint })
	for _, a := range sorted {
		h.Write([]byte("anchor:"))
		h.Write(a.derBytes)
		h.Write([]byte{0})
	}
	denyFPs := make([]string, len(denied))
	for i, d := range denied {
		denyFPs[i] = d.Fingerprint
	}
	sort.Strings(denyFPs)
	for _, fp := range denyFPs {
		h.Write([]byte("deny:"))
		h.Write([]byte(fp))
		h.Write([]byte{0})
	}
	sg := make([]string, len(guids))
	copy(sg, guids)
	sort.Strings(sg)
	for _, g := range sg {
		h.Write([]byte("guid:"))
		h.Write([]byte(g))
		h.Write([]byte{0})
	}
	sb := make([]string, len(builds))
	copy(sb, builds)
	sort.Strings(sb)
	for _, b := range sb {
		h.Write([]byte("build:"))
		h.Write([]byte(b))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func sortedAnchorFingerprints(anchors []TrustAnchor) []string {
	fps := make([]string, len(anchors))
	for i, a := range anchors {
		fps[i] = a.Fingerprint
	}
	sort.Strings(fps)
	return fps
}

func derSHA256(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// isHexSHA256 delegates to the shared implementation.
var isHexSHA256 = policy.IsHexSHA256

func trimWhitespace(b []byte) []byte {
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t' || b[0] == '\n' || b[0] == '\r') {
		b = b[1:]
	}
	return b
}

func trustError(msg string) *FetchError {
	return &FetchError{
		Reason: ReasonTrustPrerequisiteMissing,
		Err:    errors.New(msg),
	}
}
