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

// QualifiedTargetMapping is a per-target approved mapping from raw NVIDIA
// version to BSP version, qualified per target/platform.
type QualifiedTargetMapping struct {
	TargetGUID             string  `json:"targetGUID"`
	UpdateImageIndex       uint8   `json:"updateImageIndex"`
	UpdateHardwareInstance *uint64 `json:"updateHardwareInstance,omitempty"`
	RawVersion             uint32  `json:"rawVersion"`
	BSPVersion             string  `json:"bspVersion"`
}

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
	if profile == "" {
		return nil, trustError("trust policy profile name is empty")
	}
	if strings.ContainsAny(profile, "/\\") || profile == "." || profile == ".." {
		return nil, trustError("trust policy profile name contains invalid characters")
	}

	profileDir := trustBaseDir + "/" + profile
	policyPath := profileDir + "/" + trustPolicyFile

	policyData, err := rw.ReadFileLimited(policyPath, trustMaxFileSize)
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
	anchors, err := loadAnchors(raw.FmpAnchors, profileDir, rw)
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

// approvalRecordVersion is the only accepted version of the record format.
const approvalRecordVersion = 1

// QualifiedOverlayLocator identifies a capsule-contained overlay and its
// qualified parser/locator for deriving overlay membership and digest from
// authenticated protected bytes. Task 7 uses this metadata.
type QualifiedOverlayLocator struct {
	Component string `json:"component"`
	Format    string `json:"format"`
}

// approvalRecordRaw uses pointer fields for presence-aware decode.
type approvalRecordRaw struct {
	Version            *int                      `json:"version"`
	Profile            string                    `json:"profile"`
	FmpRole            string                    `json:"fmpRole"`
	InstalledBuild     string                    `json:"installedBuild"`
	BoardCompatible    []string                  `json:"boardCompatible"`
	Carrier            string                    `json:"carrier"`
	SKU                string                    `json:"sku"`
	AnchorFingerprints []string                  `json:"anchorFingerprints"`
	VerifierIdentity   string                    `json:"verifierIdentity"`
	TargetMappings     []targetMappingRaw        `json:"targetMappings"`
	OverlayLocators    []QualifiedOverlayLocator `json:"overlayLocators,omitempty"`
}

// targetMappingRaw uses pointer fields so omitted/null is distinguishable
// from zero for numeric fields.
type targetMappingRaw struct {
	TargetGUID             string  `json:"targetGUID"`
	UpdateImageIndex       *uint8  `json:"updateImageIndex"`
	UpdateHardwareInstance *uint64 `json:"updateHardwareInstance,omitempty"`
	RawVersion             *uint32 `json:"rawVersion"`
	BSPVersion             string  `json:"bspVersion"`
}

// approvalEnvelopeJSON wraps one or more candidate records.
type approvalEnvelopeJSON struct {
	Version    int               `json:"version"`
	Candidates []json.RawMessage `json:"candidates"`
}

// ValidatedApproval is the result of ValidateApprovalRecord. Contains the
// decoded binding and the SHA-256 digest of the exact verified input bytes.
// Only returned after all checks pass.
type ValidatedApproval struct {
	Binding QualificationBinding
	Digest  string // SHA-256 of the exact verified input bytes
}

// SelectedTarget is a single expected FMP payload identity from the
// independently qualified selection.
type SelectedTarget struct {
	TargetGUID             string
	UpdateImageIndex       uint8
	UpdateHardwareInstance *uint64 // nil if not applicable; distinct from zero
}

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
	limit := input.Limit
	if limit < 0 {
		return nil, trustError(fmt.Sprintf("negative qualification record limit %d", limit))
	}
	if limit == 0 {
		limit = DefaultMaxQualificationRecordBytes
	}
	if input.ExpectedDigest == "" {
		return nil, trustError("no independent expected digest for approval record")
	}
	if input.ExpectedRole == "" {
		return nil, trustError("no independent expected FMP role for approval record")
	}
	if input.Source == nil {
		return nil, trustError("no independently provisioned qualification record")
	}

	// Trusted extent from the same open snapshot.
	extent := input.Source.Size()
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
	bounded := newBoundedReaderAt(input.Source, extent, limit)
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
	if input.Source.Size() != extent {
		return nil, trustError("approval record source size changed during read")
	}

	// Pin the ENTIRE input bytes with the independent expected digest.
	inputDigest := derSHA256(rawBytes)
	if inputDigest != input.ExpectedDigest {
		return nil, trustError("approval record digest does not match independent expected digest")
	}

	// Determine candidates: envelope or single record. No fallback.
	// strictParseObject inside extractCandidates enforces exact keys,
	// no duplicates, and null checks at all levels.
	candidates, err := extractCandidates(rawBytes)
	if err != nil {
		return nil, err
	}

	// Validate ALL candidates structurally first. Any malformed entry
	// rejects the entire document — no skipping bad candidates.
	decodedCandidates, err := decodeAllCandidates(candidates)
	if err != nil {
		return nil, trustError(fmt.Sprintf("malformed candidate in approval document: %v", err))
	}

	// Context-based candidate selection: count contextual matches.
	ctx := approvalContext{
		policy: p, observed: observed, verifierIdentity: verifierIdentity,
		expectedRole: input.ExpectedRole, selectedTargets: selectedTargets,
	}
	matched, err := selectByContext(decodedCandidates, ctx)
	if err != nil {
		return nil, err
	}

	targetMappings, err := convertTargetMappings(matched.TargetMappings)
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

// unionAllowedKeys is the union of envelope and record top-level keys,
// used for initial classification without fallback.
var unionAllowedKeys = func() []string {
	seen := make(map[string]bool)
	var keys []string
	for _, k := range envelopeAllowedKeys {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for _, k := range recordAllowedKeys {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	return keys
}()

// extractCandidates returns the candidate record bytes from rawBytes.
// Classifies by exact "candidates" key presence after a single root parse.
// No fallback between paths: malformed envelope is an error, not single-record.
func extractCandidates(rawBytes []byte) ([][]byte, error) {
	// Parse root object once with the union key set to determine shape.
	rootFields, err := strictParseObject(rawBytes, unionAllowedKeys, nil)
	if err != nil {
		return nil, trustError(fmt.Sprintf("approval document: %v", err))
	}

	if rootFields["candidates"] != nil {
		// Envelope path: re-validate with ONLY envelope keys.
		if _, err := strictParseObject(rawBytes, envelopeAllowedKeys, nil); err != nil {
			return nil, trustError(fmt.Sprintf("envelope has record fields: %v", err))
		}

		// Version as plain int (not json.Number — rejects quoted strings).
		var version int
		if v, ok := rootFields["version"]; !ok || string(v) == "null" {
			return nil, trustError("envelope has no version")
		} else if err := json.Unmarshal(v, &version); err != nil {
			return nil, trustError(fmt.Sprintf("envelope version: %v", err))
		}
		if version != 1 {
			return nil, trustError("unsupported envelope version")
		}

		var candidates []json.RawMessage
		if err := json.Unmarshal(rootFields["candidates"], &candidates); err != nil {
			return nil, trustError(fmt.Sprintf("cannot decode candidates array: %v", err))
		}
		if len(candidates) == 0 {
			return nil, trustError("approval envelope has no candidates")
		}
		result := make([][]byte, len(candidates))
		for i, c := range candidates {
			if err := strictValidateRecordNested([]byte(c)); err != nil {
				return nil, trustError(fmt.Sprintf("candidate %d: %v", i, err))
			}
			result[i] = []byte(c)
		}
		return result, nil
	}

	// Single-record path: re-validate with ONLY record keys.
	if _, err := strictParseObject(rawBytes, recordAllowedKeys, requiredNonNull); err != nil {
		return nil, trustError(fmt.Sprintf("approval record: %v", err))
	}
	if err := strictValidateRecordNested(rawBytes); err != nil {
		return nil, trustError(fmt.Sprintf("approval record: %v", err))
	}
	return [][]byte{rawBytes}, nil
}

// decodeAllCandidates strictly decodes every candidate, validates evidence
// completeness on each, and rejects the entire document if any entry is
// malformed, unsupported, or has incomplete evidence. This runs BEFORE
// context matching so an invalid sibling cannot be skipped.
func decodeAllCandidates(candidates [][]byte) ([]approvalRecordRaw, error) {
	decoded := make([]approvalRecordRaw, len(candidates))
	for i, cdata := range candidates {
		rec, err := strictDecodeRecord(cdata)
		if err != nil {
			return nil, fmt.Errorf("candidate %d: %w", i, err)
		}
		if err := validateRecordEvidence(rec); err != nil {
			return nil, fmt.Errorf("candidate %d: %w", i, err)
		}
		decoded[i] = *rec
	}
	return decoded, nil
}

// validateRecordEvidence checks that a decoded record has complete, valid
// evidence. Called on EVERY candidate before context matching.
func validateRecordEvidence(rec *approvalRecordRaw) error {
	if strings.TrimSpace(rec.Profile) == "" {
		return fmt.Errorf("blank profile")
	}
	if strings.TrimSpace(rec.FmpRole) == "" {
		return fmt.Errorf("blank FMP role")
	}
	if strings.TrimSpace(rec.InstalledBuild) == "" {
		return fmt.Errorf("blank installed build")
	}
	if strings.TrimSpace(rec.VerifierIdentity) == "" {
		return fmt.Errorf("blank verifier identity")
	}
	if strings.TrimSpace(rec.Carrier) == "" {
		return fmt.Errorf("blank carrier")
	}
	if strings.TrimSpace(rec.SKU) == "" {
		return fmt.Errorf("blank SKU")
	}
	if len(rec.BoardCompatible) == 0 {
		return fmt.Errorf("no board compatible entries")
	}
	for i, bc := range rec.BoardCompatible {
		if strings.TrimSpace(bc) == "" {
			return fmt.Errorf("blank board compatible entry %d", i)
		}
	}
	// Anchor fingerprints: nonempty, valid SHA-256, no duplicates.
	if len(rec.AnchorFingerprints) == 0 {
		return fmt.Errorf("no anchor fingerprints")
	}
	seenAnchors := make(map[string]bool, len(rec.AnchorFingerprints))
	for _, fp := range rec.AnchorFingerprints {
		if !isHexSHA256(fp) {
			return fmt.Errorf("invalid anchor fingerprint %q", fp)
		}
		if seenAnchors[fp] {
			return fmt.Errorf("duplicate anchor fingerprint %q", fp)
		}
		seenAnchors[fp] = true
	}
	// Target mappings: nonempty, valid, no duplicate identities.
	if len(rec.TargetMappings) == 0 {
		return fmt.Errorf("no target mappings")
	}
	type tkey struct {
		guid    string
		index   uint8
		hasInst bool
		inst    uint64
	}
	seenTargets := make(map[tkey]bool, len(rec.TargetMappings))
	for i, tm := range rec.TargetMappings {
		if strings.TrimSpace(tm.TargetGUID) == "" {
			return fmt.Errorf("target %d: blank GUID", i)
		}
		if tm.UpdateImageIndex == nil {
			return fmt.Errorf("target %d: missing image index", i)
		}
		if tm.RawVersion == nil {
			return fmt.Errorf("target %d: missing raw version", i)
		}
		if strings.TrimSpace(tm.BSPVersion) == "" {
			return fmt.Errorf("target %d: blank BSP version", i)
		}
		k := tkey{guid: tm.TargetGUID, index: *tm.UpdateImageIndex}
		if tm.UpdateHardwareInstance != nil {
			k.hasInst = true
			k.inst = *tm.UpdateHardwareInstance
		}
		if seenTargets[k] {
			return fmt.Errorf("target %d: duplicate identity GUID %q index %d", i, tm.TargetGUID, *tm.UpdateImageIndex)
		}
		seenTargets[k] = true
	}
	// Overlay locators: optional but if present, nonblank and no duplicates.
	if len(rec.OverlayLocators) > 0 {
		seenOverlays := make(map[string]bool, len(rec.OverlayLocators))
		for i, ol := range rec.OverlayLocators {
			if strings.TrimSpace(ol.Component) == "" {
				return fmt.Errorf("overlay %d: blank component", i)
			}
			if strings.TrimSpace(ol.Format) == "" {
				return fmt.Errorf("overlay %d: blank format", i)
			}
			if seenOverlays[ol.Component] {
				return fmt.Errorf("overlay %d: duplicate component %q", i, ol.Component)
			}
			seenOverlays[ol.Component] = true
		}
	}
	return nil
}

type approvalContext struct {
	policy           *TrustPolicy
	observed         InstalledIdentityObservation
	verifierIdentity string
	expectedRole     string
	selectedTargets  []SelectedTarget
}

// selectByContext counts contextual matches among structurally valid decoded
// candidates. Requires exactly one match. Two different-bytes candidates
// with same context are ambiguous. Two identical candidates are also denied.
func selectByContext(decoded []approvalRecordRaw, ctx approvalContext) (*approvalRecordRaw, error) {
	var matches []int
	for i := range decoded {
		if matchesContext(&decoded[i], ctx) {
			matches = append(matches, i)
		}
	}

	switch len(matches) {
	case 0:
		return nil, trustError("no candidate matches the expected context")
	case 1:
		return &decoded[matches[0]], nil
	default:
		return nil, trustError(fmt.Sprintf(
			"%d candidates match the expected context; exactly one required", len(matches)))
	}
}

// matchesContext checks if a decoded record matches all context fields.
// All required fields must be nonblank.
func matchesContext(rec *approvalRecordRaw, ctx approvalContext) bool {
	if rec.Profile != ctx.policy.Profile || rec.Profile == "" {
		return false
	}
	if rec.FmpRole != ctx.expectedRole || rec.FmpRole == "" {
		return false
	}
	if rec.InstalledBuild != ctx.observed.Build || rec.InstalledBuild == "" {
		return false
	}
	if len(rec.BoardCompatible) == 0 || !slices.Equal(rec.BoardCompatible, ctx.observed.BoardCompatible) {
		return false
	}
	if rec.Carrier == "" || rec.Carrier != ctx.observed.Carrier {
		return false
	}
	if rec.SKU == "" || rec.SKU != ctx.observed.SKU {
		return false
	}
	if ctx.observed.Carrier == "" || ctx.observed.SKU == "" {
		return false
	}
	if rec.VerifierIdentity == "" || rec.VerifierIdentity != ctx.verifierIdentity {
		return false
	}
	// Anchor fingerprint match.
	policyFPs := sortedAnchorFingerprints(ctx.policy.FmpAnchors)
	bindingFPs := make([]string, len(rec.AnchorFingerprints))
	copy(bindingFPs, rec.AnchorFingerprints)
	sort.Strings(bindingFPs)
	if !slices.Equal(policyFPs, bindingFPs) {
		return false
	}
	// Target set equality.
	tm, err := convertTargetMappings(rec.TargetMappings)
	if err != nil {
		return false
	}
	if validateTargetSetEquality(tm, ctx.selectedTargets, ctx.policy.ResourceGUIDs) != nil {
		return false
	}
	return true
}

// strictDecodeRecord decodes a candidate record that has already passed
// strictValidateRecordNested (exact keys, no duplicates, null checks). Uses
// presence-aware pointer fields and checks version.
func strictDecodeRecord(data []byte) (*approvalRecordRaw, error) {
	var rec approvalRecordRaw
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("cannot decode: %w", err)
	}
	if rec.Version == nil || *rec.Version != approvalRecordVersion {
		return nil, fmt.Errorf("unsupported version")
	}
	return &rec, nil
}

// convertTargetMappings validates presence-aware raw mappings and converts
// to the typed form. Rejects omitted required numeric fields.
func convertTargetMappings(raw []targetMappingRaw) ([]QualifiedTargetMapping, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("no target mappings")
	}
	result := make([]QualifiedTargetMapping, len(raw))
	for i, r := range raw {
		if r.TargetGUID == "" {
			return nil, fmt.Errorf("target %d has empty GUID", i)
		}
		if r.UpdateImageIndex == nil {
			return nil, fmt.Errorf("target %d GUID %q has no image index", i, r.TargetGUID)
		}
		if r.RawVersion == nil {
			return nil, fmt.Errorf("target %d GUID %q has no raw version", i, r.TargetGUID)
		}
		if r.BSPVersion == "" {
			return nil, fmt.Errorf("target %d GUID %q has empty BSP version", i, r.TargetGUID)
		}
		result[i] = QualifiedTargetMapping{
			TargetGUID:             r.TargetGUID,
			UpdateImageIndex:       *r.UpdateImageIndex,
			UpdateHardwareInstance: r.UpdateHardwareInstance,
			RawVersion:             *r.RawVersion,
			BSPVersion:             r.BSPVersion,
		}
	}
	return result, nil
}

// Allowed key sets derived from struct tags for strict field validation.
var (
	envelopeAllowedKeys = []string{"version", "candidates"}
	recordAllowedKeys   = []string{"version", "profile", "fmpRole", "installedBuild",
		"boardCompatible", "carrier", "sku", "anchorFingerprints", "verifierIdentity",
		"targetMappings", "overlayLocators"}
	targetMappingAllowedKeys = []string{"targetGUID", "updateImageIndex",
		"updateHardwareInstance", "rawVersion", "bspVersion"}
	overlayLocatorAllowedKeys = []string{"component", "format"}
	policyAllowedKeys         = []string{"id", "revision", "profile", "installedBuilds",
		"resourceGUIDs", "fmpAnchors", "deniedCerts", "verifierMode"}
)

// requiredNonNull lists fields that must not be JSON null in a record.
var requiredNonNull = map[string]bool{
	"version": true, "profile": true, "fmpRole": true, "installedBuild": true,
	"boardCompatible": true, "carrier": true, "sku": true,
	"anchorFingerprints": true, "verifierIdentity": true, "targetMappings": true,
}

// targetRequiredNonNull lists fields that must not be null in a target mapping.
var targetRequiredNonNull = map[string]bool{
	"targetGUID": true, "updateImageIndex": true, "rawVersion": true, "bspVersion": true,
}

// strictParseObject parses a JSON object from data, enforcing exactly the
// allowed keys (no unknown, no duplicates) and rejecting null for required
// fields. Returns the field values as raw JSON.
func strictParseObject(data []byte, allowedKeys []string, reqNonNull map[string]bool) (map[string]json.RawMessage, error) {
	allowed := make(map[string]bool, len(allowedKeys))
	for _, k := range allowedKeys {
		allowed[k] = true
	}

	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()

	// Expect opening '{'
	t, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("expected object start: %w", err)
	}
	if delim, ok := t.(json.Delim); !ok || delim != '{' {
		return nil, fmt.Errorf("expected '{', got %v", t)
	}

	seen := make(map[string]bool, len(allowedKeys))
	fields := make(map[string]json.RawMessage, len(allowedKeys))

	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("reading key: %w", err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, fmt.Errorf("non-string key")
		}
		if !allowed[key] {
			return nil, fmt.Errorf("unknown field %q", key)
		}
		if seen[key] {
			return nil, fmt.Errorf("duplicate field %q", key)
		}
		seen[key] = true

		// Read the value as raw JSON.
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, fmt.Errorf("reading value for %q: %w", key, err)
		}

		// Check null for required fields.
		if reqNonNull[key] && string(raw) == "null" {
			return nil, fmt.Errorf("field %q must not be null", key)
		}

		fields[key] = raw
	}

	// Expect closing '}'
	t, err = dec.Token()
	if err != nil {
		return nil, fmt.Errorf("expected object end: %w", err)
	}
	if delim, ok := t.(json.Delim); !ok || delim != '}' {
		return nil, fmt.Errorf("expected '}', got %v", t)
	}

	// Require EOF after closing brace — reject trailing data.
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("trailing data after object")
	}

	// Verify all required keys are present and non-null.
	if reqNonNull != nil {
		for key := range reqNonNull {
			if _, ok := fields[key]; !ok {
				return nil, fmt.Errorf("required field %q is missing", key)
			}
		}
	}

	return fields, nil
}

// strictValidateTargetMappings validates each target mapping object in the
// raw JSON array for exact keys and required non-null fields.
func strictValidateTargetMappings(raw json.RawMessage) error {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return fmt.Errorf("targetMappings is not an array: %w", err)
	}
	for i, item := range items {
		if _, err := strictParseObject(item, targetMappingAllowedKeys, targetRequiredNonNull); err != nil {
			return fmt.Errorf("targetMappings[%d]: %w", i, err)
		}
	}
	return nil
}

// strictValidateOverlayLocators validates each overlay locator object.
func strictValidateOverlayLocators(raw json.RawMessage) error {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return fmt.Errorf("overlayLocators is not an array: %w", err)
	}
	for i, item := range items {
		if _, err := strictParseObject(item, overlayLocatorAllowedKeys, nil); err != nil {
			return fmt.Errorf("overlayLocators[%d]: %w", i, err)
		}
	}
	return nil
}

// strictValidateRecordNested runs strict field validation on a single candidate
// record's raw bytes: exact keys, no duplicates, null checks for required
// fields, and recursive validation of nested target/overlay arrays.
func strictValidateRecordNested(data []byte) error {
	fields, err := strictParseObject(data, recordAllowedKeys, requiredNonNull)
	if err != nil {
		return err
	}
	if tm, ok := fields["targetMappings"]; ok {
		if err := strictValidateTargetMappings(tm); err != nil {
			return err
		}
	}
	if ol, ok := fields["overlayLocators"]; ok {
		if err := strictValidateOverlayLocators(ol); err != nil {
			return err
		}
	}
	return nil
}

// validateTargetSetEquality requires exact bijection between approved target
// mappings and selected targets by GUID + image index + hardware instance.
func validateTargetSetEquality(mappings []QualifiedTargetMapping, selected []SelectedTarget, policyGUIDs []string) error {
	type targetKey struct {
		guid     string
		index    uint8
		hasInst  bool
		instance uint64
	}
	makeKey := func(guid string, index uint8, inst *uint64) targetKey {
		k := targetKey{guid: guid, index: index}
		if inst != nil {
			k.hasInst = true
			k.instance = *inst
		}
		return k
	}

	approved := make(map[targetKey]bool, len(mappings))
	for _, tm := range mappings {
		if !slices.Contains(policyGUIDs, tm.TargetGUID) {
			return trustError(fmt.Sprintf("approval target GUID %q not in policy expected GUIDs", tm.TargetGUID))
		}
		if tm.BSPVersion == "" {
			return trustError(fmt.Sprintf("approval target GUID %q has empty BSP version", tm.TargetGUID))
		}
		k := makeKey(tm.TargetGUID, tm.UpdateImageIndex, tm.UpdateHardwareInstance)
		if approved[k] {
			return trustError(fmt.Sprintf("duplicate target in approval: GUID %q index %d", tm.TargetGUID, tm.UpdateImageIndex))
		}
		approved[k] = true
	}

	selectedSet := make(map[targetKey]bool, len(selected))
	for _, sel := range selected {
		k := makeKey(sel.TargetGUID, sel.UpdateImageIndex, sel.UpdateHardwareInstance)
		selectedSet[k] = true
	}

	if len(approved) != len(selectedSet) {
		return trustError(fmt.Sprintf("approval has %d targets but %d selected", len(approved), len(selectedSet)))
	}
	for k := range selectedSet {
		if !approved[k] {
			return trustError(fmt.Sprintf("selected target GUID %q index %d not approved",
				k.guid, k.index))
		}
	}
	return nil
}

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
func loadAnchors(anchors []trustAnchorJSON, profileDir string, rw fileio.ReadWriter) ([]TrustAnchor, error) {
	result := make([]TrustAnchor, 0, len(anchors))
	for _, a := range anchors {
		if a.Path == "" {
			return nil, trustError("trust policy contains an anchor with empty path")
		}

		fileData, err := rw.ReadFileInRoot(profileDir, a.Path, trustMaxFileSize)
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

func isHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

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
