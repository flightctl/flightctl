package firmwarepolicy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// --- Types exported from Task 2 strict grammar ---

// ApprovalRecordRaw is the strict per-candidate record with presence-aware
// pointer fields. Factored from the original Task 2 implementation so both
// the agent coordinator and native CLI share one parser.
type ApprovalRecordRaw struct {
	Version            *int                      `json:"version"`
	Profile            string                    `json:"profile"`
	FmpRole            string                    `json:"fmpRole"`
	InstalledBuild     string                    `json:"installedBuild"`
	BoardCompatible    []string                  `json:"boardCompatible"`
	Carrier            string                    `json:"carrier"`
	SKU                string                    `json:"sku"`
	AnchorFingerprints []string                  `json:"anchorFingerprints"`
	VerifierIdentity   string                    `json:"verifierIdentity"`
	TargetMappings     []TargetMappingRaw        `json:"targetMappings"`
	OverlayLocators    []QualifiedOverlayLocator `json:"overlayLocators,omitempty"`
}

// TargetMappingRaw uses pointer fields so omitted/null is distinguishable
// from zero for numeric fields.
type TargetMappingRaw struct {
	TargetGUID             string  `json:"targetGUID"`
	UpdateImageIndex       *uint8  `json:"updateImageIndex"`
	UpdateHardwareInstance *uint64 `json:"updateHardwareInstance,omitempty"`
	RawVersion             *uint32 `json:"rawVersion"`
	BSPVersion             string  `json:"bspVersion"`
}

// QualifiedOverlayLocator identifies a capsule-contained overlay and binds it
// to the exact signed FMP item that contains the overlay bytes. MemberPath is
// a logical member identity inside the signed payload (not a filesystem path).
// PayloadRevision matches the FMP item's raw version. ExpectedDigest is the
// independently approved SHA-256 of the overlay bytes.
type QualifiedOverlayLocator struct {
	Name                   string  `json:"name,omitempty"`
	Component              string  `json:"component"`
	Format                 string  `json:"format"`
	CapsuleDigest          string  `json:"capsuleDigest,omitempty"`
	TargetGUID             string  `json:"targetGUID,omitempty"`
	UpdateImageIndex       *uint8  `json:"updateImageIndex,omitempty"`
	UpdateHardwareInstance *uint64 `json:"updateHardwareInstance,omitempty"`
	MemberPath             string  `json:"memberPath,omitempty"`
	PayloadRevision        *uint32 `json:"payloadRevision,omitempty"`
	ExpectedDigest         string  `json:"expectedDigest,omitempty"`
}

// AuthorizedOverlayBinding is the complete approved overlay tuple derived from
// an extended QualifiedOverlayLocator and independently mapped target.
// Used by both parent builder and native approval comparison.
type AuthorizedOverlayBinding struct {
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

var overlaySHA256 = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// MatchTarget compares the full FMP tuple, including hardware instance presence.
func (b AuthorizedOverlayBinding) MatchTarget(guid string, index uint8, hardware *uint64) bool {
	return b.TargetGUID == guid && b.UpdateImageIndex == index && sameOptionalHardware(b.UpdateHardwareInstance, hardware)
}

func sameOptionalHardware(a, b *uint64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// Matches compares all fields without comparing optional hardware pointer addresses.
func (b AuthorizedOverlayBinding) Matches(other AuthorizedOverlayBinding) bool {
	return b.MatchTarget(other.TargetGUID, other.UpdateImageIndex, other.UpdateHardwareInstance) &&
		b.Name == other.Name && b.Component == other.Component && b.CapsuleDigest == other.CapsuleDigest &&
		b.PayloadRevision == other.PayloadRevision && b.MemberPath == other.MemberPath &&
		b.Format == other.Format && b.ExpectedDigest == other.ExpectedDigest
}

func (l QualifiedOverlayLocator) legacy() bool {
	return l.Name == "" && l.CapsuleDigest == "" && l.TargetGUID == "" && l.UpdateImageIndex == nil &&
		l.UpdateHardwareInstance == nil && l.MemberPath == "" && l.PayloadRevision == nil && l.ExpectedDigest == ""
}

// Binding converts only complete, approved evidence. Legacy locators are not authorization.
func (l QualifiedOverlayLocator) Binding() (AuthorizedOverlayBinding, bool) {
	if strings.TrimSpace(l.Name) == "" || strings.TrimSpace(l.Component) == "" || strings.TrimSpace(l.Format) == "" ||
		strings.TrimSpace(l.TargetGUID) == "" || l.UpdateImageIndex == nil || l.PayloadRevision == nil ||
		!overlaySHA256.MatchString(l.CapsuleDigest) || !overlaySHA256.MatchString(l.ExpectedDigest) ||
		l.MemberPath == "." || len(l.MemberPath) > 4096 || !fs.ValidPath(l.MemberPath) || strings.ContainsAny(l.MemberPath, "\\\x00\r\n") {
		return AuthorizedOverlayBinding{}, false
	}
	return AuthorizedOverlayBinding{
		Name: l.Name, Component: l.Component, CapsuleDigest: l.CapsuleDigest, TargetGUID: l.TargetGUID,
		UpdateImageIndex: *l.UpdateImageIndex, UpdateHardwareInstance: l.UpdateHardwareInstance,
		PayloadRevision: *l.PayloadRevision, MemberPath: l.MemberPath, Format: l.Format, ExpectedDigest: l.ExpectedDigest,
	}, true
}

// QualifiedTargetMapping is the validated form with dereferenced required fields.
type QualifiedTargetMapping struct {
	TargetGUID             string  `json:"targetGUID"`
	UpdateImageIndex       uint8   `json:"updateImageIndex"`
	UpdateHardwareInstance *uint64 `json:"updateHardwareInstance,omitempty"`
	RawVersion             uint32  `json:"rawVersion"`
	BSPVersion             string  `json:"bspVersion"`
}

// SelectedTarget is a single expected FMP payload identity from the
// independently qualified selection.
type SelectedTarget struct {
	TargetGUID             string
	UpdateImageIndex       uint8
	UpdateHardwareInstance *uint64 // nil if not applicable; distinct from zero
}

// ApprovalContext carries independently observed platform values for context
// matching. Uses only primitive types so both agent and native can construct it.
type ApprovalContext struct {
	Profile          string
	ExpectedRole     string
	InstalledBuild   string
	BoardCompatible  []string
	Carrier          string
	SKU              string
	VerifierIdentity string
	AnchorFPs        []string // sorted anchor fingerprints from policy
	SelectedTargets  []SelectedTarget
	PolicyGUIDs      []string // resource GUIDs from policy
}

// --- Constants ---

const approvalRecordVersion = 1

// QualificationAPIVersion is the required apiVersion for the boot-scoped wrapper.
const QualificationAPIVersion = "flightctl.io/firmware-authentication/v1"

// --- Allowed key sets from Task 2 strict grammar ---

var (
	EnvelopeAllowedKeys = []string{"version", "candidates"}
	RecordAllowedKeys   = []string{"version", "profile", "fmpRole", "installedBuild",
		"boardCompatible", "carrier", "sku", "anchorFingerprints", "verifierIdentity",
		"targetMappings", "overlayLocators"}
	TargetMappingAllowedKeys = []string{"targetGUID", "updateImageIndex",
		"updateHardwareInstance", "rawVersion", "bspVersion"}
	OverlayLocatorAllowedKeys = []string{"name", "component", "format", "capsuleDigest", "targetGUID", "updateImageIndex", "updateHardwareInstance", "memberPath", "payloadRevision", "expectedDigest"}
)

// RequiredNonNull lists fields that must not be JSON null in a record.
var RequiredNonNull = map[string]bool{
	"version": true, "profile": true, "fmpRole": true, "installedBuild": true,
	"boardCompatible": true, "carrier": true, "sku": true,
	"anchorFingerprints": true, "verifierIdentity": true, "targetMappings": true,
}

// TargetRequiredNonNull lists fields that must not be null in a target mapping.
var TargetRequiredNonNull = map[string]bool{
	"targetGUID": true, "updateImageIndex": true, "rawVersion": true, "bspVersion": true,
}

// --- Strict parsing functions ---

// StrictParseObject parses a JSON object from data, enforcing exactly the
// allowed keys (no unknown, no duplicates) and rejecting null for required
// fields. Returns the field values as raw JSON.
func StrictParseObject(data []byte, allowedKeys []string, reqNonNull map[string]bool) (map[string]json.RawMessage, error) {
	allowed := make(map[string]bool, len(allowedKeys))
	for _, k := range allowedKeys {
		allowed[k] = true
	}

	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()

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

		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, fmt.Errorf("reading value for %q: %w", key, err)
		}

		if reqNonNull[key] && string(raw) == "null" {
			return nil, fmt.Errorf("field %q must not be null", key)
		}

		fields[key] = raw
	}

	t, err = dec.Token()
	if err != nil {
		return nil, fmt.Errorf("expected object end: %w", err)
	}
	if delim, ok := t.(json.Delim); !ok || delim != '}' {
		return nil, fmt.Errorf("expected '}', got %v", t)
	}

	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("trailing data after object")
	}

	for key := range reqNonNull {
		if _, ok := fields[key]; !ok {
			return nil, fmt.Errorf("required field %q is missing", key)
		}
	}

	return fields, nil
}

// StrictValidateTargetMappings validates each target mapping object.
func StrictValidateTargetMappings(raw json.RawMessage) error {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return fmt.Errorf("targetMappings is not an array: %w", err)
	}
	for i, item := range items {
		if _, err := StrictParseObject(item, TargetMappingAllowedKeys, TargetRequiredNonNull); err != nil {
			return fmt.Errorf("targetMappings[%d]: %w", i, err)
		}
	}
	return nil
}

// StrictValidateOverlayLocators validates each overlay locator object.
func StrictValidateOverlayLocators(raw json.RawMessage) error {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return fmt.Errorf("overlayLocators is not an array: %w", err)
	}
	for i, item := range items {
		fields, err := StrictParseObject(item, OverlayLocatorAllowedKeys, map[string]bool{"component": true, "format": true})
		if err != nil {
			return fmt.Errorf("overlayLocators[%d]: %w", i, err)
		}
		if len(fields) == 2 {
			continue
		}
		for _, key := range OverlayLocatorAllowedKeys {
			value, present := fields[key]
			if key == "updateHardwareInstance" && !present {
				continue
			}
			if !present || string(value) == "null" {
				return fmt.Errorf("overlayLocators[%d]: field %q missing or null", i, key)
			}
		}
	}
	return nil
}

// StrictValidateRecordNested runs strict field validation on a single candidate
// record's raw bytes: exact keys, no duplicates, null checks for required
// fields, and recursive validation of nested target/overlay arrays.
func StrictValidateRecordNested(data []byte) error {
	fields, err := StrictParseObject(data, RecordAllowedKeys, RequiredNonNull)
	if err != nil {
		return err
	}
	if tm, ok := fields["targetMappings"]; ok {
		if err := StrictValidateTargetMappings(tm); err != nil {
			return err
		}
	}
	if ol, ok := fields["overlayLocators"]; ok {
		if err := StrictValidateOverlayLocators(ol); err != nil {
			return err
		}
	}
	return nil
}

// --- Candidate extraction and decoding ---

// unionAllowedKeys is the union of envelope and record top-level keys.
var unionAllowedKeys = func() []string {
	seen := make(map[string]bool)
	var keys []string
	for _, k := range EnvelopeAllowedKeys {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for _, k := range RecordAllowedKeys {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	return keys
}()

// TrustPrerequisiteError wraps qualification/approval errors.
func TrustPrerequisiteError(msg string) error {
	return fmt.Errorf("TrustPrerequisiteMissing: %s", msg)
}

// ExtractCandidates returns the candidate record bytes from rawBytes.
// Classifies by exact "candidates" key presence after a single root parse.
func ExtractCandidates(rawBytes []byte) ([][]byte, error) {
	rootFields, err := StrictParseObject(rawBytes, unionAllowedKeys, nil)
	if err != nil {
		return nil, TrustPrerequisiteError(fmt.Sprintf("approval document: %v", err))
	}

	if rootFields["candidates"] != nil {
		if _, err := StrictParseObject(rawBytes, EnvelopeAllowedKeys, nil); err != nil {
			return nil, TrustPrerequisiteError(fmt.Sprintf("envelope has record fields: %v", err))
		}

		var version int
		if v, ok := rootFields["version"]; !ok || string(v) == "null" {
			return nil, TrustPrerequisiteError("envelope has no version")
		} else if err := json.Unmarshal(v, &version); err != nil {
			return nil, TrustPrerequisiteError(fmt.Sprintf("envelope version: %v", err))
		}
		if version != 1 {
			return nil, TrustPrerequisiteError("unsupported envelope version")
		}

		var candidates []json.RawMessage
		if err := json.Unmarshal(rootFields["candidates"], &candidates); err != nil {
			return nil, TrustPrerequisiteError(fmt.Sprintf("cannot decode candidates array: %v", err))
		}
		if len(candidates) == 0 {
			return nil, TrustPrerequisiteError("approval envelope has no candidates")
		}
		result := make([][]byte, len(candidates))
		for i, c := range candidates {
			if err := StrictValidateRecordNested([]byte(c)); err != nil {
				return nil, TrustPrerequisiteError(fmt.Sprintf("candidate %d: %v", i, err))
			}
			result[i] = []byte(c)
		}
		return result, nil
	}

	if _, err := StrictParseObject(rawBytes, RecordAllowedKeys, RequiredNonNull); err != nil {
		return nil, TrustPrerequisiteError(fmt.Sprintf("approval record: %v", err))
	}
	if err := StrictValidateRecordNested(rawBytes); err != nil {
		return nil, TrustPrerequisiteError(fmt.Sprintf("approval record: %v", err))
	}
	return [][]byte{rawBytes}, nil
}

// StrictDecodeRecord decodes a candidate record using presence-aware fields.
func StrictDecodeRecord(data []byte) (*ApprovalRecordRaw, error) {
	var rec ApprovalRecordRaw
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("cannot decode: %w", err)
	}
	if rec.Version == nil || *rec.Version != approvalRecordVersion {
		return nil, fmt.Errorf("unsupported version")
	}
	return &rec, nil
}

// ValidateRecordEvidence checks that a decoded record has complete, valid
// evidence. Called on EVERY candidate before context matching.
func ValidateRecordEvidence(rec *ApprovalRecordRaw) error {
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
	if len(rec.AnchorFingerprints) == 0 {
		return fmt.Errorf("no anchor fingerprints")
	}
	seenAnchors := make(map[string]bool, len(rec.AnchorFingerprints))
	for _, fp := range rec.AnchorFingerprints {
		if !IsHexSHA256(fp) {
			return fmt.Errorf("invalid anchor fingerprint %q", fp)
		}
		if seenAnchors[fp] {
			return fmt.Errorf("duplicate anchor fingerprint %q", fp)
		}
		seenAnchors[fp] = true
	}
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
	seenLegacy := make(map[string]bool)
	seenNames := make(map[string]bool)
	for _, locator := range rec.OverlayLocators {
		if locator.legacy() {
			if strings.TrimSpace(locator.Component) == "" || strings.TrimSpace(locator.Format) == "" || seenLegacy[locator.Component] {
				return errors.New("invalid legacy overlay locator")
			}
			seenLegacy[locator.Component] = true
			continue
		}
		binding, valid := locator.Binding()
		if !valid || seenNames[binding.Name] {
			return errors.New("invalid or duplicate approved overlay binding")
		}
		seenNames[binding.Name] = true
	}
	return nil
}

// DecodeAllCandidates strictly decodes every candidate and validates evidence.
func DecodeAllCandidates(candidates [][]byte) ([]ApprovalRecordRaw, error) {
	decoded := make([]ApprovalRecordRaw, len(candidates))
	for i, cdata := range candidates {
		rec, err := StrictDecodeRecord(cdata)
		if err != nil {
			return nil, fmt.Errorf("candidate %d: %w", i, err)
		}
		if err := ValidateRecordEvidence(rec); err != nil {
			return nil, fmt.Errorf("candidate %d: %w", i, err)
		}
		decoded[i] = *rec
	}
	return decoded, nil
}

// SelectByContext counts contextual matches among structurally valid decoded
// candidates. Requires exactly one match.
func SelectByContext(decoded []ApprovalRecordRaw, ctx ApprovalContext) (*ApprovalRecordRaw, error) {
	var matches []int
	for i := range decoded {
		if MatchesContext(&decoded[i], ctx) {
			matches = append(matches, i)
		}
	}
	switch len(matches) {
	case 0:
		return nil, TrustPrerequisiteError("no candidate matches the expected context")
	case 1:
		return &decoded[matches[0]], nil
	default:
		return nil, TrustPrerequisiteError(fmt.Sprintf(
			"%d candidates match the expected context; exactly one required", len(matches)))
	}
}

// MatchesContext checks if a decoded record matches all context fields.
func MatchesContext(rec *ApprovalRecordRaw, ctx ApprovalContext) bool {
	if rec.Profile != ctx.Profile || rec.Profile == "" {
		return false
	}
	if rec.FmpRole != ctx.ExpectedRole || rec.FmpRole == "" {
		return false
	}
	if rec.InstalledBuild != ctx.InstalledBuild || rec.InstalledBuild == "" {
		return false
	}
	if len(rec.BoardCompatible) == 0 || !slices.Equal(rec.BoardCompatible, ctx.BoardCompatible) {
		return false
	}
	if rec.Carrier == "" || rec.Carrier != ctx.Carrier {
		return false
	}
	if rec.SKU == "" || rec.SKU != ctx.SKU {
		return false
	}
	if ctx.Carrier == "" || ctx.SKU == "" {
		return false
	}
	if rec.VerifierIdentity == "" || rec.VerifierIdentity != ctx.VerifierIdentity {
		return false
	}
	bindingFPs := make([]string, len(rec.AnchorFingerprints))
	copy(bindingFPs, rec.AnchorFingerprints)
	sort.Strings(bindingFPs)
	ctxFPs := make([]string, len(ctx.AnchorFPs))
	copy(ctxFPs, ctx.AnchorFPs)
	sort.Strings(ctxFPs)
	if !slices.Equal(ctxFPs, bindingFPs) {
		return false
	}
	tm, err := ConvertTargetMappings(rec.TargetMappings)
	if err != nil {
		return false
	}
	if ValidateTargetSetEquality(tm, ctx.SelectedTargets, ctx.PolicyGUIDs) != nil {
		return false
	}
	return true
}

// ConvertTargetMappings validates presence-aware raw mappings and converts
// to the typed form.
func ConvertTargetMappings(raw []TargetMappingRaw) ([]QualifiedTargetMapping, error) {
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

// ValidateTargetSetEquality requires exact bijection between approved target
// mappings and selected targets.
func ValidateTargetSetEquality(mappings []QualifiedTargetMapping, selected []SelectedTarget, policyGUIDs []string) error {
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
			return TrustPrerequisiteError(fmt.Sprintf("approval target GUID %q not in policy expected GUIDs", tm.TargetGUID))
		}
		if tm.BSPVersion == "" {
			return TrustPrerequisiteError(fmt.Sprintf("approval target GUID %q has empty BSP version", tm.TargetGUID))
		}
		k := makeKey(tm.TargetGUID, tm.UpdateImageIndex, tm.UpdateHardwareInstance)
		if approved[k] {
			return TrustPrerequisiteError(fmt.Sprintf("duplicate target in approval: GUID %q index %d", tm.TargetGUID, tm.UpdateImageIndex))
		}
		approved[k] = true
	}

	selectedSet := make(map[targetKey]bool, len(selected))
	for _, sel := range selected {
		k := makeKey(sel.TargetGUID, sel.UpdateImageIndex, sel.UpdateHardwareInstance)
		selectedSet[k] = true
	}

	if len(approved) != len(selectedSet) {
		return TrustPrerequisiteError(fmt.Sprintf("approval has %d targets but %d selected", len(approved), len(selectedSet)))
	}
	for k := range selectedSet {
		if !approved[k] {
			return TrustPrerequisiteError(fmt.Sprintf("selected target GUID %q index %d not approved", k.guid, k.index))
		}
	}
	return nil
}

// IsHexSHA256 checks if s is a valid lowercase hex SHA-256 string.
func IsHexSHA256(s string) bool {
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

// --- Boot-scoped wrapper + qualification entry point ---

// qualificationWrapper is the boot-scoped qualification document.
type qualificationWrapper struct {
	APIVersion    string          `json:"apiVersion"`
	BootID        string          `json:"bootID"`
	Qualification json.RawMessage `json:"qualification"`
}

// DecodeAndMatchQualification strictly decodes a boot-scoped qualification
// document and matches it against the expected context using the same
// ExtractCandidates → DecodeAllCandidates → SelectByContext pipeline
// as the parent coordinator.
func DecodeAndMatchQualification(data []byte, ctx ApprovalContext, bootID string) (*ApprovalRecordRaw, error) {
	if len(data) == 0 {
		return nil, errors.New("empty qualification record")
	}

	var wrapper qualificationWrapper
	if err := json.Unmarshal(data, &wrapper); err != nil {
		return nil, fmt.Errorf("qualification wrapper: %w", err)
	}
	if wrapper.APIVersion != QualificationAPIVersion {
		return nil, fmt.Errorf("unsupported qualification apiVersion: %q", wrapper.APIVersion)
	}
	if wrapper.BootID == "" {
		return nil, errors.New("qualification has empty bootID")
	}
	if wrapper.BootID != bootID {
		return nil, fmt.Errorf("qualification bootID %q does not match expected %q", wrapper.BootID, bootID)
	}
	if len(wrapper.Qualification) == 0 {
		return nil, errors.New("qualification has empty inner record")
	}

	// Use the SAME strict pipeline as the parent coordinator.
	candidates, err := ExtractCandidates(wrapper.Qualification)
	if err != nil {
		return nil, fmt.Errorf("qualification inner: %w", err)
	}

	decoded, err := DecodeAllCandidates(candidates)
	if err != nil {
		return nil, fmt.Errorf("qualification: malformed candidate: %w", err)
	}

	selected, err := SelectByContext(decoded, ctx)
	if err != nil {
		return nil, err
	}

	return selected, nil
}
