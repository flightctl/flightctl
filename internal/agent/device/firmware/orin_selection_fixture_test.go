package firmware

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"regexp"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
)

// orinSelectionError is a test-local equivalent of orinSelectionError for
// JSON wire decoding. It preserves the same Reason/Component/Message/Limit
// vocabulary, strict unmarshaling, and sanitized downgrade behavior without
// importing the updater package (which would create a test import cycle with
// updaters/nvidia → internal/agent/device/firmware).
type orinSelectionError struct {
	Reason    string `json:"reason"`
	Component string `json:"component,omitempty"`
	Message   string `json:"message,omitempty"`
	Limit     string `json:"limit,omitempty"`
}

func (e *orinSelectionError) Error() string { return e.Reason }

var orinComponentName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (e *orinSelectionError) Sanitized() orinSelectionError {
	out := *e
	switch out.Limit {
	case "maxScratchBytes", "maxArtifactBytes", "maxFmpItems", "maxItemBytes",
		"maxSignatureBytes", "maxCertificates", "maxAsn1Depth", "maxAsn1Nodes",
		"opensslTimeoutSeconds", "maxQualificationRecordBytes":
		if out.Reason != "ResourceLimitExceeded" {
			out.Limit = ""
		}
	default:
		out.Limit = ""
	}
	if !orinComponentName.MatchString(out.Component) {
		out.Component = ""
	}
	return out
}

func prepareOrinFixture(ctx context.Context, r *phaseRunner, call phaseInvocation, spec api.FirmwareSpec, probe orinEvidenceProbe) (phaseResult, error) {
	if !r.selfContainedCheckpoints {
		return phaseResult{}, &orinSelectionError{Reason: "FirmwareNotSupported"}
	}
	descriptor, err := policy.DecodeDescriptor(call.binding)
	if err != nil {
		return phaseResult{}, &orinSelectionError{Reason: "FirmwareNotSupported"}
	}
	call, err = attachOrinSelectionInput(ctx, call, spec, probe, descriptor.Limits.MaxRequestBytes)
	if err != nil {
		return phaseResult{}, err
	}
	result, err := r.runPhase(ctx, call)
	if err != nil {
		return phaseResult{}, err
	}
	if failure := orinSelectionFailure(result); failure != nil {
		evidence, err := json.Marshal(failure)
		if err != nil {
			evidence = []byte(`{"reason":"FirmwareNotSupported"}`)
		}
		return phaseResult{Identity: result.Identity, Kind: phaseFailed, Evidence: evidence}, failure
	}
	return result, nil
}

var downgradeMessage = regexp.MustCompile(`^in-band downgrade is unsupported: installed [0-9]{1,10}\.[0-9]{1,10}\.[0-9]{1,10}, maximum allowed [0-9]{1,10}\.[0-9]{1,10}\.[0-9]{1,10}$`)

func orinSelectionFailure(result phaseResult) *orinSelectionError {
	if result.Kind != phaseFailed {
		return nil
	}
	var detail orinSelectionError
	if err := jsonv2.Unmarshal(result.Evidence, &detail, jsonv2.RejectUnknownMembers(true)); err != nil {
		return &orinSelectionError{Reason: "FirmwareNotSupported"}
	}
	switch detail.Reason {
	case "InvalidVersionConstraints", "NoCompatibleArtifact", "AmbiguousArtifact",
		"FirmwareNotSupported", "EvidenceUnavailable", "AttemptStateUnavailable":
	default:
		return &orinSelectionError{Reason: "FirmwareNotSupported"}
	}
	if detail.Reason != "NoCompatibleArtifact" || !downgradeMessage.MatchString(detail.Message) {
		detail.Message = ""
	}
	sanitized := detail.Sanitized()
	return &sanitized
}
