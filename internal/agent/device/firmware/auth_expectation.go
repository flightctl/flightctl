package firmware

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

// authExpectationVersion is the only accepted version for a durable
// authentication expectation record.
const authExpectationVersion = 1

// AuthExpectation is the durable versioned bounded expected set for
// authentication, derived from accepted rev2 selection/acquisition and
// independently approved qualified inputs. It is stored in the
// phaseRecord and retained across accepted rev3 replacement and restart.
// Its content is immutable after creation; it is never derived from rev3
// itself, fresh render, config or mutable trust.
type AuthExpectation struct {
	Version         int                           `json:"version"`
	Format          string                        `json:"format"`
	Rev2Digest      string                        `json:"rev2Digest"`
	SelectionDigest string                        `json:"selectionDigest"`
	AttemptBinding  string                        `json:"attemptBinding"`
	CallID          string                        `json:"callId"`
	AuthInputDigest string                        `json:"authInputDigest"`
	ExpectedDigests map[string]ExpectedPayloadSet `json:"expectedDigests"`
	// AdmittedPlatform is set at dispatch from the independently observed
	// and qualified manifest inputs, NOT from rev3 output. Nil on legacy
	// records; nil cannot authorize revalidation.
	AdmittedPlatform *admittedPlatform `json:"admittedPlatform,omitempty"`
	// ExpectedOverlays carries the independently approved overlay bindings
	// from the qualified manifest. Nil when no overlays are selected.
	// Each entry is keyed by overlay name and carries the full approved
	// identity: component, containing capsule, target, path, revision, digest.
	ExpectedOverlays []ExpectedOverlayBinding `json:"expectedOverlays,omitempty"`
}

// ExpectedOverlayBinding is the durable expected overlay identity from the
// independently qualified manifest. Uses the same semantics as
// policy.AuthorizedOverlayBinding but is serialized as part of the expectation.
type ExpectedOverlayBinding struct {
	Name                   string  `json:"name"`
	Component              string  `json:"component"`
	CapsuleDigest          string  `json:"capsuleDigest"`
	TargetGUID             string  `json:"targetGuid"`
	UpdateImageIndex       uint8   `json:"updateImageIndex"`
	UpdateHardwareInstance *uint64 `json:"updateHardwareInstance,omitempty"`
	PayloadRevision        uint32  `json:"payloadRevision"`
	MemberPath             string  `json:"memberPath"`
	Format                 string  `json:"format"`
	ExpectedDigest         string  `json:"expectedDigest"`
}

// admittedPlatform carries the independently observed platform evidence
// retained at dispatch time. All fields come from the auth input manifest
// which is derived from qualification and observation, not from the rev3
// receipt output.
type admittedPlatform struct {
	InstalledBuild      string   `json:"installedBuild"`
	BoardEvidence       string   `json:"boardEvidence"`
	BoardCompatible     []string `json:"boardCompatible"`
	Carrier             string   `json:"carrier"`
	SKU                 string   `json:"sku"`
	VerifierIdentity    string   `json:"verifierIdentity"`
	Mode                string   `json:"mode"`
	QualificationDigest string   `json:"qualificationDigest"`
	TrustFingerprint    string   `json:"trustFingerprint"`
}

// ExpectedPayloadSet contains the complete qualified expected per-digest
// payload identities, keyed by canonical full-file SHA-256 of each
// required selected capsule.
type ExpectedPayloadSet struct {
	Payloads []ExpectedPayload `json:"payloadResults"`
}

// ExpectedPayload is a single qualified expected payload identity
// including logical component, target GUID, image index, optional
// hardware instance and selected BSP version.
type ExpectedPayload struct {
	Component              string  `json:"component"`
	TargetGUID             string  `json:"targetGuid"`
	UpdateImageIndex       uint8   `json:"updateImageIndex"`
	UpdateHardwareInstance *uint64 `json:"updateHardwareInstance,omitempty"`
	BSPVersion             string  `json:"bspVersion"`
}

// ValidateAuthExpectation checks that an AuthExpectation is structurally
// valid with all required fields present and consistent.
func ValidateAuthExpectation(exp *AuthExpectation) error {
	if exp == nil {
		return errors.New("auth expectation is nil")
	}
	if exp.Version != authExpectationVersion {
		return fmt.Errorf("unsupported auth expectation version %d", exp.Version)
	}
	if exp.Format == "" {
		return errors.New("auth expectation has no format")
	}
	if exp.Rev2Digest == "" {
		return errors.New("auth expectation has no rev2 digest")
	}
	if exp.SelectionDigest == "" {
		return errors.New("auth expectation has no selection digest")
	}
	if exp.AttemptBinding == "" {
		return errors.New("auth expectation has no attempt binding")
	}
	if exp.CallID == "" {
		return errors.New("auth expectation has no call ID")
	}
	if exp.AuthInputDigest == "" {
		return errors.New("auth expectation has no auth input digest")
	}
	if len(exp.ExpectedDigests) == 0 {
		return errors.New("auth expectation has no expected digests")
	}
	for digest, ps := range exp.ExpectedDigests {
		if digest == "" {
			return errors.New("auth expectation has empty digest key")
		}
		if len(ps.Payloads) == 0 {
			return fmt.Errorf("auth expectation digest %s has no payloads", digest)
		}
		type payloadIdentity struct {
			component string
			guid      string
			index     uint8
			hasInst   bool
			inst      uint64
		}
		seen := make(map[payloadIdentity]bool, len(ps.Payloads))
		for i, p := range ps.Payloads {
			if p.Component == "" {
				return fmt.Errorf("auth expectation digest %s payload %d has no component", digest, i)
			}
			if p.TargetGUID == "" {
				return fmt.Errorf("auth expectation digest %s payload %d has no target GUID", digest, i)
			}
			if p.BSPVersion == "" {
				return fmt.Errorf("auth expectation digest %s payload %d has no BSP version", digest, i)
			}
			key := payloadIdentity{component: p.Component, guid: p.TargetGUID, index: p.UpdateImageIndex}
			if p.UpdateHardwareInstance != nil {
				key.hasInst = true
				key.inst = *p.UpdateHardwareInstance
			}
			if seen[key] {
				return fmt.Errorf("auth expectation digest %s has duplicate payload identity %d", digest, i)
			}
			seen[key] = true
		}
	}
	seenOverlays := make(map[string]bool, len(exp.ExpectedOverlays))
	for i, o := range exp.ExpectedOverlays {
		if o.Name == "" || o.Component == "" || o.CapsuleDigest == "" ||
			o.TargetGUID == "" || o.MemberPath == "" || o.Format == "" || o.ExpectedDigest == "" {
			return fmt.Errorf("auth expectation overlay %d has an incomplete binding", i)
		}
		if seenOverlays[o.Name] {
			return fmt.Errorf("auth expectation has duplicate overlay %q", o.Name)
		}
		seenOverlays[o.Name] = true
		if _, ok := exp.ExpectedDigests[o.CapsuleDigest]; !ok {
			return fmt.Errorf("auth expectation overlay %q references unselected capsule %s", o.Name, o.CapsuleDigest)
		}
	}
	return nil
}

// MarshalAuthExpectation returns the JSON-encoded auth expectation and
// its SHA-256 digest. The encoding is deterministic for the same input.
func MarshalAuthExpectation(exp *AuthExpectation) ([]byte, string, error) {
	if err := ValidateAuthExpectation(exp); err != nil {
		return nil, "", err
	}
	data, err := json.Marshal(exp)
	if err != nil {
		return nil, "", fmt.Errorf("marshal auth expectation: %w", err)
	}
	return data, hashBytes(data), nil
}

// hashBytes returns the hex-encoded SHA-256 of data.
func hashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// AuthReceipt is the rev3 capsulesByDigest receipt from an authentication
// checkpoint. It carries the exact selected capsule digest set and each
// complete payload identity.
// AuthReceipt is the rev3 checkpoint receipt carrying the full authentication
// evidence bound to the attempt, selection, trust and platform context.
type AuthReceipt struct {
	AttemptID               string                       `json:"attemptId"`
	SelectionDigest         string                       `json:"selectionDigest"`
	TrustContentFingerprint string                       `json:"trustContentFingerprint"`
	PolicyRevision          int64                        `json:"policyRevision"`
	PolicyID                string                       `json:"policyId"`
	Mode                    string                       `json:"mode"`
	InstalledBuild          string                       `json:"installedBuild"`
	BoardEvidence           string                       `json:"boardEvidence"`
	QualificationDigest     string                       `json:"qualificationDigest"`
	UpdaterBuildDigest      string                       `json:"updaterBuildDigest"`
	VerifierIdentity        string                       `json:"verifierIdentity"`
	CapsulesByDigest        map[string]ReceiptPayloadSet `json:"capsulesByDigest"`
	AnchorFingerprints      []string                     `json:"anchorFingerprints,omitempty"`
	SignerFingerprints      []string                     `json:"signerFingerprints,omitempty"`
	DeniedFingerprints      []string                     `json:"deniedFingerprints,omitempty"`
	OverlayEvidence         []ReceiptOverlayEvidence     `json:"overlayEvidence,omitempty"`
}

// ReceiptOverlayEvidence carries the observed verification result for one
// overlay member as recorded in the accepted rev3 receipt. All values come
// from the actual signed extraction, not from the approval or expectation.
type ReceiptOverlayEvidence struct {
	Name                   string  `json:"name"`
	Component              string  `json:"component"`
	CapsuleDigest          string  `json:"capsuleDigest"`
	MemberPath             string  `json:"memberPath"`
	SignedRevision         uint32  `json:"signedRevision"`
	MemberDigest           string  `json:"memberDigest"`
	TargetGUID             string  `json:"targetGuid"`
	ImageIndex             uint8   `json:"imageIndex"`
	UpdateHardwareInstance *uint64 `json:"updateHardwareInstance,omitempty"`
}

// ReceiptPayloadSet carries the per-capsule payload results.
type ReceiptPayloadSet struct {
	Payloads []ReceiptPayload `json:"payloadResults"`
}

// ReceiptPayload is a single payload verification result in a receipt.
type ReceiptPayload struct {
	FileOrdinal            int      `json:"fileOrdinal,omitempty"`
	Component              string   `json:"component"`
	TargetGUID             string   `json:"targetGuid"`
	UpdateImageIndex       uint8    `json:"updateImageIndex"`
	UpdateHardwareInstance *uint64  `json:"updateHardwareInstance,omitempty"`
	BSPVersion             string   `json:"bspVersion"`
	MonotonicCount         uint64   `json:"monotonicCount,omitempty"`
	AnchorFingerprint      string   `json:"anchorFingerprint,omitempty"`
	SignerFingerprints     []string `json:"signerFingerprints,omitempty"`
	ContentDigest          string   `json:"contentDigest,omitempty"`
}

// validateAuthProof is the single shared validator used by both acceptance
// and disk reload. It requires exact recorded operation/attempt identity,
// release/config/intent binding, call ID, original selection digest, admitted
// rev2 format/digest, bound auth input, and complete per-payload membership
// with evidence. Trust/qualification/platform evidence fields must be present
// (non-empty); comparison to independently held runner values is deferred to
// the production projection loader.
func validateAuthProof(
	receipt *AuthReceipt,
	expect *AuthExpectation,
	acceptedID phaseIdentity,
	binding phaseAttemptBinding,
) error {
	if expect == nil {
		return errors.New("no retained auth expectation for proof validation")
	}
	if receipt == nil {
		return errors.New("auth receipt is nil")
	}

	// 1. Accepted identity must be an auth operation.
	if !acceptedID.AuthenticatedOperation {
		return errors.New("accepted identity is not an authenticated operation")
	}

	// 2. Call ID and auth input must match retained expectation.
	if acceptedID.CallID != expect.CallID {
		return fmt.Errorf("accepted call ID %q does not match expected %q", acceptedID.CallID, expect.CallID)
	}
	if acceptedID.AuthInputDigest != expect.AuthInputDigest {
		return fmt.Errorf("accepted auth input digest does not match expected")
	}

	// 3. Receipt attempt/selection binding must match expectation.
	if receipt.AttemptID != expect.AttemptBinding {
		return fmt.Errorf("receipt attempt %q does not match expected %q", receipt.AttemptID, expect.AttemptBinding)
	}
	if receipt.SelectionDigest != expect.SelectionDigest {
		return errors.New("receipt selection digest does not match expected")
	}

	// 4. Required evidence fields must be present (non-empty).
	// Comparison to independent runner-held values is done by the projection
	// loader in a future production slice; here we require presence only.
	if receipt.TrustContentFingerprint == "" {
		return errors.New("receipt has no trust content fingerprint")
	}
	if receipt.QualificationDigest == "" {
		return errors.New("receipt has no qualification digest")
	}
	if receipt.InstalledBuild == "" {
		return errors.New("receipt has no installed build")
	}
	if receipt.VerifierIdentity == "" {
		return errors.New("receipt has no verifier identity")
	}
	if len(receipt.AnchorFingerprints) == 0 {
		return errors.New("receipt has no anchor fingerprints")
	}
	if len(receipt.SignerFingerprints) == 0 {
		return errors.New("receipt has no signer fingerprints")
	}

	// 5. Exact complete payload set comparison.
	if err := ValidateAuthReceipt(receipt, expect); err != nil {
		return err
	}

	// 6. Binding consistency: the accepted identity must share the same
	// release/config/intent binding as the persisted record. This is already
	// enforced by phaseAttemptBinding comparison in the runner; here we
	// validate the binding is non-empty as a redundant guard.
	if binding == (phaseAttemptBinding{}) {
		return errors.New("record has no attempt binding for auth proof")
	}

	// 7. When an admitted platform pin is present, compare historical receipt
	// evidence against the independently retained historical admission pin.
	// This does NOT compare to current trust/qualification — those differ
	// legitimately after renewal. Missing pin is not an error for legacy
	// records (non-revalidation flows).
	if pin := expect.AdmittedPlatform; pin != nil {
		if receipt.InstalledBuild != pin.InstalledBuild {
			return errors.New("receipt installed build does not match admitted pin")
		}
		if receipt.BoardEvidence != pin.BoardEvidence {
			return errors.New("receipt board evidence does not match admitted pin")
		}
		if receipt.VerifierIdentity != pin.VerifierIdentity {
			return errors.New("receipt verifier identity does not match admitted pin")
		}
		if receipt.Mode != pin.Mode {
			return errors.New("receipt verifier mode does not match admitted pin")
		}
		if receipt.QualificationDigest != pin.QualificationDigest {
			return errors.New("receipt qualification digest does not match admitted pin")
		}
		if receipt.TrustContentFingerprint != pin.TrustFingerprint {
			return errors.New("receipt trust fingerprint does not match admitted pin")
		}
	}

	// 8. Validate overlay evidence against expected overlay bindings.
	if err := validateOverlayEvidence(receipt.OverlayEvidence, expect.ExpectedOverlays); err != nil {
		return err
	}

	return nil
}

// validateOverlayEvidence checks that receipt overlay evidence matches expected
// overlay bindings exactly: same count, same names, correct identity.
// No-overlay (both nil/empty) passes. Legacy records with no expected overlays
// reject unexpected evidence.
func validateOverlayEvidence(evidence []ReceiptOverlayEvidence, expected []ExpectedOverlayBinding) error {
	if len(expected) == 0 && len(evidence) == 0 {
		return nil
	}
	if len(expected) == 0 && len(evidence) > 0 {
		return errors.New("unexpected overlay evidence in receipt without expected overlays")
	}
	if len(evidence) != len(expected) {
		return fmt.Errorf("overlay evidence count %d does not match expected %d", len(evidence), len(expected))
	}
	// Build lookup by name.
	expectedByName := make(map[string]ExpectedOverlayBinding, len(expected))
	for _, e := range expected {
		if _, dup := expectedByName[e.Name]; dup {
			return fmt.Errorf("duplicate expected overlay %q", e.Name)
		}
		expectedByName[e.Name] = e
	}
	seen := make(map[string]bool, len(evidence))
	for _, ev := range evidence {
		if seen[ev.Name] {
			return fmt.Errorf("duplicate overlay evidence %q", ev.Name)
		}
		seen[ev.Name] = true
		exp, ok := expectedByName[ev.Name]
		if !ok {
			return fmt.Errorf("unexpected overlay evidence %q", ev.Name)
		}
		if ev.CapsuleDigest != exp.CapsuleDigest {
			return fmt.Errorf("overlay %q capsule digest mismatch", ev.Name)
		}
		if ev.MemberPath != exp.MemberPath {
			return fmt.Errorf("overlay %q member path mismatch", ev.Name)
		}
		if ev.SignedRevision != exp.PayloadRevision {
			return fmt.Errorf("overlay %q signed revision mismatch", ev.Name)
		}
		if ev.TargetGUID != exp.TargetGUID || ev.ImageIndex != exp.UpdateImageIndex {
			return fmt.Errorf("overlay %q target mismatch", ev.Name)
		}
		// Compare nil-vs-explicit-zero hardware instance.
		if (ev.UpdateHardwareInstance == nil) != (exp.UpdateHardwareInstance == nil) {
			return fmt.Errorf("overlay %q hardware instance nil-vs-zero mismatch", ev.Name)
		}
		if ev.UpdateHardwareInstance != nil && exp.UpdateHardwareInstance != nil &&
			*ev.UpdateHardwareInstance != *exp.UpdateHardwareInstance {
			return fmt.Errorf("overlay %q hardware instance value mismatch", ev.Name)
		}
		if ev.Component != exp.Component {
			return fmt.Errorf("overlay %q component mismatch", ev.Name)
		}
		// Evidence digest must match independently approved digest.
		if ev.MemberDigest != exp.ExpectedDigest {
			return fmt.Errorf("overlay %q member digest does not match approved", ev.Name)
		}
	}
	return nil
}

// ValidateAuthReceipt checks that receipt matches the expected set exactly:
// same digest keys, same payload tuples per digest, no duplicates or missing.
func ValidateAuthReceipt(receipt *AuthReceipt, exp *AuthExpectation) error {
	if exp == nil {
		return errors.New("no retained auth expectation")
	}
	if receipt == nil || len(receipt.CapsulesByDigest) == 0 {
		return errors.New("auth receipt is nil or empty")
	}
	if len(receipt.CapsulesByDigest) != len(exp.ExpectedDigests) {
		return fmt.Errorf("receipt has %d capsule digests, expected %d",
			len(receipt.CapsulesByDigest), len(exp.ExpectedDigests))
	}
	for digest, expectedSet := range exp.ExpectedDigests {
		receiptSet, ok := receipt.CapsulesByDigest[digest]
		if !ok {
			return fmt.Errorf("receipt missing expected capsule digest %s", digest)
		}
		expectedReceipt := expectedToReceipt(expectedSet.Payloads)
		if err := matchPayloadSets(expectedReceipt, receiptSet.Payloads); err != nil {
			return fmt.Errorf("capsule %s: %w", digest, err)
		}
	}
	// Check no extra digests in receipt.
	for digest := range receipt.CapsulesByDigest {
		if _, ok := exp.ExpectedDigests[digest]; !ok {
			return fmt.Errorf("receipt has unexpected capsule digest %s", digest)
		}
	}
	return nil
}

func expectedToReceipt(expected []ExpectedPayload) []ReceiptPayload {
	out := make([]ReceiptPayload, len(expected))
	for i, e := range expected {
		out[i] = ReceiptPayload{
			Component: e.Component, TargetGUID: e.TargetGUID,
			UpdateImageIndex: e.UpdateImageIndex, UpdateHardwareInstance: e.UpdateHardwareInstance,
			BSPVersion: e.BSPVersion,
		}
	}
	return out
}

// matchPayloadSets checks that actual payloads match expected exactly by
// component/GUID/index/instance/BSP, treating nil and explicit-zero instance
// as distinct.
func matchPayloadSets(expected, actual []ReceiptPayload) error {
	if len(actual) != len(expected) {
		return fmt.Errorf("has %d payloads, expected %d", len(actual), len(expected))
	}
	type payloadKey struct {
		component string
		guid      string
		index     uint8
		hasInst   bool
		inst      uint64
		bsp       string
	}
	makeKey := func(p ReceiptPayload) payloadKey {
		k := payloadKey{component: p.Component, guid: p.TargetGUID, index: p.UpdateImageIndex, bsp: p.BSPVersion}
		if p.UpdateHardwareInstance != nil {
			k.hasInst = true
			k.inst = *p.UpdateHardwareInstance
		}
		return k
	}
	expectedCounts := make(map[payloadKey]int, len(expected))
	for _, e := range expected {
		k := makeKey(ReceiptPayload{
			Component: e.Component, TargetGUID: e.TargetGUID,
			UpdateImageIndex: e.UpdateImageIndex, UpdateHardwareInstance: e.UpdateHardwareInstance,
			BSPVersion: e.BSPVersion,
		})
		expectedCounts[k]++
	}
	for _, a := range actual {
		if a.Component == "" || a.TargetGUID == "" || a.BSPVersion == "" {
			return errors.New("receipt payload has missing required fields")
		}
		k := makeKey(a)
		if expectedCounts[k] == 0 {
			return fmt.Errorf("receipt payload %s/%s is not an unmatched expected payload", a.Component, a.TargetGUID)
		}
		expectedCounts[k]--
	}
	return nil
}

// ExpectedAuthContext is the owner-created read-only retained pin for
// revalidation. All fields are private; only the phase record owner can
// construct it via buildExpectedAuthContext. Callers read snapshots through
// accessor methods. A zero value fails closed.
type ExpectedAuthContext struct {
	attemptID        string
	selectionDigest  string
	rev2Digest       string
	callID           string
	authInputDigest  string
	checkpointDigest string
	installedBuild   string
	boardEvidence    string
	boardCompatible  []string
	carrier          string
	sku              string
	verifierIdentity string
	expectation      *AuthExpectation
	receipt          *AuthReceipt
}

// AttemptID returns the original accepted attempt identifier.
func (c *ExpectedAuthContext) AttemptID() string { return c.attemptID }

// SelectionDigest returns the SHA-256 of the original accepted selection.
func (c *ExpectedAuthContext) SelectionDigest() string { return c.selectionDigest }

// Rev2Digest returns the SHA-256 of the accepted rev2 checkpoint.
func (c *ExpectedAuthContext) Rev2Digest() string { return c.rev2Digest }

// CallID identifies the original accepted call.
func (c *ExpectedAuthContext) CallID() string { return c.callID }

// AuthInputDigest returns the SHA-256 of the original auth input manifest.
func (c *ExpectedAuthContext) AuthInputDigest() string { return c.authInputDigest }

// CheckpointDigest returns the SHA-256 of the accepted rev3 checkpoint bytes.
func (c *ExpectedAuthContext) CheckpointDigest() string { return c.checkpointDigest }

// InstalledBuild returns the installed UEFI build at acceptance time.
func (c *ExpectedAuthContext) InstalledBuild() string { return c.installedBuild }

// BoardEvidence returns the full board identity at acceptance time.
func (c *ExpectedAuthContext) BoardEvidence() string { return c.boardEvidence }

// BoardCompatible returns a copy of the full board compatible list at acceptance.
func (c *ExpectedAuthContext) BoardCompatible() []string {
	return append([]string{}, c.boardCompatible...)
}

// Carrier returns the carrier at acceptance time.
func (c *ExpectedAuthContext) Carrier() string { return c.carrier }

// SKU returns the SKU at acceptance time.
func (c *ExpectedAuthContext) SKU() string { return c.sku }

// VerifierIdentity returns the qualified verifier identity at acceptance time.
func (c *ExpectedAuthContext) VerifierIdentity() string { return c.verifierIdentity }

// CapsuleDigests returns a copy of the expected capsule digest keys.
func (c *ExpectedAuthContext) CapsuleDigests() []string {
	if c.expectation == nil {
		return nil
	}
	keys := make([]string, 0, len(c.expectation.ExpectedDigests))
	for k := range c.expectation.ExpectedDigests {
		keys = append(keys, k)
	}
	return keys
}

// ExpectedPayloads returns a deep copy of the expected payload set for a digest.
func (c *ExpectedAuthContext) ExpectedPayloads(digest string) (ExpectedPayloadSet, bool) {
	if c.expectation == nil {
		return ExpectedPayloadSet{}, false
	}
	set, ok := c.expectation.ExpectedDigests[digest]
	if !ok {
		return ExpectedPayloadSet{}, false
	}
	payloads := make([]ExpectedPayload, len(set.Payloads))
	copy(payloads, set.Payloads)
	return ExpectedPayloadSet{Payloads: payloads}, true
}

// ReceiptPayloads returns a deep copy of the receipt payload set for a digest.
func (c *ExpectedAuthContext) ReceiptPayloads(digest string) (ReceiptPayloadSet, bool) {
	if c.receipt == nil {
		return ReceiptPayloadSet{}, false
	}
	set, ok := c.receipt.CapsulesByDigest[digest]
	if !ok {
		return ReceiptPayloadSet{}, false
	}
	payloads := make([]ReceiptPayload, len(set.Payloads))
	copy(payloads, set.Payloads)
	return ReceiptPayloadSet{Payloads: payloads}, true
}

// OverlayEvidence returns the recorded overlay evidence for the given name.
func (c *ExpectedAuthContext) OverlayEvidence(name string) (ReceiptOverlayEvidence, bool) {
	if c.receipt == nil {
		return ReceiptOverlayEvidence{}, false
	}
	for _, ev := range c.receipt.OverlayEvidence {
		if ev.Name == name {
			return ev, true
		}
	}
	return ReceiptOverlayEvidence{}, false
}

// ExpectedOverlays returns a copy of the expected overlay bindings.
func (c *ExpectedAuthContext) ExpectedOverlays() []ExpectedOverlayBinding {
	if c.expectation == nil {
		return nil
	}
	result := make([]ExpectedOverlayBinding, len(c.expectation.ExpectedOverlays))
	for i, o := range c.expectation.ExpectedOverlays {
		result[i] = o
		result[i].UpdateHardwareInstance = copyHwU64(o.UpdateHardwareInstance)
	}
	return result
}

func copyHwU64(hw *uint64) *uint64 {
	if hw == nil {
		return nil
	}
	v := *hw
	return &v
}

// validate checks that the context is structurally valid and self-consistent.
func (c *ExpectedAuthContext) validate() error {
	if c == nil {
		return errors.New("nil expected auth context")
	}
	if c.attemptID == "" || c.selectionDigest == "" || c.rev2Digest == "" {
		return errors.New("incomplete expected auth context binding")
	}
	if c.callID == "" || c.authInputDigest == "" || c.checkpointDigest == "" {
		return errors.New("incomplete expected auth context identity")
	}
	if c.installedBuild == "" || c.boardEvidence == "" || c.verifierIdentity == "" {
		return errors.New("incomplete expected auth context platform")
	}
	if c.expectation == nil || c.receipt == nil {
		return errors.New("missing expectation or receipt in auth context")
	}
	if err := ValidateAuthExpectation(c.expectation); err != nil {
		return fmt.Errorf("expected auth context expectation: %w", err)
	}
	if c.receipt.AttemptID != c.attemptID {
		return errors.New("receipt attempt does not match context")
	}
	if c.receipt.SelectionDigest != c.selectionDigest {
		return errors.New("receipt selection does not match context")
	}
	if err := ValidateAuthReceipt(c.receipt, c.expectation); err != nil {
		return fmt.Errorf("expected auth context receipt/expectation: %w", err)
	}
	return nil
}
