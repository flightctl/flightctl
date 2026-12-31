package ingest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/util/validation"
)

type sourceError struct {
	reason  string
	message string
}

func (e *sourceError) Error() string { return e.message }

func sourceReason(err error) string {
	var sourceErr *sourceError
	if errors.As(err, &sourceErr) {
		return sourceErr.reason
	}
	return ReasonInvalidProjection
}

// validateFingerprint checks the cross-instance device identity. Device
// fingerprints are DNS-compatible names (the default agent identity is a
// lower-case base32 public-key hash), so the same resource-name rule used by
// the device API applies.
func validateFingerprint(fingerprint string) error {
	if strings.TrimSpace(fingerprint) == "" {
		return errors.New("fingerprint is required")
	}
	if errs := validation.ValidateResourceName(&fingerprint); len(errs) > 0 {
		return fmt.Errorf("invalid fingerprint: %w", errs[0])
	}
	return nil
}

func validateName(name string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("name is required")
	}
	if errs := validation.ValidateResourceName(&name); len(errs) > 0 {
		return fmt.Errorf("invalid name: %w", errs[0])
	}
	return nil
}

func validateLabels(labels model.JSONMap[string, string]) error {
	if len(labels) == 0 {
		return nil
	}
	plain := make(map[string]string, len(labels))
	for key, value := range labels {
		plain[key] = value
	}
	if errs := validation.ValidateLabels(&plain); len(errs) > 0 {
		return fmt.Errorf("invalid labels: %w", errs[0])
	}
	return nil
}

func appendJSON(raw []byte) json.RawMessage {
	return append(json.RawMessage(nil), raw...)
}

// joinReferenceRecords converts the repeated JSON records of the wire
// projection into the JSON array stored in all_devices. Each record must be a
// JSON object; the model validation then applies the field allowlist.
func joinReferenceRecords(field string, records [][]byte) (*model.JSONField[json.RawMessage], error) {
	if len(records) == 0 {
		return nil, nil
	}
	joined := make([]json.RawMessage, 0, len(records))
	for index, raw := range records {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			return nil, fmt.Errorf("%s[%d] must contain valid JSON", field, index)
		}
		var object map[string]any
		if err := json.Unmarshal(trimmed, &object); err != nil {
			return nil, fmt.Errorf("%s[%d] must contain valid JSON: %w", field, index, err)
		}
		if object == nil {
			return nil, fmt.Errorf("%s[%d] must be a JSON object", field, index)
		}
		joined = append(joined, append(json.RawMessage(nil), trimmed...))
	}
	encoded, err := json.Marshal(joined)
	if err != nil {
		return nil, fmt.Errorf("marshal %s: %w", field, err)
	}
	return model.MakeJSONField(json.RawMessage(encoded)), nil
}

func classifyProjectionError(err error) string {
	if err == nil {
		return ""
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "forbidden field"),
		strings.Contains(message, "unsanitized url"),
		strings.Contains(message, "must not contain credentials"):
		return ReasonForbiddenField
	case strings.Contains(message, "exceeds"), strings.Contains(message, "too large"):
		return ReasonProjectionTooLarge
	default:
		return ReasonInvalidProjection
	}
}
