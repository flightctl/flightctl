package nvidia

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/firmware"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/pkg/executer"
	"golang.org/x/sys/unix"
)

// RevalidationBudgets carries descriptor-declared budget limits.
type RevalidationBudgets struct {
	MaxCapsuleFiles   int
	MaxTotalBytes     int64
	MaxPerFileBytes   int64
	FmpLimits         FmpParseLimits
	CmsBudgets        BudgetLimits
	ScratchDir        string
	OpenSSLTimeoutSec int64
}

// OverlayBinding describes one expected overlay per capsule.
type OverlayBinding = policy.AuthorizedOverlayBinding

// OverlayMemberDesc is the bounded member description returned by a qualified
// overlay reader after extracting from CMS-verified authenticated payload bytes.
type OverlayMemberDesc struct {
	Name                    string
	SignedContainerRevision uint32
	MemberRevision          uint32
	MemberPath              string
	Offset                  int
	Length                  int
}

// OverlayMemberReader extracts overlay member descriptions from CMS-verified
// authenticated payload bytes. Each format has its own reader; unqualified
// formats have no reader and fail closed.
type OverlayMemberReader interface {
	ReadItem(authenticatedPayload []byte) (OverlayMemberDesc, error)
}

// VerifiedOverlayMember carries the sealed verified member identity and bytes.
type VerifiedOverlayMember struct {
	name     string
	digest   string
	revision uint32
	path     string
	data     []byte
}

// Name returns the overlay member name.
func (m *VerifiedOverlayMember) Name() string { return m.name }

// Digest returns the SHA-256 digest of the sealed member bytes.
func (m *VerifiedOverlayMember) Digest() string { return m.digest }

// Revision returns the signed container revision.
func (m *VerifiedOverlayMember) Revision() uint32 { return m.revision }

// Path returns the signed member path.
func (m *VerifiedOverlayMember) Path() string { return m.path }

// ReadMember copies the sealed member bytes into dst.
func (m *VerifiedOverlayMember) ReadMember(dst []byte) (int, error) {
	if m.data == nil {
		return 0, errors.New("member released")
	}
	if len(dst) < len(m.data) {
		return 0, fmt.Errorf("buffer too small: need %d, have %d", len(m.data), len(dst))
	}
	return copy(dst, m.data), nil
}

// Size returns the byte size of the sealed member.
func (m *VerifiedOverlayMember) Size() int { return len(m.data) }

type revalidationSnapshot struct {
	digest   string
	data     []byte
	overlays []VerifiedOverlayMember
}

// RevalidationResult holds verified immutable capsule snapshots.
type RevalidationResult struct {
	snapshots []revalidationSnapshot
	receipt   *RevalidationReceipt
	closed    bool
	mu        sync.Mutex
}

// RevalidationReceipt carries evidence from a successful re-verification.
type RevalidationReceipt struct {
	TrustContentFingerprint string
	QualificationDigest     string
	AnchorFingerprints      []string
	SignerFingerprints      []string
	CapsuleDigests          []string
}

func (r *RevalidationResult) SnapshotCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0
	}
	return len(r.snapshots)
}

func (r *RevalidationResult) ReadSnapshot(digest string, dst []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, errors.New("result is closed")
	}
	for i := range r.snapshots {
		if r.snapshots[i].digest == digest {
			if len(dst) < len(r.snapshots[i].data) {
				return 0, fmt.Errorf("buffer too small: need %d, have %d", len(r.snapshots[i].data), len(dst))
			}
			return copy(dst, r.snapshots[i].data), nil
		}
	}
	return 0, fmt.Errorf("snapshot %s not found", digest)
}

func (r *RevalidationResult) SnapshotSize(digest string) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, errors.New("result is closed")
	}
	for i := range r.snapshots {
		if r.snapshots[i].digest == digest {
			return int64(len(r.snapshots[i].data)), nil
		}
	}
	return 0, fmt.Errorf("snapshot %s not found", digest)
}

func (r *RevalidationResult) Receipt() *RevalidationReceipt {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	return r.receipt
}

func (r *RevalidationResult) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.closed = true
	for i := range r.snapshots {
		r.snapshots[i].data = nil
		for j := range r.snapshots[i].overlays {
			r.snapshots[i].overlays[j].data = nil
		}
	}
	r.snapshots = nil
	r.receipt = nil
}

type revalidationOpts struct {
	cmdExec executer.Executer
}

// RevalidateAuthorization performs full re-verification of frozen capsule files
// against the owner-created retained ExpectedAuthContext, independently loaded
// current qualification/trust, and protected file access via ParseFmpCapsule →
// AdaptSignedData → VerifyCMS.
//
// Intentional boundary: EDM-6597 owns calling after-hooks and consuming
// snapshots for apply. This helper only produces verified read-only snapshots.
func RevalidateAuthorization(
	authCtx *firmware.ExpectedAuthContext,
	rw fileio.ReadWriter,
	qualInput firmware.AuthQualificationInput,
	budgets RevalidationBudgets,
	artifactAnchor fileio.Anchor,
	overlays map[string]OverlayBinding,
	overlayReaders map[string]OverlayMemberReader,
	opts ...func(*revalidationOpts),
) (*RevalidationResult, error) {
	ro := revalidationOpts{cmdExec: executer.NewCommonExecuter()}
	for _, o := range opts {
		o(&ro)
	}
	prereq, err := validateRevalidationPrereqs(authCtx, rw, qualInput, budgets, overlays, artifactAnchor)
	if err != nil {
		return nil, err
	}
	result, execErr := executeRevalidation(prereq, authCtx, budgets, artifactAnchor, overlays, overlayReaders, ro)
	if prereq.cleanup != nil {
		prereq.cleanup()
	}
	return result, execErr
}

// revalPrereqs holds validated prerequisite state for revalidation.
type revalPrereqs struct {
	denied              map[string]bool
	deniedList          []string
	anchors             []revalAnchorEntry
	opensslFile         *os.File // sealed descriptor-backed verifier binary
	verifierMode        string
	digests             []string
	trustFingerprint    string
	qualificationDigest string
	cleanup             func() // releases sealed verifier file
}

func validateRevalidationPrereqs(
	authCtx *firmware.ExpectedAuthContext,
	rw fileio.ReadWriter,
	qualInput firmware.AuthQualificationInput,
	budgets RevalidationBudgets,
	overlays map[string]OverlayBinding,
	artifactAnchor fileio.Anchor,
) (*revalPrereqs, error) {
	if authCtx == nil || authCtx.AttemptID() == "" || artifactAnchor == nil {
		return nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	// The caller-supplied overlay map must cover every independently approved
	// overlay exactly. A selected overlay without a binding would otherwise be
	// silently skipped; an extra binding has no approval to verify against.
	if !overlayBindingsComplete(authCtx.ExpectedOverlays(), overlays) {
		return nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	if qualInput.Observed.Build != authCtx.InstalledBuild() {
		return nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	if authCtx.BoardEvidence() != "" && revalBoardEvidence(qualInput.Observed) != authCtx.BoardEvidence() {
		return nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	if authCtx.Carrier() != "" && qualInput.Observed.Carrier != authCtx.Carrier() {
		return nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	if authCtx.SKU() != "" && qualInput.Observed.SKU != authCtx.SKU() {
		return nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	qualResult, err := firmware.LoadAuthQualification(rw, qualInput)
	if err != nil {
		return nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	pol := qualResult.Policy
	denied := make(map[string]bool, len(pol.DeniedCerts))
	for _, d := range pol.DeniedCerts {
		if d.Fingerprint != "" {
			denied[d.Fingerprint] = true
		}
	}
	deniedList := make([]string, 0, len(denied))
	for fp := range denied {
		deniedList = append(deniedList, fp)
	}
	var anchors []revalAnchorEntry
	for _, a := range pol.FmpAnchors {
		if a.Fingerprint == "" || denied[a.Fingerprint] {
			continue
		}
		if der := a.DERBytes(); len(der) > 0 {
			anchors = append(anchors, revalAnchorEntry{fp: a.Fingerprint, der: der})
		}
	}
	if len(anchors) == 0 {
		return nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	opensslFile, verifierMode, verCleanup, verErr := validateQualifiedVerifier(rw, pol.VerifierMode, authCtx.VerifierIdentity(), budgets.ScratchDir)
	if verErr != nil {
		return nil, verErr
	}
	digests := authCtx.CapsuleDigests()
	sort.Strings(digests)
	if len(digests) == 0 {
		return nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	if budgets.MaxCapsuleFiles > 0 && len(digests) > budgets.MaxCapsuleFiles {
		return nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	return &revalPrereqs{
		denied: denied, deniedList: deniedList, anchors: anchors,
		opensslFile: opensslFile, verifierMode: verifierMode,
		digests:             digests,
		trustFingerprint:    pol.ContentFingerprint,
		qualificationDigest: qualResult.QualificationDigest,
		cleanup:             verCleanup,
	}, nil
}

func executeRevalidation(
	prereq *revalPrereqs,
	authCtx *firmware.ExpectedAuthContext,
	budgets RevalidationBudgets,
	artifactAnchor fileio.Anchor,
	overlays map[string]OverlayBinding,
	overlayReaders map[string]OverlayMemberReader,
	ro revalidationOpts,
) (*RevalidationResult, error) {
	digests := prereq.digests
	denied := prereq.denied

	// Open, read, verify each capsule with real CMS.
	var snapshots []revalidationSnapshot
	var openFiles []fileio.File
	allAnchors := make(map[string]bool)
	allSigners := make(map[string]bool)
	var totalBytes int64

	cleanup := func() {
		for i := range snapshots {
			snapshots[i].data = nil
			for j := range snapshots[i].overlays {
				snapshots[i].overlays[j].data = nil
			}
		}
		snapshots = nil
		for _, f := range openFiles {
			f.Close()
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(),
		time.Duration(budgets.OpenSSLTimeoutSec+30)*time.Second)
	defer cancel()

	seen := make(map[string]bool, len(digests))
	for _, digest := range digests {
		if seen[digest] {
			cleanup()
			return nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
		}
		seen[digest] = true

		buf, capsule, f, readErr := readAndParseCapsule(digest, artifactAnchor, budgets, &totalBytes)
		if f != nil {
			openFiles = append(openFiles, f)
		}
		if readErr != nil {
			cleanup()
			return nil, readErr
		}

		// CMS-verify each item under current trust/deny using sealed descriptor.
		if err := verifyCapsuleCMS(ctx, capsule, prereq, budgets, ro.cmdExec, denied, allAnchors, allSigners); err != nil {
			cleanup()
			return nil, err
		}
		// Match payload identities against expectation including BSP version.
		expectedSet, ok := authCtx.ExpectedPayloads(digest)
		if !ok {
			cleanup()
			return nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
		}
		if err := matchFmpPayloadIdentities(capsule, expectedSet); err != nil {
			cleanup()
			return nil, err
		}

		// Verify required overlays for this capsule.
		sealedOverlays, overlayErr := verifyCapsuleOverlays(digest, capsule, overlays, overlayReaders, authCtx)
		if overlayErr != nil {
			cleanup()
			return nil, overlayErr
		}

		snapshots = append(snapshots, revalidationSnapshot{digest: digest, data: buf, overlays: sealedOverlays})
	}

	// Close all opened files.
	for _, f := range openFiles {
		f.Close()
	}
	openFiles = nil

	// Complete set.
	if len(snapshots) != len(digests) {
		cleanup()
		return nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}

	anchorList := sortedKeys(allAnchors)
	signerList := sortedKeys(allSigners)

	return &RevalidationResult{
		snapshots: snapshots,
		receipt: &RevalidationReceipt{
			TrustContentFingerprint: prereq.trustFingerprint,
			QualificationDigest:     prereq.qualificationDigest,
			AnchorFingerprints:      anchorList,
			SignerFingerprints:      signerList,
			CapsuleDigests:          digests,
		},
	}, nil
}

type revalAnchorEntry struct {
	fp  string
	der []byte
}

func matchAnchorFromAdapted(certFPs []string, anchors []revalAnchorEntry, denied map[string]bool) ([]byte, string, error) {
	for _, a := range anchors {
		if denied[a.fp] {
			continue
		}
		for _, certFP := range certFPs {
			if certFP == a.fp {
				return a.der, a.fp, nil
			}
		}
	}
	return nil, "", errors.New("no matching anchor")
}

func matchFmpPayloadIdentities(capsule *FmpCapsule, expected firmware.ExpectedPayloadSet) error {
	if len(capsule.Items) != len(expected.Payloads) {
		return &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	type key struct {
		guid  string
		index uint8
		hwNil bool
		hw    uint64
	}
	mk := func(guid string, idx uint8, hw *uint64) key {
		k := key{guid: guid, index: idx}
		if hw == nil {
			k.hwNil = true
		} else {
			k.hw = *hw
		}
		return k
	}
	expectedKeys := make(map[key]bool, len(expected.Payloads))
	for _, p := range expected.Payloads {
		k := mk(p.TargetGUID, p.UpdateImageIndex, p.UpdateHardwareInstance)
		if expectedKeys[k] {
			return &SelectionError{Reason: "TrustPrerequisiteMissing"}
		}
		expectedKeys[k] = true
	}
	for _, item := range capsule.Items {
		k := mk(FormatGUID(item.TargetGUID), item.UpdateImageIndex, item.UpdateHardwareInstance)
		if !expectedKeys[k] {
			return &SelectionError{Reason: "TrustPrerequisiteMissing"}
		}
		delete(expectedKeys, k)
	}
	if len(expectedKeys) != 0 {
		return &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	return nil
}

func computeDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func readAndParseCapsule(digest string, anchor fileio.Anchor, budgets RevalidationBudgets, totalBytes *int64) ([]byte, *FmpCapsule, fileio.File, error) {
	hexDigest := digest[len("sha256:"):]
	if len(hexDigest) != 64 {
		return nil, nil, nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	f, err := anchor.OpenFile(hexDigest + ".cap")
	if err != nil {
		return nil, nil, nil, &SelectionError{Reason: "ArtifactUnavailable"}
	}
	preInfo, err := f.Stat()
	if err != nil || preInfo.Type != 0 || preInfo.Nlink != 1 || preInfo.Size <= 0 {
		return nil, nil, f, &SelectionError{Reason: "ArtifactUnavailable"}
	}
	size := preInfo.Size
	if budgets.MaxPerFileBytes > 0 && size > budgets.MaxPerFileBytes {
		return nil, nil, f, &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	if budgets.MaxTotalBytes > 0 {
		if *totalBytes > math.MaxInt64-size || *totalBytes+size > budgets.MaxTotalBytes {
			return nil, nil, f, &SelectionError{Reason: "TrustPrerequisiteMissing"}
		}
	}
	*totalBytes += size
	buf := make([]byte, size)
	n, readErr := f.ReadAt(buf, 0)
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return nil, nil, f, &SelectionError{Reason: "ArtifactUnavailable"}
	}
	if int64(n) != size {
		return nil, nil, f, &SelectionError{Reason: "ArtifactDigestMismatch"}
	}
	postInfo, err := f.Stat()
	if err != nil || postInfo.Size != preInfo.Size || postInfo.Ino != preInfo.Ino || postInfo.Dev != preInfo.Dev {
		return nil, nil, f, &SelectionError{Reason: "ArtifactDigestMismatch"}
	}
	if computeDigest(buf) != digest {
		return nil, nil, f, &SelectionError{Reason: "ArtifactDigestMismatch"}
	}
	capsule, parseErr := ParseFmpCapsule(newBytesReaderAt(buf), size, budgets.FmpLimits)
	if parseErr != nil || len(capsule.Items) == 0 {
		return nil, nil, f, &SelectionError{Reason: "ArtifactUnauthenticated"}
	}
	return buf, capsule, f, nil
}

func verifyCapsuleOverlays(digest string, capsule *FmpCapsule, overlays map[string]OverlayBinding, readers map[string]OverlayMemberReader, authCtx *firmware.ExpectedAuthContext) ([]VerifiedOverlayMember, error) {
	var sealed []VerifiedOverlayMember
	for name, binding := range overlays {
		if binding.CapsuleDigest != digest {
			continue
		}
		reader, hasReader := readers[binding.Format]
		if !hasReader || reader == nil {
			return nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
		}
		if binding.MemberPath == "" || binding.Format == "" || binding.ExpectedDigest == "" {
			return nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
		}
		var matchedPayload []byte
		matchCount := 0
		for _, item := range capsule.Items {
			if binding.MatchTarget(FormatGUID(item.TargetGUID), item.UpdateImageIndex, item.UpdateHardwareInstance) {
				matchedPayload = item.AuthenticatedPayload
				matchCount++
			}
		}
		if matchCount != 1 || matchedPayload == nil {
			return nil, &SelectionError{Reason: "ArtifactUnauthenticated"}
		}
		desc, readErr := reader.ReadItem(matchedPayload)
		if readErr != nil {
			return nil, &SelectionError{Reason: "ArtifactUnauthenticated"}
		}
		if desc.Offset < 0 || desc.Length <= 0 || desc.Offset > len(matchedPayload) || desc.Length > len(matchedPayload)-desc.Offset {
			return nil, &SelectionError{Reason: "ArtifactUnauthenticated"}
		}
		if desc.Name != name || desc.MemberPath != binding.MemberPath || desc.SignedContainerRevision != binding.PayloadRevision {
			return nil, &SelectionError{Reason: "ArtifactUnauthenticated"}
		}
		if desc.MemberRevision != desc.SignedContainerRevision {
			return nil, &SelectionError{Reason: "ArtifactUnauthenticated"}
		}
		memberCopy := make([]byte, desc.Length)
		copy(memberCopy, matchedPayload[desc.Offset:desc.Offset+desc.Length])
		memberSum := sha256.Sum256(memberCopy)
		memberDigest := "sha256:" + hex.EncodeToString(memberSum[:])
		if memberDigest != binding.ExpectedDigest {
			return nil, &SelectionError{Reason: "ArtifactDigestMismatch"}
		}
		// Required overlay must have matching receipt evidence; missing entry
		// fails closed with TrustPrerequisiteMissing.
		if err := verifyOverlayEvidence(authCtx, name, digest, memberDigest, desc, binding); err != nil {
			return nil, err
		}
		sealed = append(sealed, VerifiedOverlayMember{
			name: name, digest: memberDigest, revision: desc.SignedContainerRevision,
			path: desc.MemberPath, data: memberCopy,
		})
	}
	return sealed, nil
}

// overlayBindingsEqual reports whether a caller-supplied overlay binding
// carries exactly the independently approved expected identity. Fields that
// verification consumes are all compared; the map key supplies the name.
func overlayBindingsEqual(got OverlayBinding, want firmware.ExpectedOverlayBinding) bool {
	if got.Component != want.Component || got.CapsuleDigest != want.CapsuleDigest ||
		got.TargetGUID != want.TargetGUID || got.UpdateImageIndex != want.UpdateImageIndex ||
		got.PayloadRevision != want.PayloadRevision || got.MemberPath != want.MemberPath ||
		got.Format != want.Format || got.ExpectedDigest != want.ExpectedDigest {
		return false
	}
	if (got.UpdateHardwareInstance == nil) != (want.UpdateHardwareInstance == nil) {
		return false
	}
	return got.UpdateHardwareInstance == nil || *got.UpdateHardwareInstance == *want.UpdateHardwareInstance
}

// overlayBindingsComplete reports whether the caller-supplied map carries an
// exact binding for every expected overlay and nothing else.
func overlayBindingsComplete(expected []firmware.ExpectedOverlayBinding, got map[string]OverlayBinding) bool {
	if len(got) != len(expected) {
		return false
	}
	for _, want := range expected {
		binding, ok := got[want.Name]
		if !ok || !overlayBindingsEqual(binding, want) {
			return false
		}
	}
	return true
}

// verifyOverlayEvidence checks that the required overlay has matching receipt
// evidence with triple-digest (sealed = receipt = approved) and full field equality.
func verifyOverlayEvidence(authCtx *firmware.ExpectedAuthContext, name, digest, memberDigest string, desc OverlayMemberDesc, binding OverlayBinding) error {
	ev, ok := authCtx.OverlayEvidence(name)
	if !ok {
		return &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	// Triple-digest: sealed member = receipt evidence = approved binding.
	if ev.MemberDigest != memberDigest || ev.MemberDigest != binding.ExpectedDigest {
		return &SelectionError{Reason: "ArtifactDigestMismatch"}
	}
	if ev.SignedRevision != desc.SignedContainerRevision || ev.SignedRevision != binding.PayloadRevision {
		return &SelectionError{Reason: "ArtifactDigestMismatch"}
	}
	if ev.MemberPath != desc.MemberPath || ev.Component != binding.Component ||
		ev.CapsuleDigest != digest || ev.TargetGUID != binding.TargetGUID ||
		ev.ImageIndex != binding.UpdateImageIndex {
		return &SelectionError{Reason: "ArtifactDigestMismatch"}
	}
	if (ev.UpdateHardwareInstance == nil) != (binding.UpdateHardwareInstance == nil) {
		return &SelectionError{Reason: "ArtifactDigestMismatch"}
	}
	if ev.UpdateHardwareInstance != nil && binding.UpdateHardwareInstance != nil &&
		*ev.UpdateHardwareInstance != *binding.UpdateHardwareInstance {
		return &SelectionError{Reason: "ArtifactDigestMismatch"}
	}
	return nil
}

func verifyCapsuleCMS(ctx context.Context, capsule *FmpCapsule, prereq *revalPrereqs, budgets RevalidationBudgets, cmdExec executer.Executer, denied map[string]bool, allAnchors, allSigners map[string]bool) error {
	for _, item := range capsule.Items {
		adapted, adaptErr := AdaptSignedData(item.PKCS7Bytes, budgets.CmsBudgets, prereq.deniedList)
		if adaptErr != nil {
			return &SelectionError{Reason: "ArtifactUnauthenticated"}
		}
		anchorDER, anchorFP, anchorErr := matchAnchorFromAdapted(adapted.CertFingerprints, prereq.anchors, denied)
		if anchorErr != nil {
			return &SelectionError{Reason: "ArtifactUnauthenticated"}
		}
		cmsInput := CmsVerifyInput{
			Mode: prereq.verifierMode, SignatureDER: adapted.DER,
			Payload: item.AuthenticatedPayload, MonotonicCount: item.MonotonicCount,
			AnchorDER: anchorDER, ScratchDir: budgets.ScratchDir,
			TimeoutSec: budgets.OpenSSLTimeoutSec, Budgets: budgets.CmsBudgets,
			OpenSSLFile: prereq.opensslFile,
		}
		result, cmsErr := VerifyCMS(ctx, cmsInput, cmdExec)
		if cmsErr != nil || !result.Verified {
			return &SelectionError{Reason: "ArtifactUnauthenticated"}
		}
		for _, sfp := range result.SignerFingerprints {
			if denied[sfp] {
				return &SelectionError{Reason: "ArtifactUnauthenticated"}
			}
		}
		allAnchors[anchorFP] = true
		for _, sfp := range result.SignerFingerprints {
			allSigners[sfp] = true
		}
	}
	return nil
}

func validateQualifiedVerifier(rw fileio.ReadWriter, verifierMode, expectedID, scratchDir string) (*os.File, string, func(), error) {
	if verifierMode == "" || expectedID == "" {
		return nil, "", nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	// Single observation: open once through trusted root, hash and read bytes
	// from the same open in one pass. No double read or reopen.
	currentID, verBytes, member, err := firmware.ReadVerifierForExec(rw, verifierMode)
	if err != nil || len(verBytes) == 0 {
		return nil, "", nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	if currentID == "" || currentID != expectedID {
		return nil, "", nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}

	// Create a kernel-enforced immutable anonymous descriptor (memfd) from
	// the one protected read. No pathname is created or reopened.
	sealedFile, err := sealVerifierDescriptor(verBytes, member)
	if err != nil {
		return nil, "", nil, &SelectionError{Reason: "TrustPrerequisiteMissing"}
	}
	cleanup := func() { sealedFile.Close() }
	return sealedFile, verifierMode, cleanup, nil
}

// sealVerifierDescriptor writes the verified bytes to a private anonymous
// memory-backed descriptor (memfd_create), applies kernel seals to prevent
// write/grow/shrink/future-seal changes, then verifies the final sealed
// content's hash matches the admitted member digest and expected extent.
func sealVerifierDescriptor(verBytes []byte, member firmware.AuthStagedMember) (*os.File, error) {
	fd, err := unix.MemfdCreate("flightctl-verifier", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		return nil, fmt.Errorf("memfd_create: %w", err)
	}
	f := os.NewFile(uintptr(fd), "verifier-sealed")
	if f == nil {
		unix.Close(fd)
		return nil, errors.New("os.NewFile returned nil for memfd")
	}

	// Write exactly the verified bytes.
	n, err := f.Write(verBytes)
	if err != nil || n != len(verBytes) {
		f.Close()
		return nil, fmt.Errorf("memfd write: wrote %d of %d: %w", n, len(verBytes), err)
	}

	// Apply kernel seals: immutable content, no future seal changes.
	seals := uintptr(unix.F_SEAL_WRITE | unix.F_SEAL_GROW | unix.F_SEAL_SHRINK | unix.F_SEAL_SEAL)
	if _, _, errno := syscall.Syscall(unix.SYS_FCNTL, uintptr(fd), unix.F_ADD_SEALS, seals); errno != 0 {
		f.Close()
		return nil, fmt.Errorf("memfd seal: %w", errno)
	}

	// Verify seals were applied.
	got, _, errno := syscall.Syscall(unix.SYS_FCNTL, uintptr(fd), unix.F_GET_SEALS, 0)
	if errno != 0 || got&seals != seals {
		f.Close()
		return nil, fmt.Errorf("memfd seal verification failed: got %d, want %d", got, seals)
	}

	// Seek to start and measure hash from the final sealed descriptor.
	if _, err := f.Seek(0, 0); err != nil {
		f.Close()
		return nil, fmt.Errorf("memfd seek: %w", err)
	}
	h := sha256.New()
	written, err := io.Copy(h, f)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("memfd hash read: %w", err)
	}

	// Compare sealed content hash with admitted member digest and extent.
	sealedDigest := hex.EncodeToString(h.Sum(nil))
	if sealedDigest != member.Digest {
		f.Close()
		return nil, fmt.Errorf("sealed descriptor digest %s does not match admitted %s", sealedDigest, member.Digest)
	}
	if written != member.Size {
		f.Close()
		return nil, fmt.Errorf("sealed descriptor size %d does not match admitted %d", written, member.Size)
	}

	// Seek to start for exec.
	if _, err := f.Seek(0, 0); err != nil {
		f.Close()
		return nil, fmt.Errorf("memfd final seek: %w", err)
	}
	return f, nil
}

func revalBoardEvidence(obs firmware.InstalledIdentityObservation) string {
	if obs.Carrier != "" {
		return obs.Carrier
	}
	if len(obs.BoardCompatible) > 0 {
		return obs.BoardCompatible[0]
	}
	return ""
}

type bytesReaderAt struct{ data []byte }

func newBytesReaderAt(data []byte) *bytesReaderAt { return &bytesReaderAt{data: data} }

func (r *bytesReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= int64(len(r.data)) {
		return 0, io.EOF
	}
	n := copy(p, r.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
