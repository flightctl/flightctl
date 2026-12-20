package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/updaters/nvidia"
)

const (
	requestPath             = "/request.json"
	profilePath             = "/payload/orin-profile.json"
	maxInputBytes           = 1 << 20
	maxAnchorDERBytes int64 = 8192 // X.509 DER anchors are typically under 2 KiB
)

type requestIdentity struct {
	Protocol               int    `json:"protocol"`
	Action                 string `json:"action"`
	ConfigDigest           string `json:"configDigest"`
	IntentDigest           string `json:"intentDigest"`
	SelectionInputDigest   string `json:"selectionInputDigest"`
	AcquisitionSelection   bool   `json:"acquisitionSelection"`
	SourceIdentityDigest   string `json:"sourceIdentityDigest"`
	CheckpointDigest       string `json:"checkpointDigest"`
	CheckpointFormat       string `json:"checkpointFormat"`
	CheckpointRevision     int64  `json:"checkpointRevision"`
	AuthenticatedOperation bool   `json:"authenticatedOperation"`
	AuthInputDigest        string `json:"authInputDigest"`
}

type selectionInput struct {
	Intent   json.RawMessage `json:"intent"`
	Evidence json.RawMessage `json:"evidence"`
}

type wireCheckpoint struct {
	Format   string `json:"format"`
	Revision int64  `json:"revision"`
	Bytes    []byte `json:"bytes"`
	Digest   string `json:"digest"`
}

type prepareRequest struct {
	Identity       json.RawMessage `json:"identity"`
	Config         []byte          `json:"config"`
	SelectionInput []byte          `json:"selectionInput"`
	Checkpoint     *wireCheckpoint `json:"checkpoint,omitempty"`
}

type prepareResult struct {
	Identity              json.RawMessage        `json:"identity"`
	Kind                  string                 `json:"kind"`
	Checkpoint            *wireCheckpoint        `json:"checkpoint,omitempty"`
	Evidence              *nvidia.SelectionError `json:"evidence,omitempty"`
	RequestedRepositories []string               `json:"requestedRepositories,omitzero"`
}

func main() {
	if !slices.Equal(os.Args[1:], []string{"--protocol", "1", "--action", "prepare", "--request", requestPath}) ||
		execute(requestPath, profilePath, os.Stdin, os.Stdout, "/work", defaultAuthExecution()) != nil {
		os.Exit(1)
	}
}

func execute(requestFile, profileFile string, source io.Reader, output io.Writer, workspace string, auth authExecution) error {
	var request prepareRequest
	if err := readInput(requestFile, &request); err != nil {
		return err
	}
	var identity requestIdentity
	if err := jsonv2.Unmarshal(request.Identity, &identity); err != nil || identity.Protocol != 1 || identity.Action != "prepare" {
		return errors.New("invalid NVIDIA prepare identity")
	}
	result := prepareResult{Identity: request.Identity}
	var checkpoint *wireCheckpoint
	var err error
	if identity.AuthenticatedOperation {
		checkpoint, err = authenticateCheckpoint(request, identity, auth)
	} else if identity.SourceIdentityDigest != "" {
		checkpoint, err = acquireCheckpoint(request, identity, source, workspace)
	} else {
		var selection nvidia.SelectionCheckpoint
		selection, err = selectFirmware(request, identity, profileFile)
		if err == nil && identity.AcquisitionSelection {
			result.RequestedRepositories, err = nvidia.SelectedRepositories(selection.Selection)
		}
		if err == nil {
			checkpoint, err = encodeCheckpoint(selection, 1)
		}
	}
	if err != nil {
		if auth.observeAuthErr != nil {
			auth.observeAuthErr(err)
		}
		result.Kind = "Failed"
		if !errors.As(err, &result.Evidence) {
			result.Evidence = &nvidia.SelectionError{Reason: "FirmwareNotSupported"}
		}
		sanitized := result.Evidence.Sanitized()
		result.Evidence = &sanitized
	} else {
		result.Kind, result.Checkpoint = "Checkpoint", checkpoint
	}
	return json.NewEncoder(output).Encode(result)
}

func acquireCheckpoint(request prepareRequest, identity requestIdentity, source io.Reader, workspace string) (*wireCheckpoint, error) {
	if source == nil || request.SelectionInput != nil || identity.AcquisitionSelection || identity.ConfigDigest != policy.Hash(request.Config) {
		return nil, &nvidia.SelectionError{Reason: "AttemptStateUnavailable"}
	}
	checkpoint, err := restoreSelection(identity, request.Checkpoint)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(source, firmwaretransport.MaxAcquisitionBytes+1))
	if err != nil {
		return nil, &nvidia.SelectionError{Reason: "SourceRejected"}
	}
	input, err := firmwaretransport.DecodeAcquisitionInput(data)
	if err != nil {
		return nil, &nvidia.SelectionError{Reason: "SourceRejected"}
	}
	digest, err := firmwaretransport.IdentityDigest(input.Binding)
	if err != nil || digest != identity.SourceIdentityDigest {
		return nil, &nvidia.SelectionError{Reason: "SourceRejected"}
	}
	acquired, err := nvidia.AcquireSelectedArtifacts(context.Background(), input, checkpoint, workspace)
	if err != nil {
		return nil, err
	}
	return encodeCheckpoint(acquired, 2)
}

func encodeCheckpoint(checkpoint any, revision int64) (*wireCheckpoint, error) {
	data, err := json.Marshal(checkpoint)
	if err != nil {
		return nil, err
	}
	return &wireCheckpoint{Format: nvidia.CheckpointFormat, Revision: revision, Bytes: data, Digest: policy.Hash(data)}, nil
}

func restoreSelection(identity requestIdentity, checkpoint *wireCheckpoint) (nvidia.SelectionCheckpoint, error) {
	if checkpoint == nil || checkpoint.Format != nvidia.CheckpointFormat || checkpoint.Format != identity.CheckpointFormat ||
		checkpoint.Revision != 1 || checkpoint.Revision != identity.CheckpointRevision ||
		checkpoint.Digest != policy.Hash(checkpoint.Bytes) || checkpoint.Digest != identity.CheckpointDigest {
		return nvidia.SelectionCheckpoint{}, &nvidia.SelectionError{Reason: "AttemptStateUnavailable"}
	}
	return nvidia.RestoreSelection(checkpoint.Bytes, identity.SelectionInputDigest, identity.IntentDigest, identity.ConfigDigest)
}

func selectFirmware(request prepareRequest, identity requestIdentity, profileFile string) (nvidia.SelectionCheckpoint, error) {
	var input selectionInput
	if identity.ConfigDigest != policy.Hash(request.Config) || identity.SelectionInputDigest != policy.Hash(request.SelectionInput) ||
		jsonv2.Unmarshal(request.SelectionInput, &input, jsonv2.RejectUnknownMembers(true)) != nil ||
		len(input.Intent) == 0 || identity.IntentDigest != policy.Hash(input.Intent) {
		return nvidia.SelectionCheckpoint{}, &nvidia.SelectionError{Reason: "EvidenceUnavailable"}
	}
	if checkpoint := request.Checkpoint; checkpoint != nil {
		if _, err := restoreSelection(identity, checkpoint); err != nil {
			return nvidia.SelectionCheckpoint{}, err
		}
		return nvidia.SelectionCheckpoint{}, &nvidia.SelectionError{Reason: "FirmwareNotSupported"}
	}
	if identity.CheckpointDigest != "" || identity.CheckpointFormat != "" || identity.CheckpointRevision != 0 {
		return nvidia.SelectionCheckpoint{}, &nvidia.SelectionError{Reason: "AttemptStateUnavailable"}
	}
	var config nvidia.Config
	var intent nvidia.SelectionIntent
	if jsonv2.Unmarshal(request.Config, &config, jsonv2.RejectUnknownMembers(true)) != nil ||
		jsonv2.Unmarshal(config.Intent, &intent, jsonv2.RejectUnknownMembers(true)) != nil {
		return nvidia.SelectionCheckpoint{}, &nvidia.SelectionError{Reason: "FirmwareNotSupported"}
	}
	if policy.Hash(config.Intent) != identity.IntentDigest {
		return nvidia.SelectionCheckpoint{}, &nvidia.SelectionError{Reason: "AttemptStateUnavailable"}
	}
	var profile nvidia.Profile
	if err := readInput(profileFile, &profile); err != nil {
		return nvidia.SelectionCheckpoint{}, &nvidia.SelectionError{Reason: "FirmwareNotSupported"}
	}
	var evidence nvidia.PlatformEvidence
	if len(input.Evidence) == 0 || input.Evidence[0] != '{' || jsonv2.Unmarshal(input.Evidence, &evidence, jsonv2.RejectUnknownMembers(true)) != nil {
		return nvidia.SelectionCheckpoint{}, &nvidia.SelectionError{Reason: "EvidenceUnavailable"}
	}
	platform, err := nvidia.ResolvePlatform(profile, evidence)
	if err != nil {
		return nvidia.SelectionCheckpoint{}, err
	}
	selection, err := nvidia.Select(intent, config, platform)
	if err != nil {
		return nvidia.SelectionCheckpoint{}, err
	}
	return nvidia.SelectionCheckpoint{
		Selection: selection, SelectionInputDigest: identity.SelectionInputDigest,
		ConfigDigest: identity.ConfigDigest, IntentDigest: identity.IntentDigest,
	}, nil
}

func readInput(path string, target any) error {
	file, err := os.Open(path) // #nosec G304 -- main provides fixed, sandbox-local paths.
	if err != nil {
		return err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxInputBytes+1))
	if err != nil || len(data) > maxInputBytes {
		return errors.New("invalid NVIDIA updater input size")
	}
	return jsonv2.Unmarshal(data, target, jsonv2.RejectUnknownMembers(true))
}

// authPaths holds the sandbox-local paths for auth inputs. Production uses
// defaultAuthPaths with fixed const values. Tests in the same package may
// set testAuthPaths to redirect to a temporary directory.
type authPaths struct {
	manifest      string
	qualification string
	anchorDir     string
	artifactDir   string
	verifierSSL   string
	scratchDir    string
}

var defaultAuthPaths = authPaths{
	manifest:      "/input/trust/auth-input.json",
	qualification: "/input/trust/qualification.json",
	anchorDir:     "/input/trust",
	artifactDir:   "/input/artifacts",
	verifierSSL:   "/input/verifier/usr/bin/openssl",
	scratchDir:    "/work",
}

// authExecution carries per-invocation execution context for the auth path.
// main() passes defaultAuthExecution(); tests pass custom values per call.
// No package-level globals or mutable state.
type authExecution struct {
	paths          authPaths
	readers        map[string]overlayReader // format → reader; nil map = no qualified readers
	hashOverlay    func([]byte) [sha256.Size]byte
	observeAuthErr func(error)
}

func defaultAuthExecution() authExecution {
	return authExecution{paths: defaultAuthPaths}
}

func (a authExecution) hash(data []byte) [sha256.Size]byte {
	if a.hashOverlay != nil {
		return a.hashOverlay(data)
	}
	return sha256.Sum256(data)
}

// overlayReader extracts signed container revision and member location from
// an authenticated FMP item payload. The reader returns a bounded description;
// the verifier slices and hashes the actual bytes.
type overlayReader interface {
	ReadItem(authenticatedPayload []byte) (desc overlayMemberDesc, err error)
}

// overlayMemberDesc is the bounded member description returned by an overlay reader.
type overlayMemberDesc struct {
	Name                    string
	SignedContainerRevision uint32
	MemberRevision          uint32
	MemberPath              string
	Offset                  int
	Length                  int
}

// authInputManifest is the CLI-side representation of the agent-prepared
// auth input manifest at the fixed /input/trust/auth-input.json path.
type authInputManifest struct {
	Version             int               `json:"version"`
	Mode                string            `json:"mode"`
	AttemptID           string            `json:"attemptId"`
	SelectionDigest     string            `json:"selectionDigest"`
	QualificationDigest string            `json:"qualificationDigest"`
	VerifierIdentity    string            `json:"verifierIdentity"`
	InstalledBuild      string            `json:"installedBuild"`
	BoardEvidence       string            `json:"boardEvidence"`
	BoardCompatible     []string          `json:"boardCompatible"`
	Carrier             string            `json:"carrier"`
	SKU                 string            `json:"sku"`
	BootID              string            `json:"bootId"`
	Profile             string            `json:"profile"`
	PolicyID            string            `json:"policyId"`
	PolicyRevision      int64             `json:"policyRevision"`
	TrustFingerprint    string            `json:"trustContentFingerprint"`
	AnchorFingerprints  []string          `json:"anchorFingerprints"`
	DeniedFingerprints  []string          `json:"deniedFingerprints"`
	Artifacts           []authArtifact    `json:"artifacts"`
	OverlayRequirements []authOverlayWire `json:"overlayRequirements,omitempty"`
	Budgets             authBudgets       `json:"budgets"`
	TrustInventory      []json.RawMessage `json:"trustInventory,omitempty"`
}

// authOverlayWire is the presence-aware wire decoder for overlay requirements.
// UpdateImageIndex and PayloadRevision are pointers so that absent/null JSON
// values are distinguishable from approved zero; scalar decode would silently
// normalize both to 0 which is a real valid approved value.
type authOverlayWire struct {
	Name                   string  `json:"name"`
	Component              string  `json:"component"`
	CapsuleDigest          string  `json:"capsuleDigest"`
	TargetGUID             string  `json:"targetGuid"`
	UpdateImageIndex       *uint8  `json:"updateImageIndex"`
	UpdateHardwareInstance *uint64 `json:"updateHardwareInstance,omitempty"`
	PayloadRevision        *uint32 `json:"payloadRevision"`
	MemberPath             string  `json:"memberPath"`
	Format                 string  `json:"format"`
	ExpectedDigest         string  `json:"expectedDigest"`
}

// toBinding converts the wire overlay to the shared binding type after
// validating that required scalar fields are explicitly present.
func (w authOverlayWire) toBinding() (policy.AuthorizedOverlayBinding, bool) {
	if w.UpdateImageIndex == nil || w.PayloadRevision == nil {
		return policy.AuthorizedOverlayBinding{}, false
	}
	return policy.AuthorizedOverlayBinding{
		Name: w.Name, Component: w.Component, CapsuleDigest: w.CapsuleDigest,
		TargetGUID: w.TargetGUID, UpdateImageIndex: *w.UpdateImageIndex,
		UpdateHardwareInstance: w.UpdateHardwareInstance,
		PayloadRevision:        *w.PayloadRevision, MemberPath: w.MemberPath,
		Format: w.Format, ExpectedDigest: w.ExpectedDigest,
	}, true
}

type authArtifact struct {
	Component string       `json:"component"`
	Digest    string       `json:"digest"`
	Path      string       `json:"path"`
	Bytes     int64        `json:"bytes"`
	Targets   []authTarget `json:"targets"`
}

type authTarget struct {
	TargetGUID             string  `json:"targetGuid"`
	UpdateImageIndex       uint8   `json:"updateImageIndex"`
	UpdateHardwareInstance *uint64 `json:"updateHardwareInstance,omitempty"`
	BSPVersion             string  `json:"bspVersion"`
}

type authBudgets struct {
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

// authReceipt is the rev3 checkpoint produced by the native verifier.
// It carries the full capsule verification evidence bound to the
// attempt, selection, trust and platform context.
type authReceipt struct {
	AttemptID               string                           `json:"attemptId"`
	SelectionDigest         string                           `json:"selectionDigest"`
	TrustContentFingerprint string                           `json:"trustContentFingerprint"`
	PolicyRevision          int64                            `json:"policyRevision"`
	PolicyID                string                           `json:"policyId"`
	Mode                    string                           `json:"mode"`
	InstalledBuild          string                           `json:"installedBuild"`
	BoardEvidence           string                           `json:"boardEvidence"`
	QualificationDigest     string                           `json:"qualificationDigest"`
	UpdaterBuildDigest      string                           `json:"updaterBuildDigest"`
	VerifierIdentity        string                           `json:"verifierIdentity"`
	CapsulesByDigest        map[string]authReceiptPayloadSet `json:"capsulesByDigest"`
	AnchorFingerprints      []string                         `json:"anchorFingerprints,omitempty"`
	SignerFingerprints      []string                         `json:"signerFingerprints,omitempty"`
	DeniedFingerprints      []string                         `json:"deniedFingerprints,omitempty"`
	OverlayEvidence         []overlayEvidence                `json:"overlayEvidence,omitempty"`
}

type authReceiptPayloadSet struct {
	Payloads []authReceiptPayload `json:"payloadResults"`
}

type authReceiptPayload struct {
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

// authenticateCheckpoint reads the auth input manifest, verifies each
// capsule artifact via FMP parse → ASN.1 adapt → CMS verify, and
// produces a rev3 authentication receipt. This is the native offline
// verification pipeline invoked by the launcher in the sandboxed
// transient unit.
func authenticateCheckpoint(request prepareRequest, identity requestIdentity, auth authExecution) (*wireCheckpoint, error) {
	// Reject conflicting inputs.
	if !identity.AuthenticatedOperation || identity.AuthInputDigest == "" {
		return nil, &nvidia.SelectionError{Reason: "AttemptStateUnavailable"}
	}
	if identity.SourceIdentityDigest != "" || identity.AcquisitionSelection || request.SelectionInput != nil {
		return nil, &nvidia.SelectionError{Reason: "AttemptStateUnavailable"}
	}
	if identity.CheckpointRevision != 2 || identity.CheckpointFormat == "" || identity.CheckpointDigest == "" {
		return nil, &nvidia.SelectionError{Reason: "AttemptStateUnavailable"}
	}

	paths := auth.paths
	// Single read of auth input manifest: read once, verify digest against
	// the request identity, then decode from the same buffer. No re-read.
	manifestBytes, err := readBoundedFile(paths.manifest, maxInputBytes)
	if err != nil {
		return nil, &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	if policy.Hash(manifestBytes) != identity.AuthInputDigest {
		return nil, &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	var manifest authInputManifest
	if err := jsonv2.Unmarshal(manifestBytes, &manifest, jsonv2.RejectUnknownMembers(true)); err != nil {
		return nil, &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	if manifest.Version != 1 || manifest.Mode == "" || manifest.AttemptID == "" {
		return nil, &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	if len(manifest.AnchorFingerprints) == 0 || len(manifest.Artifacts) == 0 {
		return nil, &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
	}

	// Read and verify qualification record from the fixed staged path.
	// The digest is computed from the actual staged bytes, not echoed
	// from the manifest. This ensures the receipt carries verified evidence.
	// The matched record is retained for overlay approval comparison.
	qualRecord, qualDigest, err := readAndVerifyQualification(paths.qualification, manifest)
	if err != nil {
		return nil, &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
	}

	// Compare manifest overlay requirements against independently approved
	// overlay bindings from the matched qualification record. Each manifest
	// requirement must have an exact matching approved binding.
	requiredOverlays, err := approvedOverlayRequirements(manifest.OverlayRequirements, qualRecord)
	if err != nil {
		return nil, &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
	}

	// Verify each capsule artifact. Production passes no readers
	// (nil map = fail closed for any overlay requirement). Tests inject
	// per-call readers for supported formats via auth.readers.
	receipt, err := verifyCapsuleArtifacts(manifest, identity, qualDigest, auth, requiredOverlays)
	if err != nil {
		// Wrap the internal digest mismatch sentinel into a public reason
		// before serialization. All overlay failures surface as typed
		// TrustPrerequisiteMissing per the user's directive.
		if errors.Is(err, ErrOverlayDigestMismatch) {
			return nil, fmt.Errorf("%w: %w", &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}, err)
		}
		return nil, err
	}

	// Encode as rev3 checkpoint.
	data, err := json.Marshal(receipt)
	if err != nil {
		return nil, &nvidia.SelectionError{Reason: "ArtifactUnauthenticated"}
	}
	return &wireCheckpoint{
		Format:   identity.CheckpointFormat,
		Revision: 3,
		Bytes:    data,
		Digest:   policy.Hash(data),
	}, nil
}

// ErrOverlayDigestMismatch is a causal sentinel indicating that an overlay's
// extracted member bytes do not match the independently approved expected digest.
// authenticateCheckpoint wraps it into a public TrustPrerequisiteMissing reason.
var ErrOverlayDigestMismatch = errors.New("overlay digest mismatch")

// verifiedFmpItem records one authenticated FMP item for overlay extraction.
// The payload field holds the authenticated bytes from the same CMS-verified
// item used for target matching.
type verifiedFmpItem struct {
	component              string
	capsuleDigest          string
	targetGUID             string
	updateImageIndex       uint8
	updateHardwareInstance *uint64
	payload                []byte
}

// verifyCapsuleArtifacts runs the FMP → ASN.1 → CMS pipeline for each
// capsule artifact declared in the auth input manifest, then verifies any
// capsule-contained overlay requirements using the provided reader.
func verifyCapsuleArtifacts(manifest authInputManifest, identity requestIdentity, qualDigest string, auth authExecution, requiredOverlays map[string]policy.AuthorizedOverlayBinding) (*authReceipt, error) {
	cmdExec := executer.NewCommonExecuter()
	capsulesByDigest := make(map[string]authReceiptPayloadSet, len(manifest.Artifacts))
	allAnchors := make(map[string]bool)
	allSigners := make(map[string]bool)
	// Track authenticated FMP items for overlay extraction, keyed by
	// component + capsule digest. Each entry binds the item's target tuple,
	// raw version and authenticated payload bytes.
	var verifiedItems []verifiedFmpItem

	budgets := nvidia.BudgetLimits{
		MaxCertificates: manifest.Budgets.MaxCertificates,
		MaxAsn1Depth:    manifest.Budgets.MaxAsn1Depth,
		MaxAsn1Nodes:    manifest.Budgets.MaxAsn1Nodes,
		MaxScratchBytes: manifest.Budgets.MaxScratchBytes,
	}
	fmpLimits := nvidia.FmpParseLimits{
		MaxArtifactSize:  manifest.Budgets.MaxArtifactBytes,
		MaxItems:         manifest.Budgets.MaxFmpItems,
		MaxItemSize:      manifest.Budgets.MaxItemBytes,
		MaxSignatureSize: manifest.Budgets.MaxSignatureBytes,
	}

	for _, art := range manifest.Artifacts {
		if art.Digest == "" || art.Path == "" || art.Bytes <= 0 || len(art.Targets) == 0 {
			return nil, &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
		}

		// Read the capsule file from the artifacts mount.
		capsulePath := auth.paths.artifactDir + "/" + art.Path
		f, err := os.Open(capsulePath) // #nosec G304 -- sandbox-local
		if err != nil {
			return nil, &nvidia.SelectionError{Reason: "ArtifactUnavailable"}
		}

		// Verify file size and digest.
		info, err := f.Stat()
		if err != nil || info.Size() != art.Bytes {
			f.Close()
			return nil, &nvidia.SelectionError{Reason: "ArtifactDigestMismatch"}
		}
		fileData, err := io.ReadAll(io.LimitReader(f, art.Bytes+1))
		f.Close()
		if err != nil || int64(len(fileData)) != art.Bytes {
			return nil, &nvidia.SelectionError{Reason: "ArtifactDigestMismatch"}
		}
		if policy.Hash(fileData) != art.Digest {
			return nil, &nvidia.SelectionError{Reason: "ArtifactDigestMismatch"}
		}

		// Parse FMP capsule structure.
		capsule, err := nvidia.ParseFmpCapsule(bytes.NewReader(fileData), art.Bytes, fmpLimits)
		if err != nil {
			return nil, convertAuthError(err)
		}

		// Verify each FMP payload item's signature.
		payloads, err := verifyFmpPayloads(capsule, art, manifest, budgets, cmdExec, auth.paths)
		if err != nil {
			return nil, err
		}

		// Record anchor and signer fingerprints.
		for _, p := range payloads {
			if p.AnchorFingerprint != "" {
				allAnchors[p.AnchorFingerprint] = true
			}
			for _, s := range p.SignerFingerprints {
				allSigners[s] = true
			}
		}

		// Retain authenticated FMP item details for overlay extraction.
		// Bind each item by component, capsule digest and target tuple.
		for _, item := range capsule.Items {
			verifiedItems = append(verifiedItems, verifiedFmpItem{
				component:              art.Component,
				capsuleDigest:          art.Digest,
				targetGUID:             nvidia.FormatGUID(item.TargetGUID),
				updateImageIndex:       item.UpdateImageIndex,
				updateHardwareInstance: item.UpdateHardwareInstance,
				payload:                item.AuthenticatedPayload,
			})
		}

		capsulesByDigest[art.Digest] = authReceiptPayloadSet{Payloads: payloads}
	}

	// Verify each required overlay against the exact authenticated FMP item.
	overlayProof, overlayErr := verifyRequiredOverlays(requiredOverlays, capsulesByDigest, verifiedItems, auth)
	if overlayErr != nil {
		return nil, overlayErr
	}

	// Build aggregate fingerprint lists.
	anchorList := sortedKeys(allAnchors)
	signerList := sortedKeys(allSigners)

	receipt := &authReceipt{
		AttemptID:               manifest.AttemptID,
		SelectionDigest:         manifest.SelectionDigest,
		TrustContentFingerprint: manifest.TrustFingerprint,
		PolicyRevision:          manifest.PolicyRevision,
		PolicyID:                manifest.PolicyID,
		Mode:                    manifest.Mode,
		InstalledBuild:          manifest.InstalledBuild,
		BoardEvidence:           manifest.BoardEvidence,
		QualificationDigest:     qualDigest,
		UpdaterBuildDigest:      updaterBuildDigest(),
		VerifierIdentity:        manifest.VerifierIdentity,
		CapsulesByDigest:        capsulesByDigest,
		AnchorFingerprints:      anchorList,
		SignerFingerprints:      signerList,
		DeniedFingerprints:      manifest.DeniedFingerprints,
		OverlayEvidence:         overlayProof,
	}
	return receipt, nil
}

// verifyRequiredOverlays verifies each required overlay against the exact
// authenticated FMP item from the verified capsule set. Each overlay's
// signed member identity, path and revision must match the approved binding
// before the bounded member digest is compared.
// overlayEvidence carries the observed verification result for one overlay member.
type overlayEvidence struct {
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

func verifyRequiredOverlays(requiredOverlays map[string]policy.AuthorizedOverlayBinding, capsulesByDigest map[string]authReceiptPayloadSet, verifiedItems []verifiedFmpItem, auth authExecution) ([]overlayEvidence, error) {
	var evidence []overlayEvidence
	verified := make(map[string]bool, len(requiredOverlays))
	for name, expected := range requiredOverlays {
		if _, ok := capsulesByDigest[expected.CapsuleDigest]; !ok {
			return nil, &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
		}
		reader, ok := auth.readers[expected.Format]
		if !ok || reader == nil {
			return nil, &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
		}
		var matchedItem *verifiedFmpItem
		matchCount := 0
		for i := range verifiedItems {
			item := &verifiedItems[i]
			if item.capsuleDigest == expected.CapsuleDigest && item.component == expected.Component &&
				expected.MatchTarget(item.targetGUID, item.updateImageIndex, item.updateHardwareInstance) {
				matchedItem = &verifiedItems[i]
				matchCount++
			}
		}
		if matchCount != 1 || matchedItem == nil {
			return nil, &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
		}
		desc, readErr := reader.ReadItem(matchedItem.payload)
		if readErr != nil {
			return nil, &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
		}
		if desc.Offset < 0 || desc.Length <= 0 || desc.Offset > len(matchedItem.payload) ||
			desc.Length > len(matchedItem.payload)-desc.Offset {
			return nil, &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
		}
		if desc.Name != name || desc.MemberPath != expected.MemberPath || desc.SignedContainerRevision != expected.PayloadRevision {
			return nil, &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
		}
		if desc.MemberRevision != desc.SignedContainerRevision {
			return nil, &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
		}
		memberBytes := matchedItem.payload[desc.Offset : desc.Offset+desc.Length]
		memberHash := auth.hash(memberBytes)
		derivedDigest := "sha256:" + hex.EncodeToString(memberHash[:])
		if derivedDigest != expected.ExpectedDigest {
			return nil, ErrOverlayDigestMismatch
		}
		evidence = append(evidence, overlayEvidence{
			Name: name, Component: matchedItem.component,
			CapsuleDigest: expected.CapsuleDigest,
			MemberPath:    desc.MemberPath, SignedRevision: desc.SignedContainerRevision,
			MemberDigest: derivedDigest, TargetGUID: matchedItem.targetGUID,
			ImageIndex:             matchedItem.updateImageIndex,
			UpdateHardwareInstance: matchedItem.updateHardwareInstance,
		})
		verified[name] = true
	}
	if len(verified) != len(requiredOverlays) {
		return nil, &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	for name := range requiredOverlays {
		if !verified[name] {
			return nil, &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
		}
	}
	return evidence, nil
}

// verifyFmpPayloads runs ASN.1 adaptation and CMS verification for each
// FMP payload item, matching against the declared qualified targets.
func verifyFmpPayloads(capsule *nvidia.FmpCapsule, art authArtifact, manifest authInputManifest, budgets nvidia.BudgetLimits, cmdExec executer.Executer, paths authPaths) ([]authReceiptPayload, error) {
	if len(capsule.Items) == 0 {
		return nil, &nvidia.SelectionError{Reason: "ArtifactUnauthenticated"}
	}

	payloads := make([]authReceiptPayload, 0, len(capsule.Items))
	for _, item := range capsule.Items {
		// Adapt the PKCS#7 signature for OpenSSL CMS.
		adapted, err := nvidia.AdaptSignedData(item.PKCS7Bytes, budgets, manifest.DeniedFingerprints)
		if err != nil {
			return nil, convertAuthError(err)
		}

		// Find the matching anchor for this item from the manifest.
		// The CMS verification uses the first declared anchor that
		// matches one of the adapted certificate fingerprints.
		anchorDER, anchorFP, err := findMatchingAnchor(adapted.CertFingerprints, manifest.AnchorFingerprints, manifest.DeniedFingerprints, paths.anchorDir)
		if err != nil {
			return nil, err
		}

		// Content digest of the authenticated payload.
		contentHash := sha256.Sum256(item.AuthenticatedPayload)
		contentDigest := "sha256:" + hex.EncodeToString(contentHash[:])

		// Run OpenSSL CMS verification.
		timeout := manifest.Budgets.OpensslTimeoutSeconds
		if timeout <= 0 {
			timeout = 30
		}
		cmsInput := nvidia.CmsVerifyInput{
			Mode:           manifest.Mode,
			SignatureDER:   adapted.DER,
			Payload:        item.AuthenticatedPayload,
			MonotonicCount: item.MonotonicCount,
			AnchorDER:      anchorDER,
			ScratchDir:     paths.scratchDir,
			TimeoutSec:     timeout,
			Budgets:        budgets,
			OpenSSLPath:    paths.verifierSSL,
		}
		cmsResult, err := nvidia.VerifyCMS(context.Background(), cmsInput, cmdExec)
		if err != nil {
			return nil, convertAuthError(err)
		}
		if !cmsResult.Verified {
			return nil, &nvidia.SelectionError{Reason: "ArtifactUnauthenticated"}
		}

		// Match the FMP item to its qualified target(s).
		itemGUID := nvidia.FormatGUID(item.TargetGUID)
		matched := matchTargets(art.Targets, itemGUID, item)
		if len(matched) == 0 {
			return nil, &nvidia.SelectionError{Reason: "ArtifactUnauthenticated"}
		}

		for _, t := range matched {
			payloads = append(payloads, authReceiptPayload{
				FileOrdinal:            item.FileOrdinal,
				Component:              art.Component,
				TargetGUID:             t.TargetGUID,
				UpdateImageIndex:       t.UpdateImageIndex,
				UpdateHardwareInstance: t.UpdateHardwareInstance,
				BSPVersion:             t.BSPVersion,
				MonotonicCount:         item.MonotonicCount,
				AnchorFingerprint:      anchorFP,
				SignerFingerprints:     cmsResult.SignerFingerprints,
				ContentDigest:          contentDigest,
			})
		}
	}
	return payloads, nil
}

// findMatchingAnchor loads approved DER anchor certificates from the
// trust directory and returns the first anchor whose fingerprint appears
// in both the manifest's declared anchors and the adapted certificate
// chain. Denied fingerprints are rejected before any anchor is returned.
// The anchor DER bytes are verified against their fingerprint after load.
func findMatchingAnchor(certFPs, anchorFPs, deniedFPs []string, anchorDir string) ([]byte, string, error) {
	// Build denied set for O(1) lookup.
	denied := make(map[string]bool, len(deniedFPs))
	for _, fp := range deniedFPs {
		denied[fp] = true
	}
	// For each approved anchor fingerprint, check if it appears in the
	// adapted certificate chain. The first match wins.
	for _, anchorFP := range anchorFPs {
		if denied[anchorFP] {
			continue
		}
		matched := false
		for _, certFP := range certFPs {
			if certFP == anchorFP {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		// Load the anchor DER from the fixed trust directory.
		anchorPath := anchorDir + "/" + anchorFP + ".der"
		der, err := readBoundedFile(anchorPath, maxAnchorDERBytes)
		if err != nil {
			return nil, "", &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
		}
		// Verify the loaded DER bytes match the declared fingerprint.
		h := sha256.Sum256(der)
		if hex.EncodeToString(h[:]) != anchorFP {
			return nil, "", &nvidia.SelectionError{Reason: "TrustPrerequisiteMissing"}
		}
		return der, anchorFP, nil
	}
	return nil, "", &nvidia.SelectionError{Reason: "ArtifactUnauthenticated"}
}

// readBoundedFile reads a file at a fixed path with a size limit.
// Returns the file contents or an error if the file exceeds the limit.
func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path) // #nosec G304 -- sandbox-local fixed paths
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errors.New("file exceeds size limit")
	}
	return data, nil
}

// readAndVerifyQualification reads the qualification record from the fixed
// staged path, verifies its digest against the manifest, and strictly
// decodes and matches it against the manifest's context using the shared
// matcher from firmwarepolicy. Returns the verified digest on success.
func readAndVerifyQualification(qualPath string, manifest authInputManifest) (*policy.ApprovalRecordRaw, string, error) {
	maxBytes := manifest.Budgets.MaxScratchBytes
	if maxBytes <= 0 {
		return nil, "", fmt.Errorf("qualification budget %d is non-positive", maxBytes)
	}
	expectedDigest := manifest.QualificationDigest
	if expectedDigest == "" {
		return nil, "", errors.New("empty expected qualification digest")
	}
	data, err := readBoundedFile(qualPath, maxBytes)
	if err != nil {
		return nil, "", err
	}
	if len(data) == 0 {
		return nil, "", errors.New("empty qualification record")
	}
	computed := policy.Hash(data)
	if computed != expectedDigest {
		return nil, "", fmt.Errorf("qualification digest mismatch: expected %s, computed %s", expectedDigest, computed)
	}

	// Build selected targets from manifest artifacts for the shared matcher.
	var selectedTargets []policy.SelectedTarget
	for _, art := range manifest.Artifacts {
		for _, t := range art.Targets {
			selectedTargets = append(selectedTargets, policy.SelectedTarget{
				TargetGUID:             t.TargetGUID,
				UpdateImageIndex:       t.UpdateImageIndex,
				UpdateHardwareInstance: t.UpdateHardwareInstance,
			})
		}
	}

	// Sort anchor fingerprints for the shared matcher.
	anchorFPs := make([]string, len(manifest.AnchorFingerprints))
	copy(anchorFPs, manifest.AnchorFingerprints)
	slices.Sort(anchorFPs)

	ctx := policy.ApprovalContext{
		Profile:          manifest.Profile,
		ExpectedRole:     manifest.Mode,
		InstalledBuild:   manifest.InstalledBuild,
		BoardCompatible:  manifest.BoardCompatible,
		Carrier:          manifest.Carrier,
		SKU:              manifest.SKU,
		VerifierIdentity: manifest.VerifierIdentity,
		AnchorFPs:        anchorFPs,
		SelectedTargets:  selectedTargets,
		PolicyGUIDs:      collectPolicyGUIDs(manifest),
	}

	record, err := policy.DecodeAndMatchQualification(data, ctx, manifest.BootID)
	if err != nil {
		return nil, "", err
	}
	return record, computed, nil
}

// approvedOverlayRequirements verifies that each manifest overlay requirement has
// an exact matching approved binding in the independently loaded qualification
// record. The manifest is NOT an approval source; the qualification is.
func approvedOverlayRequirements(requirements []authOverlayWire, record *policy.ApprovalRecordRaw) (map[string]policy.AuthorizedOverlayBinding, error) {
	if len(requirements) == 0 {
		return nil, nil
	}
	if record == nil {
		return nil, errors.New("missing overlay approval record")
	}
	approved := make(map[string]policy.AuthorizedOverlayBinding, len(record.OverlayLocators))
	for _, locator := range record.OverlayLocators {
		if binding, valid := locator.Binding(); valid {
			if _, duplicate := approved[binding.Name]; duplicate {
				return nil, errors.New("ambiguous overlay approval")
			}
			approved[binding.Name] = binding
		}
	}
	selected := make(map[string]policy.AuthorizedOverlayBinding, len(requirements))
	for _, wire := range requirements {
		requirement, present := wire.toBinding()
		if !present {
			return nil, errors.New("overlay requirement missing required image index or revision")
		}
		binding, ok := approved[requirement.Name]
		if !ok || !binding.Matches(requirement) {
			return nil, errors.New("selected overlay does not match approval")
		}
		if _, duplicate := selected[requirement.Name]; duplicate {
			return nil, errors.New("duplicate selected overlay")
		}
		selected[requirement.Name] = binding
	}
	return selected, nil
}

// collectPolicyGUIDs extracts the unique target GUIDs from the manifest's
// artifact targets for use as the policy GUID set in context matching.
func collectPolicyGUIDs(manifest authInputManifest) []string {
	seen := make(map[string]bool)
	var guids []string
	for _, art := range manifest.Artifacts {
		for _, t := range art.Targets {
			if !seen[t.TargetGUID] {
				seen[t.TargetGUID] = true
				guids = append(guids, t.TargetGUID)
			}
		}
	}
	return guids
}

// matchTargets matches an FMP item (by formatted GUID) against the
// declared qualified targets for this artifact.
func matchTargets(targets []authTarget, guid string, item nvidia.FmpPayloadItem) []authTarget {
	var matched []authTarget
	for _, t := range targets {
		if t.TargetGUID == guid && t.UpdateImageIndex == item.UpdateImageIndex {
			if item.UpdateHardwareInstance == nil && t.UpdateHardwareInstance == nil {
				matched = append(matched, t)
			} else if item.UpdateHardwareInstance != nil && t.UpdateHardwareInstance != nil &&
				*item.UpdateHardwareInstance == *t.UpdateHardwareInstance {
				matched = append(matched, t)
			}
		}
	}
	return matched
}

// convertAuthError maps NVIDIA auth/budget errors to SelectionError.
func convertAuthError(err error) *nvidia.SelectionError {
	var authErr *nvidia.AuthError
	if errors.As(err, &authErr) {
		se := &nvidia.SelectionError{Reason: authErr.Reason}
		if authErr.ExceededBudget != "" {
			se.Limit = authErr.ExceededBudget
		}
		return se
	}
	var fmpErr *nvidia.FmpParseError
	if errors.As(err, &fmpErr) {
		se := &nvidia.SelectionError{Reason: "ResourceLimitExceeded"}
		if fmpErr.LimitID != "" {
			se.Limit = fmpErr.LimitID
		}
		return se
	}
	return &nvidia.SelectionError{Reason: "ArtifactUnauthenticated"}
}

// updaterBuildDigest returns a stable digest of the updater binary itself.
// This is used in the receipt to prove which exact native verifier was used.
func updaterBuildDigest() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(exe) // #nosec G304 -- own executable
	if err != nil {
		return ""
	}
	return policy.Hash(data)
}

// sortedKeys returns the sorted keys of a map[string]bool.
func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
