package firmware

import (
	"encoding/json"

	"github.com/flightctl/flightctl/internal/agent/device/fileio"
)

// authQualificationDir is the root-owned directory for the local
// authentication qualification record. Matches the acquisition readiness
// pattern.
const authQualificationDir = "/run/flightctl"

// authQualificationFile is the local root-owned qualification record for
// firmware capsule authentication.
const authQualificationFile = "firmware-authentication.json"

// AuthQualificationInput carries the independently observed platform state
// and selected target context for loading the authentication qualification.
type AuthQualificationInput struct {
	Profile          string
	Observed         InstalledIdentityObservation
	CurrentBootID    string
	VerifierIdentity string
	ExpectedRole     string
	SelectedTargets  []SelectedTarget
	RecordLimit      int64
}

// AuthQualificationResult carries the validated approval, effective trust
// policy and the raw-byte digest of the qualification record for binding
// into the auth expectation and rev3 receipt.
type AuthQualificationResult struct {
	Approval            *ValidatedApproval
	Policy              *TrustPolicy
	QualificationDigest string // sha256:<hex> of exact admitted raw bytes
	QualificationBytes  []byte // raw admitted bytes for staging
}

const authQualificationVersion = "flightctl.io/firmware-authentication/v1"

// LoadAuthQualification binds the protected current-boot qualification to the
// separately observed platform and effective trust. It has no remote fallback.
func LoadAuthQualification(rw fileio.ReadWriter, input AuthQualificationInput) (*AuthQualificationResult, error) {
	if err := validateQualInput(input); err != nil {
		return nil, err
	}
	if rw == nil {
		return nil, trustError("trusted firmware file access is unavailable")
	}

	dir, err := rw.OpenAnchor(authQualificationDir, fileio.DirOptions{Trusted: true})
	if err != nil {
		return nil, trustError("cannot open trusted qualification directory")
	}
	defer dir.Close()
	raw, err := readProvisionedTrustFile(dir, authQualificationFile, input.RecordLimit)
	if err != nil {
		return nil, err
	}
	qualification, err := decodeAuthQualification(raw, input.CurrentBootID)
	if err != nil {
		return nil, err
	}

	profileDir, err := rw.OpenAnchor(trustBaseDir+"/"+input.Profile, fileio.DirOptions{Trusted: true})
	if err != nil {
		return nil, trustError("cannot open trusted firmware policy directory")
	}
	defer profileDir.Close()
	readProfileFile := func(name string, limit int64) ([]byte, error) {
		return readProvisionedTrustFile(profileDir, name, limit)
	}
	pol, err := loadTrustPolicy(input.Profile, readProfileFile, readProfileFile)
	if err != nil {
		return nil, err
	}
	return bindAuthQualification(raw, qualification, pol, input)
}

// readProvisionedTrustFile checks metadata on the same no-link open used for
// the bounded content read, not on a separate path lookup.
func readProvisionedTrustFile(dir fileio.Anchor, name string, limit int64) ([]byte, error) {
	f, err := dir.OpenFile(name)
	if err != nil {
		return nil, trustError("cannot open protected firmware trust input")
	}
	defer f.Close()
	info := f.Info()
	if info.UID != 0 || info.Type != 0 || info.Perm&0o022 != 0 || info.Nlink != 1 {
		return nil, trustError("untrusted firmware trust input metadata")
	}
	return readTrustSnapshot(f, limit)
}

func decodeAuthQualification(raw []byte, currentBootID string) (json.RawMessage, error) {
	keys := []string{"apiVersion", "bootID", "qualification"}
	fields, err := strictParseObject(raw, keys, map[string]bool{
		"apiVersion": true, "bootID": true, "qualification": true,
	})
	if err != nil {
		return nil, trustError("malformed local authentication qualification")
	}
	var version, bootID string
	if err := json.Unmarshal(fields["apiVersion"], &version); err != nil || version != authQualificationVersion {
		return nil, trustError("unsupported local authentication qualification version")
	}
	if err := json.Unmarshal(fields["bootID"], &bootID); err != nil || currentBootID == "" || bootID != currentBootID {
		return nil, trustError("local authentication qualification is not for the current boot")
	}
	return fields["qualification"], nil
}

func bindAuthQualification(raw []byte, qualification json.RawMessage, pol *TrustPolicy, input AuthQualificationInput) (*AuthQualificationResult, error) {
	// Use the same extractCandidates→decodeAllCandidates→selectByContext
	// pipeline as validateApprovalBytes. This supports both single-record
	// and envelope formats per the Task 2 established grammar.
	digest := derSHA256(raw)
	approval, err := validateApprovalBytes(qualification, digest, approvalContext{
		policy: pol, observed: input.Observed, verifierIdentity: input.VerifierIdentity,
		expectedRole: input.ExpectedRole, selectedTargets: input.SelectedTargets,
	})
	if err != nil {
		return nil, err
	}
	return &AuthQualificationResult{Approval: approval, Policy: pol, QualificationDigest: "sha256:" + digest, QualificationBytes: raw}, nil
}

// validateAuthQualificationBytes validates raw qualification record bytes
// against the given trust policy and observed context. Used by the production
// loader after extracting the inner record from the boot-scoped document.
func validateAuthQualificationBytes(raw []byte, pol *TrustPolicy, input AuthQualificationInput) (*AuthQualificationResult, error) {
	if len(raw) == 0 {
		return nil, trustError("empty qualification record")
	}
	return bindAuthQualification(raw, json.RawMessage(raw), pol, input)
}

// selectedArtifactSummary is a lightweight representation of one selected
// artifact from the rev2 checkpoint, used to derive SelectedTarget entries.
type selectedArtifactSummary struct {
	Component    string
	ResourceGUID string
	Digest       string
	Version      string
}

// PreReadQualifiedTargets reads the qualification record from the same
// protected local source as LoadAuthQualification and extracts its
// QualifiedTargetMapping entries. It then matches each selected artifact
// (by ResourceGUID) to a unique qualified mapping to produce the full
// []SelectedTarget with UEFI-specific fields (UpdateImageIndex,
// UpdateHardwareInstance). Returns nil if any selected GUID has no unique
// matching qualified mapping (ambiguous or missing).
//
// This is a lightweight pre-read used by the coordinator to derive targets
// before calling LoadAuthQualification. The full validation (trust policy,
// observed identity, verifier, role) happens inside LoadAuthQualification.
func PreReadQualifiedTargets(rw fileio.ReadWriter, currentBootID string, recordLimit int64, selected []selectedArtifactSummary) ([]SelectedTarget, string, error) {
	if rw == nil {
		return nil, "", trustError("trusted firmware file access is unavailable")
	}
	if currentBootID == "" {
		return nil, "", trustError("no boot ID for target derivation")
	}
	if recordLimit <= 0 {
		return nil, "", trustError("non-positive qualification record limit")
	}
	if len(selected) == 0 {
		return nil, "", trustError("no selected artifacts for target derivation")
	}

	dir, err := rw.OpenAnchor(authQualificationDir, fileio.DirOptions{Trusted: true})
	if err != nil {
		return nil, "", trustError("cannot open trusted qualification directory")
	}
	defer dir.Close()
	raw, err := readProvisionedTrustFile(dir, authQualificationFile, recordLimit)
	if err != nil {
		return nil, "", err
	}
	qualification, err := decodeAuthQualification(raw, currentBootID)
	if err != nil {
		return nil, "", err
	}

	// Extract target mappings and FMP role from the inner record.
	var inner struct {
		FmpRole        string                   `json:"fmpRole"`
		TargetMappings []QualifiedTargetMapping `json:"targetMappings"`
	}
	if err := json.Unmarshal(qualification, &inner); err != nil {
		return nil, "", trustError("cannot decode qualification target mappings")
	}
	if inner.FmpRole == "" {
		return nil, "", trustError("qualification record has no FMP role")
	}

	// Build a map from GUID to qualified mappings.
	guidMappings := make(map[string][]QualifiedTargetMapping, len(inner.TargetMappings))
	for _, tm := range inner.TargetMappings {
		guidMappings[tm.TargetGUID] = append(guidMappings[tm.TargetGUID], tm)
	}

	// Match each selected artifact to its qualified mapping(s).
	var targets []SelectedTarget
	for _, sel := range selected {
		if sel.ResourceGUID == "" {
			continue // Non-capsule artifact (e.g. overlay without GUID).
		}
		mappings, found := guidMappings[sel.ResourceGUID]
		if !found {
			return nil, "", trustError("no qualified mapping for selected GUID " + sel.ResourceGUID)
		}
		// Accumulate all qualified payload identities for this GUID.
		for _, m := range mappings {
			targets = append(targets, SelectedTarget{
				TargetGUID:             m.TargetGUID,
				UpdateImageIndex:       m.UpdateImageIndex,
				UpdateHardwareInstance: m.UpdateHardwareInstance,
			})
		}
	}

	if len(targets) == 0 {
		return nil, "", trustError("no selected targets matched qualified mappings")
	}

	return targets, inner.FmpRole, nil
}

func validateQualInput(input AuthQualificationInput) error {
	if err := validateTrustProfile(input.Profile); err != nil {
		return err
	}
	if input.CurrentBootID == "" {
		return trustError("no boot ID for authentication qualification")
	}
	if input.RecordLimit <= 0 {
		return trustError("non-positive qualification record limit")
	}
	if input.ExpectedRole == "" || input.VerifierIdentity == "" || len(input.SelectedTargets) == 0 {
		return trustError("incomplete observed authentication context")
	}
	return nil
}
