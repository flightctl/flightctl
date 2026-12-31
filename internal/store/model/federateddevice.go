package model

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
)

// FederatedDevice is the flattened, self-contained projection of a device in
// the all_devices inventory. It deliberately has no foreign keys: a row must
// survive independently of local devices, fleets, catalogs, repositories, and
// organizations so that a parent can keep showing a child device even when the
// referenced objects do not exist locally.
//
// The primary key is (org_id, fingerprint). Within one organization a device
// reported by several instances has exactly one row.
type FederatedDevice struct {
	OrgID uuid.UUID `gorm:"type:uuid;primaryKey;index:,composite:org_source_instance,priority:1;index:,composite:org_name,priority:1" selector:"metadata.orgid,hidden,private"`

	// Fingerprint is the device identity derived from its public key.
	Fingerprint string `gorm:"primaryKey" selector:"metadata.fingerprint"`

	// Name is the device name on the source instance. It equals the
	// fingerprint for a default agent identity.
	Name string `gorm:"index:,composite:org_name,priority:2" selector:"metadata.name"`

	// SourceInstance is the identity of the instance that owns the device.
	SourceInstance string `gorm:"index:,composite:org_source_instance,priority:2" selector:"metadata.instance"`

	// SourceOrg is the organization of the device on the source instance.
	SourceOrg string `selector:"metadata.sourceOrganization"`

	// IsLocal is true for devices of this instance.
	IsLocal bool `selector:"metadata.isLocal"`

	// Labels are the device labels.
	Labels JSONMap[string, string] `gorm:"type:jsonb" selector:"metadata.labels,hidden,private"`

	// Status is the last reported device status, stored as received.
	Status *JSONField[json.RawMessage] `gorm:"type:jsonb"`

	// FleetRef is the flattened fleet association, stored as received.
	FleetRef *JSONField[json.RawMessage] `gorm:"type:jsonb"`

	// CatalogRefs is the array of flattened catalog item display records.
	CatalogRefs *JSONField[json.RawMessage] `gorm:"type:jsonb"`

	// RepositoryRefs is the array of sanitized repository display records.
	RepositoryRefs *JSONField[json.RawMessage] `gorm:"type:jsonb"`

	// LastReceivedAt is when the parent last received this device from its
	// source.
	LastReceivedAt time.Time `selector:"metadata.lastReceivedAt"`

	CreatedAt time.Time `selector:"metadata.creationTimestamp"`
	UpdatedAt time.Time
}

// TableName keeps the federated inventory physically separate from the local
// devices table.
func (FederatedDevice) TableName() string {
	return "all_devices"
}

// Validate checks the identity and required projection fields of a federated
// device. It intentionally does not resolve references. Reference records are
// checked against the projection allowlist: credential material, rendered
// configuration, and unsanitized repository URLs are refused.
func (d *FederatedDevice) Validate() error {
	if d == nil {
		return fmt.Errorf("federated device must not be nil")
	}
	if d.OrgID == uuid.Nil {
		return fmt.Errorf("org_id is required")
	}
	if strings.TrimSpace(d.Fingerprint) == "" {
		return fmt.Errorf("fingerprint is required")
	}
	if strings.TrimSpace(d.Name) == "" {
		return fmt.Errorf("name is required")
	}
	if strings.TrimSpace(d.SourceInstance) == "" {
		return fmt.Errorf("source_instance is required")
	}
	if strings.TrimSpace(d.SourceOrg) == "" {
		return fmt.Errorf("source_org is required")
	}
	if err := validateRawJSON("status", d.Status); err != nil {
		return err
	}
	if err := validateStatusPayload(d.Status); err != nil {
		return err
	}
	if err := validateReferencePayload("fleet_ref", d.FleetRef, referenceFleet); err != nil {
		return err
	}
	if err := validateReferencePayload("catalog_refs", d.CatalogRefs, referenceCatalogItems); err != nil {
		return err
	}
	if err := validateReferencePayload("repository_refs", d.RepositoryRefs, referenceRepositories); err != nil {
		return err
	}
	return nil
}

func validateRawJSON(field string, value *JSONField[json.RawMessage]) error {
	if value == nil || len(value.Data) == 0 {
		return nil
	}
	if !json.Valid(value.Data) {
		return fmt.Errorf("%s must contain valid JSON", field)
	}
	return nil
}

type referencePayloadKind int

const (
	referenceFleet referencePayloadKind = iota
	referenceCatalogItems
	referenceRepositories
)

// forbiddenProjectionKeyParts are normalized key fragments that must never
// appear in an allowlisted reference record. Unknown non-sensitive fields are
// allowed so a newer child can add display data without breaking an older
// parent.
var forbiddenProjectionKeyParts = []string{
	"password",
	"passwd",
	"passphrase",
	"privatekey",
	"secret",
	"credential",
	"token",
	"encrypted",
	"apikey",
	"accesskey",
	"sshkey",
	"tlskey",
	"tlscrt",
	"cacrt",
	"certificate",
	"username",
	"signature",
	"renderedconfig",
	"renderedapplication",
}

// forbiddenStatusKeyParts is narrower than the reference list because device
// status legitimately carries non-secret fields such as enrollmentCredential.
var forbiddenStatusKeyParts = []string{
	"password",
	"passwd",
	"passphrase",
	"privatekey",
	"secret",
	"token",
	"encrypted",
	"apikey",
	"accesskey",
	"sshkey",
	"tlskey",
	"tlscrt",
	"cacrt",
	"renderedconfig",
	"renderedapplication",
}

func normalizeProjectionKey(key string) string {
	key = strings.ToLower(strings.TrimSpace(key))
	return strings.NewReplacer("_", "", "-", "", ".", "", " ", "").Replace(key)
}

func containsKeyPart(normalized string, parts []string) bool {
	for _, part := range parts {
		if strings.Contains(normalized, part) {
			return true
		}
	}
	return false
}

func isForbiddenProjectionKey(key string) bool {
	normalized := normalizeProjectionKey(key)
	if normalized == "" {
		return false
	}
	switch normalized {
	case "auth", "authorization", "bearer", "cookie", "session", "jwt", "sig", "sas", "key":
		return true
	}
	return containsKeyPart(normalized, forbiddenProjectionKeyParts)
}

func isForbiddenStatusKey(key string) bool {
	normalized := normalizeProjectionKey(key)
	if normalized == "" {
		return false
	}
	if normalized == "spec" {
		return true
	}
	return containsKeyPart(normalized, forbiddenStatusKeyParts)
}

// rejectForbiddenProjectionKeys walks a decoded JSON value and refuses any
// credential-bearing field. Error messages name the field only; they never
// include the rejected value.
func rejectForbiddenProjectionKeys(path string, value any) error {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			if isForbiddenProjectionKey(key) {
				return fmt.Errorf("%s contains forbidden field %q", path, key)
			}
			if text, ok := child.(string); ok {
				normalized := normalizeProjectionKey(key)
				if (strings.HasSuffix(normalized, "url") || strings.HasSuffix(normalized, "uri")) && URLContainsCredentials(text) {
					return fmt.Errorf("%s contains an unsanitized URL in %q", path, key)
				}
			}
			if err := rejectForbiddenProjectionKeys(path+"."+key, child); err != nil {
				return err
			}
		}
	case []any:
		for i, child := range typed {
			if err := rejectForbiddenProjectionKeys(fmt.Sprintf("%s[%d]", path, i), child); err != nil {
				return err
			}
		}
	}
	return nil
}

func decodeJSON(field string, value *JSONField[json.RawMessage]) (any, error) {
	if value == nil || len(value.Data) == 0 {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(value.Data))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return nil, fmt.Errorf("%s must contain valid JSON", field)
	}
	return decoded, nil
}

func validateStatusPayload(status *JSONField[json.RawMessage]) error {
	decoded, err := decodeJSON("status", status)
	if err != nil || decoded == nil {
		return err
	}
	// Status is stored as reported, including free-form system information.
	// Only top-level fields are checked so custom system-info keys cannot
	// cause a false refusal. Nested credential material is not part of the
	// flattened allowlist and is rejected when it appears in a reference.
	object, ok := decoded.(map[string]any)
	if !ok {
		return nil
	}
	for key := range object {
		if isForbiddenStatusKey(key) {
			return fmt.Errorf("status contains forbidden field %q", key)
		}
	}
	return nil
}

func validateReferencePayload(field string, value *JSONField[json.RawMessage], kind referencePayloadKind) error {
	decoded, err := decodeJSON(field, value)
	if err != nil || decoded == nil {
		return err
	}
	if err := rejectForbiddenProjectionKeys(field, decoded); err != nil {
		return err
	}

	switch kind {
	case referenceFleet:
		if _, ok := decoded.(map[string]any); !ok {
			return fmt.Errorf("%s must be a JSON object", field)
		}
	case referenceCatalogItems:
		items, ok := decoded.([]any)
		if !ok {
			return fmt.Errorf("%s must be a JSON array", field)
		}
		for i, item := range items {
			if _, ok := item.(map[string]any); !ok {
				return fmt.Errorf("%s[%d] must be a JSON object", field, i)
			}
		}
	case referenceRepositories:
		items, ok := decoded.([]any)
		if !ok {
			return fmt.Errorf("%s must be a JSON array", field)
		}
		for i, item := range items {
			object, ok := item.(map[string]any)
			if !ok {
				return fmt.Errorf("%s[%d] must be a JSON object", field, i)
			}
			rawURL, exists := object["displayUrl"]
			if !exists {
				continue
			}
			displayURL, ok := rawURL.(string)
			if !ok {
				return fmt.Errorf("%s[%d].displayUrl must be a string", field, i)
			}
			if URLContainsCredentials(displayURL) {
				return fmt.Errorf("%s[%d].displayUrl must not contain credentials", field, i)
			}
		}
	}
	return nil
}

// SanitizeRepositoryURL removes user information and credential-bearing
// query parameters or fragments from a repository URL. Credentials are often
// carried as the userinfo or as token query parameters, so only non-sensitive
// display data remains.
func SanitizeRepositoryURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}

	// scp-like git syntax (for example git@host:org/repo.git) has no scheme.
	if !strings.Contains(trimmed, "://") {
		if at := strings.LastIndex(trimmed, "@"); at >= 0 {
			trimmed = trimmed[at+1:]
		}
		if strings.TrimSpace(trimmed) == "" {
			return "", fmt.Errorf("repository URL has no host")
		}
		return trimmed, nil
	}

	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" {
		return "", fmt.Errorf("invalid repository URL")
	}
	parsed.User = nil
	if parsed.RawQuery != "" {
		query, err := url.ParseQuery(parsed.RawQuery)
		if err != nil || hasSensitiveURLParameter(query) {
			parsed.RawQuery = ""
			parsed.ForceQuery = false
		}
	}
	if parsed.Fragment != "" {
		fragment, err := url.ParseQuery(parsed.Fragment)
		if err != nil || hasSensitiveURLParameter(fragment) {
			parsed.Fragment = ""
			parsed.RawFragment = ""
		}
	}
	return parsed.String(), nil
}

func hasSensitiveURLParameter(values url.Values) bool {
	for key := range values {
		if isForbiddenProjectionKey(key) {
			return true
		}
	}
	return false
}

// URLContainsCredentials reports whether a repository display URL still
// carries userinfo, a credential-bearing query parameter, or scp-like user
// information. Unparseable URLs are treated as unsafe.
func URLContainsCredentials(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	if !strings.Contains(trimmed, "://") {
		at := strings.LastIndex(trimmed, "@")
		if at <= 0 {
			return false
		}
		// scp-like userinfo is a short user/password prefix. Paths and
		// data URIs can legitimately contain '@' after a slash, comma,
		// or semicolon, so they are not credentials.
		prefix := trimmed[:at]
		return !strings.ContainsAny(prefix, "/,;")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return true
	}
	if parsed.User != nil {
		return true
	}
	for key := range parsed.Query() {
		if isForbiddenProjectionKey(key) {
			return true
		}
	}
	if parsed.Fragment != "" {
		if fragmentValues, err := url.ParseQuery(parsed.Fragment); err == nil {
			for key := range fragmentValues {
				if isForbiddenProjectionKey(key) {
					return true
				}
			}
		}
	}
	return false
}

// StatusValue decodes the stored status using the public device status shape.
// It returns nil when the projection has no status.
func (d *FederatedDevice) StatusValue() (*domain.DeviceStatus, error) {
	if d == nil || d.Status == nil || len(d.Status.Data) == 0 {
		return nil, nil
	}
	var status domain.DeviceStatus
	if err := json.Unmarshal(d.Status.Data, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

// FederatedFleetRef is the flattened fleet association stored in fleet_ref.
type FederatedFleetRef struct {
	Name            string `json:"name"`
	TemplateVersion string `json:"templateVersion"`
	SourceInstance  string `json:"sourceInstance"`
}

// FederatedCatalogItemRef is the allowlisted catalog item display record
// stored in catalog_refs.
type FederatedCatalogItemRef struct {
	Catalog          string `json:"catalog"`
	Item             string `json:"item"`
	Version          string `json:"version"`
	Channel          string `json:"channel"`
	DisplayName      string `json:"displayName"`
	ShortDescription string `json:"shortDescription"`
	Icon             string `json:"icon"`
	Provider         string `json:"provider"`
	Category         string `json:"category"`
	Type             string `json:"type"`
	ResolvedImage    string `json:"resolvedImage"`
	Deprecated       bool   `json:"deprecated"`
}

// FederatedRepositoryRef is the sanitized repository display record stored in
// repository_refs.
type FederatedRepositoryRef struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	DisplayURL string `json:"displayUrl"`
}

// AllDevice is an alias that makes the all_devices purpose explicit at call
// sites that prefer it.
type AllDevice = FederatedDevice
