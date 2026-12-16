package firmware

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
)

// AuthInputManifest is the agent-to-native-verifier contract written at
// the fixed path /input/trust/auth-input.json within the execution root.
// It carries independently verified trust context, platform identity,
// selected artifact references and budget limits derived from the
// release descriptor and local qualification. The native verifier reads
// this file; it does not receive trust data through any other channel.
type AuthInputManifest struct {
	Version             int                   `json:"version"`
	Mode                string                `json:"mode"`
	AttemptID           string                `json:"attemptId"`
	SelectionDigest     string                `json:"selectionDigest"`
	QualificationDigest string                `json:"qualificationDigest"`
	VerifierIdentity    string                `json:"verifierIdentity"`
	InstalledBuild      string                `json:"installedBuild"`
	BoardEvidence       string                `json:"boardEvidence"`
	BoardCompatible     []string              `json:"boardCompatible"`
	Carrier             string                `json:"carrier"`
	SKU                 string                `json:"sku"`
	BootID              string                `json:"bootId"`
	Profile             string                `json:"profile"`
	PolicyID            string                `json:"policyId"`
	PolicyRevision      int64                 `json:"policyRevision"`
	TrustFingerprint    string                `json:"trustContentFingerprint"`
	AnchorFingerprints  []string              `json:"anchorFingerprints"`
	DeniedFingerprints  []string              `json:"deniedFingerprints,omitempty"`
	Artifacts           []AuthInputArtifact   `json:"artifacts"`
	Budgets             AuthInputBudgets      `json:"budgets"`
	TrustInventory      []TrustInventoryEntry `json:"trustInventory"`
}

// TrustInventoryEntry describes one expected entry in the staged trust root.
// Serialized as an ordered array in the manifest for duplicate detection.
// The manifest's own entry (auth-input.json) uses Size=0 and Digest=""
// as sentinels; the verifier fills these from the request identity at
// verification time.
type TrustInventoryEntry struct {
	Path   string `json:"path"`   // relative to trust root, e.g. "qualification.json" or "anchors/abc.der"
	Type   string `json:"type"`   // "file" or "dir"
	Size   int64  `json:"size"`   // exact expected bytes (0 for the manifest self-reference and dirs)
	Digest string `json:"digest"` // "sha256:<hex>" for files; empty for dirs and manifest self-ref
	Mode   uint32 `json:"mode"`   // exact permission bits including special
	UID    uint32 `json:"uid"`    // expected owner
	GID    uint32 `json:"gid"`    // expected group
	Nlink  uint64 `json:"nlink"`  // expected link count (1 for regular files, 2+ for dirs)
}

const (
	trustEntryTypeFile = "file"
	trustEntryTypeDir  = "dir"
	// Staging modes used by stageAuthInput.
	trustFileMode uint32 = 0o444
	trustDirMode  uint32 = 0o755
)

// AuthInputArtifact describes one selected capsule artifact for the native
// verifier, keyed by its file digest from the rev2 checkpoint.
type AuthInputArtifact struct {
	Component string            `json:"component"`
	Digest    string            `json:"digest"`
	Path      string            `json:"path"`
	Bytes     int64             `json:"bytes"`
	Targets   []AuthInputTarget `json:"targets"`
}

// AuthInputTarget carries the qualified UEFI-specific fields for one
// expected payload within a capsule artifact.
type AuthInputTarget struct {
	TargetGUID             string  `json:"targetGuid"`
	UpdateImageIndex       uint8   `json:"updateImageIndex"`
	UpdateHardwareInstance *uint64 `json:"updateHardwareInstance,omitempty"`
	BSPVersion             string  `json:"bspVersion"`
}

// AuthInputBudgets carries the descriptor-declared budget limits for
// the native verifier. All fields correspond to the release descriptor's
// ExecutionLimits and are used fail-closed by the native FMP parser,
// ASN.1 adapter and CMS verification.
type AuthInputBudgets struct {
	MaxArtifactBytes      int64 `json:"maxArtifactBytes"`
	MaxFmpItems           int   `json:"maxFmpItems"`
	MaxItemBytes          int64 `json:"maxItemBytes"`
	MaxSignatureBytes     int64 `json:"maxSignatureBytes"`
	MaxCertificates       int64 `json:"maxCertificates"`
	MaxAsn1Depth          int64 `json:"maxAsn1Depth"`
	MaxAsn1Nodes          int64 `json:"maxAsn1Nodes"`
	MaxScratchBytes       int64 `json:"maxScratchBytes"`
	OpensslTimeoutSeconds int64 `json:"opensslTimeoutSeconds"`
}

const authInputManifestVersion = 1

// buildAuthInputManifest constructs the auth input manifest from the
// independently verified qualification, trust and selected artifact context.
func buildAuthInputManifest(
	qualResult *AuthQualificationResult,
	qualInput AuthQualificationInput,
	selected []selectedArtifactSummary,
	record phaseRecord,
	attemptID string,
	selectionDigest string,
) AuthInputManifest {
	pol := qualResult.Policy
	approval := qualResult.Approval

	// Build artifact entries with their qualified targets.
	artifacts := make([]AuthInputArtifact, 0, len(selected))
	for _, sel := range selected {
		targets := make([]AuthInputTarget, 0)
		for _, t := range qualInput.SelectedTargets {
			if t.TargetGUID == sel.ResourceGUID {
				targets = append(targets, AuthInputTarget{
					TargetGUID:             t.TargetGUID,
					UpdateImageIndex:       t.UpdateImageIndex,
					UpdateHardwareInstance: t.UpdateHardwareInstance,
					BSPVersion:             sel.Version,
				})
			}
		}
		// Use canonical staged name matching stageArtifacts: <hexDigest>.cap.
		// The workspace path is not used; the staged copy is at a fixed
		// deterministic name derived from the content digest.
		_, size := deriveArtifactLocation(record, sel.Digest)
		hexDigest := strings.TrimPrefix(sel.Digest, "sha256:")
		canonicalPath := hexDigest + ".cap"
		artifacts = append(artifacts, AuthInputArtifact{
			Component: sel.Component,
			Digest:    sel.Digest,
			Path:      canonicalPath,
			Bytes:     size,
			Targets:   targets,
		})
	}

	// Extract denied certificate fingerprints.
	denied := make([]string, 0, len(pol.DeniedCerts))
	for _, d := range pol.DeniedCerts {
		if d.Fingerprint != "" {
			denied = append(denied, d.Fingerprint)
		}
	}

	// Build trust inventory from admitted bytes.
	// The staging identity is the effective process user.
	uid := uint32(os.Getuid()) //nolint:unconvert // width differs by arch
	gid := uint32(os.Getgid()) //nolint:unconvert // width differs by arch

	inventory := make([]TrustInventoryEntry, 0, 2+len(approval.Binding.AnchorFingerprints))
	// 1. auth-input.json — self-reference with sentinel size/digest (filled by verifier).
	inventory = append(inventory, TrustInventoryEntry{
		Path: "auth-input.json", Type: trustEntryTypeFile,
		Size: 0, Digest: "", // sentinel: filled from request identity at verification
		Mode: trustFileMode, UID: uid, GID: gid, Nlink: 1,
	})
	// 2. qualification.json
	qualSum := sha256.Sum256(qualResult.QualificationBytes)
	inventory = append(inventory, TrustInventoryEntry{
		Path: "qualification.json", Type: trustEntryTypeFile,
		Size:   int64(len(qualResult.QualificationBytes)),
		Digest: "sha256:" + hex.EncodeToString(qualSum[:]),
		Mode:   trustFileMode, UID: uid, GID: gid, Nlink: 1,
	})
	// 3. Each anchor DER file flat in trust directory (no subdirectory).
	for _, a := range pol.FmpAnchors {
		if a.Fingerprint == "" {
			continue
		}
		derBytes := a.DERBytes()
		anchorSum := sha256.Sum256(derBytes)
		inventory = append(inventory, TrustInventoryEntry{
			Path: a.Fingerprint + ".der", Type: trustEntryTypeFile,
			Size:   int64(len(derBytes)),
			Digest: "sha256:" + hex.EncodeToString(anchorSum[:]),
			Mode:   trustFileMode, UID: uid, GID: gid, Nlink: 1,
		})
	}

	manifest := AuthInputManifest{
		Version:             authInputManifestVersion,
		Mode:                qualInput.ExpectedRole,
		AttemptID:           attemptID,
		SelectionDigest:     selectionDigest,
		QualificationDigest: qualResult.QualificationDigest,
		VerifierIdentity:    qualInput.VerifierIdentity,
		InstalledBuild:      qualInput.Observed.Build,
		BoardEvidence:       boardEvidence(qualInput.Observed),
		BoardCompatible:     qualInput.Observed.BoardCompatible,
		Carrier:             qualInput.Observed.Carrier,
		SKU:                 qualInput.Observed.SKU,
		BootID:              qualInput.CurrentBootID,
		Profile:             pol.Profile,
		PolicyID:            pol.ID,
		PolicyRevision:      pol.Revision,
		TrustFingerprint:    pol.ContentFingerprint,
		AnchorFingerprints:  approval.Binding.AnchorFingerprints,
		DeniedFingerprints:  denied,
		Artifacts:           artifacts,
		TrustInventory:      inventory,
	}
	return manifest
}

// boardEvidence derives a stable board identity string from the
// installed identity observation, combining carrier and compatible
// entries into the same form used by the receipt.
func boardEvidence(obs InstalledIdentityObservation) string {
	if obs.Carrier != "" {
		return obs.Carrier
	}
	if len(obs.BoardCompatible) > 0 {
		return obs.BoardCompatible[0]
	}
	return ""
}

// deriveArtifactLocation extracts the on-disk path and size from the rev2
// checkpoint's object table for the given file digest. These refer to the
// acquired capsule files in the acquisition workspace.
func deriveArtifactLocation(record phaseRecord, digest string) (path string, size int64) {
	if record.Checkpoint == nil || record.Checkpoint.Revision < 2 {
		return "", 0
	}
	var checkpoint struct {
		Objects []struct {
			Role   string `json:"role"`
			Digest string `json:"digest"`
			Path   string `json:"path"`
			Bytes  int64  `json:"bytes"`
		} `json:"objects"`
	}
	if err := unmarshalJSONPartial(record.Checkpoint.Bytes, &checkpoint); err != nil {
		return "", 0
	}
	for _, obj := range checkpoint.Objects {
		if obj.Role == "payload" && obj.Digest == digest {
			return obj.Path, obj.Bytes
		}
	}
	return "", 0
}
