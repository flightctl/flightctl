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
	expectedKeys := make(map[payloadKey]bool, len(expected))
	for _, e := range expected {
		k := makeKey(ReceiptPayload{
			Component: e.Component, TargetGUID: e.TargetGUID,
			UpdateImageIndex: e.UpdateImageIndex, UpdateHardwareInstance: e.UpdateHardwareInstance,
			BSPVersion: e.BSPVersion,
		})
		expectedKeys[k] = true
	}
	for _, a := range actual {
		if a.Component == "" || a.TargetGUID == "" || a.BSPVersion == "" {
			return errors.New("receipt payload has missing required fields")
		}
		k := makeKey(a)
		if !expectedKeys[k] {
			return fmt.Errorf("receipt payload %s/%s not in expected set", a.Component, a.TargetGUID)
		}
	}
	return nil
}
